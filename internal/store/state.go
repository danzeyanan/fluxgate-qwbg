package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type DeviceProfile struct {
	Platform       string `json:"platform"`
	Arch           string `json:"arch"`
	MachineType    string `json:"machineType"`
	MachineOS      string `json:"machineOS"`
	Version        string `json:"version"`
	ReleaseVersion string `json:"releaseVersion"`
}

type QuotaInfo struct {
	Remaining *float64 `json:"remaining"`
	Total     *float64 `json:"total"`
	Used      *float64 `json:"used"`
	Exceeded  bool     `json:"exceeded"`
}

type BalanceInfo struct {
	Balance *float64 `json:"balance"`
	Freeze  *float64 `json:"freeze"`
}

type WalletItem struct {
	Balance *float64 `json:"balance"`
	ValidTo string   `json:"validTo,omitempty"`
	Kind    string   `json:"kind,omitempty"`
}

// Account holds credentials for the single authorized QwenWork user.
type Account struct {
	ID             string        `json:"id"`
	UID            string        `json:"uid"`
	Email          string        `json:"email"`
	Name           string        `json:"name"`
	Plan           string        `json:"plan"`
	OrganizationID string        `json:"organizationId"`
	Access         string        `json:"access"`
	Refresh        string        `json:"refresh"`
	AccessExpires  int64         `json:"accessExpires"`
	RefreshExpires int64         `json:"refreshExpires"`
	MachineID      string        `json:"machineId"`
	Device         DeviceProfile `json:"device"`
	Status         string        `json:"status"`
	Quota          *QuotaInfo    `json:"quota,omitempty"`
	Balance        *BalanceInfo  `json:"balance,omitempty"`
	Wallets        []WalletItem  `json:"wallets,omitempty"`
	CreatedAt      int64         `json:"createdAt"`
	LastRefresh    int64         `json:"lastRefresh"`
}

type PublicAccount struct {
	ID             string        `json:"id"`
	UID            string        `json:"uid"`
	Email          string        `json:"email"`
	Name           string        `json:"name"`
	Plan           string        `json:"plan"`
	OrganizationID string        `json:"organizationId"`
	Status         string        `json:"status"`
	HasRefresh     bool          `json:"hasRefresh"`
	AccessExpires  int64         `json:"accessExpires"`
	RefreshExpires int64         `json:"refreshExpires"`
	CreatedAt      int64         `json:"createdAt"`
	LastRefresh    int64         `json:"lastRefresh"`
	Quota          *QuotaInfo    `json:"quota,omitempty"`
	Balance        *BalanceInfo  `json:"balance,omitempty"`
	Wallets        []WalletItem  `json:"wallets,omitempty"`
	MachineShort   string        `json:"machineShort"`
	Device         DeviceProfile `json:"device"`
}

func (a Account) Public() PublicAccount {
	short := ""
	if len(a.MachineID) > 12 {
		short = a.MachineID[:8] + "…" + a.MachineID[len(a.MachineID)-4:]
	} else {
		short = a.MachineID
	}
	return PublicAccount{
		ID:             a.ID,
		UID:            a.UID,
		Email:          a.Email,
		Name:           a.Name,
		Plan:           a.Plan,
		OrganizationID: a.OrganizationID,
		Status:         a.Status,
		HasRefresh:     a.Refresh != "",
		AccessExpires:  a.AccessExpires,
		RefreshExpires: a.RefreshExpires,
		CreatedAt:      a.CreatedAt,
		LastRefresh:    a.LastRefresh,
		Quota:          a.Quota,
		Balance:        a.Balance,
		Wallets:        a.Wallets,
		MachineShort:   short,
		Device:         a.Device,
	}
}

type APIKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Key       string `json:"key"`
	CreatedAt int64  `json:"createdAt"`
	LastUsed  int64  `json:"lastUsed,omitempty"`
	Requests  uint64 `json:"requests"`
	Disabled  bool   `json:"disabled"`
}

func (k APIKey) Masked() APIKey {
	cp := k
	if len(cp.Key) > 12 {
		cp.Key = cp.Key[:7] + "…" + cp.Key[len(cp.Key)-4:]
	}
	return cp
}

type RoutingSettings struct {
	DefaultProModel          string            `json:"defaultProModel"`
	DefaultFastModel         string            `json:"defaultFastModel"`
	FastModelDisableThinking bool              `json:"fastModelDisableThinking"`
	CustomAliases            map[string]string `json:"customAliases"`
}

func DefaultRoutingSettings() RoutingSettings {
	return RoutingSettings{
		DefaultProModel:          "qwen3.8max",
		DefaultFastModel:         "deepseek-flash",
		FastModelDisableThinking: true,
		CustomAliases:            map[string]string{},
	}
}

