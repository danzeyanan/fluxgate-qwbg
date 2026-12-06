package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
)

const (
	accountContextPath = "/api/v1/adapter/user/account-context?include=user,plan,quota,page,data_sharing"
	refreshTokenPath   = "/api/v1/deviceToken/refresh"
	balancePath        = "/api/v1/adapter/user/balance"
	walletsPath        = "/api/v1/adapter/user/wallets"
)

type LoginFlow struct {
	ID        string              `json:"flowId"`
	Verifier  string              `json:"-"`
	Challenge string              `json:"-"`
	Nonce     string              `json:"-"`
	MachineID string              `json:"-"`
	Device    store.DeviceProfile `json:"-"`
	URL       string              `json:"url"`
	CreatedAt time.Time           `json:"-"`
}

func StartPKCELogin(cfg config.Config, machineID string) LoginFlow {
	vBuf := make([]byte, 48)
	_, _ = rand.Read(vBuf)
	verifier := base64.RawURLEncoding.EncodeToString(vBuf)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	nonce := store.NewUUIDv4()
	if machineID == "" {
		machineID = store.NewUUIDv4()
	}

	q := url.Values{}
	q.Set("challenge", challenge)
	q.Set("challenge_method", "S256")
	q.Set("nonce", nonce)
	q.Set("machine_id", machineID)
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURI)

	return LoginFlow{
		ID:        store.NewUUIDv4(),
		Verifier:  verifier,
		Challenge: challenge,
		Nonce:     nonce,
		MachineID: machineID,
		Device:    BuildDeviceProfile(cfg),
		URL:       cfg.GatewayURL + "/device/selectAccounts?" + q.Encode(),
		CreatedAt: time.Now(),
	}
}

func (c *Client) PollPKCELogin(ctx context.Context, flow LoginFlow) (*store.Account, bool, error) {
	q := url.Values{}
	q.Set("nonce", flow.Nonce)
	q.Set("verifier", flow.Verifier)
	q.Set("challenge_method", "S256")

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cfg.GatewayURL+"/api/v1/deviceToken/poll?"+q.Encode(), nil)
	if err != nil {
		return nil, false, err
	}
	for k, v := range ClientHeaders(flow.Device) {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, NewError(502, "upstream_error", "轮询扫码状态失败: "+err.Error())
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	data, err := readUnwrappedJSON(resp)
	if err != nil {
		return nil, false, err
	}
	m, ok := data.(map[string]any)
	if !ok || firstNonEmpty(m["token"], m["device_token"], m["access_token"]) == "" {
		return nil, false, nil
	}
	if n := firstNonEmpty(m["nonce"]); n != "" && n != flow.Nonce {
		return nil, false, NewError(401, "authentication_error", "授权响应 nonce 不匹配，请重新生成链接")
	}
	if ch := firstNonEmpty(m["code_challenge"]); ch != "" && ch != flow.Challenge {
		return nil, false, NewError(401, "authentication_error", "授权响应 challenge 不匹配，请重新生成链接")
	}

	acc, err := c.finishPKCELogin(ctx, flow, m)
	if err != nil {
		return nil, false, err
	}
	return &acc, true, nil
}

func (c *Client) finishPKCELogin(ctx context.Context, flow LoginFlow, tokens map[string]any) (store.Account, error) {
	acc, err := applyTokens(store.Account{
		MachineID: flow.MachineID,
		Device:    flow.Device,
		Status:    "ok",
	}, tokens)
	if err != nil {
		return store.Account{}, err
	}

	ctxData, err := c.fetchAccountContext(ctx, acc)
	if err != nil {
		var pe *ProviderError
		// Fall back to JWT claims if account-context returns 401/403 immediately after login
		if pe, _ = err.(*ProviderError); pe != nil && (pe.Status == 401 || pe.Status == 403) {
			ctxData = map[string]any{"user": parseJWTUser(acc.Access)}
		} else {
			return store.Account{}, err
		}
	}

	userMap, _ := ctxData["user"].(map[string]any)
	uid := firstNonEmpty(userMap["id"], userMap["uid"], tokens["user_id"])
	if uid == "" {
		jwtU := parseJWTUser(acc.Access)
		uid = firstNonEmpty(jwtU["id"])
	}
	if uid == "" {
		return store.Account{}, NewError(502, "upstream_error", "上游未返回账号 UID，本次授权未保存")
	}

	acc.UID = uid
	acc.Email = firstNonEmpty(userMap["email"])
	acc.Name = firstNonEmpty(userMap["name"], userMap["username"], tokens["user_name"])
	acc.OrganizationID = extractOrganizationID(userMap, acc.Access)
	if planMap, ok := ctxData["plan"].(map[string]any); ok {
		acc.Plan = firstNonEmpty(planMap["name"])
	}
	_ = c.enrichQuotaAndWallet(ctx, &acc, ctxData)
	return acc, nil
}

