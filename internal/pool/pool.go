// Package pool manages the multi-account rotation for the gateway.
//
// Mirrors the workbuddy api2 pool shape: a set of accounts each with an
// in-flight lease counter, health state, and a selection strategy. Selection
// filters unhealthy/full accounts, then picks by weight, round robin, or
// sequential exhaust.
//
// Callers that find every usable account busy wait in a bounded FIFO queue
// instead of failing at once. Lease release, health changes and tunnel state
// changes wake the head of that queue to re-check.
package pool

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/store"
)

// ErrNoAccount is returned when every account is unhealthy, disabled, or
// excluded for this request.
var ErrNoAccount = errors.New("no available capy account")

// ErrQueueFull is returned when every account is busy and the bounded wait
// queue has no room left.
var ErrQueueFull = errors.New("capy account queue is full")

// ErrQueueTimeout is returned when a waiter reaches queue_timeout without a
// slot opening up.
var ErrQueueTimeout = errors.New("timed out waiting for a capy account")

const (
	// offlineBreak is how long an account whose device is offline stays out of
	// rotation when no live tunnel state is known. With tunnel state wired in,
	// the break clears the moment the tunnel reconnects.
	offlineBreak = 3 * time.Minute
	// rateLimitDefault is the cooldown for a 429 that carries no Retry-After.
	rateLimitDefault = 60 * time.Second
	// sampleWindow bounds the per-account latency/outcome ring.
	sampleWindow = 50
	// adaptiveRaiseAfter is how many consecutive successes earn +1 concurrency.
	adaptiveRaiseAfter = 4
)

// FailureKind classifies one upstream failure for breaker and health purposes.
type FailureKind int

const (
	// FailureTransient is a generic upstream/network fault with the usual
	// three-strikes exponential breaker.
	FailureTransient FailureKind = iota
	// FailureAuth is a rejected credential: disable immediately.
	FailureAuth
	// FailureRateLimit is a 429: cool down for Retry-After (or 60s).
	FailureRateLimit
	// FailureOffline means Capy says the device tunnel client is missing.
	FailureOffline
	// FailureClient covers request-level failures (HTTP 400/404/413/422,
	// cancelled callers, invalid model output surfaced as a local validation
	// error). They say nothing about the account, so they must not trip its
	// breaker, shrink its adaptive limit, or poison its latency samples.
	FailureClient
)

func (k FailureKind) String() string {
	switch k {
	case FailureAuth:
		return "auth_invalid"
	case FailureRateLimit:
		return "rate_limited"
	case FailureOffline:
		return "device_offline"
	case FailureClient:
		return "client_error"
	default:
		return "transient"
	}
}

// accountNeutral is implemented by local validation errors that are caused by
// the request or by the model's output rather than by the account's health.
type accountNeutral interface {
	AccountNeutral() bool
}

func isAccountNeutral(err error) bool {
	var n accountNeutral
	return errors.As(err, &n) && n.AccountNeutral()
}

func hasHTTPStatus(msg string, codes ...int) bool {
	for _, code := range codes {
		c := strconv.Itoa(code)
		for _, sep := range []string{"-> ", ": ", "status ", "status=", "http "} {
			if strings.Contains(msg, sep+c) {
				return true
			}
		}
	}
	return false
}

// ClassifyError maps an upstream error string to a failure kind.
func ClassifyError(err error) FailureKind {
	if err == nil {
		return FailureTransient
	}
	if isAccountNeutral(err) || errors.Is(err, context.Canceled) {
		return FailureClient
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "device is offline") {
		return FailureOffline
	}
	if containsAny(msg, "-> 429", ": 429", "too many requests", "rate limit", "rate_limit", "ratelimit") {
		return FailureRateLimit
	}
	if containsAny(msg, "-> 401", "-> 403", ": 401", ": 403", "unauthorized", "invalid_grant", "token expired", "session expired", "invalid_token") {
		return FailureAuth
	}
	if hasHTTPStatus(msg, 400, 404, 405, 413, 415, 422) {
		return FailureClient
	}
	return FailureTransient
}

// IsClientError reports whether err is a request-level or model-output
// validation failure that should be returned to the caller rather than
// treated as an account/upstream outage.
func IsClientError(err error) bool {
	return err != nil && ClassifyError(err) == FailureClient
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// retryAfter extracts a duration from a "retry-after: N" hint in the error
// text, falling back to the default 429 cooldown.
func retryAfter(err error) time.Duration {
	msg := strings.ToLower(err.Error())
	idx := strings.Index(msg, "retry-after")
	if idx < 0 {
		idx = strings.Index(msg, "retry after")
	}
	if idx >= 0 {
		tail := msg[idx:]
		for i := 0; i < len(tail); i++ {
			c := tail[i]
			if c >= '0' && c <= '9' {
				j := i
				for j < len(tail) && tail[j] >= '0' && tail[j] <= '9' {
					j++
				}
				if n, perr := strconv.Atoi(tail[i:j]); perr == nil && n > 0 {
					d := time.Duration(n) * time.Second
					if d > 30*time.Minute {
						d = 30 * time.Minute
					}
					return d
				}
				break
			}
		}
	}
	return rateLimitDefault
}

// Entry wraps an account with runtime state.
type Entry struct {
	Acc *store.Account

	pool     *Pool
	maxLimit int // adaptive cap; 0 disables adaptive concurrency for this entry

	mu         sync.Mutex
	inFlight   int
	fails      int
	lastErr    string
	lastKind   FailureKind
	lastUsed   time.Time
	usedSeq    uint64
	breakUntil time.Time
	disabled   bool

	authInvalid   bool
	offlineBroken bool
	requireDevice bool
	deviceKnown   bool
	deviceOnline  bool

	limit         int // adaptive concurrency cap, 0 = use pool max
	successStreak int

	models   map[string]bool
	modelsAt time.Time

	samples   []sample
	samplePos int
	requests  uint64

	// Fresh-thread prompt-cache observations: true means cacheReadTokens > 0
	// on the first turn of a new jam. Accounts whose fresh threads repeatedly
	// miss cache are penalised for new-session selection (warm sessions remain
	// strictly sticky; this only affects which idle account opens a new jam).
	cacheRing  []bool
	cachePos   int
	cacheHits  uint64
	cacheTurns uint64
}

type sample struct {
	dur  time.Duration
	ttft time.Duration // first model token latency; 0 when unknown
	ok   bool
}

// Healthy reports whether the entry may serve right now.
func (e *Entry) Healthy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.usableLocked(time.Now())
}