func cloneRoutingSettings(in RoutingSettings) RoutingSettings {
	aliases := make(map[string]string, len(in.CustomAliases))
	for k, v := range in.CustomAliases {
		kk := strings.ToLower(strings.TrimSpace(k))
		vv := strings.TrimSpace(v)
		if kk != "" && vv != "" {
			aliases[kk] = vv
		}
	}
	pro := strings.TrimSpace(in.DefaultProModel)
	if pro == "" {
		pro = "qwen3.8max"
	}
	fast := strings.TrimSpace(in.DefaultFastModel)
	if fast == "" {
		fast = "deepseek-flash"
	}
	return RoutingSettings{
		DefaultProModel:          pro,
		DefaultFastModel:         fast,
		FastModelDisableThinking: in.FastModelDisableThinking,
		CustomAliases:            aliases,
	}
}

type diskState struct {
	MachineID string           `json:"machineId"`
	Account   *Account         `json:"account,omitempty"`
	Keys      []APIKey         `json:"keys"`
	Routing   *RoutingSettings `json:"routing"`
}

// StateStore manages persistent single-device state with atomic 0600 disk writes.
type StateStore struct {
	stateFile  string
	adminToken string

	mu    sync.RWMutex
	state diskState
}

func NewUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func NewStateStore(dataDir, configuredMachineID, configuredAdminToken string) (*StateStore, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dataDir, 0o700)

	stateFile := filepath.Join(dataDir, "state.json")
	_ = os.Remove(stateFile + ".tmp")

	var ds diskState
	if raw, err := os.ReadFile(stateFile); err == nil {
		_ = json.Unmarshal(raw, &ds)
	}
	if configuredMachineID != "" {
		ds.MachineID = configuredMachineID
	} else if ds.MachineID == "" {
		if ds.Account != nil && ds.Account.MachineID != "" {
			ds.MachineID = ds.Account.MachineID
		} else {
			ds.MachineID = NewUUIDv4()
		}
	}
	if ds.Account != nil && ds.Account.MachineID == "" {
		ds.Account.MachineID = ds.MachineID
	}
	if ds.Keys == nil {
		ds.Keys = []APIKey{}
	}
	if ds.Routing == nil {
		def := DefaultRoutingSettings()
		ds.Routing = &def
	} else {
		norm := cloneRoutingSettings(*ds.Routing)
		ds.Routing = &norm
	}

	adminToken := strings.TrimSpace(configuredAdminToken)
	adminFile := filepath.Join(dataDir, "admin_token.txt")
	if adminToken == "" {
		if raw, err := os.ReadFile(adminFile); err == nil {
			adminToken = strings.TrimSpace(string(raw))
		}
	}
	if adminToken == "" {
		buf := make([]byte, 24)
		_, _ = rand.Read(buf)
		adminToken = base64.RawURLEncoding.EncodeToString(buf)
		_ = os.WriteFile(adminFile, []byte(adminToken), 0o600)
	}

	st := &StateStore{
		stateFile:  stateFile,
		adminToken: adminToken,
		state:      ds,
	}
	_ = st.saveLocked()
	return st, nil
}

func (s *StateStore) AdminToken() string {
	return s.adminToken
}

func (s *StateStore) MachineID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.MachineID
}

func (s *StateStore) saveLocked() error {
	return WriteJSONAtomic(s.stateFile, s.state)
}

func (s *StateStore) GetAccount() (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Account == nil || s.state.Account.Access == "" {
		return Account{}, false
	}
	cp := *s.state.Account
	return cp, true
}

func (s *StateStore) SetAccount(acc Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc.ID == "" {
		if s.state.Account != nil && s.state.Account.ID != "" {
			acc.ID = s.state.Account.ID
		} else {
			acc.ID = NewUUIDv4()
		}
	}
	if acc.CreatedAt == 0 {
		if s.state.Account != nil && s.state.Account.CreatedAt != 0 {
			acc.CreatedAt = s.state.Account.CreatedAt
		} else {
			acc.CreatedAt = time.Now().UnixMilli()
		}
	}
	if acc.MachineID == "" {
		acc.MachineID = s.state.MachineID
	} else {
		s.state.MachineID = acc.MachineID
	}
	s.state.Account = &acc
	return s.saveLocked()
}

func (s *StateStore) ClearAccount() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Account = nil
	return s.saveLocked()
}

func (s *StateStore) ListKeys(masked bool) []APIKey {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]APIKey, len(s.state.Keys))
	for i, k := range s.state.Keys {
		if masked {
			out[i] = k.Masked()
		} else {
			out[i] = k
		}
	}
	return out
}

