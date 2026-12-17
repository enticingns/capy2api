package server

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSessionPersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	src := newSessionStore(time.Hour, 10)
	src.put("k1", &chatSession{
		jamID:        "jam_1",
		orgID:        "org_1",
		uid:          "u1",
		baseKey:      "base",
		model:        "m1",
		instrSig:     "i",
		systemSig:    "s",
		userCount:    2,
		lastReqSig:   "r",
		lastReplySig: "a",
		completed:    true,
	})
	src.updateCursor("k1", "cursor_9")
	if err := src.SaveToFile(path); err != nil {
		t.Fatalf("save: %v", err)
	}

	dst := newSessionStore(time.Hour, 10)
	if err := dst.LoadFromFile(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	got := dst.get("k1")
	if got == nil {
		t.Fatal("session missing after load")
	}
	if got.jamID != "jam_1" || got.lastEventID != "cursor_9" || got.model != "m1" || !got.completed {
		t.Fatalf("restored session = %+v", got)
	}
	if len(dst.autoIndex["base"]) != 1 || dst.autoIndex["base"][0] != "k1" {
		t.Fatalf("autoIndex = %+v", dst.autoIndex)
	}
}

func TestSessionPersistDropsExpired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	src := newSessionStore(10*time.Millisecond, 10)
	src.put("k1", &chatSession{jamID: "jam_1", uid: "u1"})
	if err := src.SaveToFile(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	dst := newSessionStore(10*time.Millisecond, 10)
	if err := dst.LoadFromFile(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := dst.get("k1"); got != nil {
		t.Fatalf("expired session restored: %+v", got)
	}
}

func TestSessionRebindThenMarkTurn(t *testing.T) {
	ss := newSessionStore(time.Hour, 10)
	sess := &chatSession{jamID: "jam_new", uid: "u1", baseKey: "b", model: "m"}
	ss.rebind("k", sess)
	ss.updateCursor("k", "c1")
	if err := ss.SaveToFile(filepath.Join(t.TempDir(), "s.json")); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := ss.get("k"); got == nil || got.lastEventID != "c1" {
		t.Fatalf("rebind/updateCursor lost session: %+v", got)
	}
	ss.markTurn("k", autoFingerprint{UserCount: 1, RequestSig: "r"}, "reply", "i", "s")
	got := ss.get("k")
	if got == nil || !got.completed {
		t.Fatalf("markTurn did not update bound session: %+v", got)
	}
}
