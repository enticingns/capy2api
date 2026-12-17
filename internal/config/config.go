// Package config loads and persists the capy2api gateway configuration.
//
// The layout intentionally mirrors the sibling workbuddy api2 gateway:
// a single config.json, env overrides, first-run generation with a random
// api_key printed once, and atomic writes.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is the on-disk configuration surface.
type Config struct {
	Listen  string `json:"listen"`
	APIKey  string `json:"api_key"`
	AuthDir string `json:"auth_dir"`
	DataDir string `json:"data_dir"`

	Server struct {
		ReadTimeout Duration `json:"read_timeout"`
		// MaxBodyMB caps the chat request body. Oversized bodies get an explicit
		// 413 instead of being silently truncated into a JSON parse error.
		MaxBodyMB int `json:"max_body_mb"`
		// HeartbeatInterval sends an SSE comment (`: keepalive`) while a stream
		// is waiting without output, so intermediaries and browser clients do not
		// time out a slow first token. 0 disables the heartbeat.
		HeartbeatInterval Duration `json:"heartbeat_interval"`
		// ReasoningAsContent falls back to the accumulated reasoning text as the
		// answer when a turn ends with neither content nor tool calls. It mirrors
		// workbuddy-manager's reasoning_as_content behaviour; turns that produced
		// any content or tool call are never modified.
		ReasoningAsContent bool `json:"reasoning_as_content"`
	} `json:"server"`

	Clerk struct {
		// FrontendAPI is Capy's Clerk instance origin.
		FrontendAPI string `json:"frontend_api"`
		// PublishableKey is Capy's live Clerk key.
		PublishableKey string `json:"publishable_key"`
		// Origin is the Electron custom scheme the desktop renderer runs
		// under. Clerk stamps it into the session token's `azp` claim, and the
		// business API rejects tokens without it. Verified 2026-12-01: the
		// token endpoint returns a 782-byte JWT only when this Origin is sent
		// alongside the __client cookie.
		Origin string `json:"origin"`
	} `json:"clerk"`

	API struct {
		// Base is the Capy business API origin.
		Base string `json:"base"`
		// Prefix is prepended to every business API path. Confirmed by capture:
		// all routes live under /app (e.g. /app/orgs/{org}/jams).
		Prefix string `json:"prefix"`
		// UserAgent mirrors the desktop client exactly.
		UserAgent string `json:"user_agent"`
		// ClientID is sent as x-capy-client-id. Left empty by default: the
		// upstream client mints a random id per process rather than baking one
		// machine's identifier into a shared config. Set it to pin a value.
		ClientID string `json:"client_id"`
		// ClientSurface is sent as x-capy-client-surface.
		ClientSurface string `json:"client_surface"`
		// ClientFeatures is sent as x-capy-client-features.
		ClientFeatures string `json:"client_features"`
		// Timezone is sent as x-capy-client-timezone.
		Timezone string `json:"timezone"`
	} `json:"api"`

	Pool struct {
		Strategy      string   `json:"strategy"`       // weighted_random | round_robin | sequential_exhaust
		MaxInFlight   int      `json:"max_in_flight"`  // per-account concurrent lease cap, 0 = unlimited
		SessionSticky bool     `json:"session_sticky"` // bind a chat session to the jam that served it
		StickyTTL     Duration `json:"sticky_ttl"`
		// QueueMax bounds how many callers may wait for a slot instead of
		// failing at once. 0 keeps the old fail-fast behaviour.
		QueueMax int `json:"queue_max"`
		// QueueTimeout bounds how long one caller may wait in that queue.
		QueueTimeout Duration `json:"queue_timeout"`
		// SessionMax bounds the sticky session table; oldest entries are evicted.
		SessionMax int `json:"session_max"`
		// Adaptive lets per-account concurrency and weights follow observed
		// success and latency instead of a static cap.
		Adaptive bool `json:"adaptive"`
		// DefaultSession is the legacy single-thread mode. It is only honoured
		// when ForceDefaultSession is also true: setting it alone used to fold
		// every conversation under one API key into one Capy jam.
		DefaultSession      string `json:"default_session"`
		ForceDefaultSession bool   `json:"force_default_session"`
		// StickyWait bounds how long a warm session waits for its bound account
		// when that account is only at its concurrency cap. Exhausting the wait
		// falls back to another account (which necessarily starts a fresh jam).
		// 0 keeps the old immediate fallback.
		StickyWait Duration `json:"sticky_wait_timeout"`
		// SessionPersist writes the sticky-session table to
		// <data_dir>/sessions.json so restarts do not discard warm jams.
		SessionPersist bool `json:"session_persist"`
	} `json:"pool"`

	Upstream struct {
		Timeout         Duration `json:"timeout"`
		HeaderTimeout   Duration `json:"header_timeout"`
		DefaultModel    string   `json:"default_model"`
		DefaultDelivery string   `json:"default_delivery"` // queue | steer | interrupt
		// ReasoningMode optionally pins Capy's per-message reasoning effort
		// (none|instant|minimal|low|medium|high|xhigh|max|persistent). Empty
		// leaves the model's own default in charge.
		ReasoningMode string `json:"reasoning_mode,omitempty"`
		// MaxPromptChars bounds what one fresh-thread transcript may send.
		// System/developer instructions are preserved; older history is dropped
		// first. Warm turns only send the newest input, so this rarely matters
		// after the first turn.
		MaxPromptChars int `json:"max_prompt_chars"`
		MaxRotate      int `json:"max_rotate"`
		// PollInterval is how often to re-read a jam's events while a turn runs.
		PollInterval Duration `json:"poll_interval"`
		// TurnTimeout bounds how long one chat completion may take end to end.
		TurnTimeout Duration `json:"turn_timeout"`
		// RequestTimeout bounds one HTTP completion from the client's side.
		//
		// TurnTimeout is the upstream's budget; this one is what the caller
		// waits. Without it a stuck turn leaves the client hanging for minutes
		// before the upstream gives up, and the client has usually timed out on
		// its own by then, so the error is never seen. Failing first with 504
		// and a readable message is more useful than a silent hang.
		RequestTimeout Duration `json:"request_timeout"`
		// PlainTextDirective prepends an instruction telling the model to answer
		// in text without using its own tools.
		//
		// Capy's models are agents that act on the device. This gateway only
		// returns text, so a turn spent on tool calls produces either a long
		// apology or nothing at all: measured, the same prompt took 68s with
		// tool attempts and 14s without. The directive is on by default because
		// the actions are invisible to the caller either way.
		PlainTextDirective bool `json:"plain_text_directive"`
		// FirstTokenTimeout cancels an attempt that has produced no event or
		// text for this long, so a stuck turn rotates to another account in
		// seconds instead of waiting for request_timeout.
		FirstTokenTimeout Duration `json:"first_token_timeout"`
		// FirstTokenByModel overrides FirstTokenTimeout per model id.
		FirstTokenByModel map[string]Duration `json:"first_token_by_model,omitempty"`
		// PollStallLimit ends an attempt after this many consecutive polls with
		// no new events before any assistant message. 0 disables the check.
		PollStallLimit int `json:"poll_stall_limit"`
		// SendVia selects how a warm turn posts its user message:
		// auto (default: public API when the account has an API key, with
		// safe fallback to the app API), public, or app.
		SendVia string `json:"send_via,omitempty"`
		// SystemChangeAction decides what happens when the system prompt changes
		// inside a bound session: rebuild (fresh jam, default), append (send the
		// new system text as a delta in the same jam), or ignore (legacy).
		SystemChangeAction string `json:"system_change_action,omitempty"`
		// CacheMetrics enables best-effort asynchronous usage/context collection
		// from the app API after each turn.
		CacheMetrics *bool `json:"cache_metrics,omitempty"`
		// CompactWarnTokens emits a warning (and metrics) once an observed
		// context grows past this many tokens. 0 disables.
		CompactWarnTokens int `json:"compact_warn_tokens,omitempty"`
		// CompactRotateTokens proactively starts a fresh jam once the observed
		// context reaches this many tokens. 0 disables (Capy auto-compacts at
		// its own threshold).
		CompactRotateTokens int `json:"compact_rotate_tokens,omitempty"`
		// PrewarmJams keeps up to N blank jams per account/model ready so a
		// fresh turn skips jam creation. 0 disables.
		PrewarmJams  int    `json:"prewarm_jams,omitempty"`
		PrewarmModel string `json:"prewarm_model,omitempty"`
	} `json:"upstream"`

	Models struct {
		// AdsOnly restricts the gateway to Capy's free models. The set is
		// discovered per account and refreshed periodically; see
		// upstream.ListFreeModels for the exact rule.
		AdsOnly bool `json:"ads_only"`
		// Allow is a manual override. When non-empty it replaces discovery
		// entirely: only these ids are served.
		Allow []string `json:"allow"`
		// Hidden filters the proxied catalog.
		Hidden []string `json:"hidden"`
		// AllowUnknown lets an id through even when the gateway would otherwise
		// restrict it. Off by default: keeping paid models out of reach is the
		// point.
		AllowUnknown bool `json:"allow_unknown"`
	} `json:"models"`

	// Log controls the request log.
	//
	// In-memory metrics are always collected. The JSONL archive is opt-in
	// because it writes to disk on the request path; when off, the panel still
	// shows counters and the recent ring.
	Log struct {
		// Archive writes one JSON line per finished request to <data_dir>/logs.
		// Only metadata is written: never prompts, completions or credentials.
		Archive bool `json:"archive"`
		// RetentionDays prunes archive files older than this. 0 keeps them.
		RetentionDays int `json:"retention_days"`
		// MaxMB caps total archive size; oldest files go first. 0 means no cap.
		MaxMB int `json:"max_mb"`
	} `json:"log"`

	// DeviceTunnel lets the gateway be its own Capy device.	//
	// Capy only runs a thread on a device that has a client attached to its
	// tunnel, so without this every account needs a desktop install on some
	// machine. With it the server holds the tunnel open itself.
	DeviceTunnel struct {
		// Enabled starts a tunnel for every account that has a device token.
		Enabled bool `json:"enabled"`
		// AllowBash exposes the bash RPC. It runs commands from a remote agent
		// as this service's user, so it is off by default and should stay off
		// unless the operator accepts that.
		AllowBash bool `json:"allow_bash"`
		// WorktreeBase is the directory tree file handlers may touch. Defaults
		// to <data_dir>/worktrees.
		WorktreeBase string `json:"worktree_base"`
		// RandomizeName gives each enrolled device a random hostname instead of
		// the machine's real one. On by default: otherwise every account shows
		// up under the same name, which is also needlessly identifying.
		RandomizeName bool `json:"randomize_name"`
		// WorktreeTTL removes per-device scratch entries older than this.
		WorktreeTTL Duration `json:"worktree_ttl"`
		// WorktreeMaxMB caps the total bytes the file RPCs may store; writes
		// beyond it are refused instead of filling the host disk. 0 = no cap.
		WorktreeMaxMB int `json:"worktree_max_mb"`
	} `json:"device_tunnel"`

	// Realtime controls the early token stream. When enabled, the gateway
	// opens Capy's realtime WebSocket in parallel with a turn and forwards the
	// message_user final answer as it is generated; the public SSE stream still
	// runs for authoritative completion and cursor tracking. Set enabled=false
	// to fall back to public-SSE-only streaming.
	Realtime struct {
		Enabled bool   `json:"enabled"`
		URL     string `json:"url"`
		// Persistent reuses one WebSocket per account for all subscribed jams
		// instead of dialing a fresh socket per request.
		Persistent *bool `json:"persistent,omitempty"`
	} `json:"realtime"`

	// CacheGeneration is an operator-controlled tag folded into the stable tool
	// directive. Bump it when prompt-affecting templates change outside this
	// process so cross-jam prompt cache generations stay distinguishable.
	CacheGeneration string `json:"cache_generation,omitempty"`

	// APIKeys are named downstream keys with optional per-key limits. The
	// legacy single api_key keeps working as the unnamed default identity.
	APIKeys []APIKeySpec `json:"api_keys,omitempty"`
}

