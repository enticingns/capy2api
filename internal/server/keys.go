package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"capy2api/internal/config"
)

// keyIdentity is the authenticated caller for one request.
type keyIdentity struct {
	name   string
	models map[string]bool // nil = all models allowed
	state  *keyState       // nil for legacy/open identities (no limits)
}

func (id *keyIdentity) allowsModel(model string) bool {
	if id == nil || len(id.models) == 0 {
		return true
	}
	if id.models[model] {
		return true
	}
	// Provider wildcard entries such as "deepseek/*".
	if i := strings.LastIndex(model, "/"); i > 0 && id.models[model[:i]+"/*"] {
		return true
	}
	return false
}

type keyCtxKey struct{}

func identityFrom(ctx context.Context) *keyIdentity {
	id, _ := ctx.Value(keyCtxKey{}).(*keyIdentity)
	return id
}

// keyState is the mutable limiter state for one named key.
type keyState struct {
	spec config.APIKeySpec

	mu         sync.Mutex
	tokens     float64
	lastRefill time.Time
	inFlight   int
	accepted   uint64
	rejected   uint64
}

// admit applies the per-key RPM bucket and concurrency cap. On refusal it
// returns an OpenAI-style error code and a Retry-After hint in seconds.
func (st *keyState) admit(now time.Time) (ok bool, code string, retryAfter int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if max := st.spec.MaxConcurrent; max > 0 && st.inFlight >= max {
		st.rejected++
		return false, "concurrency_limit_exceeded", 1
	}
	// Check concurrency before spending a rate token so a rejected concurrent
	// request does not silently burn RPM budget.
	if rpm := st.spec.RPM; rpm > 0 {
		if st.lastRefill.IsZero() {
			st.lastRefill = now
			st.tokens = float64(rpm)
		}
		if elapsed := now.Sub(st.lastRefill).Seconds(); elapsed > 0 {
			st.tokens += elapsed * float64(rpm) / 60.0
			if st.tokens > float64(rpm) {
				st.tokens = float64(rpm)
			}
			st.lastRefill = now
		}
		if st.tokens < 1 {
			need := (1 - st.tokens) * 60.0 / float64(rpm)
			st.rejected++
			sec := int(math.Ceil(need))
			if sec < 1 {
				sec = 1
			}
			return false, "rate_limit_exceeded", sec
		}
		st.tokens--
	}
	st.inFlight++
	st.accepted++
	return true, "", 0
}

func (st *keyState) release() {
	st.mu.Lock()
	if st.inFlight > 0 {
		st.inFlight--
	}
	st.mu.Unlock()
}

// keyGate authenticates bearer credentials and enforces per-key limits.
type keyGate struct {
	legacy string

	mu     sync.RWMutex
	states []*keyState
	byHash map[[32]byte]*keyState
}

func newKeyGate(cfg *config.Config) *keyGate {
	g := &keyGate{legacy: cfg.APIKey}
	g.rebuild(cfg.APIKeys)
	return g
}

func (g *keyGate) rebuild(specs []config.APIKeySpec) {
	states := make([]*keyState, 0, len(specs))
	byHash := make(map[[32]byte]*keyState, len(specs))
	for _, sp := range specs {
		st := &keyState{spec: sp}
		states = append(states, st)
		if sp.Key != "" {
			byHash[sha256.Sum256([]byte(sp.Key))] = st
		}
	}
	g.mu.Lock()
	g.states = states
	g.byHash = byHash
	g.mu.Unlock()
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if strings.HasPrefix(auth, prefix) {
		return auth[len(prefix):]
	}
	// Anthropic clients (Claude Code, Anthropic SDKs) authenticate with
	// x-api-key instead of Authorization: Bearer.
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	return ""
}

func secureEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (g *keyGate) authenticate(r *http.Request) (*keyIdentity, bool) {
	token := bearerToken(r)
	g.mu.RLock()
	defer g.mu.RUnlock()
	if token != "" && len(g.byHash) > 0 {
		if st, ok := g.byHash[sha256.Sum256([]byte(token))]; ok {
			if st.spec.Disabled {
				return nil, false
			}
			return &keyIdentity{name: st.spec.Name, models: toModelSet(st.spec.Models), state: st}, true
		}
	}
	if g.legacy != "" {
		if !secureEqual(token, g.legacy) {
			return nil, false
		}
		return &keyIdentity{name: "default"}, true
	}
	if len(g.states) > 0 {
		// Named keys are configured and no legacy key exists: an unmatched or
		// empty bearer is rejected rather than treated as open access.
		return nil, false
	}
	return &keyIdentity{name: "open"}, true
}

