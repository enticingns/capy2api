package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/upstream"
)

func TestSessionStoreLRUAndSweep(t *testing.T) {
	ss := newSessionStore(time.Minute, 2)
	ss.put("a", &chatSession{jamID: "j1", uid: "u1"})
	time.Sleep(3 * time.Millisecond)
	ss.put("b", &chatSession{jamID: "j2", uid: "u1"})
	time.Sleep(3 * time.Millisecond)
	// Touch "a" so "b" becomes the oldest.
	if got := ss.get("a"); got == nil || got.jamID != "j1" {
		t.Fatalf("get(a) = %+v", got)
	}
	time.Sleep(3 * time.Millisecond)
	ss.put("c", &chatSession{jamID: "j3", uid: "u1"})
	if got := ss.get("b"); got != nil {
		t.Fatal("b should have been evicted by LRU bound")
	}
	if got := ss.get("a"); got == nil {
		t.Fatal("a should still be resident")
	}
	if got := ss.get("c"); got == nil {
		t.Fatal("c should still be resident")
	}
	st := ss.Stats()
	if st.Entries != 2 || st.Evictions != 1 || st.Hits == 0 || st.Misses == 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	// Expired entries are swept without waiting for get().
	if removed := ss.sweep(time.Now().Add(2 * time.Minute)); removed != 2 {
		t.Fatalf("sweep removed %d, want 2", removed)
	}
	if got := ss.Stats().Entries; got != 0 {
		t.Fatalf("entries after sweep = %d, want 0", got)
	}
}

func TestSessionStoreSlidingTTL(t *testing.T) {
	ss := newSessionStore(time.Minute, 10)
	ss.put("k", &chatSession{jamID: "j1", uid: "u1"})
	// Put the entry near expiry, touch it, then cross the original expiry.
	ss.mu.Lock()
	ss.m["k"].expiresAt = time.Now().Add(20 * time.Millisecond)
	ss.mu.Unlock()
	if got := ss.get("k"); got == nil || got.jamID != "j1" {
		t.Fatalf("fresh session missing: %+v", got)
	}
	time.Sleep(35 * time.Millisecond)
	if got := ss.get("k"); got == nil || got.jamID != "j1" {
		t.Fatal("get() did not extend sliding TTL past original expiry")
	}
}

func TestPromptKeyStableAndCollisionResistant(t *testing.T) {
	msg := func(s string) []chatMessage {
		raw, _ := json.Marshal(s)
		return []chatMessage{{Role: "system", Content: raw}, {Role: "user", Content: raw}}
	}
	longA := strings.Repeat("共同前缀", 30) + "A"
	longB := strings.Repeat("共同前缀", 30) + "B"
	k1 := promptKey(msg(longA))
	k2 := promptKey(append(msg(longA), chatMessage{Role: "assistant", Content: json.RawMessage(`"ok"`)}))
	k3 := promptKey(msg(longB))
	if k1 == "" || k1 != k2 {
		t.Fatalf("promptKey unstable: %q vs %q", k1, k2)
	}
	if k1 == k3 {
		t.Fatalf("promptKey collided on shared long prefix: %q", k1)
	}
}

func TestSessionLockSerializesAndRespectsContext(t *testing.T) {
	ss := newSessionStore(time.Minute, 10)
	ctx := context.Background()
	unlock, err := ss.lockKey(ctx, "same-key")
	if err != nil {
		t.Fatal(err)
	}

	// A second holder must wait while the first lock is held.
	acquired := make(chan func(), 1)
	go func() {
		u, err := ss.lockKey(ctx, "same-key")
		if err != nil {
			return
		}
		acquired <- u
	}()
	select {
	case <-acquired:
		t.Fatal("second request acquired the same key concurrently")
	case <-time.After(30 * time.Millisecond):
	}

	// A cancelled waiter returns promptly.
	short, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := ss.lockKey(short, "same-key"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled waiter err = %v, want DeadlineExceeded", err)
	}

	unlock()
	select {
	case u := <-acquired:
		u()
	case <-time.After(time.Second):
		t.Fatal("waiting request was not released after unlock")
	}
	// After all holders finish, the lock table is cleaned up.
	if got := ss.Stats().ActiveLocks; got != 0 {
		t.Fatalf("active locks = %d, want 0", got)
	}
}

