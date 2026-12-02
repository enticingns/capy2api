package devicetunnel

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"capy2api/internal/config"
	"capy2api/internal/store"
)

// Manager keeps one tunnel per enrolled device.
//
// Each account is a separate Capy identity, so each needs its own device and
// its own tunnel connection; they cannot share credentials. The manager starts
// them when the gateway boots and after an account gains a device, and reports
// per-account status back to the panel.
type Manager struct {
	cfg *config.Config

	// base is the process-lifetime context the tunnels run under. It must not
	// be an HTTP request context: a request context is cancelled as soon as the
	// handler returns, which would tear the tunnel down milliseconds after the
	// operator clicked "bind device".
	base context.Context

	mu       sync.Mutex
	runtimes map[string]*Runtime
	cancels  map[string]context.CancelFunc
	online   map[string]bool
	lastErr  map[string]string
}

// NewManager builds a manager.
func NewManager(cfg *config.Config) *Manager {
	return &Manager{
		cfg:      cfg,
		base:     context.Background(),
		runtimes: map[string]*Runtime{},
		cancels:  map[string]context.CancelFunc{},
		online:   map[string]bool{},
		lastErr:  map[string]string{},
	}
}

// Enabled reports whether the tunnel feature is on.
func (m *Manager) Enabled() bool { return m.cfg.DeviceTunnel.Enabled }

// worktreeBase resolves the sandbox root, defaulting under the data dir.
func (m *Manager) worktreeBase() string {
	if v := strings.TrimSpace(m.cfg.DeviceTunnel.WorktreeBase); v != "" {
		return v
	}
	return filepath.Join(m.cfg.DataDir, "worktrees")
}

// Start brings up tunnels for every account that has a device token.
func (m *Manager) Start(ctx context.Context, accounts []*store.Account) {
	if !m.Enabled() {
		return
	}
	if ctx != nil {
		m.mu.Lock()
		m.base = ctx
		m.mu.Unlock()
	}
	for _, a := range accounts {
		if a.DeviceToken == "" || a.DeviceID == "" {
			continue
		}
		m.startOne(m.base, a)
	}
}

// Ensure starts (or restarts) the tunnel for one account, so the panel can turn
// a freshly enrolled device online without a restart.
//
// It deliberately takes no context: the caller is an HTTP handler whose context
// dies with the response, and the tunnel has to outlive it.
func (m *Manager) Ensure(a *store.Account) {
	if !m.Enabled() || a.DeviceToken == "" {
		return
	}
	m.mu.Lock()
	cancel := m.cancels[a.UID]
	base := m.base
	m.mu.Unlock()
	if cancel != nil {
		cancel() // restart with the credentials we just obtained
	}
	m.startOne(base, a)
}

// StopOne tears down one account's tunnel (used after removal).
func (m *Manager) StopOne(uid string) {
	m.mu.Lock()
	cancel := m.cancels[uid]
	delete(m.cancels, uid)
	delete(m.runtimes, uid)
	delete(m.online, uid)
	delete(m.lastErr, uid)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Stop tears everything down.
func (m *Manager) Stop() {
	m.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(m.cancels))
	for _, c := range m.cancels {
		cancels = append(cancels, c)
	}
	m.cancels = map[string]context.CancelFunc{}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (m *Manager) startOne(parent context.Context, a *store.Account) {
	ctx, cancel := context.WithCancel(parent)
	host := a.DeviceName
	if host == "" {
		host, _ = os.Hostname()
	}
	rt := New(Options{
		DeviceID:     a.DeviceID,
		Token:        a.DeviceToken,
		Hostname:     host,
		OS:           deviceOS(),
		Arch:         deviceArch(),
		WorktreeBase: filepath.Join(m.worktreeBase(), sanitize(a.UID)),
		AllowBash:    m.cfg.DeviceTunnel.AllowBash,
		Logger:       log.Default(),
	})

	m.mu.Lock()
	m.runtimes[a.UID] = rt
	m.cancels[a.UID] = cancel
	m.mu.Unlock()

	go func() {
		err := rt.Run(ctx)
		m.mu.Lock()
		m.online[a.UID] = false
		if err != nil && ctx.Err() == nil {
			m.lastErr[a.UID] = err.Error()
		}
		m.mu.Unlock()
	}()

	// Mirror liveness into the manager so the panel does not have to poke the
	// runtime on every request.
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.mu.Lock()
				m.online[a.UID] = rt.Online()
				m.lastErr[a.UID] = rt.LastError()
				m.mu.Unlock()
			}
		}
	}()
}

// Status reports tunnel state for one account.
func (m *Manager) Status(uid string) (online bool, lastErr string, enabled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.online[uid], m.lastErr[uid], m.Enabled()
}

// deviceOS and deviceArch mirror the values Capy expects in the hello frame.
func deviceOS() string { return "linux" }

func deviceArch() string {
	switch os.Getenv("GOARCH") {
	case "arm64":
		return "arm64"
	}
	return "x86_64"
}

func sanitize(s string) string {
	out := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_':
			return r
		}
		return '_'
	}, s)
	if out == "" {
		return "device"
	}
	return out
}
