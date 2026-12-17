package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const sessionPersistInterval = 5 * time.Second

// persistedChatSession is the JSON wire shape for chatSession. Its fields are
// exported because the live struct keeps them private.
type persistedChatSession struct {
	JamID         string `json:"jam_id"`
	OrgID         string `json:"org_id"`
	UID           string `json:"uid"`
	LastEventID   string `json:"last_event_id,omitempty"`
	BaseKey       string `json:"base_key,omitempty"`
	Model         string `json:"model,omitempty"`
	InstrSig      string `json:"instr_sig,omitempty"`
	SystemSig     string `json:"system_sig,omitempty"`
	UserCount     int    `json:"user_count,omitempty"`
	LastReqSig    string `json:"last_req_sig,omitempty"`
	LastReplySig  string `json:"last_reply_sig,omitempty"`
	Completed     bool   `json:"completed,omitempty"`
	ContextUsed   int    `json:"context_used,omitempty"`
	ContextBudget int    `json:"context_budget,omitempty"`
	NeedsRotate   bool   `json:"needs_rotate,omitempty"`
	RotateReason  string `json:"rotate_reason,omitempty"`
}

// MarshalJSON encodes the private session fields explicitly.
func (s chatSession) MarshalJSON() ([]byte, error) {
	return json.Marshal(persistedChatSession{
		JamID:         s.jamID,
		OrgID:         s.orgID,
		UID:           s.uid,
		LastEventID:   s.lastEventID,
		BaseKey:       s.baseKey,
		Model:         s.model,
		InstrSig:      s.instrSig,
		SystemSig:     s.systemSig,
		UserCount:     s.userCount,
		LastReqSig:    s.lastReqSig,
		LastReplySig:  s.lastReplySig,
		Completed:     s.completed,
		ContextUsed:   s.contextUsed,
		ContextBudget: s.contextBudget,
		NeedsRotate:   s.needsRotate,
		RotateReason:  s.rotateReason,
	})
}

// UnmarshalJSON restores the private session fields from their wire names.
func (s *chatSession) UnmarshalJSON(b []byte) error {
	var p persistedChatSession
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	s.jamID = p.JamID
	s.orgID = p.OrgID
	s.uid = p.UID
	s.lastEventID = p.LastEventID
	s.baseKey = p.BaseKey
	s.model = p.Model
	s.instrSig = p.InstrSig
	s.systemSig = p.SystemSig
	s.userCount = p.UserCount
	s.lastReqSig = p.LastReqSig
	s.lastReplySig = p.LastReplySig
	s.completed = p.Completed
	s.contextUsed = p.ContextUsed
	s.contextBudget = p.ContextBudget
	s.needsRotate = p.NeedsRotate
	s.rotateReason = p.RotateReason
	return nil
}

// persistedSession is one row of <data_dir>/sessions.json.
type persistedSession struct {
	Key       string       `json:"key"`
	Session   *chatSession `json:"session"`
	ExpiresAt time.Time    `json:"expires_at"`
	LastUsed  time.Time    `json:"last_used"`
	LastTurn  time.Time    `json:"last_turn,omitempty"`
}

type persistedTable struct {
	Version int                `json:"version"`
	SavedAt time.Time          `json:"saved_at"`
	Entries []persistedSession `json:"entries"`
}

// SetPersistPath attaches a file path for the session table and loads any
// existing snapshot. A corrupt or missing snapshot is non-fatal: the table
// simply starts empty rather than blocking startup.
func (ss *sessionStore) SetPersistPath(path string) {
	if path == "" {
		return
	}
	ss.mu.Lock()
	ss.persistPath = path
	ss.mu.Unlock()
	if err := ss.LoadFromFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("sessions: load %s: %v", path, err)
	}
}