func (e *Entry) usableLocked(now time.Time) bool {
	if e.disabled || now.Before(e.breakUntil) {
		return false
	}
	// With the headless tunnel enabled, Capy creates threads against the
	// account's bound device. An account with no device id cannot serve free
	// models (it falls back to a cloud machine and fails on missing credits),
	// so it must not count as healthy or enter rotation.
	if e.requireDevice && (e.Acc == nil || e.Acc.DeviceID == "") {
		return false
	}
	if e.deviceKnown && !e.deviceOnline && e.Acc != nil && e.Acc.DeviceID != "" {
		return false
	}
	return true
}

// InFlight returns the current lease count.
func (e *Entry) InFlight() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inFlight
}

// Fails returns the consecutive-failure count used for weighting and breaking.
func (e *Entry) Fails() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fails
}

// LastError returns the most recent upstream error text, for the panel.
func (e *Entry) LastError() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastErr
}

// LastUsed returns when this account last served a request.
func (e *Entry) LastUsed() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastUsed
}

// AuthInvalid reports whether the account was disabled by a rejected credential.
func (e *Entry) AuthInvalid() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.authInvalid
}

// EffectiveLimit returns the adaptive concurrency cap currently in force
// (0 = unlimited).
func (e *Entry) EffectiveLimit() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	max := 0
	if e.pool != nil {
		max = e.pool.cfg.Pool.MaxInFlight
	}
	return e.effectiveLimitLocked(max)
}

func (e *Entry) effectiveLimitLocked(poolMax int) int {
	if poolMax <= 0 {
		return 0
	}
	if e.limit <= 0 || e.limit > poolMax {
		return poolMax
	}
	return e.limit
}

// SetModels records the model ids this account can serve. An empty list is
// recorded as "discovered none" so Acquire can skip the account; callers that
// failed discovery must not call this.
func (e *Entry) SetModels(ids []string) {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			m[id] = true
		}
	}
	e.mu.Lock()
	e.models = m
	e.modelsAt = time.Now()
	e.mu.Unlock()
}

// SupportsModel reports whether the account can serve model. Unknown caches
// (never discovered) pass so an un-warmed account is not pre-filtered.
func (e *Entry) SupportsModel(model string) bool {
	if model == "" {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.supportsModelLocked(model)
}

func (e *Entry) supportsModelLocked(model string) bool {
	if model == "" || e.modelsAt.IsZero() {
		return true
	}
	if e.models[model] {
		return true
	}
	// Provider wildcard, e.g. "deepseek/*".
	if i := strings.LastIndex(model, "/"); i > 0 && e.models[model[:i]+"/*"] {
		return true
	}
	return false
}

// ModelsAge returns when the model cache was last written (zero if never).
func (e *Entry) ModelsAge() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.modelsAt
}

// EntryStats is the per-account rolling view used by status/metrics and by
// latency-aware selection.
type EntryStats struct {
	Samples     int     `json:"samples"`
	SuccessRate float64 `json:"success_rate"`
	P50Ms       float64 `json:"p50_ms"`
	P95Ms       float64 `json:"p95_ms"`
	// TTFTP50Ms/TTFTP95Ms use the streaming first-token lag of successful
	// attempts. They are 0 until a streaming request has been observed.
	TTFTP50Ms   float64 `json:"ttft_p50_ms,omitempty"`
	TTFTP95Ms   float64 `json:"ttft_p95_ms,omitempty"`
	TTFTSamples int     `json:"ttft_samples,omitempty"`
	Requests    uint64  `json:"requests"`
}

// Stats returns this entry's rolling latency/outcome view.
func (e *Entry) Stats() EntryStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.statsLocked()
}

