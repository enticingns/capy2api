package panel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/store"
)

// In-flight email-code sign-ins.
//
// The client JWT is held only here, only for the minutes a code is valid, and
// never written to disk: it becomes a stored credential only once Clerk hands
// back a completed session. Restarting the gateway just means starting the
// sign-in again.
const loginTTL = 10 * time.Minute

type pendingLogin struct {
	AttemptID string
	ClientJWT string
	Email     string
	Created   time.Time
}

// loginStore is a small TTL map, guarded because two operators (or one operator
// with two tabs) can be mid-sign-in at once.
type loginStore struct {
	mu   sync.Mutex
	m    map[string]*pendingLogin
	used map[string]bool
}

func newLoginStore() *loginStore {
	return &loginStore{m: map[string]*pendingLogin{}, used: map[string]bool{}}
}

func (s *loginStore) put(p *pendingLogin) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	id := randomToken()
	p.Created = time.Now()
	s.m[id] = p
	return id
}

func (s *loginStore) take(id string) (*pendingLogin, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	p, ok := s.m[id]
	if !ok || s.used[id] {
		return nil, false
	}
	return p, true
}

// markUsed keeps the entry until it expires so a double-submit of the same
// login id cannot add the account twice.
func (s *loginStore) markUsed(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used[id] = true
}

func (s *loginStore) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	delete(s.used, id)
}

func (s *loginStore) sweepLocked() {
	now := time.Now()
	for id, p := range s.m {
		if now.Sub(p.Created) > loginTTL {
			delete(s.m, id)
			delete(s.used, id)
		}
	}
}

func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return time.Now().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b)
}

// looksLikeEmail is a cheap shape check: enough to catch typos before an
// upstream round trip, deliberately not an RFC 5322 parser.
func looksLikeEmail(s string) bool {
	at := strings.LastIndex(s, "@")
	if at <= 0 || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	return strings.Contains(domain, ".") && !strings.ContainsAny(s, " \t\r\n")
}

// ---- handlers ---------------------------------------------------------------

type loginStartRequest struct {
	Email string `json:"email"`
}

// loginStart sends the verification code.
func (p *Panel) loginStart(w http.ResponseWriter, r *http.Request) {
	var req loginStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	// Reject obvious bad input here rather than letting Clerk answer 422: the
	// operator gets a clear 400 instead of an upstream error they cannot act on.
	email := strings.TrimSpace(req.Email)
	if !looksLikeEmail(email) {
		fail(w, http.StatusBadRequest, "invalid_email", "请输入有效的邮箱地址")
		return
	}
	req.Email = email
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	start, err := p.d.Auth.StartEmailCode(ctx, req.Email)
	if err != nil {
		fail(w, http.StatusBadGateway, "sign_in_failed", err.Error())
		return
	}
	if start.ClientJWT == "" {
		fail(w, http.StatusBadGateway, "no_client_token",
			"Clerk accepted the address but returned no client token in the Authorization header")
		return
	}
	id := p.logins.put(&pendingLogin{
		AttemptID: start.AttemptID,
		ClientJWT: start.ClientJWT,
		Email:     req.Email,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"login_id": id,
		"status":   start.Status,
		"factors":  start.SupportedFirstFactors,
		"hint":     "验证码已发送，10 分钟内有效",
	})
}

type loginVerifyRequest struct {
	LoginID string `json:"login_id"`
	Code    string `json:"code"`
}

type loginPasswordRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// loginPassword signs in with email + password in one step.
//
// This is the preferred path: most Capy accounts have a password, Clerk
// completes it in a single call, and there is no inbox round trip. The password
// is passed straight through to Clerk and is never written to disk or logged.
func (p *Panel) loginPassword(w http.ResponseWriter, r *http.Request) {
	var req loginPasswordRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	email := strings.TrimSpace(req.Email)
	if !looksLikeEmail(email) {
		fail(w, http.StatusBadRequest, "invalid_email", "请输入有效的邮箱地址")
		return
	}
	if req.Password == "" {
		fail(w, http.StatusBadRequest, "missing_password", "请输入密码")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deviceEnrollHTTPTimeout)
	defer cancel()

	res, err := p.d.Auth.StartPassword(ctx, email, req.Password)
	if err != nil {
		fail(w, http.StatusBadGateway, "sign_in_failed", err.Error())
		return
	}
	p.finishLogin(w, r, ctx, res, email)
}

// finishLogin turns a completed Clerk sign-in into a stored, verified account.
func (p *Panel) finishLogin(w http.ResponseWriter, r *http.Request, ctx context.Context, res *capyauth.SignInResult, email string) {
	acc, err := p.enrich(ctx, &store.Account{
		UID:       res.UserID,
		SessionID: res.SessionID,
		ClientJWT: res.ClientJWT,
		Enabled:   true,
		Email:     email,
	})
	if err != nil {
		fail(w, http.StatusBadGateway, "verify_failed", err.Error())
		return
	}
	if err := p.d.Store.Save(acc); err != nil {
		fail(w, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	if err := p.d.Pool.Sync(p.d.Store); err != nil {
		fail(w, http.StatusInternalServerError, "reload_failed", err.Error())
		return
	}
	// Login is considered successful once the account is saved. When the org
	// has no usable device yet, attempt to enroll one automatically; failure
	// becomes a warning instead of failing the sign-in.
	deviceEnrolled, tunnelStarted, warnings := p.autoEnrollOnLogin(ctx, acc)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": acc.UID, "email": acc.Email,
		"org_ids": acc.OrgIDs, "device_id": acc.DeviceID,
		"device_enrolled": deviceEnrolled,
		"tunnel_started":  tunnelStarted,
		"warnings":        warnings,
	})
}

// loginVerify completes the sign-in and adds the account.
func (p *Panel) loginVerify(w http.ResponseWriter, r *http.Request) {
	var req loginVerifyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	pend, ok := p.logins.take(req.LoginID)
	if !ok {
		fail(w, http.StatusNotFound, "login_not_found", "登录会话不存在或已过期，请重新发送验证码")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deviceEnrollHTTPTimeout)
	defer cancel()

	res, err := p.d.Auth.AttemptFirstFactor(ctx, pend.AttemptID, pend.ClientJWT, req.Code)
	if err != nil {
		// Keep the pending entry so the operator can retry a mistyped code,
		// unless Clerk says the attempt is finished or unusable.
		if res == nil || res.Status != "complete" {
			fail(w, http.StatusBadGateway, "verify_failed", err.Error())
			return
		}
	}
	p.logins.markUsed(req.LoginID)
	p.logins.forget(req.LoginID)
	p.finishLogin(w, r, ctx, res, pend.Email)
}
