package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
	"github.com/danzeyanan/fluxgate-qwbg/internal/telemetry"
	"github.com/danzeyanan/fluxgate-qwbg/internal/upstream"
)

const loginFlowTTL = 10 * time.Minute

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || host == "" {
		return "local"
	}
	return host
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if locked, retrySec := s.panelAuth.CheckLock(ip); locked {
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": "登录失败次数过多，请稍后再试",
		})
		return
	}
	body, err := readJSONBody(r, 64*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效请求"})
		return
	}
	pw, _ := body["password"].(string)
	if !s.panelAuth.Verify(pw) {
		locked, retrySec := s.panelAuth.RecordFailure(ip)
		time.Sleep(250 * time.Millisecond)
		if locked {
			w.Header().Set("Retry-After", strconv.Itoa(retrySec))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "失败次数超限，已临时锁定 15 分钟"})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "密码不正确"})
		return
	}
	s.panelAuth.ResetFailures(ip)
	tok, expSec := s.panelAuth.IssueSession()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"token":     tok,
		"expiresIn": expSec,
	})
}

func (s *Server) handleAdminBoot(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 16*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效请求"})
		return
	}
	boot, _ := body["boot"].(string)
	tok, expSec, ok := s.panelAuth.ExchangeBootToken(boot)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "一次性免密链接无效或已过期，请使用控制台密码登录"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"token":     tok,
		"expiresIn": expSec,
	})
}

func (s *Server) handleAdminSession(w http.ResponseWriter, r *http.Request) {
	tok := extractBearer(r.Header.Get("Authorization"))
	ok := store.ConstantTimeEqual(tok, s.store.AdminToken()) || s.panelAuth.CheckSession(tok)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	tok := extractBearer(r.Header.Get("Authorization"))
	s.panelAuth.RevokeSession(tok)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 64*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效请求"})
		return
	}
	cur, _ := body["current"].(string)
	next, _ := body["next"].(string)
	if !s.panelAuth.Verify(cur) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "当前密码不正确"})
		return
	}
	if len(next) < 6 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "新密码至少 6 位"})
		return
	}
	if err := s.panelAuth.SetPassword(next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	tok, exp := s.panelAuth.IssueSession()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": tok, "expiresIn": exp})
}

func (s *Server) handleAdminState(w http.ResponseWriter, _ *http.Request) {
	var pubAcc *store.PublicAccount
	if acc, ok := s.store.GetAccount(); ok {
		p := acc.Public()
		pubAcc = &p
	}
	keys := s.store.ListKeys(true)
	var totalKeyReqs uint64
	for _, k := range keys {
		totalKeyReqs += k.Requests
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"runtime": map[string]any{
			"signer":              s.upstream.SignerInfo(),
			"host":                s.cfg.Host,
			"port":                s.cfg.Port,
			"clientVersion":       s.cfg.ClientVersion,
			"releaseVersion":      s.cfg.ReleaseVersion,
			"headerTimeoutMs":     s.cfg.HeaderTimeout.Milliseconds(),
			"earlyKeepaliveMs":    s.cfg.EarlyKeepaliveDelay.Milliseconds(),
			"keepaliveIntervalMs": s.cfg.KeepaliveInterval.Milliseconds(),
			"streamIdleMs":        s.cfg.StreamIdleTimeout.Milliseconds(),
			"rateLimitRps":        s.cfg.RateLimitRPS,
			"rateLimitBurst":      s.cfg.RateLimitBurst,
		},
		"account":     pubAcc,
		"keys":        keys,
		"models":      upstream.Catalog(),
		"routing":     s.store.GetRouting(),
		"keyRequests": totalKeyReqs,
	})
}

func (s *Server) handleAdminStats(w http.ResponseWriter, _ *http.Request) {
	summary := s.metrics.BuildSummary(
		s.ringLog,
		s.transport.Tracker.Stats(),
		s.transport.DNSCache.Stats(),
		s.breaker.Snapshot(),
		s.ewma.Snapshot(),
		s.upstream.SingleflightSaved(),
	)
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 500 {
		n = 80
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logs": s.ringLog.Recent(n),
	})
}

func (s *Server) sweepFlowsLocked() {
	now := time.Now()
	for id, f := range s.flows {
		if now.Sub(f.CreatedAt) > loginFlowTTL {
			delete(s.flows, id)
		}
	}
}

