package capyauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"capy2api/internal/config"
)

func testJWT(exp time.Time) string {
	enc := base64.RawURLEncoding
	payload, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "iat": time.Now().Unix()})
	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

func TestSessionJWTCachesSixtySecondTokens(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jwt":%q}`, testJWT(time.Now().Add(60*time.Second)))
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.Clerk.FrontendAPI = srv.URL
	m := NewManager(cfg)

	for i := 0; i < 3; i++ {
		if _, err := m.SessionJWT(context.Background(), "u1", "sess_1", "client_jwt"); err != nil {
			t.Fatalf("SessionJWT #%d: %v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Clerk calls = %d, want 1 (60s token must stay cached across requests)", got)
	}
	if err := m.Prewarm(context.Background(), "u1", "sess_1", "client_jwt"); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Prewarm refreshed a token with 60s left; calls = %d", got)
	}

	// Near expiry the background warmer must refresh before use.
	m.mu.Lock()
	m.session["u1"].expiry = time.Now().Add(10 * time.Second)
	m.mu.Unlock()
	if err := m.Prewarm(context.Background(), "u1", "sess_1", "client_jwt"); err != nil {
		t.Fatalf("Prewarm near expiry: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Prewarm near expiry calls = %d, want 2", got)
	}
}
