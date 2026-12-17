package capyauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"capy2api/internal/netutil"
)

// This file implements Capy's email-code sign-in against Clerk's frontend API,
// so an operator can add an account without a Windows desktop to import from.
//
// The flow, read off clerk-js 6.48.1 (SignIn.attemptFirstFactor posts
// _basePost({action:"attempt_first_factor"}) against pathRoot "/client/sign_ins"):
//
//	POST /v1/client/sign_ins                                  {identifier, strategy}
//	  -> sends the code, returns the attempt id and a fresh client JWT in the
//	     Authorization response header
//	POST /v1/client/sign_ins/{id}/attempt_first_factor        form: strategy, code
//	  -> completes the factor, returns created_session_id and a rotated client JWT
//
// Two details cost real time to find and are easy to regress:
//   - the sub-path is "attempt_first_factor", not "attempts/first_factor";
//   - the attempt endpoint takes form-encoded bodies. Sent as JSON it answers
//     422 "strategy must be included", which reads like a validation problem
//     rather than an encoding one.
//
// Sign-up is out of reach: POST /v1/client/sign_ups requires a captcha token,
// so this only signs in accounts that already exist.

// SignInStart is the result of submitting an identifier.
type SignInStart struct {
	// AttemptID is the Clerk sign_in_attempt id (sia_...).
	AttemptID string
	// ClientJWT is the client token to present on the next call. Clerk rotates
	// it on every response, so always keep the newest one.
	ClientJWT string
	// Status is the attempt status, e.g. needs_first_factor.
	Status string
	// SupportedFirstFactors lists the strategies this identifier may use.
	SupportedFirstFactors []string
}

// SignInResult is the outcome of submitting a verification code.
type SignInResult struct {
	// Status is complete when the sign-in finished, otherwise needs_second_factor
	// or needs_client_trust.
	Status string
	// SessionID is the created Clerk session (sess_...). Set when Status is complete.
	SessionID string
	// UserID is the signed-in user (user_...), when Clerk reports it.
	UserID string
	// ClientJWT is the rotated client token. Store this one, not the one from
	// SignInStart: the earlier token is superseded.
	ClientJWT string
}

// fapiEnvelope is Clerk's standard response wrapper.
type fapiEnvelope struct {
	Response json.RawMessage `json:"response"`
	Client   struct {
		ID       string `json:"id"`
		Sessions []struct {
			ID     string `json:"id"`
			UserID string `json:"user_id"`
			Status string `json:"status"`
		} `json:"sessions"`
		SignIn *struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"sign_in"`
	} `json:"client"`
	Errors []struct {
		Message     string `json:"message"`
		LongMessage string `json:"long_message"`
		Code        string `json:"code"`
	} `json:"errors"`
}

// clerkError turns a Clerk error envelope into an error, preferring the long
// message because the short one is usually just "is invalid".
func clerkError(op string, status int, env fapiEnvelope) error {
	if len(env.Errors) == 0 {
		return fmt.Errorf("%s: http %d", op, status)
	}
	e := env.Errors[0]
	msg := e.LongMessage
	if msg == "" {
		msg = e.Message
	}
	return fmt.Errorf("%s: %s (%s)", op, msg, e.Code)
}

// StartEmailCode asks Clerk to send a sign-in code to email.
func (m *Manager) StartEmailCode(ctx context.Context, email string) (*SignInStart, error) {
	email = strings.TrimSpace(email)
	if email == "" || !strings.Contains(email, "@") {
		return nil, fmt.Errorf("a valid email address is required")
	}
	// Form-encoded, not JSON. Posting this endpoint JSON still answers 200 but
	// leaves the attempt at needs_identifier — the identifier is ignored and no
	// code is sent. It reads like "unknown account", which sends you looking in
	// the wrong place.
	body := url.Values{
		"identifier": {email},
		"strategy":   {"email_code"},
	}
	jwt, env, status, err := m.fapi(ctx, http.MethodPost, "/v1/client/sign_ins", "application/x-www-form-urlencoded", []byte(body.Encode()))
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, clerkError("sign_in", status, env)
	}
	var resp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(env.Response, &resp); err != nil {
		return nil, fmt.Errorf("parse sign_in: %w", err)
	}
	if resp.ID == "" {
		return nil, fmt.Errorf("sign_in returned no attempt id")
	}
	out := &SignInStart{AttemptID: resp.ID, ClientJWT: jwt, Status: resp.Status}
	out.SupportedFirstFactors = firstFactorStrategies(env.Response)
	return out, nil
}

// firstFactorStrategies lists supported_first_factors[].strategy, best effort.
func firstFactorStrategies(raw json.RawMessage) []string {
	var resp struct {
		SupportedFirstFactors []struct {
			Strategy string `json:"strategy"`
		} `json:"supported_first_factors"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return nil
	}
	out := make([]string, 0, len(resp.SupportedFirstFactors))
	for _, f := range resp.SupportedFirstFactors {
		if f.Strategy != "" {
			out = append(out, f.Strategy)
		}
	}
	return out
}