func TestStallGuardFiresAndTouchExtends(t *testing.T) {
	ctx := context.Background()
	gctx, guard := withStall(ctx, 30*time.Millisecond)
	select {
	case <-gctx.Done():
	case <-time.After(time.Second):
		t.Fatal("stall guard did not cancel the context")
	}
	if !guard.Fired() {
		t.Fatal("Fired() = false after timeout")
	}
	guard.Close()

	// Keep-alive: touching faster than the timeout must prevent firing.
	gctx2, guard2 := withStall(ctx, 60*time.Millisecond)
	defer guard2.Close()
	stop := time.After(180 * time.Millisecond)
	keep := time.NewTicker(15 * time.Millisecond)
	defer keep.Stop()
	for {
		select {
		case <-gctx2.Done():
			if guard2.Fired() {
				t.Fatal("guard fired despite periodic Touch")
			}
			return
		case <-keep.C:
			guard2.Touch()
		case <-stop:
			if guard2.Fired() {
				t.Fatal("guard fired despite periodic Touch")
			}
			select {
			case <-gctx2.Done():
				t.Fatal("context cancelled despite periodic Touch")
			default:
			}
			return
		}
	}
}

func TestStallGuardDisabledWhenTimeoutZero(t *testing.T) {
	ctx, guard := withStall(context.Background(), 0)
	defer guard.Close()
	guard.Touch()
	if guard.Fired() {
		t.Fatal("disabled guard should never fire")
	}
	if ctx.Err() != nil {
		t.Fatal("disabled guard should not cancel context")
	}
}

func TestKeyGateAuthAndLimits(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = "legacy-secret"
	cfg.APIKeys = []config.APIKeySpec{
		{Name: "alice", Key: "key-alice", RPM: 2},
		{Name: "bob", Key: "key-bob", MaxConcurrent: 1},
		{Name: "off", Key: "key-off", Disabled: true},
	}
	g := newKeyGate(cfg)
	req := func(tok string) *http.Request {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		return r
	}
	if _, ok := g.authenticate(req("key-alice")); !ok {
		t.Fatal("named key should authenticate")
	}
	if _, ok := g.authenticate(req("legacy-secret")); !ok {
		t.Fatal("legacy key should authenticate")
	}
	if _, ok := g.authenticate(req("key-off")); ok {
		t.Fatal("disabled key should not authenticate")
	}
	if _, ok := g.authenticate(req("wrong")); ok {
		t.Fatal("wrong key should not authenticate")
	}
	if _, ok := g.authenticate(req("")); ok {
		t.Fatal("empty bearer should not authenticate when keys exist")
	}

	// Named keys without legacy: unmatched/empty bearer rejected.
	cfg2 := config.Defaults()
	cfg2.APIKey = ""
	cfg2.APIKeys = []config.APIKeySpec{{Name: "alice", Key: "key-alice"}}
	g2 := newKeyGate(cfg2)
	if _, ok := g2.authenticate(req("")); ok {
		t.Fatal("empty bearer must be rejected when named keys exist and legacy is empty")
	}
	if _, ok := g2.authenticate(req("key-alice")); !ok {
		t.Fatal("named key should authenticate")
	}

	// Open mode: no credentials configured.
	g3 := newKeyGate(config.Defaults())
	if _, ok := g3.authenticate(req("")); !ok {
		t.Fatal("open mode should accept empty bearer")
	}
}

