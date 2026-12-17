package devicetunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Machine RPC dispatch and handlers.
//
// The agent asks the device to do things; this file is what answers. Every
// handler is sandboxed to WorktreeBase except bash, which by nature is not —
// which is why it is opt-in (Options.AllowBash) and documented as such.

// invocation is the request body on /v1/invocations.
type invocation struct {
	Handler string         `json:"handler"`
	Params  map[string]any `json:"params"`
}

// ok and fail build the outcome envelope Capy expects.
func ok(result any) map[string]any {
	return map[string]any{"status": "succeeded", "result": result}
}

func fail(code, msg string) map[string]any {
	return map[string]any{
		"status": "failed",
		"error":  map[string]string{"code": code, "message": msg},
	}
}

// fileFailure mirrors the error vocabulary Capy's agent understands.
func fileFailure(err error) map[string]any {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fail("MachineServer.FileError", "not-found: "+err.Error())
	case errors.Is(err, os.ErrPermission):
		return fail("MachineServer.FileError", "permission-denied: "+err.Error())
	}
	return fail("MachineServer.FileError", err.Error())
}

// resolveIn joins p onto base and refuses anything that escapes it.
//
// Without this a handler would happily read or overwrite files anywhere the
// service user can reach, on a machine that is answering prompts from a remote
// agent.
func resolveIn(base, p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("path is required")
	}
	root, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	target := p
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return "", err
	}
	// EvalSymlinks so a symlink inside the tree cannot point outside it.
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	if target != root && !strings.HasPrefix(target, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("path outside workspace: %s", p)
	}
	return target, nil
}

func str(params map[string]any, key string) string {
	if v, ok := params[key].(string); ok {
		return v
	}
	return ""
}

func num(params map[string]any, key string, def float64) float64 {
	switch v := params[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return def
}

// dispatch answers one machine RPC.
func (r *Runtime) dispatch(ctx context.Context, st *stream) map[string]any {
	// Only invocations carry work; anything else gets a benign success so the
	// agent does not stall waiting for a reply.
	if !strings.HasPrefix(st.path, "/v1/invocations") {
		if strings.HasPrefix(st.path, "/v1/git/capture") {
			return ok(map[string]any{"repos": []any{}})
		}
		return ok(map[string]any{"kind": "ignored", "path": st.path})
	}

	var inv invocation
	if len(st.body) > 0 {
		if err := json.Unmarshal(st.body, &inv); err != nil {
			return fail("MachineServer.Invalid", "cannot parse invocation: "+err.Error())
		}
	}
	base := r.opts.WorktreeBase
	switch inv.Handler {
	case "worktree_ensure":
		return r.worktreeEnsure(inv.Params)
	case "worktree_list":
		return r.worktreeList(inv.Params)
	case "volume_landed":
		return r.volumeLanded(inv.Params)
	case "volume_probe":
		return r.volumeProbe(inv.Params)
	case "bash":
		return r.bashHandler(ctx, inv.Params, base)
	case "bash_output":
		// We run commands to completion, so there is never a live handle.
		return ok(map[string]any{"kind": "not-running"})
	case "read":
		return r.readHandler(inv.Params, base)
	case "write":
		return r.writeHandler(inv.Params, base)
	case "edit":
		return r.editHandler(inv.Params, base)
	case "file_read":
		return r.fileReadHandler(inv.Params, base)
	case "file_write":
		return r.fileWriteHandler(inv.Params, base)
	}
	return fail("MachineServer.Unavailable", "unsupported handler: "+inv.Handler)
}

func (r *Runtime) worktreeEnsure(params map[string]any) map[string]any {
	root := str(params, "root")
	if root == "" {
		return ok(map[string]any{"root": "", "created": false, "checkouts": []any{}})
	}
	resolved, err := resolveIn(r.opts.WorktreeBase, root)
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	created := false
	if _, statErr := os.Stat(resolved); os.IsNotExist(statErr) {
		created = true
	}
	if err := os.MkdirAll(resolved, 0o755); err != nil {
		return fileFailure(err)
	}
	r.mu.Lock()
	r.worktrees[resolved] = worktreeRecord{root: resolved, createdJamID: str(params, "createdJamId")}
	r.mu.Unlock()
	return ok(map[string]any{"root": resolved, "created": created, "checkouts": []any{}})
}

func (r *Runtime) worktreeList(params map[string]any) map[string]any {
	roots, rootsFiltered := stringSet(params["roots"])
	activeRoots, _ := stringSet(params["activeRoots"])
	dirty := true
	if v, ok := params["dirty"].(bool); ok {
		dirty = v
	}

	r.mu.Lock()
	known := make(map[string]worktreeRecord, len(r.worktrees))
	for k, v := range r.worktrees {
		known[k] = v
	}
	r.mu.Unlock()

	// Include requested roots that exist on disk even if this process did not
	// create them (for example after a restart), mirroring what the desktop
	// reports from its workspace store.
	candidates := map[string]worktreeRecord{}
	for root, rec := range known {
		if rootsFiltered && !roots[root] {
			continue
		}
		candidates[root] = rec
	}
	if rootsFiltered {
		for root := range roots {
			if _, ok := candidates[root]; ok {
				continue
			}
			resolved, err := resolveIn(r.opts.WorktreeBase, root)
			if err != nil {
				continue
			}
			if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
				candidates[resolved] = worktreeRecord{root: resolved}
			}
		}
	}

	paths := make([]string, 0, len(candidates))
	for root := range candidates {
		paths = append(paths, root)
	}
	sort.Strings(paths)
	entries := make([]map[string]any, 0, len(paths))
	for _, root := range paths {
		rec := candidates[root]
		state := "missing"
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			if activeRoots[root] {
				state = "active"
			} else {
				state = "unused"
			}
		}
		entry := map[string]any{
			"root":      root,
			"state":     state,
			"commit":    "",
			"dirty":     map[string]any{"modified": 0, "untracked": 0},
			"checkouts": []any{},
		}
		if rec.createdJamID != "" {
			entry["createdJamId"] = rec.createdJamID
		}
		entries = append(entries, entry)
	}
	res := map[string]any{"kind": "worktree_list", "entries": entries}
	if !dirty {
		res["dirtySkipped"] = true
	}
	return ok(res)
}