func (e *Entry) statsLocked() EntryStats {
	out := EntryStats{Samples: len(e.samples), Requests: e.requests}
	if len(e.samples) == 0 {
		return out
	}
	durs := make([]time.Duration, 0, len(e.samples))
	ttfts := make([]time.Duration, 0, len(e.samples))
	ok := 0
	for _, s := range e.samples {
		durs = append(durs, s.dur)
		if s.ttft > 0 {
			ttfts = append(ttfts, s.ttft)
		}
		if s.ok {
			ok++
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
	out.SuccessRate = float64(ok) / float64(len(durs))
	out.P50Ms = float64(percentile(durs, 0.50)) / float64(time.Millisecond)
	out.P95Ms = float64(percentile(durs, 0.95)) / float64(time.Millisecond)
	if len(ttfts) > 0 {
		out.TTFTSamples = len(ttfts)
		out.TTFTP50Ms = float64(percentile(ttfts, 0.50)) / float64(time.Millisecond)
		out.TTFTP95Ms = float64(percentile(ttfts, 0.95)) / float64(time.Millisecond)
	}
	return out
}

func percentile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// qualityLocked returns selection multipliers in (0,1] from observed outcomes
// and latency. No samples means neutral (1, 1).
//
// Speed is judged from first-token lag when available instead of total request
// duration: total duration mostly measures how long the answer was, while TTFT
// reflects how quickly this account's upstream turn starts. Falling back to
// duration keeps old samples and non-streaming traffic useful.
func (e *Entry) qualityLocked() (succ, speed float64) {
	if len(e.samples) == 0 {
		return 1, 1
	}
	var durs, ttfts []time.Duration
	ok := 0
	for _, s := range e.samples {
		durs = append(durs, s.dur)
		if s.ttft > 0 {
			ttfts = append(ttfts, s.ttft)
		}
		if s.ok {
			ok++
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
	rate := float64(ok) / float64(len(durs))
	succ = 0.15 + 0.85*rate*rate
	latency := percentile(durs, 0.50).Seconds()
	const ttftScaleSeconds = 8.0
	if len(ttfts) > 0 {
		latency = percentile(ttfts, 0.50).Seconds()
		speed = ttftScaleSeconds / (ttftScaleSeconds + latency)
	} else {
		speed = 25.0 / (25.0 + latency)
	}
	return succ, speed
}

// NoteFreshCache records whether a fresh jam's first turn hit the prompt cache.
// It feeds the cold-cache penalty used when picking an account for a new chat.
func (e *Entry) NoteFreshCache(hit bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	const cacheWindow = 16
	if len(e.cacheRing) < cacheWindow {
		e.cacheRing = append(e.cacheRing, hit)
	} else {
		e.cacheRing[e.cachePos] = hit
		e.cachePos = (e.cachePos + 1) % cacheWindow
	}
	e.cacheTurns++
	if hit {
		e.cacheHits++
	}
	e.mu.Unlock()
}

func (e *Entry) freshCacheHitRateLocked() (rate float64, samples int) {
	if len(e.cacheRing) == 0 {
		return 0, 0
	}
	hits := 0
	for _, h := range e.cacheRing {
		if h {
			hits++
		}
	}
	return float64(hits) / float64(len(e.cacheRing)), len(e.cacheRing)
}

// coldPenaltyLocked down-weights accounts with a history of cold fresh turns.
// Fewer than two samples stay neutral so a single miss does not banish an account.
func (e *Entry) coldPenaltyLocked() float64 {
	rate, n := e.freshCacheHitRateLocked()
	if n < 2 {
		return 1
	}
	if rate <= 0 {
		return 0.25
	}
	if rate < 0.5 {
		return 0.40
	}
	if rate < 0.8 {
		return 0.70
	}
	return 1
}

// observe records one lease-level outcome sample.
func (e *Entry) observe(d, ttft time.Duration, ok bool) {
	if d < 0 {
		d = 0
	}
	if ttft < 0 {
		ttft = 0
	}
	e.mu.Lock()
	s := sample{dur: d, ttft: ttft, ok: ok}
	if len(e.samples) < sampleWindow {
		e.samples = append(e.samples, s)
	} else {
		e.samples[e.samplePos] = s
		e.samplePos = (e.samplePos + 1) % sampleWindow
	}
	e.mu.Unlock()
}

// Pool is the rotation set.
type Pool struct {
	cfg      *config.Config
	mu       sync.Mutex
	entries  map[string]*Entry // uid -> entry
	rrCursor map[string]int    // strategy cursor by realm-ish key
	seq      uint64
	waiters  []*waiter
	device   map[string]bool // tunnel state reported before an account loaded

	queueEnqueued  atomic.Uint64
	queueTimeouts  atomic.Uint64
	queueFull      atomic.Uint64
	queueWakeups   atomic.Uint64
	queueWaitNanos atomic.Int64
	queueWaitCount atomic.Uint64

	stickyWaitCount     atomic.Uint64
	stickyWaitTimeouts  atomic.Uint64
	stickyWaitFallbacks atomic.Uint64
	stickyWaitNanos     atomic.Int64

	// wakeCh is closed and replaced whenever a slot frees or pool state
	// changes. Sticky-affinity waiters select on it for immediate wake-up.
	wakeCh chan struct{}
}

type waiter struct {
	ready chan struct{}
}

type scored struct {
	e *Entry
}

// Lease pairs a picked entry with a Release func.
type Lease struct {
	*Entry
	p         *Pool
	startedAt time.Time

	noteMu     sync.Mutex
	noted      bool
	lastOK     bool
	firstToken time.Duration // first-token lag for this attempt; 0 unknown
	release    func()
	relOnce    sync.Once
}

// NoteFirstToken records how long this attempt waited before its first model
// output token. It feeds per-account TTFT stats and speed-weighted selection.
func (l *Lease) NoteFirstToken(d time.Duration) {
	if l == nil {
		return
	}
	if d <= 0 {
		return
	}
	l.noteMu.Lock()
	if l.firstToken == 0 || d < l.firstToken {
		l.firstToken = d
	}
	l.noteMu.Unlock()
}

// NoteResult records the attempt outcome and, when the lease is released,
// turns it into one latency sample.
func (l *Lease) NoteResult(err error) {
	// Request-level/validation errors do not describe account health and must
	// not enter its success or latency window.
	if IsClientError(err) {
		l.noteMu.Lock()
		l.noted = false
		l.noteMu.Unlock()
		l.Entry.NoteClientError(err)
		return
	}
	l.noteMu.Lock()
	l.noted = true
	l.lastOK = err == nil
	l.noteMu.Unlock()
	l.Entry.NoteResult(err)
}

// Release returns the in-flight slot. Idempotent.
func (l *Lease) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.relOnce.Do(l.release)
}

// New builds an empty pool.
func New(cfg *config.Config) *Pool {
	return &Pool{
		cfg:      cfg,
		entries:  map[string]*Entry{},
		rrCursor: map[string]int{},
		device:   map[string]bool{},
		wakeCh:   make(chan struct{}),
	}
}

// notifyLocked broadcasts a state change to sticky waiters. Caller holds p.mu.
func (p *Pool) notifyLocked() {
	if p.wakeCh != nil {
		close(p.wakeCh)
	}
	p.wakeCh = make(chan struct{})
}

// Sync reconciles the pool with the store: adds new accounts, drops removed
// ones (state for a returning UID is preserved while it stays loaded).
func (p *Pool) Sync(st *store.Store) error {
	accts, err := st.List()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range accts {
		seen[a.UID] = true
		e, ok := p.entries[a.UID]
		if !ok {
			e = p.newEntryLocked(a)
			p.entries[a.UID] = e
		} else {
			e.mu.Lock()
			old := e.Acc
			e.Acc = a
			e.pool = p
			e.maxLimit = p.adaptiveCap()
			e.requireDevice = p.cfg.DeviceTunnel.Enabled
			if known, ok := p.device[a.UID]; ok && a.DeviceID != "" {
				e.deviceKnown = true
				e.deviceOnline = known
			}
			// Re-login replaces credentials; a prior 401 lockout must not keep
			// the freshly authenticated account disabled.
			if old != nil && (old.SessionID != a.SessionID || old.ClientJWT != a.ClientJWT || old.APIKey != a.APIKey) {
				if e.authInvalid {
					e.authInvalid = false
					e.disabled = false
					e.breakUntil = time.Time{}
					e.fails = 0
					e.lastErr = ""
				}
			}
			e.mu.Unlock()
		}
	}
	for uid := range p.entries {
		if !seen[uid] {
			delete(p.entries, uid)
		}
	}
	return nil
}

func (p *Pool) newEntryLocked(a *store.Account) *Entry {
	e := &Entry{Acc: a, pool: p, maxLimit: p.adaptiveCap(), requireDevice: p.cfg.DeviceTunnel.Enabled}
	if known, ok := p.device[a.UID]; ok && a.DeviceID != "" {
		e.deviceKnown = true
		e.deviceOnline = known
	}
	return e
}

func (p *Pool) adaptiveCap() int {
	if !p.cfg.Pool.Adaptive || p.cfg.Pool.MaxInFlight <= 0 {
		return 0
	}
	return p.cfg.Pool.MaxInFlight
}

// Count returns the number of loaded entries.
func (p *Pool) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// HealthyCount returns how many loaded entries can serve right now.
func (p *Pool) HealthyCount() int {
	healthy, _, _ := p.DeviceCounts()
	return healthy
}

// DeviceCounts returns (healthy entries, online tunnels, known tunnels).
func (p *Pool) DeviceCounts() (healthy, online, known int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, e := range p.entries {
		if e.Acc == nil || !e.Acc.Enabled {
			continue
		}
		e.mu.Lock()
		if e.usableLocked(now) {
			healthy++
		}
		if e.Acc.DeviceID != "" && e.deviceKnown {
			known++
			if e.deviceOnline {
				online++
			}
		}
		e.mu.Unlock()
	}
	return healthy, online, known
}

// UIDs returns the loaded account ids sorted for deterministic rotation.
func (p *Pool) UIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.entries))
	for uid := range p.entries {
		out = append(out, uid)
	}
	sort.Strings(out)
	return out
}

