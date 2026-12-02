package wasm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

type InferSignInput struct {
	CosyVersion      string
	UID              string
	Name             string
	Email            string
	AccessToken      string
	MachineID        string
	OrganizationID   string
	DataPolicyAgreed bool
	Body             string
	ModelKey         string
	Endpoint         string
	Source           string
}

type InferSignOutput struct {
	URL      string
	Headers  map[string]string
	Body     string
	Duration time.Duration
}

type Info struct {
	OK       bool   `json:"ok"`
	WasmPath string `json:"wasmPath"`
	SHA256   string `json:"sha256,omitempty"`
	Bytes    int    `json:"bytes,omitempty"`
	PoolSize int    `json:"poolSize"`
	Error    string `json:"error,omitempty"`
}

// Signer is the interface for preparing signed upstream inference requests.
type Signer interface {
	PrepareInfer(ctx context.Context, in InferSignInput) (InferSignOutput, error)
	Info() Info
	TotalCalls() uint64
	Close(ctx context.Context) error
}

// Pool manages a fixed pool of pre-compiled AOT wazero module instances.
// Because WebAssembly linear memory and stack pointers are single-threaded per instance,
// pooling N instances eliminates lock contention while amortizing compilation cost to startup.
type Pool struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	workers  chan *worker
	info     Info
	closed   atomic.Bool
	calls    atomic.Uint64
}

type worker struct {
	mod  api.Module
	slab *slabState

	fnStackAdd          api.Function
	fnAlloc             api.Function // __wbindgen_export2(len, align) -> ptr
	fnFree              api.Function // __wbindgen_export4(ptr, len, align)
	fnGenRuntimeAuth    api.Function
	fnCtxNew            api.Function
	fnCtxFree           api.Function
	fnCtxPrepareInfer   api.Function
	fnResFree           api.Function
	fnResHeaders        api.Function
	fnResURL            api.Function
	fnResBody           api.Function
}

func NewPool(ctx context.Context, wasmPath string, poolSize int) (*Pool, error) {
	if poolSize <= 0 {
		poolSize = 2
	}
	raw, err := os.ReadFile(wasmPath)
	if err != nil {
		return nil, fmt.Errorf("加载签名组件失败 (%s): %w", wasmPath, err)
	}
	if len(raw) < 8 || string(raw[:4]) != "\x00asm" {
		return nil, fmt.Errorf("签名组件不是合法的 WebAssembly 二进制: %s", wasmPath)
	}
	sum := sha256.Sum256(raw)

	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler())
	if _, err := registerHostModule(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("注册宿主模块失败: %w", err)
	}

	compiled, err := rt.CompileModule(ctx, raw)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("编译签名 WASM 失败: %w", err)
	}

	requiredExports := []string{
		"__wbindgen_add_to_stack_pointer",
		"__wbindgen_export2",
		"__wbindgen_export4",
		"generate_runtime_auth_fields",
		"qodercontext_new",
		"__wbg_qodercontext_free",
		"qodercontext_prepareInferRequest",
		"__wbg_requestresult_free",
		"requestresult_headers",
		"requestresult_url",
		"requestresult_body",
	}
	exported := compiled.ExportedFunctions()
	for _, name := range requiredExports {
		if _, ok := exported[name]; !ok {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("签名组件缺少必要导出符号: %s", name)
		}
	}

	ch := make(chan *worker, poolSize)
	for i := range poolSize {
		slab := newSlabState(time.Now)
		initCtx := withSlab(ctx, slab)
		modCfg := wazero.NewModuleConfig().WithName(fmt.Sprintf("qoder_signer_%d", i))
		mod, err := rt.InstantiateModule(initCtx, compiled, modCfg)
		if err != nil {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("初始化签名实例 #%d 失败: %w", i, err)
		}
		ch <- &worker{
			mod:               mod,
			slab:              slab,
			fnStackAdd:        mod.ExportedFunction("__wbindgen_add_to_stack_pointer"),
			fnAlloc:           mod.ExportedFunction("__wbindgen_export2"),
			fnFree:            mod.ExportedFunction("__wbindgen_export4"),
			fnGenRuntimeAuth:  mod.ExportedFunction("generate_runtime_auth_fields"),
			fnCtxNew:          mod.ExportedFunction("qodercontext_new"),
			fnCtxFree:         mod.ExportedFunction("__wbg_qodercontext_free"),
			fnCtxPrepareInfer: mod.ExportedFunction("qodercontext_prepareInferRequest"),
			fnResFree:         mod.ExportedFunction("__wbg_requestresult_free"),
			fnResHeaders:      mod.ExportedFunction("requestresult_headers"),
			fnResURL:          mod.ExportedFunction("requestresult_url"),
			fnResBody:         mod.ExportedFunction("requestresult_body"),
		}
	}

	return &Pool{
		rt:       rt,
		compiled: compiled,
		workers:  ch,
		info: Info{
			OK:       true,
			WasmPath: wasmPath,
			SHA256:   hex.EncodeToString(sum[:]),
			Bytes:    len(raw),
			PoolSize: poolSize,
		},
	}, nil
}

