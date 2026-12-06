package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danzeyanan/fluxgate-qwbg/internal/config"
	"github.com/danzeyanan/fluxgate-qwbg/internal/netx"
	"github.com/danzeyanan/fluxgate-qwbg/internal/store"
)

func makeTestJWT(claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	b, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(b)
	return hdr + "." + payload + ".sig"
}

func TestEnterpriseRefreshPreservesOrgAndOmitsPersonalTarget(t *testing.T) {
	var seenTargets []string
	entOrgID := "2a4dfc13-1c81-5c7a-9420-66b5d37ae376"
	entAccess := makeTestJWT(map[string]any{
		"user_id":    "u-ent",
		"is_biz":     true,
		"biz_org_id": entOrgID,
		"org_type":   "enterprise",
		"exp":        float64(time.Now().Add(time.Hour).Unix()),
	})

	mockUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case refreshTokenPath:
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenTargets = append(seenTargets, req["target"])
			if req["target"] == "c" {
				// Simulate downgrade bug if target=c were sent
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":         makeTestJWT(map[string]any{"user_id": "u-ent", "is_biz": false}),
					"refresh_token": "ory_rt_personal",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":         entAccess,
				"refresh_token": "ory_rt_ent_2",
				"expires_in":    3600,
			})
		case "/api/v1/adapter/user/account-context":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"id":     "u-ent",
					"is_biz": true,
					"organization": map[string]any{
						"id":   entOrgID,
						"type": "enterprise",
					},
				},
				"plan":  map[string]any{"name": "企业基础版"},
				"quota": map[string]any{"total": 2000.0, "used": 100.0, "remaining": 1900.0},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUp.Close()

	cfg := config.Load()
	cfg.GatewayURL = mockUp.URL
	st, err := store.NewStateStore(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	acc := store.Account{
		UID:           "u-ent",
		Access:        entAccess,
		Refresh:       "ory_rt_ent_1",
		AccessExpires: time.Now().Add(1 * time.Minute).UnixMilli(),
		Plan:          "企业基础版",
		Status:        "ok",
	}
	if err := st.SetAccount(acc); err != nil {
		t.Fatal(err)
	}

	tb := netx.NewTransportBundle(time.Minute)
	defer tb.Transport.CloseIdleConnections()
	client := NewClient(cfg, tb, nil, st)

	got, err := client.RefreshAccountSingleflight(context.Background(), true)
	if err != nil {
		t.Fatalf("RefreshAccountSingleflight failed: %v", err)
	}
	if len(seenTargets) != 1 || seenTargets[0] != "" {
		t.Fatalf("expected enterprise refresh to omit target, got targets=%v", seenTargets)
	}
	if got.OrganizationID != entOrgID {
		t.Fatalf("expected OrganizationID=%q, got %q", entOrgID, got.OrganizationID)
	}
	if got.Plan != "企业基础版" || got.Quota == nil || got.Quota.Total == nil || *got.Quota.Total != 2000 {
		t.Fatalf("enterprise plan/quota unexpectedly lost: plan=%q quota=%+v", got.Plan, got.Quota)
	}
}

func TestModelCatalogIncludesStep5AndHidesRestrictedModels(t *testing.T) {
	hasStep5 := false
	for _, m := range Catalog() {
		if m.PublicID == "step-5" {
			hasStep5 = true
		}
		if m.PublicID == "qwen3.6-plus" || m.PublicID == "step-5-preview" || m.PublicID == "qwenwork-enterprise" {
			t.Fatalf("restricted 403 model %q should not be listed in public Catalog()", m.PublicID)
		}
	}
	if !hasStep5 {
		t.Fatalf("expected step-5 in public Catalog()")
	}
	if _, _, ok := ResolveModelWithHint("step-5"); !ok {
		t.Fatalf("expected step-5 resolvable")
	}
	if _, _, ok := ResolveModelWithHint("qwenwork-enterprise"); !ok {
		t.Fatalf("expected restricted legacy alias qwenwork-enterprise still resolvable when explicitly requested")
	}
}
