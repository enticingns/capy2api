// Package devicetunnel implements Capy's device tunnel: the WebSocket a machine
// keeps open so Capy considers its device "online".
//
// Why this exists: a thread runs on a device, and Capy refuses to create one
// for a device with no client attached ("This device is offline"). Registering
// a device is not enough; something has to stay connected and answer the
// machine RPCs the agent sends. This package is that client, so the gateway can
// be its own device instead of depending on a desktop install.
//
// Wire protocol, recovered from the desktop's own behaviour and documented in
// docs/PROTOCOL.md §10:
//
//	dial wss://device-tunnel-production.cloud.capy.ai/tunnel
//	     Authorization: Bearer <capyd_ token>
//	→ {"type":"hello","contractVersion":2,"deviceId":...,"hostname":...}
//	← {"type":"session-config"}            reply workspaces-changed + ready
//	← {"type":"ping"}                      reply pong
//	← {"type":"open","streamId","path","headers"}
//	← binary: 4-byte big-endian streamId + body
//	← {"type":"close","streamId"}          request complete, answer it
//	→ {"type":"response","streamId","status","headers"}
//	→ binary: 4-byte big-endian streamId + body
//	→ {"type":"close","streamId"}
//
// The machine RPC itself arrives as a stream on /v1/invocations whose body is
// {"handler":..., "params":...}; the reply body is
// {"status":"succeeded","result":...} or {"status":"failed","error":{...}}.
package devicetunnel

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// DefaultURL is Capy's production tunnel endpoint.
const DefaultURL = "wss://device-tunnel-production.cloud.capy.ai/tunnel"

// ContractVersion is the protocol revision the desktop speaks.
const ContractVersion = 2

// Options configures a Runtime.
type Options struct {
	// URL overrides DefaultURL (tests).
	URL string
	// DeviceID and Token come from device enrollment.
	DeviceID string
	Token    string
	// Hostname, OS and Arch are what the device reports to Capy.
	Hostname string
	OS       string
	Arch     string
	// WorktreeBase is the only directory tree file handlers may touch.
	WorktreeBase string
	// WorktreeMaxBytes caps the total bytes stored under the quota root;
	// writes that would exceed it are refused. 0 disables the cap.
	WorktreeMaxBytes int64
	// WorktreeQuotaBase is the root measured against WorktreeMaxBytes. When
	// empty, WorktreeBase itself is measured (single-account/simple tests).
	WorktreeQuotaBase string
	// AllowBash enables the bash handler. It runs arbitrary commands as this
	// process's user, so it stays off unless explicitly enabled.
	AllowBash bool
	// ClientVersion is advertised in the hello frame.
	ClientVersion string
	// Logger receives connection lifecycle events. Optional.
	Logger *log.Logger
}

// Runtime holds one device's tunnel connection.
type Runtime struct {
	opts Options

	mu      sync.Mutex
	conn    *websocket.Conn
	ready   bool
	online  bool
	lastErr error
	// streams accumulates an in-flight request keyed by stream id.
	streams map[uint32]*stream
	// worktrees remembers worktree_ensure results so worktree_list can report
	// them back; the cloud polls worktree_list until the new thread's worktree
	// shows up, and an always-empty list stalls turn startup for seconds.
	worktrees map[string]worktreeRecord
	// readyCh is closed when Capy acknowledges the hello.
	readyCh   chan struct{}
	readyOnce sync.Once
}

type stream struct {
	path    string
	headers map[string]string
	body    []byte
}

type worktreeRecord struct {
	root         string
	createdJamID string
}

// frame is a decoded control frame.
type frame struct {
	Type       string            `json:"type"`
	StreamID   uint32            `json:"streamId"`
	Path       string            `json:"path"`
	Headers    map[string]string `json:"headers"`
	Status     int               `json:"status"`
	Workspaces []any             `json:"workspaces,omitempty"`
}

// New builds a Runtime.
func New(opts Options) *Runtime {
	if opts.URL == "" {
		opts.URL = DefaultURL
	}
	if opts.Hostname == "" {
		opts.Hostname = "capy2api"
	}
	if opts.OS == "" {
		opts.OS = "linux"
	}
	if opts.Arch == "" {
		opts.Arch = "x86_64"
	}
	if opts.ClientVersion == "" {
		opts.ClientVersion = "capy2api 0.1.0"
	}
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	return &Runtime{
		opts:      opts,
		streams:   map[uint32]*stream{},
		worktrees: map[string]worktreeRecord{},
		readyCh:   make(chan struct{}),
	}
}

// Online reports whether the tunnel is connected and acknowledged.
func (r *Runtime) Online() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.online
}

// LastError returns the most recent connection error, for the panel.
func (r *Runtime) LastError() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastErr == nil {
		return ""
	}
	return r.lastErr.Error()
}

