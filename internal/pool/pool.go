// Package pool manages the multi-account rotation for the gateway.
//
// Mirrors the workbuddy api2 pool shape: a set of accounts each with an
// in-flight lease counter, health state, and a selection strategy. Selection
// filters unhealthy/full accounts, then picks by weighted random, round
// robin, or sequential exhaust.
package pool

import (
	"context"
	"crypto/rand"
	"errors"
	"math/big"
	"sort"
	"sync"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/store"
)

// ErrNoAccount is returned when every account is unhealthy, disabled, or at
// its in-flight cap.
var ErrNoAccount = errors.New("no available capy account")

// Entry wraps an account with runtime state.
type Entry struct {
	Acc *store.Account

	mu         sync.Mutex
	inFlight   int
	fails      int
	lastErr    string
	lastUsed   time.Time
	usedSeq    uint64
	breakUntil time.Time
	disabled   bool
}

// Healthy reports whether the entry may serve right now.
func (e *Entry) Healthy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.disabled && time.Now().After(e.breakUntil)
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

// Pool is the rotation set.
type Pool struct {
	cfg      *config.Config
	mu       sync.RWMutex
	entries  map[string]*Entry // uid -> entry
	rrCursor map[string]int    // strategy cursor by realm-ish key
	seq      uint64
}

// New builds an empty pool.
func New(cfg *config.Config) *Pool {
	return &Pool{
		cfg:      cfg,
		entries:  map[string]*Entry{},
		rrCursor: map[string]int{},
	}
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
		if _, ok := p.entries[a.UID]; !ok {
			p.entries[a.UID] = &Entry{Acc: a}
		} else {
			p.entries[a.UID].Acc = a
		}
	}
	for uid := range p.entries {
		if !seen[uid] {
			delete(p.entries, uid)
		}
	}
	return nil
}

// Count returns the number of loaded entries.
func (p *Pool) Count() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.entries)
}

// Get returns the entry for uid, or nil.
func (p *Pool) Get(uid string) *Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.entries[uid]
}

// Remove drops an entry (used after an account is deleted from the store).
func (p *Pool) Remove(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, uid)
}

// Snapshot is a read-only view for the admin/status surface.
type Snapshot struct {
	UID      string `json:"uid"`
	Email    string `json:"email,omitempty"`
	Name     string `json:"name,omitempty"`
	Org      string `json:"org"`
	Enabled  bool   `json:"enabled"`
	Healthy  bool   `json:"healthy"`
	InFlight int    `json:"in_flight"`
	Fails    int    `json:"fails"`
	LastErr  string `json:"last_err,omitempty"`
	LastUsed string `json:"last_used,omitempty"`
	BreakFor string `json:"break_for,omitempty"`
}

