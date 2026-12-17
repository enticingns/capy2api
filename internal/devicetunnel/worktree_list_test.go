package devicetunnel

import (
	"path/filepath"
	"testing"
)

func TestWorktreeListReportsEnsuredRoot(t *testing.T) {
	base := t.TempDir()
	rt := New(Options{WorktreeBase: base})
	root := filepath.Join(base, "u1", "jam_1")
	ensured := rt.worktreeEnsure(map[string]any{"root": root, "createdJamId": "jam_1"})
	if got := ensured["status"]; got != "succeeded" {
		t.Fatalf("worktree_ensure status = %v", got)
	}
	listed := rt.worktreeList(map[string]any{
		"roots": []any{root},
		"dirty": false,
	})
	res, _ := listed["result"].(map[string]any)
	entries, _ := res["entries"].([]map[string]any)
	if len(entries) != 1 {
		t.Fatalf("entries = %#v, want the ensured root", res["entries"])
	}
	entry := entries[0]
	if entry["root"] != root || entry["state"] != "unused" || entry["createdJamId"] != "jam_1" {
		t.Fatalf("entry = %#v", entry)
	}
	if res["dirtySkipped"] != true {
		t.Fatalf("dirtySkipped = %v, want true", res["dirtySkipped"])
	}

	active := rt.worktreeList(map[string]any{
		"roots":       []any{root},
		"activeRoots": []any{root},
	})
	res, _ = active["result"].(map[string]any)
	entries, _ = res["entries"].([]map[string]any)
	if len(entries) != 1 || entries[0]["state"] != "active" {
		t.Fatalf("active entries = %#v", entries)
	}
}
