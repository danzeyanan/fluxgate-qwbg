package upstream

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/anthropic"
	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/protocol"
	"github.com/danzeyanan/fluxgate-qwbg/internal/responses"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/traffic"
	"github.com/danzeyanan/fluxgate-qwbg/internal/wasm"
)

const inferSSEPath = "/algo/api/v2/service/pro/sse/agent_chat_generation"

type Client struct {
	cfg        config.Config
	httpClient *http.Client
	tracker    *netx.TraceTracker
	signer     wasm.Signer
	store      *store.StateStore
	refreshSF  *traffic.Singleflight[store.Account]
	vault      *protocol.ReasoningVault
}

func NewClient(
	cfg config.Config,
	tb *netx.TransportBundle,
	signer wasm.Signer,
	st *store.StateStore,
) *Client {
	return &Client{
		cfg:        cfg,
		httpClient: tb.Client,
		tracker:    tb.Tracker,
		signer:     signer,
		store:      st,
		refreshSF:  traffic.NewSingleflight[store.Account](),
		vault:      protocol.NewReasoningVault(cfg.ReasoningVaultSize, 30*time.Minute),
	}
}

func (c *Client) Vault() *protocol.ReasoningVault {
	return c.vault
}

type attemptAuthError struct {
	err        error
	usedAccess string
}

func (e *attemptAuthError) Error() string { return e.err.Error() }
func (e *attemptAuthError) Unwrap() error { return e.err }

func wrapAttemptAuthError(err error, usedAccess string) error {
	if err == nil || usedAccess == "" {
		return err
	}
	var pe *ProviderError
	if errors.As(err, &pe) && pe.Status == http.StatusUnauthorized {
		return &attemptAuthError{err: err, usedAccess: usedAccess}
	}
	return err
}

// RefreshAccountOn401 deduplicates concurrent and late-arriving straggler 401 refreshes:
// if another in-flight request already rotated the stored access token past usedAccess,
// it returns the rotated account immediately without firing a second /deviceToken/refresh call.
func (c *Client) RefreshAccountOn401(ctx context.Context, attemptErr error) (store.Account, error) {
	var ae *attemptAuthError
	if errors.As(attemptErr, &ae) && ae.usedAccess != "" {
		if cur, ok := c.store.GetAccount(); ok && cur.Access != "" && cur.Access != ae.usedAccess {
			return cur, nil
		}
		val, _, err := c.refreshSF.Do("401:"+ae.usedAccess, func() (store.Account, error) {
			if cur, ok := c.store.GetAccount(); ok && cur.Access != "" && cur.Access != ae.usedAccess {
				return cur, nil
			}
			return c.RefreshAccountSingleflight(context.WithoutCancel(ctx), true)
		})
		return val, err
	}
	return c.RefreshAccountSingleflight(ctx, true)
}

func (c *Client) SingleflightSaved() uint64 {
	return c.refreshSF.SharedCount()
}

func (c *Client) WasmCalls() uint64 {
	if c.signer == nil {
		return 0
	}
	return c.signer.TotalCalls()
}

func (c *Client) SignerInfo() wasm.Info {
	if c.signer == nil {
		return wasm.Info{OK: false, Error: "未初始化 WASM 签名组件"}
	}
	return c.signer.Info()
}

// BuildInferPayload validates and canonicalizes an OpenAI chat completion request via protocol.NormalizeChatRequest
// and wraps it into QwenWork's agent envelope.
func BuildInferPayload(
	rawReq map[string]any,
	upstreamModel string,
	suffixHint string,
	defaultReasoning bool,
	vault *protocol.ReasoningVault,
) ([]byte, bool, error) {
	norm, err := protocol.NormalizeChatRequest(rawReq, suffixHint, defaultReasoning, vault)
	if err != nil {
		return nil, false, NewError(400, "invalid_request_error", err.Error())
	}

	var imageURLs any
	if len(norm.ImageURLs) > 0 {
		imageURLs = norm.ImageURLs
	}

	reqID := store.NewUUIDv4()
	envelope := map[string]any{
		"request_id":       reqID,
		"request_set_id":   reqID,
		"chat_record_id":   reqID,
		"session_id":       store.NewUUIDv4(),
		"stream":           true, // Upstream always uses SSE; gateway aggregates when norm.Stream == false
		"chat_task":        "FREE_INPUT",
		"is_reply":         true,
		"is_retry":         false,
		"source":           1,
		"version":          "3",
		"agent_id":         "agent_common",
		"task_id":          "common",
		"session_type":     "qoder_work",
		"aliyun_user_type": "",
		"chat_context": map[string]any{
			"text":     norm.LastUserText,
			"features": []any{},
			"extra": map[string]any{
				"context":         []any{},
				"modelConfig":     map[string]any{"key": upstreamModel, "is_reasoning": norm.Thinking.Enabled},
				"originalContent": norm.LastUserText,
			},
			"chatPrompt": "",
			"imageUrls":  imageURLs,
		},
		"model_config": map[string]any{
			"key":              upstreamModel,
			"display_name":     upstreamModel,
			"model":            "",
			"format":           "openai",
			"is_vl":            true,
			"is_reasoning":     norm.Thinking.Enabled,
			"api_key":          "",
			"url":              "",
			"source":           "system",
			"max_input_tokens": DefaultContextLength,
		},
		"system":     norm.System,
		"messages":   norm.Messages,
		"tools":      norm.Tools,
		"parameters": norm.Parameters,
		"business": map[string]any{
			"product":          "qoder_work",
			"type":             "agent",
			"version":          "1",
			"feature_switches": map[string]any{},
		},
	}
	if norm.ToolChoice != nil {
		envelope["tool_choice"] = norm.ToolChoice
	}
	if norm.ParallelToolCalls != nil {
		envelope["parallel_tool_calls"] = norm.ParallelToolCalls
	}

	encoded, err := json.Marshal(envelope)
	return encoded, norm.Stream, err
}

