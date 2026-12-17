package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// ErrHubClosed is returned once a Hub has been shut down.
var ErrHubClosed = errors.New("realtime: hub closed")

type hubSub struct {
	id   int
	jam  string
	ch   chan Delta
	lost chan struct{}
	once sync.Once
	hub  *Hub
}

func (s *hubSub) markLost() { s.once.Do(func() { close(s.lost) }) }

// Deltas streams realtime delta messages for the subscribed jam.
func (s *hubSub) Deltas() <-chan Delta { return s.ch }

// Lost is closed when the subscription no longer receives data: the socket
// dropped, the hub closed, or Cancel was called.
func (s *hubSub) Lost() <-chan struct{} { return s.lost }

// Cancel removes the subscription.
func (s *hubSub) Cancel() { s.hub.unsubscribe(s) }

// Hub multiplexes one authenticated realtime WebSocket per account across many
// jam scopes and subscriptions. It dials lazily, reuses the socket across
// turns, and reports socket loss to every active subscriber.
type Hub struct {
	url   string
	token func(context.Context) (string, error)

	dialMu sync.Mutex

	mu         sync.Mutex
	conn       *Conn
	subs       map[string]map[int]*hubSub
	subscribed map[string]bool
	pending    map[string]map[int]chan error
	nextID     int
	closed     bool
	closedCh   chan struct{}
}

// NewHub builds a persistent realtime hub. token supplies a fresh Clerk
// session JWT whenever the transport needs to dial or redial.
func NewHub(url string, token func(context.Context) (string, error)) *Hub {
	return &Hub{
		url:        url,
		token:      token,
		subs:       map[string]map[int]*hubSub{},
		subscribed: map[string]bool{},
		pending:    map[string]map[int]chan error{},
		closedCh:   make(chan struct{}),
	}
}

// Subscribe ensures jamID is subscribed on the shared socket and returns a
// stream for its deltas. The subscribe ack is awaited so callers can safely
// post a message right after Subscribe returns without losing early deltas.
func (h *Hub) Subscribe(ctx context.Context, jamID string) (*hubSub, error) {
	if jamID == "" {
		return nil, errors.New("realtime: empty jam id")
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrHubClosed
	}
	h.nextID++
	sub := &hubSub{
		id:   h.nextID,
		jam:  jamID,
		ch:   make(chan Delta, 256),
		lost: make(chan struct{}),
		hub:  h,
	}
	if h.subs[jamID] == nil {
		h.subs[jamID] = map[int]*hubSub{}
	}
	h.subs[jamID][sub.id] = sub
	h.mu.Unlock()

	c, err := h.ensureConn(ctx)
	if err != nil {
		h.unsubscribe(sub)
		return nil, err
	}

	h.mu.Lock()
	if h.subscribed[jamID] {
		h.mu.Unlock()
		return sub, nil
	}
	waiterID := h.nextID + 1
	h.nextID++
	ack := make(chan error, 1)
	if h.pending[jamID] == nil {
		h.pending[jamID] = map[int]chan error{}
	}
	h.pending[jamID][waiterID] = ack
	h.mu.Unlock()

	if err := c.write(ctx, map[string]any{
		"type":   "subscribe",
		"scopes": []string{"jam:" + jamID},
	}); err != nil {
		h.failWaiter(jamID, waiterID, err)
		h.unsubscribe(sub)
		return nil, err
	}

	// A freshly allocated jam may not yet exist when the first subscription arrives.
	retry := time.AfterFunc(1300*time.Millisecond, func() {
		if ctx.Err() == nil {
			_ = c.write(ctx, map[string]any{"type": "subscribe", "scopes": []string{"jam:" + jamID}})
		}
	})
	defer retry.Stop()
	select {
	case aerr := <-ack:
		if aerr != nil {
			h.unsubscribe(sub)
			return nil, aerr
		}
		return sub, nil
	case <-ctx.Done():
		h.failWaiter(jamID, waiterID, ctx.Err())
		h.unsubscribe(sub)
		return nil, ctx.Err()
	case <-h.closedCh:
		h.unsubscribe(sub)
		return nil, ErrHubClosed
	}
}