func (s *Server) handleOAuthStart(w http.ResponseWriter, _ *http.Request) {
	if !s.upstream.SignerInfo().OK {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": s.upstream.SignerInfo().Error})
		return
	}
	flow := upstream.StartPKCELogin(s.cfg, s.store.MachineID())
	s.flowsMu.Lock()
	s.sweepFlowsLocked()
	s.flows[flow.ID] = flow
	s.flowsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"flowId":    flow.ID,
		"url":       flow.URL,
		"expiresIn": 300,
	})
}

func (s *Server) handleOAuthPoll(w http.ResponseWriter, r *http.Request) {
	flowID := strings.TrimSpace(r.URL.Query().Get("flowId"))
	s.flowsMu.Lock()
	s.sweepFlowsLocked()
	flow, ok := s.flows[flowID]
	s.flowsMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "扫码会话不存在或已过期，请重新生成"})
		return
	}

	acc, done, err := s.upstream.PollPKCELogin(r.Context(), flow)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": store.Redact(err.Error())})
		return
	}
	if !done {
		writeJSON(w, http.StatusOK, map[string]any{"status": "pending"})
		return
	}

	s.flowsMu.Lock()
	delete(s.flows, flowID)
	s.flowsMu.Unlock()

	if err := s.store.SetAccount(*acc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if refreshed, rErr := s.upstream.RefreshAccountSingleflight(r.Context(), false); rErr == nil {
		acc = &refreshed
	}
	s.ringLog.Record(telemetry.LogEntry{
		Type:    "auth",
		Account: acc.Email,
		Status:  200,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"account": acc.Public(),
	})
}

func (s *Server) handleAccountRefresh(w http.ResponseWriter, r *http.Request) {
	acc, err := s.upstream.RefreshAccountSingleflight(r.Context(), false)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": store.Redact(err.Error())})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Public()})
}

func (s *Server) handleAccountImport(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 256*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	access, _ := body["access"].(string)
	access = strings.TrimSpace(access)
	if access == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "缺少 access token"})
		return
	}
	refresh, _ := body["refresh"].(string)
	uid, _ := body["uid"].(string)
	email, _ := body["email"].(string)
	name, _ := body["name"].(string)
	machineID, _ := body["machineId"].(string)

	claims := upstream.ParseJWTClaims(access)
	if uid == "" {
		if sub, ok := claims["user_id"].(string); ok && sub != "" {
			uid = sub
		} else if sub, ok := claims["sub"].(string); ok {
			uid = sub
		}
	}
	if uid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无法从 JWT 解析 uid，请显式填写 uid"})
		return
	}
	var accessExp int64
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		accessExp = int64(exp * 1000)
	}
	if machineID == "" {
		machineID = s.store.MachineID()
	}

	orgID, _ := claims["biz_org_id"].(string)
	if orgID == "" {
		orgID, _ = claims["org_id"].(string)
	}

	acc := store.Account{
		UID:            uid,
		Email:          email,
		Name:           name,
		OrganizationID: strings.TrimSpace(orgID),
		Access:         access,
		Refresh:       strings.TrimSpace(refresh),
		AccessExpires: accessExp,
		MachineID:     strings.TrimSpace(machineID),
		Device:        upstream.BuildDeviceProfile(s.cfg),
		Status:        "ok",
	}
	if err := s.store.SetAccount(acc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if refreshed, rErr := s.upstream.RefreshAccountSingleflight(r.Context(), false); rErr == nil {
		acc = refreshed
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc.Public()})
}

func (s *Server) handleAccountDelete(w http.ResponseWriter, _ *http.Request) {
	if err := s.store.ClearAccount(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleKeysUpsert(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 64*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if id, ok := body["id"].(string); ok && id != "" {
		var namePtr *string
		if nm, ok := body["name"].(string); ok {
			namePtr = &nm
		}
		var disPtr *bool
		if d, ok := body["disabled"].(bool); ok {
			disPtr = &d
		}
		if err := s.store.UpdateKey(id, namePtr, disPtr); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	name, _ := body["name"].(string)
	item, err := s.store.CreateKey(name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key":  item.Key,
		"item": item.Masked(),
	})
}

func (s *Server) handleKeysReveal(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 16*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	id, _ := body["id"].(string)
	item, ok := s.store.GetKeyByID(strings.TrimSpace(id))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "令牌不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":  item.ID,
		"key": item.Key,
	})
}

