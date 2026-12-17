package pool

import (
	"context"
	"testing"
	"time"
)

func TestAcquireModelPreferredKeepsBoundAccount(t *testing.T) {
	p, _ := newTestPool(t, 4, time.Second, 2, "u1", "u2")
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		l, err := p.AcquireModelPreferred(ctx, nil, "", "", "u2")
		if err != nil {
			t.Fatalf("acquire #%d: %v", i, err)
		}
		if l.Acc.UID != "u2" {
			t.Fatalf("acquire #%d picked %s, want preferred u2", i, l.Acc.UID)
		}
		l.Release()
	}
}

func TestAcquireModelPreferredFallsBackWhenFull(t *testing.T) {
	p, cfg := newTestPool(t, 1, time.Second, 1, "u1", "u2")
	cfg.Pool.QueueMax = 0
	ctx := context.Background()
	hold, err := p.AcquireModelPreferred(ctx, nil, "", "", "u2")
	if err != nil || hold.Acc.UID != "u2" {
		t.Fatalf("hold: lease=%v err=%v", hold, err)
	}
	defer hold.Release()
	l, err := p.AcquireModelPreferred(ctx, nil, "", "", "u2")
	if err != nil {
		t.Fatalf("fallback acquire: %v", err)
	}
	defer l.Release()
	if l.Acc.UID != "u1" {
		t.Fatalf("fallback picked %s, want u1", l.Acc.UID)
	}
}
