//go:build !windows

package capyprofile

import "errors"

// ErrUnsupported reports that credential decryption cannot run here.
var ErrUnsupported = errors.New("capyprofile: credential decryption requires Windows (DPAPI)")

func checkSupported() error { return ErrUnsupported }

func loadLocalStateKey(string) ([]byte, error) { return nil, ErrUnsupported }

func decryptSafeStorage(string, []byte) (string, error) { return "", ErrUnsupported }
