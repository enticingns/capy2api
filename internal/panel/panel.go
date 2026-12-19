// Package panel serves the operator UI: account management, pool status and
// model policy, all behind the same bearer key as the OpenAI surface.
//
// It deliberately shares one credential with /v1/*: this gateway is a
// single-operator tool, and a second password would be another thing to leak.
package panel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/config"
	"capy2api/internal/devicetunnel"
	"capy2api/internal/pool"
	"capy2api/internal/publicapi"
	"capy2api/internal/reqlog"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

//go:embed index.html app.js
var assets embed.FS

// Deps is everything the panel needs from the server.
type Deps struct {
	APIKey     string
	Store      *store.Store
	Pool       *pool.Pool
	Auth       *capyauth.Manager
	Client     *upstream.Client
	Cfg        *config.Config
	ConfigPath string
	// SaveConfig persists cfg back to ConfigPath. Optional; nil disables the
	// write endpoints.
	SaveConfig func(*config.Config) error
	// Tunnels reports and manages the per-account device tunnels. Optional:
	// nil means the feature is off and the panel hides it.
	Tunnels *devicetunnel.Manager
	// Logs is the in-memory log ring. Optional; nil hides the log view.
	Logs *Ring
	// RequestLog holds per-request metrics and the optional archive.
	RequestLog *reqlog.Recorder
}

// Panel handles /panel/*.
type Panel struct {
	d Deps
	// logins holds in-flight email-code sign-ins. See login.go.
	logins *loginStore
}

// New builds a Panel.
func New(d Deps) *Panel { return &Panel{d: d, logins: newLoginStore()} }

// Routes registers the panel on mux.
func (p *Panel) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /panel/{$}", p.index)
	mux.HandleFunc("GET /panel/app.js", p.appJS)

	mux.HandleFunc("GET /panel/api/overview", p.guard(p.overview))
	mux.HandleFunc("GET /panel/api/models", p.guard(p.models))
	mux.HandleFunc("GET /panel/api/usage", p.guard(p.usage))
	mux.HandleFunc("GET /panel/api/config", p.guard(p.getConfig))
	mux.HandleFunc("POST /panel/api/config", p.guard(p.saveConfig))

	mux.HandleFunc("POST /panel/api/accounts/import", p.guard(p.importAccount))
	mux.HandleFunc("POST /panel/api/accounts/add", p.guard(p.addAccount))

	// Email-code sign-in: a way to add an account that needs no Windows host.
	mux.HandleFunc("POST /panel/api/login/password", p.guard(p.loginPassword))
	mux.HandleFunc("POST /panel/api/login/start", p.guard(p.loginStart))
	mux.HandleFunc("POST /panel/api/login/verify", p.guard(p.loginVerify))
	mux.HandleFunc("POST /panel/api/accounts/{uid}/enable", p.guard(p.setEnabled(true)))
	mux.HandleFunc("POST /panel/api/accounts/{uid}/disable", p.guard(p.setEnabled(false)))
	mux.HandleFunc("POST /panel/api/accounts/{uid}/test", p.guard(p.testAccount))
	mux.HandleFunc("POST /panel/api/accounts/{uid}/device/enroll", p.guard(p.deviceEnroll))
	mux.HandleFunc("POST /panel/api/accounts/{uid}/remove", p.guard(p.removeAccount))

	// Logs: the in-memory ring answers "what just happened"; the request log
	// answers "how is it behaving" with counters and an optional archive.
	mux.HandleFunc("GET /panel/api/logs", p.guard(p.logs))
	mux.HandleFunc("GET /panel/api/request_metrics", p.guard(p.requestMetrics))
	mux.HandleFunc("GET /panel/api/request_logs", p.guard(p.requestLogs))
}

