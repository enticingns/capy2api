// Package store persists per-account Capy credentials on disk.
//
// Each account is one JSON file under AuthDir, mirroring the workbuddy api2
// layout (atomic tmp+rename writes, one file per account, scanned at boot).
package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Account is a single Capy identity bound to one Clerk session and one org.
type Account struct {
	// UID is the Clerk user id (user_...); used as the on-disk filename key.
	UID string `json:"uid"`
	// SessionID is the Clerk session id (sess_...).
	SessionID string `json:"session_id"`
	// ClientJWT is the long-lived rotating Clerk client JWT decrypted from
	// Capy's safeStorage blob. It is exchanged for short-lived session JWTs.
	ClientJWT string `json:"client_jwt"`
	// OrgIDs lists the organizations this account belongs to. The first is
	// the default routing target.
	OrgIDs []string `json:"org_ids"`
	// DeviceID is this machine's device id in the account's default org
	// (device_...). Thread creation binds to it so the agent runs on the
	// machine the account is logged into, which is how Capy works.
	DeviceID string `json:"device_id,omitempty"`
	// DeviceOnline is the last observed connectivity of that device. Capy
	// refuses to create a thread on a device whose tunnel has no client
	// attached ("This device is offline"), and the record existing is not
	// enough. Cached rather than probed so listing accounts stays cheap.
	DeviceOnline bool `json:"device_online"`
	// DeviceCheckedAt is when DeviceOnline was last set.
	DeviceCheckedAt time.Time `json:"device_checked_at,omitempty"`
	// DeviceToken is the device's capyd_ credential, used to open the Capy
	// device tunnel. It is what makes the device "online": without a live
	// tunnel client, Capy refuses to run a thread on it.
	//
	// A secret, exactly like ClientJWT: never log it.
	DeviceToken string `json:"device_token,omitempty"`
	// DeviceName is the hostname this device registered under.
	DeviceName string `json:"device_name,omitempty"`
	// APIKey is an org API key (capy_...) used for the documented public API:
	// native SSE streaming, files and usage. Unlike ClientJWT it does not
	// rotate, so the stream path never needs a token refresh.
	APIKey string `json:"api_key,omitempty"`
	// Email / Name are display-only labels.
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
	// Enabled gates pool participation.
	Enabled bool `json:"enabled"`
	// CreatedAt / UpdatedAt are bookkeeping timestamps.
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DefaultOrg returns the first org or "".
func (a *Account) DefaultOrg() string {
	if len(a.OrgIDs) == 0 {
		return ""
	}
	return a.OrgIDs[0]
}

// Store is a concurrency-safe directory of account files.
type Store struct {
	dir string
	mu  sync.RWMutex
}

// Open prepares the auth directory.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Dir returns the backing directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) path(uid string) string {
	safe := strings.ReplaceAll(uid, string(os.PathSeparator), "_")
	return filepath.Join(s.dir, "capy-"+safe+".json")
}

// Save atomically writes an account.
func (s *Store) Save(a *Account) error {
	if a.UID == "" {
		return fmt.Errorf("account uid required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a.UpdatedAt = time.Now().UTC()
	if a.CreatedAt.IsZero() {
		a.CreatedAt = a.UpdatedAt
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	p := s.path(a.UID)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Get loads a single account.
func (s *Store) Get(uid string) (*Account, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := os.ReadFile(s.path(uid))
	if err != nil {
		return nil, err
	}
	a := &Account{}
	if err := json.Unmarshal(b, a); err != nil {
		return nil, err
	}
	return a, nil
}

// Delete removes an account file.
func (s *Store) Delete(uid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.path(uid))
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}

// List returns every account on disk, sorted by UID.
func (s *Store) List() ([]*Account, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	out := []*Account{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "capy-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		a := &Account{}
		if err := json.Unmarshal(b, a); err != nil {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out, nil
}
