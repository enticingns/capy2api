package server

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	defaultSessionTTL    = 30 * time.Minute
	defaultSessionMax    = 2000
	sessionSweepInterval = 5 * time.Minute
	// autoRetryWindow is how long an identical single-turn request is treated
	// as a retry rather than a new conversation that happens to start with the
	// same prompt. After this window a repeated first turn opens a fresh jam.
	autoRetryWindow = 10 * time.Second
	maxAutoSlots    = 32
)

// chatSession binds a chat key to a Capy jam for stickiness.
type chatSession struct {
	jamID       string
	orgID       string
	uid         string
	lastEventID string // SSE/event cursor already consumed for this jam

	// Conversation lineage metadata. Written before put() and afterwards only
	// through markTurn under sessionStore.mu, so resolveAuto can inspect it
	// safely without racing an in-flight request.
	baseKey      string // auto anchor this slot belongs to ("" for explicit keys)
	model        string // model id bound to this jam
	instrSig     string // directive hash; a changed tool catalog requires a fresh jam
	systemSig    string // system/developer prompt hash (change policy below)
	userCount    int    // number of user messages in the last completed turn
	lastReqSig   string // digest of the last request messages
	lastReplySig string // digest of what the gateway returned as assistant message
	completed    bool   // true after at least one successful turn (distinguishes retry vs new chat)

	// Latest context accounting observed asynchronously from Capy's app API.
	contextUsed   int
	contextBudget int

	// Proactive rotation: set asynchronously when observed context crosses the
	// configured threshold; the next turn consumes it and starts a fresh jam.
	needsRotate  bool
	rotateReason string
}

// autoFingerprint describes the shape of the incoming request for automatic
// conversation matching.
type autoFingerprint struct {
	RequestSig       string
	UserCount        int
	HasAssistant     bool
	LastAssistantSig string
	Model            string
	SystemSig        string
	InstrSig         string
}

// sessionStore binds a chat key to a chatSession with TTL + LRU bounds and
// per-key serialization so two concurrent requests for one conversation cannot
// both post into the same jam.
//
// Automatic conversations can share one base anchor (notably two chats whose
// first user message is identical). Those live in separate slots under
// autoIndex and are matched by lineage: the assistant message the client sends
// back identifies which earlier jam produced it.
type sessionStore struct {
	slotSeq uint64
	ttl     time.Duration
	max     int

	mu        sync.Mutex
	m         map[string]*sessEntry
	autoIndex map[string][]string
	locks     map[string]*keyLock
	hits      uint64
	misses    uint64
	evictions uint64

	persistPath string
	dirty       bool
	saves       uint64
	lastSaveErr string
}

type sessEntry struct {
	sess      *chatSession
	expiresAt time.Time
	lastUsed  time.Time
	// lastTurn is when the last turn actually completed. lastUsed refreshes on
	// every lookup, so idle-gap metrics must use this instead.
	lastTurn time.Time
}

type keyLock struct {
	token chan struct{}
	refs  int
}

func newSessionStore(ttl time.Duration, max int) *sessionStore {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	if max <= 0 {
		max = defaultSessionMax
	}
	return &sessionStore{
		ttl:       ttl,
		max:       max,
		m:         map[string]*sessEntry{},
		autoIndex: map[string][]string{},
		locks:     map[string]*keyLock{},
	}
}

// dropLocked removes one entry and its auto-index reference. Caller holds mu.
func (ss *sessionStore) dropLocked(key string) {
	e, ok := ss.m[key]
	if !ok {
		return
	}
	delete(ss.m, key)
	if e.sess != nil && e.sess.baseKey != "" {
		slots := ss.autoIndex[e.sess.baseKey]
		for i, k := range slots {
			if k == key {
				slots = append(slots[:i], slots[i+1:]...)
				break
			}
		}
		if len(slots) == 0 {
			delete(ss.autoIndex, e.sess.baseKey)
		} else {
			ss.autoIndex[e.sess.baseKey] = slots
		}
	}
	ss.dirty = true
}