type upstreamSession struct {
	acc        store.Account
	isStream   bool
	cancelReq  context.CancelFunc
	traceCtx   context.Context
	phases     *netx.PhaseMetrics
	resp       *http.Response
	bodyReader io.Reader
}

func (s *upstreamSession) close() {
	if s.resp != nil {
		_ = s.resp.Body.Close()
	}
	if s.cancelReq != nil {
		s.cancelReq()
	}
}

func (c *Client) openUpstreamStream(
	clientCtx context.Context,
	rawChatReq map[string]any,
	publicModel string,
	upstreamModel string,
	suffixHint string,
) (*upstreamSession, *netx.PhaseMetrics, error) {
	if c.signer == nil || !c.signer.Info().OK {
		return nil, nil, NewError(503, "provider_unavailable", c.SignerInfo().Error)
	}

	acc, ok := c.store.GetAccount()
	if !ok || acc.Access == "" {
		return nil, nil, NewError(503, "no_account", "尚未绑定千问办公账号，请先在控制台完成扫码授权")
	}

	// Proactive background-friendly refresh if token expires within 5m or metadata is stale (>10m)
	nowMs := time.Now().UnixMilli()
	if acc.Quota == nil || nowMs-acc.LastRefresh > 10*60*1000 || (acc.AccessExpires > 0 && acc.AccessExpires-nowMs < 5*60*1000) {
		if refreshed, err := c.RefreshAccountSingleflight(clientCtx, false); err == nil {
			acc = refreshed
		}
	}
	if acc.Status == "quota_exhausted" {
		return nil, nil, NewError(429, "insufficient_quota", "当前千问办公账号额度已用尽")
	}

	payloadBytes, isStream, err := BuildInferPayload(rawChatReq, upstreamModel, suffixHint, c.cfg.DefaultReasoning, c.vault)
	if err != nil {
		return nil, nil, err
	}

	dev := acc.Device
	if dev.Platform == "" {
		dev = BuildDeviceProfile(c.cfg)
	}
	machineID := acc.MachineID
	if machineID == "" {
		machineID = c.store.MachineID()
	}

	reqCtx, cancelReq := context.WithTimeout(clientCtx, c.cfg.MaxRequestDuration)
	traceCtx, phases := netx.WithRequestTrace(reqCtx, c.tracker)

	signed, err := c.signer.PrepareInfer(traceCtx, wasm.InferSignInput{
		CosyVersion:      dev.Version,
		UID:              acc.UID,
		Name:             acc.Name,
		Email:            acc.Email,
		AccessToken:      acc.Access,
		MachineID:        machineID,
		OrganizationID:   acc.OrganizationID,
		DataPolicyAgreed: false,
		Body:             string(payloadBytes),
		ModelKey:         upstreamModel,
		Endpoint:         c.cfg.GatewayURL,
	})
	if err != nil {
		cancelReq()
		return nil, phases, NewError(502, "signer_error", err.Error())
	}
	phases.WasmUs = signed.Duration.Microseconds()

	baseURL, err := url.Parse(c.cfg.GatewayURL)
	if err != nil {
		cancelReq()
		return nil, phases, NewError(500, "config_error", "无效的网关地址")
	}
	targetURL, err := baseURL.Parse(signed.URL)
	if err != nil || targetURL.Host != baseURL.Host || targetURL.Path != inferSSEPath {
		cancelReq()
		return nil, phases, NewError(502, "signer_error", "签名组件返回了非预期的推理地址，已拦截")
	}

	upReq, err := http.NewRequestWithContext(traceCtx, http.MethodPost, targetURL.String(), strings.NewReader(signed.Body))
	if err != nil {
		cancelReq()
		return nil, phases, err
	}
	for k, v := range ClientHeaders(dev) {
		upReq.Header.Set(k, v)
	}
	upReq.Header.Set("Accept", "text/event-stream")
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("X-Request-Id", store.NewUUIDv4())
	upReq.Header.Set("X-Model-Key", upstreamModel)
	upReq.Header.Set("X-Model-Source", "system")
	upReq.Header.Set("Cosy-MachineId", machineID)
	upReq.Header.Set("Cosy-MachineToken", machineID)
	upReq.Header.Set("Cosy-Version", dev.Version)
	upReq.Header.Set("Cosy-ClientType", "6")
	upReq.Header.Set("Cosy-Business-Product", "qoder_work")
	upReq.Header.Set("Cosy-Business-Type", "agent")
	upReq.Header.Set("Cosy-Scene", "qwork")
	upReq.Header.Set("Cosy-MachineOS", dev.MachineOS)
	upReq.Header.Set("Cosy-MachineType", dev.MachineType)
	upReq.Header.Set("Cosy-Data-Policy", "disagree")
	upReq.Header.Set("Login-Version", "v2")
	for k, v := range signed.Headers {
		upReq.Header.Set(k, v)
	}

	// Bound initial HTTP response headers by HeaderTimeout
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		r, e := c.httpClient.Do(upReq)
		if e != nil {
			errCh <- e
			return
		}
		respCh <- r
	}()

	var resp *http.Response
	hdrTimer := time.NewTimer(c.cfg.HeaderTimeout)
	select {
	case <-clientCtx.Done():
		hdrTimer.Stop()
		cancelReq()
		return nil, phases, NewError(499, "client_closed", "客户端已取消请求")
	case <-hdrTimer.C:
		cancelReq()
		return nil, phases, NewError(504, "upstream_timeout", fmt.Sprintf("千问办公 %ds 未返回响应头", int(c.cfg.HeaderTimeout.Seconds())))
	case e := <-errCh:
		hdrTimer.Stop()
		cancelReq()
		if clientCtx.Err() != nil {
			return nil, phases, NewError(499, "client_closed", "客户端已取消请求")
		}
		return nil, phases, NewError(502, "upstream_error", "连接上游失败: "+e.Error())
	case r := <-respCh:
		hdrTimer.Stop()
		resp = r
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		_ = resp.Body.Close()
		cancelReq()
		if pe := ParseUpstreamError(rawErr, resp.StatusCode); pe != nil {
			return nil, phases, wrapAttemptAuthError(pe, acc.Access)
		}
		return nil, phases, wrapAttemptAuthError(NewError(resp.StatusCode, "upstream_error", fmt.Sprintf("千问办公返回 HTTP %d", resp.StatusCode)), acc.Access)
	}

	bodyReader := io.Reader(resp.Body)
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		rawJSON, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		_ = resp.Body.Close()
		if err != nil {
			cancelReq()
			return nil, phases, NewError(502, "upstream_error", "读取上游 JSON 失败")
		}
		synthSSE, err := convertJSONEnvelopeToSSE(rawJSON, publicModel)
		if err != nil {
			cancelReq()
			return nil, phases, wrapAttemptAuthError(err, acc.Access)
		}
		bodyReader = bytes.NewReader(synthSSE)
	}

	return &upstreamSession{
		acc:        acc,
		isStream:   isStream,
		cancelReq:  cancelReq,
		traceCtx:   traceCtx,
		phases:     phases,
		resp:       resp,
		bodyReader: bodyReader,
	}, phases, nil
}