// AttemptFirstFactor submits the emailed code and finishes the sign-in.
func (m *Manager) AttemptFirstFactor(ctx context.Context, attemptID, clientJWT, code string) (*SignInResult, error) {
	attemptID = strings.TrimSpace(attemptID)
	code = strings.TrimSpace(code)
	if attemptID == "" || clientJWT == "" {
		return nil, fmt.Errorf("attempt id and client token are required")
	}
	if code == "" {
		return nil, fmt.Errorf("verification code is required")
	}
	form := url.Values{
		"strategy": {"email_code"},
		"code":     {code},
	}
	path := "/v1/client/sign_ins/" + url.PathEscape(attemptID) + "/attempt_first_factor"
	jwt, env, status, err := m.fapiWithToken(ctx, path, "application/x-www-form-urlencoded", []byte(form.Encode()), clientJWT)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, clerkError("attempt_first_factor", status, env)
	}

	var resp struct {
		Status           string `json:"status"`
		CreatedSessionID string `json:"created_session_id"`
	}
	if err := json.Unmarshal(env.Response, &resp); err != nil {
		return nil, fmt.Errorf("parse attempt: %w", err)
	}
	out := &SignInResult{Status: resp.Status, SessionID: resp.CreatedSessionID, ClientJWT: jwt}

	// Fall back to the client object when created_session_id is absent.
	for _, s := range env.Client.Sessions {
		if s.ID == "" {
			continue
		}
		if out.SessionID == "" {
			out.SessionID = s.ID
		}
		if s.ID == out.SessionID {
			out.UserID = s.UserID
		}
	}
	if out.Status == "" && env.Client.SignIn != nil {
		out.Status = env.Client.SignIn.Status
	}
	if out.Status != "" && out.Status != "complete" {
		return out, fmt.Errorf("sign-in needs more steps (status %s); use the desktop import for this account", out.Status)
	}
	if out.SessionID == "" {
		return out, fmt.Errorf("sign-in reported complete but returned no session id")
	}
	return out, nil
}