// APIKeySpec is one named downstream credential.
type APIKeySpec struct {
	Name          string   `json:"name"`
	Key           string   `json:"key"`
	RPM           int      `json:"rpm,omitempty"`
	MaxConcurrent int      `json:"max_concurrent,omitempty"`
	Models        []string `json:"models,omitempty"`
	Disabled      bool     `json:"disabled,omitempty"`
}

// Defaults returns a config populated with values confirmed against the real
// Capy desktop client (v0.10.0).
func Defaults() *Config {
	c := &Config{}
	c.Listen = ":8791"
	c.AuthDir = "./auths"
	c.DataDir = "./data"
	c.Server.ReadTimeout = Duration(300 * time.Second)
	c.Server.MaxBodyMB = 32
	c.Server.HeartbeatInterval = Duration(10 * time.Second)
	c.Server.ReasoningAsContent = true
	c.Clerk.FrontendAPI = "https://clerk.capy.ai"
	c.Clerk.PublishableKey = "pk_live_Y2xlcmsuY2FweS5haSQ"
	c.Clerk.Origin = "capy://app"
	c.API.Base = "https://api.capy.ai"
	c.API.Prefix = "/app"
	c.API.UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Capy/0.10.0 Chrome/156.0.8078.80 Electron/45.2.3 Safari/537.36"
	c.API.ClientID = ""
	c.API.ClientSurface = "desktop"
	c.API.ClientFeatures = "message-edit,visual,ads-models"
	c.API.Timezone = "Asia/Shanghai"
	c.Pool.Strategy = "weighted_random"
	c.Pool.MaxInFlight = 2
	c.Pool.SessionSticky = true
	c.Pool.StickyTTL = Duration(30 * time.Minute)
	c.Pool.QueueMax = 32
	c.Pool.QueueTimeout = Duration(20 * time.Second)
	c.Pool.SessionMax = 2000
	c.Pool.Adaptive = true
	c.Pool.DefaultSession = ""
	c.Pool.ForceDefaultSession = false
	c.Pool.StickyWait = Duration(1500 * time.Millisecond)
	c.Pool.SessionPersist = true
	// Off by default: holding a device tunnel means answering a remote agent's
	// machine RPCs from this host, which an operator should opt into knowingly.
	c.DeviceTunnel.Enabled = false
	c.DeviceTunnel.AllowBash = false
	c.DeviceTunnel.RandomizeName = true
	c.DeviceTunnel.WorktreeTTL = Duration(24 * time.Hour)
	c.DeviceTunnel.WorktreeMaxMB = 1024
	// The archive is off by default: writing on the request path should be a
	// deliberate choice. Metrics work either way.
	c.Log.Archive = false
	c.Log.RetentionDays = 7
	c.Log.MaxMB = 64
	c.Upstream.Timeout = Duration(300 * time.Second)
	c.Upstream.HeaderTimeout = Duration(30 * time.Second)
	c.Upstream.DefaultDelivery = "queue"
	c.Upstream.ReasoningMode = ""
	c.Upstream.MaxPromptChars = 120000
	c.Upstream.MaxRotate = 3
	// On by default: the gateway returns text only, so a turn spent on tool
	// calls costs latency and yields nothing the caller can use.
	c.Upstream.PlainTextDirective = true
	// Shorter than the upstream turn budget so the caller gets a real error
	// rather than a connection that dies with the client's own timeout.
	c.Upstream.RequestTimeout = Duration(180 * time.Second)
	c.Upstream.PollInterval = Duration(1200 * time.Millisecond)
	c.Upstream.TurnTimeout = Duration(10 * time.Minute)
	c.Upstream.FirstTokenTimeout = Duration(45 * time.Second)
	c.Upstream.PollStallLimit = 24
	c.Upstream.SendVia = "app"
	c.Upstream.SystemChangeAction = "rebuild"
	cacheMetrics := true
	c.Upstream.CacheMetrics = &cacheMetrics
	c.Upstream.CompactWarnTokens = 300000
	c.Upstream.CompactRotateTokens = 0
	c.Upstream.PrewarmJams = 0
	// This gateway exists to expose Capy's free tiers, so the restriction is on
	// by default.
	c.Models.AdsOnly = true
	// Early token streaming through Capy's realtime gateway. On by default;
	// failures are non-fatal and fall back to the public SSE frame.
	c.Realtime.Enabled = true
	c.Realtime.URL = "wss://realtime-production.cloud.capy.ai/realtime"
	persistent := true
	c.Realtime.Persistent = &persistent
	return c
}

