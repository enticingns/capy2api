package pool

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/store"
)

func newTestPool(t *testing.T, queueMax int, timeout time.Duration, maxInFlight int, uids ...string) (*Pool, *config.Config) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Pool.MaxInFlight = maxInFlight
	cfg.Pool.QueueMax = queueMax
	cfg.Pool.QueueTimeout = config.Duration(timeout)
	cfg.Pool.Strategy = "round_robin"
	cfg.Pool.Adaptive = false
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(uids) == 0 {
		uids = []string{"u1"}
	}
	for _, uid := range uids {
		if err := st.Save(&store.Account{
			UID: uid, Enabled: true, DeviceID: "device_" + uid,
			OrgIDs: []string{"org1"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	p := New(cfg)
	if err := p.Sync(st); err != nil {
		t.Fatal(err)
	}
	return p, cfg
}

func waitDepth(t *testing.T, p *Pool, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if got := p.Stats().QueueDepth; got == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("queue depth = %d, want %d", p.Stats().QueueDepth, want)
}

func TestQueueWaitsForRelease(t *testing.T) {
	p, _ := newTestPool(t, 4, 2*time.Second, 1, "u1")
	ctx := context.Background()
	first, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		lease *Lease
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		l, err := p.Acquire(ctx, nil, "")
		ch <- result{l, err}
	}()
	waitDepth(t, p, 1)

	// A second contender must queue rather than fail at once.
	select {
	case r := <-ch:
		t.Fatalf("waiter returned before release: lease=%v err=%v", r.lease != nil, r.err)
	case <-time.After(40 * time.Millisecond):
	}

	first.Release()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("waiter failed after release: %v", r.err)
		}
		r.lease.Release()
	case <-time.After(time.Second):
		t.Fatal("waiter was not woken by Release")
	}
	st := p.Stats()
	if st.QueueEnqueued != 1 || st.QueueWakeups == 0 || st.QueueWaitCount != 1 {
		t.Fatalf("unexpected queue stats: %+v", st)
	}
}

func TestQueueFullRejectsImmediately(t *testing.T) {
	p, _ := newTestPool(t, 1, time.Second, 1, "u1")
	ctx := context.Background()
	hold, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()

	done := make(chan error, 1)
	go func() {
		l, err := p.Acquire(ctx, nil, "")
		if l != nil {
			l.Release()
		}
		done <- err
	}()
	waitDepth(t, p, 1)

	if _, err := p.Acquire(ctx, nil, ""); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("third acquire err = %v, want ErrQueueFull", err)
	}
	if got := p.Stats().QueueFull; got != 1 {
		t.Fatalf("QueueFull = %d, want 1", got)
	}
	cancelDone(t, p, hold, done)
}

func cancelDone(t *testing.T, p *Pool, hold *Lease, done chan error) {
	t.Helper()
	hold.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("queued acquire failed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued waiter never returned")
	}
}

func TestQueueTimeout(t *testing.T) {
	p, _ := newTestPool(t, 4, 40*time.Millisecond, 1, "u1")
	ctx := context.Background()
	hold, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()

	start := time.Now()
	if _, err := p.Acquire(ctx, nil, ""); !errors.Is(err, ErrQueueTimeout) {
		t.Fatalf("err = %v, want ErrQueueTimeout", err)
	}
	if d := time.Since(start); d < 25*time.Millisecond {
		t.Fatalf("returned after %s, want >= queue timeout", d)
	}
	if got := p.Stats().QueueTimeouts; got != 1 {
		t.Fatalf("QueueTimeouts = %d, want 1", got)
	}
	if got := p.Stats().QueueDepth; got != 0 {
		t.Fatalf("queue depth = %d after timeout, want 0", got)
	}
}