// RefreshAccountSingleflight coalesces concurrent token & quota refreshes into a single upstream round-trip.
func (c *Client) RefreshAccountSingleflight(ctx context.Context, force bool) (store.Account, error) {
	returnVal, _, err := c.refreshSF.Do("single-account-refresh", func() (store.Account, error) {
		acc, ok := c.store.GetAccount()
		if !ok {
			return store.Account{}, NewError(503, "no_account", "尚未绑定千问办公账号，请先在控制台完成扫码授权")
		}
		acc.Device = BuildDeviceProfile(c.cfg)
		if acc.MachineID == "" {
			acc.MachineID = c.store.MachineID()
		}

		nowMs := time.Now().UnixMilli()
		needsTokenRenew := force || (acc.AccessExpires > 0 && acc.AccessExpires-nowMs < 5*60*1000)
		if needsTokenRenew && acc.Refresh != "" {
			renewed, err := c.renewTokens(ctx, acc)
			if err != nil {
				return store.Account{}, err
			}
			acc = renewed
		}

		// Fetch account-context, balance, and wallets concurrently in 1 RTT instead of 3 sequential calls!
		var (
			wg      sync.WaitGroup
			ctxData map[string]any
			ctxErr  error
			bal     *store.BalanceInfo
			wallets []store.WalletItem
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			ctxData, ctxErr = c.fetchAccountContext(ctx, acc)
		}()
		go func() {
			defer wg.Done()
			bal = c.fetchBalance(ctx, acc)
		}()
		go func() {
			defer wg.Done()
			wallets = c.fetchWallets(ctx, acc)
		}()
		wg.Wait()

		if ctxErr != nil {
			// If access token was rejected and we hadn't renewed yet, try one token renewal
			if !needsTokenRenew && acc.Refresh != "" {
				if renewed, rErr := c.renewTokens(ctx, acc); rErr == nil {
					acc = renewed
					ctxData, ctxErr = c.fetchAccountContext(ctx, acc)
				}
			}
		}
		if ctxErr != nil {
			return store.Account{}, ctxErr
		}

		_ = c.enrichQuotaAndWallet(ctx, &acc, ctxData)
		if bal != nil {
			acc.Balance = bal
		}
		if wallets != nil {
			acc.Wallets = wallets
		}
		acc.LastRefresh = time.Now().UnixMilli()
		if err := c.store.SetAccount(acc); err != nil {
			return acc, err
		}
		return acc, nil
	})
	return returnVal, err
}

func (c *Client) renewTokens(ctx context.Context, acc store.Account) (store.Account, error) {
	if !isEnterpriseAccount(acc) {
		return c.doRefreshRequest(ctx, acc, map[string]string{
			"refresh_token": acc.Refresh,
			"target":        "c",
		})
	}

	// Enterprise accounts must NOT hardcode target="c", which downgrades them to personal free quota.
	// Try omitting target first to preserve the original enterprise scope, then fall back to target="b".
	next, err := c.doRefreshRequest(ctx, acc, map[string]string{
		"refresh_token": acc.Refresh,
	})
	if err == nil && isEnterpriseClaims(ParseJWTClaims(next.Access)) {
		return next, nil
	}
	bNext, bErr := c.doRefreshRequest(ctx, acc, map[string]string{
		"refresh_token": acc.Refresh,
		"target":        "b",
	})
	if bErr == nil && isEnterpriseClaims(ParseJWTClaims(bNext.Access)) {
		return bNext, nil
	}
	if err == nil {
		return next, nil
	}
	if bErr == nil {
		return bNext, nil
	}
	return acc, err
}

