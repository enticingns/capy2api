// Package server exposes the OpenAI-compatible surface backed by Capy.
package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/config"
	"capy2api/internal/devicetunnel"
	"capy2api/internal/pool"
	"capy2api/internal/reqlog"
	"capy2api/internal/upstream"
)

// Server wires the HTTP handlers.
type Server struct {
	cfg    *config.Config
	pool   *pool.Pool
	auth   *capyauth.Manager
	client *upstream.Client
	sess   *sessionStore

	modelsMu  sync.Mutex
	models    []upstream.Model
	modelsAt  time.Time
	modelsErr error

	adsMu  sync.Mutex
	ads    []upstream.FreeModel
	adsAt  time.Time
	adsErr error

	// reqLog collects per-request metrics. Optional: nil disables tracing.
	reqLog *reqlog.Recorder

	// tunnels is the device-tunnel manager. Optional: nil means this gateway
	// never acts as a device.
	tunnels *devicetunnel.Manager
}

// New builds a Server.
func New(cfg *config.Config, p *pool.Pool, auth *capyauth.Manager, client *upstream.Client) *Server {
	return &Server{
		cfg:    cfg,
		pool:   p,
		auth:   auth,
		client: client,
		sess:   newSessionStore(cfg.Pool.StickyTTL.Std()),
	}
}

// SetRequestLog attaches the request recorder. Must be called before Routes.
func (s *Server) SetRequestLog(r *reqlog.Recorder) { s.reqLog = r }

// SetTunnels attaches the device-tunnel manager. The chat path uses it to tell
// whether this gateway is the account's Capy device: when it is, the model's
// tools run on this host and nothing is surfaced to the client.
func (s *Server) SetTunnels(t *devicetunnel.Manager) { s.tunnels = t }

// Routes registers handlers on mux.
func (s *Server) Routes(mux *http.ServeMux) {
	// Someone who opens the bare hostname should land somewhere useful rather
	// than on a 404; the panel is the only page this gateway serves.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/panel/", http.StatusFound)
	})
	mux.HandleFunc("POST /v1/chat/completions", s.recordChatRequest(s.handleChat))
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /status", s.handleStatus)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service":  "capy2api",
		"accounts": s.pool.Count(),
		"ok":       s.pool.Count() > 0,
	})
}

// handleStatus returns the pool snapshot (admin surface).
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": s.pool.Snap(),
	})
}

// modelPolicy decides which models the gateway serves.
//
// Priority:
//  1. models.allow (manual override) 鈥?when non-empty it is authoritative.
//  2. models.ads_only (default true) 鈥?the discovered free set.
//  3. otherwise pass everything through.
//
// models.allow_unknown bypasses the restriction in all cases.
func (s *Server) modelAllowed(ctx context.Context, id string) bool {
	if s.cfg.Models.AllowUnknown {
		return true
	}
	if len(s.cfg.Models.Allow) > 0 {
		for _, a := range s.cfg.Models.Allow {
			if a == id {
				return true
			}
		}
		return false
	}
	if !s.cfg.Models.AdsOnly {
		return true
	}
	free, err := s.freeModels(ctx)
	if err != nil || len(free) == 0 {
		// Discovery failed: fail open rather than lock every client out.
		return true
	}
	for _, f := range free {
		if f.ID == id {
			return true
		}
	}
	return false
}

// freeModels returns the cached free-model set, refreshing it when stale.
func (s *Server) freeModels(ctx context.Context) ([]upstream.FreeModel, error) {
	s.adsMu.Lock()
	if len(s.ads) > 0 && time.Since(s.adsAt) < 10*time.Minute {
		out := s.ads
		s.adsMu.Unlock()
		return out, nil
	}
	s.adsMu.Unlock()

	l, err := s.pool.Acquire(ctx, nil, "")
	if err != nil {
		s.adsMu.Lock()
		defer s.adsMu.Unlock()
		return s.ads, err
	}
	defer l.Release()

	acc := l.Acc
	jwt, err := s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		l.NoteResult(err)
		s.adsMu.Lock()
		defer s.adsMu.Unlock()
		return s.ads, err
	}
	free, err := s.client.ListFreeModels(ctx, jwt, acc.DefaultOrg())
	l.NoteResult(err)

	s.adsMu.Lock()
	defer s.adsMu.Unlock()
	if len(free) > 0 {
		s.ads = free
		s.adsAt = time.Now()
		s.adsErr = err
		return free, err
	}
	if err != nil {
		s.adsErr = err
	}
	return s.ads, err
}

