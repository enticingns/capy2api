package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capy2api/internal/config"
	"capy2api/internal/pool"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

type fakeKeys struct {
	specs []config.APIKeySpec
}

func (f *fakeKeys) APIKeys() []config.APIKeySpec { return append([]config.APIKeySpec(nil), f.specs...) }
func (f *fakeKeys) SetAPIKeys(s []config.APIKeySpec) error {
	f.specs = append([]config.APIKeySpec(nil), s...)
	return nil
}

type fakeStatus struct{}

func (fakeStatus) StatusSnapshot() map[string]any {
	return map[string]any{"sticky": map[string]any{"entries": 1}}
}

type fakeModels struct{}

func (fakeModels) FreeModels(context.Context) ([]upstream.FreeModel, error) {
	return []upstream.FreeModel{{ID: "deepseek/deepseek-v4.1-flash-ads", Ads: true}}, nil
}

func TestPanelKeysAndOverview(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = "panel-secret"
	cfg.Pool.Strategy = "round_robin"
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	acc := &store.Account{UID: "u1", SessionID: "sess_1", OrgIDs: []string{"org_1"}, DeviceID: "device_1", Enabled: true}
	if err := st.Save(acc); err != nil {
		t.Fatal(err)
	}
	p := pool.New(cfg)
	if err := p.Sync(st); err != nil {
		t.Fatal(err)
	}
	fk := &fakeKeys{specs: []config.APIKeySpec{{Name: "alice", Key: "supersecret-keyvalue", RPM: 10}}}
	saved := 0
	ui := New(Deps{
		APIKey:     cfg.APIKey,
		Keys:       fk,
		Status:     fakeStatus{},
		Models:     fakeModels{},
		Store:      st,
		Pool:       p,
		Cfg:        cfg,
		SaveConfig: func(*config.Config) error { saved++; return nil },
	})
	mux := http.NewServeMux()
	ui.Routes(mux)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer panel-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	res := do("GET", "/panel/api/keys", "")
	if res.Code != http.StatusOK {
		t.Fatalf("GET keys status = %d: %s", res.Code, res.Body.String())
	}
	if strings.Contains(res.Body.String(), "supersecret-keyvalue") {
		t.Fatal("GET keys leaked the full secret")
	}
	if !strings.Contains(res.Body.String(), "supe…alue") {
		t.Fatalf("GET keys missing masked value: %s", res.Body.String())
	}

	// Saving with an empty key keeps the existing secret for that name.
	res = do("POST", "/panel/api/keys", `{"keys":[{"name":"alice","key":"","rpm":5}]}`)
	if res.Code != http.StatusOK {
		t.Fatalf("POST keys status = %d: %s", res.Code, res.Body.String())
	}
	if len(fk.specs) != 1 || fk.specs[0].Key != "supersecret-keyvalue" || fk.specs[0].RPM != 5 {
		t.Fatalf("saved specs = %+v", fk.specs)
	}
	if saved != 1 {
		t.Fatalf("SaveConfig calls = %d, want 1", saved)
	}

	// Unauthenticated access is rejected.
	req := httptest.NewRequest("GET", "/panel/api/keys", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", rec.Code)
	}

	res = do("GET", "/panel/api/overview", "")
	if res.Code != http.StatusOK {
		t.Fatalf("overview status = %d: %s", res.Code, res.Body.String())
	}
	var ov map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &ov); err != nil {
		t.Fatalf("overview JSON: %v", err)
	}
	if _, ok := ov["server"]; !ok {
		t.Fatal("overview missing server status")
	}
	if _, ok := ov["pool"]; !ok {
		t.Fatal("overview missing pool")
	}
	accounts, _ := ov["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("overview accounts = %v", ov["accounts"])
	}
}
