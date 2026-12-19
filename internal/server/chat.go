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
	// Tools carries the client's tool definitions. Capy's models have no
	// native tool-call channel, so the gateway bridges them through the prompt:
	// see tools.go for the protocol and the parser.
	Tools json.RawMessage `json:"tools"`
	// ToolChoice is honoured only for "none", which suppresses tool calling
	// for the turn.
	ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
	// toolCalls collects the model's native tool_use blocks during the turn,
	// to be returned as OpenAI tool_calls. Not part of the JSON body.
	toolCalls []toolCall
	// User optionally carries a session key for stickiness. When absent the
	// gateway falls back to a hash of the first user message so a retried
	// conversation reuses the same thread.
	User string `json:"user,omitempty"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// ToolCalls is set on an assistant message that asked for tools.
	ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
	// ToolCallID and Name are set on a "tool" message carrying a result.
	ToolCallID string `json:"tool_call_id,omitempty"`
	Name       string `json:"name,omitempty"`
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

// maxPromptChars bounds what we forward upstream.
//
// An agent client sends a long system prompt plus its whole conversation on
// every turn. Capy's jam API takes one message, so all of it has to be folded
// into a single string; without a cap a long session would eventually exceed
// whatever the upstream accepts and fail in a way that looks like a model
// problem. The tail is what matters, so the head is dropped.
const maxPromptChars = 32000

// plainTextInstruction is prepended when Upstream.PlainTextDirective is on.
//
// Capy's models run as agents on the device. This gateway forwards text only,
// so anything the agent does with its tools is invisible to the caller: the
// turn just takes longer and sometimes ends with no text at all. Telling the
// model to answer directly turns a 68-second tool loop into a 14-second answer
// for the same prompt.
const plainTextInstruction = "Answer in text only. Do not call tools, run commands, " +
	"or read or write files. If you need more information to answer, say what you need " +
	"instead of trying to fetch it."

// directive returns the instruction to prepend, or "" when disabled.
func (s *Server) directive() string {
	if s.cfg.Upstream.PlainTextDirective {
		return plainTextInstruction
	}
	return ""
}

// isServerDevice reports whether this gateway is the account's Capy device:
// its own device tunnel is connected, so the model's tools run on this host.
func (s *Server) isServerDevice(uid string) bool {
	if s.tunnels == nil || uid == "" {
		return false
	}
	on, _, _ := s.tunnels.Status(uid)
	return on
}

// directiveFor picks the instruction for one request.
//
// The plain-text directive exists because Capy's models are agent models: left
// alone they spend the turn on their own device tools. It is dropped when the
// tools are usable — either the client sent tools (their calls are surfaced
// back as OpenAI tool_calls) or this gateway is the device (the tools run on
// this host and the client just wants the result).
func (s *Server) directiveFor(req *chatRequest, uid string) string {
	if s.isServerDevice(uid) {
		return ""
	}
	if len(req.toolDefs()) > 0 {
		return ""
	}
	return s.directive()
}

// messageBody renders one message as text for the prompt.
//
// Tool traffic has no native channel, so it travels as prose: an assistant
// turn that called tools becomes "Assistant: called bash({...})", and a tool
// result becomes "Tool result (bash): ...". Without this the model would see
// the calls vanish and the results as an unattributed blob.
func messageBody(m chatMessage) string {
	body := strings.TrimSpace(textContent(m.Content))
	if calls := assistantCallsText(m.ToolCalls); calls != "" {
		if body != "" {
			return body + "\n" + calls
		}
		return calls
	}
	return body
}

// messageLabel is the speaker prefix used in the transcript.
func messageLabel(m chatMessage) string {
	switch m.Role {
	case "system", "developer":
		return "System: "
	case "assistant":
		return "Assistant: "
	case "user":
		return "User: "
	case "tool":
		if m.Name != "" {
			return "Tool result (" + m.Name + "): "
		}
		return "Tool result: "
	default:
		// Tool results and anything unrecognised still carry information;
		// label them rather than silently discarding the turn.
		return m.Role + ": "
	}
}

// systemText joins every system message, which is where an agent client puts
// its instructions.
//
// These used to be dropped entirely: only the last user message reached Capy,
// so the model never saw the rules it was being asked to follow and answered
// as a general assistant. That is the difference between "the model ignored my
// instructions" and "the instructions were never sent".
func systemText(msgs []chatMessage) string {
	var parts []string
	for _, m := range msgs {
		if m.Role != "system" && m.Role != "developer" {
			continue
		}
		if s := strings.TrimSpace(textContent(m.Content)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n")
}

// transcriptFor renders the whole conversation into the single message a fresh
// Capy thread starts from.
//
// A new thread has no memory, so dropping the history would make a client that
// resends its conversation lose everything before the last user message.
func transcriptFor(msgs []chatMessage, directive string) string {
	var b strings.Builder
	if directive != "" {
		b.WriteString(directive)
		b.WriteString("\n\n")
	}
	for _, m := range msgs {
		body := messageBody(m)
		if body == "" {
			continue
		}
		b.WriteString(messageLabel(m))
		b.WriteString(body)
		b.WriteString("\n\n")
	}
	return clampPrompt(strings.TrimSpace(b.String()))
}

// trailingTurn renders what arrived after the last assistant message: the new
// user message, or the tool results that came back.
//
// A reused Capy thread already holds the earlier turns, so only this tail is
// sent. Tool results are the tail after a tool call, and reading only the last
// user message would resend the original question instead.
func trailingTurn(msgs []chatMessage) string {
	start := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			start = i + 1
			break
		}
	}
	tail := msgs[start:]
	if len(tail) == 1 && tail[0].Role == "user" {
		return strings.TrimSpace(textContent(tail[0].Content))
	}
	var b strings.Builder
	for _, m := range tail {
		body := messageBody(m)
		if body == "" {
			continue
		}
		b.WriteString(messageLabel(m))
		b.WriteString(body)
		b.WriteString("\n\n")
	}
	return strings.TrimSpace(b.String())
}

// latestTurn renders the system prompt plus the newest turn, for a thread that
// already remembers the earlier turns.
//
// Resending the full history here would duplicate context the thread already
// has: more tokens, and a model that reads the conversation twice.
func latestTurn(msgs []chatMessage, directive string) string {
	last := trailingTurn(msgs)
	if last == "" {
		last = strings.TrimSpace(lastUserText(msgs))
	}
	sys := systemText(msgs)
	var parts []string
	for _, p := range []string{directive, sys, last} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return clampPrompt(strings.Join(parts, "\n\n"))
}

// clampPrompt keeps the tail of an over-long prompt.
func clampPrompt(s string) string {
	if len(s) <= maxPromptChars {
		return s
	}
	cut := len(s) - maxPromptChars
	// Do not start mid-rune.
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return "…(earlier context truncated)\n\n" + s[cut:]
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
		tr.setHadTools(hasTools(req.Tools))
	}
	if hasTools(req.Tools) {
		// The model's own tool_use blocks are surfaced back as OpenAI
		// tool_calls; see tools.go.
		log.Printf("chat: request carries tools; surfacing native tool_use as tool_calls")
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

	// Bound the whole completion from the caller's point of view. A turn that
	// stops making progress upstream would otherwise hold the connection until
	// the upstream budget runs out, long after any client has given up.
	ctx := r.Context()
	if d := s.cfg.Upstream.RequestTimeout.Std(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
		r = r.WithContext(ctx)
	}

	if req.Stream {
		s.streamChat(w, r, &req, model, key)
		return
	}
	s.blockingChat(w, r, &req, model, key)
}

// ChatText runs one completion for a chat channel (Feishu, Telegram) and
// returns the assistant text. Channels have no HTTP client of their own, so
// this is their entry into the same pool, session and prompt pipeline the API
// uses.
func (s *Server) ChatText(ctx context.Context, model, sessionKey, system, user string) (string, error) {
	if model == "" {
		model = s.cfg.Upstream.DefaultModel
	}
	if d := s.cfg.Upstream.RequestTimeout.Std(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	msgs := make([]chatMessage, 0, 2)
	if strings.TrimSpace(system) != "" {
		msgs = append(msgs, chatMessage{Role: "system", Content: mustJSON(system)})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: mustJSON(user)})

	req := &chatRequest{Model: model, Messages: msgs}
	var sb strings.Builder
	_, err := s.runWithRotation(ctx, sessionKey, req, model, func(text string) error {
		sb.WriteString(text)
		return nil
	})
	if sb.Len() == 0 {
		if err != nil {
			return "", err
		}
		return "", errors.New("the model completed the turn without producing text")
	}
	return sb.String(), nil
}

// mustJSON marshals a string into a json.RawMessage.
func mustJSON(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// hasTools reports whether the request asked for tool calling.
func hasTools(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "[]"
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
// The prompt is built here rather than by the caller because what to send
// depends on whether this reuses an existing Capy thread: a new thread has no
// memory of its own, so it needs the whole conversation; a reused one already
// has the earlier turns.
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
func (s *Server) runExchange(ctx context.Context, l *pool.Lease, key string, req *chatRequest, model, overridePrompt string, emit func(text string) error) error {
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
	// baseline holds the events that existed before this turn started. A reused
	// thread already contains earlier turns, and the polling path reads the
	// event list from the beginning: without this, a second turn would replay
	// the previous answer and its tool calls.
	var baseline map[string]bool
	sess := s.sess.get(key)
	if sess != nil && sess.jamID != "" && sess.uid == acc.UID {
		jamID = sess.jamID
		baseline = map[string]bool{}
		if evs, err := s.client.ListEvents(ctx, jwt, org, jamID, 50); err == nil {
			for _, ev := range evs {
				if ev.ID != "" {
					baseline[ev.ID] = true
				}
			}
		}
		msg := latestTurn(req.Messages, s.directiveFor(req, acc.UID))
		if overridePrompt != "" {
			// A recovery attempt replaces the message so the model is told what
			// went wrong with the previous turn rather than asked again.
			msg = overridePrompt
		}
		if err := s.client.SendMessage(ctx, jwt, org, jamID, msg, model, upstream.DeliveryQueue); err != nil {
			return err
		}
	} else {
		jam, err := s.client.CreateJam(ctx, jwt, org, acc.DeviceID, transcriptFor(req.Messages, s.directiveFor(req, acc.UID)), model)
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
	if acc.APIKey != "" && len(req.toolDefs()) == 0 {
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
	seenCalls := map[string]bool{}
	req.toolCalls = nil
	// Only tools the client advertised are surfaced. Capy's agent also uses
	// internal tools (message_user, end_turn, ...) that the client has never
	// heard of; returning those as tool_calls makes the client fail with
	// "unknown tool".
	advertised := map[string]bool{}
	for _, d := range req.toolDefs() {
		advertised[d.Function.Name] = true
	}
	sawAssistant := false
	iter := 0
	// Track how much text this turn produced, and keep the last assistant
	// payload. When a turn ends with assistant events but no text, the payload
	// is the only way to tell why: the model spent it on tool calls, which this
	// gateway does not proxy.
	emitted := 0
	emitOnce := emit
	emit = func(text string) error {
		emitted++
		return emitOnce(text)
	}
	var lastAssistant []byte

	// Cross-event dedup for the two answer channels.
	//
	// Some models emit the answer as a type=="text" block first, then re-deliver
	// the same text through message_user on a following event. Emitting both
	// gives the client a doubled answer, so prose blocks are buffered and only
	// flushed if message_user never speaks during the turn.
	var proseBuf strings.Builder
	usedMessageUser := false

	// finish ends the turn. When it produced no text but the agent did speak,
	// the payload is the only record of why: the usual reason is that the turn
	// went into tool calls, which this gateway does not proxy.
	finish := func() error {
		if emitted == 0 && len(lastAssistant) > 0 {
			log.Printf("chat: jam=%s ended with no text; last assistant payload: %.500s",
				jamID, lastAssistant)
		}
		return s.flushProse(&proseBuf, usedMessageUser, emit)
	}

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
			if ev.ID == "" || seen[ev.ID] || baseline[ev.ID] {
				continue
			}
			seen[ev.ID] = true
			newCount++

			switch ev.Kind {
			case "assistant":
				var p upstream.AssistantPayload
				_ = json.Unmarshal(ev.Payload, &p)
				lastAssistant = ev.Payload
				if p.Actor.Type != "agent" {
					continue
				}
				sawAssistant = true

				// Surface the model's own tool calls as OpenAI tool_calls. The
				// client asked for tools, so it gets the calls it can execute;
				// message_user is the answer channel and is not a tool call.
				//
				// Not when this gateway is the device: the tools already run on
				// this host, and handing the calls to the client would execute
				// them a second time on the wrong machine.
				if len(advertised) > 0 && !s.isServerDevice(acc.UID) {
					for _, b := range p.Blocks {
						if b.Type != "tool_use" || !advertised[b.ToolName] {
							continue
						}
						id := b.ToolCallID
						if id == "" {
							id = b.ID
						}
						if id != "" && seenCalls[id] {
							continue
						}
						if id != "" {
							seenCalls[id] = true
						}
						req.toolCalls = append(req.toolCalls, toolCall{
							Name:      b.ToolName,
							Arguments: normalizeArgs(b.Args),
						})
					}
				}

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
					return finish()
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
					return finish()
				}
				return fmt.Errorf("capy run failed (status=%s)", status)
			case upstream.JamIdle:
				// Idle before we ever saw an agent turn means the run has not
				// started yet (the jam is created idle). Only treat idle as
				// completion once the agent has produced something.
				if sawAssistant {
					log.Printf("chat: jam=%s finished (idle after %d polls)", jamID, iter)
					return finish()
				}
			}
		}

		if time.Now().After(deadline) {
			if sawAssistant {
				return finish()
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

// isDeviceOffline reports whether the failure is Capy refusing to create a
// thread because nothing is connected to that device's tunnel.
func isDeviceOffline(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "device is offline")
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

// errEmptyTurn means the upstream finished a turn without any assistant text.
var errEmptyTurn = errors.New("the model completed the turn without producing text")

// emptyTurnRecovery is sent to the same thread when a turn ends with no text.
//
// Capy's models act on the device. A turn spent on tool calls ends with no
// assistant text, which a caller can only read as an empty answer. Asking once
// more, with the failure named, usually produces the text: measured against an
// agent-style system prompt, the recovery turn answered where the first did
// not.
const emptyTurnRecovery = "Your previous turn produced no text at all. " +
	"Reply now with a plain-text answer to the last question. " +
	"Do not use any tools, do not run commands, do not read or write files."

// runWithRotation runs one exchange, moving to another account when the attempt
// fails for a reason that a different account could avoid.
//
// It returns how many times emit was called. Once anything has been emitted the
// answer is already on the wire, so a retry would duplicate text; in that case
// the error is returned as-is and the caller keeps the partial answer.
func (s *Server) runWithRotation(ctx context.Context, key string, req *chatRequest, model string, emit func(string) error) (int, error) {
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

		err = s.runExchange(ctx, l, key, req, model, "", func(text string) error {
			emitted++
			return emit(text)
		})

		// One recovery attempt before giving up: an empty turn is usually the
		// model spending the turn on tools, and saying so plainly often works.
		if err == nil && emitted == 0 && ctx.Err() == nil {
			log.Printf("chat: account %s produced no text; asking again", uid)
			recovered := 0
			err = s.runExchange(ctx, l, key, req, model, emptyTurnRecovery, func(text string) error {
				recovered++
				emitted++
				return emit(text)
			})
			if err == nil && recovered == 0 {
				err = errEmptyTurn
			}
		}

		l.NoteResult(err)
		// An offline device is a persistent condition, so mark it as such
		// rather than letting the generic three-strikes breaker discover it one
		// doomed attempt at a time.
		if err != nil && isDeviceOffline(err) {
			l.NoteOffline()
		}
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
func (s *Server) blockingChat(w http.ResponseWriter, r *http.Request, req *chatRequest, model, key string) {
	var sb strings.Builder
	_, err := s.runWithRotation(r.Context(), key, req, model, func(text string) error {
		sb.WriteString(text)
		return nil
	})
	if err != nil {
		log.Printf("chat: jam exchange failed (key=%q model=%q): %v", key, model, err)
	}
	if err != nil && sb.Len() == 0 {
		// Status codes here are chosen partly for what survives a proxy.
		//
		// Cloudflare replaces an origin 502 or 504 with its own error page,
		// discarding the body: measured, cfOrigin reported the origin's 5.1s
		// response and the client still received "error code: 504". A caller
		// then cannot tell a timeout from an upstream fault. 408 and 503 are
		// equally accurate for these two cases and pass through intact.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			if tr := traceFrom(r.Context()); tr != nil {
				tr.setError("request_timeout")
			}
			writeErr(w, http.StatusRequestTimeout, "request_timeout",
				fmt.Sprintf("no answer within %s; raise upstream.request_timeout or shorten the prompt",
					s.cfg.Upstream.RequestTimeout.Std()))
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "upstream_error", err.Error())
		return
	}
	// A turn that called tools is a tool-call response, not text: the client
	// asked for tools and executes them itself.
	if len(req.toolCalls) > 0 {
		log.Printf("chat: tool_calls=%d model=%q", len(req.toolCalls), model)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-capy-" + nowString(),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":       "assistant",
					"content":    nil,
					"tool_calls": openAIToolCalls(req.toolCalls),
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{
				"prompt_tokens":     0,
				"completion_tokens": 0,
				"total_tokens":      0,
			},
		})
		return
	}
	// A completed turn with no text is a failure, not an answer.
	//
	// Capy's models are agents: when a turn ends after only tool activity there
	// is no assistant text to return. Reporting that as 200 with an empty
	// string makes the client believe the model answered with nothing, which is
	// worse than an error it can retry or fall back from.
	if sb.Len() == 0 {
		if tr := traceFrom(r.Context()); tr != nil {
			tr.setError("upstream_empty")
		}
		log.Printf("chat: turn produced no text (key=%q model=%q)", key, model)
		writeErr(w, http.StatusServiceUnavailable, "upstream_empty",
			"the model completed the turn without producing text; this usually means it spent the turn on tool calls that this gateway does not proxy")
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
func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, req *chatRequest, model, key string) {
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

	// With tools in play the text is buffered: if the model also called tools,
	// the response is the tool calls, not the model's own narration of what it
	// did.
	toolMode := len(req.toolDefs()) > 0
	var toolBuf strings.Builder
	emitted := 0
	_, exErr := s.runWithRotation(r.Context(), key, req, model, func(text string) error {
		emitted++
		if toolMode {
			toolBuf.WriteString(text)
			return nil
		}
		t := text
		chunk(&t, nil)
		return nil
	})
	if exErr != nil {
		log.Printf("chat stream: jam exchange failed (key=%q model=%q): %v", key, model, exErr)
	}
	finish := "stop"
	produced := emitted > 0
	if len(req.toolCalls) > 0 {
		log.Printf("chat stream: tool_calls=%d model=%q", len(req.toolCalls), model)
		send(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   req.Model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{"tool_calls": toolCallDeltaChunks(req.toolCalls)},
				"finish_reason": nil,
			}},
		})
		finish = "tool_calls"
		produced = true
	} else if toolMode && toolBuf.Len() > 0 {
		t := toolBuf.String()
		chunk(&t, nil)
	}
	// Same rule as the blocking path: a turn with no text is a failure. Emit it
	// as an error object inside the stream so the client sees the reason instead
	// of a well-formed answer that happens to be empty.
	if !produced {
		code := "upstream_empty"
		msg := "the model completed the turn without producing text"
		if exErr != nil {
			code = "upstream_error"
			msg = exErr.Error()
		}
		if tr := traceFrom(r.Context()); tr != nil {
			tr.setError(code)
		}
		send(map[string]any{
			"error": map[string]string{"code": code, "message": msg},
		})
	}
	chunk(nil, &finish)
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