func (s *Server) handleKeysDelete(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 64*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	id, _ := body["id"].(string)
	if err := s.store.DeleteKey(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRoutingUpdate(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 128*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	next := s.store.GetRouting()

	if proRaw, ok := body["defaultProModel"].(string); ok && strings.TrimSpace(proRaw) != "" {
		spec, hint, valid := upstream.ResolveModelWithHint(proRaw)
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的主力底座模型: " + proRaw})
			return
		}
		if hint != "" {
			next.DefaultProModel = spec.PublicID + ":" + hint
		} else {
			next.DefaultProModel = spec.PublicID
		}
	}

	if fastRaw, ok := body["defaultFastModel"].(string); ok && strings.TrimSpace(fastRaw) != "" {
		spec, hint, valid := upstream.ResolveModelWithHint(fastRaw)
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的轻量极速模型: " + fastRaw})
			return
		}
		if hint != "" {
			next.DefaultFastModel = spec.PublicID + ":" + hint
		} else {
			next.DefaultFastModel = spec.PublicID
		}
	}

	if dis, ok := body["fastModelDisableThinking"].(bool); ok {
		next.FastModelDisableThinking = dis
	}

	if aliasesRaw, exists := body["customAliases"]; exists && aliasesRaw != nil {
		aliasMap, ok := aliasesRaw.(map[string]any)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "customAliases 必须是键值对象"})
			return
		}
		cleaned := make(map[string]string, len(aliasMap))
		for k, v := range aliasMap {
			aliasKey := strings.ToLower(strings.TrimSpace(k))
			targetStr, _ := v.(string)
			targetStr = strings.TrimSpace(targetStr)
			if aliasKey == "" || targetStr == "" {
				continue
			}
			spec, hint, valid := upstream.ResolveModelWithHint(targetStr)
			if !valid {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "自定义别名 " + aliasKey + " 指向未知模型: " + targetStr})
				return
			}
			if hint != "" {
				cleaned[aliasKey] = spec.PublicID + ":" + hint
			} else {
				cleaned[aliasKey] = spec.PublicID
			}
		}
		next.CustomAliases = cleaned
	}

	if err := s.store.UpdateRouting(next); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"routing": s.store.GetRouting(),
	})
}