// ExecuteChat performs signed upstream inference, handling both adaptive SSE streaming and non-streaming aggregation.
func (c *Client) ExecuteChat(
	clientCtx context.Context,
	w http.ResponseWriter,
	rawReq map[string]any,
	publicModel string,
	upstreamModel string,
	suffixHint string,
) (*netx.PhaseMetrics, bool, error) {
	sess, phases, err := c.openUpstreamStream(clientCtx, rawReq, publicModel, upstreamModel, suffixHint)
	if err != nil {
		return phases, false, err
	}
	defer sess.close()

	if !sess.isStream {
		resultBytes, chunksCount, ttft, err := c.collectNonStream(sess.traceCtx, sess.bodyReader, publicModel)
		finalizePhases(phases, ttft, chunksCount, 0)
		if err != nil {
			return phases, false, wrapAttemptAuthError(err, sess.acc.Access)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-FluxGate-Account", firstNonEmpty(sess.acc.Email, sess.acc.UID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(resultBytes)
		return phases, true, nil
	}

	// Streaming path: Two-stage adaptive keepalive FSM + bounded backpressure channel
	outcome, err := netx.PumpSSE(
		clientCtx,
		sess.cancelReq,
		w,
		netx.StreamPipeConfig{
			HeaderTimeout:       c.cfg.HeaderTimeout,
			EarlyKeepaliveDelay: c.cfg.EarlyKeepaliveDelay,
			KeepaliveInterval:   c.cfg.KeepaliveInterval,
			StreamIdleTimeout:   c.cfg.StreamIdleTimeout,
			ExtraHeaders: map[string]string{
				"X-FluxGate-Account": firstNonEmpty(sess.acc.Email, sess.acc.UID),
			},
		},
		func(pCtx context.Context, out chan<- netx.StreamChunk) {
			scanUpstreamSSE(pCtx, sess.bodyReader, publicModel, c.vault, out)
		},
		func(e error) []byte {
			pe := asProviderError(e)
			b, _ := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": pe.Message,
					"type":    pe.Code,
					"code":    pe.Code,
				},
			})
			return b
		},
	)

	finalizePhases(phases, outcome.TTFT, outcome.ChunksSent, outcome.HeartbeatsSent)
	if err != nil {
		pe := asProviderError(err)
		if !outcome.HeadersCommitted {
			return phases, false, wrapAttemptAuthError(pe, sess.acc.Access)
		}
		return phases, outcome.HeadersCommitted, pe
	}
	return phases, outcome.HeadersCommitted, nil
}