// Load reads path, applies env overrides, and returns the config. When the
// file is missing it is generated (first run) with a random api_key.
func Load(path string) (*Config, bool, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		c := Defaults()
		key, err := randomAPIKey()
		if err != nil {
			return nil, false, fmt.Errorf("generate api key: %w", err)
		}
		c.APIKey = key
		// Env overrides apply on first run too, so CAPY2API_* set before the
		// first boot take effect on the generated config.
		c.applyEnv()
		if err := c.Save(path); err != nil {
			return nil, false, err
		}
		fmt.Printf("capy2api: generated %s with a fresh api_key (printed once):\n  %s\n", path, key)
		return c, true, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	c := Defaults()
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", path, err)
	}
	c.applyEnv()
	return c, false, nil
}

// Save writes the config back to path.
//
// Exported so the panel can persist model-policy changes without a restart.
// The write is direct rather than tmp+rename because the file is small and a
// torn write only costs a rebuild from defaults; the auth directory, where a
// torn write would cost an account, uses the atomic path in internal/store.
func (c *Config) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// applyEnv overrides file config with CAPY2API_* env vars when set.
func (c *Config) applyEnv() {
	if v := os.Getenv("CAPY2API_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("CAPY2API_API_KEY"); v != "" {
		c.APIKey = v
	}
	if v := os.Getenv("CAPY2API_AUTH_DIR"); v != "" {
		c.AuthDir = v
	}
	if v := os.Getenv("CAPY2API_DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv("CAPY2API_API_BASE"); v != "" {
		c.API.Base = strings.TrimRight(v, "/")
	}
	if v := os.Getenv("CAPY2API_CLERK_FAPI"); v != "" {
		c.Clerk.FrontendAPI = strings.TrimRight(v, "/")
	}
	if v := os.Getenv("CAPY2API_CLIENT_ID"); v != "" {
		c.API.ClientID = v
	}
	if v := os.Getenv("CAPY2API_DEFAULT_MODEL"); v != "" {
		c.Upstream.DefaultModel = v
	}
	if v := os.Getenv("CAPY2API_UPSTREAM_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Upstream.Timeout = Duration(d)
		}
	}
	if v := os.Getenv("CAPY2API_MAX_IN_FLIGHT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.Pool.MaxInFlight = n
		}
	}
	if v := os.Getenv("CAPY2API_REALTIME"); v == "0" || v == "false" {
		c.Realtime.Enabled = false
	}
	if v := strings.TrimSpace(os.Getenv("CAPY2API_DEFAULT_SESSION")); v != "" {
		c.Pool.DefaultSession = v
	}
	if v := strings.TrimSpace(os.Getenv("CAPY2API_REASONING_MODE")); v != "" {
		c.Upstream.ReasoningMode = v
	}
	if v := os.Getenv("CAPY2API_MAX_PROMPT_CHARS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Upstream.MaxPromptChars = n
		}
	}
	if v := os.Getenv("CAPY2API_MAX_BODY_MB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Server.MaxBodyMB = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("CAPY2API_HEARTBEAT_INTERVAL")); v != "" {
		if v == "0" || v == "off" {
			c.Server.HeartbeatInterval = 0
		} else if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			c.Server.HeartbeatInterval = Duration(d)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("CAPY2API_REASONING_AS_CONTENT"))); v != "" {
		switch v {
		case "0", "false", "off":
			c.Server.ReasoningAsContent = false
		case "1", "true", "on":
			c.Server.ReasoningAsContent = true
		}
	}
}

func randomAPIKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-capy-" + hex.EncodeToString(b), nil
}