func stringSet(v any) (map[string]bool, bool) {
	list, ok := v.([]any)
	if !ok {
		return map[string]bool{}, false
	}
	out := make(map[string]bool, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok && s != "" {
			out[s] = true
		}
	}
	return out, true
}

func (r *Runtime) volumeLanded(params map[string]any) map[string]any {
	mounts, _ := params["mounts"].([]any)
	out := make([]map[string]any, 0, len(mounts))
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		out = append(out, map[string]any{"mountPath": str(mm, "mountPath"), "current": true})
	}
	return ok(map[string]any{
		"kind": "volume_landed", "mounts": out,
		"landing": false, "checkpoints": false,
		"directories": []any{}, "unretained": []any{}, "handback": true,
	})
}

func (r *Runtime) volumeProbe(params map[string]any) map[string]any {
	mounts, _ := params["mounts"].([]any)
	out := make([]map[string]any, 0, len(mounts))
	for _, m := range mounts {
		mm, _ := m.(map[string]any)
		mp := str(mm, "mountPath")
		exists := false
		if mp != "" {
			if _, err := resolveIn(r.opts.WorktreeBase, mp); err == nil {
				if _, statErr := os.Stat(mp); statErr == nil {
					exists = true
				}
			}
		}
		out = append(out, map[string]any{"mountPath": mp, "exists": exists})
	}
	return ok(map[string]any{"mounts": out})
}

// bashHandler runs a shell command.
//
// This is the sharp edge of the whole feature: the command comes from a remote
// agent and runs with this process's privileges. It is enabled only when the
// operator sets AllowBash, and even then the working directory is confined to
// the workspace so relative writes land somewhere expected.
func (r *Runtime) bashHandler(ctx context.Context, params map[string]any, base string) map[string]any {
	if !r.opts.AllowBash {
		return fail("MachineServer.Unavailable",
			"bash is disabled on this device (allow_bash is false)")
	}
	command := str(params, "command")
	if strings.TrimSpace(command) == "" {
		return fail("MachineServer.Bash", "bash command is empty")
	}
	timeout := time.Duration(num(params, "timeoutSeconds", 120)) * time.Second
	if timeout < time.Second {
		timeout = 120 * time.Second
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return fileFailure(err)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	shell := "bash"
	if _, err := exec.LookPath(shell); err != nil {
		shell = "sh"
	}
	cmd := exec.CommandContext(runCtx, shell, "-lc", command)
	cmd.Dir = base
	cmd.Env = append(os.Environ(),
		"PS1=", "NO_COLOR=1", "TERM=dumb",
		"LANG=C.UTF-8", "LC_ALL=C.UTF-8",
		"PAGER=cat", "GIT_PAGER=cat",
	)

	started := time.Now()
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)

	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else if !timedOut {
			return fail("MachineServer.Bash", "cannot run command: "+err.Error())
		} else {
			exitCode = -1
		}
	}
	if timedOut {
		exitCode = -1
	}

	// Cap output so one runaway command cannot balloon a frame past the
	// websocket read limit on the other side.
	const maxChars = 1 << 20
	res := map[string]any{
		"kind":       "bash",
		"stdout":     truncate(stdout.String(), maxChars),
		"stderr":     truncate(stderr.String(), maxChars),
		"exitCode":   exitCode,
		"durationMs": time.Since(started).Milliseconds(),
		"timedOut":   timedOut,
		"isError":    timedOut,
	}
	if timedOut {
		res["landingNote"] = "Command timed out and was stopped."
	}
	return ok(res)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n… (output truncated)"
}