// ExecuteResponses performs native OpenAI Responses API (/v1/responses) inference on top of the shared
// signed upstream stream, adaptive 15s keepalive state machine, ReasoningVault, and waterfall tracer.
func (c *Client) ExecuteResponses(
	clientCtx context.Context,
	w http.ResponseWriter,
	rawRespReq map[string]any,
	publicModel string,
	upstreamModel string,
	suffixHint string,
) (*netx.PhaseMetrics, bool, error) {
	chatReq, isStream, err := responses.ToChatRequest(rawRespReq)
	if err != nil {
		return nil, false, NewError(400, "invalid_request_error", err.Error())
	}

	sess, phases, err := c.openUpstreamStream(clientCtx, chatReq, publicModel, upstreamModel, suffixHint)
	if err != nil {
		return phases, false, err
	}
	defer sess.close()

	if !isStream {
		chatBytes, chunksCount, ttft, err := c.collectNonStream(sess.traceCtx, sess.bodyReader, publicModel)
		finalizePhases(phases, ttft, chunksCount, 0)
		if err != nil {
			return phases, false, wrapAttemptAuthError(err, sess.acc.Access)
		}
		respBytes, err := responses.FromChatCompletionJSON(chatBytes, publicModel)
		if err != nil {
			return phases, false, NewError(502, "upstream_error", err.Error())
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-FluxGate-Account", firstNonEmpty(sess.acc.Email, sess.acc.UID))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBytes)
		return phases, true, nil
	}

	tr := responses.NewStreamTranslator("resp_"+store.NewUUIDv4(), publicModel)

	outcome, err := netx.PumpSSE(
		clientCtx,
		sess.cancelReq,
		w,
		netx.StreamPipeConfig{
			HeaderTimeout:       c.cfg.HeaderTimeout,
			EarlyKeepaliveDelay: c.cfg.EarlyKeepaliveDelay,
			KeepaliveInterval:   c.cfg.KeepaliveInterval,
			StreamIdleTimeout:   c.cfg.StreamIdleTimeout,
			SuppressDoneMarker:  true,
			FormatErrorChunks: func(e error) []netx.StreamChunk {
				pe := asProviderError(e)
				evs := tr.ErrorEvents(pe.Code, pe.Message)
				out := make([]netx.StreamChunk, 0, len(evs))
				for _, ev := range evs {
					out = append(out, netx.StreamChunk{
						Event:   ev.Event,
						Payload: ev.Data,
					})
				}
				return out
			},
			ExtraHeaders: map[string]string{
				"X-FluxGate-Account": firstNonEmpty(sess.acc.Email, sess.acc.UID),
			},
		},
		func(pCtx context.Context, out chan<- netx.StreamChunk) {
			send := func(sc netx.StreamChunk) bool {
				select {
				case out <- sc:
					return true
				case <-pCtx.Done():
					return false
				}
			}

			for _, ev := range tr.StartEvents() {
				if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: false}) {
					return
				}
			}

			sentMeaningful := false
			okEOF := scanUpstreamCore(pCtx, sess.bodyReader, publicModel, c.vault,
				func(chunkBytes []byte, meaningful bool) bool {
					evs, tErr := tr.OnChatChunk(chunkBytes)
					if tErr != nil {
						send(netx.StreamChunk{Err: NewError(502, "upstream_error", tErr.Error())})
						return false
					}
					for i, ev := range evs {
						isM := meaningful && i == len(evs)-1
						if isM {
							sentMeaningful = true
						}
						if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: isM}) {
							return false
						}
					}
					return true
				},
				func(scanErr error) {
					send(netx.StreamChunk{Err: scanErr})
				},
			)
			if !okEOF {
				return
			}

			finishEvs, fErr := tr.FinishEvents()
			if fErr != nil {
				send(netx.StreamChunk{Err: NewError(502, "upstream_error", fErr.Error())})
				return
			}
			for i, ev := range finishEvs {
				isM := !sentMeaningful && i == len(finishEvs)-1
				if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: isM}) {
					return
				}
			}
		},
		nil,
	)

	finalizePhases(phases, outcome.TTFT, outcome.ChunksSent, outcome.HeartbeatsSent)
	if err != nil {
		pe := asProviderError(err)
		if !outcome.HeadersCommitted {
			return phases, false, wrapAttemptAuthError(pe, sess.acc.Access)
		}
		return phases, outcome.HeadersCommitted, pe
	}
	return phases, outcome.HeadersCommitted, nil
}

