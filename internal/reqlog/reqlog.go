// Package reqlog records desensitised per-request metrics and an optional
// JSONL archive.
//
// Two separate concerns, deliberately kept apart:
//
//   - Memory holds the last hundred events plus process-wide counters. Always
//     on, bounded, and cheap enough to read from a panel on every poll.
//   - The archive writes events to disk. Off by default. It only ever stores
//     request metadata: never prompts, never completions, never an
//     Authorization header or any other credential.
//
// Nothing here may block the request path. A full queue drops events and counts
// the drops rather than applying backpressure to a streaming chat response.
package reqlog

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	recentLimit    = 100
	defaultFileMax = int64(16 << 20)
	defaultQueue   = 1024
	defaultReadMax = 1000

	archiveGlob = "requests-*.jsonl"
)

// Request outcomes. Kept as a small closed set so the panel can filter on them
// without guessing at free-form strings.
const (
	OutcomeSuccess     = "success"
	OutcomeHTTPError   = "http_error"
	OutcomeStreamError = "stream_error"
	OutcomeInterrupted = "interrupted"
)

// NewRequestID returns a local identifier that carries no user information.
func NewRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return fmt.Sprintf("req-%x", b[:])
	}
	return fmt.Sprintf("req-%d", time.Now().UnixNano())
}

// Config controls the archive. Enabled=false keeps the in-memory metrics.
type Config struct {
	Dir           string
	Enabled       bool
	RetentionDays int
	MaxBytes      int64
	FileMaxBytes  int64
	QueueSize     int
}

// Event is one desensitised request record.
//
// Account is a masked label, never a full uid: an operator needs to tell two
// accounts apart, not to have the uid written to disk.
type Event struct {
	Time      time.Time `json:"time"`
	RequestID string    `json:"request_id"`
	Path      string    `json:"path"`
	Account   string    `json:"account,omitempty"`
	Model     string    `json:"model,omitempty"`
	Stream    bool      `json:"stream,omitempty"`
	// HadTools records that the caller sent OpenAI tool definitions, whether
	// they were usable for the prompt-level tool bridge or not.
	HadTools bool `json:"had_tools,omitempty"`
	// SessionSource says how the Capy thread was chosen: header:..., body:...,
	// default (forced single-thread mode), or auto (conversation lineage).
	SessionSource string `json:"session_source,omitempty"`
	// JamID is the Capy thread used for this request. It is an opaque id, not
	// prompt content, and lets an operator confirm that a new chat produced a
	// new thread instead of joining an existing one.
	JamID string `json:"jam_id,omitempty"`
	// Sticky is true when an existing warm jam was reused; false with JamID set
	// means the request created a new thread.
	Sticky bool `json:"sticky,omitempty"`
	// PromptChars and SystemChanged expose context growth without logging any
	// prompt text. InstructionChanged means a changed tool/plain mode forced a
	// fresh thread.
	PromptChars        int  `json:"prompt_chars,omitempty"`
	InstructionChanged bool `json:"instruction_changed,omitempty"`
	SystemChanged      bool `json:"system_changed,omitempty"`

	// Cache/context accounting filled asynchronously from Capy's app API after
	// the turn (never on the response path). CacheHitRate is cacheRead/input.
	CacheInputTokens     int            `json:"cache_input_tokens,omitempty"`
	CacheOutputTokens    int            `json:"cache_output_tokens,omitempty"`
	CacheReadTokens      int            `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens     int            `json:"cache_write_tokens,omitempty"`
	CacheReasoningTokens int            `json:"cache_reasoning_tokens,omitempty"`
	CacheHitRate         float64        `json:"cache_hit_rate,omitempty"`
	ContextUsedTokens    int            `json:"context_used_tokens,omitempty"`
	ContextBudgetTokens  int            `json:"context_budget_tokens,omitempty"`
	ContextSegments      map[string]int `json:"context_segments,omitempty"`
	IdleGapMs            int64          `json:"idle_gap_ms,omitempty"`

	Status     int    `json:"status"`
	OK         bool   `json:"ok"`
	Outcome    string `json:"outcome"`
	DurationMs int64  `json:"duration_ms"`
	// TTFBMs is time to first HTTP body byte. Streaming responses flush an SSE
	// header/role frame immediately, so this is not the model's first token.
	TTFBMs int64 `json:"ttfb_ms,omitempty"`
	// TTFTMs is time to first model output token (reasoning_content or
	// content/tool_calls) measured from request start.
	TTFTMs int64 `json:"ttft_ms,omitempty"`
	// FirstFrameMs is the first upstream data frame/event (or realtime delta),
	// separating upstream startup from model thinking time.
	FirstFrameMs int64 `json:"first_frame_ms,omitempty"`
	// FirstReasoningMs is the first reasoning_content delta.
	FirstReasoningMs int64 `json:"first_reasoning_ms,omitempty"`
	// FirstContentMs is the first visible content or tool_call delta.
	FirstContentMs int64 `json:"first_content_ms,omitempty"`
	// Attempts counts how many accounts were tried before this one answered.
	Attempts int `json:"attempts,omitempty"`

	// BytesOut is the answer length in bytes, not its content.
	BytesOut int `json:"bytes_out,omitempty"`
	// ErrorCode is the gateway's own error code, not upstream text, so the
	// archive cannot accumulate provider detail.
	ErrorCode string `json:"error_code,omitempty"`

	ClientIP  string `json:"client_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	// KeyName is the named API key that authenticated the request ("default"
	// for the legacy api_key).
	KeyName string `json:"key_name,omitempty"`
}