func (r *Runtime) readHandler(params map[string]any, base string) map[string]any {
	file, err := resolveIn(base, str(params, "path"))
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return fileFailure(err)
	}
	text := string(b)
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	offset := int(num(params, "offset", 1))
	if offset < 1 {
		offset = 1
	}
	limit := int(num(params, "limit", 2000))
	if limit < 1 {
		limit = 1
	}
	if limit > 10000 {
		limit = 10000
	}
	end := offset - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}
	if offset-1 > len(lines) {
		offset = len(lines)
	}
	content := strings.Join(lines[offset-1:end], "\n")
	return ok(map[string]any{
		"kind": "read", "content": content, "offset": offset,
		"totalLines": len(lines), "isError": false,
	})
}

func (r *Runtime) writeHandler(params map[string]any, base string) map[string]any {
	file, err := resolveIn(base, str(params, "path"))
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	content := str(params, "content")
	additional := int64(len(content))
	if info, serr := os.Stat(file); serr == nil {
		additional -= info.Size()
	}
	if additional > 0 {
		if err := r.checkQuota(additional); err != nil {
			return fail("MachineServer.QuotaExceeded", err.Error())
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fileFailure(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		return fileFailure(err)
	}
	return ok(map[string]any{
		"kind": "write", "path": file, "bytes": len(content), "isError": false,
	})
}

func (r *Runtime) editHandler(params map[string]any, base string) map[string]any {
	file, err := resolveIn(base, str(params, "path"))
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	oldStr := str(params, "oldString")
	newStr := str(params, "newString")
	if oldStr == "" || oldStr == newStr {
		return fail("MachineServer.FileError", "oldString must be non-empty and differ from newString")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return fileFailure(err)
	}
	text := string(b)
	count := strings.Count(text, oldStr)
	if count == 0 {
		return fail("MachineServer.FileError", "the text was not found in "+str(params, "path"))
	}
	replaceAll, _ := params["replaceAll"].(bool)
	if count > 1 && !replaceAll {
		return fail("MachineServer.FileError",
			fmt.Sprintf("found %d occurrences; provide more context or replaceAll", count))
	}
	n := 1
	if replaceAll {
		n = -1
	}
	updated := strings.Replace(text, oldStr, newStr, n)
	delta := int64(len(updated) - len(text))
	if delta > 0 {
		if err := r.checkQuota(delta); err != nil {
			return fail("MachineServer.QuotaExceeded", err.Error())
		}
	}
	if err := os.WriteFile(file, []byte(updated), 0o644); err != nil {
		return fileFailure(err)
	}
	return ok(map[string]any{"kind": "edit", "path": file, "occurrences": count, "isError": false})
}

func (r *Runtime) fileReadHandler(params map[string]any, base string) map[string]any {
	file, err := resolveIn(base, str(params, "path"))
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	b, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ok(map[string]any{"kind": "missing", "isError": false})
		}
		return fileFailure(err)
	}
	text := string(b)
	sum := sha256.Sum256(b)
	return ok(map[string]any{
		"kind": "read", "path": file,
		"content": map[string]string{"text": text},
		"sha":     hex.EncodeToString(sum[:]),
		"isError": false,
	})
}

func (r *Runtime) fileWriteHandler(params map[string]any, base string) map[string]any {
	file, err := resolveIn(base, str(params, "path"))
	if err != nil {
		return fail("MachineServer.Refused", err.Error())
	}
	content := str(params, "content")
	var currentSha string
	var existingSize int64
	if b, readErr := os.ReadFile(file); readErr == nil {
		sum := sha256.Sum256(b)
		currentSha = hex.EncodeToString(sum[:])
		existingSize = int64(len(b))
	}
	if baseSha := str(params, "baseSha"); baseSha != "" && baseSha != currentSha {
		return ok(map[string]any{"kind": "conflict", "currentSha": currentSha, "isError": false})
	}
	delta := int64(len(content)) - existingSize
	if delta > 0 {
		if err := r.checkQuota(delta); err != nil {
			return fail("MachineServer.QuotaExceeded", err.Error())
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return fileFailure(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		return fileFailure(err)
	}
	sum := sha256.Sum256([]byte(content))
	return ok(map[string]any{
		"kind": "written", "sha": hex.EncodeToString(sum[:]),
		"bytes": len(content), "isError": false,
	})
}
