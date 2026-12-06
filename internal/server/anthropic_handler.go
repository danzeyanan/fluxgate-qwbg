package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/anthropic"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
)

func writeAnthropicError(w http.ResponseWriter, status int, message string, retryAfterSec int) {
	if status <= 0 {
		status = http.StatusBadGateway
	}
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSec))
	}
	b := anthropic.FormatErrorJSON(status, store.Redact(message))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	apiKey, ok := s.store.VerifyRequestKey(r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
	if !ok {
		writeAnthropicError(w, http.StatusUnauthorized, "无效的 API Key", 0)
		return
	}

	// 1. Downstream Token Bucket traffic shaping
	allowed, remaining, retrySec := s.limiter.Allow(apiKey.ID)
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", s.limiter.Limit()))
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
	if !allowed {
		s.metrics.RateLimited.Add(1)
		writeAnthropicError(w, http.StatusTooManyRequests, fmt.Sprintf("请求速率超过令牌桶上限，请 %d 秒后重试", retrySec), retrySec)
		return
	}

	rawReq, err := readJSONBody(r, 32*1024*1024)
	if err != nil {
		var pe *upstream.ProviderError
		if errors.As(err, &pe) {
			s.recordEarlyError("anthropic", apiKey.Name, "", pe.Status, pe.Message)
			writeAnthropicError(w, pe.Status, pe.Message, 0)
			return
		}
		s.recordEarlyError("anthropic", apiKey.Name, "", http.StatusBadRequest, err.Error())
		writeAnthropicError(w, http.StatusBadRequest, err.Error(), 0)
		return
	}

	reqModel, _ := rawReq["model"].(string)
	reqModel = strings.TrimSpace(reqModel)
	spec, suffixHint, routed, found := upstream.RouteModel(reqModel, s.store.GetRouting())
	if !found {
		names := make([]string, 0, len(upstream.Catalog()))
		for _, m := range upstream.Catalog() {
			names = append(names, m.PublicID)
		}
		msg := fmt.Sprintf("模型 %q 不存在，可用模型：%s", reqModel, strings.Join(names, ", "))
		s.recordEarlyError("anthropic", apiKey.Name, reqModel, http.StatusBadRequest, msg)
		writeAnthropicError(w, http.StatusBadRequest, msg, 0)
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
		writeAnthropicError(w, http.StatusTooManyRequests, msg, waitSec)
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

	var (
		phases           *netx.PhaseMetrics
		headersCommitted bool
		execErr          error
	)

	for attempt := range 2 {
		phases, headersCommitted, execErr = s.upstream.ExecuteAnthropic(
			r.Context(),
			w,
			rawReq,
			reqModel,
			spec.PublicID,
			spec.UpstreamKey,
			suffixHint,
		)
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
				s.breaker.ReleaseProbe(spec.UpstreamKey)
				probeDone = true
			}
			s.ringLog.Record(telemetry.LogEntry{
				Type:     "chat_error",
				Protocol: "anthropic",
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
			writeAnthropicError(w, pe.Status, pe.Message, retryAfter)
		}
		return
	}

	s.breaker.RecordSuccess(spec.UpstreamKey)
	probeDone = true
	if phases != nil {
		s.ewma.ObserveSuccess(spec.PublicID, float64(phases.TTFTMs), phases.TPOTMs)
	}
	s.ringLog.Record(telemetry.LogEntry{
		Type:     "chat",
		Protocol: "anthropic",
		KeyName:  apiKey.Name,
		Account:  accLabel,
		Model:    spec.PublicID,
		Stream:   isStream,
		Status:   http.StatusOK,
		Ms:       time.Since(started).Milliseconds(),
		Phases:   phases,
	})
}

func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.store.VerifyRequestKey(r.Header.Get("Authorization"), r.Header.Get("x-api-key")); !ok {
		writeAnthropicError(w, http.StatusUnauthorized, "无效的 API Key", 0)
		return
	}

	rawReq, err := readJSONBody(r, 32*1024*1024)
	if err != nil {
		var pe *upstream.ProviderError
		if errors.As(err, &pe) {
			writeAnthropicError(w, pe.Status, pe.Message, 0)
			return
		}
		writeAnthropicError(w, http.StatusBadRequest, err.Error(), 0)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"input_tokens": anthropic.EstimateCountTokens(rawReq),
	})
}
