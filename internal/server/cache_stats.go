package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"time"

	"capy2api/internal/reqlog"
	"capy2api/internal/store"
	"capy2api/internal/upstream"
)

// cacheBucket aggregates token counters for one grouping (account or idle gap).
type cacheBucket struct {
	Turns            int64 `json:"turns"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	FreshTurns       int64 `json:"fresh_turns,omitempty"`
	FreshCacheHits   int64 `json:"fresh_cache_hits,omitempty"`
}

// BucketView is a cacheBucket with computed ratios for JSON output.
type BucketView struct {
	Turns             int64   `json:"turns"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	CacheReadTokens   int64   `json:"cache_read_tokens"`
	CacheWriteTokens  int64   `json:"cache_write_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	FreshTurns        int64   `json:"fresh_turns,omitempty"`
	FreshCacheHits    int64   `json:"fresh_cache_hits,omitempty"`
	FreshCacheHitRate float64 `json:"fresh_cache_hit_rate,omitempty"`
}

type cacheAggregator struct {
	totals      cacheBucket
	byAccount   map[string]*cacheBucket
	idleBuckets map[string]*cacheBucket

	contextWarnings   int64
	contextRotations  int64
	lastContextUsed   int
	lastContextBudget int
	lastSegments      map[string]int
	lastUpdate        time.Time
	failures          uint64
	lastErr           string
}

// CacheStats is the status/metrics view of prompt-cache efficiency.
type CacheStats struct {
	Turns               int64                 `json:"turns"`
	InputTokens         int64                 `json:"input_tokens"`
	OutputTokens        int64                 `json:"output_tokens"`
	CacheReadTokens     int64                 `json:"cache_read_tokens"`
	CacheWriteTokens    int64                 `json:"cache_write_tokens"`
	ReasoningTokens     int64                 `json:"reasoning_tokens"`
	CacheHitRate        float64               `json:"cache_hit_rate"`
	FreshTurns          int64                 `json:"fresh_turns"`
	FreshCacheHits      int64                 `json:"fresh_cache_hits"`
	FreshCacheHitRate   float64               `json:"fresh_cache_hit_rate"`
	ContextWarnings     int64                 `json:"context_warnings"`
	ContextRotations    int64                 `json:"context_rotations"`
	ContextUsedTokens   int                   `json:"context_used_tokens"`
	ContextBudgetTokens int                   `json:"context_budget_tokens"`
	ContextSegments     map[string]int        `json:"context_segments,omitempty"`
	IdleBuckets         map[string]BucketView `json:"idle_buckets,omitempty"`
	ByAccount           map[string]BucketView `json:"by_account,omitempty"`
	Failures            uint64                `json:"collector_failures,omitempty"`
	LastError           string                `json:"collector_last_error,omitempty"`
	UpdatedAt           string                `json:"updated_at,omitempty"`
}

func ratio(part, whole int64) float64 {
	if whole <= 0 {
		return 0
	}
	return math.Round(float64(part)/float64(whole)*10000) / 10000
}

func (b *cacheBucket) add(usage upstream.Usage) {
	b.Turns++
	b.InputTokens += int64(usage.InputTokens)
	b.OutputTokens += int64(usage.OutputTokens)
	b.CacheReadTokens += int64(usage.CacheReadTokens)
	b.CacheWriteTokens += int64(usage.CacheWriteTokens)
	b.ReasoningTokens += int64(usage.ReasoningTokens)
}

func (b *cacheBucket) view() BucketView {
	return BucketView{
		Turns:             b.Turns,
		InputTokens:       b.InputTokens,
		OutputTokens:      b.OutputTokens,
		CacheReadTokens:   b.CacheReadTokens,
		CacheWriteTokens:  b.CacheWriteTokens,
		ReasoningTokens:   b.ReasoningTokens,
		CacheHitRate:      ratio(b.CacheReadTokens, b.InputTokens),
		FreshTurns:        b.FreshTurns,
		FreshCacheHits:    b.FreshCacheHits,
		FreshCacheHitRate: ratio(b.FreshCacheHits, b.FreshTurns),
	}
}

func idleBucket(gapMs int64) string {
	switch {
	case gapMs <= 0:
		return "fresh"
	case gapMs < 15000:
		return "0-15s"
	case gapMs < 60000:
		return "15-60s"
	case gapMs < 300000:
		return "1-5m"
	case gapMs < 1800000:
		return "5-30m"
	default:
		return ">30m"
	}
}

func (s *Server) cacheMetricsEnabled() bool {
	if s == nil || s.cfg == nil {
		return false
	}
	if s.cfg.Upstream.CacheMetrics == nil {
		return true
	}
	return *s.cfg.Upstream.CacheMetrics
}

type cacheOutcome struct {
	warn   bool
	rotate bool
	used   int
	budget int
}

// recordCacheObs applies one completed turn's usage/context accounting.
func (s *Server) recordCacheObs(accUID string, fresh bool, usage *upstream.Usage, cu *upstream.ContextUsage, idleGapMs int64) cacheOutcome {
	var out cacheOutcome
	hit := false
	if usage == nil && cu == nil {
		return out
	}
	now := time.Now()
	s.cacheMu.Lock()
	c := &s.cache
	if c.byAccount == nil {
		c.byAccount = map[string]*cacheBucket{}
	}
	if c.idleBuckets == nil {
		c.idleBuckets = map[string]*cacheBucket{}
	}
	if usage != nil && usage.InputTokens > 0 {
		c.totals.add(*usage)
		ab := c.byAccount[accUID]
		if ab == nil {
			ab = &cacheBucket{}
			c.byAccount[accUID] = ab
		}
		ab.add(*usage)
		ib := c.idleBuckets[idleBucket(idleGapMs)]
		if ib == nil {
			ib = &cacheBucket{}
			c.idleBuckets[idleBucket(idleGapMs)] = ib
		}
		ib.add(*usage)
		if fresh {
			c.totals.FreshTurns++
			ab.FreshTurns++
			ib.FreshTurns++
			hit = usage.CacheReadTokens > 0
			if hit {
				c.totals.FreshCacheHits++
				ab.FreshCacheHits++
				ib.FreshCacheHits++
			}
		}
	}
	if cu != nil && cu.UsedTokens > 0 {
		c.lastContextUsed = cu.UsedTokens
		c.lastContextBudget = cu.BudgetTokens
		segs := make(map[string]int, len(cu.Segments))
		for _, seg := range cu.Segments {
			segs[seg.Key] = seg.Tokens
		}
		if len(segs) > 0 {
			c.lastSegments = segs
		}
		out.used, out.budget = cu.UsedTokens, cu.BudgetTokens
		if warnAt := s.cfg.Upstream.CompactWarnTokens; warnAt > 0 && cu.UsedTokens >= warnAt {
			out.warn = true
			c.contextWarnings++
		}
		if rotateAt := s.cfg.Upstream.CompactRotateTokens; rotateAt > 0 && cu.UsedTokens >= rotateAt {
			out.rotate = true
			c.contextRotations++
		}
	}
	c.lastUpdate = now
	s.cacheMu.Unlock()
	if usage != nil && usage.InputTokens > 0 && fresh && s.pool != nil {
		s.pool.NoteFreshCache(accUID, hit)
	}
	return out
}

func (s *Server) recordCacheCollectorError(err error) {
	if err == nil {
		return
	}
	s.cacheMu.Lock()
	s.cache.failures++
	s.cache.lastErr = err.Error()
	s.cacheMu.Unlock()
}

// cacheStatsSnapshot returns a deep-enough copy for JSON encoding.
func (s *Server) cacheStatsSnapshot() CacheStats {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	c := &s.cache
	out := CacheStats{
		Turns:               c.totals.Turns,
		InputTokens:         c.totals.InputTokens,
		OutputTokens:        c.totals.OutputTokens,
		CacheReadTokens:     c.totals.CacheReadTokens,
		CacheWriteTokens:    c.totals.CacheWriteTokens,
		ReasoningTokens:     c.totals.ReasoningTokens,
		CacheHitRate:        ratio(c.totals.CacheReadTokens, c.totals.InputTokens),
		FreshTurns:          c.totals.FreshTurns,
		FreshCacheHits:      c.totals.FreshCacheHits,
		FreshCacheHitRate:   ratio(c.totals.FreshCacheHits, c.totals.FreshTurns),
		ContextWarnings:     c.contextWarnings,
		ContextRotations:    c.contextRotations,
		ContextUsedTokens:   c.lastContextUsed,
		ContextBudgetTokens: c.lastContextBudget,
		Failures:            c.failures,
		LastError:           c.lastErr,
	}
	if len(c.lastSegments) > 0 {
		out.ContextSegments = make(map[string]int, len(c.lastSegments))
		for k, v := range c.lastSegments {
			out.ContextSegments[k] = v
		}
	}
	if len(c.idleBuckets) > 0 {
		out.IdleBuckets = make(map[string]BucketView, len(c.idleBuckets))
		for k, b := range c.idleBuckets {
			out.IdleBuckets[k] = b.view()
		}
	}
	if len(c.byAccount) > 0 {
		out.ByAccount = make(map[string]BucketView, len(c.byAccount))
		for k, b := range c.byAccount {
			// Mask the account key for display consistency with reqlog.
			out.ByAccount[reqlog.MaskAccount(k)] = b.view()
		}
	}
	if !c.lastUpdate.IsZero() {
		out.UpdatedAt = c.lastUpdate.UTC().Format(time.RFC3339)
	}
	return out
}

// collectTurnCache fetches usage and context accounting asynchronously after a
// turn finishes. It never runs on the response path.
func (s *Server) collectTurnCache(acc *store.Account, jwt, org, jamID, key, reqID string, fresh bool, beforeCursor string, idleGapMs int64, turnStart time.Time) {
	if !s.cacheMetricsEnabled() || acc == nil || jamID == "" {
		return
	}
	uid := acc.UID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		var usage *upstream.Usage
		events, evErr := s.client.ListEvents(ctx, jwt, org, jamID, 30)
		if evErr == nil {
			for i := len(events) - 1; i >= 0; i-- {
				ev := events[i]
				if ev.Kind != "assistant" {
					continue
				}
				if beforeCursor != "" && ev.ID <= beforeCursor {
					continue
				}
				var p upstream.AssistantPayload
				if json.Unmarshal(ev.Payload, &p) != nil || p.Usage == nil || p.Usage.InputTokens <= 0 {
					continue
				}
				if t, ok := parsePayloadTime(p.CreatedAt); ok && t.Before(turnStart.Add(-2*time.Second)) {
					continue
				}
				u := *p.Usage
				usage = &u
				break
			}
		}
		cu, cuErr := s.client.GetContextUsage(ctx, jwt, org, jamID)
		if usage == nil && cuErr != nil {
			s.recordCacheCollectorError(fmt.Errorf("cache metrics: events=%v context=%v", evErr, cuErr))
			return
		}
		outcome := s.recordCacheObs(uid, fresh, usage, cu, idleGapMs)
		if cu != nil && cu.UsedTokens > 0 {
			s.sess.updateCacheUsage(key, cu.UsedTokens, cu.BudgetTokens)
			if outcome.warn {
				log.Printf("chat: context warning jam=%s used=%d budget=%d compactAt=%d (%d%%)",
					jamID, cu.UsedTokens, cu.BudgetTokens, cu.CompactAtTokens, cu.UsedTokens*100/maxInt(1, cu.BudgetTokens))
			}
			if outcome.rotate {
				s.sess.markRotate(key, "context_threshold")
				log.Printf("chat: context rotate scheduled jam=%s used=%d rotateAt=%d",
					jamID, cu.UsedTokens, s.cfg.Upstream.CompactRotateTokens)
			}
		}
		if reqID != "" && s.reqLog != nil {
			upd := reqlog.CacheUpdate{ContextSegments: map[string]int{}}
			if usage != nil {
				upd.InputTokens = usage.InputTokens
				upd.OutputTokens = usage.OutputTokens
				upd.CacheReadTokens = usage.CacheReadTokens
				upd.CacheWriteTokens = usage.CacheWriteTokens
				upd.ReasoningTokens = usage.ReasoningTokens
			}
			if cu != nil {
				upd.ContextUsed = cu.UsedTokens
				upd.ContextBudget = cu.BudgetTokens
				for _, seg := range cu.Segments {
					upd.ContextSegments[seg.Key] = seg.Tokens
				}
			}
			if len(upd.ContextSegments) == 0 {
				upd.ContextSegments = nil
			}
			s.reqLog.UpdateCache(reqID, upd)
		}
	}()
}

func parsePayloadTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
