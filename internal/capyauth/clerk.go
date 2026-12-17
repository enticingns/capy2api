// Package capyauth exchanges Capy's long-lived Clerk client JWT for the
// short-lived session JWT the business API expects.
//
// Verified recipe (captured from Capy desktop 0.10.0, 2026-12-01):
//
//	POST {clerk_frontend_api}/v1/client/sessions/{session_id}/tokens
//	Cookie: __client=<client_jwt>
//	Origin: capy://app
//	Content-Type: application/json
//	body: {}
//
//	→ 200 {"object":"token","jwt":"<782-byte RS256 JWT>"}
//
// The critical detail: the client JWT MUST be sent as the __client cookie,
// not as an Authorization header, and the Origin MUST be present. Clerk
// stamps Origin into the token's `azp` claim; the business API rejects tokens
// whose azp is missing (401 capy/Unauthorized).
//
// Two wrong combinations that look right but fail:
//   - Authorization + Origin  → 400 origin_authorization_headers_conflict
//   - Authorization, no Origin → 200 but a 757-byte token with NO azp claim,
//     which the business API answers with 401 capy/Unauthorized
package capyauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/netutil"
)

// Manager refreshes session JWTs, single-flight per account.
type Manager struct {
	cfg    *config.Config
	client *http.Client

	mu         sync.Mutex
	session    map[string]*cached // uid -> cached session jwt
	inflight   map[string]*sync.Mutex
	refreshing map[string]bool // uid -> async prewarm refresh in progress
}

type cached struct {
	jwt    string
	expiry time.Time
}

// NewManager builds a Manager.
func NewManager(cfg *config.Config) *Manager {
	return &Manager{
		cfg: cfg,
		client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: netutil.NewTransport(30 * time.Second),
		},
		session:    map[string]*cached{},
		inflight:   map[string]*sync.Mutex{},
		refreshing: map[string]bool{},
	}
}

// Clerk session JWTs expire in about 60 seconds, so cache freshness must be a
// few seconds, not minutes. A stale token check of 5 minutes never passes and
// turns every API call into a fresh Clerk round trip (0.6-3s over the proxy).
const (
	tokenUseMargin     = 8 * time.Second
	tokenPrewarmMargin = 20 * time.Second
)

// SessionJWT returns a valid session JWT for the account. A still-usable token
// is returned immediately; when its remaining lifetime enters the prewarm
// window a background single-flight refresh starts so the request path never
// blocks on Clerk until the token is truly about to expire. Only when no
// usable token exists does the call wait for a refresh.
func (m *Manager) SessionJWT(ctx context.Context, uid, sessionID, clientJWT string) (string, error) {
	m.mu.Lock()
	if c, ok := m.session[uid]; ok {
		remaining := time.Until(c.expiry)
		if remaining > tokenUseMargin {
			jwt := c.jwt
			needRefresh := remaining <= tokenPrewarmMargin && !m.refreshing[uid]
			if needRefresh {
				m.refreshing[uid] = true
			}
			m.mu.Unlock()
			if needRefresh {
				go m.asyncRefresh(uid, sessionID, clientJWT)
			}
			return jwt, nil
		}
	}
	m.mu.Unlock()
	return m.ensure(ctx, uid, sessionID, clientJWT, tokenUseMargin)
}

func (m *Manager) asyncRefresh(uid, sessionID, clientJWT string) {
	defer func() {
		m.mu.Lock()
		delete(m.refreshing, uid)
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _ = m.ensure(ctx, uid, sessionID, clientJWT, tokenPrewarmMargin)
}

// Prewarm refreshes the session JWT only when its remaining lifetime is at or
// below tokenPrewarmMargin. A background ticker calls it so request paths find
// a fresh token in cache instead of paying the Clerk round trip inline.
func (m *Manager) Prewarm(ctx context.Context, uid, sessionID, clientJWT string) error {
	_, err := m.ensure(ctx, uid, sessionID, clientJWT, tokenPrewarmMargin)
	return err
}

func (m *Manager) ensure(ctx context.Context, uid, sessionID, clientJWT string, margin time.Duration) (string, error) {
	m.mu.Lock()
	if c, ok := m.session[uid]; ok && time.Until(c.expiry) > margin {
		jwt := c.jwt
		m.mu.Unlock()
		return jwt, nil
	}
	lock, ok := m.inflight[uid]
	if !ok {
		lock = &sync.Mutex{}
		m.inflight[uid] = lock
	}
	m.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	// Re-check under the lock: another goroutine may have refreshed.
	m.mu.Lock()
	if c, ok := m.session[uid]; ok && time.Until(c.expiry) > margin {
		jwt := c.jwt
		m.mu.Unlock()
		return jwt, nil
	}
	m.mu.Unlock()

	jwt, exp, err := m.fetch(ctx, sessionID, clientJWT)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.session[uid] = &cached{jwt: jwt, expiry: exp}
	m.mu.Unlock()
	return jwt, nil
}

// Invalidate drops a cached session JWT (e.g. after a 401) so the next call
// forces a refresh.
func (m *Manager) Invalidate(uid string) {
	m.mu.Lock()
	delete(m.session, uid)
	delete(m.refreshing, uid)
	m.mu.Unlock()
}

func (m *Manager) fetch(ctx context.Context, sessionID, clientJWT string) (string, time.Time, error) {
	url := fmt.Sprintf("%s/v1/client/sessions/%s/tokens", strings.TrimRight(m.cfg.Clerk.FrontendAPI, "/"), sessionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", time.Time{}, err
	}
	// The client JWT goes in the __client cookie. Sending it as an
	// Authorization header instead yields a token WITHOUT the azp claim,
	// which the business API rejects with 401.
	req.Header.Set("Cookie", "__client="+clientJWT)
	req.Header.Set("Origin", m.cfg.Clerk.Origin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", m.cfg.API.UserAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("clerk transport: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("clerk tokens status %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	var out struct {
		JWT string `json:"jwt"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("clerk tokens parse: %w", err)
	}
	if strings.TrimSpace(out.JWT) == "" {
		return "", time.Time{}, fmt.Errorf("clerk tokens empty jwt")
	}
	// Clerk session JWTs are ~1h (exp - iat = 60s in the short form, but the
	// default session token lifetime here was observed at 60s iat->exp with
	// a longer session). Refresh conservatively well before expiry.
	exp := jwtExpiry(out.JWT)
	if exp.IsZero() || time.Until(exp) > 60*time.Minute {
		exp = time.Now().Add(10 * time.Minute)
	}
	return out.JWT, exp, nil
}

// jwtExpiry reads the exp claim without verifying the signature (we only need
// a cache deadline, and the token comes straight from Clerk over TLS).
func jwtExpiry(tok string) time.Time {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload := parts[1]
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
