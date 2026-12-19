// Package channel connects chat platforms to the gateway so the same models
// can be used from Feishu or Telegram instead of an API client.
//
// Two connectors are implemented:
//
//   - Telegram: long polling. No public endpoint is needed — the bot calls out.
//   - Feishu (Lark): event callback over HTTP. The route is served by the
//     gateway itself, so it needs a public hostname (the one it already has).
//
// Both share the same shape: a chat id becomes the session key (so a chat keeps
// one Capy thread), the message text goes through the same completion path the
// API uses, and the answer is posted back.
package channel

import (
	"context"
	"net/http"
	"strings"

	"capy2api/internal/config"
)

// ChatFunc runs one completion and returns the assistant text.
type ChatFunc func(ctx context.Context, model, sessionKey, system, user string) (string, error)

// Manager owns the enabled channel connectors.
type Manager struct {
	cfg *config.Config
	tg  *telegram
	fs  *feishu
}

// New builds a manager from config. A channel whose credentials are missing is
// skipped rather than started in a broken state.
func New(cfg *config.Config, chat ChatFunc) *Manager {
	m := &Manager{cfg: cfg}
	if c := cfg.Channels.Telegram; c.Enabled && strings.TrimSpace(c.Token) != "" {
		m.tg = newTelegram(c, chat)
	}
	if c := cfg.Channels.Feishu; c.Enabled && strings.TrimSpace(c.AppID) != "" && strings.TrimSpace(c.AppSecret) != "" {
		m.fs = newFeishu(c, chat)
	}
	return m
}

// Start launches the connectors that poll. Feishu is event-driven and only
// needs its route registered (see FeishuHandler).
func (m *Manager) Start(ctx context.Context) {
	if m.tg != nil {
		go m.tg.run(ctx)
	}
	if m.fs != nil {
		go m.fs.warmToken(ctx)
	}
}

// FeishuHandler serves the Feishu event callback.
func (m *Manager) FeishuHandler(w http.ResponseWriter, r *http.Request) {
	if m.fs == nil {
		http.NotFound(w, r)
		return
	}
	m.fs.handle(w, r)
}

// Status reports which channels are configured.
func (m *Manager) Status() map[string]any {
	return map[string]any{
		"telegram": map[string]any{
			"enabled": m.tg != nil,
		},
		"feishu": map[string]any{
			"enabled": m.fs != nil,
		},
	}
}

// allowed reports whether a chat id is permitted. An empty list allows all.
func allowed(list []string, id string) bool {
	if len(list) == 0 {
		return true
	}
	for _, a := range list {
		if strings.TrimSpace(a) == id {
			return true
		}
	}
	return false
}