func TestQueueCancelRemovesWaiter(t *testing.T) {
	p, _ := newTestPool(t, 4, 5*time.Second, 1, "u1")
	hold, err := p.Acquire(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Acquire(ctx, nil, "")
		done <- err
	}()
	waitDepth(t, p, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	waitDepth(t, p, 0)
}

func TestQueueFairnessFIFO(t *testing.T) {
	p, _ := newTestPool(t, 4, 2*time.Second, 1, "u1")
	ctx := context.Background()
	hold, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	order := make(chan int, 2)
	release := make(chan int, 2)
	run := func(id int) {
		l, err := p.Acquire(ctx, nil, "")
		if err != nil {
			t.Errorf("waiter %d: %v", id, err)
			return
		}
		order <- id
		<-release
		l.Release()
	}
	go run(1)
	waitDepth(t, p, 1)
	go run(2)
	waitDepth(t, p, 2)

	hold.Release()
	select {
	case id := <-order:
		if id != 1 {
			t.Fatalf("first served = %d, want 1 (FIFO)", id)
		}
	case <-time.After(time.Second):
		t.Fatal("first waiter not served")
	}
	// Before waiter 1 releases, waiter 2 must still be waiting.
	select {
	case id := <-order:
		t.Fatalf("waiter %d served while waiter 1 still held the lease", id)
	case <-time.After(30 * time.Millisecond):
	}
	release <- 1
	select {
	case id := <-order:
		if id != 2 {
			t.Fatalf("second served = %d, want 2", id)
		}
	case <-time.After(time.Second):
		t.Fatal("second waiter not served")
	}
	release <- 2
}

func TestQueueDisabledFailsFast(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 1, "u1")
	hold, err := p.Acquire(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	if _, err := p.Acquire(context.Background(), nil, ""); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("err = %v, want ErrNoAccount", err)
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		err  error
		want FailureKind
	}{
		{errors.New(`POST /orgs/org_x/jams -> 400: {"message":"This device is offline"}`), FailureOffline},
		{errors.New("GET /app/models -> 429: too many requests (retry-after: 7)"), FailureRateLimit},
		{errors.New("POST /app/me -> 401: capy/Unauthorized"), FailureAuth},
		{errors.New("GET /app/models -> 403: forbidden"), FailureAuth},
		{errors.New("GET /app/models -> 500: internal"), FailureTransient},
		{errors.New("POST /orgs/org_x/jams -> 400: bad request"), FailureClient},
		{errors.New("GET /app/models -> 404: model not found"), FailureClient},
		{errors.New("POST /v1/chat/completions -> 413: request too large"), FailureClient},
		{errors.New("POST /v1/chat/completions -> 422: unprocessable entity"), FailureClient},
		{context.Canceled, FailureClient},
		{nil, FailureTransient},
	}
	for _, c := range cases {
		if got := ClassifyError(c.err); got != c.want {
			t.Errorf("ClassifyError(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type neutralTestError struct{}

func (neutralTestError) Error() string        { return "invalid tool call: bad arguments" }
func (neutralTestError) AccountNeutral() bool { return true }

func TestClientErrorsDoNotPenalizeAccount(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	p.cfg.Pool.Adaptive = true
	e := p.Get("u1")
	e.mu.Lock()
	e.maxLimit = 2
	e.mu.Unlock()

	ctx := context.Background()
	errs := []error{
		errors.New("POST /v1/chat/completions -> 400: unsupported content type"),
		errors.New("POST /v1/chat/completions -> 422: schema validation failed"),
		context.Canceled,
		neutralTestError{},
	}
	for i, err := range errs {
		l, aerr := p.Acquire(ctx, nil, "")
		if aerr != nil {
			t.Fatalf("acquire #%d: %v", i, aerr)
		}
		l.NoteResult(err)
		l.Release()
		if !e.Healthy() {
			t.Fatalf("client error #%d (%v) marked account unhealthy", i, err)
		}
		if got := e.Fails(); got != 0 {
			t.Fatalf("fails after client error #%d = %d, want 0", i, got)
		}
		if got := e.EffectiveLimit(); got != 2 {
			t.Fatalf("effective limit after client error #%d = %d, want 2", i, got)
		}
	}
	if st := e.Stats(); st.Samples != 0 || st.TTFTSamples != 0 {
		t.Fatalf("client errors entered latency window: %+v", st)
	}
}

func TestAccountTTFTStatsAndSpeedWeighting(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "fast", "slow")
	for i := 0; i < 5; i++ {
		p.Get("fast").observe(10*time.Second, 1500*time.Millisecond, true)
		p.Get("slow").observe(10*time.Second, 6000*time.Millisecond, true)
	}
	fast, slow := p.Get("fast"), p.Get("slow")
	fs := fast.Stats()
	if fs.TTFTSamples != 5 || fs.TTFTP50Ms != 1500 || fs.TTFTP95Ms != 1500 {
		t.Fatalf("fast TTFT stats = %+v, want p50=1500 p95=1500 samples=5", fs)
	}
	_, fastSpeed := fast.qualityLocked()
	_, slowSpeed := slow.qualityLocked()
	if fastSpeed <= slowSpeed {
		t.Fatalf("speed weight: fast=%f slow=%f; want fast > slow", fastSpeed, slowSpeed)
	}

	// A lease's first-token lag flows into the owning account's stats.
	p2, _ := newTestPool(t, 0, time.Second, 2, "u1")
	l, err := p2.Acquire(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	l.NoteFirstToken(1234 * time.Millisecond)
	l.NoteResult(nil)
	l.Release()
	st := p2.Get("u1").Stats()
	if st.TTFTSamples != 1 || st.TTFTP50Ms != 1234 {
		t.Fatalf("lease TTFT not recorded: %+v", st)
	}
}

func TestAuthFailureDisablesAndRevive(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	ctx := context.Background()
	l, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	l.NoteResult(errors.New("POST /app/me -> 401: capy/Unauthorized"))
	l.Release()

	e := p.Get("u1")
	if e.Healthy() || !e.AuthInvalid() {
		t.Fatalf("after 401: healthy=%v authInvalid=%v, want false/true", e.Healthy(), e.AuthInvalid())
	}
	if _, err := p.Acquire(ctx, nil, ""); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("acquire after auth failure = %v, want ErrNoAccount", err)
	}
	e.Revive()
	if !e.Healthy() || e.AuthInvalid() {
		t.Fatalf("after Revive: healthy=%v authInvalid=%v, want true/false", e.Healthy(), e.AuthInvalid())
	}
	l2, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatalf("acquire after Revive: %v", err)
	}
	l2.Release()
}

func TestRateLimitCooldownAndAIMD(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	p.cfg.Pool.Adaptive = true
	e := p.Get("u1")
	e.mu.Lock()
	e.maxLimit = 2
	e.mu.Unlock()
	ctx := context.Background()

	l, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	l.NoteResult(errors.New("GET /app/models -> 429: too many requests retry-after: 120"))
	l.Release()

	if e.Healthy() {
		t.Fatal("429 should put the account into cooldown")
	}
	e.mu.Lock()
	remain := time.Until(e.breakUntil)
	e.mu.Unlock()
	if remain < 110*time.Second || remain > 125*time.Second {
		t.Fatalf("429 cooldown = %s, want ~120s from Retry-After", remain)
	}
	if got := e.EffectiveLimit(); got != 1 {
		t.Fatalf("effective limit after 429 = %d, want 1 (halved from 2)", got)
	}

	// Revive clears the cooldown but not the AIMD limit; four consecutive
	// successes should restore +1 up to the configured cap.
	e.Revive()
	for i := 0; i < adaptiveRaiseAfter; i++ {
		l, err := p.Acquire(ctx, nil, "")
		if err != nil {
			t.Fatalf("acquire #%d: %v", i, err)
		}
		l.NoteResult(nil)
		l.Release()
	}
	if got := e.EffectiveLimit(); got != 2 {
		t.Fatalf("effective limit after %d successes = %d, want 2", adaptiveRaiseAfter, got)
	}
}

func TestTransientFailureHalvesThenBreaks(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	p.cfg.Pool.Adaptive = true
	e := p.Get("u1")
	e.mu.Lock()
	e.maxLimit = 2
	e.mu.Unlock()
	ctx := context.Background()
	errUp := errors.New("GET /app/models -> 500: internal")
	for i := 1; i <= 3; i++ {
		l, aerr := p.Acquire(ctx, nil, "")
		if aerr != nil {
			t.Fatalf("acquire #%d: %v", i, aerr)
		}
		l.NoteResult(errUp)
		l.Release()
		if i < 3 && !e.Healthy() {
			t.Fatalf("healthy=false after only %d transient failures", i)
		}
	}
	if e.Healthy() {
		t.Fatal("three transient failures should trip the breaker")
	}
	if got := e.EffectiveLimit(); got != 1 {
		t.Fatalf("effective limit after failures = %d, want 1", got)
	}
}

func TestDeviceOnlineEventBreaksAndRevives(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	ctx := context.Background()
	e := p.Get("u1")

	p.SetDeviceOnline("u1", false)
	if e.Healthy() {
		t.Fatal("offline tunnel should make the account unhealthy")
	}
	if _, err := p.Acquire(ctx, nil, ""); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("acquire while offline = %v, want ErrNoAccount", err)
	}

	p.SetDeviceOnline("u1", true)
	l, err := p.Acquire(ctx, nil, "")
	if err != nil {
		t.Fatalf("acquire after reconnect: %v", err)
	}
	// Upstream says offline (tunnel state may lag); the break should clear as
	// soon as the live tunnel reports online again.
	p.SetDeviceOnline("u1", false)
	l.NoteResult(errors.New("This device is offline"))
	l.Release()
	if e.Healthy() {
		t.Fatal("offline result should break the account")
	}
	p.SetDeviceOnline("u1", true)
	if !e.Healthy() {
		t.Fatal("tunnel online event should clear the offline break immediately")
	}
}

func TestAcquireModelFiltersByDiscoveredModels(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 1, "u1", "u2")
	p.Get("u1").SetModels([]string{"deepseek/deepseek-v4.1-flash-ads"})
	p.Get("u2").SetModels([]string{"zai/glm-5.3-flash-ads"})
	ctx := context.Background()

	l, err := p.AcquireModel(ctx, nil, "", "deepseek/deepseek-v4.1-flash-ads")
	if err != nil {
		t.Fatal(err)
	}
	if l.Acc.UID != "u1" {
		t.Fatalf("picked %s, want u1", l.Acc.UID)
	}
	// u1 is now at capacity; u2 does not support the model, so this must not
	// silently land on u2.
	if _, err := p.AcquireModel(ctx, nil, "", "deepseek/deepseek-v4.1-flash-ads"); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("second acquire err = %v, want ErrNoAccount (u2 lacks model)", err)
	}
	l.Release()

	l2, err := p.AcquireModel(ctx, nil, "", "zai/glm-5.3-flash-ads")
	if err != nil {
		t.Fatal(err)
	}
	if l2.Acc.UID != "u2" {
		t.Fatalf("picked %s, want u2", l2.Acc.UID)
	}
	l2.Release()

	// Unknown cache and provider wildcard both pass the filter.
	p.Get("u1").SetModels([]string{"deepseek/*"})
	if !p.Get("u1").SupportsModel("deepseek/anything") {
		t.Fatal("provider wildcard should match")
	}
	fresh := &Entry{Acc: &store.Account{UID: "u3"}}
	if !fresh.SupportsModel("anything/unknown") {
		t.Fatal("an account with no model cache should not be pre-filtered")
	}
}