// Get returns the entry for uid, or nil.
func (p *Pool) Get(uid string) *Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entries[uid]
}

// Accounts returns the loaded account records for background maintenance such
// as keeping Clerk session tokens warm.
func (p *Pool) Accounts() []*store.Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*store.Account, 0, len(p.entries))
	for _, e := range p.entries {
		if e.Acc != nil {
			out = append(out, e.Acc)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// Remove drops an entry (used after an account is deleted from the store).
func (p *Pool) Remove(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, uid)
}

// SetDeviceOnline records live tunnel state for one account. Going online
// clears an offline break immediately; going offline takes the account out of
// rotation until it reconnects.
func (p *Pool) SetDeviceOnline(uid string, online bool) {
	p.mu.Lock()
	p.device[uid] = online
	e := p.entries[uid]
	p.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	e.deviceKnown = true
	e.deviceOnline = online
	if online && e.offlineBroken {
		e.offlineBroken = false
		if e.lastErr == "device is offline" {
			e.lastErr = ""
		}
		// Clear only the offline break; a longer explicit cooldown stays.
		if time.Until(e.breakUntil) <= offlineBreak {
			e.breakUntil = time.Time{}
		}
	}
	e.mu.Unlock()
	p.wakeHead()
}

// PoolStats reports queue pressure and wait timing.
type PoolStats struct {
	QueueDepth     int     `json:"queue_depth"`
	QueueMax       int     `json:"queue_max"`
	QueueEnqueued  uint64  `json:"queue_enqueued"`
	QueueTimeouts  uint64  `json:"queue_timeouts"`
	QueueFull      uint64  `json:"queue_full"`
	QueueWakeups   uint64  `json:"queue_wakeups"`
	QueueWaitAvgMs float64 `json:"queue_wait_avg_ms"`
	QueueWaitCount uint64  `json:"queue_served"`

	StickyWaitCount     uint64  `json:"sticky_wait_count"`
	StickyWaitTimeouts  uint64  `json:"sticky_wait_timeouts"`
	StickyWaitFallbacks uint64  `json:"sticky_wait_fallbacks"`
	StickyWaitAvgMs     float64 `json:"sticky_wait_avg_ms"`
}

// Stats returns queue counters.
func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	depth := len(p.waiters)
	p.mu.Unlock()
	out := PoolStats{
		QueueDepth:          depth,
		QueueMax:            p.cfg.Pool.QueueMax,
		QueueEnqueued:       p.queueEnqueued.Load(),
		QueueTimeouts:       p.queueTimeouts.Load(),
		QueueFull:           p.queueFull.Load(),
		QueueWakeups:        p.queueWakeups.Load(),
		QueueWaitCount:      p.queueWaitCount.Load(),
		StickyWaitCount:     p.stickyWaitCount.Load(),
		StickyWaitTimeouts:  p.stickyWaitTimeouts.Load(),
		StickyWaitFallbacks: p.stickyWaitFallbacks.Load(),
	}
	if n := out.QueueWaitCount; n > 0 {
		out.QueueWaitAvgMs = float64(p.queueWaitNanos.Load()) / float64(n) / float64(time.Millisecond)
	}
	if n := out.StickyWaitCount; n > 0 {
		out.StickyWaitAvgMs = float64(p.stickyWaitNanos.Load()) / float64(n) / float64(time.Millisecond)
	}
	return out
}

