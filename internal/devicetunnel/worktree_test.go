package devicetunnel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"capy2api/internal/config"
)

func writeScratch(t *testing.T, path string, data []byte, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeGCAndStats(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)

	oldDir := filepath.Join(base, "u1", "old-session")
	newDir := filepath.Join(base, "u1", "new-session")
	oldFile := filepath.Join(oldDir, "a.txt")
	newFile := filepath.Join(newDir, "b.txt")
	writeScratch(t, oldFile, []byte("old-data"), old)
	writeScratch(t, newFile, []byte("new-data"), now)
	// Directory timestamps also matter for the newest-modtime walk.
	if err := os.Chtimes(oldDir, old, old); err != nil {
		t.Fatal(err)
	}
	// A stale sibling device directory with only old files should disappear.
	staleDevice := filepath.Join(base, "u2", "stale")
	writeScratch(t, filepath.Join(staleDevice, "c.txt"), []byte("stale"), old)
	if err := os.Chtimes(staleDevice, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(base, "u2"), old, old); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.DeviceTunnel.WorktreeBase = base
	cfg.DeviceTunnel.WorktreeTTL = config.Duration(time.Hour)
	cfg.DeviceTunnel.WorktreeMaxMB = 1
	m := NewManager(cfg)

	removed, freed := m.gcOnce(now)
	if removed != 2 {
		t.Fatalf("gcOnce removed %d entries, want 2 (old-session + u2/stale)", removed)
	}
	if freed < int64(len("old-data")+len("stale")) {
		t.Fatalf("freed = %d bytes, too small", freed)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old session dir still exists: %v", err)
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatalf("fresh session dir was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "u2")); !os.IsNotExist(err) {
		// u2 dir itself may remain if its own mtime check wasn't triggered;
		// either way it must not retain files.
		if _, err2 := os.Stat(staleDevice); err2 == nil {
			t.Fatalf("stale device content still exists: %v", err)
		}
	}

	st := m.WorktreeStats()
	if st.Entries != 1 {
		t.Fatalf("WorktreeStats entries = %d, want 1", st.Entries)
	}
	if st.Bytes != int64(len("new-data")) {
		t.Fatalf("WorktreeStats bytes = %d, want %d", st.Bytes, len("new-data"))
	}
	if st.MaxBytes != 1<<20 || st.TTLSeconds != 3600 {
		t.Fatalf("unexpected limits in stats: %+v", st)
	}
}

func TestWorktreeGCNoopForFreshEntries(t *testing.T) {
	base := t.TempDir()
	writeScratch(t, filepath.Join(base, "u1", "fresh", "x.txt"), []byte("x"), time.Now())
	cfg := config.Defaults()
	cfg.DeviceTunnel.WorktreeBase = base
	cfg.DeviceTunnel.WorktreeTTL = config.Duration(time.Hour)
	m := NewManager(cfg)
	if removed, _ := m.gcOnce(time.Now()); removed != 0 {
		t.Fatalf("fresh entry removed by gc: %d", removed)
	}
	// A zero TTL disables GC.
	cfg.DeviceTunnel.WorktreeTTL = 0
	if removed, _ := m.gcOnce(time.Now().Add(1000 * time.Hour)); removed != 0 {
		t.Fatalf("gc ran with TTL=0: removed %d", removed)
	}
}

func TestWorktreeQuotaUsesGlobalRoot(t *testing.T) {
	global := t.TempDir()
	dev1 := filepath.Join(global, "u1")
	dev2 := filepath.Join(global, "u2")
	writeScratch(t, filepath.Join(dev1, "a.bin"), make([]byte, 80), time.Now())
	rt := &Runtime{opts: Options{
		WorktreeBase:      dev1,
		WorktreeQuotaBase: global,
		WorktreeMaxBytes:  100,
	}}
	if err := rt.checkQuota(20); err != nil {
		t.Fatalf("within quota: %v", err)
	}
	if err := rt.checkQuota(21); err == nil {
		t.Fatal("over quota write was allowed")
	}
	// Another device's files count toward the same global cap.
	writeScratch(t, filepath.Join(dev2, "b.bin"), make([]byte, 30), time.Now())
	if err := rt.checkQuota(0); err == nil {
		t.Fatal("global quota ignored another device's usage")
	}

	// Quota disabled (0) allows everything.
	rt.opts.WorktreeMaxBytes = 0
	if err := rt.checkQuota(1 << 30); err != nil {
		t.Fatalf("unlimited quota refused write: %v", err)
	}
	// Single-root fallback when WorktreeQuotaBase is empty.
	rt2 := &Runtime{opts: Options{WorktreeBase: dev2, WorktreeMaxBytes: 20}}
	err := rt2.checkQuota(1)
	if err == nil {
		t.Fatal("fallback quota root did not account for existing bytes")
	}
	if !strings.Contains(err.Error(), "worktree quota exceeded") {
		t.Fatalf("quota error text = %q", err.Error())
	}
}