func TestSyncWithFreshCredentialsClearsAuthInvalid(t *testing.T) {
	p, _ := newTestPool(t, 0, time.Second, 2, "u1")
	e := p.Get("u1")
	l, err := p.Acquire(context.Background(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	l.NoteResult(errors.New("POST /app/me -> 401: capy/Unauthorized"))
	l.Release()
	if e.Healthy() {
		t.Fatal("expected auth failure to disable entry")
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Seed the same pool's backing store by replacing the account with fresh
	// credentials and calling Sync.
	old := e.Acc
	old.SessionID = "sess_old"
	old.ClientJWT = "jwt_old"
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p.Sync(st) // same creds: still locked out
	if e.Healthy() {
		t.Fatal("sync without credential change should keep auth lockout")
	}
	old.SessionID = "sess_new"
	old.ClientJWT = "jwt_new"
	if err := st.Save(old); err != nil {
		t.Fatal(err)
	}
	p.Sync(st)
	if !e.Healthy() || e.AuthInvalid() {
		t.Fatalf("fresh credentials should clear lockout: healthy=%v authInvalid=%v", e.Healthy(), e.AuthInvalid())
	}
}

func TestConcurrentAcquireReleaseNoLeak(t *testing.T) {
	p, _ := newTestPool(t, 16, 2*time.Second, 2, "u1")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := p.AcquireModel(context.Background(), nil, "", "")
			if err != nil {
				errs <- err
				return
			}
			time.Sleep(time.Millisecond)
			l.NoteResult(nil)
			l.Release()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent acquire failed: %v", err)
		}
	}
	if got := p.Get("u1").InFlight(); got != 0 {
		t.Fatalf("inFlight = %d after all releases, want 0", got)
	}
}

func TestTunnelRequiresBoundDeviceForHealthAndSelection(t *testing.T) {
	cfg := config.Defaults()
	cfg.Pool.MaxInFlight = 1
	cfg.Pool.QueueMax = 0
	cfg.Pool.Strategy = "round_robin"
	cfg.Pool.Adaptive = false
	cfg.DeviceTunnel.Enabled = true
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(&store.Account{UID: "bound", Enabled: true, DeviceID: "device_bound", OrgIDs: []string{"org1"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(&store.Account{UID: "unbound", Enabled: true, OrgIDs: []string{"org1"}}); err != nil {
		t.Fatal(err)
	}
	p := New(cfg)
	if err := p.Sync(st); err != nil {
		t.Fatal(err)
	}
	healthy, _, _ := p.DeviceCounts()
	if healthy != 1 {
		t.Fatalf("healthy = %d, want 1 (unbound account must not count)", healthy)
	}
	if p.Get("unbound").Healthy() {
		t.Fatal("unbound account must not be healthy when device tunnel is required")
	}
	for i := 0; i < 4; i++ {
		l, err := p.Acquire(context.Background(), nil, "")
		if err != nil {
			t.Fatalf("acquire %d failed: %v", i, err)
		}
		if l.Acc.UID != "bound" {
			l.Release()
			t.Fatalf("acquired unbound account %q", l.Acc.UID)
		}
		l.Release()
	}
}
