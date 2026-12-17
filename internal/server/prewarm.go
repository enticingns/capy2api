package server

import (
	"context"

	"log"
	"time"

	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

const prewarmJamTTL = 15 * time.Minute

// prewarmJam is a blank Capy jam whose automatic turn has finished, ready to
// accept a real prompt without paying CreateJam's cold-start cost.
type prewarmJam struct {
	ID        string
	Cursor    string
	CreatedAt time.Time
}

func prewarmKey(acc *store.Account, org, model string) string {
	return acc.UID + "|" + org + "|" + model
}

// takePrewarm pops a ready jam for this account/model, discarding stale ones.
func (s *Server) takePrewarm(acc *store.Account, org, model string) *prewarmJam {
	if s.cfg.Upstream.PrewarmJams <= 0 {
		return nil
	}
	key := prewarmKey(acc, org, model)
	s.pwMu.Lock()
	defer s.pwMu.Unlock()
	list := s.pwJams[key]
	for len(list) > 0 {
		entry := list[0]
		list = list[1:]
		if time.Since(entry.CreatedAt) <= prewarmJamTTL {
			s.pwJams[key] = list
			return &entry
		}
	}
	s.pwJams[key] = list
	return nil
}

// ensurePrewarm keeps up to PrewarmJams ready jams for the key. Creation runs
// asynchronously so the request path never waits for it.
func (s *Server) ensurePrewarm(acc *store.Account, jwt, org, model string) {
	if only := s.cfg.Upstream.PrewarmModel; only != "" && model != only {
		return
	}
	max := s.cfg.Upstream.PrewarmJams
	if max <= 0 || acc == nil || jwt == "" || org == "" || model == "" {
		return
	}
	key := prewarmKey(acc, org, model)
	s.pwMu.Lock()
	have := 0
	now := time.Now()
	for _, entry := range s.pwJams[key] {
		if now.Sub(entry.CreatedAt) <= prewarmJamTTL {
			have++
		}
	}
	if have+s.pwPendingLocked(key) >= max || s.pwCreating[key] {
		s.pwMu.Unlock()
		return
	}
	// One creator per key at a time; it re-checks on completion.
	s.pwCreating[key] = true
	s.pwMu.Unlock()
	go s.createPrewarm(acc, jwt, org, model, key)
}

// pwPendingLocked counts keys with an in-flight creator. Since max is small we
// only allow one creator per key (pwCreating), so pending is 1 when creating.
func (s *Server) pwPendingLocked(key string) int {
	if s.pwCreating[key] {
		return 1
	}
	return 0
}

func (s *Server) createPrewarm(acc *store.Account, jwt, org, model, key string) {
	started := time.Now()
	defer func() {
		s.pwMu.Lock()
		delete(s.pwCreating, key)
		s.pwMu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 42*time.Second)
	defer cancel()

	jam, err := s.client.CreateJam(ctx, jwt, org, acc.DeviceID, "", model, "capy2api prewarm")
	if err != nil {
		log.Printf("prewarm: create jam failed key=%s: %v", key, err)
		return
	}
	// The empty first message triggers one automatic assistant turn. Wait until
	// the jam is idle (and at least the observed warm-up window has passed)
	// before exposing it to real traffic.
	ready := false
	finalCursor := ""
	deadline := started.Add(38 * time.Second)
	for time.Now().Before(deadline) {
		if time.Since(started) < 1500*time.Millisecond {
			if !sleepCtx(ctx, 300*time.Millisecond) {
				return
			}
			continue
		}
		st, err := s.client.GetJam(ctx, jwt, org, jam.ID)
		if err == nil && st != nil {
			if st.Status == "failed" {
				log.Printf("prewarm: jam %s failed during warm-up", jam.ID)
				return
			}
			if (st.Status == "idle" || st.RunStatus == "idle") && st.RunStatus != "running" {
				// Idle alone is not enough: the jam can report idle before
				// Capy starts the automatic assistant turn. Only expose it
				// after that final assistant message exists, otherwise the
				// first real request consumes the greeting as its answer.
				cursor, done := s.prewarmReadyCursor(ctx, jwt, org, jam.ID)
				if done {
					ready = true
					finalCursor = cursor
					break
				}
			}
		}
		if !sleepCtx(ctx, 1100*time.Millisecond) {
			return
		}
	}
	if !ready {
		log.Printf("prewarm: jam %s not idle in time; discarding", jam.ID)
		return
	}
	cursor := finalCursor
	entry := prewarmJam{ID: jam.ID, Cursor: cursor, CreatedAt: time.Now()}
	s.pwMu.Lock()
	if s.cfg.Upstream.PrewarmJams <= 0 {
		s.pwMu.Unlock()
		return
	}
	list := s.pwJams[key]
	kept := list[:0]
	for _, e := range list {
		if time.Since(e.CreatedAt) <= prewarmJamTTL {
			kept = append(kept, e)
		}
	}
	if len(kept) < s.cfg.Upstream.PrewarmJams {
		kept = append(kept, entry)
	}
	s.pwJams[key] = kept
	s.pwMu.Unlock()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// prewarmReadyCursor reports whether the blank jam's automatic assistant turn
// has reached a final message, and returns the latest event id to seed the
// real request's cursor after that turn.
func (s *Server) prewarmReadyCursor(ctx context.Context, jwt, org, jamID string) (string, bool) {
	events, err := s.client.ListEvents(ctx, jwt, org, jamID, 20)
	if err != nil || len(events) == 0 {
		return "", false
	}
	latest := ""
	final := false
	for _, ev := range events {
		if ev.ID > latest {
			latest = ev.ID
		}
		if ev.Kind == "error" {
			return "", false
		}
		if ev.Kind == "assistant" {
			final = upstream.IsFinalMessage(ev.Payload)
		}
	}
	return latest, final && latest != ""
}

// prewarmReadyCount reports how many ready jams are cached across keys.
func (s *Server) prewarmReadyCount() int {
	s.pwMu.Lock()
	defer s.pwMu.Unlock()
	n := 0
	for _, list := range s.pwJams {
		n += len(list)
	}
	return n
}
