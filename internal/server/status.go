package server

import (
	"fmt"
	"math"
	"net/http"
	"strings"
)

func (s *Server) statusSnapshot() map[string]any {
	healthy, online, known := s.pool.DeviceCounts()
	keysInfo := s.keys.stats()
	out := map[string]any{
		"accounts": s.pool.Snap(),
		"pool": map[string]any{
			"loaded":        s.pool.Count(),
			"healthy":       healthy,
			"device_online": online,
			"device_known":  known,
			"queue":         s.pool.Stats(),
		},
		"sticky":               s.sess.Stats(),
		"cache":                s.cacheStatsSnapshot(),
		"cache_generation":     s.promptGeneration(),
		"system_change_action": s.systemChangeAction(),
		"realtime_hubs":        s.realtimeHubStats(),
		"prewarm_jams_ready":   s.prewarmReadyCount(),
		"models":               s.models.status(),
		"keys":                 keysInfo,
		"rotations_total":      s.rotations.Load(),
	}
	if s.tunnels != nil {
		out["tunnel"] = s.tunnels.Stats()
	}
	if s.reqLog != nil {
		snap := s.reqLog.Snapshot()
		if len(snap.ByKey) > 0 {
			// Join request outcomes onto the key list by name.
			merged := make([]KeyInfo, len(keysInfo))
			copy(merged, keysInfo)
			for i := range merged {
				if ks, ok := snap.ByKey[merged[i].Name]; ok {
					merged[i].Completed = ks.Requests
					merged[i].SuccessRate = math.Round(ks.SuccessRate*1000) / 1000
					merged[i].AvgDurationMs = ks.AvgDurationMs
				}
			}
			out["keys"] = merged
		}
		out["requests"] = map[string]any{
			"completed":             snap.Completed,
			"in_flight":             snap.InFlight,
			"succeeded":             snap.Succeeded,
			"failed":                snap.Failed,
			"success_rate":          snap.SuccessRate,
			"http_success_rate":     snap.HTTPSuccessRate,
			"avg_duration_ms":       snap.AvgDurationMs,
			"p50_duration_ms":       snap.DurationP50Ms,
			"p95_duration_ms":       snap.DurationP95Ms,
			"ttfb_p50_ms":           snap.TTFP50Ms,
			"ttfb_p95_ms":           snap.TTFP95Ms,
			"ttft_p50_ms":           snap.TTFTP50Ms,
			"ttft_p95_ms":           snap.TTFTP95Ms,
			"ttft_samples":          snap.TTFTSamples,
			"first_frame_p50_ms":    snap.FirstFrameP50Ms,
			"first_frame_p95_ms":    snap.FirstFrameP95Ms,
			"first_frame_samples":   snap.FirstFrameCount,
			"first_content_p50_ms":  snap.FirstContentP50,
			"first_content_p95_ms":  snap.FirstContentP95,
			"first_content_samples": snap.FirstContentSamples,
			"by_key":                snap.ByKey,
		}
	}
	return out
}

// StatusSnapshot is the exported form used by the panel overview.
func (s *Server) StatusSnapshot() map[string]any { return s.statusSnapshot() }

// handleHealthz is liveness plus a truth-telling readiness summary. It answers
// 200 whenever the process is up; `ok`/`ready` only turn true when at least one
// account can serve right now (not disabled, cooled down, or device-offline).
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	healthy, online, known := s.pool.DeviceCounts()
	ready := healthy > 0
	writeJSON(w, http.StatusOK, map[string]any{
		"service":          "capy2api",
		"live":             true,
		"ready":            ready,
		"ok":               ready,
		"accounts":         s.pool.Count(),
		"healthy_accounts": healthy,
		"device_online":    online,
		"device_known":     known,
	})
}

// handleReadyz answers 200 only when at least one account can serve.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	healthy, online, known := s.pool.DeviceCounts()
	status := http.StatusOK
	ready := healthy > 0
	if !ready {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ok":               ready,
		"healthy_accounts": healthy,
		"device_online":    online,
		"device_known":     known,
	})
}

// handleStatus returns the extended admin snapshot.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	writeJSON(w, http.StatusOK, s.statusSnapshot())
}