// ExecuteAnthropic performs native Anthropic Messages API (/v1/messages) inference on top of the shared
// signed upstream stream, adaptive 15s keepalive state machine, ReasoningVault, and waterfall tracer.
func (c *Client) ExecuteAnthropic(
	clientCtx context.Context,
	w http.ResponseWriter,
	rawAnthReq map[string]any,
	requestedModel string,
	publicModel string,
	upstreamModel string,
	suffixHint string,
) (*netx.PhaseMetrics, bool, error) {
	chatReq, isStream, parsedModel, err := anthropic.ToChatRequest(rawAnthReq)
	if err != nil {
		return nil, false, NewError(400, "invalid_request_error", err.Error())
	}
	if strings.TrimSpace(requestedModel) == "" {
		requestedModel = parsedModel
	}

	sess, phases, err := c.openUpstreamStream(clientCtx, chatReq, publicModel, upstreamModel, suffixHint)
	if err != nil {
		return phases, false, err
	}
	defer sess.close()

	if !isStream {
		chatBytes, chunksCount, ttft, err := c.collectNonStream(sess.traceCtx, sess.bodyReader, publicModel)
		finalizePhases(phases, ttft, chunksCount, 0)
		if err != nil {
			return phases, false, wrapAttemptAuthError(err, sess.acc.Access)
		}
		anthBytes, err := anthropic.FromChatCompletionJSON(chatBytes, requestedModel)
		if err != nil {
			return phases, false, NewError(502, "upstream_error", err.Error())
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-FluxGate-Account", firstNonEmpty(sess.acc.Email, sess.acc.UID))
		w.Header().Set("X-FluxGate-Routed-Model", publicModel)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(anthBytes)
		return phases, true, nil
	}

	tr := anthropic.NewStreamTranslator("msg_"+store.NewUUIDv4(), requestedModel)

	outcome, err := netx.PumpSSE(
		clientCtx,
		sess.cancelReq,
		w,
		netx.StreamPipeConfig{
			HeaderTimeout:       c.cfg.HeaderTimeout,
			EarlyKeepaliveDelay: c.cfg.EarlyKeepaliveDelay,
			KeepaliveInterval:   c.cfg.KeepaliveInterval,
			StreamIdleTimeout:   c.cfg.StreamIdleTimeout,
			SuppressDoneMarker:  true,
			FormatErrorChunks: func(e error) []netx.StreamChunk {
				pe := asProviderError(e)
				evs := tr.ErrorEvents(pe.Status, pe.Message)
				out := make([]netx.StreamChunk, 0, len(evs))
				for _, ev := range evs {
					out = append(out, netx.StreamChunk{
						Event:   ev.Event,
						Payload: ev.Data,
					})
				}
				return out
			},
			ExtraHeaders: map[string]string{
				"X-FluxGate-Account":      firstNonEmpty(sess.acc.Email, sess.acc.UID),
				"X-FluxGate-Routed-Model": publicModel,
			},
		},
		func(pCtx context.Context, out chan<- netx.StreamChunk) {
			send := func(sc netx.StreamChunk) bool {
				select {
				case out <- sc:
					return true
				case <-pCtx.Done():
					return false
				}
			}

			for _, ev := range tr.StartEvents() {
				if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: false}) {
					return
				}
			}

			sentMeaningful := false
			okEOF := scanUpstreamCore(pCtx, sess.bodyReader, publicModel, c.vault,
				func(chunkBytes []byte, meaningful bool) bool {
					evs, tErr := tr.OnChatChunk(chunkBytes)
					if tErr != nil {
						send(netx.StreamChunk{Err: NewError(502, "upstream_error", tErr.Error())})
						return false
					}
					for i, ev := range evs {
						isM := meaningful && i == len(evs)-1
						if isM {
							sentMeaningful = true
						}
						if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: isM}) {
							return false
						}
					}
					return true
				},
				func(scanErr error) {
					send(netx.StreamChunk{Err: scanErr})
				},
			)
			if !okEOF {
				return
			}

			finishEvs, fErr := tr.FinishEvents()
			if fErr != nil {
				send(netx.StreamChunk{Err: NewError(502, "upstream_error", fErr.Error())})
				return
			}
			for i, ev := range finishEvs {
				isM := !sentMeaningful && i == len(finishEvs)-1
				if !send(netx.StreamChunk{Event: ev.Event, Payload: ev.Data, Meaningful: isM}) {
					return
				}
			}
		},
		nil,
	)

	finalizePhases(phases, outcome.TTFT, outcome.ChunksSent, outcome.HeartbeatsSent)
	if err != nil {
		pe := asProviderError(err)
		if !outcome.HeadersCommitted {
			return phases, false, wrapAttemptAuthError(pe, sess.acc.Access)
		}
		return phases, outcome.HeadersCommitted, pe
	}
	return phases, outcome.HeadersCommitted, nil
}

