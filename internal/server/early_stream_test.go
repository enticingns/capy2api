package server

import "testing"

func TestEarlyStreamInterleavedDeltas(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	e.emitRealtime("阳光")
	e.emitRealtime("里")
	if err := e.emitAuthoritative("阳"); err != nil {
		t.Fatal(err)
	}
	if err := e.emitAuthoritative("光里并"); err != nil {
		t.Fatal(err)
	}
	if err := e.emitAuthoritative("带来温暖"); err != nil {
		t.Fatal(err)
	}
	if got != "阳光里并带来温暖" {
		t.Fatalf("got %q", got)
	}
}

func TestEarlyStreamPublicFirstThenRealtime(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("你")
	_ = e.emitAuthoritative("好")
	e.emitRealtime("你好")
	e.emitRealtime("世界")
	if got != "你好世界" {
		t.Fatalf("got %q", got)
	}
}

func TestEarlyStreamSuppressesLateRealtimeAfterPublic(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("O")
	_ = e.emitAuthoritative("K")
	e.emitRealtime("OK")
	if got != "OK" {
		t.Fatalf("late realtime duplicated output: %q", got)
	}
}

func TestEarlyStreamPassThroughWithoutRealtime(t *testing.T) {
	var got string
	e := newEarlyStream(func(s string) error { got += s; return nil }, nil)
	_ = e.emitAuthoritative("你")
	_ = e.emitAuthoritative("好")
	if got != "你好" {
		t.Fatalf("got %q", got)
	}
	e.finish()
	e.emitRealtime("late")
	if got != "你好" {
		t.Fatalf("late realtime chunk leaked after finish: %q", got)
	}
}

func TestEarlyStreamReasoningBeforeAnswer(t *testing.T) {
	var got, reason string
	e := newEarlyStream(func(s string) error { got += s; return nil }, func(s string) error { reason += s; return nil })
	e.emitReasoning("think ")
	e.emitReasoning("more")
	if reason != "think more" {
		t.Fatalf("reasoning=%q", reason)
	}
	e.emitRealtime("answer")
	e.emitReasoning(" late")
	if reason != "think more" {
		t.Fatalf("late reasoning leaked after answer: %q", reason)
	}
	if got != "answer" {
		t.Fatalf("got %q", got)
	}
}