// NoteFreshCache records a fresh-thread cache observation for one account.
func (p *Pool) NoteFreshCache(uid string, hit bool) {
	p.mu.Lock()
	e := p.entries[uid]
	p.mu.Unlock()
	if e != nil {
		e.NoteFreshCache(hit)
	}
}

// Snapshot is a read-only view for the admin/status surface.
type Snapshot struct {
	UID             string  `json:"uid"`
	Email           string  `json:"email,omitempty"`
	Name            string  `json:"name,omitempty"`
	Org             string  `json:"org"`
	Enabled         bool    `json:"enabled"`
	Healthy         bool    `json:"healthy"`
	InFlight        int     `json:"in_flight"`
	Fails           int     `json:"fails"`
	LastErr         string  `json:"last_err,omitempty"`
	LastUsed        string  `json:"last_used,omitempty"`
	BreakFor        string  `json:"break_for,omitempty"`
	AuthInvalid     bool    `json:"auth_invalid,omitempty"`
	DeviceKnown     bool    `json:"device_known,omitempty"`
	DeviceOnline    bool    `json:"device_online,omitempty"`
	EffectiveLimit  int     `json:"effective_limit,omitempty"`
	P50Ms           float64 `json:"p50_ms,omitempty"`
	P95Ms           float64 `json:"p95_ms,omitempty"`
	TTFTP50Ms       float64 `json:"ttft_p50_ms,omitempty"`
	TTFTP95Ms       float64 `json:"ttft_p95_ms,omitempty"`
	TTFTSamples     int     `json:"ttft_samples,omitempty"`
	SuccessRate     float64 `json:"success_rate,omitempty"`
	Samples         int     `json:"samples,omitempty"`
	Requests        uint64  `json:"requests,omitempty"`
	LastKind        string  `json:"last_error_kind,omitempty"`
	FreshCacheHits  uint64  `json:"fresh_cache_hits,omitempty"`
	FreshCacheTurns uint64  `json:"fresh_cache_turns,omitempty"`
	FreshCacheRate  float64 `json:"fresh_cache_hit_rate,omitempty"`
}