// guard enforces the bearer key with a constant-time comparison.
//
// The digest step keeps the comparison length-independent, so a timing observer
// learns nothing about the key from how far a mismatch got.
func (p *Panel) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if p.d.APIKey != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			want := sha256.Sum256([]byte(p.d.APIKey))
			have := sha256.Sum256([]byte(got))
			if subtle.ConstantTimeCompare(want[:], have[:]) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error": map[string]string{"code": "invalid_api_key", "message": "invalid api key"},
				})
				return
			}
		}
		h(w, r)
	}
}

func (p *Panel) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/panel/" && r.URL.Path != "/panel" {
		http.NotFound(w, r)
		return
	}
	body, err := assets.ReadFile("index.html")
	if err != nil {
		http.Error(w, "ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The page is served publicly but carries no secrets; the key is typed in.
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'")
	_, _ = w.Write(body)
}

func (p *Panel) appJS(w http.ResponseWriter, r *http.Request) {
	body, err := assets.ReadFile("app.js")
	if err != nil {
		http.Error(w, "ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

// ---- overview ---------------------------------------------------------------

// accountView is one row of the account table.
type accountView struct {
	UID       string    `json:"uid"`
	Email     string    `json:"email,omitempty"`
	Name      string    `json:"name,omitempty"`
	SessionID string    `json:"session_id"`
	OrgIDs    []string  `json:"org_ids"`
	DeviceID  string    `json:"device_id,omitempty"`
	Enabled   bool      `json:"enabled"`
	Healthy   bool      `json:"healthy"`
	InFlight  int       `json:"in_flight"`
	Fails     int       `json:"fails"`
	LastError string    `json:"last_error,omitempty"`
	LastUsed  time.Time `json:"last_used,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// HasAPIKey reports whether this account streams over the public API
	// (native SSE) rather than the polling fallback.
	HasAPIKey bool `json:"has_api_key"`
	// DeviceOnline is the last observed device connectivity. False with a
	// DeviceID means threads cannot run until something connects.
	DeviceOnline bool `json:"device_online"`
	// Warnings are operator-actionable problems that do not block saving.
	Warnings []string `json:"warnings,omitempty"`
}

func (p *Panel) overview(w http.ResponseWriter, r *http.Request) {
	accts, err := p.d.Store.List()
	if err != nil {
		fail(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	views := make([]accountView, 0, len(accts))
	for _, a := range accts {
		v := accountView{
			UID: a.UID, Email: a.Email, Name: a.Name,
			SessionID: a.SessionID, OrgIDs: a.OrgIDs, DeviceID: a.DeviceID,
			Enabled: a.Enabled, CreatedAt: a.CreatedAt, HasAPIKey: a.APIKey != "",
			DeviceOnline: a.DeviceOnline,
		}
		if len(a.OrgIDs) == 0 {
			v.Warnings = append(v.Warnings, "no organization bound")
		}
		// A live tunnel is the authority on connectivity; the cached flag is
		// only the last observation by a "test", and goes stale as soon as the
		// device connects or disconnects. Settle it before judging warnings,
		// otherwise an online account keeps a stale "offline" complaint.
		tunnelKnown := false
		if p.d.Tunnels != nil && a.DeviceToken != "" {
			online, terr, enabled := p.d.Tunnels.Status(a.UID)
			if enabled {
				v.DeviceOnline = online
				tunnelKnown = true
				if terr != "" && !online {
					v.Warnings = append(v.Warnings, "tunnel: "+terr)
				}
			}
		}
		if a.DeviceID == "" {
			v.Warnings = append(v.Warnings, "no device id: thread creation will fail")
		} else if !v.DeviceOnline {
			// Judge from the effective value, and only once something has
			// actually observed the device, so a fresh account is not flagged
			// before its first check.
			if tunnelKnown || !a.DeviceCheckedAt.IsZero() {
				v.Warnings = append(v.Warnings, "device offline: nothing is connected to the Capy device tunnel")
			}
		}
		if e := p.d.Pool.Get(a.UID); e != nil {
			v.Healthy = e.Healthy()
			v.InFlight = e.InFlight()
			v.Fails = e.Fails()
			v.LastError = e.LastError()
			v.LastUsed = e.LastUsed()
		}
		views = append(views, v)
	}

	free, _ := p.freeModels(r.Context())

	writeJSON(w, http.StatusOK, map[string]any{
		"service":  "capy2api",
		"accounts": views,
		"pool": map[string]any{
			"loaded":   p.d.Pool.Count(),
			"strategy": p.d.Cfg.Pool.Strategy,
		},
		"models": map[string]any{
			"ads_only": p.d.Cfg.Models.AdsOnly,
			"free":     free,
		},
		"auth_dir": p.d.Store.Dir(),
	})
}

// freeModels returns the discovered free set for display; errors are not fatal.
func (p *Panel) freeModels(ctx context.Context) ([]upstream.FreeModel, error) {
	l, err := p.d.Pool.Acquire(ctx, nil, "")
	if err != nil {
		return nil, err
	}
	defer l.Release()
	acc := l.Acc
	jwt, err := p.d.Auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		return nil, err
	}
	return p.d.Client.ListFreeModels(ctx, jwt, acc.DefaultOrg())
}

func (p *Panel) models(w http.ResponseWriter, r *http.Request) {
	free, err := p.freeModels(r.Context())
	if err != nil {
		fail(w, http.StatusBadGateway, "discovery_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"free": free})
}

// usageRow is one account's billed totals.
type usageRow struct {
	UID     string             `json:"uid"`
	Email   string             `json:"email,omitempty"`
	HasKey  bool               `json:"has_api_key"`
	Usage   *publicapi.Usage   `json:"usage,omitempty"`
	Balance *publicapi.Balance `json:"balance,omitempty"`
	Error   string             `json:"error,omitempty"`
}

// usage reports billed totals and remaining credit per account.
//
// Each account is its own org API key, so this is one pair of calls per
// account. They run concurrently with a small cap: enough that a handful of
// accounts does not take N round trips, not so many that Capy sees a burst.
// Accounts without a key are reported with has_api_key=false rather than an
// error, because polling-only accounts simply have no usage to show.
func (p *Panel) usage(w http.ResponseWriter, r *http.Request) {
	accts, err := p.d.Store.List()
	if err != nil {
		fail(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	rows := make([]*usageRow, len(accts))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup

	for i, a := range accts {
		rows[i] = &usageRow{UID: a.UID, Email: a.Email, HasKey: a.APIKey != ""}
		if a.APIKey == "" {
			continue
		}
		wg.Add(1)
		go func(row *usageRow, key string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			cli := publicapi.New(p.d.Cfg, key)

			// Keep whichever call succeeded: usage and balance come from
			// different tables, and one being unavailable should not blank both.
			u, uerr := cli.GetUsage(ctx)
			b, berr := cli.GetBalance(ctx)
			row.Usage, row.Balance = u, b
			if uerr != nil && berr != nil {
				row.Error = uerr.Error()
			}
		}(rows[i], a.APIKey)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{"accounts": rows})
}

// ---- account mutations ------------------------------------------------------

// addRequest accepts either a full credential or just what a profile dump gave.
type addRequest struct {
	UID       string   `json:"uid"`
	SessionID string   `json:"session_id"`
	ClientJWT string   `json:"client_jwt"`
	OrgIDs    []string `json:"org_ids"`
	DeviceID  string   `json:"device_id"`
	Email     string   `json:"email"`
	Name      string   `json:"name"`
}

func (p *Panel) addAccount(w http.ResponseWriter, r *http.Request) {
	var req addRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.ClientJWT = strings.TrimSpace(req.ClientJWT)
	if req.SessionID == "" || req.ClientJWT == "" {
		fail(w, http.StatusBadRequest, "missing_fields", "session_id and client_jwt are required")
		return
	}
	if !strings.HasPrefix(req.SessionID, "sess_") {
		fail(w, http.StatusBadRequest, "bad_session_id", "session_id must start with sess_")
		return
	}
	// A JWT is three dot-separated base64url segments; anything else is a paste
	// error and would only surface later as a confusing 401.
	if strings.Count(req.ClientJWT, ".") != 2 || !strings.HasPrefix(req.ClientJWT, "eyJ") {
		fail(w, http.StatusBadRequest, "bad_client_jwt", "client_jwt does not look like a JWT")
		return
	}

	acc, err := p.enrich(r.Context(), &store.Account{
		UID:       req.UID,
		SessionID: req.SessionID,
		ClientJWT: req.ClientJWT,
		OrgIDs:    req.OrgIDs,
		DeviceID:  req.DeviceID,
		Email:     req.Email,
		Name:      req.Name,
		Enabled:   true,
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
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": acc.UID, "email": acc.Email,
		"org_ids": acc.OrgIDs, "device_id": acc.DeviceID,
	})
}

// importRequest names a profile directory; empty means the default location.
type importRequest struct {
	ProfileDir string `json:"profile_dir"`
}

func (p *Panel) importAccount(w http.ResponseWriter, r *http.Request) {
	var req importRequest
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req)
	cred, err := readProfile(req.ProfileDir)
	if err != nil {
		// Not an error condition on Linux hosts: the panel simply cannot see a
		// desktop profile there, and the operator should paste instead.
		fail(w, http.StatusBadRequest, "import_unavailable", err.Error())
		return
	}
	acc, err := p.enrich(r.Context(), &store.Account{
		UID:       cred.UID,
		SessionID: cred.SessionID,
		ClientJWT: cred.ClientJWT,
		OrgIDs:    cred.OrgIDs,
		DeviceID:  cred.DeviceID,
		Enabled:   true,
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
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": acc.UID, "email": acc.Email,
		"org_ids": acc.OrgIDs, "device_id": acc.DeviceID,
	})
}

// enrich validates the credential against the live API and fills in the
// profile fields the caller could not know. A credential that fails here is
// rejected rather than stored, so the panel never shows a dead account as fine.
func (p *Panel) enrich(ctx context.Context, acc *store.Account) (*store.Account, error) {
	jwt, err := p.d.Auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		return nil, err
	}
	me, err := p.d.Client.GetMe(ctx, jwt)
	if err != nil {
		return nil, err
	}
	if me.ID == "" {
		return nil, errors.New("upstream returned no user id")
	}
	// The session's real owner wins over anything the caller claimed.
	acc.UID = me.ID
	if me.Email != "" {
		acc.Email = me.Email
	}
	if name := strings.TrimSpace(me.FirstName + " " + me.LastName); name != "" {
		acc.Name = name
	}
	if orgs, err := p.d.Client.ListOrganizations(ctx, jwt); err == nil && len(orgs) > 0 {
		acc.OrgIDs = acc.OrgIDs[:0]
		for _, o := range orgs {
			acc.OrgIDs = append(acc.OrgIDs, o.ID)
		}
	}
	// A sign-in yields no device, but Capy needs one to start a thread. Pick the
	// org's connected device so an account added from the panel is usable
	// without also importing from the desktop. If the org has none, leave it
	// blank and let the panel warn.
	if acc.DeviceID == "" {
		if devs, err := p.d.Client.ListDevices(ctx, jwt, acc.DefaultOrg()); err == nil {
			acc.DeviceID = pickDevice(devs)
		}
	}
	// Mint an org API key when we do not already have one: it switches the chat
	// path to native SSE and never needs a token refresh. Re-adding an existing
	// account must not mint a second key, so reuse whatever is on disk.
	if existing, err := p.d.Store.Get(acc.UID); err == nil && existing.APIKey != "" {
		acc.APIKey = existing.APIKey
	}
	if acc.APIKey == "" && acc.DefaultOrg() != "" {
		if key, err := p.d.Client.MintAPIKey(ctx, jwt, acc.DefaultOrg(), "capy2api-gateway"); err == nil {
			acc.APIKey = key
		} else {
			// Not fatal: the account still works over the polling path.
			log.Printf("panel: mint api key for %s failed: %v", acc.UID, err)
		}
	}
	return acc, nil
}

// pickDevice chooses which enrolled device to bind threads to: a connected one
// first, then the most recently seen, skipping revoked entries.
func pickDevice(devs []upstream.Device) string {
	var best *upstream.Device
	for i := range devs {
		d := &devs[i]
		if d.ID == "" || d.RevokedAt != "" {
			continue
		}
		if best == nil {
			best = d
			continue
		}
		if d.Connected && !best.Connected {
			best = d
			continue
		}
		if d.Connected == best.Connected && d.LastConnectedAt > best.LastConnectedAt {
			best = d
		}
	}
	if best == nil {
		return ""
	}
	return best.ID
}

func (p *Panel) setEnabled(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid := r.PathValue("uid")
		acc, err := p.d.Store.Get(uid)
		if err != nil {
			fail(w, http.StatusNotFound, "not_found", "no such account")
			return
		}
		acc.Enabled = on
		if err := p.d.Store.Save(acc); err != nil {
			fail(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
		if err := p.d.Pool.Sync(p.d.Store); err != nil {
			fail(w, http.StatusInternalServerError, "reload_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "enabled": on})
	}
}

// testAccount re-runs the credential against the live API without changing
// anything else, so an operator can distinguish "broken token" from "bad day
// upstream".
func (p *Panel) testAccount(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	acc, err := p.d.Store.Get(uid)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such account")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	started := time.Now()
	jwt, err := p.d.Auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "stage": "token", "error": err.Error()})
		return
	}
	me, err := p.d.Client.GetMe(ctx, jwt)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "stage": "me", "error": err.Error()})
		return
	}
	res := map[string]any{
		"ok":      true,
		"ms":      time.Since(started).Milliseconds(),
		"email":   me.Email,
		"user_id": me.ID,
	}
	// Backfill display fields that older imports never captured, and repair
	// transport fields an older account may lack. A test that proves the account
	// works should also leave it fully configured.
	changed := false
	if acc.Email != me.Email || (acc.Name == "" && me.FirstName != "") {
		acc.Email = me.Email
		if n := strings.TrimSpace(me.FirstName + " " + me.LastName); n != "" {
			acc.Name = n
		}
		changed = true
	}
	if acc.DeviceID == "" && acc.DefaultOrg() != "" {
		if devs, derr := p.d.Client.ListDevices(ctx, jwt, acc.DefaultOrg()); derr == nil {
			if id := pickDevice(devs); id != "" {
				acc.DeviceID = id
				changed = true
				res["device_id"] = id
			}
		}
	}
	if acc.APIKey == "" && acc.DefaultOrg() != "" {
		if key, kerr := p.d.Client.MintAPIKey(ctx, jwt, acc.DefaultOrg(), "capy2api-gateway"); kerr == nil {
			acc.APIKey = key
			changed = true
			res["api_key_minted"] = true
		}
	}
	// Record whether the bound device is actually usable: a device with no
	// client attached cannot run a thread, which is the difference between
	// "account configured" and "account works".
	if acc.DeviceID != "" {
		if devs, derr := p.d.Client.ListDevices(ctx, jwt, acc.DefaultOrg()); derr == nil {
			for _, d := range devs {
				if d.ID != acc.DeviceID {
					continue
				}
				acc.DeviceOnline = d.Connected
				acc.DeviceCheckedAt = time.Now().UTC()
				changed = true
				res["device_online"] = d.Connected
				if !d.Connected {
					res["device_warning"] = "设备离线：需要 Capy 桌面端在该设备上运行，或接入无头设备隧道"
				}
				break
			}
		}
	}
	if changed {
		if err := p.d.Store.Save(acc); err == nil {
			_ = p.d.Pool.Sync(p.d.Store)
			res["backfilled"] = true
		} else {
			res["backfill_error"] = err.Error()
		}
	}
	if orgs, err := p.d.Client.ListOrganizations(ctx, jwt); err == nil {
		res["orgs"] = len(orgs)
	}
	if acc.DefaultOrg() != "" {
		if free, err := p.d.Client.ListFreeModels(ctx, jwt, acc.DefaultOrg()); err == nil {
			res["free_models"] = len(free)
		} else {
			res["free_models_error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (p *Panel) removeAccount(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if err := p.d.Store.Delete(uid); err != nil {
		fail(w, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}
	p.d.Pool.Remove(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
}

// deviceEnroll creates a device binding for one account and stores the result.
//
// This is the "machine binding code" flow, run end to end server-side: request
// a code, approve it for the account's org, poll until enrolled. Approving uses
// the same session JWT the gateway already holds, so an operator does not have
// to paste the code into Capy's UI.
//
// Enrolling makes the device exist. It does not make it online — Capy still
// requires a client attached to the device tunnel — so the response reports
// Enrolled and Online separately rather than implying success means usable.
func (p *Panel) deviceEnroll(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	acc, err := p.d.Store.Get(uid)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such account")
		return
	}
	org := acc.DefaultOrg()
	if org == "" {
		fail(w, http.StatusBadRequest, "no_org", "account has no organization")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	jwt, err := p.d.Auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		fail(w, http.StatusBadGateway, "token_failed", err.Error())
		return
	}

	// The device reports a hostname to Capy and it shows up in the account's
	// device list. Prefer a random one: a shared server hostname would make
	// every account look identical, and it identifies the host for no benefit.
	host := devicetunnel.SanitizeName(r.URL.Query().Get("name"))
	if r.URL.Query().Get("name") == "" && !p.d.Cfg.DeviceTunnel.RandomizeName {
		if h, herr := os.Hostname(); herr == nil {
			host = devicetunnel.SanitizeName(h)
		}
	}
	code, err := p.d.Client.StartDeviceCode(ctx, jwt, host, "linux", "x86_64")
	if err != nil {
		fail(w, http.StatusBadGateway, "code_failed", err.Error())
		return
	}
	if err := p.d.Client.ApproveDeviceCode(ctx, jwt, org, code.UserCode, host); err != nil {
		fail(w, http.StatusBadGateway, "approve_failed", err.Error())
		return
	}

	interval := time.Duration(code.PollIntervalSeconds) * time.Second
	if interval < time.Second {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(60 * time.Second)
	var enrolled *upstream.DeviceEnrollment
	for time.Now().Before(deadline) {
		res, perr := p.d.Client.PollDeviceCode(ctx, jwt, code.DeviceCode)
		if perr != nil {
			fail(w, http.StatusBadGateway, "poll_failed", perr.Error())
			return
		}
		switch res.Status {
		case "approved":
			enrolled = res
		case "denied", "expired":
			fail(w, http.StatusBadGateway, "code_"+res.Status, "绑定码被拒绝或已过期，请重试")
			return
		}
		if enrolled != nil {
			break
		}
		select {
		case <-ctx.Done():
			fail(w, http.StatusGatewayTimeout, "poll_timeout", "等待设备批准超时")
			return
		case <-time.After(interval):
		}
	}
	if enrolled == nil {
		fail(w, http.StatusGatewayTimeout, "poll_timeout", "等待设备批准超时")
		return
	}

	acc.DeviceID = enrolled.DeviceID
	acc.DeviceName = enrolled.Name
	acc.DeviceToken = enrolled.Token
	acc.DeviceOnline = false
	acc.DeviceCheckedAt = time.Now().UTC()
	if err := p.d.Store.Save(acc); err != nil {
		fail(w, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	if err := p.d.Pool.Sync(p.d.Store); err != nil {
		fail(w, http.StatusInternalServerError, "reload_failed", err.Error())
		return
	}
	// Bring the device online straight away when the gateway holds tunnels;
	// otherwise the operator would have to restart to use the new device.
	tunnelStarted := false
	if p.d.Tunnels != nil && p.d.Tunnels.Enabled() && enrolled.Token != "" {
		p.d.Tunnels.Ensure(acc)
		tunnelStarted = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"uid":            acc.UID,
		"device_id":      enrolled.DeviceID,
		"device_name":    enrolled.Name,
		"online":         false,
		"user_code":      code.UserCode,
		"verification":   code.VerificationURL,
		"device_token":   enrolled.Token != "",
		"tunnel_started": tunnelStarted,
		"note":           "设备已注册；若已开启 device_tunnel，网关会立刻建立隧道使其上线",
	})
}

// ---- logs -------------------------------------------------------------------

// logs returns buffered log lines, optionally filtered to one channel.
//
// Query: ch=chat|tunnel|sys, limit (default 200, max 1000). Newest last, so a
// client can append rather than reverse.
func (p *Panel) logs(w http.ResponseWriter, r *http.Request) {
	if p.d.Logs == nil {
		fail(w, http.StatusNotImplemented, "logs_unavailable", "log ring is not configured")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	entries := p.d.Logs.SnapshotChannel(r.URL.Query().Get("ch"))
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	if entries == nil {
		// Marshals to [] rather than null; clients should not have to treat
		// "no lines yet" as a different shape from "no matching lines".
		entries = []LogEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"dropped": p.d.Logs.Dropped(),
	})
}

// requestMetrics returns process-wide counters plus the recent request ring.
func (p *Panel) requestMetrics(w http.ResponseWriter, r *http.Request) {
	if p.d.RequestLog == nil {
		fail(w, http.StatusNotImplemented, "metrics_unavailable", "request log is not configured")
		return
	}
	writeJSON(w, http.StatusOK, p.d.RequestLog.Snapshot())
}

// requestLogs reads archived requests, newest first.
//
// Query: limit, outcome, account, model, client_ip, user_agent, from, to.
// String filters match by case-insensitive substring; from/to accept unix
// seconds or RFC3339.
func (p *Panel) requestLogs(w http.ResponseWriter, r *http.Request) {
	if p.d.RequestLog == nil {
		fail(w, http.StatusNotImplemented, "archive_unavailable", "request log is not configured")
		return
	}
	q := r.URL.Query()
	limit := 200
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_from", err.Error())
		return
	}
	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_to", err.Error())
		return
	}
	events, err := p.d.RequestLog.ReadArchive(limit, reqlog.Filter{
		Outcome:   q.Get("outcome"),
		Account:   q.Get("account"),
		Model:     q.Get("model"),
		ClientIP:  q.Get("client_ip"),
		UserAgent: q.Get("user_agent"),
		From:      from,
		To:        to,
	})
	if err != nil {
		// An unconfigured archive is a legitimate state, not a failure: report
		// it as an empty result so the panel renders instead of erroring.
		if errors.Is(err, reqlog.ErrArchiveDisabled) {
			writeJSON(w, http.StatusOK, map[string]any{
				"entries": []any{},
				"enabled": false,
			})
			return
		}
		fail(w, http.StatusInternalServerError, "read_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": events,
		"enabled": true,
	})
}

// parseTimeParam accepts unix seconds or RFC3339; empty means unset.
func parseTimeParam(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("expected unix seconds or RFC3339, got %q", v)
	}
	return t, nil
}

// ---- config -----------------------------------------------------------------

func (p *Panel) getConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"models": map[string]any{
			"ads_only":      p.d.Cfg.Models.AdsOnly,
			"allow":         p.d.Cfg.Models.Allow,
			"hidden":        p.d.Cfg.Models.Hidden,
			"allow_unknown": p.d.Cfg.Models.AllowUnknown,
		},
		"pool": map[string]any{
			"strategy":      p.d.Cfg.Pool.Strategy,
			"max_in_flight": p.d.Cfg.Pool.MaxInFlight,
		},
		// Channel credentials are reported as "set" flags only: the panel is
		// reachable over the same hostname, and a bot token is a password.
		"channels": map[string]any{
			"telegram": map[string]any{
				"enabled":   p.d.Cfg.Channels.Telegram.Enabled,
				"token_set": p.d.Cfg.Channels.Telegram.Token != "",
				"allow":     p.d.Cfg.Channels.Telegram.Allow,
				"model":     p.d.Cfg.Channels.Telegram.Model,
			},
			"feishu": map[string]any{
				"enabled":                p.d.Cfg.Channels.Feishu.Enabled,
				"app_id":                 p.d.Cfg.Channels.Feishu.AppID,
				"app_secret_set":         p.d.Cfg.Channels.Feishu.AppSecret != "",
				"verification_token_set": p.d.Cfg.Channels.Feishu.VerificationToken != "",
				"encrypt_key_set":        p.d.Cfg.Channels.Feishu.EncryptKey != "",
				"allow":                  p.d.Cfg.Channels.Feishu.Allow,
				"model":                  p.d.Cfg.Channels.Feishu.Model,
			},
		},
		"writable": p.d.SaveConfig != nil,
	})
}

type configPatch struct {
	Models *struct {
		AdsOnly      *bool     `json:"ads_only"`
		Allow        *[]string `json:"allow"`
		Hidden       *[]string `json:"hidden"`
		AllowUnknown *bool     `json:"allow_unknown"`
	} `json:"models"`
	Channels *struct {
		Telegram *struct {
			Enabled *bool     `json:"enabled"`
			Token   *string   `json:"token"`
			Allow   *[]string `json:"allow"`
			Model   *string   `json:"model"`
		} `json:"telegram"`
		Feishu *struct {
			Enabled           *bool     `json:"enabled"`
			AppID             *string   `json:"app_id"`
			AppSecret         *string   `json:"app_secret"`
			VerificationToken *string   `json:"verification_token"`
			EncryptKey        *string   `json:"encrypt_key"`
			Allow             *[]string `json:"allow"`
			Model             *string   `json:"model"`
		} `json:"feishu"`
	} `json:"channels"`
}

func (p *Panel) saveConfig(w http.ResponseWriter, r *http.Request) {
	if p.d.SaveConfig == nil {
		fail(w, http.StatusNotImplemented, "read_only", "config path unknown; start with -config")
		return
	}
	var patch configPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		fail(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	if m := patch.Models; m != nil {
		if m.AdsOnly != nil {
			p.d.Cfg.Models.AdsOnly = *m.AdsOnly
		}
		if m.Allow != nil {
			p.d.Cfg.Models.Allow = *m.Allow
		}
		if m.Hidden != nil {
			p.d.Cfg.Models.Hidden = *m.Hidden
		}
		if m.AllowUnknown != nil {
			p.d.Cfg.Models.AllowUnknown = *m.AllowUnknown
		}
	}
	if c := patch.Channels; c != nil {
		if t := c.Telegram; t != nil {
			tg := &p.d.Cfg.Channels.Telegram
			if t.Enabled != nil {
				tg.Enabled = *t.Enabled
			}
			if t.Token != nil {
				tg.Token = *t.Token
			}
			if t.Allow != nil {
				tg.Allow = *t.Allow
			}
			if t.Model != nil {
				tg.Model = *t.Model
			}
		}
		if f := c.Feishu; f != nil {
			fs := &p.d.Cfg.Channels.Feishu
			if f.Enabled != nil {
				fs.Enabled = *f.Enabled
			}
			if f.AppID != nil {
				fs.AppID = *f.AppID
			}
			if f.AppSecret != nil {
				fs.AppSecret = *f.AppSecret
			}
			if f.VerificationToken != nil {
				fs.VerificationToken = *f.VerificationToken
			}
			if f.EncryptKey != nil {
				fs.EncryptKey = *f.EncryptKey
			}
			if f.Allow != nil {
				fs.Allow = *f.Allow
			}
			if f.Model != nil {
				fs.Model = *f.Model
			}
		}
	}
	if err := p.d.SaveConfig(p.d.Cfg); err != nil {
		fail(w, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- helpers ----------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": msg},
	})
}

// itoa keeps the import list tidy without pulling fmt into hot paths.
var _ = strconv.Itoa