func (h *Hub) failWaiter(jamID string, id int, err error) {
	h.mu.Lock()
	var ack chan error
	if waiters := h.pending[jamID]; waiters != nil {
		ack = waiters[id]
		delete(waiters, id)
		if len(waiters) == 0 {
			delete(h.pending, jamID)
		}
	}
	h.mu.Unlock()
	if ack != nil {
		select {
		case ack <- err:
		default:
		}
	}
}

func (h *Hub) unsubscribe(sub *hubSub) {
	h.mu.Lock()
	if m := h.subs[sub.jam]; m != nil {
		delete(m, sub.id)
		if len(m) == 0 {
			delete(h.subs, sub.jam)
		}
	}
	h.mu.Unlock()
	sub.markLost()
}

func (h *Hub) ensureConn(ctx context.Context) (*Conn, error) {
	h.dialMu.Lock()
	defer h.dialMu.Unlock()

	h.mu.Lock()
	c := h.conn
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return nil, ErrHubClosed
	}
	if c != nil {
		return c, nil
	}
	jwt, err := h.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("realtime token: %w", err)
	}
	c, err = Dial(ctx, h.url, jwt)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		c.Close()
		return nil, ErrHubClosed
	}
	h.conn = c
	h.subscribed = map[string]bool{}
	h.mu.Unlock()
	go h.readLoop(c)
	return c, nil
}

func (h *Hub) readLoop(c *Conn) {
	for {
		typ, data, err := c.conn.Read(context.Background())
		if err != nil {
			h.connLost(c)
			return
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
			h.handleSubscribed(msg.Scopes)
		case "delta":
			if msg.JamID == "" || len(msg.Delta) == 0 {
				continue
			}
			var d Delta
			if err := json.Unmarshal(msg.Delta, &d); err != nil {
				continue
			}
			d.JamID = msg.JamID
			h.handleSubscribed([]string{"jam:" + msg.JamID})
			h.dispatch(d)
		}
	}
}

func (h *Hub) handleSubscribed(scopes []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, scope := range scopes {
		const prefix = "jam:"
		if len(scope) <= len(prefix) || scope[:len(prefix)] != prefix {
			continue
		}
		jamID := scope[len(prefix):]
		h.subscribed[jamID] = true
		for id, ack := range h.pending[jamID] {
			select {
			case ack <- nil:
			default:
			}
			delete(h.pending[jamID], id)
		}
		delete(h.pending, jamID)
	}
}

func (h *Hub) dispatch(d Delta) {
	h.mu.Lock()
	var targets []*hubSub
	for _, sub := range h.subs[d.JamID] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()
	for _, sub := range targets {
		select {
		case sub.ch <- d:
		case <-sub.lost:
		case <-h.closedCh:
			return
		}
	}
}

func (h *Hub) connLost(c *Conn) {
	h.mu.Lock()
	if h.conn != c {
		h.mu.Unlock()
		return
	}
	h.conn = nil
	h.subscribed = map[string]bool{}
	pending := h.pending
	h.pending = map[string]map[int]chan error{}
	var subs []*hubSub
	for _, m := range h.subs {
		for _, sub := range m {
			subs = append(subs, sub)
		}
	}
	h.subs = map[string]map[int]*hubSub{}
	h.mu.Unlock()

	lostErr := errors.New("realtime: connection lost")
	for _, waiters := range pending {
		for _, ack := range waiters {
			select {
			case ack <- lostErr:
			default:
			}
		}
	}
	for _, sub := range subs {
		sub.markLost()
	}
	c.Close()
}

// HubStats is a point-in-time snapshot for status reporting.
type HubStats struct {
	Connected     bool `json:"connected"`
	Subscriptions int  `json:"subscriptions"`
}

// Stats reports whether the hub currently holds a socket and how many jam
// subscriptions are attached to it.
func (h *Hub) Stats() HubStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.subs {
		n += len(m)
	}
	return HubStats{Connected: h.conn != nil, Subscriptions: n}
}

// Close shuts the hub and its socket, failing all active subscriptions.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	close(h.closedCh)
	c := h.conn
	h.conn = nil
	var subs []*hubSub
	for _, m := range h.subs {
		for _, sub := range m {
			subs = append(subs, sub)
		}
	}
	h.subs = map[string]map[int]*hubSub{}
	h.mu.Unlock()
	if c != nil {
		c.Close()
	}
	for _, sub := range subs {
		sub.markLost()
	}
}
