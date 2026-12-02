package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"capy2api/internal/pool"
	"capy2api/internal/publicapi"
	"capy2api/internal/upstream"
)

// chatRequest is the subset of the OpenAI chat completion request we consume.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	// User optionally carries a session key for stickiness. When absent the
	// gateway falls back to a hash of the first user message so a retried
	// conversation reuses the same thread.
	User string `json:"user,omitempty"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// textContent flattens an OpenAI message content (string or parts array).
func textContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			sb.WriteString(p.Text)
		}
		return sb.String()
	}
	return ""
}

// lastUserText returns the most recent user message text.
func lastUserText(msgs []chatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return textContent(msgs[i].Content)
		}
	}
	return ""
}

// chatSession binds a chat key to a Capy jam for stickiness.
type chatSession struct {
	jamID string
	orgID string
	uid   string
}

// handleChat is the main translation path.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	tr := traceFrom(r.Context())
	if !s.authorize(r) {
		if tr != nil {
			tr.setError("invalid_api_key")
		}
		writeErr(w, http.StatusUnauthorized, "invalid_api_key", "invalid api key")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	prompt := lastUserText(req.Messages)
	if strings.TrimSpace(prompt) == "" {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "no user message")
		return
	}
	model := req.Model
	if model == "" {
		model = s.cfg.Upstream.DefaultModel
	}
	if tr != nil {
		tr.setModel(model, req.Stream)
	}
	if !s.modelAllowed(r.Context(), model) {
		if tr != nil {
			tr.setError("model_not_allowed")
		}
		log.Printf("chat: rejected disallowed model %q", model)
		writeErr(w, http.StatusForbidden, "model_not_allowed",
			fmt.Sprintf("model %q is not served by this gateway; it only proxies the ad-supported free models", model))
		return
	}
	key := req.User
	if key == "" {
		key = promptKey(req.Messages)
	}

	if req.Stream {
		s.streamChat(w, r, &req, prompt, model, key)
		return
	}
	s.blockingChat(w, r, &req, prompt, model, key)
}

// promptKey derives a stable stickiness key from the earliest user message, so
// a client that never sends `user` still reuses its thread across turns.
func promptKey(msgs []chatMessage) string {
	for _, m := range msgs {
		if m.Role == "user" {
			t := textContent(m.Content)
			if t == "" {
				continue
			}
			if len(t) > 120 {
				t = t[:120]
			}
			return "auto:" + t
		}
	}
	return ""
}

// runExchange delivers the prompt to Capy and forwards assistant text.
//
// Flow:
//  1. resolve a session JWT (Clerk cookie+Origin exchange)
//  2. reuse the sticky jam when we have one, otherwise create a new jam whose
//     first message is the prompt
//  3. poll the jam's events, emitting assistant text as it appears
//
// Why polling rather than the NDJSON stream: for a freshly created jam the
// stream opens, replays an empty page and immediately sends an "end" frame.
// Treating that as "turn finished" returns an empty answer in ~4s while the
// agent is still starting. The desktop client polls events too, so this
// matches reality. Polling also survives proxy chains that break long-lived
// connections.
//
// Completion is decided by three signals, in order:
//   - a message_user block with state=final  -> that is the answer
//   - jam status becomes idle after the agent has produced events
//   - jam status becomes failed  -> surface the error
func (s *Server) runExchange(ctx context.Context, l *pool.Lease, key, prompt, model string, emit func(text string) error) error {
	acc := l.Acc
	jwt, err := s.auth.SessionJWT(ctx, acc.UID, acc.SessionID, acc.ClientJWT)
	if err != nil {
		return err
	}
	org := acc.DefaultOrg()
	if org == "" {
		return errors.New("account has no org")
	}

	var jamID string
	sess := s.sess.get(key)
	if sess != nil && sess.jamID != "" && sess.uid == acc.UID {
		jamID = sess.jamID
		if err := s.client.SendMessage(ctx, jwt, org, jamID, prompt, model, upstream.DeliveryQueue); err != nil {
			return err
		}
	} else {
		jam, err := s.client.CreateJam(ctx, jwt, org, acc.DeviceID, prompt, model)
		if err != nil {
			return err
		}
		jamID = jam.ID
		s.sess.put(key, &chatSession{jamID: jamID, orgID: org, uid: acc.UID})
	}

	// Prefer the documented public API when this account has an org API key:
	// it streams native SSE deltas (first byte well under a second) instead of
	// polling every couple of seconds. Accounts without a key keep the polling
	// path, so an un-migrated auths directory still works.
	if acc.APIKey != "" {
		err := s.streamViaPublic(ctx, acc.APIKey, jamID, emit)
		if err == nil {
			log.Printf("chat: jam=%s done via public SSE", jamID)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A broken/failed stream is not worth retrying through the slower path
		// unless it failed before producing anything.
		log.Printf("chat: jam=%s public SSE failed (%v); falling back to polling", jamID, err)
	}

	poll := s.cfg.Upstream.PollInterval.Std()
	if poll <= 0 {
		poll = 1200 * time.Millisecond
	}
	deadline := time.Now().Add(s.cfg.Upstream.TurnTimeout.Std())
	if s.cfg.Upstream.TurnTimeout <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}

	seen := map[string]bool{}
	sawAssistant := false
	iter := 0

	// Cross-event dedup for the two answer channels.
	//
	// Some models emit the answer as a type=="text" block first, then re-deliver
	// the same text through message_user on a following event. Emitting both
	// gives the client a doubled answer, so prose blocks are buffered and only
	// flushed if message_user never speaks during the turn.
	var proseBuf strings.Builder
	usedMessageUser := false

	for {
		iter++
		events, err := s.client.ListEvents(ctx, jwt, org, jamID, 50)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("chat: jam=%s poll#%d ListEvents: %v", jamID, iter, err)
			return err
		}
		newCount := 0
		for _, ev := range events {
			if ev.ID == "" || seen[ev.ID] {
				continue
			}
			seen[ev.ID] = true
			newCount++

			switch ev.Kind {
			case "assistant":
				var p upstream.AssistantPayload
				_ = json.Unmarshal(ev.Payload, &p)
				if p.Actor.Type != "agent" {
					continue
				}
				sawAssistant = true

				if txt, ok := upstream.ExtractMessageUserText(ev.Payload); ok && txt != "" {
					// Authoritative channel: drop any buffered prose copy.
					usedMessageUser = true
					proseBuf.Reset()
					if err := emit(txt); err != nil {
						return err
					}
				} else if prose := upstream.ExtractProseBlocks(ev.Payload); prose != "" {
					if !usedMessageUser {
						proseBuf.WriteString(prose)
					}
				}

				if upstream.IsFinalMessage(ev.Payload) {
					log.Printf("chat: jam=%s done after %d polls (message_user states=%v)",
						jamID, iter, upstream.MessageUserStates(ev.Payload))
					return nil
				}
			case "error":
				var ep upstream.ErrorPayload
				_ = json.Unmarshal(ev.Payload, &ep)
				if ep.Message != "" {
					log.Printf("chat: jam=%s error event code=%s", jamID, ep.Code)
					return fmt.Errorf("capy %s: %s", ep.Code, ep.Message)
				}
			case "control":
				var cp struct {
					Command struct {
						Type string `json:"type"`
					} `json:"command"`
				}
				_ = json.Unmarshal(ev.Payload, &cp)
				if cp.Command.Type == "stop" {
					log.Printf("chat: jam=%s stopped by control event", jamID)
					return s.flushProse(&proseBuf, usedMessageUser, emit)
				}
			}
		}

		// Decide whether the turn is over.
		st, stErr := s.client.GetJam(ctx, jwt, org, jamID)
		if stErr != nil {
			log.Printf("chat: jam=%s poll#%d GetJam: %v", jamID, iter, stErr)
		}
		status := ""
		if st != nil {
			status = st.Status
		}
		log.Printf("chat: jam=%s poll#%d events=%d new=%d status=%q sawAssistant=%v",
			jamID, iter, len(events), newCount, status, sawAssistant)

		if st != nil {
			switch status {
			case upstream.JamFailed:
				if sawAssistant {
					return s.flushProse(&proseBuf, usedMessageUser, emit)
				}
				return fmt.Errorf("capy run failed (status=%s)", status)
			case upstream.JamIdle:
				// Idle before we ever saw an agent turn means the run has not
				// started yet (the jam is created idle). Only treat idle as
				// completion once the agent has produced something.
				if sawAssistant {
					log.Printf("chat: jam=%s finished (idle after %d polls)", jamID, iter)
					return s.flushProse(&proseBuf, usedMessageUser, emit)
				}
			}
		}

		if time.Now().After(deadline) {
			if sawAssistant {
				return s.flushProse(&proseBuf, usedMessageUser, emit)
			}
			return errors.New("capy turn timed out with no output")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// errStopStream ends the SSE read loop early; it is not a failure.
var errStopStream = errors.New("stop stream")

// streamViaPublic relays the thread's native SSE stream from the public API,
// emitting text as it arrives.
//
// The public API authenticates with the account's org API key, so this path
// never touches the rotating session JWT. It returns an error before emitting
// anything when the stream is unusable, which lets the caller fall back to
// polling; once text has been emitted it returns nil, because a retry would
// duplicate output the client has already seen.
func (s *Server) streamViaPublic(ctx context.Context, apiKey, jamID string, emit func(string) error) error {
	pub := publicapi.New(s.cfg, apiKey)
	acc := publicapi.NewAccumulator()

	turn := s.cfg.Upstream.TurnTimeout.Std()
	if turn <= 0 {
		turn = 10 * time.Minute
	}
	turnCtx, cancel := context.WithTimeout(ctx, turn)
	defer cancel()

	emitted := 0
	err := pub.StreamThread(turnCtx, jamID, func(f publicapi.Frame) error {
		delta, ferr := acc.Frame(f)
		if ferr != nil {
			return ferr
		}
		if delta != "" {
			emitted++
			if e := emit(delta); e != nil {
				return e
			}
		}
		if acc.Done() {
			return errStopStream
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopStream) {
		if emitted > 0 {
			log.Printf("chat: jam=%s SSE ended with %v after %d chunks; keeping partial answer", jamID, err, emitted)
			return nil
		}
		return err
	}
	if acc.Err() != nil {
		return acc.Err()
	}
	if acc.Text() == "" {
		return fmt.Errorf("public stream produced no text")
	}
	return nil
}

// retryableUpstream reports whether a failed attempt is worth repeating on a
// different account.
//
// The case that motivated this: an account whose Capy device is not connected
// answers every jam creation with 400 "This device is offline". That is not a
// problem with the request, so another account usually succeeds. Deterministic
// failures (bad request, rejected credential) must not be retried, or a broken
// account would burn the whole rotation budget on every call.
func retryableUpstream(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"device is offline",
		"502", "503", "504",
		"timeout", "deadline exceeded", "connection reset", "connection refused",
		"no healthy",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// runWithRotation runs one exchange, moving to another account when the attempt
// fails for a reason that a different account could avoid.
//
// It returns how many times emit was called. Once anything has been emitted the
// answer is already on the wire, so a retry would duplicate text; in that case
// the error is returned as-is and the caller keeps the partial answer.
func (s *Server) runWithRotation(ctx context.Context, key, prompt, model string, emit func(string) error) (int, error) {
	tries := s.cfg.Upstream.MaxRotate
	if tries <= 0 {
		tries = 1
	}
	var (
		tried   []string
		lastErr error
	)
	for attempt := 0; attempt < tries; attempt++ {
		l, err := s.pool.Acquire(ctx, tried, "")
		if err != nil {
			if lastErr != nil {
				return 0, fmt.Errorf("%v (after %d account(s): %w)", lastErr, attempt, err)
			}
			return 0, err
		}
		uid := l.Acc.UID
		emitted := 0
		noteAccount(ctx, uid, attempt+1)

		err = s.runExchange(ctx, l, key, prompt, model, func(text string) error {
			emitted++
			return emit(text)
		})
		l.NoteResult(err)
		l.Release()

		if err == nil {
			return emitted, nil
		}
		lastErr = err
		if emitted > 0 || ctx.Err() != nil || !retryableUpstream(err) {
			return emitted, err
		}
		tried = append(tried, uid)
		log.Printf("chat: account %s failed (%v); rotating to another account", uid, err)
	}
	return 0, lastErr
}

// flushProse emits buffered text-block output when message_user never spoke
// during the turn. Without this, a model that only ever writes prose blocks
// would return an empty answer.
func (s *Server) flushProse(buf *strings.Builder, usedMessageUser bool, emit func(string) error) error {
	if usedMessageUser || buf.Len() == 0 {
		return nil
	}
	txt := buf.String()
	buf.Reset()
	return emit(txt)
}

// blockingChat aggregates the stream into a single non-streaming response.
func (s *Server) blockingChat(w http.ResponseWriter, r *http.Request, req *chatRequest, prompt, model, key string) {
	var sb strings.Builder
	_, err := s.runWithRotation(r.Context(), key, prompt, model, func(text string) error {
		sb.WriteString(text)
		return nil
	})
	if err != nil {
		log.Printf("chat: jam exchange failed (key=%q model=%q): %v", key, model, err)
	}
	if err != nil && sb.Len() == 0 {
		writeErr(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-capy-" + nowString(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": sb.String()},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":     0,
			"completion_tokens": 0,
			"total_tokens":      0,
		},
	})
}

// streamChat emits OpenAI chunk frames as assistant text arrives.
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *chatRequest, prompt, model, key string) {
	flusher, canFlush := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if canFlush {
		flusher.Flush()
	}

	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n\n"))
		if canFlush {
			flusher.Flush()
		}
	}

	id := "chatcmpl-capy-" + nowString()
	created := time.Now().Unix()
	chunk := func(content *string, finish *string) {
		delta := map[string]any{}
		if content != nil {
			delta["content"] = *content
		}
		send(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   req.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishOr(finish),
			}},
		})
	}

	// Initial role delta.
	send(map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   req.Model,
		"choices": []map[string]any{{
			"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil,
		}},
	})

	_, exErr := s.runWithRotation(r.Context(), key, prompt, model, func(text string) error {
		t := text
		chunk(&t, nil)
		return nil
	})
	if exErr != nil {
		log.Printf("chat stream: jam exchange failed (key=%q model=%q): %v", key, model, exErr)
	}
	stop := "stop"
	chunk(nil, &stop)
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	if canFlush {
		flusher.Flush()
	}
}

func finishOr(f *string) any {
	if f == nil {
		return nil
	}
	return *f
}

func strPtr(s string) *string { return &s }

func nowString() string {
	return strings.ReplaceAll(time.Now().UTC().Format("20060102150405.000000000"), ".", "")
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}

// authorize checks the Bearer api key (empty key = open).
func (s *Server) authorize(r *http.Request) bool {
	if s.cfg.APIKey == "" {
		return true
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	return auth[len(prefix):] == s.cfg.APIKey
}
