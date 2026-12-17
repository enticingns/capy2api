package server

import (
	"strings"
	"testing"
	"time"
)

func TestAutoSessionReusesWarmThread(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "first question")})
	fp1 := footprintFor([]chatMessage{msg("system", "SYS"), msg("user", "first question")})
	key1 := ss.resolveAuto(anchor, fp1)
	if key1 == "" {
		t.Fatal("resolveAuto returned empty key")
	}
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: fp1.UserCount, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("answer one", nil), "instr", "sys")

	turn2 := []chatMessage{
		msg("system", "SYS"),
		msg("user", "first question"),
		msg("assistant", "answer one"),
		msg("user", "second question"),
	}
	fp2 := footprintFor(turn2)
	if !fp2.HasAssistant {
		t.Fatal("turn 2 should carry the assistant reply")
	}
	if key2 := ss.resolveAuto(anchor, fp2); key2 != key1 {
		t.Fatalf("warm continuation resolved to %q, want %q", key2, key1)
	}
}

// Two separate chats can open with the same first user message. Once the old
// chat has two or more user turns, a fresh single-message request is a new chat
// and must get a new jam rather than joining the old thread.
func TestNewChatSameOpeningGetsNewThread(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "继续")})
	turn1 := []chatMessage{msg("user", "继续")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	ss.put(key1, &chatSession{jamID: "jam-old", baseKey: anchor, userCount: 2, lastReqSig: "different", lastReplySig: "old-reply"})

	fresh := []chatMessage{msg("user", "继续")}
	if keyNew := ss.resolveAuto(anchor, footprintFor(fresh)); keyNew == key1 {
		t.Fatalf("new single-turn chat reused old multi-turn slot %q", keyNew)
	}
}

// After turn one, a new chat with the same opening prompt returns a different
// assistant message. Lineage matching must route turn two to a fresh slot
// instead of mixing both conversations in the old jam.
func TestLineageMismatchOpensNewSlot(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "hi")})
	turn1 := []chatMessage{msg("user", "hi")}
	fp1 := footprintFor(turn1)
	key1 := ss.resolveAuto(anchor, fp1)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp1.RequestSig})
	ss.markTurn(key1, fp1, replyDigest("hello A", nil), "instr", "sys")

	turn2 := []chatMessage{
		msg("user", "hi"),
		msg("assistant", "hello B"),
		msg("user", "new chat next line"),
	}
	if key2 := ss.resolveAuto(anchor, footprintFor(turn2)); key2 == key1 {
		t.Fatalf("different assistant reply reused slot %q", key2)
	}
}

func TestIdenticalFirstTurnIsRetryOnlyInsideWindow(t *testing.T) {
	ss := newSessionStore(30*time.Minute, 100)
	anchor := promptKey([]chatMessage{msg("user", "hello")})
	fp := footprintFor([]chatMessage{msg("user", "hello")})
	key1 := ss.resolveAuto(anchor, fp)
	ss.put(key1, &chatSession{jamID: "jam-a", baseKey: anchor, userCount: 1, lastReqSig: fp.RequestSig})
	ss.markTurn(key1, fp, replyDigest("hi", nil), "instr", "sys")

	if key2 := ss.resolveAuto(anchor, fp); key2 != key1 {
		t.Fatalf("immediate retry opened %q, want %q", key2, key1)
	}
	// Age the entry beyond the retry window.
	ss.mu.Lock()
	ss.m[key1].lastUsed = time.Now().Add(-autoRetryWindow - time.Second)
	ss.mu.Unlock()
	if key3 := ss.resolveAuto(anchor, fp); key3 == key1 {
		t.Fatalf("stale identical first turn reused slot %q instead of starting a new chat", key3)
	}
}

func TestTranscriptPreservesSystemPromptUnderLimit(t *testing.T) {
	msgs := []chatMessage{
		msg("system", "KEEP_SYSTEM_INSTRUCTIONS"),
		msg("user", strings.Repeat("old filler ", 200)),
		msg("assistant", strings.Repeat("old answer ", 100)),
		msg("user", "THE LAST QUESTION"),
	}
	got := transcriptForLimit(msgs, "DIRECTIVE", 500)
	if !strings.Contains(got, "KEEP_SYSTEM_INSTRUCTIONS") {
		t.Fatalf("system prompt was truncated: %q", got)
	}
	if !strings.Contains(got, "DIRECTIVE") {
		t.Fatalf("directive was truncated: %q", got)
	}
	if !strings.Contains(got, "THE LAST QUESTION") {
		t.Fatalf("newest question was truncated: %q", got)
	}
	if strings.Contains(got, "old filler old filler old filler old filler") {
		t.Fatalf("old history was not trimmed: %q", got)
	}
	if len(got) > 500+32 {
		t.Fatalf("transcript length %d exceeds limit budget", len(got))
	}
}

func TestThreadTitle(t *testing.T) {
	long := strings.Repeat("这是一个很长的标题", 10)
	got := threadTitle([]chatMessage{msg("system", "SYS"), msg("user", "  hello\n world  ")})
	if got != "hello world" {
		t.Fatalf("threadTitle = %q", got)
	}
	got = threadTitle([]chatMessage{msg("user", long)})
	if len([]rune(got)) > 61 {
		t.Fatalf("threadTitle too long: %d runes", len([]rune(got)))
	}
	if threadTitle(nil) != "Agent chat" {
		t.Fatalf("empty title fallback = %q", threadTitle(nil))
	}
}