func (p *Pool) Info() Info {
	return p.info
}

func (p *Pool) TotalCalls() uint64 {
	return p.calls.Load()
}

func (p *Pool) Close(ctx context.Context) error {
	if p.closed.Swap(true) {
		return nil
	}
	return p.rt.Close(ctx)
}

func (p *Pool) PrepareInfer(ctx context.Context, in InferSignInput) (InferSignOutput, error) {
	if p.closed.Load() {
		return InferSignOutput{}, errors.New("签名实例池已关闭")
	}
	start := time.Now()
	select {
	case w := <-p.workers:
		defer func() { p.workers <- w }()
		p.calls.Add(1)
		out, err := w.prepareInfer(ctx, in)
		if err != nil {
			return InferSignOutput{}, err
		}
		out.Duration = time.Since(start)
		return out, nil
	case <-ctx.Done():
		return InferSignOutput{}, ctx.Err()
	}
}

type userPayload struct {
	UID              string   `json:"uid"`
	AID              string   `json:"aid"`
	Name             string   `json:"name"`
	Email            string   `json:"email"`
	YxUID            string   `json:"yx_uid"`
	AccessToken      string   `json:"access_token"`
	SecurityToken    string   `json:"security_oauth_token"`
	RefreshToken     string   `json:"refresh_token"`
	OrganizationID   string   `json:"organization_id"`
	OrganizationName string   `json:"organization_name"`
	OrganizationTags []string `json:"organization_tags"`
	UserType         string   `json:"user_type"`
	DataPolicyAgreed bool     `json:"data_policy_agreed"`
	EncryptUserInfo  string   `json:"encrypt_user_info,omitempty"`
	Key              string   `json:"key,omitempty"`
}

type authMaterial struct {
	EncryptUserInfo string `json:"encrypt_user_info"`
	Key             string `json:"key"`
}

var staticMetadataJSON = `{"client_type":"6","business_product":"qoder_work","business_type":"agent","scene":"qwork"}`