// Filter selects recent records from the archive.
//
// String fields match case-insensitively by substring, so an operator can paste
// an IP prefix or a UA fragment. From/To are inclusive; a zero value means that
// side is unbounded.
type Filter struct {
	Outcome   string
	Account   string
	Model     string
	ClientIP  string
	UserAgent string
	From      time.Time
	To        time.Time
}

// ArchiveStats describes the on-disk side.
type ArchiveStats struct {
	Enabled       bool   `json:"enabled"`
	Dir           string `json:"dir,omitempty"`
	Files         int    `json:"files"`
	Bytes         int64  `json:"bytes"`
	DroppedWrites uint64 `json:"dropped_writes"`
	LastError     string `json:"last_error,omitempty"`
}

// KeyStats aggregates completed requests for one API key name.
type KeyStats struct {
	Requests      int64   `json:"requests"`
	Succeeded     int64   `json:"succeeded"`
	Failed        int64   `json:"failed"`
	SuccessRate   float64 `json:"success_rate"`
	AvgDurationMs float64 `json:"avg_duration_ms"`
}

type keyAccum struct {
	requests int64
	ok       int64
	durSum   int64
}

// Snapshot is everything the panel reads in one call.
type Snapshot struct {
	StartedAt           time.Time           `json:"started_at"`
	Completed           int64               `json:"completed"`
	InFlight            int64               `json:"in_flight"`
	Succeeded           int64               `json:"succeeded"`
	Failed              int64               `json:"failed"`
	SuccessRate         float64             `json:"success_rate"`
	HTTPSuccessRate     float64             `json:"http_success_rate"`
	AvgDurationMs       float64             `json:"avg_duration_ms"`
	DurationP50Ms       float64             `json:"duration_p50_ms"`
	DurationP95Ms       float64             `json:"duration_p95_ms"`
	TTFP50Ms            float64             `json:"ttfb_p50_ms"`
	TTFP95Ms            float64             `json:"ttfb_p95_ms"`
	TTFBCount           int                 `json:"ttfb_samples"`
	TTFTP50Ms           float64             `json:"ttft_p50_ms"`
	TTFTP95Ms           float64             `json:"ttft_p95_ms"`
	TTFTSamples         int                 `json:"ttft_samples"`
	FirstFrameP50Ms     float64             `json:"first_frame_p50_ms"`
	FirstFrameP95Ms     float64             `json:"first_frame_p95_ms"`
	FirstFrameCount     int                 `json:"first_frame_samples"`
	FirstContentP50     float64             `json:"first_content_p50_ms"`
	FirstContentP95     float64             `json:"first_content_p95_ms"`
	FirstContentSamples int                 `json:"first_content_samples"`
	CacheSamples        int                 `json:"cache_samples"`
	CacheInputTokens    int64               `json:"cache_input_tokens"`
	CacheReadTokens     int64               `json:"cache_read_tokens"`
	CacheHitRate        float64             `json:"cache_hit_rate"`
	ContextUsedAvg      float64             `json:"context_used_avg,omitempty"`
	ByKey               map[string]KeyStats `json:"by_key,omitempty"`
	Recent              []Event             `json:"recent"`
	Archive             ArchiveStats        `json:"archive"`
}