func finalizePhases(p *netx.PhaseMetrics, ttft time.Duration, chunks int, heartbeats int) {
	if p == nil {
		return
	}
	p.TotalMs = time.Since(p.StartedAt).Milliseconds()
	if ttft > 0 {
		p.TTFTMs = ttft.Milliseconds()
	}
	p.Chunks = chunks
	p.Heartbeats = heartbeats
	if chunks > 1 && p.TotalMs > p.TTFTMs {
		p.TPOTMs = math.Round(float64(p.TotalMs-p.TTFTMs)/float64(chunks-1)*100) / 100
	}
}

func asProviderError(err error) *ProviderError {
	if err == nil {
		return nil
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe
	}
	if errors.Is(err, netx.ErrHeaderTimeout) {
		return NewError(504, "upstream_timeout", err.Error())
	}
	if errors.Is(err, netx.ErrStreamIdleTimeout) {
		return NewError(504, "stream_idle_timeout", err.Error())
	}
	if errors.Is(err, netx.ErrClientCanceled) {
		return NewError(499, "client_closed", "客户端已取消请求")
	}
	return NewError(502, "upstream_error", err.Error())
}

// decodeSSEFrame unwraps QwenWork's nested .body SSE envelope in a single pass and rewrites model name.
func decodeSSEFrame(raw string, publicModel string) (chunk map[string]any, done bool, meaningful bool, finishSeen bool, err error) {
	if raw == "[DONE]" {
		return nil, true, false, false, nil
	}
	var val any
	if err := json.Unmarshal([]byte(raw), &val); err != nil {
		return nil, false, false, false, NewError(502, "upstream_error", "千问办公返回了无效的流式 JSON")
	}
	if pe := ParseUpstreamError(val, 200); pe != nil {
		return nil, false, false, false, pe
	}

	for range 6 {
		m, ok := val.(map[string]any)
		if !ok || m == nil {
			break
		}
		b, hasBody := m["body"]
		if !hasBody || b == nil {
			break
		}
		if s, isStr := b.(string); isStr {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				return nil, false, false, false, nil
			}
			if trimmed == "[DONE]" {
				return nil, true, false, false, nil
			}
			if err := json.Unmarshal([]byte(trimmed), &val); err != nil {
				return nil, false, false, false, NewError(502, "upstream_error", "千问办公返回了无效的响应信封")
			}
		} else {
			val = b
		}
	}

	obj, ok := val.(map[string]any)
	if !ok || len(obj) == 0 {
		return nil, false, false, false, nil
	}
	choices, hasChoices := obj["choices"].([]any)
	_, hasUsage := obj["usage"]
	if !hasChoices && !hasUsage {
		return nil, false, false, false, NewError(502, "upstream_error", "上游响应缺少 choices 或 usage")
	}

	obj["model"] = publicModel
	for _, cRaw := range choices {
		cm, _ := cRaw.(map[string]any)
		if cm == nil {
			continue
		}
		if cm["finish_reason"] != nil {
			finishSeen = true
			meaningful = true
		}
		delta, _ := cm["delta"].(map[string]any)
		if delta == nil {
			delta, _ = cm["message"].(map[string]any)
		}
		if delta != nil {
			for _, k := range []string{"content", "reasoning_content", "reasoning_text", "reasoning", "refusal"} {
				if s, ok := delta[k].(string); ok && s != "" {
					meaningful = true
				}
			}
			if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
				meaningful = true
			}
		}
	}
	return obj, false, meaningful, finishSeen, nil
}

