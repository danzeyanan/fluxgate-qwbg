package store

import "testing"

func TestEnsureDefaultKeyIdempotent(t *testing.T) {
	st, err := NewStateStore(t.TempDir(), "", "")
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	k1, created1, err := st.EnsureDefaultKey("default")
	if err != nil {
		t.Fatalf("EnsureDefaultKey #1: %v", err)
	}
	if !created1 || k1.Key == "" {
		t.Fatalf("expected default key created, got created=%v key=%q", created1, k1.Key)
	}

	k2, created2, err := st.EnsureDefaultKey("default")
	if err != nil {
		t.Fatalf("EnsureDefaultKey #2: %v", err)
	}
	if created2 || k2.Key != k1.Key {
		t.Fatalf("expected existing key reused without creating another, got created=%v key=%q", created2, k2.Key)
	}
}

func TestPanelBootTokenSingleUse(t *testing.T) {
	pa, err := NewPanelAuth(t.TempDir(), "")
	if err != nil {
		t.Fatalf("NewPanelAuth: %v", err)
	}

	boot := pa.IssueBootToken()
	if boot == "" {
		t.Fatalf("expected non-empty boot token")
	}

	sess, ttl, ok := pa.ExchangeBootToken(boot)
	if !ok || sess == "" || ttl <= 0 {
		t.Fatalf("expected first boot token exchange to succeed, got ok=%v ttl=%d", ok, ttl)
	}
	if !pa.CheckSession(sess) {
		t.Fatalf("expected exchanged session token to be valid")
	}

	if _, _, ok2 := pa.ExchangeBootToken(boot); ok2 {
		t.Fatalf("expected second use of single-use boot token to fail")
	}
}