// GetKeyByID returns the full unmasked APIKey matching id, if present.
func (s *StateStore) GetKeyByID(id string) (APIKey, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range s.state.Keys {
		if k.ID == id {
			return k, true
		}
	}
	return APIKey{}, false
}

func (s *StateStore) CreateKey(name string) (APIKey, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return APIKey{}, err
	}
	if strings.TrimSpace(name) == "" {
		name = "默认令牌"
	}
	item := APIKey{
		ID:        NewUUIDv4(),
		Name:      strings.TrimSpace(name),
		Key:       "sk-fg-" + hex.EncodeToString(buf),
		CreatedAt: time.Now().UnixMilli(),
	}
	s.mu.Lock()
	s.state.Keys = append(s.state.Keys, item)
	err := s.saveLocked()
	s.mu.Unlock()
	return item, err
}

// ActiveKey returns the first enabled API key (unmasked), if any.
func (s *StateStore) ActiveKey() (APIKey, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range s.state.Keys {
		if !k.Disabled {
			return k, true
		}
	}
	return APIKey{}, false
}

// EnsureDefaultKey returns an active key if keys already exist, or creates one named `name`
// when the store has no keys at all (first-run out-of-the-box setup).
func (s *StateStore) EnsureDefaultKey(name string) (APIKey, bool, error) {
	s.mu.RLock()
	if len(s.state.Keys) > 0 {
		var fallback APIKey
		for _, k := range s.state.Keys {
			if !k.Disabled {
				s.mu.RUnlock()
				return k, false, nil
			}
			if fallback.Key == "" {
				fallback = k
			}
		}
		s.mu.RUnlock()
		return fallback, false, nil
	}
	s.mu.RUnlock()

	item, err := s.CreateKey(name)
	if err != nil {
		return APIKey{}, false, err
	}
	return item, true, nil
}

func (s *StateStore) UpdateKey(id string, name *string, disabled *bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Keys {
		if s.state.Keys[i].ID == id {
			if name != nil && strings.TrimSpace(*name) != "" {
				s.state.Keys[i].Name = strings.TrimSpace(*name)
			}
			if disabled != nil {
				s.state.Keys[i].Disabled = *disabled
			}
			return s.saveLocked()
		}
	}
	return errors.New("令牌不存在")
}

func (s *StateStore) DeleteKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	filtered := s.state.Keys[:0]
	for _, k := range s.state.Keys {
		if k.ID != id {
			filtered = append(filtered, k)
		}
	}
	s.state.Keys = filtered
	return s.saveLocked()
}

func (s *StateStore) GetRouting() RoutingSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Routing == nil {
		return DefaultRoutingSettings()
	}
	return cloneRoutingSettings(*s.state.Routing)
}

func (s *StateStore) UpdateRouting(next RoutingSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	norm := cloneRoutingSettings(next)
	s.state.Routing = &norm
	return s.saveLocked()
}

// VerifyAndTouchKey performs constant-time API key authentication without disk I/O on the hot path.
func (s *StateStore) VerifyAndTouchKey(authHeader string) (APIKey, bool) {
	return s.VerifyRequestKey(authHeader, "")
}

// VerifyRequestKey authenticates either an Authorization Bearer header or an x-api-key header
// (used by Claude Code and Anthropic SDKs) in constant time and increments usage counters.
func (s *StateStore) VerifyRequestKey(authHeader, xAPIKeyHeader string) (APIKey, bool) {
	var candidates []string
	if raw := strings.TrimSpace(authHeader); raw != "" {
		if len(raw) >= 7 && strings.EqualFold(raw[:7], "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
		if raw != "" {
			candidates = append(candidates, raw)
		}
	}
	if xk := strings.TrimSpace(xAPIKeyHeader); xk != "" {
		if len(candidates) == 0 || candidates[0] != xk {
			candidates = append(candidates, xk)
		}
	}
	if len(candidates) == 0 {
		return APIKey{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	matchedIdx := -1
	for _, cand := range candidates {
		for i, k := range s.state.Keys {
			if ConstantTimeEqual(k.Key, cand) {
				matchedIdx = i
			}
		}
		if matchedIdx >= 0 && !s.state.Keys[matchedIdx].Disabled {
			break
		}
		matchedIdx = -1
	}
	if matchedIdx < 0 || s.state.Keys[matchedIdx].Disabled {
		return APIKey{}, false
	}
	s.state.Keys[matchedIdx].LastUsed = time.Now().UnixMilli()
	s.state.Keys[matchedIdx].Requests++
	return s.state.Keys[matchedIdx], true
}

func (s *StateStore) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}