// Recorder is the concurrency-safe entry point.
type Recorder struct {
	started time.Time

	mu           sync.Mutex
	recent       []Event
	pendingCache map[string]CacheUpdate
	completed    int64
	succeeded    int64
	failed       int64
	httpOK       int64
	durationSum  int64
	byKey        map[string]*keyAccum

	inFlight int64

	archive *archiveWriter
}

// New builds a Recorder. A nil or disabled config still gives working
// in-memory metrics.
func New(cfg Config) *Recorder {
	r := &Recorder{started: time.Now(), byKey: map[string]*keyAccum{}, pendingCache: map[string]CacheUpdate{}}
	if cfg.Enabled && cfg.Dir != "" {
		r.archive = newArchiveWriter(cfg)
	}
	return r
}

// Begin marks a request as started.
func (r *Recorder) Begin() { atomic.AddInt64(&r.inFlight, 1) }

// Record stores one finished request.
func (r *Recorder) Record(e Event) {
	atomic.AddInt64(&r.inFlight, -1)

	r.mu.Lock()
	if u, ok := r.pendingCache[e.RequestID]; ok {
		applyCacheUpdate(&e, u)
		delete(r.pendingCache, e.RequestID)
	}
	r.recent = append(r.recent, e)
	if overflow := len(r.recent) - recentLimit; overflow > 0 {
		r.recent = r.recent[overflow:]
	}
	r.completed++
	if e.OK {
		r.succeeded++
	} else {
		r.failed++
	}
	if e.Status > 0 && e.Status < 400 {
		r.httpOK++
	}
	r.durationSum += e.DurationMs
	if name := e.KeyName; name != "" {
		acc := r.byKey[name]
		if acc == nil {
			acc = &keyAccum{}
			r.byKey[name] = acc
		}
		acc.requests++
		if e.OK {
			acc.ok++
		}
		acc.durSum += e.DurationMs
	}
	r.mu.Unlock()

	if r.archive != nil {
		r.archive.enqueue(e)
	}
}

// CacheUpdate carries asynchronous token/context accounting for an already
// recorded request.
type CacheUpdate struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	ReasoningTokens  int
	ContextUsed      int
	ContextBudget    int
	ContextSegments  map[string]int
}

// UpdateCache attaches cache/context accounting to the most recent matching
// request. It is best-effort: if the request already rolled out of the ring the
// update is dropped. Archive files are append-only and keep the request-time
// snapshot; the in-memory ring and snapshot carry the updated values.
func (r *Recorder) UpdateCache(requestID string, u CacheUpdate) {
	if requestID == "" {
		return
	}
	r.mu.Lock()
	updated := false
	for i := len(r.recent) - 1; i >= 0; i-- {
		if r.recent[i].RequestID != requestID {
			continue
		}
		applyCacheUpdate(&r.recent[i], u)
		updated = true
		break
	}
	if !updated {
		// The handler may not have called Record yet; keep the update briefly
		// so Record can apply it to the right event.
		if len(r.pendingCache) > 256 {
			r.pendingCache = map[string]CacheUpdate{}
		}
		r.pendingCache[requestID] = u
	}
	r.mu.Unlock()
}

func applyCacheUpdate(e *Event, u CacheUpdate) {
	e.CacheInputTokens = u.InputTokens
	e.CacheOutputTokens = u.OutputTokens
	e.CacheReadTokens = u.CacheReadTokens
	e.CacheWriteTokens = u.CacheWriteTokens
	e.CacheReasoningTokens = u.ReasoningTokens
	if u.InputTokens > 0 {
		e.CacheHitRate = float64(u.CacheReadTokens) / float64(u.InputTokens)
	}
	e.ContextUsedTokens = u.ContextUsed
	e.ContextBudgetTokens = u.ContextBudget
	if len(u.ContextSegments) > 0 {
		e.ContextSegments = u.ContextSegments
	}
}

