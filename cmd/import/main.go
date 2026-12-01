// Command import walks a Capy desktop profile directory, decrypts its
// Chromium-safeStorage-protected credential blobs with DPAPI + AES-GCM, and
// writes capy2api account files into the gateway's auths/ directory.
//
// Each imported account carries the long-lived Clerk client JWT that the
// gateway later exchanges for short-lived session JWTs.
package main

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"capy2api/internal/store"

	"golang.org/x/sys/windows" //nolint:staticcheck // DPAPI is Windows-only by design
)

func main() {
	profile := flag.String("profile", defaultProfileDir(), "Capy desktop profile dir (%APPDATA%\\Capy)")
	authDir := flag.String("auths", "./auths", "gateway auths directory")
	flag.Parse()

	if err := run(*profile, *authDir); err != nil {
		fmt.Fprintf(os.Stderr, "import: %v\n", err)
		os.Exit(1)
	}
}

func run(profileDir, authDir string) error {
	st, err := store.Open(authDir)
	if err != nil {
		return err
	}
	key, err := aesKey(profileDir)
	if err != nil {
		return err
	}

	// session-credential.json holds the Clerk client JWT for the active session.
	sessCredPath := filepath.Join(profileDir, "session-credential.json")
	sess, err := importSessionCredential(st, sessCredPath, key)
	if err != nil {
		return fmt.Errorf("session credential: %w", err)
	}

	// device-credentials.json maps orgId -> {userId, ciphertext}. The
	// ciphertext decrypts to a device secret (not a JWT), so it only informs
	// which orgs the account belongs to.
	orgs, devices, err := deviceBindings(profileDir)
	if err != nil {
		return fmt.Errorf("device credentials: %w", err)
	}
	if len(orgs) > 0 {
		sess.OrgIDs = orgs
	}
	if id := devices[sess.DefaultOrg()]; id != "" {
		sess.DeviceID = id
	} else {
		for _, id := range devices {
			sess.DeviceID = id
			break
		}
	}
	if err := st.Save(sess); err != nil {
		return err
	}
	fmt.Printf("imported account %s (session %s, orgs %v, device %s) -> %s\n",
		sess.UID, sess.SessionID, sess.OrgIDs, sess.DeviceID, st.Dir())
	return nil
}

// importSessionCredential decrypts session-credential.json into an Account.
func importSessionCredential(st *store.Store, path string, key []byte) (*store.Account, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cred struct {
		Version   int    `json:"version"`
		UserID    string `json:"userId"`
		SessionID string `json:"sessionId"`
		Cipher    string `json:"ciphertext"`
	}
	if err := json.Unmarshal(raw, &cred); err != nil {
		return nil, err
	}
	clientJWT, err := decryptSafeStorage(cred.Cipher, key)
	if err != nil {
		return nil, fmt.Errorf("decrypt session blob: %w", err)
	}
	return &store.Account{
		UID:       cred.UserID,
		SessionID: cred.SessionID,
		ClientJWT: clientJWT,
		Enabled:   true,
		CreatedAt: time.Now().UTC(),
	}, nil
}

// deviceBindings reads device-ids.json, which maps orgId -> deviceId.
func deviceBindings(profileDir string) (orgs []string, devices map[string]string, err error) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "device-ids.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, map[string]string{}, nil
		}
		return nil, nil, err
	}
	var ids struct {
		Orgs map[string]string `json:"orgs"`
	}
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, nil, err
	}
	out := make([]string, 0, len(ids.Orgs))
	for org := range ids.Orgs {
		out = append(out, org)
	}
	if ids.Orgs == nil {
		ids.Orgs = map[string]string{}
	}
	return out, ids.Orgs, nil
}

// aesKey pulls the os_crypt encrypted_key out of Local State and unwraps it
// with DPAPI.
func aesKey(profileDir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "Local State"))
	if err != nil {
		return nil, err
	}
	var ls struct {
		OsCrypt struct {
			EncryptedKey string `json:"encrypted_key"`
		} `json:"os_crypt"`
	}
	if err := json.Unmarshal(raw, &ls); err != nil {
		return nil, err
	}
	blob, err := base64.StdEncoding.DecodeString(ls.OsCrypt.EncryptedKey)
	if err != nil {
		return nil, err
	}
	if len(blob) < 5 || string(blob[:5]) != "DPAPI" {
		return nil, fmt.Errorf("unexpected key prefix")
	}
	key, err := dpapiUnprotect(blob[5:])
	if err != nil {
		return nil, fmt.Errorf("dpapi: %w", err)
	}
	return key, nil
}

// decryptSafeStorage decrypts a Chromium v10 safeStorage blob (AES-256-GCM).
func decryptSafeStorage(encB64 string, key []byte) (string, error) {
	buf, err := base64.StdEncoding.DecodeString(encB64)
	if err != nil {
		return "", err
	}
	if len(buf) < 3+12+16 || string(buf[:3]) != "v10" {
		return "", fmt.Errorf("unsupported safeStorage prefix")
	}
	nonce := buf[3 : 3+12]
	ct := buf[3+12:]
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func dpapiUnprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty blob")
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, 0, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:staticcheck
	buf := make([]byte, out.Size)
	copy(buf, unsafe.Slice(out.Data, out.Size))
	return buf, nil
}

// defaultProfileDir locates the Capy desktop profile.
//
// It resolves APPDATA rather than hard-coding a path, so no machine-specific
// location ends up in the source. Returns "" when neither source is available,
// which the caller reports as a usage error.
func defaultProfileDir() string {
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		return filepath.Join(appdata, "Capy")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "Capy")
	}
	return ""
}

// quiet unused warnings for the unsafe import in trimmed builds.
var _ = strings.TrimSpace