// Snap returns all entries.
func (p *Pool) Snap() []Snapshot {
	p.mu.Lock()
	entries := make([]*Entry, 0, len(p.entries))
	for _, e := range p.entries {
		entries = append(entries, e)
	}
	p.mu.Unlock()

	now := time.Now()
	out := make([]Snapshot, 0, len(entries))
	for _, e := range entries {
		e.mu.Lock()
		stats := e.statsLocked()
		cacheRate, _ := e.freshCacheHitRateLocked()
		s := Snapshot{
			UID:             e.Acc.UID,
			InFlight:        e.inFlight,
			Fails:           e.fails,
			LastErr:         e.lastErr,
			Healthy:         e.usableLocked(now),
			AuthInvalid:     e.authInvalid,
			DeviceKnown:     e.deviceKnown,
			DeviceOnline:    e.deviceOnline,
			EffectiveLimit:  e.effectiveLimitLocked(p.cfg.Pool.MaxInFlight),
			P50Ms:           round1(stats.P50Ms),
			P95Ms:           round1(stats.P95Ms),
			TTFTP50Ms:       round1(stats.TTFTP50Ms),
			TTFTP95Ms:       round1(stats.TTFTP95Ms),
			TTFTSamples:     stats.TTFTSamples,
			SuccessRate:     round3(stats.SuccessRate),
			Samples:         stats.Samples,
			Requests:        stats.Requests,
			LastKind:        e.lastKind.String(),
			FreshCacheHits:  e.cacheHits,
			FreshCacheTurns: e.cacheTurns,
			FreshCacheRate:  round3(cacheRate),
		}
		if e.Acc != nil {
			s.Email = e.Acc.Email
			s.Name = e.Acc.Name
			s.Org = e.Acc.DefaultOrg()
			s.Enabled = e.Acc.Enabled
		}
		if !e.lastUsed.IsZero() {
			s.LastUsed = e.lastUsed.UTC().Format(time.RFC3339)
		}
		if now.Before(e.breakUntil) {
			s.BreakFor = time.Until(e.breakUntil).Round(time.Second).String()
		}
		e.mu.Unlock()
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

type pickStatus int

const (
	pickOK pickStatus = iota
	pickFull
	pickNoCandidate
)

// Acquire picks an account and takes an in-flight lease. tried are UIDs to
// skip (request-level rotation). When every usable account is at capacity the
// caller waits in the bounded FIFO queue.
func (p *Pool) Acquire(ctx context.Context, tried []string, wantOrg string) (*Lease, error) {
	return p.AcquireModel(ctx, tried, wantOrg, "")
}

// AcquireOne leases a specific account without queueing (used by background
// model discovery so it can target each account in turn).
func (p *Pool) AcquireOne(ctx context.Context, uid string) (*Lease, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[uid]
	if e == nil || e.Acc == nil || !e.Acc.Enabled {
		return nil, ErrNoAccount
	}
	now := time.Now()
	e.mu.Lock()
	if !e.usableLocked(now) {
		e.mu.Unlock()
		return nil, ErrNoAccount
	}
	limit := e.effectiveLimitLocked(p.cfg.Pool.MaxInFlight)
	if limit > 0 && e.inFlight >= limit {
		e.mu.Unlock()
		return nil, ErrNoAccount
	}
	p.seq++
	e.inFlight++
	e.usedSeq = p.seq
	e.lastUsed = now
	e.requests++
	e.mu.Unlock()

	lease := &Lease{Entry: e, p: p, startedAt: now}
	lease.release = func() { p.release(lease) }
	return lease, nil
}

// leaseEntryLocked increments entry counters and returns a lease. Caller holds p.mu.
func (p *Pool) leaseEntryLocked(picked *Entry, now time.Time) *Lease {
	p.seq++
	picked.mu.Lock()
	picked.inFlight++
	picked.usedSeq = p.seq
	picked.lastUsed = now
	picked.requests++
	picked.mu.Unlock()
	lease := &Lease{Entry: picked, p: p, startedAt: now}
	lease.release = func() { p.release(lease) }
	return lease
}

// AcquireModel is Acquire with an optional model filter. Accounts whose
// discovered model cache does not contain wantModel are skipped; unknown
// caches are not pre-filtered.
func (p *Pool) AcquireModel(ctx context.Context, tried []string, wantOrg, wantModel string) (*Lease, error) {
	return p.AcquireModelPreferred(ctx, tried, wantOrg, wantModel, "")
}

// AcquireModelPreferred behaves like AcquireModel but prefers preferUID when
// it is a live candidate. A chat session bound to one account keeps its jam
// (and therefore its warm thread startup) instead of rolling onto another
// account; other accounts are still used as a fallback when preferUID is
// unavailable, excluded, or full.
func (p *Pool) AcquireModelPreferred(ctx context.Context, tried []string, wantOrg, wantModel, preferUID string) (*Lease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		w        *waiter
		timer    *time.Timer
		deadline <-chan time.Time
		queuedAt time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		p.mu.Lock()
		switch {
		case w != nil && len(p.waiters) > 0 && p.waiters[0] == w:
			lease, st := p.tryAcquireLocked(tried, wantOrg, wantModel, preferUID)
			if st == pickOK {
				p.removeWaiterLocked(w)
				p.recordWait(queuedAt)
				p.signalHeadLocked()
				p.mu.Unlock()
				return lease, nil
			}
			if st == pickNoCandidate {
				p.removeWaiterLocked(w)
				p.recordWait(queuedAt)
				p.signalHeadLocked()
				p.mu.Unlock()
				return nil, ErrNoAccount
			}
			// Still full: go back to waiting.
		case w != nil:
			// Not at the head yet; wait for our turn.
		case len(p.waiters) == 0:
			lease, st := p.tryAcquireLocked(tried, wantOrg, wantModel, preferUID)
			if st == pickOK {
				p.mu.Unlock()
				return lease, nil
			}
			if st == pickNoCandidate {
				p.mu.Unlock()
				return nil, ErrNoAccount
			}
			// pickFull falls through to queueing.
			if p.cfg.Pool.QueueMax <= 0 {
				p.mu.Unlock()
				return nil, ErrNoAccount
			}
			w, timer, deadline, queuedAt = p.enqueueLocked()
			if w == nil {
				p.mu.Unlock()
				return nil, ErrQueueFull
			}
		default:
			// Fairness: new callers line up behind existing waiters.
			if p.cfg.Pool.QueueMax <= 0 {
				p.mu.Unlock()
				return nil, ErrNoAccount
			}
			w, timer, deadline, queuedAt = p.enqueueLocked()
			if w == nil {
				p.mu.Unlock()
				return nil, ErrQueueFull
			}
		}
		p.mu.Unlock()

		select {
		case <-w.ready:
		case <-ctx.Done():
			return nil, p.cancelWaiter(w, ctx.Err(), queuedAt)
		case <-deadline:
			return nil, p.timeoutWaiter(w, queuedAt)
		}
	}
}

// preferredState describes whether a pinned account can serve right now.
type preferredState int

const (
	preferredReady preferredState = iota
	preferredFull
	preferredUnavailable
)

// preferredStateLocked checks one pinned UID without picking alternatives.
// Caller holds p.mu.
func (p *Pool) preferredStateLocked(uid string, tried []string, wantOrg, wantModel string, now time.Time) (*Entry, preferredState) {
	if uid == "" {
		return nil, preferredUnavailable
	}
	for _, t := range tried {
		if t == uid {
			return nil, preferredUnavailable
		}
	}
	e := p.entries[uid]
	if e == nil || e.Acc == nil || !e.Acc.Enabled {
		return nil, preferredUnavailable
	}
	if wantOrg != "" && e.Acc.DefaultOrg() != wantOrg {
		return nil, preferredUnavailable
	}
	e.mu.Lock()
	usable := e.usableLocked(now)
	supported := wantModel == "" || e.supportsModelLocked(wantModel)
	limit := e.effectiveLimitLocked(p.cfg.Pool.MaxInFlight)
	atCap := limit > 0 && e.inFlight >= limit
	e.mu.Unlock()
	if !usable || !supported {
		return nil, preferredUnavailable
	}
	if atCap {
		return e, preferredFull
	}
	return e, preferredReady
}

// AcquireModelPinned keeps a warm session on preferUID when that account is
// usable and only temporarily at its concurrency cap: it waits up to wait for
// a slot instead of immediately rolling the conversation onto another account
// (which would force a cold jam and lose the prompt cache). Waiting is bounded;
// after wait, or when the account is disabled/unhealthy/unsupported/excluded,
// it falls back to the normal AcquireModelPreferred selection.
func (p *Pool) AcquireModelPinned(ctx context.Context, tried []string, wantOrg, wantModel, preferUID string, wait time.Duration) (*Lease, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if preferUID == "" || wait <= 0 {
		return p.AcquireModelPreferred(ctx, tried, wantOrg, wantModel, preferUID)
	}
	start := time.Now()
	deadline := start.Add(wait)
	p.stickyWaitCount.Add(1)
	timedOut := false
	for {
		now := time.Now()
		p.mu.Lock()
		e, st := p.preferredStateLocked(preferUID, tried, wantOrg, wantModel, now)
		if st == preferredReady {
			lease := p.leaseEntryLocked(e, now)
			p.mu.Unlock()
			p.stickyWaitNanos.Add(time.Since(start).Nanoseconds())
			return lease, nil
		}
		if st == preferredUnavailable {
			p.mu.Unlock()
			p.stickyWaitNanos.Add(time.Since(start).Nanoseconds())
			return p.AcquireModelPreferred(ctx, tried, wantOrg, wantModel, preferUID)
		}
		// preferredFull: wait for a release notification or a short recheck.
		wake := p.wakeCh
		p.mu.Unlock()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			timedOut = true
			break
		}
		recheck := remaining
		if recheck > 100*time.Millisecond {
			recheck = 100 * time.Millisecond
		}
		t := time.NewTimer(recheck)
		select {
		case <-ctx.Done():
			t.Stop()
			p.stickyWaitNanos.Add(time.Since(start).Nanoseconds())
			return nil, ctx.Err()
		case <-wake:
			t.Stop()
		case <-t.C:
		}
	}
	p.stickyWaitNanos.Add(time.Since(start).Nanoseconds())
	if timedOut {
		p.stickyWaitTimeouts.Add(1)
	}
	lease, err := p.AcquireModelPreferred(ctx, tried, wantOrg, wantModel, preferUID)
	if err == nil && lease != nil && lease.Acc != nil && lease.Acc.UID != preferUID {
		p.stickyWaitFallbacks.Add(1)
	}
	return lease, err
}

