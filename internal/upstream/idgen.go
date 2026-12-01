package upstream

import (
	"crypto/rand"
	"sync"
	"time"
)

// ULID helpers.
//
// Capy identifies threads and events with ULIDs: 26 characters of Crockford
// base32, encoding a 48-bit millisecond timestamp followed by 80 random bits.
// Thread ids carry the prefix "jam_" (observed on captured traffic).
//
// The client, not the server, generates jamId on thread creation, so the
// gateway must mint these itself.

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var (
	ulidMu     sync.Mutex
	ulidRand   [10]byte // 80-bit randomness, treated as a big-endian counter
	ulidReady  bool
	ulidLastMs int64
)

// NewULID returns a fresh 26-character ULID.
//
// Randomness is an 80-bit counter seeded once from crypto/rand. Within the same
// millisecond it increments, which keeps ULIDs strictly increasing even if two
// are minted back to back.
func NewULID() string {
	ulidMu.Lock()
	defer ulidMu.Unlock()

	now := time.Now().UnixMilli()
	if !ulidReady || now != ulidLastMs {
		// New millisecond: reseed with fresh randomness.
		if _, err := rand.Read(ulidRand[:]); err != nil {
			// crypto/rand does not fail in practice; fall back to the clock.
			for i := range ulidRand {
				ulidRand[i] = byte(now >> (uint(i) * 7))
			}
		}
		ulidReady = true
	} else {
		// Same millisecond: increment the 80-bit counter.
		for i := len(ulidRand) - 1; i >= 0; i-- {
			ulidRand[i]++
			if ulidRand[i] != 0 {
				break
			}
		}
	}
	ulidLastMs = now

	var out [26]byte
	// 48-bit timestamp -> first 10 base32 characters.
	ms := uint64(now)
	for i := 9; i >= 0; i-- {
		out[i] = crockford[ms&0x1F]
		ms >>= 5
	}
	// 80-bit randomness -> last 16 base32 characters (5 bits each).
	var acc uint
	var accBits uint
	pos := 10
	for _, b := range ulidRand {
		acc = (acc << 8) | uint(b)
		accBits += 8
		for accBits >= 5 {
			accBits -= 5
			out[pos] = crockford[(acc>>accBits)&0x1F]
			pos++
		}
	}
	return string(out[:])
}

// NewJamID returns a thread id in Capy's format.
func NewJamID() string { return "jam_" + NewULID() }
