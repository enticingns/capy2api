// Package server exposes the OpenAI-compatible surface backed by Capy.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"capy2api/internal/capyauth"
	"capy2api/internal/config"
	"capy2api/internal/devicetunnel"
	"capy2api/internal/pool"
	"capy2api/internal/publicapi"
	"capy2api/internal/realtime"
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
	models *modelCache
	keys   *keyGate

	// reqLog collects per-request metrics. Optional: nil disables tracing.
	reqLog  *reqlog.Recorder
	tunnels *devicetunnel.Manager

	createdAt time.Time
	rotations atomic.Uint64

	// Model refresh single-flight state.
	refreshMu  sync.Mutex
	refreshing bool
	refreshCh  chan struct{}
	refreshErr error

	// Public API clients are cached per org API key so their HTTP transport
	// (and TLS connections through the proxy) survives across requests.
	pubMu      sync.Mutex
	pubClients map[string]*publicapi.Client

	// cacheMu guards asynchronous prompt-cache/context aggregates fed by the
	// post-turn collector.
	cacheMu sync.Mutex
	cache   cacheAggregator

	// Persistent realtime hubs, one per account, shared across requests.
	rtMu   sync.Mutex
	rtHubs map[string]*realtime.Hub

	// Prewarmed blank jams (disabled unless upstream.prewarm_jams > 0).
	pwMu       sync.Mutex
	pwJams     map[string][]prewarmJam
	pwCreating map[string]bool
	pwSeen     map[string]bool
}

// New builds a Server.
func New(cfg *config.Config, p *pool.Pool, auth *capyauth.Manager, client *upstream.Client) *Server {
	s := &Server{
		cfg:        cfg,
		pool:       p,
		auth:       auth,
		client:     client,
		sess:       newSessionStore(cfg.Pool.StickyTTL.Std(), cfg.Pool.SessionMax),
		models:     newModelCache(modelCacheTTL),
		keys:       newKeyGate(cfg),
		pubClients: map[string]*publicapi.Client{},
		rtHubs:     map[string]*realtime.Hub{},
		pwJams:     map[string][]prewarmJam{},
		pwCreating: map[string]bool{},
		pwSeen:     map[string]bool{},
		createdAt:  time.Now(),
	}
	if cfg.Pool.SessionPersist && cfg.DataDir != "" {
		s.sess.SetPersistPath(filepath.Join(cfg.DataDir, "sessions.json"))
	}
	return s
}

// SetRequestLog attaches the request recorder. Must be called before Routes.
func (s *Server) SetRequestLog(r *reqlog.Recorder) { s.reqLog = r }

// SetTunnels attaches the tunnel manager for stats reporting.
func (s *Server) SetTunnels(m *devicetunnel.Manager) { s.tunnels = m }

// Start launches background maintenance: session sweeping and model refresh.
// It returns immediately.
func (s *Server) Start(ctx context.Context) {
	go s.sess.RunSweeper(ctx)
	go s.sess.RunPersister(ctx)
	go s.runModelRefresher(ctx)
	go s.runTokenWarmer(ctx)
	go func() {
		<-ctx.Done()
		s.rtMu.Lock()
		hubs := make([]*realtime.Hub, 0, len(s.rtHubs))
		for _, h := range s.rtHubs {
			hubs = append(hubs, h)
		}
		s.rtHubs = map[string]*realtime.Hub{}
		s.rtMu.Unlock()
		for _, h := range hubs {
			h.Close()
		}
	}()
}

// Routes registers handlers on mux.
func (s *Server) Routes(mux *http.ServeMux) {
	// Someone who opens the bare hostname should land somewhere useful rather
	// than on a 404; the panel is the only page this gateway serves.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/panel/", http.StatusFound)
	})
	mux.HandleFunc("POST /v1/chat/completions", s.recordChatRequest(s.keyGuard(s.handleChat)))
	mux.HandleFunc("POST /v1/messages", s.recordChatRequest(s.keyGuardWith(writeAnthropicErr, s.handleAnthropicMessages)))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.keyGuardWith(writeAnthropicErr, s.handleAnthropicCountTokens))
	mux.HandleFunc("POST /v1/responses", s.recordChatRequest(s.keyGuard(s.handleResponses)))
	mux.HandleFunc("POST /responses", s.recordChatRequest(s.keyGuard(s.handleResponses)))
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /v1/models/{model...}", s.handleModelByID)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
}

// keyGuard authenticates the caller, applies per-key rate/concurrency limits,
// and puts the identity on the request context. Registered only around the
// chat endpoint; the other admin endpoints call authorize directly.
func (s *Server) keyGuard(next http.HandlerFunc) http.HandlerFunc {
	return s.keyGuardWith(writeErr, next)
}

// keyGuardWith is keyGuard with a protocol-specific error writer so a client
// speaking Anthropic Messages does not receive an OpenAI-shaped auth error.
func (s *Server) keyGuardWith(emitErr func(http.ResponseWriter, int, string, string), next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.keys.authenticate(r)
		if !ok {
			if tr := traceFrom(r.Context()); tr != nil {
				tr.setError("invalid_api_key")
			}
			emitErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
			return
		}
		if id.state != nil {
			ok, code, retry := id.state.admit(time.Now())
			if !ok {
				if retry > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(retry))
				}
				if tr := traceFrom(r.Context()); tr != nil {
					tr.setError(code)
					tr.setKey(id.name)
				}
				emitErr(w, http.StatusTooManyRequests, code,
					"api key limit exceeded; retry after "+strconv.Itoa(retry)+"s")
				return
			}
			defer id.state.release()
		}
		if tr := traceFrom(r.Context()); tr != nil {
			tr.setKey(id.name)
		}
		ctx := context.WithValue(r.Context(), keyCtxKey{}, id)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) modelsCreated() int64 {
	return s.createdAt.Unix()
}

// authorize accepts the legacy key or any enabled named key (no limits).
func (s *Server) authorize(r *http.Request) bool {
	_, ok := s.keys.authenticate(r)
	return ok
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
