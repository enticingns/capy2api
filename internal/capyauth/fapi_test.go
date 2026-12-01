package capyauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capy2api/internal/config"
)

// clerkStub replays the two-step password sign-in and records what we sent.
type clerkStub struct {
	requests []recorded
	// jwtForAttempt is what the stub returns as the rotated client token.
	rotated string
}

type recorded struct {
	path        string
	contentType string
	form        map[string]string
	origin      string
	auth        string
}

func (s *clerkStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := recorded{
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			origin:      r.Header.Get("Origin"),
			auth:        r.Header.Get("Authorization"),
		}
		_ = r.ParseForm()
		rec.form = map[string]string{}
		for k := range r.PostForm {
			rec.form[k] = r.PostForm.Get(k)
		}
		s.requests = append(s.requests, rec)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Authorization", "client-jwt-"+strings.TrimPrefix(r.URL.Path, "/v1/client/sign_ins"))

		switch {
		case r.URL.Path == "/v1/client/sign_ins":
			// Identify step: must be identified, otherwise the password attempt
			// is refused with client_state_invalid.
			status := "needs_identifier"
			if rec.form["identifier"] != "" {
				status = "needs_first_factor"
			}
			_, _ = w.Write([]byte(`{"response":{"id":"sia_test","status":"` + status + `"},
				"client":{"id":"client_test","sessions":[]}}`))
		case strings.HasSuffix(r.URL.Path, "/attempt_first_factor"):
			_, _ = w.Write([]byte(`{"response":{"id":"sia_test","status":"complete",
				"created_session_id":"sess_test"},
				"client":{"id":"client_test","sessions":[{"id":"sess_test","user_id":"user_test","status":"active"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newTestManager(t *testing.T, srv *httptest.Server) *Manager {
	t.Helper()
	cfg := config.Defaults()
	cfg.Clerk.FrontendAPI = srv.URL
	cfg.API.UserAgent = "test-agent"
	return NewManager(cfg)
}

// The sign-in endpoint takes form-encoded bodies. Sent as JSON, Clerk answers
// 200 but ignores the identifier and reports needs_identifier — which reads
// like "unknown account" and sends you hunting in the wrong place.
func TestStartPasswordUsesFormEncoding(t *testing.T) {
	stub := &clerkStub{}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	m := newTestManager(t, srv)
	res, err := m.StartPassword(context.Background(), "tester@example.com", "secret")
	if err != nil {
		t.Fatalf("StartPassword: %v", err)
	}
	if res.SessionID != "sess_test" {
		t.Fatalf("session = %q, want sess_test", res.SessionID)
	}
	if res.UserID != "user_test" {
		t.Fatalf("user = %q, want user_test", res.UserID)
	}
	if len(stub.requests) != 2 {
		t.Fatalf("got %d requests, want 2 (identify then attempt)", len(stub.requests))
	}
	for i, r := range stub.requests {
		if !strings.HasPrefix(r.contentType, "application/x-www-form-urlencoded") {
			t.Fatalf("request %d content-type = %q, want form encoding", i, r.contentType)
		}
	}
	if stub.requests[0].form["identifier"] != "tester@example.com" {
		t.Fatalf("identify sent identifier %q", stub.requests[0].form["identifier"])
	}
	if stub.requests[1].form["strategy"] != "password" {
		t.Fatalf("attempt sent strategy %q", stub.requests[1].form["strategy"])
	}
	if stub.requests[1].form["password"] != "secret" {
		t.Fatalf("attempt did not send the password")
	}
}

// The sub-path is attempt_first_factor under the attempt id, not
// attempts/first_factor. Getting it wrong yields a bare 404.
func TestStartPasswordUsesAttemptFirstFactorPath(t *testing.T) {
	stub := &clerkStub{}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	m := newTestManager(t, srv)
	if _, err := m.StartPassword(context.Background(), "tester@example.com", "secret"); err != nil {
		t.Fatalf("StartPassword: %v", err)
	}
	want := "/v1/client/sign_ins/sia_test/attempt_first_factor"
	if got := stub.requests[1].path; got != want {
		t.Fatalf("attempt path = %q, want %q", got, want)
	}
}

// Sending Origin puts Clerk in browser mode, which stops returning the rotated
// client JWT in the Authorization response header — the value these calls exist
// to obtain.
func TestSignInSendsNoOriginHeader(t *testing.T) {
	stub := &clerkStub{}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	m := newTestManager(t, srv)
	if _, err := m.StartPassword(context.Background(), "tester@example.com", "secret"); err != nil {
		t.Fatalf("StartPassword: %v", err)
	}
	for i, r := range stub.requests {
		if r.origin != "" {
			t.Fatalf("request %d sent Origin %q; that suppresses the rotated JWT", i, r.origin)
		}
	}
	if stub.requests[1].auth == "" {
		t.Fatal("attempt did not carry the client token from the identify step")
	}
}

func TestStartPasswordRejectsUnknownIdentifier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Authorization", "client-jwt")
		_, _ = w.Write([]byte(`{"response":{"id":"sia_test","status":"needs_identifier"},
			"client":{"id":"client_test","sessions":[]}}`))
	}))
	defer srv.Close()

	m := newTestManager(t, srv)
	_, err := m.StartPassword(context.Background(), "tester@example.com", "secret")
	if err == nil {
		t.Fatal("expected an error for an unidentified attempt")
	}
	if !strings.Contains(err.Error(), "needs_identifier") {
		t.Fatalf("error should name the status, got %v", err)
	}
}

func TestStartPasswordRequiresBothFields(t *testing.T) {
	m := NewManager(config.Defaults())
	if _, err := m.StartPassword(context.Background(), "", "x"); err == nil {
		t.Fatal("empty email accepted")
	}
	if _, err := m.StartPassword(context.Background(), "tester@example.com", ""); err == nil {
		t.Fatal("empty password accepted")
	}
}

// Email-code sign-in shares the same form-encoding requirement on the create
// call, and the same attempt_first_factor sub-path on the second.
func TestStartEmailCodeUsesFormEncoding(t *testing.T) {
	stub := &clerkStub{}
	srv := httptest.NewServer(stub.handler())
	defer srv.Close()

	m := newTestManager(t, srv)
	start, err := m.StartEmailCode(context.Background(), "tester@example.com")
	if err != nil {
		t.Fatalf("StartEmailCode: %v", err)
	}
	if start.AttemptID != "sia_test" {
		t.Fatalf("attempt id = %q", start.AttemptID)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(stub.requests))
	}
	r := stub.requests[0]
	if !strings.HasPrefix(r.contentType, "application/x-www-form-urlencoded") {
		t.Fatalf("content-type = %q, want form encoding", r.contentType)
	}
	if r.form["strategy"] != "email_code" {
		t.Fatalf("strategy = %q", r.form["strategy"])
	}
	if r.form["identifier"] != "tester@example.com" {
		t.Fatalf("identifier = %q", r.form["identifier"])
	}
}