// enqueueLocked registers a waiter. Caller holds p.mu. Returns nil waiter when
// the queue is full.
func (p *Pool) enqueueLocked() (*waiter, *time.Timer, <-chan time.Time, time.Time) {
	if len(p.waiters) >= p.cfg.Pool.QueueMax {
		p.queueFull.Add(1)
		return nil, nil, nil, time.Time{}
	}
	w := &waiter{ready: make(chan struct{}, 1)}
	p.waiters = append(p.waiters, w)
	p.queueEnqueued.Add(1)
	tmo := p.cfg.Pool.QueueTimeout.Std()
	if tmo <= 0 {
		tmo = 20 * time.Second
	}
	t := time.NewTimer(tmo)
	return w, t, t.C, time.Now()
}

func (p *Pool) cancelWaiter(w *waiter, err error, queuedAt time.Time) error {
	p.mu.Lock()
	if p.removeWaiterLocked(w) {
		p.recordWait(queuedAt)
		p.signalHeadLocked()
	}
	p.mu.Unlock()
	return err
}

func (p *Pool) timeoutWaiter(w *waiter, queuedAt time.Time) error {
	p.mu.Lock()
	if p.removeWaiterLocked(w) {
		p.queueTimeouts.Add(1)
		p.recordWait(queuedAt)
		p.signalHeadLocked()
	}
	p.mu.Unlock()
	return ErrQueueTimeout
}

func (p *Pool) removeWaiterLocked(w *waiter) bool {
	for i, x := range p.waiters {
		if x == w {
			p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
			return true
		}
	}
	return false
}

func (p *Pool) recordWait(since time.Time) {
	if since.IsZero() {
		return
	}
	d := time.Since(since)
	if d < 0 {
		d = 0
	}
	p.queueWaitNanos.Add(int64(d))
	p.queueWaitCount.Add(1)
}

func (p *Pool) signalHeadLocked() {
	if len(p.waiters) == 0 {
		return
	}
	select {
	case p.waiters[0].ready <- struct{}{}:
		p.queueWakeups.Add(1)
	default:
	}
}

// wakeHead nudges the queue head after state changed outside a lease release.
func (p *Pool) wakeHead() {
	p.mu.Lock()
	p.signalHeadLocked()
	p.notifyLocked()
	p.mu.Unlock()
}

// tryAcquireLocked makes the selection decision. Caller holds p.mu.
func (p *Pool) tryAcquireLocked(tried []string, wantOrg, wantModel, preferUID string) (*Lease, pickStatus) {
	var skip map[string]bool
	if len(tried) > 0 {
		skip = make(map[string]bool, len(tried))
		for _, t := range tried {
			skip[t] = true
		}
	}
	now := time.Now()
	var live []*scored
	full := false
	for _, e := range p.entries {
		if e.Acc == nil || !e.Acc.Enabled {
			continue
		}
		if skip[e.Acc.UID] {
			continue
		}
		if wantOrg != "" && e.Acc.DefaultOrg() != wantOrg {
			continue
		}
		e.mu.Lock()
		if !e.usableLocked(now) {
			e.mu.Unlock()
			continue
		}
		if wantModel != "" && !e.supportsModelLocked(wantModel) {
			e.mu.Unlock()
			continue
		}
		limit := e.effectiveLimitLocked(p.cfg.Pool.MaxInFlight)
		atCap := limit > 0 && e.inFlight >= limit
		e.mu.Unlock()
		if atCap {
			full = true
			continue
		}
		live = append(live, &scored{e})
	}
	if len(live) == 0 {
		if full {
			return nil, pickFull
		}
		return nil, pickNoCandidate
	}

	var picked *Entry
	if preferUID != "" {
		for _, s := range live {
			if s.e.Acc.UID == preferUID {
				picked = s.e
				break
			}
		}
	}
	if picked == nil {
		switch p.cfg.Pool.Strategy {
		case "round_robin":
			picked = p.pickRoundRobinLocked(live)
		case "sequential_exhaust":
			picked = p.pickSequentialLocked(live)
		default:
			picked = p.pickWeightedLocked(live)
		}
	}
	if picked == nil {
		return nil, pickNoCandidate
	}

	lease := p.leaseEntryLocked(picked, now)
	return lease, pickOK
}

