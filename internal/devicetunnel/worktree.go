package devicetunnel

import (
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	// gcInterval is how often expired scratch entries are swept.
	gcInterval = 30 * time.Minute
)

// WorktreeStats describes scratch disk use under the worktree base.
type WorktreeStats struct {
	Bytes      int64   `json:"bytes"`
	Entries    int     `json:"entries"`
	MaxBytes   int64   `json:"max_bytes,omitempty"`
	TTLSeconds float64 `json:"ttl_seconds,omitempty"`
}

// WorktreeStats walks the worktree base and reports current usage.
func (m *Manager) WorktreeStats() WorktreeStats {
	base := m.worktreeBase()
	out := WorktreeStats{
		MaxBytes:   m.worktreeMaxBytes(),
		TTLSeconds: m.cfg.DeviceTunnel.WorktreeTTL.Std().Seconds(),
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		devPath := filepath.Join(base, e.Name())
		out.Bytes += dirSize(devPath)
		if children, err := os.ReadDir(devPath); err == nil {
			// Entries are the scratch items agent sessions actually create
			// (session dirs or files) under each device root.
			out.Entries += len(children)
		}
	}
	return out
}

// gcLoop sweeps expired scratch entries at boot and periodically after.
func (m *Manager) gcLoop(ctx context.Context) {
	m.gcOnce(time.Now())
	ticker := time.NewTicker(gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			m.gcOnce(now)
		}
	}
}

// gcOnce removes per-device entries whose newest file is older than the TTL.
// It returns how many entries were removed and the bytes freed.
func (m *Manager) gcOnce(now time.Time) (int, int64) {
	ttl := m.cfg.DeviceTunnel.WorktreeTTL.Std()
	base := m.worktreeBase()
	if ttl <= 0 || base == "" {
		return 0, 0
	}
	devices, err := os.ReadDir(base)
	if err != nil {
		return 0, 0
	}
	cutoff := now.Add(-ttl)
	removed, freed := 0, int64(0)
	for _, dev := range devices {
		if !dev.IsDir() {
			continue
		}
		devPath := filepath.Join(base, dev.Name())
		children, err := os.ReadDir(devPath)
		if err != nil {
			continue
		}
		for _, child := range children {
			childPath := filepath.Join(devPath, child.Name())
			latest := latestModTime(childPath)
			if latest.IsZero() || !latest.Before(cutoff) {
				continue
			}
			size := dirSize(childPath)
			if err := os.RemoveAll(childPath); err == nil {
				removed++
				freed += size
			}
		}
		if rest, _ := os.ReadDir(devPath); len(rest) == 0 {
			if info, err := dev.Info(); err == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(devPath)
			}
		}
	}
	if removed > 0 {
		log.Printf("device tunnel: worktree gc removed %d expired entries (%d bytes, ttl=%s)", removed, freed, ttl)
	}
	return removed, freed
}

// dirSize totals regular file sizes under root (files count directly).
func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// latestModTime returns the newest modification time in root's tree.
func latestModTime(root string) time.Time {
	var newest time.Time
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

// checkQuota refuses a write that would push the worktree over its cap.
func (r *Runtime) checkQuota(additional int64) error {
	if r.opts.WorktreeMaxBytes <= 0 {
		return nil
	}
	root := r.opts.WorktreeQuotaBase
	if root == "" {
		root = r.opts.WorktreeBase
	}
	used := dirSize(root)
	if used+additional <= r.opts.WorktreeMaxBytes {
		return nil
	}
	err := quotaError{used: used, additional: additional, max: r.opts.WorktreeMaxBytes}
	if r.opts.Logger != nil {
		r.opts.Logger.Printf("device tunnel: worktree write refused: %v", err)
	}
	return err
}

type quotaError struct {
	used, additional, max int64
}

func (e quotaError) Error() string {
	return "worktree quota exceeded: used=" + strconv.FormatInt(e.used, 10) +
		" adding=" + strconv.FormatInt(e.additional, 10) +
		" max=" + strconv.FormatInt(e.max, 10)
}
