package pool

import (
	"errors"
	"testing"
	"time"

	"capy2api/internal/store"
)

// An offline device is a persistent condition: nothing is attached to that
// device's tunnel and it stays that way until something connects. The generic
// breaker waits for three consecutive failures, so with two accounts and one
// offline every request had a chance of spending a doomed attempt on it.
func TestNoteOfflineBreaksImmediately(t *testing.T) {
	e := &Entry{Acc: &store.Account{UID: "u1"}}
	if !e.Healthy() {
		t.Fatal("a fresh entry should be healthy")
	}
	e.NoteOffline()
	if e.Healthy() {
		t.Fatal("NoteOffline should take the account out of rotation at once")
	}
	e.mu.Lock()
	until := e.breakUntil
	e.mu.Unlock()
	remaining := time.Until(until)
	if remaining < offlineBreak-time.Minute || remaining > offlineBreak+time.Second {
		t.Errorf("break lasts %s, want about %s", remaining, offlineBreak)
	}
}

// It must recover on its own: the tunnel may reconnect, or someone may start
// the desktop app.
func TestOfflineBreakExpires(t *testing.T) {
	e := &Entry{Acc: &store.Account{UID: "u1"}}
	e.NoteOffline()
	// Wind the break back rather than waiting three minutes.
	e.mu.Lock()
	e.breakUntil = time.Now().Add(-time.Second)
	e.mu.Unlock()
	if !e.Healthy() {
		t.Fatal("the account should be usable again once the break expires")
	}
}

// A generic failure still needs three strikes; only offline is immediate.
func TestGenericFailureStillNeedsThreeStrikes(t *testing.T) {
	e := &Entry{Acc: &store.Account{UID: "u1"}}
	err := errors.New("GET /app/models -> 500")
	e.NoteResult(err)
	e.NoteResult(err)
	if !e.Healthy() {
		t.Fatal("two failures should not trip the breaker")
	}
	e.NoteResult(err)
	if e.Healthy() {
		t.Fatal("three failures should trip the breaker")
	}
}

// NoteOffline must not shorten an existing longer break.
func TestNoteOfflineDoesNotShortenBreak(t *testing.T) {
	e := &Entry{Acc: &store.Account{UID: "u1"}}
	e.mu.Lock()
	e.breakUntil = time.Now().Add(30 * time.Minute)
	e.mu.Unlock()
	e.NoteOffline()
	e.mu.Lock()
	until := e.breakUntil
	e.mu.Unlock()
	if time.Until(until) < 29*time.Minute {
		t.Error("NoteOffline shortened a longer existing break")
	}
}

func TestReviveClearsOfflineBreak(t *testing.T) {
	e := &Entry{Acc: &store.Account{UID: "u1"}}
	e.NoteOffline()
	e.Revive()
	if !e.Healthy() {
		t.Fatal("Revive should clear the offline break")
	}
	e.mu.Lock()
	fails := e.fails
	e.mu.Unlock()
	if fails != 0 {
		t.Errorf("fails = %d after Revive, want 0", fails)
	}
}