func (w *worker) prepareInfer(parentCtx context.Context, in InferSignInput) (out InferSignOutput, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("WASM 签名执行异常: %v", r)
		}
	}()

	ctx := withSlab(parentCtx, w.slab)
	userType := "personal"
	if in.OrganizationID != "" {
		userType = "enterprise"
	}
	u := userPayload{
		UID:              in.UID,
		Name:             in.Name,
		Email:            in.Email,
		AccessToken:      in.AccessToken,
		SecurityToken:    in.AccessToken,
		OrganizationID:   in.OrganizationID,
		OrganizationTags: []string{},
		UserType:         userType,
		DataPolicyAgreed: in.DataPolicyAgreed,
	}
	uBytes, err := json.Marshal(u)
	if err != nil {
		return InferSignOutput{}, err
	}

	matRaw, err := w.callString(ctx, w.fnGenRuntimeAuth, string(uBytes))
	if err != nil {
		return InferSignOutput{}, fmt.Errorf("生成运行时鉴权字段失败: %w", err)
	}
	var mat authMaterial
	if err := json.Unmarshal([]byte(matRaw), &mat); err != nil || mat.EncryptUserInfo == "" || mat.Key == "" {
		return InferSignOutput{}, errors.New("签名组件返回的身份材料不完整")
	}

	u.EncryptUserInfo = mat.EncryptUserInfo
	u.Key = mat.Key
	fullUserJSON, err := json.Marshal(u)
	if err != nil {
		return InferSignOutput{}, err
	}

	machineID := in.MachineID
	if machineID == "" {
		machineID = "fluxgate-device"
	}
	cosyVer := in.CosyVersion
	if cosyVer == "" {
		cosyVer = "2.0.2"
	}
	source := in.Source
	if source == "" {
		source = "system"
	}

	qctxPtr, err := w.callPointer(ctx, func(retPtr uint32) error {
		mPtr, mLen, err := w.allocString(ctx, machineID)
		if err != nil {
			return err
		}
		vPtr, vLen, err := w.allocString(ctx, cosyVer)
		if err != nil {
			return err
		}
		iPtr, iLen, err := w.allocBytes(ctx, fullUserJSON)
		if err != nil {
			return err
		}
		metaPtr, metaLen, err := w.allocString(ctx, staticMetadataJSON)
		if err != nil {
			return err
		}
		_, err = w.fnCtxNew.Call(ctx,
			uint64(retPtr),
			uint64(mPtr), uint64(mLen),
			uint64(vPtr), uint64(vLen),
			uint64(iPtr), uint64(iLen),
			uint64(metaPtr), uint64(metaLen),
		)
		return err
	})
	if err != nil {
		return InferSignOutput{}, fmt.Errorf("创建签名上下文失败: %w", err)
	}

	var resPtr uint32
	defer func() {
		if resPtr != 0 {
			_, _ = w.fnResFree.Call(ctx, uint64(resPtr), 0)
		}
		if qctxPtr != 0 {
			_, _ = w.fnCtxFree.Call(ctx, uint64(qctxPtr), 0)
		}
	}()

	resPtr, err = w.callPointer(ctx, func(retPtr uint32) error {
		hPtr, hLen, err := w.allocString(ctx, in.Endpoint)
		if err != nil {
			return err
		}
		bPtr, bLen, err := w.allocString(ctx, in.Body)
		if err != nil {
			return err
		}
		kPtr, kLen, err := w.allocString(ctx, in.ModelKey)
		if err != nil {
			return err
		}
		sPtr, sLen, err := w.allocString(ctx, source)
		if err != nil {
			return err
		}
		_, err = w.fnCtxPrepareInfer.Call(ctx,
			uint64(retPtr),
			uint64(qctxPtr),
			uint64(hPtr), uint64(hLen),
			uint64(bPtr), uint64(bLen),
			uint64(kPtr), uint64(kLen),
			uint64(sPtr), uint64(sLen),
		)
		return err
	})
	if err != nil {
		return InferSignOutput{}, fmt.Errorf("执行请求签名失败: %w", err)
	}

	hdrRet, err := w.fnResHeaders.Call(ctx, uint64(resPtr))
	if err != nil {
		return InferSignOutput{}, err
	}
	hdrObj := w.slab.take(int(int32(hdrRet[0])))
	headers := make(map[string]string, 24)
	if m, ok := hdrObj.(*kvMap); ok {
		for k, v := range m.entries {
			headers[k] = v
		}
	}

	signedURL, err := w.readResultField(ctx, w.fnResURL, resPtr)
	if err != nil {
		return InferSignOutput{}, err
	}
	signedBody, err := w.readResultField(ctx, w.fnResBody, resPtr)
	if err != nil {
		return InferSignOutput{}, err
	}

	return InferSignOutput{
		URL:     signedURL,
		Headers: headers,
		Body:    signedBody,
	}, nil
}

func (w *worker) allocString(ctx context.Context, s string) (uint32, uint32, error) {
	return w.allocBytes(ctx, []byte(s))
}

