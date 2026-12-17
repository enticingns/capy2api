package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"capy2api/internal/realtime"
	"capy2api/internal/store"
)

// earlyStream serializes two delta streams carrying the same answer: Capy's
// realtime WebSocket (message_user tool-argument deltas) and the public SSE
// stream (assistant frames normalized to deltas). Chunks can arrive in any
// order and with different boundaries.
//
// Each source accumulates its own prefix of the answer. Whenever either
// source's accumulated text extends past clientText (what has actually been
// forwarded), only the unseen suffix is emitted. This lets one source lead,
// the other catch up, and overlapping chunks collapse without duplicates or
// gaps.
type earlyStream struct {
	mu         sync.Mutex
	emit       func(string) error
	reasoning  func(string) error
	rtText     string
	pubText    string
	clientText string
	rtStop     bool
	pubStop    bool
	closed     bool
	err        error
}

func newEarlyStream(emit func(string) error, reasoning func(string) error) *earlyStream {
	return &earlyStream{emit: emit, reasoning: reasoning}
}

func (e *earlyStream) writeLocked(text string) {
	if text == "" || e.err != nil {
		return
	}
	if err := e.emit(text); err != nil {
		e.err = err
		return
	}
	e.clientText += text
}

func (e *earlyStream) appendLocked(source, chunk string) {
	if chunk == "" || e.closed || e.err != nil {
		return
	}
	var candidate string
	if source == "rt" {
		if e.rtStop {
			return
		}
		e.rtText += chunk
		candidate = e.rtText
	} else {
		if e.pubStop {
			return
		}
		e.pubText += chunk
		candidate = e.pubText
	}
	switch {
	case strings.HasPrefix(candidate, e.clientText):
		e.writeLocked(candidate[len(e.clientText):])
	case strings.HasPrefix(e.clientText, candidate):
		// This source is behind what was already delivered; wait for more.
	default:
		if source == "rt" {
			e.rtStop = true
		} else {
			e.pubStop = true
		}
		log.Printf("chat: %s stream diverged from delivered text (%d vs %d bytes); ignoring that source",
			source, len(candidate), len(e.clientText))
	}
}

func (e *earlyStream) emitRealtime(chunk string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.appendLocked("rt", chunk)
}

// emitReasoning forwards thinking tokens from the realtime stream. Only the
// realtime socket exposes them; the public SSE API does not.
func (e *earlyStream) emitReasoning(text string) {
	if text == "" || e.reasoning == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.err != nil || e.clientText != "" {
		return
	}
	if err := e.reasoning(text); err != nil {
		e.err = err
	}
}

// emitAuthoritative feeds text from the public SSE/polling path.
func (e *earlyStream) emitAuthoritative(text string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.appendLocked("pub", text)
	return e.err
}

func (e *earlyStream) finish() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
}

func (e *earlyStream) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// RealtimeBytes reports how much text the realtime socket contributed.
func (e *earlyStream) RealtimeBytes() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.rtText)
}

// feedRealtimeDelta forwards one realtime delta into the early stream and
// records first-output timing. Shared by the persistent hub and the legacy
// per-request socket path.
func feedRealtimeDelta(ctx context.Context, early *earlyStream, tracker *realtime.FinalTextTracker, d realtime.Delta) error {
	reasoning := d.Type == "llm-event" && d.Event.Type == "reasoning-delta" && d.Event.Text != ""
	chunk := tracker.Apply(d)
	if reasoning || chunk != "" {
		if tr := traceFrom(ctx); tr != nil {
			tr.markFirstFrame()
		}
	}
	if reasoning {
		early.emitReasoning(d.Event.Text)
		if e := early.Err(); e != nil {
			return e
		}
	}
	if chunk != "" {
		early.emitRealtime(chunk)
		if e := early.Err(); e != nil {
			return e
		}
	}
	return nil
}

// runRealtimeEarly attaches to Capy's realtime gateway in the background and
// forwards message_user answer deltas. With persistent mode it reuses the
// account's shared WebSocket hub; otherwise it dials one socket per request.
func (s *Server) runRealtimeEarly(ctx context.Context, acc *store.Account, jwt string, jamCh <-chan string, early *earlyStream) {
	if s.realtimePersistent() && acc != nil {
		hub := s.realtimeHub(acc)
		if hub == nil {
			return
		}
		var jamID string
		select {
		case jamID = <-jamCh:
		case <-ctx.Done():
			return
		}
		subCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		sub, err := hub.Subscribe(subCtx, jamID)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("chat: realtime hub subscribe jam=%s: %v", jamID, err)
			}
			return
		}
		defer sub.Cancel()
		tracker := realtime.NewFinalTextTracker()
		for {
			select {
			case d := <-sub.Deltas():
				if err := feedRealtimeDelta(ctx, early, tracker, d); err != nil {
					return
				}
			case <-sub.Lost():
				if ctx.Err() == nil {
					log.Printf("chat: realtime hub subscription lost jam=%s", jamID)
				}
				return
			case <-ctx.Done():
				return
			}
		}
	}

	conn, err := realtime.Dial(ctx, s.cfg.Realtime.URL, jwt)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("chat: realtime unavailable (%v); using public SSE only", err)
		}
		return
	}
	defer conn.Close()

	var jamID string
	select {
	case jamID = <-jamCh:
	case <-ctx.Done():
		return
	}
	subCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	err = conn.SubscribeJamAndWait(subCtx, jamID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("chat: realtime subscribe jam=%s: %v", jamID, err)
		}
		return
	}
	tracker := realtime.NewFinalTextTracker()
	err = conn.Watch(ctx, jamID, func(d realtime.Delta) error {
		return feedRealtimeDelta(ctx, early, tracker, d)
	})
	if err != nil && ctx.Err() == nil {
		log.Printf("chat: realtime watch jam=%s: %v", jamID, err)
	}
}