// Snapshot returns current counters plus the recent ring.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	out := Snapshot{
		StartedAt: r.started,
		Completed: r.completed,
		InFlight:  atomic.LoadInt64(&r.inFlight),
		Succeeded: r.succeeded,
		Failed:    r.failed,
		// Always a slice, never nil: a nil slice marshals to null and forces
		// every client to handle a case that means the same as empty.
		Recent: append([]Event{}, r.recent...),
	}
	if r.completed > 0 {
		out.SuccessRate = float64(r.succeeded) / float64(r.completed)
		out.HTTPSuccessRate = float64(r.httpOK) / float64(r.completed)
		out.AvgDurationMs = float64(r.durationSum) / float64(r.completed)
	}
	if len(r.byKey) > 0 {
		out.ByKey = make(map[string]KeyStats, len(r.byKey))
		for name, acc := range r.byKey {
			ks := KeyStats{Requests: acc.requests, Succeeded: acc.ok, Failed: acc.requests - acc.ok}
			if acc.requests > 0 {
				ks.SuccessRate = float64(acc.ok) / float64(acc.requests)
				ks.AvgDurationMs = float64(acc.durSum) / float64(acc.requests)
			}
			out.ByKey[name] = ks
		}
	}
	r.mu.Unlock()

	if r.archive != nil {
		out.Archive = r.archive.stats()
	}
	durations := make([]float64, 0, len(out.Recent))
	ttfbs := make([]float64, 0, len(out.Recent))
	ttfts := make([]float64, 0, len(out.Recent))
	firstFrames := make([]float64, 0, len(out.Recent))
	firstContents := make([]float64, 0, len(out.Recent))
	var cacheIn, cacheRead int64
	var cacheSamples int
	var ctxUsedSum int64
	for _, e := range out.Recent {
		if e.CacheInputTokens > 0 {
			cacheSamples++
			cacheIn += int64(e.CacheInputTokens)
			cacheRead += int64(e.CacheReadTokens)
		}
		if e.ContextUsedTokens > 0 {
			ctxUsedSum += int64(e.ContextUsedTokens)
		}
		durations = append(durations, float64(e.DurationMs))
		if e.TTFBMs > 0 {
			ttfbs = append(ttfbs, float64(e.TTFBMs))
		}
		if e.TTFTMs > 0 {
			ttfts = append(ttfts, float64(e.TTFTMs))
		}
		if e.FirstFrameMs > 0 {
			firstFrames = append(firstFrames, float64(e.FirstFrameMs))
		}
		if e.FirstContentMs > 0 {
			firstContents = append(firstContents, float64(e.FirstContentMs))
		}
	}
	out.DurationP50Ms = percentileSorted(durations, 0.50)
	out.DurationP95Ms = percentileSorted(durations, 0.95)
	out.TTFBCount = len(ttfbs)
	out.TTFP50Ms = percentileSorted(ttfbs, 0.50)
	out.TTFP95Ms = percentileSorted(ttfbs, 0.95)
	out.TTFTSamples = len(ttfts)
	out.TTFTP50Ms = percentileSorted(ttfts, 0.50)
	out.TTFTP95Ms = percentileSorted(ttfts, 0.95)
	out.FirstFrameCount = len(firstFrames)
	out.FirstFrameP50Ms = percentileSorted(firstFrames, 0.50)
	out.FirstFrameP95Ms = percentileSorted(firstFrames, 0.95)
	out.FirstContentSamples = len(firstContents)
	out.FirstContentP50 = percentileSorted(firstContents, 0.50)
	out.FirstContentP95 = percentileSorted(firstContents, 0.95)
	out.CacheSamples = cacheSamples
	out.CacheInputTokens = cacheIn
	out.CacheReadTokens = cacheRead
	if cacheIn > 0 {
		out.CacheHitRate = float64(cacheRead) / float64(cacheIn)
	}
	if cacheSamples > 0 {
		out.ContextUsedAvg = float64(ctxUsedSum) / float64(cacheSamples)
	}
	return out
}