func (ss *sessionStore) get(key string) *chatSession {
	if key == "" {
		return nil
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.m[key]
	if !ok {
		ss.misses++
		return nil
	}
	now := time.Now()
	if now.After(e.expiresAt) {
		ss.dropLocked(key)
		ss.misses++
		return nil
	}
	e.lastUsed = now
	// Sliding TTL: an active conversation keeps its warm jam alive as long as
	// turns keep arriving, instead of expiring 30 minutes after creation.
	e.expiresAt = now.Add(ss.ttl)
	ss.hits++
	copy := *e.sess
	return &copy
}

func (ss *sessionStore) put(key string, s *chatSession) {
	if key == "" || s == nil {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := time.Now()
	if _, exists := ss.m[key]; !exists && ss.max > 0 && len(ss.m) >= ss.max {
		ss.evictOldestLocked()
	}
	ss.m[key] = &sessEntry{sess: s, expiresAt: now.Add(ss.ttl), lastUsed: now}
	ss.dirty = true
	if s.baseKey == "" {
		return
	}
	slots := ss.autoIndex[s.baseKey]
	found := false
	for _, k := range slots {
		if k == key {
			found = true
			break
		}
	}
	if !found {
		slots = append(slots, key)
		if len(slots) > maxAutoSlots {
			slots = slots[len(slots)-maxAutoSlots:]
		}
		ss.autoIndex[s.baseKey] = slots
	}
}

// resolveAuto returns the storage key for an automatic (content-anchored)
// conversation. It reuses the slot whose last assistant response the client
// sent back, or an identical single-turn request inside the retry window.
// Otherwise it allocates a fresh slot so a new chat always gets its own jam.
func (ss *sessionStore) resolveAuto(base string, fp autoFingerprint) string {
	if base == "" {
		return ""
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := time.Now()

	slots := append([]string(nil), ss.autoIndex[base]...)
	live := make([]string, 0, len(slots))
	for _, k := range slots {
		e := ss.m[k]
		if e == nil || now.After(e.expiresAt) {
			if e != nil {
				ss.dropLocked(k)
			}
			continue
		}
		live = append(live, k)
	}
	if len(live) == 0 {
		delete(ss.autoIndex, base)
	} else {
		ss.autoIndex[base] = live
	}

	bestKey := ""
	var bestUsed time.Time
	for _, k := range ss.autoIndex[base] {
		e := ss.m[k]
		if e == nil || e.sess == nil {
			continue
		}
		if !autoEntryMatches(e, fp, now) {
			continue
		}
		if bestKey == "" || e.lastUsed.After(bestUsed) {
			bestKey, bestUsed = k, e.lastUsed
		}
	}
	if bestKey != "" {
		return bestKey
	}

	// Concurrent requests can share the same clock tick before either is bound.
	ss.slotSeq++
	return fmt.Sprintf("%s~%x-%x", base, now.UnixNano(), ss.slotSeq)
}

func autoEntryMatches(e *sessEntry, fp autoFingerprint, now time.Time) bool {
	s := e.sess
	if s == nil || s.jamID == "" {
		return false
	}
	if fp.HasAssistant {
		// A continuing conversation (including a tool-result turn) sends back
		// the assistant message the gateway produced. Matching that digest is
		// what separates two threads that share the same opening prompt.
		if s.lastReplySig == "" || fp.LastAssistantSig != s.lastReplySig || fp.UserCount < s.userCount {
			return false
		}
		return fp.Model == "" || s.model == "" || fp.Model == s.model
	}
	// No assistant message yet: this is either the first turn of a new chat or
	// a retry of an identical first turn. Reuse only an identical request that
	// was just seen; otherwise start a new thread.
	if fp.Model != "" && s.model != "" && fp.Model != s.model {
		return false
	}
	if fp.SystemSig != "" && s.systemSig != "" && fp.SystemSig != s.systemSig {
		return false
	}
	if fp.InstrSig != "" && s.instrSig != "" && fp.InstrSig != s.instrSig {
		return false
	}
	return s.userCount == fp.UserCount &&
		s.lastReqSig == fp.RequestSig &&
		now.Sub(e.lastUsed) <= autoRetryWindow
}

// markTurn records the completed turn's lineage so the next request can be
// matched to this slot. It also renews the sliding TTL.
func (ss *sessionStore) markTurn(key string, fp autoFingerprint, replySig, instrSig, systemSig string) {
	if key == "" {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.m[key]
	if !ok || e.sess == nil {
		return
	}
	e.sess.userCount = fp.UserCount
	e.sess.lastReqSig = fp.RequestSig
	e.sess.lastReplySig = replySig
	e.sess.instrSig = instrSig
	e.sess.systemSig = systemSig
	e.sess.completed = true
	now := time.Now()
	e.lastUsed = now
	e.lastTurn = now
	e.expiresAt = now.Add(ss.ttl)
	ss.dirty = true
}

// updateCursor records the consumed event cursor and marks the table dirty so
// the persisted copy stays in sync with warm jams.
func (ss *sessionStore) updateCursor(key, cursor string) {
	if key == "" || cursor == "" {
		return
	}
	ss.mu.Lock()
	if e, ok := ss.m[key]; ok && e.sess != nil && e.sess.lastEventID != cursor {
		e.sess.lastEventID = cursor
		ss.dirty = true
	}
	ss.mu.Unlock()
}

// Apply delayed metrics only to the jam they describe, under one lock.
func (ss *sessionStore) observeJam(key, jam string, used, budget int, rotate bool) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e := ss.m[key]
	if e == nil || e.sess == nil || e.sess.jamID != jam {
		return false
	}
	e.sess.contextUsed = used
	e.sess.contextBudget = budget
	if rotate {
		e.sess.needsRotate = true
		e.sess.rotateReason = "context_threshold"
	}
	ss.dirty = true
	return true
}

// idleGap returns how long since the session's last completed turn (ms).
func (ss *sessionStore) idleGap(key string) int64 {
	if key == "" {
		return 0
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.m[key]
	if !ok {
		return 0
	}
	ref := e.lastTurn
	if ref.IsZero() {
		ref = e.lastUsed
	}
	if ref.IsZero() {
		return 0
	}
	d := time.Since(ref)
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}

// markRotate flags a session to start a fresh jam on the next turn.
func (ss *sessionStore) markRotate(key, reason string) {
	if key == "" {
		return
	}
	ss.mu.Lock()
	if e, ok := ss.m[key]; ok && e.sess != nil {
		e.sess.needsRotate = true
		e.sess.rotateReason = reason
		ss.dirty = true
	}
	ss.mu.Unlock()
}

// consumeRotate returns and clears a pending rotation reason.
func (ss *sessionStore) consumeRotate(key string) string {
	if key == "" {
		return ""
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	e, ok := ss.m[key]
	if !ok || e.sess == nil || !e.sess.needsRotate {
		return ""
	}
	reason := e.sess.rotateReason
	if reason == "" {
		reason = "context_threshold"
	}
	e.sess.needsRotate = false
	e.sess.rotateReason = ""
	ss.dirty = true
	return reason
}

// rebind replaces the bound jam after a rebuild so the session slot follows
// the new thread without racing concurrent reads.
func (ss *sessionStore) rebind(key string, s *chatSession) {
	if key == "" || s == nil {
		return
	}
	ss.mu.Lock()
	e, ok := ss.m[key]
	if !ok {
		ss.mu.Unlock()
		ss.put(key, s)
		return
	}
	e.sess = s
	now := time.Now()
	e.lastUsed = now
	e.expiresAt = now.Add(ss.ttl)
	ss.dirty = true
	ss.mu.Unlock()
}

func (ss *sessionStore) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for k, e := range ss.m {
		if oldestKey == "" || e.lastUsed.Before(oldest) {
			oldestKey, oldest = k, e.lastUsed
		}
	}
	if oldestKey != "" {
		ss.dropLocked(oldestKey)
		ss.evictions++
	}
}

func (ss *sessionStore) sweep(now time.Time) int {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	removed := 0
	for k, e := range ss.m {
		if now.After(e.expiresAt) {
			ss.dropLocked(k)
			removed++
		}
	}
	return removed
}

// RunSweeper periodically drops expired sessions until ctx is cancelled.
func (ss *sessionStore) RunSweeper(ctx context.Context) {
	ticker := time.NewTicker(sessionSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			ss.sweep(now)
		}
	}
}

// lockKey serializes requests sharing a chat key. It returns a release func;
// waiting respects ctx.
func (ss *sessionStore) lockKey(ctx context.Context, key string) (func(), error) {
	if key == "" {
		return func() {}, nil
	}
	ss.mu.Lock()
	l, ok := ss.locks[key]
	if !ok {
		l = &keyLock{token: make(chan struct{}, 1)}
		l.token <- struct{}{}
		ss.locks[key] = l
	}
	l.refs++
	ss.mu.Unlock()

	select {
	case <-l.token:
		return func() { ss.unlockKey(key, l) }, nil
	case <-ctx.Done():
		ss.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(ss.locks, key)
		}
		ss.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (ss *sessionStore) unlockKey(key string, l *keyLock) {
	l.token <- struct{}{}
	ss.mu.Lock()
	l.refs--
	if l.refs == 0 {
		delete(ss.locks, key)
	}
	ss.mu.Unlock()
}

// SessionStats is the sticky-session view for status/metrics.
type SessionStats struct {
	Entries     int     `json:"entries"`
	Max         int     `json:"max"`
	Hits        uint64  `json:"hits"`
	Misses      uint64  `json:"misses"`
	HitRate     float64 `json:"hit_rate"`
	Evictions   uint64  `json:"evictions"`
	ActiveLocks int     `json:"active_locks"`
	Persisted   bool    `json:"persisted"`
	SaveCount   uint64  `json:"save_count,omitempty"`
	LastSaveErr string  `json:"last_save_error,omitempty"`
}

func (ss *sessionStore) Stats() SessionStats {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	out := SessionStats{
		Entries:     len(ss.m),
		Max:         ss.max,
		Hits:        ss.hits,
		Misses:      ss.misses,
		Evictions:   ss.evictions,
		ActiveLocks: len(ss.locks),
		Persisted:   ss.persistPath != "",
		SaveCount:   ss.saves,
		LastSaveErr: ss.lastSaveErr,
	}
	if total := ss.hits + ss.misses; total > 0 {
		out.HitRate = float64(ss.hits) / float64(total)
	}
	return out
}