func (p *Pool) release(l *Lease) {
	l.noteMu.Lock()
	noted, ok, ttft := l.noted, l.lastOK, l.firstToken
	l.noteMu.Unlock()
	if noted {
		l.Entry.observe(time.Since(l.startedAt), ttft, ok)
	}
	p.mu.Lock()
	l.Entry.mu.Lock()
	if l.Entry.inFlight > 0 {
		l.Entry.inFlight--
	}
	l.Entry.mu.Unlock()
	p.signalHeadLocked()
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *Pool) pickWeightedLocked(live []*scored) *Entry {
	// weight = (1 + idleHours capped) * success * speed * loadFactor * cacheFactor.
	// loadFactor spreads new sessions away from accounts near their concurrency
	// cap; cacheFactor prefers accounts whose fresh jams actually hit prompt cache.
	weights := make([]float64, len(live))
	total := 0.0
	now := time.Now()
	poolMax := p.cfg.Pool.MaxInFlight
	for i, s := range live {
		s.e.mu.Lock()
		idle := now.Sub(s.e.lastUsed).Hours()
		w := 1.0 + idle
		if w > 25 {
			w = 25
		}
		if p.cfg.Pool.Adaptive {
			succ, speed := s.e.qualityLocked()
			w *= succ * speed
		}
		if limit := s.e.effectiveLimitLocked(poolMax); limit > 0 {
			// At 0 in-flight: 1.0; at half cap: 0.5; near cap: ~0.33.
			w *= float64(limit) / float64(limit+2*s.e.inFlight)
		}
		w *= s.e.coldPenaltyLocked()
		s.e.mu.Unlock()
		if w < 0.05 {
			w = 0.05
		}
		weights[i] = w
		total += w
	}
	r, err := rand.Int(rand.Reader, big.NewInt(int64(total*1000)))
	if err != nil {
		return live[0].e
	}
	target := float64(r.Int64()) / 1000
	acc := 0.0
	for i, w := range weights {
		acc += w
		if target <= acc {
			return live[i].e
		}
	}
	return live[len(live)-1].e
}

func (p *Pool) pickRoundRobinLocked(live []*scored) *Entry {
	key := "default"
	idx := p.rrCursor[key] % len(live)
	p.rrCursor[key]++
	return live[idx].e
}

func (p *Pool) pickSequentialLocked(live []*scored) *Entry {
	type seqEntry struct {
		e   *Entry
		seq uint64
	}
	items := make([]seqEntry, len(live))
	for i, s := range live {
		s.e.mu.Lock()
		items[i] = seqEntry{e: s.e, seq: s.e.usedSeq}
		s.e.mu.Unlock()
	}
	sort.Slice(items, func(i, j int) bool { return items[i].seq < items[j].seq })
	return items[0].e
}

// NoteResult records success/failure to drive breakers and adaptive limits.
func (e *Entry) NoteResult(err error) {
	var wake bool
	e.mu.Lock()
	now := time.Now()
	if err == nil {
		e.fails = 0
		e.lastErr = ""
		e.authInvalid = false
		e.offlineBroken = false
		e.lastKind = FailureTransient
		if e.maxLimit > 0 {
			if e.limit <= 0 {
				e.limit = e.maxLimit
			}
			e.successStreak++
			if e.successStreak >= adaptiveRaiseAfter && e.limit < e.maxLimit {
				e.limit++
				e.successStreak = 0
			}
		}
		e.mu.Unlock()
		return
	}

	kind := ClassifyError(err)
	if kind == FailureClient {
		e.lastErr = err.Error()
		e.lastKind = FailureClient
		e.mu.Unlock()
		return
	}
	e.fails++
	e.lastErr = err.Error()
	e.lastKind = kind
	e.successStreak = 0
	switch kind {
	case FailureAuth:
		// A rejected credential will stay rejected until someone re-logs in.
		e.authInvalid = true
		e.disabled = true
		wake = true
	case FailureOffline:
		e.offlineBroken = true
		if until := now.Add(offlineBreak); until.After(e.breakUntil) {
			e.breakUntil = until
		}
		wake = true
	case FailureRateLimit:
		d := retryAfter(err)
		if until := now.Add(d); until.After(e.breakUntil) {
			e.breakUntil = until
		}
		if e.maxLimit > 0 {
			if e.limit <= 0 {
				e.limit = e.maxLimit
			}
			e.limit = maxInt(1, e.limit/2)
		}
	default:
		if e.fails >= 3 {
			// Exponential breaker: 1m, 2m, 4m ... capped 30m.
			backoff := time.Minute << (e.fails - 3)
			if backoff > 30*time.Minute {
				backoff = 30 * time.Minute
			}
			if until := now.Add(backoff); until.After(e.breakUntil) {
				e.breakUntil = until
			}
		}
		if e.maxLimit > 0 {
			if e.limit <= 0 {
				e.limit = e.maxLimit
			}
			if e.limit > 1 {
				e.limit--
			}
		}
	}
	e.mu.Unlock()
	if wake {
		e.wake()
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// NoteClientError records a request-level/validation failure for diagnostics
// only. It deliberately leaves fails, breaker state, adaptive limit and the
// latency window untouched.
func (e *Entry) NoteClientError(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	e.lastErr = err.Error()
	e.lastKind = FailureClient
	e.mu.Unlock()
}

// NoteOffline takes the account out of rotation because its device has no
// client attached. Capy refuses to create a thread in that state.
func (e *Entry) NoteOffline() {
	e.mu.Lock()
	e.fails++
	e.lastErr = "device is offline"
	e.lastKind = FailureOffline
	e.offlineBroken = true
	if until := time.Now().Add(offlineBreak); until.After(e.breakUntil) {
		e.breakUntil = until
	}
	e.mu.Unlock()
	e.wake()
}

// Disable marks an account out of rotation (terminal until revived).
func (e *Entry) Disable() {
	e.mu.Lock()
	e.disabled = true
	e.mu.Unlock()
	e.wake()
}

// Revive clears disable + breaker + auth-invalid flags.
func (e *Entry) Revive() {
	e.mu.Lock()
	e.disabled = false
	e.breakUntil = time.Time{}
	e.fails = 0
	e.authInvalid = false
	e.offlineBroken = false
	e.successStreak = 0
	e.mu.Unlock()
	e.wake()
}

// SetEnabled toggles pool participation on the underlying account.
func (e *Entry) SetEnabled(on bool) {
	if e.Acc == nil {
		return
	}
	e.Acc.Enabled = on
	e.wake()
}

func (e *Entry) wake() {
	if e.pool != nil {
		e.pool.wakeHead()
	}
}
