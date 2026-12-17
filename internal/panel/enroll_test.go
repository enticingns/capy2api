package panel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/config"
	"capy2api/internal/pool"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

func TestEnrollDeviceWithJWTUpdatesAccount(t *testing.T) {
	var approved, polled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/devices/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"userCode": "ABCD-EFGH", "deviceCode": "dev_code",
				"verificationUrl": "https://capy.ai/device", "pollIntervalSeconds": 1,
			})
		case "/app/orgs/org_1/devices/code/approve":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["userCode"] != "ABCD-EFGH" || body["name"] != "capy-host-1" {
				t.Errorf("approve body = %+v", body)
			}
			approved = true
			_, _ = w.Write([]byte(`{}`))
		case "/app/devices/code/poll":
			polled = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "approved",
				"enrolled": map[string]any{
					"orgId": "org_1", "token": "capyd_secret",
					"device": map[string]any{"id": "device_new", "name": "capy-host-1"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.API.Base = srv.URL
	cfg.API.Prefix = "/app"
	cfg.DeviceTunnel.RandomizeName = true
	p := &Panel{d: Deps{Cfg: cfg, Client: upstream.NewClient(cfg)}}
	acc := &store.Account{UID: "u1", SessionID: "s1", OrgIDs: []string{"org_1"}, Enabled: true}

	info, err := p.enrollDeviceWithJWT(context.Background(), acc, "jwt_test", "capy-host-1")
	if err != nil {
		t.Fatalf("enrollDeviceWithJWT: %v", err)
	}
	if !approved || !polled {
		t.Fatalf("approved=%v polled=%v", approved, polled)
	}
	if info.UserCode != "ABCD-EFGH" || info.VerificationURL != "https://capy.ai/device" {
		t.Fatalf("info = %+v", info)
	}
	if acc.DeviceID != "device_new" || acc.DeviceName != "capy-host-1" || acc.DeviceToken != "capyd_secret" {
		t.Fatalf("account device fields = %+v", acc)
	}
}

func TestAutoEnrollOnLoginPersistsAndSyncsPool(t *testing.T) {
	clerk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/client/sessions/sess_1/tokens" {
			http.NotFound(w, r)
			return
		}
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
		payload := base64.RawURLEncoding.EncodeToString([]byte(
			fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())))
		_ = json.NewEncoder(w).Encode(map[string]any{"jwt": header + "." + payload + ".sig"})
	}))
	defer clerk.Close()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/devices/code":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"userCode": "CODE", "deviceCode": "dev_code", "pollIntervalSeconds": 1,
			})
		case "/app/orgs/org_1/devices/code/approve":
			_, _ = w.Write([]byte(`{}`))
		case "/app/devices/code/poll":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "approved",
				"enrolled": map[string]any{
					"orgId": "org_1", "token": "capyd_auto",
					"device": map[string]any{"id": "device_auto", "name": "auto-host"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	cfg := config.Defaults()
	cfg.API.Base = up.URL
	cfg.API.Prefix = "/app"
	cfg.Clerk.FrontendAPI = clerk.URL
	cfg.DeviceTunnel.RandomizeName = true
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{UID: "u2", SessionID: "sess_1", ClientJWT: "client_jwt", OrgIDs: []string{"org_1"}, Enabled: true}
	if err := st.Save(acc); err != nil {
		t.Fatal(err)
	}
	pl := pool.New(cfg)
	if err := pl.Sync(st); err != nil {
		t.Fatal(err)
	}
	p := &Panel{d: Deps{
		Cfg: cfg, Store: st, Pool: pl, Client: upstream.NewClient(cfg), Auth: capyauth.NewManager(cfg),
	}}

	enrolled, tunnelStarted, warnings := p.autoEnrollOnLogin(context.Background(), acc)
	if !enrolled || tunnelStarted || len(warnings) != 0 {
		t.Fatalf("enrolled=%v tunnel=%v warnings=%v", enrolled, tunnelStarted, warnings)
	}
	stored, err := st.Get("u2")
	if err != nil {
		t.Fatal(err)
	}
	if stored.DeviceID != "device_auto" || stored.DeviceToken != "capyd_auto" {
		t.Fatalf("stored account = %+v", stored)
	}
	if entry := pl.Get("u2"); entry == nil || entry.Acc.DeviceID != "device_auto" {
		t.Fatalf("pool entry after auto-enroll = %+v", entry)
	}
}