// LoadFromFile restores unexpired sessions and rebuilds the auto index.
func (ss *sessionStore) LoadFromFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var tbl persistedTable
	if err := json.Unmarshal(b, &tbl); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	now := time.Now()
	ss.mu.Lock()
	defer ss.mu.Unlock()
	for _, row := range tbl.Entries {
		if row.Key == "" || row.Session == nil || row.Session.jamID == "" {
			continue
		}
		if !row.ExpiresAt.IsZero() && now.After(row.ExpiresAt) {
			continue
		}
		exp := row.ExpiresAt
		if exp.IsZero() {
			exp = now.Add(ss.ttl)
		}
		used := row.LastUsed
		if used.IsZero() {
			used = now
		}
		ss.m[row.Key] = &sessEntry{sess: row.Session, expiresAt: exp, lastUsed: used, lastTurn: row.LastTurn}
	}
	// Evict oldest if the snapshot exceeds the configured bound.
	for ss.max > 0 && len(ss.m) > ss.max {
		ss.evictOldestLocked()
	}
	// Rebuild the auto index deterministically from surviving slots.
	ss.autoIndex = map[string][]string{}
	keys := make([]string, 0, len(ss.m))
	for k := range ss.m {
		keys = append(keys, k)
	}
	// Deterministic slot order: oldest used first, key as tiebreaker.
	sort.Slice(keys, func(i, j int) bool {
		a, b := ss.m[keys[i]], ss.m[keys[j]]
		if !a.lastUsed.Equal(b.lastUsed) {
			return a.lastUsed.Before(b.lastUsed)
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		s := ss.m[k].sess
		if s == nil || s.baseKey == "" {
			continue
		}
		slots := ss.autoIndex[s.baseKey]
		slots = append(slots, k)
		if len(slots) > maxAutoSlots {
			slots = slots[len(slots)-maxAutoSlots:]
		}
		ss.autoIndex[s.baseKey] = slots
	}
	ss.dirty = false
	return nil
}

// SaveToFile atomically writes a snapshot of unexpired sessions.
func (ss *sessionStore) SaveToFile(path string) error {
	if path == "" {
		return nil
	}
	now := time.Now()
	ss.mu.Lock()
	tbl := persistedTable{Version: 1, SavedAt: now.UTC()}
	for k, e := range ss.m {
		if e == nil || e.sess == nil || now.After(e.expiresAt) {
			continue
		}
		cp := *e.sess
		tbl.Entries = append(tbl.Entries, persistedSession{
			Key:       k,
			Session:   &cp,
			ExpiresAt: e.expiresAt,
			LastUsed:  e.lastUsed,
			LastTurn:  e.lastTurn,
		})
	}
	ss.dirty = false
	ss.mu.Unlock()

	b, err := json.Marshal(tbl)
	if err != nil {
		ss.setSaveError(err)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		ss.setSaveError(err)
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		ss.setSaveError(err)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		ss.setSaveError(err)
		return err
	}
	ss.mu.Lock()
	ss.saves++
	ss.lastSaveErr = ""
	ss.mu.Unlock()
	return nil
}

func (ss *sessionStore) setSaveError(err error) {
	ss.mu.Lock()
	if err != nil {
		ss.lastSaveErr = err.Error()
		// Keep the table dirty so the next persister tick retries the write.
		ss.dirty = true
	}
	ss.mu.Unlock()
}

// RunPersister periodically flushes dirty session state and saves once more on
// shutdown. It exits when ctx is cancelled.
func (ss *sessionStore) RunPersister(ctx context.Context) {
	ticker := time.NewTicker(sessionPersistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			ss.saveIfDirty()
			return
		case <-ticker.C:
			ss.saveIfDirty()
		}
	}
}

func (ss *sessionStore) saveIfDirty() {
	ss.mu.Lock()
	path := ss.persistPath
	dirty := ss.dirty
	ss.mu.Unlock()
	if path == "" || !dirty {
		return
	}
	if err := ss.SaveToFile(path); err != nil {
		log.Printf("sessions: save %s: %v", path, err)
	}
}