// percentileSorted sorts values in place and returns the nearest-rank
// percentile (0 for an empty slice).
func percentileSorted(vals []float64, q float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	sort.Float64s(vals)
	idx := int(math.Ceil(q*float64(len(vals)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(vals) {
		idx = len(vals) - 1
	}
	return vals[idx]
}

// ReadArchive returns recent archived events, newest first.
func (r *Recorder) ReadArchive(limit int, f Filter) ([]Event, error) {
	if r.archive == nil {
		return nil, ErrArchiveDisabled
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > defaultReadMax {
		limit = defaultReadMax
	}
	return r.archive.read(limit, f)
}

// ErrArchiveDisabled is returned when the archive is not configured.
var ErrArchiveDisabled = fmt.Errorf("request archive is not enabled")

// Close flushes and stops the archive.
func (r *Recorder) Close() {
	if r.archive != nil {
		r.archive.close()
	}
}

// MaskAccount renders an account for a log line: a short stable label that
// distinguishes accounts without recording the full identifier.
func MaskAccount(uid string) string {
	if uid == "" {
		return ""
	}
	if len(uid) <= 8 {
		return "…" + uid
	}
	return "…" + uid[len(uid)-8:]
}

// ---- archive ----------------------------------------------------------------

type archiveWriter struct {
	cfg   Config
	queue chan Event
	done  chan struct{}
	// finished is closed when the writer goroutine has drained and closed the
	// file, so Close can be synchronous: a process shutting down must not lose
	// the last lines it just accepted.
	finished chan struct{}

	dropped atomic.Uint64

	mu      sync.Mutex
	file    *os.File
	buf     *bufio.Writer
	curSize int64
	curDate string
	bytes   int64
	lastErr string
	closed  bool
}

func newArchiveWriter(cfg Config) *archiveWriter {
	if cfg.FileMaxBytes <= 0 {
		cfg.FileMaxBytes = defaultFileMax
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueue
	}
	w := &archiveWriter{
		cfg:      cfg,
		queue:    make(chan Event, cfg.QueueSize),
		done:     make(chan struct{}),
		finished: make(chan struct{}),
	}
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		w.setErr(err)
	}
	go w.run()
	return w
}

func (w *archiveWriter) enabled() bool { return w != nil }

// enqueue never blocks: a full queue means the disk cannot keep up, and the
// request path must not pay for that.
func (w *archiveWriter) enqueue(e Event) {
	select {
	case w.queue <- e:
	default:
		w.dropped.Add(1)
	}
}

func (w *archiveWriter) run() {
	defer close(w.finished)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case e := <-w.queue:
			w.writeEvent(e)
			// Flush when there is no backlog. Under load this batches, which
			// is the point of the buffer; when idle it keeps the file current
			// so an operator reading it sees what just happened rather than
			// what happened up to thirty seconds ago.
			if len(w.queue) == 0 {
				w.mu.Lock()
				w.flush()
				w.mu.Unlock()
			}
		case <-ticker.C:
			w.mu.Lock()
			w.flush()
			w.mu.Unlock()
			w.prune()
		case <-w.done:
			// Drain what is queued, then stop.
			for {
				select {
				case e := <-w.queue:
					w.writeEvent(e)
				default:
					w.mu.Lock()
					w.flush()
					w.closeFile()
					w.closed = true
					w.mu.Unlock()
					return
				}
			}
		}
	}
}

func (w *archiveWriter) writeEvent(e Event) {
	line, err := json.Marshal(e)
	if err != nil {
		w.setErr(err)
		return
	}
	line = append(line, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.file == nil || w.curSize >= w.cfg.FileMaxBytes || e.Time.Format("20060102") != w.curDate {
		if err := w.openFileLocked(e.Time, w.file != nil); err != nil {
			w.setErr(err)
			return
		}
	}
	n, err := w.buf.Write(line)
	if err != nil {
		w.setErr(err)
		return
	}
	w.curSize += int64(n)
	w.bytes += int64(n)
}

// openFileLocked rotates to a new file. Caller holds w.mu.
func (w *archiveWriter) openFileLocked(now time.Time, rotate bool) error {
	w.flush()
	w.closeFile()

	date := now.Format("20060102")
	w.curDate = date
	base := filepath.Join(w.cfg.Dir, fmt.Sprintf("requests-%s.jsonl", date))
	name := base
	if rotate {
		// Same-day rotation needs a distinct name; a counter is enough.
		for i := 1; i < 1000; i++ {
			cand := filepath.Join(w.cfg.Dir, fmt.Sprintf("requests-%s-%03d.jsonl", date, i))
			if _, err := os.Stat(cand); os.IsNotExist(err) {
				name = cand
				break
			}
		}
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.buf = bufio.NewWriterSize(f, 64<<10)
	w.curSize = info.Size()
	return nil
}

func (w *archiveWriter) flush() {
	if w.buf != nil {
		if err := w.buf.Flush(); err != nil {
			w.setErr(err)
		}
	}
}

func (w *archiveWriter) closeFile() {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
		w.buf = nil
	}
}

// prune enforces the retention window and the total byte cap.
func (w *archiveWriter) prune() {
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		w.setErr(err)
		return
	}
	type fileInfo struct {
		path string
		mod  time.Time
		size int64
	}
	var files []fileInfo
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "requests-") || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files = append(files, fileInfo{
			path: filepath.Join(w.cfg.Dir, e.Name()),
			mod:  info.ModTime(),
			size: info.Size(),
		})
		total += info.Size()
	}

	if w.cfg.RetentionDays > 0 {
		cutoff := time.Now().AddDate(0, 0, -w.cfg.RetentionDays)
		kept := files[:0]
		for _, f := range files {
			if f.mod.Before(cutoff) {
				if err := os.Remove(f.path); err == nil {
					total -= f.size
					continue
				}
			}
			kept = append(kept, f)
		}
		files = kept
	}

	if w.cfg.MaxBytes > 0 && total > w.cfg.MaxBytes {
		// Oldest first.
		sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
		for _, f := range files {
			if total <= w.cfg.MaxBytes {
				break
			}
			if err := os.Remove(f.path); err == nil {
				total -= f.size
			}
		}
	}
}

