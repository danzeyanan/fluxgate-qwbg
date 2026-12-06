package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
)

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.store.VerifyRequestKey(r.Header.Get("Authorization"), r.Header.Get("x-api-key")); !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "无效的 API Key", 0)
		return
	}
	catalog := upstream.Catalog()
	data := make([]map[string]any, 0, len(catalog))
	for _, m := range catalog {
		data = append(data, map[string]any{
			"id":                m.PublicID,
			"object":            "model",
			"created":           0,
			"owned_by":          "fluxgate",
			"name":              m.Name,
			"context_length":    m.ContextLength,
			"max_output_tokens": m.MaxOutputTokens,
			"reasoning":         m.Reasoning,
			"capabilities": map[string]any{
				"reasoning":          m.Reasoning,
				"tool_calling":       true,
				"vision":             true,
				"chat_completions":   true,
				"responses_api":      true,
				"anthropic_messages": true,
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	apiKey, ok := s.store.VerifyRequestKey(r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "无效的 API Key", 0)
		return
	}

	// 1. Downstream Token Bucket traffic shaping
	allowed, remaining, retrySec := s.limiter.Allow(apiKey.ID)
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", s.limiter.Limit()))
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	if !allowed {
		s.metrics.RateLimited.Add(1)
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", fmt.Sprintf("请求速率超过令牌桶上限，请 %d 秒后重试", retrySec), retrySec)
		return
	}

	rawReq, err := readJSONBody(r, 32*1024*1024)
	if err != nil {
		var pe *upstream.ProviderError
		if errors.As(err, &pe) {
			s.recordEarlyError("chat", apiKey.Name, "", pe.Status, pe.Message)
			writeOpenAIError(w, pe.Status, pe.Code, pe.Message, 0)
			return
		}
		s.recordEarlyError("chat", apiKey.Name, "", 400, err.Error())
		writeOpenAIError(w, 400, "invalid_request_error", err.Error(), 0)
		return
	}

	reqModel, _ := rawReq["model"].(string)
	spec, suffixHint, routed, found := upstream.RouteModel(reqModel, s.store.GetRouting())
	if !found {
		names := make([]string, 0, len(upstream.Catalog()))
		for _, m := range upstream.Catalog() {
			names = append(names, m.PublicID)
		}
		msg := fmt.Sprintf("模型 %q 不存在，可用模型：%s", reqModel, strings.Join(names, ", "))
		s.recordEarlyError("chat", apiKey.Name, reqModel, http.StatusBadRequest, msg)
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", msg, 0)
		return
	}
	if routed {
		w.Header().Set("X-FluxGate-Routed-Model", spec.PublicID)
	}

	// 2. Per-model 3-State Circuit Breaker check
	cbAllowed, isProbe, waitSec, cbReason := s.breaker.Allow(spec.UpstreamKey)
	if !cbAllowed {
		msg := fmt.Sprintf("模型 %s 正在限流熔断保护中，约 %d 秒后自动探测恢复（其他模型不受影响）", spec.PublicID, waitSec)
		if cbReason != "" {
			msg += " — " + cbReason
		}
		writeOpenAIError(w, http.StatusTooManyRequests, "insufficient_quota", msg, waitSec)
		return
	}
	probeDone := !isProbe
	if isProbe {
		w.Header().Set("X-FluxGate-Circuit", "half-open-probe")
		defer func() {
			if !probeDone {
				s.breaker.ReleaseProbe(spec.UpstreamKey)
			}
		}()
	}

	s.metrics.TotalRequests.Add(1)
	s.metrics.ActiveStreams.Add(1)
	defer s.metrics.ActiveStreams.Add(-1)

	started := time.Now()
	isStream, _ := rawReq["stream"].(bool)

	// Single-account anti-risk retry rule: ONLY retry once on HTTP 401 (after Singleflight token refresh)
	// before headers are committed. Never hammer upstream on 429 or 5xx.
	var (
		phases           *netx.PhaseMetrics
		headersCommitted bool
		execErr          error
	)

	for attempt := range 2 {
		phases, headersCommitted, execErr = s.upstream.ExecuteChat(r.Context(), w, rawReq, spec.PublicID, spec.UpstreamKey, suffixHint)
		if execErr == nil {
			break
		}
		var pe *upstream.ProviderError
		if errors.As(execErr, &pe) && pe.Status == http.StatusUnauthorized && !headersCommitted && attempt == 0 {
			if _, rErr := s.upstream.RefreshAccountOn401(r.Context(), execErr); rErr == nil {
				continue
			}
		}
		break
	}

	if phases != nil && phases.Heartbeats > 0 {
		s.metrics.HeartbeatsSent.Add(uint64(phases.Heartbeats))
	}

	acc, _ := s.store.GetAccount()
	accLabel := acc.Email
	if accLabel == "" {
		accLabel = acc.UID
	}

	if execErr != nil {
		var pe *upstream.ProviderError
		if !errors.As(execErr, &pe) {
			pe = upstream.NewError(502, "upstream_error", execErr.Error())
		}
		if pe.Status != 499 {
			s.metrics.TotalErrors.Add(1)
			s.ewma.ObserveError(spec.PublicID)
			if pe.Status == 429 || pe.Status >= 500 {
				s.breaker.RecordFailure(spec.UpstreamKey, pe.Status, pe.Message)
				probeDone = true
			} else if isProbe {
				// Release half-open probe lock on client-side 4xx without closing circuit
				s.breaker.ReleaseProbe(spec.UpstreamKey)
				probeDone = true
			}
			s.ringLog.Record(telemetry.LogEntry{
				Type:     "chat_error",
				Protocol: "chat",
				KeyName:  apiKey.Name,
				Account:  accLabel,
				Model:    spec.PublicID,
				Stream:   isStream,
				Status:   pe.Status,
				Ms:       time.Since(started).Milliseconds(),
				Error:    pe.Message,
				Phases:   phases,
			})
		} else if isProbe {
			s.breaker.ReleaseProbe(spec.UpstreamKey)
			probeDone = true
		}

		if !headersCommitted && pe.Status != 499 {
			retryAfter := 0
			if pe.Status == 429 {
				retryAfter = int(s.cfg.ModelCooldown.Seconds())
			}
			writeOpenAIError(w, pe.Status, pe.Code, pe.Message, retryAfter)
		}
		return
	}

	// Success: close circuit breaker & update EWMA latency estimator
	s.breaker.RecordSuccess(spec.UpstreamKey)
	probeDone = true
	if phases != nil {
		s.ewma.ObserveSuccess(spec.PublicID, float64(phases.TTFTMs), phases.TPOTMs)
	}
	s.ringLog.Record(telemetry.LogEntry{
		Type:     "chat",
		Protocol: "chat",
		KeyName:  apiKey.Name,
		Account:  accLabel,
		Model:    spec.PublicID,
		Stream:   isStream,
		Status:   http.StatusOK,
		Ms:       time.Since(started).Milliseconds(),
		Phases:   phases,
	})
}