// handleMetrics renders Prometheus text metrics for scraping.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(s.renderMetrics()))
}

func (s *Server) renderMetrics() string {
	var b strings.Builder
	healthy, _, _ := s.pool.DeviceCounts()
	q := s.pool.Stats()
	snap := s.pool.Snap()

	gauge := func(name, help string, v float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, v)
	}
	counter := func(name, help string, v uint64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}

	gauge("capy2api_accounts", "Loaded accounts.", float64(s.pool.Count()))
	gauge("capy2api_healthy_accounts", "Accounts that can serve right now.", float64(healthy))
	gauge("capy2api_queue_depth", "Callers waiting for a slot.", float64(q.QueueDepth))
	gauge("capy2api_queue_max", "Bounded queue capacity.", float64(q.QueueMax))
	gauge("capy2api_queue_wait_avg_ms", "Average queue wait in milliseconds.", q.QueueWaitAvgMs)
	counter("capy2api_queue_enqueued_total", "Callers that entered the queue.", q.QueueEnqueued)
	counter("capy2api_queue_timeouts_total", "Callers that timed out waiting.", q.QueueTimeouts)
	counter("capy2api_queue_full_total", "Callers rejected because the queue was full.", q.QueueFull)
	gauge("capy2api_sticky_wait_avg_ms", "Average bounded wait for a warm session's bound account.", q.StickyWaitAvgMs)
	counter("capy2api_sticky_wait_total", "Warm sessions that waited for their bound account.", q.StickyWaitCount)
	counter("capy2api_sticky_wait_timeouts_total", "Warm sessions whose bound-account wait expired.", q.StickyWaitTimeouts)
	counter("capy2api_sticky_wait_fallbacks_total", "Warm sessions that fell back to another account.", q.StickyWaitFallbacks)
	counter("capy2api_rotations_total", "Account rotations during chat attempts.", s.rotations.Load())

	st := s.sess.Stats()
	gauge("capy2api_sticky_sessions", "Resident sticky sessions.", float64(st.Entries))
	gauge("capy2api_sticky_hit_rate", "Sticky session hit rate.", st.HitRate)
	counter("capy2api_sticky_evictions_total", "Sticky sessions evicted by LRU.", st.Evictions)

	cs := s.cacheStatsSnapshot()
	counter("capy2api_cache_turns_total", "Turns with observed prompt-cache accounting.", uint64(cs.Turns))
	gauge("capy2api_cache_hit_rate", "Observed cacheReadTokens/inputTokens ratio.", cs.CacheHitRate)
	counter("capy2api_cache_input_tokens_total", "Observed input tokens.", uint64(cs.InputTokens))
	counter("capy2api_cache_read_tokens_total", "Observed cache-read tokens.", uint64(cs.CacheReadTokens))
	gauge("capy2api_fresh_cache_hit_rate", "Fresh-jam first-turn cache hit rate.", cs.FreshCacheHitRate)
	counter("capy2api_fresh_cache_turns_total", "Fresh-jam first turns observed.", uint64(cs.FreshTurns))
	gauge("capy2api_context_used_tokens", "Latest observed context tokens.", float64(cs.ContextUsedTokens))
	gauge("capy2api_context_budget_tokens", "Latest observed context budget.", float64(cs.ContextBudgetTokens))
	counter("capy2api_context_warnings_total", "Turns over the context warning threshold.", uint64(cs.ContextWarnings))
	counter("capy2api_context_rotations_total", "Sessions scheduled for context-threshold rotation.", uint64(cs.ContextRotations))
	counter("capy2api_cache_collector_failures_total", "Post-turn cache metric collection failures.", cs.Failures)
	for name, bucket := range cs.IdleBuckets {
		fmt.Fprintf(&b, "capy2api_idle_cache_hit_rate{bucket=%q} %g\n", name, bucket.CacheHitRate)
	}
	hubs := s.realtimeHubStats()
	onlineHubs := 0
	subs := 0
	for _, h := range hubs {
		if h.Connected {
			onlineHubs++
		}
		subs += h.Subscriptions
	}
	gauge("capy2api_realtime_hubs_connected", "Persistent realtime sockets online.", float64(onlineHubs))
	gauge("capy2api_realtime_subscriptions", "Active realtime jam subscriptions.", float64(subs))
	gauge("capy2api_prewarm_jams_ready", "Prewarmed blank jams ready to consume.", float64(s.prewarmReadyCount()))

	if s.tunnels != nil {
		ts := s.tunnels.Stats()
		gauge("capy2api_tunnel_online", "Device tunnels currently online.", float64(ts.Online))
		counter("capy2api_tunnel_reconnects_total", "Device tunnel reconnects.", ts.Reconnects)
	}

	for _, a := range snap {
		fmt.Fprintf(&b, "capy2api_account_in_flight{uid=%q} %d\n", a.UID, a.InFlight)
		fmt.Fprintf(&b, "capy2api_account_fails{uid=%q} %d\n", a.UID, a.Fails)
		fmt.Fprintf(&b, "capy2api_account_healthy{uid=%q} %d\n", a.UID, boolInt(a.Healthy))
		fmt.Fprintf(&b, "capy2api_account_p50_ms{uid=%q} %g\n", a.UID, a.P50Ms)
		fmt.Fprintf(&b, "capy2api_account_p95_ms{uid=%q} %g\n", a.UID, a.P95Ms)
		fmt.Fprintf(&b, "capy2api_account_ttft_p50_ms{uid=%q} %g\n", a.UID, a.TTFTP50Ms)
		fmt.Fprintf(&b, "capy2api_account_ttft_p95_ms{uid=%q} %g\n", a.UID, a.TTFTP95Ms)
		fmt.Fprintf(&b, "capy2api_account_success_rate{uid=%q} %g\n", a.UID, a.SuccessRate)
		fmt.Fprintf(&b, "capy2api_account_requests_total{uid=%q} %d\n", a.UID, a.Requests)
	}

	for _, k := range s.keys.stats() {
		fmt.Fprintf(&b, "capy2api_key_requests_total{name=%q} %d\n", k.Name, k.Accepted)
		fmt.Fprintf(&b, "capy2api_key_rejected_total{name=%q} %d\n", k.Name, k.Rejected)
		fmt.Fprintf(&b, "capy2api_key_in_flight{name=%q} %d\n", k.Name, k.InFlight)
	}
	if s.reqLog != nil {
		for name, ks := range s.reqLog.Snapshot().ByKey {
			fmt.Fprintf(&b, "capy2api_key_completed_total{name=%q} %d\n", name, ks.Requests)
			fmt.Fprintf(&b, "capy2api_key_success_rate{name=%q} %g\n", name, ks.SuccessRate)
			fmt.Fprintf(&b, "capy2api_key_avg_duration_ms{name=%q} %g\n", name, ks.AvgDurationMs)
		}
	}

	if s.reqLog != nil {
		rs := s.reqLog.Snapshot()
		counter("capy2api_requests_completed_total", "Completed chat requests.", uint64(rs.Completed))
		counter("capy2api_requests_succeeded_total", "Successful chat requests.", uint64(rs.Succeeded))
		counter("capy2api_requests_failed_total", "Failed chat requests.", uint64(rs.Failed))
		gauge("capy2api_in_flight_requests", "Chat requests in flight.", float64(rs.InFlight))
		gauge("capy2api_request_duration_p50_ms", "Request duration p50.", rs.DurationP50Ms)
		gauge("capy2api_request_duration_p95_ms", "Request duration p95.", rs.DurationP95Ms)
		gauge("capy2api_ttfb_p50_ms", "Time to first byte p50.", rs.TTFP50Ms)
		gauge("capy2api_ttfb_p95_ms", "Time to first byte p95.", rs.TTFP95Ms)
		gauge("capy2api_ttft_p50_ms", "Time to first model output token p50.", rs.TTFTP50Ms)
		gauge("capy2api_ttft_p95_ms", "Time to first model output token p95.", rs.TTFTP95Ms)
		gauge("capy2api_request_cache_hit_rate", "Recent requests cache hit rate.", rs.CacheHitRate)
		gauge("capy2api_request_context_used_avg", "Recent requests average context tokens.", rs.ContextUsedAvg)
	}
	return b.String()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