func (s *Server) handleProbeTest(w http.ResponseWriter, r *http.Request) {
	body, err := readJSONBody(r, 128*1024)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	modelIn, _ := body["model"].(string)
	if modelIn == "" {
		modelIn = "deepseek-flash"
	}
	prompt, _ := body["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		prompt = "用一句话回答：TCP 流量控制和拥塞控制的核心区别是什么？"
	}
	effort, _ := body["reasoning_effort"].(string)
	protoRaw, _ := body["protocol"].(string)
	proto := "chat"
	switch strings.ToLower(strings.TrimSpace(protoRaw)) {
	case "responses":
		proto = "responses"
	case "anthropic":
		proto = "anthropic"
	}

	spec, suffixHint, _, ok := upstream.RouteModel(modelIn, s.store.GetRouting())
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未知模型: " + modelIn})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.HeaderTimeout)
	defer cancel()

	rec := httptest.NewRecorder()
	t0 := time.Now()
	var (
		phases  *netx.PhaseMetrics
		execErr error
	)
	switch proto {
	case "responses":
		reqMap := map[string]any{
			"model":             spec.PublicID,
			"input":             prompt,
			"max_output_tokens": 512,
			"stream":            false,
		}
		if effort != "" {
			reqMap["reasoning"] = map[string]any{"effort": effort}
		}
		phases, _, execErr = s.upstream.ExecuteResponses(ctx, rec, reqMap, spec.PublicID, spec.UpstreamKey, suffixHint)
	case "anthropic":
		reqMap := map[string]any{
			"model":      spec.PublicID,
			"max_tokens": 512,
			"messages":   []any{map[string]any{"role": "user", "content": prompt}},
			"stream":     false,
		}
		switch strings.ToLower(strings.TrimSpace(effort)) {
		case "none", "off":
			reqMap["thinking"] = map[string]any{"type": "disabled"}
		case "low":
			reqMap["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 2048}
		case "medium":
			reqMap["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 8192}
		case "high", "xhigh":
			reqMap["thinking"] = map[string]any{"type": "enabled", "budget_tokens": 16000}
		}
		phases, _, execErr = s.upstream.ExecuteAnthropic(ctx, rec, reqMap, spec.PublicID, spec.PublicID, spec.UpstreamKey, suffixHint)
	default:
		reqMap := map[string]any{
			"model":      spec.PublicID,
			"messages":   []any{map[string]any{"role": "user", "content": prompt}},
			"max_tokens": 512,
			"stream":     false,
		}
		if effort != "" {
			reqMap["reasoning_effort"] = effort
		}
		phases, _, execErr = s.upstream.ExecuteChat(ctx, rec, reqMap, spec.PublicID, spec.UpstreamKey, suffixHint)
	}
	elapsedMs := time.Since(t0).Milliseconds()

	if execErr != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       false,
			"protocol": proto,
			"model":    spec.PublicID,
			"ms":       elapsedMs,
			"error":    store.Redact(execErr.Error()),
			"phases":   phases,
		})
		return
	}

	var parsed map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &parsed)
	var textOut, reasoningOut string
	switch proto {
	case "responses":
		if outputs, ok := parsed["output"].([]any); ok {
			var rParts, tParts []string
			for _, itemRaw := range outputs {
				item, _ := itemRaw.(map[string]any)
				if item == nil {
					continue
				}
				switch item["type"] {
				case "reasoning":
					if summaries, ok := item["summary"].([]any); ok {
						for _, sRaw := range summaries {
							if sm, ok := sRaw.(map[string]any); ok {
								if t, ok := sm["text"].(string); ok && t != "" {
									rParts = append(rParts, t)
								}
							}
						}
					}
				case "message":
					if contents, ok := item["content"].([]any); ok {
						for _, cRaw := range contents {
							if cm, ok := cRaw.(map[string]any); ok {
								if t, ok := cm["text"].(string); ok && t != "" {
									tParts = append(tParts, t)
								}
							}
						}
					}
				}
			}
			reasoningOut = strings.Join(rParts, "\n\n")
			textOut = strings.Join(tParts, "\n")
		}
		if textOut == "" {
			textOut, _ = parsed["output_text"].(string)
		}
	case "anthropic":
		if blocks, ok := parsed["content"].([]any); ok {
			var rParts, tParts []string
			for _, bRaw := range blocks {
				bm, _ := bRaw.(map[string]any)
				if bm == nil {
					continue
				}
				switch bm["type"] {
				case "thinking":
					if t, ok := bm["thinking"].(string); ok && t != "" {
						rParts = append(rParts, t)
					}
				case "text":
					if t, ok := bm["text"].(string); ok && t != "" {
						tParts = append(tParts, t)
					}
				}
			}
			reasoningOut = strings.Join(rParts, "\n\n")
			textOut = strings.Join(tParts, "\n")
		}
	default:
		if choices, ok := parsed["choices"].([]any); ok && len(choices) > 0 {
			cm, _ := choices[0].(map[string]any)
			msg, _ := cm["message"].(map[string]any)
			textOut, _ = msg["content"].(string)
			reasoningOut, _ = msg["reasoning_content"].(string)
			if reasoningOut == "" {
				reasoningOut, _ = msg["reasoning_text"].(string)
			}
		}
	}

	s.breaker.RecordSuccess(spec.UpstreamKey)
	if phases != nil {
		s.ewma.ObserveSuccess(spec.PublicID, float64(phases.TTFTMs), phases.TPOTMs)
	}
	s.ringLog.Record(telemetry.LogEntry{
		Type:     "chat",
		Protocol: proto,
		KeyName:  "console-probe",
		Model:    spec.PublicID,
		Stream:   false,
		Status:   200,
		Ms:       elapsedMs,
		Phases:   phases,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"protocol":  proto,
		"model":     spec.PublicID,
		"upstream":  spec.UpstreamKey,
		"ms":        elapsedMs,
		"text":      textOut,
		"reasoning": reasoningOut,
		"phases":    phases,
	})
}