func scanUpstreamCore(
	ctx context.Context,
	r io.Reader,
	publicModel string,
	vault *protocol.ReasoningVault,
	onChunk func(payload []byte, meaningful bool) bool,
	onErr func(err error),
) bool {
	scanner := netx.NewSSEScanner(r, netx.DefaultMaxSSEEventBytes)
	enhancer := protocol.NewStreamEnhancer(vault)
	finished := false
	anyMeaningful := false

	for {
		if ctx.Err() != nil {
			return false
		}
		raw, err := scanner.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			onErr(NewError(502, "upstream_error", err.Error()))
			return false
		}

		chunk, isDone, meaningful, finishSeen, dErr := decodeSSEFrame(raw, publicModel)
		if dErr != nil {
			onErr(dErr)
			return false
		}
		if isDone {
			if !finished {
				onErr(NewError(502, "upstream_error", "千问办公提前结束流，未返回完成标记"))
				return false
			}
			// Stop immediately on [DONE] so trailing gateway transport telemetry frames are ignored
			return true
		}
		if chunk == nil {
			continue
		}
		eMeaningful, eFinishSeen := enhancer.EnhanceChunk(chunk)
		meaningful = meaningful || eMeaningful
		finishSeen = finishSeen || eFinishSeen

		if finishSeen {
			finished = true
		}
		if meaningful {
			anyMeaningful = true
		}
		b, mErr := json.Marshal(chunk)
		if mErr != nil {
			onErr(mErr)
			return false
		}
		if !onChunk(b, meaningful) {
			return false
		}
	}

	if !anyMeaningful || !finished {
		onErr(NewError(502, "upstream_error", "千问办公连接中断，响应未完成"))
		return false
	}
	return true
}

func scanUpstreamSSE(ctx context.Context, r io.Reader, publicModel string, vault *protocol.ReasoningVault, out chan<- netx.StreamChunk) {
	send := func(sc netx.StreamChunk) bool {
		select {
		case out <- sc:
			return true
		case <-ctx.Done():
			return false
		}
	}

	scanUpstreamCore(ctx, r, publicModel, vault,
		func(payload []byte, meaningful bool) bool {
			return send(netx.StreamChunk{Payload: payload, Meaningful: meaningful})
		},
		func(err error) {
			send(netx.StreamChunk{Err: err})
		},
	)
}

func (c *Client) collectNonStream(ctx context.Context, r io.Reader, publicModel string) ([]byte, int, time.Duration, error) {
	start := time.Now()
	ch := make(chan netx.StreamChunk, 16)
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		defer close(ch)
		scanUpstreamSSE(subCtx, r, publicModel, c.vault, ch)
	}()

	type toolCallAcc struct {
		ID       string            `json:"id"`
		Type     string            `json:"type"`
		Function map[string]string `json:"function"`
	}
	type choiceAcc struct {
		Index        int                    `json:"index"`
		Message      map[string]any         `json:"message"`
		ToolCalls    map[int]*toolCallAcc   `json:"-"`
		FinishReason any                    `json:"finish_reason"`
	}

	choices := make(map[int]*choiceAcc)
	var (
		resID       string
		resCreated  int64
		usage       any
		ttft        time.Duration
		chunksCount int
	)

	firstTimeout := time.NewTimer(c.cfg.HeaderTimeout)
	defer firstTimeout.Stop()
	idleTimer := time.NewTimer(c.cfg.StreamIdleTimeout)
	defer idleTimer.Stop()

	meaningfulSeen := false

	for {
		var timeoutCh <-chan time.Time
		if !meaningfulSeen {
			timeoutCh = firstTimeout.C
		} else {
			timeoutCh = idleTimer.C
		}

		select {
		case <-ctx.Done():
			return nil, chunksCount, ttft, NewError(499, "client_closed", "客户端已取消请求")
		case <-timeoutCh:
			if !meaningfulSeen {
				return nil, chunksCount, ttft, NewError(504, "upstream_timeout", fmt.Sprintf("千问办公 %ds 未返回首个有效 Token", int(c.cfg.HeaderTimeout.Seconds())))
			}
			return nil, chunksCount, ttft, NewError(504, "stream_idle_timeout", fmt.Sprintf("千问办公流式 %ds 无数据", int(c.cfg.StreamIdleTimeout.Seconds())))
		case item, ok := <-ch:
			if !ok {
				if !meaningfulSeen {
					return nil, 0, 0, NewError(502, "upstream_error", "上游未返回有效内容")
				}
				goto Assemble
			}
			if item.Err != nil {
				return nil, chunksCount, ttft, asProviderError(item.Err)
			}
			if item.Meaningful {
				if !meaningfulSeen {
					meaningfulSeen = true
					ttft = time.Since(start)
					firstTimeout.Stop()
				}
				chunksCount++
			}
			if meaningfulSeen {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(c.cfg.StreamIdleTimeout)
			}

			var chunk map[string]any
			if err := json.Unmarshal(item.Payload, &chunk); err != nil {
				continue
			}
			if resID == "" {
				resID, _ = chunk["id"].(string)
			}
			if resCreated == 0 {
				resCreated = int64(toInt(chunk["created"]))
			}
			if u := chunk["usage"]; u != nil {
				usage = u
			}
			cList, _ := chunk["choices"].([]any)
			for _, partRaw := range cList {
				part, _ := partRaw.(map[string]any)
				if part == nil {
					continue
				}
				idx := toInt(part["index"])
				acc, exists := choices[idx]
				if !exists {
					acc = &choiceAcc{
						Index:     idx,
						Message:   map[string]any{"role": "assistant", "content": ""},
						ToolCalls: make(map[int]*toolCallAcc),
					}
					choices[idx] = acc
				}
				delta, _ := part["delta"].(map[string]any)
				if delta == nil {
					delta, _ = part["message"].(map[string]any)
				}
				if delta != nil {
					for _, k := range []string{"content", "reasoning_content", "reasoning_text", "refusal"} {
						if s, ok := delta[k].(string); ok {
							prev, _ := acc.Message[k].(string)
							acc.Message[k] = prev + s
						}
					}
					if tcs, ok := delta["tool_calls"].([]any); ok {
						for _, tcRaw := range tcs {
							tc, _ := tcRaw.(map[string]any)
							if tc == nil {
								continue
							}
							tcIdx := toInt(tc["index"])
							target, ok := acc.ToolCalls[tcIdx]
							if !ok {
								target = &toolCallAcc{
									Type:     "function",
									Function: map[string]string{"name": "", "arguments": ""},
								}
								acc.ToolCalls[tcIdx] = target
							}
							if id, ok := tc["id"].(string); ok && id != "" {
								target.ID = id
							}
							if fn, ok := tc["function"].(map[string]any); ok {
								if nm, ok := fn["name"].(string); ok {
									target.Function["name"] += nm
								}
								if args, ok := fn["arguments"].(string); ok {
									target.Function["arguments"] += args
								}
							}
						}
					}
				}
				if fr := part["finish_reason"]; fr != nil {
					acc.FinishReason = fr
				}
			}
		}
	}