func (w *worker) allocBytes(ctx context.Context, b []byte) (uint32, uint32, error) {
	ln := uint32(len(b))
	ret, err := w.fnAlloc.Call(ctx, uint64(ln), 1)
	if err != nil {
		return 0, 0, err
	}
	ptr := uint32(ret[0])
	if ln > 0 && !w.mod.Memory().Write(ptr, b) {
		return 0, 0, errors.New("WASM 线性内存写入越界")
	}
	return ptr, ln, nil
}

func (w *worker) readI32LE(offset uint32) (int32, error) {
	b, ok := w.mod.Memory().Read(offset, 4)
	if !ok {
		return 0, errors.New("WASM 栈内存读取越界")
	}
	return int32(binary.LittleEndian.Uint32(b)), nil
}

func (w *worker) callPointer(ctx context.Context, invoke func(retPtr uint32) error) (uint32, error) {
	spRet, err := w.fnStackAdd.Call(ctx, api.EncodeI32(-16))
	if err != nil {
		return 0, err
	}
	sp := uint32(spRet[0])
	defer func() {
		_, _ = w.fnStackAdd.Call(ctx, api.EncodeI32(16))
	}()

	if err := invoke(sp); err != nil {
		return 0, err
	}
	ptr, err := w.readI32LE(sp)
	if err != nil {
		return 0, err
	}
	errIdx, err := w.readI32LE(sp + 4)
	if err != nil {
		return 0, err
	}
	isErr, err := w.readI32LE(sp + 8)
	if err != nil {
		return 0, err
	}
	if isErr != 0 {
		taken := w.slab.take(int(errIdx))
		return 0, fmt.Errorf("%v", taken)
	}
	return uint32(ptr), nil
}

func (w *worker) callString(ctx context.Context, fn api.Function, input string) (string, error) {
	spRet, err := w.fnStackAdd.Call(ctx, api.EncodeI32(-16))
	if err != nil {
		return "", err
	}
	sp := uint32(spRet[0])
	var outPtr, outLen uint32
	defer func() {
		_, _ = w.fnStackAdd.Call(ctx, api.EncodeI32(16))
		if outPtr != 0 {
			_, _ = w.fnFree.Call(ctx, uint64(outPtr), uint64(outLen), 1)
		}
	}()

	inPtr, inLen, err := w.allocString(ctx, input)
	if err != nil {
		return "", err
	}
	if _, err := fn.Call(ctx, uint64(sp), uint64(inPtr), uint64(inLen)); err != nil {
		return "", err
	}
	p, err := w.readI32LE(sp)
	if err != nil {
		return "", err
	}
	l, err := w.readI32LE(sp + 4)
	if err != nil {
		return "", err
	}
	errIdx, err := w.readI32LE(sp + 8)
	if err != nil {
		return "", err
	}
	isErr, err := w.readI32LE(sp + 12)
	if err != nil {
		return "", err
	}
	if isErr != 0 {
		taken := w.slab.take(int(errIdx))
		return "", fmt.Errorf("%v", taken)
	}
	outPtr = uint32(p)
	outLen = uint32(l)
	return readWasmString(w.mod, outPtr, outLen), nil
}

func (w *worker) readResultField(ctx context.Context, fn api.Function, resPtr uint32) (string, error) {
	spRet, err := w.fnStackAdd.Call(ctx, api.EncodeI32(-16))
	if err != nil {
		return "", err
	}
	sp := uint32(spRet[0])
	var outPtr, outLen uint32
	defer func() {
		_, _ = w.fnStackAdd.Call(ctx, api.EncodeI32(16))
		if outPtr != 0 {
			_, _ = w.fnFree.Call(ctx, uint64(outPtr), uint64(outLen), 1)
		}
	}()

	if _, err := fn.Call(ctx, uint64(sp), uint64(resPtr)); err != nil {
		return "", err
	}
	p, err := w.readI32LE(sp)
	if err != nil {
		return "", err
	}
	l, err := w.readI32LE(sp + 4)
	if err != nil {
		return "", err
	}
	if p == 0 || l == 0 {
		return "", nil
	}
	outPtr = uint32(p)
	outLen = uint32(l)
	return readWasmString(w.mod, outPtr, outLen), nil
}
