package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// errNoProgress marks an attempt cancelled because the upstream stopped
// producing events/text for first_token_timeout. It is retryable on another
// account.
var errNoProgress = errors.New("no progress")

// stallGuard cancels a derived context when Touch is not called within the
// timeout. It is the watchdog behind first_token_timeout.
type stallGuard struct {
	timeout time.Duration
	cancel  context.CancelFunc
	touch   chan struct{}
	stop    chan struct{}
	fired   atomic.Bool
	once    sync.Once
}

// withStall derives a context that is cancelled when no Touch arrives for
// timeout. A timeout <= 0 disables the watchdog.
func withStall(parent context.Context, timeout time.Duration) (context.Context, *stallGuard) {
	ctx, cancel := context.WithCancel(parent)
	g := &stallGuard{
		timeout: timeout,
		cancel:  cancel,
		touch:   make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
	if timeout <= 0 {
		return ctx, g
	}
	go g.run(parent)
	return ctx, g
}

func (g *stallGuard) run(parent context.Context) {
	timer := time.NewTimer(g.timeout)
	defer timer.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-parent.Done():
			return
		case <-g.touch:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(g.timeout)
		case <-timer.C:
			g.fired.Store(true)
			g.cancel()
			return
		}
	}
}

// Touch records progress and restarts the timeout.
func (g *stallGuard) Touch() {
	if g == nil || g.timeout <= 0 {
		return
	}
	select {
	case g.touch <- struct{}{}:
	default:
	}
}

// Fired reports whether the watchdog cancelled the context.
func (g *stallGuard) Fired() bool { return g != nil && g.fired.Load() }

// Close stops the watchdog and releases the derived context.
func (g *stallGuard) Close() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		close(g.stop)
		g.cancel()
	})
}