// Run connects and serves until ctx is cancelled, reconnecting with backoff.
//
// A dropped tunnel makes the device offline from Capy's point of view, so this
// keeps retrying rather than giving up: the whole point is to stay present.
func (r *Runtime) Run(ctx context.Context) error {
	backoff := time.Second
	for {
		err := r.serveOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.setOffline(err)
		r.opts.Logger.Printf("device tunnel: disconnected (%v); retrying in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (r *Runtime) setOffline(err error) {
	r.mu.Lock()
	r.online = false
	r.ready = false
	r.lastErr = err
	r.conn = nil
	r.mu.Unlock()
	// A fresh run needs a fresh readiness signal.
	r.readyOnce = sync.Once{}
	r.mu.Lock()
	r.readyCh = make(chan struct{})
	r.mu.Unlock()
}

func (r *Runtime) serveOnce(ctx context.Context) error {
	if r.opts.Token == "" {
		return errors.New("no device token; enrol the device first")
	}
	hdr := make(map[string][]string)
	hdr["Authorization"] = []string{"Bearer " + r.opts.Token}

	r.opts.Logger.Printf("device tunnel: connecting to %s as %s", r.opts.URL, r.opts.DeviceID)

	// Bound the handshake: a stalled TCP or TLS connection would otherwise sit
	// here forever and the device would stay silently offline.
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, r.opts.URL, &websocket.DialOptions{
		HTTPHeader: hdr,
	})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial: %w (http %s)", err, resp.Status)
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.CloseNow()

	// Capy sends pings; allow a generous idle window but let the reader notice
	// a dead peer reasonably quickly.
	conn.SetReadLimit(8 << 20)

	r.mu.Lock()
	r.conn = conn
	r.mu.Unlock()

	if err := r.sendHello(ctx); err != nil {
		return err
	}

	// Read first, then judge readiness. Waiting for session-config before
	// entering the read loop deadlocks: that frame can only arrive through it.
	go func() {
		select {
		case <-r.readyCh:
		case <-time.After(20 * time.Second):
			r.opts.Logger.Printf("device tunnel: no session-config after 20s; still reading")
		case <-ctx.Done():
		}
	}()

	var readyOnce sync.Once
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		switch typ {
		case websocket.MessageText:
			if err := r.onControl(ctx, data); err != nil {
				return err
			}
			// onControl closes readyCh on session-config.
			select {
			case <-r.readyCh:
				readyOnce.Do(func() {
					r.mu.Lock()
					r.online = true
					r.lastErr = nil
					r.mu.Unlock()
					r.opts.Logger.Printf("device tunnel: online as %s (%s)", r.opts.Hostname, r.opts.DeviceID)
				})
			default:
			}
		case websocket.MessageBinary:
			r.onData(data)
		}
	}
}

func (r *Runtime) sendHello(ctx context.Context) error {
	return r.sendJSON(ctx, map[string]any{
		"type":            "hello",
		"contractVersion": ContractVersion,
		"deviceId":        r.opts.DeviceID,
		"hostname":        r.opts.Hostname,
		"os":              r.opts.OS,
		"arch":            r.opts.Arch,
		"workspaces":      []any{},
		"worktreeBase":    r.opts.WorktreeBase,
		"clientVersion":   r.opts.ClientVersion,
	})
}

func (r *Runtime) sendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	return conn.Write(ctx, websocket.MessageText, b)
}

func (r *Runtime) sendBinary(ctx context.Context, streamID uint32, body []byte) error {
	buf := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(buf[:4], streamID)
	copy(buf[4:], body)
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return errors.New("not connected")
	}
	return conn.Write(ctx, websocket.MessageBinary, buf)
}

// onControl handles one JSON frame.
func (r *Runtime) onControl(ctx context.Context, data []byte) error {
	var f frame
	if err := json.Unmarshal(data, &f); err != nil {
		r.opts.Logger.Printf("device tunnel: unparseable frame: %.200s", string(data))
		return nil // ignore unparseable noise rather than dropping the tunnel
	}
	if r.opts.Logger != nil && f.Type != "open" && f.Type != "close" {
		// session-config carries a bearer and a transfer secret; never echo a
		// frame body that might hold a credential.
		if f.Type == "session-config" {
			r.opts.Logger.Printf("device tunnel: <- session-config (credentials withheld)")
		} else {
			r.opts.Logger.Printf("device tunnel: <- %s %.120s", f.Type, string(data))
		}
	}
	switch f.Type {
	case "ping":
		return r.sendJSON(ctx, map[string]string{"type": "pong"})

	case "session-config":
		// Capy expects the workspace list to be re-announced, then readiness.
		if err := r.sendJSON(ctx, map[string]any{
			"type": "workspaces-changed", "workspaces": []any{},
		}); err != nil {
			return err
		}
		if err := r.sendJSON(ctx, map[string]string{"type": "ready"}); err != nil {
			return err
		}
		r.readyOnce.Do(func() { close(r.readyCh) })
		return nil

	case "open":
		r.mu.Lock()
		r.streams[f.StreamID] = &stream{path: f.Path, headers: f.Headers}
		r.mu.Unlock()
		return nil

	case "close":
		r.mu.Lock()
		st := r.streams[f.StreamID]
		delete(r.streams, f.StreamID)
		r.mu.Unlock()
		if st != nil {
			go r.answer(context.WithoutCancel(ctx), f.StreamID, st)
		}
		return nil
	}
	return nil
}

func (r *Runtime) onData(data []byte) {
	if len(data) < 4 {
		return
	}
	id := binary.BigEndian.Uint32(data[:4])
	body := data[4:]
	r.mu.Lock()
	if st := r.streams[id]; st != nil {
		st.body = append(st.body, body...)
	}
	r.mu.Unlock()
}

// answer runs the RPC for one completed request and writes the reply.
func (r *Runtime) answer(ctx context.Context, streamID uint32, st *stream) {
	out := r.dispatch(ctx, st)
	body, _ := json.Marshal(out)
	if err := r.sendJSON(ctx, map[string]any{
		"type": "response", "streamId": streamID, "status": 200,
		"headers": map[string]string{
			"content-type":   "application/json",
			"content-length": fmt.Sprint(len(body)),
		},
	}); err != nil {
		return
	}
	if err := r.sendBinary(ctx, streamID, body); err != nil {
		return
	}
	_ = r.sendJSON(ctx, map[string]any{"type": "close", "streamId": streamID})
}
