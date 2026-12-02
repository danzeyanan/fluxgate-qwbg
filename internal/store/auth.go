package store

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/scrypt"
)

var (
	reBearer  = regexp.MustCompile(`(?i)Bearer\s+\S+`)
	reJWT     = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`)
	reRefresh = regexp.MustCompile(`\bory_rt_[A-Za-z0-9._~-]+`)
)

// Redact scrubs sensitive tokens and JWTs before any error or log leaves the process.
func Redact(s string) string {
	out := reBearer.ReplaceAllString(s, "Bearer [redacted]")
	out = reJWT.ReplaceAllString(out, "[redacted-jwt]")
	out = reRefresh.ReplaceAllString(out, "[redacted-refresh]")
	if len(out) > 500 {
		return out[:500]
	}
	return out
}

func ConstantTimeEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// IsLocalHost enforces anti-DNS-rebinding checks on /admin endpoints.
func IsLocalHost(hostHeader string) bool {
	raw := strings.TrimSpace(strings.ToLower(hostHeader))
	if raw == "" {
		return false
	}
	var host string
	if strings.HasPrefix(raw, "[") {
		idx := strings.IndexByte(raw, ']')
		if idx < 0 {
			return false
		}
		host = raw[:idx+1]
	} else {
		host = strings.Split(raw, ":")[0]
	}
	return host == "127.0.0.1" || host == "localhost" || host == "[::1]"
}

func WriteJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type panelRecord struct {
	Salt      string `json:"salt"`
	Hash      string `json:"hash"`
	UpdatedAt int64  `json:"updatedAt"`
}

type failEntry struct {
	count     int
	lockUntil time.Time
}

// PanelAuth manages scrypt-hashed console credentials, session tokens, and brute-force lockouts.
type PanelAuth struct {
	file              string
	ttl               time.Duration
	maxFailures       int
	lockDuration      time.Duration
	GeneratedPassword string

	mu         sync.Mutex
	record     panelRecord
	sessions   map[string]time.Time
	bootTokens map[string]time.Time
	failures   map[string]failEntry
}

func NewPanelAuth(dataDir, defaultPassword string) (*PanelAuth, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dataDir, 0o700)

	pa := &PanelAuth{
		file:         filepath.Join(dataDir, "panel.json"),
		ttl:          7 * 24 * time.Hour,
		maxFailures:  5,
		lockDuration: 15 * time.Minute,
		sessions:     make(map[string]time.Time),
		bootTokens:   make(map[string]time.Time),
		failures:     make(map[string]failEntry),
	}

	if raw, err := os.ReadFile(pa.file); err == nil {
		var rec panelRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Salt != "" && rec.Hash != "" {
			pa.record = rec
			return pa, nil
		}
	}

	initial := strings.TrimSpace(defaultPassword)
	if initial == "" {
		buf := make([]byte, 12)
		_, _ = rand.Read(buf)
		initial = base64.RawURLEncoding.EncodeToString(buf)
		pa.GeneratedPassword = initial
	}
	if err := pa.SetPassword(initial); err != nil {
		return nil, err
	}
	return pa, nil
}

func deriveScrypt(password string, saltHex string) ([]byte, error) {
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return nil, err
	}
	return scrypt.Key([]byte(password), salt, 16384, 8, 1, 32)
}

func (p *PanelAuth) SetPassword(password string) error {
	saltBuf := make([]byte, 16)
	if _, err := rand.Read(saltBuf); err != nil {
		return err
	}
	saltHex := hex.EncodeToString(saltBuf)
	dk, err := deriveScrypt(password, saltHex)
	if err != nil {
		return err
	}

	p.mu.Lock()
	p.record = panelRecord{
		Salt:      saltHex,
		Hash:      hex.EncodeToString(dk),
		UpdatedAt: time.Now().UnixMilli(),
	}
	clear(p.sessions)
	rec := p.record
	p.mu.Unlock()

	return WriteJSONAtomic(p.file, rec)
}

func (p *PanelAuth) Verify(password string) bool {
	if password == "" {
		return false
	}
	p.mu.Lock()
	rec := p.record
	p.mu.Unlock()
	if rec.Salt == "" || rec.Hash == "" {
		return false
	}
	want, err1 := hex.DecodeString(rec.Hash)
	got, err2 := deriveScrypt(password, rec.Salt)
	if err1 != nil || err2 != nil || len(want) != len(got) {
		return false
	}
	return subtle.ConstantTimeCompare(want, got) == 1
}

func (p *PanelAuth) CheckLock(ip string) (locked bool, retryAfterSec int) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.failures[ip]
	if !ok || f.lockUntil.IsZero() {
		return false, 0
	}
	if now.After(f.lockUntil) {
		delete(p.failures, ip)
		return false, 0
	}
	return true, max(1, int((f.lockUntil.Sub(now)+time.Second-1)/time.Second))
}

func (p *PanelAuth) RecordFailure(ip string) (locked bool, retryAfterSec int) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.failures[ip]
	f.count++
	if f.count >= p.maxFailures {
		f.lockUntil = now.Add(p.lockDuration)
		f.count = 0
	}
	p.failures[ip] = f
	if now.Before(f.lockUntil) {
		return true, max(1, int((f.lockUntil.Sub(now)+time.Second-1)/time.Second))
	}
	return false, 0
}

func (p *PanelAuth) ResetFailures(ip string) {
	p.mu.Lock()
	delete(p.failures, ip)
	p.mu.Unlock()
}

func (p *PanelAuth) IssueSession() (token string, expiresInSec int) {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	tok := base64.RawURLEncoding.EncodeToString(buf)
	p.mu.Lock()
	p.sessions[tok] = time.Now().Add(p.ttl)
	p.mu.Unlock()
	return tok, int(p.ttl.Seconds())
}

func (p *PanelAuth) CheckSession(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	exp, ok := p.sessions[token]
	if !ok {
		return false
	}
	if now.After(exp) {
		delete(p.sessions, token)
		return false
	}
	return true
}

func (p *PanelAuth) RevokeSession(token string) {
	if token == "" {
		return
	}
	p.mu.Lock()
	delete(p.sessions, token)
	p.mu.Unlock()
}

// IssueBootToken generates a short-lived (15m), single-use local console login token.
func (p *PanelAuth) IssueBootToken() string {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	tok := base64.RawURLEncoding.EncodeToString(buf)
	now := time.Now()
	p.mu.Lock()
	for k, exp := range p.bootTokens {
		if now.After(exp) {
			delete(p.bootTokens, k)
		}
	}
	p.bootTokens[tok] = now.Add(15 * time.Minute)
	p.mu.Unlock()
	return tok
}

// ExchangeBootToken consumes a single-use boot token and issues a regular admin session token.
func (p *PanelAuth) ExchangeBootToken(boot string) (sessionTok string, expiresInSec int, ok bool) {
	boot = strings.TrimSpace(boot)
	if boot == "" {
		return "", 0, false
	}
	now := time.Now()
	p.mu.Lock()
	exp, exists := p.bootTokens[boot]
	if exists {
		delete(p.bootTokens, boot)
	}
	p.mu.Unlock()
	if !exists || now.After(exp) {
		return "", 0, false
	}
	tok, ttlSec := p.IssueSession()
	return tok, ttlSec, true
}