func (c *Client) doRefreshRequest(ctx context.Context, acc store.Account, body map[string]string) (store.Account, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.cfg.GatewayURL+refreshTokenPath, bytes.NewReader(payload))
	if err != nil {
		return acc, err
	}
	for k, v := range ClientHeaders(acc.Device) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return acc, NewError(502, "upstream_error", "刷新令牌网络失败: "+err.Error())
	}
	defer resp.Body.Close()

	data, err := readUnwrappedJSON(resp)
	if err != nil {
		return acc, err
	}
	m, ok := data.(map[string]any)
	if !ok {
		return acc, NewError(502, "upstream_error", "刷新令牌返回格式异常")
	}
	return applyTokens(acc, m)
}

func (c *Client) fetchAccountContext(ctx context.Context, acc store.Account) (map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cfg.GatewayURL+accountContextPath, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range ClientHeaders(acc.Device) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+acc.Access)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, NewError(502, "upstream_error", "拉取账号信息失败: "+err.Error())
	}
	defer resp.Body.Close()

	data, err := readUnwrappedJSON(resp)
	if err != nil {
		return nil, err
	}
	m, ok := data.(map[string]any)
	if !ok {
		return nil, NewError(502, "upstream_error", "上游返回了无效的账号上下文")
	}
	return m, nil
}

func (c *Client) fetchBalance(ctx context.Context, acc store.Account) *store.BalanceInfo {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cfg.GatewayURL+balancePath, nil)
	if err != nil {
		return nil
	}
	for k, v := range ClientHeaders(acc.Device) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+acc.Access)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := readUnwrappedJSON(resp)
	if err != nil {
		return nil
	}
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	return &store.BalanceInfo{
		Balance: numPtr(m["balance"]),
		Freeze:  numPtr(m["freeze_credit"]),
	}
}

func (c *Client) fetchWallets(ctx context.Context, acc store.Account) []store.WalletItem {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.cfg.GatewayURL+walletsPath, nil)
	if err != nil {
		return nil
	}
	for k, v := range ClientHeaders(acc.Device) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+acc.Access)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	data, err := readUnwrappedJSON(resp)
	if err != nil {
		return nil
	}
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	aw, _ := m["active_wallets"].(map[string]any)
	rawList, _ := aw["wallets"].([]any)
	out := make([]store.WalletItem, 0, len(rawList))
	for _, item := range rawList {
		wm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, store.WalletItem{
			Balance: numPtr(wm["balance"]),
			ValidTo: firstNonEmpty(wm["valid_to"]),
			Kind:    firstNonEmpty(wm["wallet_type"], wm["type"]),
		})
	}
	return out
}

func (c *Client) enrichQuotaAndWallet(_ context.Context, acc *store.Account, ctxData map[string]any) error {
	if userMap, ok := ctxData["user"].(map[string]any); ok {
		if orgID := extractOrganizationID(userMap, acc.Access); orgID != "" {
			acc.OrganizationID = orgID
		}
	} else if acc.OrganizationID == "" {
		if orgID := extractOrganizationID(nil, acc.Access); orgID != "" {
			acc.OrganizationID = orgID
		}
	}
	if planMap, ok := ctxData["plan"].(map[string]any); ok {
		if p := firstNonEmpty(planMap["name"]); p != "" {
			acc.Plan = p
		}
	}
	qMap, _ := ctxData["quota"].(map[string]any)
	rem := numPtr(qMap["remaining"])
	tot := numPtr(qMap["total"])
	used := numPtr(qMap["used"])
	exceeded, _ := qMap["exceeded"].(bool)
	if rem != nil && *rem <= 0 {
		exceeded = true
	}
	acc.Quota = &store.QuotaInfo{
		Remaining: rem,
		Total:     tot,
		Used:      used,
		Exceeded:  exceeded,
	}
	if exceeded {
		acc.Status = "quota_exhausted"
	} else {
		acc.Status = "ok"
	}
	return nil
}