func TestKeyStateRateAndConcurrency(t *testing.T) {
	st := &keyState{spec: config.APIKeySpec{Name: "a", Key: "k", RPM: 2, MaxConcurrent: 1}}
	now := time.Now()
	if ok, _, _ := st.admit(now); !ok {
		t.Fatal("first admit should pass")
	}
	if ok, code, _ := st.admit(now); ok || code != "concurrency_limit_exceeded" {
		t.Fatalf("second concurrent admit = %v/%s, want concurrency_limit_exceeded", ok, code)
	}
	st.release()
	if ok, _, _ := st.admit(now); !ok {
		t.Fatal("second RPM token should pass after release")
	}
	st.release()
	// Third within the same minute exceeds RPM=2.
	ok, code, retry := st.admit(now)
	if ok || code != "rate_limit_exceeded" || retry < 1 {
		t.Fatalf("third admit = %v/%s/%d, want rate_limit_exceeded", ok, code, retry)
	}
	// One minute later the bucket refills.
	if ok, _, _ := st.admit(now.Add(61 * time.Second)); !ok {
		t.Fatal("admit after refill should pass")
	}
}

func TestKeyIdentityModelWhitelist(t *testing.T) {
	id := &keyIdentity{name: "a", models: toModelSet([]string{"deepseek/*", "zai/glm"})}
	if !id.allowsModel("deepseek/deepseek-v4.1-flash-ads") || !id.allowsModel("zai/glm") {
		t.Fatal("whitelisted models and provider wildcards should be allowed")
	}
	if id.allowsModel("other/model") {
		t.Fatal("unlisted model should be denied")
	}
	empty := &keyIdentity{name: "b"}
	if !empty.allowsModel("other/model") {
		t.Fatal("empty whitelist means all models")
	}
}

func TestServerSetAPIKeysValidation(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = ""
	s := &Server{cfg: cfg, keys: newKeyGate(cfg)}
	bad := [][]config.APIKeySpec{
		{{Name: "", Key: "k"}},
		{{Name: "a", Key: ""}},
		{{Name: "a", Key: "k1"}, {Name: "a", Key: "k2"}},
		{{Name: "a", Key: "same"}, {Name: "b", Key: "same"}},
		{{Name: "a", Key: "k", RPM: -1}},
	}
	for i, specs := range bad {
		if err := s.SetAPIKeys(specs); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
	good := []config.APIKeySpec{{Name: " client ", Key: " secret ", RPM: 10}}
	if err := s.SetAPIKeys(good); err != nil {
		t.Fatalf("valid keys rejected: %v", err)
	}
	got := s.APIKeys()
	if len(got) != 1 || got[0].Name != "client" || got[0].Key != "secret" {
		t.Fatalf("stored specs = %+v", got)
	}
	if len(cfg.APIKeys) != 1 || cfg.APIKeys[0].Name != "client" {
		t.Fatalf("cfg.APIKeys not updated: %+v", cfg.APIKeys)
	}
}

func TestModelCacheUnionPreservesOnError(t *testing.T) {
	c := newModelCache(time.Minute)
	c.setFree("u1", []upstream.FreeModel{{ID: "a"}, {ID: "b"}}, nil)
	c.setFree("u2", []upstream.FreeModel{{ID: "b", Ads: true}, {ID: "c"}}, nil)
	free, at, err := c.mergedFree()
	if len(free) != 3 || err != nil || at.IsZero() {
		t.Fatalf("mergedFree = %d entries err=%v at=%v", len(free), err, at)
	}
	// A failed refresh must keep the previous per-account list.
	c.setFree("u1", nil, errors.New("upstream 500"))
	free, _, err = c.mergedFree()
	if len(free) != 3 || err == nil {
		t.Fatalf("after error: entries=%d err=%v, want 3 entries and error recorded", len(free), err)
	}
}

func TestFirstTokenTimeoutPerModel(t *testing.T) {
	cfg := config.Defaults()
	cfg.Upstream.FirstTokenTimeout = config.Duration(45 * time.Second)
	cfg.Upstream.FirstTokenByModel = map[string]config.Duration{"slow/model": config.Duration(90 * time.Second)}
	s := &Server{cfg: cfg}
	if got := s.firstTokenTimeout("anything"); got != 45*time.Second {
		t.Fatalf("default timeout = %s, want 45s", got)
	}
	if got := s.firstTokenTimeout("slow/model"); got != 90*time.Second {
		t.Fatalf("per-model timeout = %s, want 90s", got)
	}
}
