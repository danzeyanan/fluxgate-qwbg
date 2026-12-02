package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lanzao/fluxgate/internal/config"
	"github.com/lanzao/fluxgate/internal/netx"
	"github.com/lanzao/fluxgate/internal/server"
	"github.com/lanzao/fluxgate/internal/store"
	"github.com/lanzao/fluxgate/internal/telemetry"
	"github.com/lanzao/fluxgate/internal/upstream"
	"github.com/lanzao/fluxgate/internal/wasm"
	"github.com/lanzao/fluxgate/internal/web"
)

type missingSigner struct {
	wasmPath string
	errMsg   string
}

func (m missingSigner) PrepareInfer(_ context.Context, _ wasm.InferSignInput) (wasm.InferSignOutput, error) {
	return wasm.InferSignOutput{}, errors.New(m.errMsg)
}

func (m missingSigner) Info() wasm.Info {
	return wasm.Info{OK: false, WasmPath: m.wasmPath, Error: m.errMsg}
}

func (m missingSigner) TotalCalls() uint64 { return 0 }

func (m missingSigner) Close(_ context.Context) error { return nil }

func main() {
	cfg := config.Load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateStore, err := store.NewStateStore(cfg.DataDir, cfg.MachineID, cfg.AdminToken)
	if err != nil {
		log.Fatalf("[fluxgate] 初始化状态存储失败: %v", err)
	}

	panelAuth, err := store.NewPanelAuth(cfg.DataDir, cfg.PanelPassword)
	if err != nil {
		log.Fatalf("[fluxgate] 初始化控制台鉴权失败: %v", err)
	}

	var signer wasm.Signer
	pool, err := wasm.NewPool(ctx, cfg.WasmPath, cfg.WasmPoolSize)
	if err != nil {
		signer = missingSigner{wasmPath: cfg.WasmPath, errMsg: err.Error()}
	} else {
		signer = pool
	}

	ringLog := telemetry.NewRingLogger(cfg.DataDir, cfg.RingLogCapacity, cfg.LogFlushInterval)
	tb := netx.NewTransportBundle(cfg.DNSCacheTTL)
	upClient := upstream.NewClient(cfg, tb, signer, stateStore)
	srv := server.New(cfg, tb, upClient, stateStore, panelAuth, ringLog, web.Assets)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		info := signer.Info()
		log.Printf("[fluxgate] listening   http://%s/v1", addr)
		log.Printf("[fluxgate] console     http://%s/admin", addr)
		log.Printf("[fluxgate] metrics     http://%s/metrics", addr)
		if info.OK {
			log.Printf("[fluxgate] wasm AOT    OK (pool=%d, sha256=%s, bytes=%d)", info.PoolSize, info.SHA256[:16], info.Bytes)
		} else {
			log.Printf("[fluxgate] wasm AOT    MISSING (%s)", info.Error)
		}
		if panelAuth.GeneratedPassword != "" {
			log.Printf("[fluxgate] 首次启动已生成随机控制台密码: %s （请登录后按需修改）", panelAuth.GeneratedPassword)
		}
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[fluxgate] HTTP 服务启动失败: %v", err)
		}
	}()

	sig := <-sigCh
	log.Printf("[fluxgate] 收到信号 %v，正在优雅排空在途 SSE 连接并刷盘…", sig)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer shutCancel()

	_ = httpServer.Shutdown(shutCtx)
	tb.Transport.CloseIdleConnections()
	ringLog.Close()
	_ = stateStore.Flush()
	_ = signer.Close(shutCtx)
	log.Printf("[fluxgate] 已安全退出")
}