func toModelSet(models []string) map[string]bool {
	if len(models) == 0 {
		return nil
	}
	m := make(map[string]bool, len(models))
	for _, id := range models {
		if id = strings.TrimSpace(id); id != "" {
			m[id] = true
		}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// KeyInfo is the status/metrics view of one named key.
type KeyInfo struct {
	Name          string   `json:"name"`
	KeyMasked     string   `json:"key_masked"`
	RPM           int      `json:"rpm,omitempty"`
	MaxConcurrent int      `json:"max_concurrent,omitempty"`
	Models        []string `json:"models,omitempty"`
	Disabled      bool     `json:"disabled,omitempty"`
	InFlight      int      `json:"in_flight"`
	Accepted      uint64   `json:"accepted"`
	Rejected      uint64   `json:"rejected"`
	// Completed / SuccessRate / AvgDurationMs come from the request recorder
	// (joined by name in statusSnapshot).
	Completed     int64   `json:"completed"`
	SuccessRate   float64 `json:"success_rate"`
	AvgDurationMs float64 `json:"avg_duration_ms"`
}

func maskKey(k string) string {
	if k == "" {
		return ""
	}
	if len(k) <= 8 {
		return "…"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

func (g *keyGate) stats() []KeyInfo {
	g.mu.RLock()
	states := append([]*keyState(nil), g.states...)
	g.mu.RUnlock()
	out := make([]KeyInfo, 0, len(states))
	for _, st := range states {
		st.mu.Lock()
		info := KeyInfo{
			Name:          st.spec.Name,
			KeyMasked:     maskKey(st.spec.Key),
			RPM:           st.spec.RPM,
			MaxConcurrent: st.spec.MaxConcurrent,
			Models:        append([]string(nil), st.spec.Models...),
			Disabled:      st.spec.Disabled,
			InFlight:      st.inFlight,
			Accepted:      st.accepted,
			Rejected:      st.rejected,
		}
		st.mu.Unlock()
		out = append(out, info)
	}
	return out
}

func (g *keyGate) specs() []config.APIKeySpec {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]config.APIKeySpec, 0, len(g.states))
	for _, st := range g.states {
		sp := st.spec
		sp.Models = append([]string(nil), sp.Models...)
		out = append(out, sp)
	}
	return out
}

// APIKeys returns a copy of the configured named keys (including secrets); the
// panel uses it to preserve a key the operator did not retype.
func (s *Server) APIKeys() []config.APIKeySpec {
	return s.keys.specs()
}

// SetAPIKeys validates and installs a named key list, updating the live gate
// and the in-memory config.
func (s *Server) SetAPIKeys(specs []config.APIKeySpec) error {
	clean := make([]config.APIKeySpec, 0, len(specs))
	names := map[string]bool{}
	keys := map[string]bool{}
	for i, sp := range specs {
		sp.Name = strings.TrimSpace(sp.Name)
		sp.Key = strings.TrimSpace(sp.Key)
		if sp.Name == "" {
			return fmt.Errorf("api_keys[%d]: name is required", i)
		}
		if sp.Key == "" {
			return fmt.Errorf("api_keys[%d] %q: key is required", i, sp.Name)
		}
		if names[sp.Name] {
			return fmt.Errorf("api_keys[%d]: duplicate name %q", i, sp.Name)
		}
		if keys[sp.Key] {
			return fmt.Errorf("api_keys[%d] %q: duplicate key", i, sp.Name)
		}
		if sp.RPM < 0 || sp.MaxConcurrent < 0 {
			return fmt.Errorf("api_keys[%d] %q: limits must be >= 0", i, sp.Name)
		}
		names[sp.Name] = true
		keys[sp.Key] = true
		clean = append(clean, sp)
	}
	s.keys.rebuild(clean)
	s.cfg.APIKeys = clean
	return nil
}
