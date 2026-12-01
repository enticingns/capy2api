//go:build windows

package capyprofile

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrUnsupported reports that credential decryption cannot run here.
var ErrUnsupported = errors.New("capyprofile: credential decryption requires Windows (DPAPI)")

func checkSupported() error { return nil }

// loadLocalStateKey pulls the os_crypt encrypted_key out of "Local State" and
// unwraps it with DPAPI. The result is the AES-256 key used by safeStorage.
func loadLocalStateKey(profileDir string) ([]byte, error) {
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
	// Chromium prefixes the DPAPI-wrapped key with the literal "DPAPI".
	if len(blob) < 5 || string(blob[:5]) != "DPAPI" {
		return nil, fmt.Errorf("unexpected os_crypt key prefix")
	}
	key, err := dpapiUnprotect(blob[5:])
	if err != nil {
		return nil, fmt.Errorf("dpapi unwrap: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("unexpected key length %d, want 32", len(key))
	}
	return key, nil
}

// decryptSafeStorage opens a Chromium v10 safeStorage blob (AES-256-GCM).
//
// Layout: "v10" (3 bytes) || nonce (12) || ciphertext+tag.
func decryptSafeStorage(encB64 string, key []byte) (string, error) {
	buf, err := base64.StdEncoding.DecodeString(encB64)
	if err != nil {
		return "", err
	}
	if len(buf) < 3+12+16 || string(buf[:3]) != "v10" {
		return "", fmt.Errorf("unsupported safeStorage blob")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, buf[3:3+12], buf[3+12:], nil)
	if err != nil {
		return "", fmt.Errorf("aes-gcm open: %w", err)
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
