// Package realtime is a small client for Capy's realtime WebSocket gateway.
//
// The public REST/SSE API only delivers an assistant message once the whole
// turn has been generated (a single "assistant" frame). The desktop app uses
// this gateway instead: it receives LLM deltas as the model produces tokens,
// including the streaming JSON arguments of the message_user tool call that
// carries the final answer. Subscribing to a thread's jam scope therefore lets
// the gateway forward text before the public SSE frame would arrive.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"capy2api/internal/netutil"
)

// Conn is one authenticated realtime WebSocket connection.
type Conn struct {
	conn *websocket.Conn
	wmu  sync.Mutex
	// pending holds deltas read while waiting for a subscribe ack, so Watch
	// replays them instead of dropping the first token.
	pending []Delta
}

// Dial opens the realtime gateway and authenticates with a Clerk session JWT.
func Dial(ctx context.Context, url, jwt string) (*Conn, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("realtime: empty url")
	}
	httpClient := &http.Client{Transport: netutil.NewTransport(30 * time.Second)}
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: httpClient})
	if err != nil {
		return nil, fmt.Errorf("realtime dial: %w", err)
	}
	c.SetReadLimit(4 << 20)
	conn := &Conn{conn: c}
	if err := conn.write(ctx, map[string]any{"type": "auth", "token": jwt}); err != nil {
		_ = c.CloseNow()
		return nil, fmt.Errorf("realtime auth: %w", err)
	}
	return conn, nil
}

// SubscribeJam subscribes to a jam scope. Deltas for the jam start arriving on
// the read loop once the server processes the subscription.
func (c *Conn) SubscribeJam(ctx context.Context, jamID string) error {
	if jamID == "" {
		return errors.New("realtime: empty jam id")
	}
	return c.write(ctx, map[string]any{
		"type":   "subscribe",
		"scopes": []string{"jam:" + jamID},
	})
}

// SubscribeJamAndWait writes the subscription and waits for the gateway's
// "subscribed" ack for the jam scope. Deltas that race ahead of the ack are
// buffered for Watch. This closes the race where SendMessage starts the turn
// before the scope is active and the first reasoning delta is lost.
func (c *Conn) SubscribeJamAndWait(ctx context.Context, jamID string) error {
	if err := c.SubscribeJam(ctx, jamID); err != nil {
		return err
	}
	scope := "jam:" + jamID
	for {
		typ, data, err := c.conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg serverMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "subscribed":
			for _, s := range msg.Scopes {
				if s == scope {
					return nil
				}
			}
		case "delta":
			if msg.JamID != jamID || len(msg.Delta) == 0 {
				continue
			}
			var d Delta
			if err := json.Unmarshal(msg.Delta, &d); err == nil {
				d.JamID = msg.JamID
				c.pending = append(c.pending, d)
			}
		}
	}
}

func (c *Conn) write(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.conn.Write(ctx, websocket.MessageText, b)
}

// Close closes the underlying connection. Safe to call more than once.
func (c *Conn) Close() {
	if c == nil || c.conn == nil {
		return
	}
	_ = c.conn.Close(websocket.StatusNormalClosure, "")
}

// Delta is the subset of realtime server messages this gateway consumes.
type Delta struct {
	JamID string `json:"jamId"`
	Type  string `json:"type"` // turn-start, turn-end, run-end, llm-event, ...
	// Event carries the llm-event payload.
	Event struct {
		Type  string          `json:"type"` // step-start, text-delta, tool-input-delta, tool-call...
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Text  string          `json:"text"`
		Input json.RawMessage `json:"input"`
	} `json:"event"`
	Outcome string `json:"outcome"`
	EventID string `json:"eventId"`
	Status  string `json:"status"`
}

type serverMessage struct {
	Type   string          `json:"type"`
	JamID  string          `json:"jamId"`
	Delta  json.RawMessage `json:"delta"`
	Scopes []string        `json:"scopes"`
}

// Watch reads delta messages for jamID until ctx is cancelled or the socket
// closes. hint/subscribed/pong messages are ignored.
func (c *Conn) Watch(ctx context.Context, jamID string, onDelta func(Delta) error) error {
	stopClose := context.AfterFunc(ctx, func() { _ = c.conn.CloseNow() })
	defer stopClose()
	for _, d := range c.pending {
		if d.JamID == jamID {
			if err := onDelta(d); err != nil {
				return err
			}
		}
	}
	c.pending = nil
	for {
		typ, data, err := c.conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg serverMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.Type != "delta" || msg.JamID != jamID || len(msg.Delta) == 0 {
			continue
		}
		var d Delta
		if err := json.Unmarshal(msg.Delta, &d); err != nil {
			continue
		}
		d.JamID = msg.JamID
		if err := onDelta(d); err != nil {
			return err
		}
	}
}