// StartPassword signs in with identifier + password.
//
// This is two calls, not one. Posting {identifier, password} together leaves the
// attempt at status needs_identifier — Clerk only identifies on the first call
// and only accepts a factor on the second:
//
//	POST /v1/client/sign_ins                                  {identifier}
//	POST /v1/client/sign_ins/{id}/attempt_first_factor        form: strategy=password, password
//
// The password is never logged and never persisted; it exists only inside this
// call's request body.
func (m *Manager) StartPassword(ctx context.Context, email, password string) (*SignInResult, error) {
	email = strings.TrimSpace(email)
	if email == "" || !strings.Contains(email, "@") {
		return nil, fmt.Errorf("a valid email address is required")
	}
	if password == "" {
		return nil, fmt.Errorf("password is required")
	}

	// Step 1: identify. Must be form-encoded: as JSON Clerk ignores the
	// identifier and reports needs_identifier, which looks like a bad account
	// rather than a bad request.
	identify := url.Values{"identifier": {email}}
	jwt, env, status, err := m.fapi(ctx, http.MethodPost, "/v1/client/sign_ins", "application/x-www-form-urlencoded", []byte(identify.Encode()))
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, clerkError("sign_in(identify)", status, env)
	}
	var attempt struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(env.Response, &attempt); err != nil {
		return nil, fmt.Errorf("parse sign_in: %w", err)
	}
	if attempt.ID == "" {
		return nil, fmt.Errorf("sign_in returned no attempt id")
	}
	if attempt.Status == "needs_identifier" {
		// Clerk kept the attempt unidentified: the address is unknown to it.
		return nil, fmt.Errorf("Capy 不认识这个邮箱（status=needs_identifier），请确认账号是否存在")
	}
	if jwt == "" {
		return nil, fmt.Errorf("sign_in returned no client token")
	}

	// Step 2: submit the password as the first factor.
	form := url.Values{"strategy": {"password"}, "password": {password}}
	path := "/v1/client/sign_ins/" + url.PathEscape(attempt.ID) + "/attempt_first_factor"
	jwt2, env2, status2, err := m.fapiWithToken(ctx, path, "application/x-www-form-urlencoded", []byte(form.Encode()), jwt)
	if err != nil {
		return nil, err
	}

	out := &SignInResult{ClientJWT: jwt2}
	if status2 != http.StatusOK {
		// Surface Clerk's own message: form_password_incorrect, too_many_requests
		// and captcha_missing_token all read fine to an operator.
		return out, clerkError("attempt_first_factor(password)", status2, env2)
	}
	if jwt2 == "" {
		out.ClientJWT = jwt
	}

	var resp struct {
		Status           string `json:"status"`
		CreatedSessionID string `json:"created_session_id"`
	}
	if err := json.Unmarshal(env2.Response, &resp); err != nil {
		return out, fmt.Errorf("parse attempt: %w", err)
	}
	out.Status = resp.Status
	out.SessionID = resp.CreatedSessionID
	for _, s := range env2.Client.Sessions {
		if out.SessionID == "" {
			out.SessionID = s.ID
		}
		if s.ID == out.SessionID {
			out.UserID = s.UserID
		}
	}
	if out.Status != "complete" {
		if out.Status == "" {
			out.Status = "unknown"
		}
		return out, fmt.Errorf("账号需要额外验证（status=%s），请改用桌面端导入", out.Status)
	}
	if out.SessionID == "" {
		return out, fmt.Errorf("sign-in completed but returned no session id")
	}
	return out, nil
}

// fapi performs a frontend API call without a client token.
func (m *Manager) fapi(ctx context.Context, method, path, contentType string, body []byte) (string, fapiEnvelope, int, error) {
	return m.fapiWithToken(ctx, path, contentType, body, "")
}

// fapiWithToken performs a frontend API call, returning the rotated client JWT
// from the Authorization response header alongside the decoded envelope.
func (m *Manager) fapiWithToken(ctx context.Context, path, contentType string, body []byte, clientJWT string) (string, fapiEnvelope, int, error) {
	var env fapiEnvelope
	base := strings.TrimRight(m.cfg.Clerk.FrontendAPI, "/")
	if base == "" {
		return "", env, 0, fmt.Errorf("clerk frontend api not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, strings.NewReader(string(body)))
	if err != nil {
		return "", env, 0, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", m.cfg.API.UserAgent)
	// Deliberately no Origin header. Sending Origin puts Clerk in browser mode:
	// it then answers 200 but stops returning the rotated client JWT in the
	// Authorization response header, which is the value these calls exist to
	// obtain. The token-refresh path (/tokens) is the opposite case and does
	// need Origin, because there it shapes the session JWT's azp claim.
	if clientJWT != "" {
		req.Header.Set("Authorization", "Bearer "+clientJWT)
	}

	client := m.client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, Transport: netutil.NewTransport(30 * time.Second)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", env, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", env, resp.StatusCode, err
	}
	rotated := resp.Header.Get("Authorization")
	_ = json.Unmarshal(raw, &env)
	return rotated, env, resp.StatusCode, nil
}
