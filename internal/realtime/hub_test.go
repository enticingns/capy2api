package realtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHubSubscribeMultiplexesAndReportsLoss(t *testing.T) {
	var subscribeCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			var msg struct {
				Type   string   `json:"type"`
				Scopes []string `json:"scopes"`
			}
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "auth":
				// accepted without ack
			case "subscribe":
				subscribeCount.Add(1)
				scope := ""
				if len(msg.Scopes) > 0 {
					scope = msg.Scopes[0]
				}
				ack, _ := json.Marshal(map[string]any{"type": "subscribed", "scopes": []string{scope}})
				_ = c.Write(context.Background(), websocket.MessageText, ack)
				delta, _ := json.Marshal(map[string]any{
					"type":  "delta",
					"jamId": "jam_1",
					"delta": map[string]any{"type": "llm-event", "event": map[string]any{"type": "text-delta", "text": "hi"}},
				})
				_ = c.Write(context.Background(), websocket.MessageText, delta)
			}
		}
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	hub := NewHub(wsURL, func(context.Context) (string, error) { return "jwt", nil })
	defer hub.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sub, err := hub.Subscribe(ctx, "jam_1")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case d := <-sub.Deltas():
		if d.JamID != "jam_1" {
			t.Fatalf("delta jam = %q", d.JamID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for delta")
	}
	// A second subscriber for the same jam reuses the existing subscription.
	sub2, err := hub.Subscribe(ctx, "jam_1")
	if err != nil {
		t.Fatalf("second subscribe: %v", err)
	}
	if subscribeCount.Load() != 1 {
		t.Fatalf("subscribe frames = %d, want 1", subscribeCount.Load())
	}
	stats := hub.Stats()
	if !stats.Connected || stats.Subscriptions != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	sub.Cancel()
	sub2.Cancel()
	select {
	case <-sub.Lost():
	default:
		t.Fatal("cancel did not close Lost channel")
	}
	if got := hub.Stats().Subscriptions; got != 0 {
		t.Fatalf("subscriptions after cancel = %d", got)
	}
}

func TestHubLostOnServerClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		// Read auth and subscribe, ack the scope, then close abruptly.
		for i := 0; i < 2; i++ {
			_, data, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if i == 1 {
				ack, _ := json.Marshal(map[string]any{"type": "subscribed", "scopes": []string{"jam:jam_x"}})
				_ = c.Write(context.Background(), websocket.MessageText, ack)
				_ = data
			}
		}
		c.CloseNow()
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	hub := NewHub(wsURL, func(context.Context) (string, error) { return "jwt", nil })
	defer hub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sub, err := hub.Subscribe(ctx, "jam_x")
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case <-sub.Lost():
	case <-time.After(time.Second):
		t.Fatal("subscription was not marked lost after socket close")
	}
	if hub.Stats().Connected {
		t.Fatal("hub still reports connected after socket close")
	}
}
