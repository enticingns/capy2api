package devicetunnel

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
)

// Device identity generation.
//
// A Capy device reports a hostname in its hello frame, and the name is visible
// in the account's device list. Using the server's real hostname for every
// account gives them all the same, easily-recognisable name ("localhost" on a
// default VPS), which is both confusing to read and needlessly identifying.
// Enrolment therefore mints a random name by default.

const nameAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// RandomDeviceName returns a plausible, non-identifying hostname such as
// "srv-4f8a1c9d".
//
// The shape is deliberately boring: it reads like a machine name rather than a
// marker, and the random suffix makes collisions unlikely across accounts.
func RandomDeviceName() string {
	return "srv-" + randomSuffix(8)
}

// randomSuffix returns n characters from the lowercase alphanumeric alphabet.
func randomSuffix(n int) string {
	var b strings.Builder
	b.Grow(n)
	max := big.NewInt(int64(len(nameAlphabet)))
	for i := 0; i < n; i++ {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			// crypto/rand failing is not recoverable in any useful way here;
			// fall back to a fixed prefix rather than returning an empty name.
			b.WriteByte(nameAlphabet[i%len(nameAlphabet)])
			continue
		}
		b.WriteByte(nameAlphabet[idx.Int64()])
	}
	return b.String()
}

// SanitizeName keeps a caller-supplied name within what Capy accepts and what
// a log line can survive.
func SanitizeName(name string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		}
		if b.Len() >= 60 {
			break
		}
	}
	out := b.String()
	if out == "" {
		return RandomDeviceName()
	}
	return out
}

// Describe renders a device for a log line without leaking its token.
func Describe(deviceID, name string) string {
	if name == "" {
		return deviceID
	}
	return fmt.Sprintf("%s (%s)", name, deviceID)
}