Assemble:
	if resID == "" {
		resID = "chatcmpl-" + store.NewUUIDv4()
	}
	if resCreated == 0 {
		resCreated = time.Now().Unix()
	}

	sortedChoices := make([]*choiceAcc, 0, len(choices))
	for _, c := range choices {
		if len(c.ToolCalls) > 0 {
			tcKeys := make([]int, 0, len(c.ToolCalls))
			for k := range c.ToolCalls {
				tcKeys = append(tcKeys, k)
			}
			slices.Sort(tcKeys)
			tcSlice := make([]*toolCallAcc, 0, len(tcKeys))
			for _, k := range tcKeys {
				tc := c.ToolCalls[k]
				tc.Function["arguments"] = protocol.RepairToolArgumentsJSON(tc.Function["arguments"])
				tcSlice = append(tcSlice, tc)
			}
			c.Message["tool_calls"] = tcSlice
			if frStr, ok := c.FinishReason.(string); ok && strings.EqualFold(frStr, "stop") {
				c.FinishReason = "tool_calls"
			}
		}
		sortedChoices = append(sortedChoices, c)
	}
	slices.SortFunc(sortedChoices, func(a, b *choiceAcc) int {
		return cmp.Compare(a.Index, b.Index)
	})

	respObj := map[string]any{
		"id":      resID,
		"object":  "chat.completion",
		"created": resCreated,
		"model":   publicModel,
		"choices": sortedChoices,
	}
	if usage != nil {
		respObj["usage"] = usage
	}
	outBytes, err := json.Marshal(respObj)
	return outBytes, chunksCount, ttft, err
}

func convertJSONEnvelopeToSSE(rawJSON []byte, publicModel string) ([]byte, error) {
	var val any
	if err := json.Unmarshal(rawJSON, &val); err != nil {
		return nil, NewError(502, "upstream_error", "上游返回了无效 JSON")
	}
	if pe := ParseUpstreamError(val, 200); pe != nil {
		return nil, pe
	}
	completion := val
	for range 4 {
		m, ok := completion.(map[string]any)
		if !ok {
			break
		}
		b, exists := m["body"]
		if !exists || b == nil {
			break
		}
		if s, isStr := b.(string); isStr {
			_ = json.Unmarshal([]byte(s), &completion)
		} else {
			completion = b
		}
	}
	compMap, ok := completion.(map[string]any)
	if !ok {
		return nil, NewError(502, "upstream_error", "上游返回了无效的模型响应")
	}
	choices, ok := compMap["choices"].([]any)
	if !ok {
		return nil, NewError(502, "upstream_error", "上游 JSON 响应缺少 choices")
	}
	newChoices := make([]any, 0, len(choices))
	for _, cRaw := range choices {
		cm, _ := cRaw.(map[string]any)
		if cm == nil {
			continue
		}
		cp := make(map[string]any, len(cm))
		for k, v := range cm {
			if k != "message" {
				cp[k] = v
			}
		}
		if msg := cm["message"]; msg != nil {
			cp["delta"] = msg
		}
		if cp["finish_reason"] == nil {
			cp["finish_reason"] = "stop"
		}
		newChoices = append(newChoices, cp)
	}
	compMap["object"] = "chat.completion.chunk"
	compMap["model"] = publicModel
	compMap["choices"] = newChoices
	b, _ := json.Marshal(compMap)
	return append(append([]byte("data: "), b...), []byte("\n\ndata: [DONE]\n\n")...), nil
}