func (w *archiveWriter) stats() ArchiveStats {
	out := ArchiveStats{
		Enabled:       true,
		Dir:           w.cfg.Dir,
		DroppedWrites: w.dropped.Load(),
	}
	w.mu.Lock()
	out.LastError = w.lastErr
	// The currently open file is authoritative: on Windows a directory entry for
	// a file with buffered writes keeps reporting the size it had when opened,
	// which made this report zero bytes while lines were on disk.
	var openPath string
	var openSize int64
	if w.file != nil {
		openPath = w.file.Name()
		if info, err := w.file.Stat(); err == nil {
			openSize = info.Size()
		}
	}
	w.mu.Unlock()

	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "requests-") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		out.Files++
		path := filepath.Join(w.cfg.Dir, e.Name())
		if openPath != "" && path == openPath {
			out.Bytes += openSize
			continue
		}
		out.Bytes += info.Size()
	}
	return out
}

// read walks archive files newest first until it has limit matching events.
func (w *archiveWriter) read(limit int, f Filter) ([]Event, error) {
	w.mu.Lock()
	w.flush()
	w.mu.Unlock()

	paths, err := filepath.Glob(filepath.Join(w.cfg.Dir, archiveGlob))
	if err != nil {
		return nil, err
	}
	// Filenames sort chronologically because of the date component.
	sort.Sort(sort.Reverse(sort.StringSlice(paths)))

	out := make([]Event, 0, limit)
	for _, path := range paths {
		events, rerr := readFile(path, limit-len(out), f)
		if rerr != nil {
			continue // a corrupt file must not blank the whole view
		}
		out = append(out, events...)
		if len(out) >= limit {
			break
		}
	}
	// Newest first within the result too.
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func readFile(path string, want int, f Filter) ([]Event, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()

	var all []Event
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			continue
		}
		if f.match(e) {
			all = append(all, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	// Keep the newest `want` from this file.
	if len(all) > want {
		all = all[len(all)-want:]
	}
	return all, nil
}

func (f Filter) match(e Event) bool {
	if f.Outcome != "" && !containsFold(e.Outcome, f.Outcome) {
		return false
	}
	if f.Account != "" && !containsFold(e.Account, f.Account) {
		return false
	}
	if f.Model != "" && !containsFold(e.Model, f.Model) {
		return false
	}
	if f.ClientIP != "" && !containsFold(e.ClientIP, f.ClientIP) {
		return false
	}
	if f.UserAgent != "" && !containsFold(e.UserAgent, f.UserAgent) {
		return false
	}
	if !f.From.IsZero() && e.Time.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && e.Time.After(f.To) {
		return false
	}
	return true
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func (w *archiveWriter) setErr(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	w.lastErr = err.Error()
	w.mu.Unlock()
}

// close stops the writer and waits for it to finish.
//
// Synchronous on purpose: callers are process shutdown paths, and returning
// before the file is closed would drop the lines just accepted.
func (w *archiveWriter) close() {
	w.mu.Lock()
	already := w.closed
	w.mu.Unlock()
	if already {
		return
	}
	select {
	case <-w.done:
		// Close already requested by another caller.
	default:
		close(w.done)
	}
	select {
	case <-w.finished:
	case <-time.After(5 * time.Second):
		// A stuck writer must not hang shutdown.
	}
}