// Snap returns all entries.
func (p *Pool) Snap() []Snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Snapshot, 0, len(p.entries))
	for uid, e := range p.entries {
		e.mu.Lock()
		s := Snapshot{
			UID:      uid,
			InFlight: e.inFlight,
			Fails:    e.fails,
			LastErr:  e.lastErr,
			Healthy:  !e.disabled && time.Now().After(e.breakUntil),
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
		if time.Now().Before(e.breakUntil) {
			s.BreakFor = time.Until(e.breakUntil).Round(time.Second).String()
		}
		e.mu.Unlock()
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// scored is a candidate wrapper used during selection.
type scored struct {
	e *Entry
}

// Lease pairs a picked entry with a Release func.
type Lease struct {
	*Entry
	release func()
}

// Release returns the in-flight slot. Idempotent.
func (l *Lease) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.release()
	l.release = nil
}

// Acquire picks an account and takes an in-flight lease. tried are UIDs to
// skip (request-level rotation). ctx is unused today but kept for cancel-aware
// queueing later.
func (p *Pool) Acquire(ctx context.Context, tried []string, wantOrg string) (*Lease, error) {
	p.mu.RLock()
	candidates := make([]*Entry, 0, len(p.entries))
	for _, e := range p.entries {
		candidates = append(candidates, e)
	}
	p.mu.RUnlock()

	skip := map[string]bool{}
	for _, t := range tried {
		skip[t] = true
	}

	// Filter: enabled, healthy, org match, not tried, in-flight under cap.
	var live []*scored
	for _, e := range candidates {
		if e.Acc == nil || !e.Acc.Enabled {
			continue
		}
		if skip[e.Acc.UID] {
			continue
		}
		if wantOrg != "" && e.Acc.DefaultOrg() != wantOrg {
			continue
		}
		if !e.Healthy() {
			continue
		}
		if p.cfg.Pool.MaxInFlight > 0 && e.InFlight() >= p.cfg.Pool.MaxInFlight {
			continue
		}
		live = append(live, &scored{e})
	}
	if len(live) == 0 {
		return nil, ErrNoAccount
	}

	var picked *Entry
	switch p.cfg.Pool.Strategy {
	case "round_robin":
		picked = p.pickRoundRobin(live)
	case "sequential_exhaust":
		picked = p.pickSequential(live)
	default:
		picked = p.pickWeighted(live)
	}
	if picked == nil {
		return nil, ErrNoAccount
	}

	// Take the lease.
	p.mu.Lock()
	p.seq++
	picked.mu.Lock()
	picked.inFlight++
	picked.usedSeq = p.seq
	picked.lastUsed = time.Now()
	picked.mu.Unlock()
	p.mu.Unlock()

	released := false
	var rl sync.Mutex
	rel := func() {
		rl.Lock()
		defer rl.Unlock()
		if released {
			return
		}
		released = true
		picked.mu.Lock()
		if picked.inFlight > 0 {
			picked.inFlight--
		}
		picked.mu.Unlock()
	}
	return &Lease{Entry: picked, release: rel}, nil
}

func (p *Pool) pickWeighted(live []*scored) *Entry {
	// weight = 1 + idleHours (capped), favours least-recently-used.
	weights := make([]float64, len(live))
	total := 0.0
	now := time.Now()
	for i, s := range live {
		s.e.mu.Lock()
		idle := now.Sub(s.e.lastUsed).Hours()
		s.e.mu.Unlock()
		w := 1.0 + idle // 1 hour idle == +1 weight
		if w > 25 {
			w = 25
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

func (p *Pool) pickRoundRobin(live []*scored) *Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := "default"
	idx := p.rrCursor[key] % len(live)
	p.rrCursor[key] = idx + 1
	return live[idx].e
}

func (p *Pool) pickSequential(live []*scored) *Entry {
	// Lowest usedSeq first; exhausts an account before moving on.
	sort.Slice(live, func(i, j int) bool {
		return live[i].e.usedSeq < live[j].e.usedSeq
	})
	return live[0].e
}

// NoteResult records success/failure to drive breakers.
func (e *Entry) NoteResult(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		e.fails = 0
		e.lastErr = ""
		return
	}
	e.fails++
	e.lastErr = err.Error()
	if e.fails >= 3 {
		// Exponential breaker: 1m, 2m, 4m ... capped 30m.
		backoff := time.Minute << (e.fails - 3)
		if backoff > 30*time.Minute {
			backoff = 30 * time.Minute
		}
		e.breakUntil = time.Now().Add(backoff)
	}
}

// offlineBreak is how long an account whose device is offline stays out of
// rotation.
//
// Offline is a persistent state, not a transient fault: it means nothing is
// connected to that device's tunnel, and it stays that way until someone starts
// the desktop app or the gateway's own tunnel reconnects. The generic breaker
// waits for three consecutive failures and then retries every minute forever,
// so with one offline account every request had a chance of spending a doomed
// attempt on it. Long enough to stop that, short enough to recover on its own.
const offlineBreak = 3 * time.Minute

// NoteOffline takes the account out of rotation because its device has no
// client attached. Capy refuses to create a thread in that state.
func (e *Entry) NoteOffline() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.fails++
	e.lastErr = "device is offline"
	if until := time.Now().Add(offlineBreak); until.After(e.breakUntil) {
		e.breakUntil = until
	}
}

// Disable marks an account out of rotation (terminal until revived).
func (e *Entry) Disable() {
	e.mu.Lock()
	e.disabled = true
	e.mu.Unlock()
}

// Revive clears disable + breaker.
func (e *Entry) Revive() {
	e.mu.Lock()
	e.disabled = false
	e.breakUntil = time.Time{}
	e.fails = 0
	e.mu.Unlock()
}

// SetEnabled toggles pool participation on the underlying account.
func (e *Entry) SetEnabled(on bool) {
	if e.Acc == nil {
		return
	}
	e.Acc.Enabled = on
}