func applyTokens(prev store.Account, tokens map[string]any) (store.Account, error) {
	access := firstNonEmpty(tokens["device_token"], tokens["token"], tokens["access_token"])
	refresh := firstNonEmpty(tokens["refresh_token"])
	if access == "" || refresh == "" {
		return prev, NewError(401, "authentication_error", "授权响应缺少访问令牌或刷新令牌")
	}
	nowMs := time.Now().UnixMilli()
	prev.Access = access
	prev.Refresh = refresh
	prev.AccessExpires = parseExpiryMs(tokens, "", nowMs)
	prev.RefreshExpires = parseExpiryMs(tokens, "refresh_token_", nowMs)
	if prev.AccessExpires == 0 {
		if exp := parseJWTExpMs(access); exp > 0 {
			prev.AccessExpires = exp
		}
	}
	if orgID := extractOrganizationID(nil, access); orgID != "" {
		prev.OrganizationID = orgID
	}
	return prev, nil
}

func extractOrganizationID(userMap map[string]any, accessJWT string) string {
	if userMap != nil {
		if direct := firstNonEmpty(userMap["organization_id"], userMap["orgId"]); direct != "" {
			return direct
		}
		if orgMap, ok := userMap["organization"].(map[string]any); ok && orgMap != nil {
			if id := firstNonEmpty(orgMap["id"], orgMap["org_id"]); id != "" {
				return id
			}
		}
	}
	claims := ParseJWTClaims(accessJWT)
	return firstNonEmpty(claims["biz_org_id"], claims["org_id"], claims["organization_id"])
}

func isEnterpriseClaims(claims map[string]any) bool {
	if claims == nil {
		return false
	}
	if isBiz, ok := claims["is_biz"].(bool); ok && isBiz {
		return true
	}
	if firstNonEmpty(claims["biz_org_id"], claims["org_id"], claims["organization_id"]) != "" {
		return true
	}
	return strings.EqualFold(firstNonEmpty(claims["org_type"], claims["biz_org_type"]), "enterprise")
}

func isEnterpriseAccount(acc store.Account) bool {
	if strings.TrimSpace(acc.OrganizationID) != "" {
		return true
	}
	if strings.Contains(acc.Plan, "企业") {
		return true
	}
	return isEnterpriseClaims(ParseJWTClaims(acc.Access))
}

func parseExpiryMs(m map[string]any, prefix string, nowMs int64) int64 {
	if rawAt := m[prefix+"expires_at"]; rawAt != nil {
		switch v := rawAt.(type) {
		case float64:
			if v > 1e12 {
				return int64(v)
			}
			return int64(v * 1000)
		case string:
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return t.UnixMilli()
			}
		}
	}
	if rawIn, ok := m[prefix+"expires_in"].(float64); ok && rawIn > 0 {
		return nowMs + int64(rawIn*1000)
	}
	return 0
}

func ParseJWTClaims(jwt string) map[string]any {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return map[string]any{}
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return map[string]any{}
	}
	return m
}

func parseJWTUser(jwt string) map[string]any {
	m := ParseJWTClaims(jwt)
	return map[string]any{
		"id":    firstNonEmpty(m["user_id"], m["sub"]),
		"email": firstNonEmpty(m["email"], m["preferred_username"]),
		"name":  firstNonEmpty(m["name"]),
	}
}

func parseJWTExpMs(jwt string) int64 {
	m := ParseJWTClaims(jwt)
	if exp, ok := m["exp"].(float64); ok && exp > 0 {
		return int64(exp * 1000)
	}
	return 0
}

func numPtr(v any) *float64 {
	if f, ok := v.(float64); ok {
		return &f
	}
	return nil
}

func readUnwrappedJSON(resp *http.Response) (any, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if err != nil {
		return nil, NewError(502, "upstream_error", "读取上游响应失败: "+err.Error())
	}
	if len(raw) > 2*1024*1024 {
		return nil, NewError(502, "upstream_error", "上游 JSON 响应超过 2MB 限制")
	}
	var val any
	if err := json.Unmarshal(raw, &val); err != nil {
		st := resp.StatusCode
		if st < 400 {
			st = 502
		}
		return nil, NewError(st, "upstream_error", "上游返回了无法解析的 JSON")
	}
	if pe := ParseUpstreamError(val, resp.StatusCode); pe != nil {
		return nil, pe
	}
	for range 4 {
		m, ok := val.(map[string]any)
		if !ok {
			break
		}
		d, exists := m["data"]
		if !exists || d == nil {
			break
		}
		val = d
	}
	return val, nil
}
