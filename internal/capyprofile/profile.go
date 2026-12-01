// Package capyprofile reads credentials out of a Capy desktop profile.
//
// The desktop stores its Clerk client JWT in session-credential.json, encrypted
// with Chromium's safeStorage: AES-256-GCM under a key that is itself wrapped
// by DPAPI (Windows data protection). Reading it therefore only works on the
// same Windows user account that ran the app, which is why decryption lives
// behind a build tag and Available reports whether it can work at all.
//
// The client JWT is a long-lived account credential. Callers must treat it like
// a password: never log it, never write it anywhere but the auths directory.
package capyprofile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Credential is what a Capy profile yields for one signed-in account.
type Credential struct {
	UID       string
	SessionID string
	ClientJWT string
	OrgIDs    []string
	// DeviceID is the device binding for the default org, when known.
	DeviceID string
}

// DefaultDir locates the Capy desktop profile.
//
// It resolves APPDATA rather than hard-coding a path, so no machine-specific
// location ends up in the source. Returns "" when nothing is available.
func DefaultDir() string {
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		return filepath.Join(appdata, "Capy")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "Capy")
	}
	return ""
}

// sessionCredential mirrors session-credential.json.
type sessionCredential struct {
	Version    int    `json:"version"`
	UserID     string `json:"userId"`
	SessionID  string `json:"sessionId"`
	Ciphertext string `json:"ciphertext"`
}

// Read decrypts the profile's active session and returns its credential.
//
// Returns ErrUnsupported on platforms where DPAPI is unavailable.
func Read(profileDir string) (*Credential, error) {
	if profileDir == "" {
		return nil, os.ErrNotExist
	}
	if err := checkSupported(); err != nil {
		return nil, err
	}

	key, err := loadLocalStateKey(profileDir)
	if err != nil {
		return nil, err
	}

	raw, err := os.ReadFile(filepath.Join(profileDir, "session-credential.json"))
	if err != nil {
		return nil, err
	}
	var sc sessionCredential
	if err := json.Unmarshal(raw, &sc); err != nil {
		return nil, err
	}
	if sc.SessionID == "" {
		return nil, ErrNoSession
	}
	jwt, err := decryptSafeStorage(sc.Ciphertext, key)
	if err != nil {
		return nil, err
	}

	orgs, devices := readDeviceIDs(profileDir)
	out := &Credential{
		UID:       sc.UserID,
		SessionID: sc.SessionID,
		ClientJWT: jwt,
		OrgIDs:    orgs,
	}
	// Prefer the binding for the org we will talk to first.
	if len(orgs) > 0 {
		out.DeviceID = devices[orgs[0]]
	}
	if out.DeviceID == "" {
		for _, id := range devices {
			out.DeviceID = id
			break
		}
	}
	return out, nil
}

// readDeviceIDs reads device-ids.json, which maps orgId -> deviceId.
func readDeviceIDs(profileDir string) (orgs []string, devices map[string]string) {
	devices = map[string]string{}
	raw, err := os.ReadFile(filepath.Join(profileDir, "device-ids.json"))
	if err != nil {
		return nil, devices
	}
	var ids struct {
		Orgs map[string]string `json:"orgs"`
	}
	if json.Unmarshal(raw, &ids) != nil {
		return nil, devices
	}
	for org, id := range ids.Orgs {
		orgs = append(orgs, org)
		devices[org] = id
	}
	return orgs, devices
}

// ErrNoSession means the profile has no signed-in account.
var ErrNoSession = &profileError{"no signed-in session in this profile"}

type profileError struct{ s string }

func (e *profileError) Error() string { return e.s }

// Info is the non-secret summary surfaced to the panel.
type Info struct {
	UID       string
	SessionID string
	HasJWT    bool
	OrgIDs    []string
	DeviceID  string
	ReadAt    time.Time
}