// handleModels serves the model list.
//
// With ads_only on (the default) this returns Capy's free tiers 鈥?the ad-
// supported models plus the zero-priced ones 鈥?and nothing else, which is the
// whole point of this gateway.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	hidden := map[string]bool{}
	for _, h := range s.cfg.Models.Hidden {
		hidden[h] = true
	}
	created := s.modelsCreated()

	// Manual override list.
	if len(s.cfg.Models.Allow) > 0 {
		data := make([]map[string]any, 0, len(s.cfg.Models.Allow))
		for _, id := range s.cfg.Models.Allow {
			if hidden[id] {
				continue
			}
			data = append(data, map[string]any{
				"id": id, "object": "model", "created": created, "owned_by": "capy",
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}

	// Discovered free set.
	if s.cfg.Models.AdsOnly {
		free, err := s.freeModels(r.Context())
		if err != nil && len(free) == 0 {
			log.Printf("models: free discovery failed, serving default only: %v", err)
			if s.cfg.Upstream.DefaultModel != "" {
				free = []upstream.FreeModel{{ID: s.cfg.Upstream.DefaultModel, Name: s.cfg.Upstream.DefaultModel}}
			}
		}
		data := make([]map[string]any, 0, len(free))
		for _, f := range free {
			if hidden[f.ID] {
				continue
			}
			obj := map[string]any{
				"id": f.ID, "object": "model", "created": created, "owned_by": "capy",
				"name": f.Name,
			}
			if f.Ads {
				obj["tier"] = "free-ads"
			} else {
				obj["tier"] = "free"
			}
			if f.Provider != "" {
				obj["provider"] = f.Provider
			}
			data = append(data, obj)
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
		return
	}

	// Pass-through catalogue.
	catalog, err := s.catalog(r.Context())
	if err != nil && len(catalog) == 0 && s.cfg.Upstream.DefaultModel != "" {
		catalog = []upstream.Model{{ID: s.cfg.Upstream.DefaultModel}}
	}
	data := make([]map[string]any, 0, len(catalog))
	for _, m := range catalog {
		if hidden[m.ID] {
			continue
		}
		data = append(data, map[string]any{
			"id": m.ID, "object": "model", "created": created, "owned_by": "capy", "name": m.Name,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) modelsCreated() int64 {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	if s.modelsAt.IsZero() {
		return time.Now().Unix()
	}
	return s.modelsAt.Unix()
}

// catalog returns the cached model list, refreshing it when stale.
func (s *Server) catalog(ctx context.Context) ([]upstream.Model, error) {
	s.modelsMu.Lock()
	if len(s.models) > 0 && time.Since(s.modelsAt) < 10*time.Minute {
		out := s.models
		s.modelsMu.Unlock()
		return out, nil
	}
	s.modelsMu.Unlock()

	// Fetch with whichever account we can lease.
	l, err := s.pool.Acquire(ctx, nil, "")
	if err != nil {
		s.modelsMu.Lock()
		defer s.modelsMu.Unlock()
		return s.models, err
	}
	defer l.Release()

	acc := l.Acc
	jwt, err := s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		l.NoteResult(err)
		s.modelsMu.Lock()
		defer s.modelsMu.Unlock()
		return s.models, err
	}
	models, err := s.client.ListModels(ctx, jwt)
	l.NoteResult(err)

	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	if err == nil {
		s.models = models
		s.modelsAt = time.Now()
		s.modelsErr = nil
	} else {
		s.modelsErr = err
	}
	return s.models, err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// sessionStore binds a chat key to a Capy jam for stickiness.
type sessionStore struct {
	ttl time.Duration
	mu  sync.Mutex
	m   map[string]*sessEntry
}

type sessEntry struct {
	sess      *chatSession
	expiresAt time.Time
}

func newSessionStore(ttl time.Duration) *sessionStore {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &sessionStore{ttl: ttl, m: map[string]*sessEntry{}}
}

func (ss *sessionStore) get(key string) *chatSession {
	if key == "" {
		return nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.m[key]
	if !ok {
		return nil
	}
	if time.Now().After(e.expiresAt) {
		delete(ss.m, key)
		return nil
	}
	return e.sess
}

func (ss *sessionStore) put(key string, s *chatSession) {
	if key == "" || s == nil {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.m[key] = &sessEntry{sess: s, expiresAt: time.Now().Add(ss.ttl)}
}
