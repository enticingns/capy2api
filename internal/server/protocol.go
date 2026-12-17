package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"capy2api/internal/pool"
)

// apiError is a protocol-neutral error classification. Handlers render it in
// the wire shape of their own protocol (OpenAI / Anthropic / Responses).
type apiError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

func (e *apiError) Error() string { return e.Message }

// classifyChatError turns an upstream failure into the HTTP-level contract used
// by every protocol adapter. The status choices avoid 502/504 so reverse
// proxies do not replace our error body.
func (s *Server) classifyChatError(err error, requestCtx context.Context) *apiError {
	var overflow promptOverflow
	if errors.As(err, &overflow) {
		return &apiError{Status: 413, Code: "prompt_too_large", Message: err.Error()}
	}
	if errors.Is(err, pool.ErrQueueFull) || errors.Is(err, pool.ErrQueueTimeout) {
		code := "queue_timeout"
		if errors.Is(err, pool.ErrQueueFull) {
			code = "queue_full"
		}
		return &apiError{Status: http.StatusServiceUnavailable, Code: code, Message: err.Error(), RetryAfter: 2}
	}
	if errors.Is(err, context.DeadlineExceeded) || (requestCtx != nil && errors.Is(requestCtx.Err(), context.DeadlineExceeded)) {
		return &apiError{
			Status:  http.StatusRequestTimeout,
			Code:    "request_timeout",
			Message: fmt.Sprintf("no answer within %s; raise upstream.request_timeout or shorten the prompt", s.cfg.Upstream.RequestTimeout.Std()),
		}
	}
	if errors.Is(err, errInvalidToolCall) {
		return &apiError{Status: http.StatusUnprocessableEntity, Code: "invalid_tool_call", Message: err.Error()}
	}
	if errors.Is(err, errInvalidMedia) {
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error()}
	}
	if pool.IsClientError(err) && !errors.Is(err, context.Canceled) {
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error()}
	}
	return &apiError{Status: http.StatusServiceUnavailable, Code: "upstream_error", Message: err.Error()}
}

// streamErrorInfo mirrors classifyChatError for the already-started SSE path.
func streamErrorInfo(err error) (code, msg string) {
	if err == nil {
		return "upstream_empty", "the model completed the turn without producing text"
	}
	var overflow promptOverflow
	switch {
	case errors.As(err, &overflow):
		code = "prompt_too_large"
	case errors.Is(err, pool.ErrQueueFull):
		code = "queue_full"
	case errors.Is(err, pool.ErrQueueTimeout):
		code = "queue_timeout"
	case errors.Is(err, errInvalidToolCall):
		code = "invalid_tool_call"
	case errors.Is(err, errInvalidMedia):
		code = "invalid_request"
	case errors.Is(err, context.Canceled):
		code = "canceled"
	case pool.IsClientError(err):
		code = "invalid_request"
	default:
		code = "upstream_error"
	}
	return code, err.Error()
}

// prepareChat performs the protocol-independent validation every chat request
// goes through: prompt presence, model resolution, tool policy parsing, key
// model restriction, model catalogue check, and sticky-session selection.
func (s *Server) prepareChat(r *http.Request, req *chatRequest) (model, key string, res *sessionResolution, aerr *apiError) {
	tr := traceFrom(r.Context())
	media, merr := s.prepareTurnMedia(r.Context(), req)
	if merr != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		return "", "", nil, &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: merr.Error()}
	}
	req.turnMedia = media
	if strings.TrimSpace(lastUserText(req.Messages)) == "" && len(media) == 0 && trailingToolResults(req.Messages) == "" {
		if tr != nil {
			tr.setError("invalid_request")
		}
		return "", "", nil, &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "no user message"}
	}
	model = req.Model
	if model == "" {
		model = s.cfg.Upstream.DefaultModel
	}
	if tr != nil {
		tr.setModel(model, req.Stream)
		tr.setHadTools(hasTools(req.Tools))
	}
	req.catalog = parseToolSpecs(req.Tools)
	req.catalogReady = true
	toolSpecs, policy, policyErr := resolveTools(req)
	if policyErr != nil {
		if tr != nil {
			tr.setError("invalid_tool_choice")
		}
		return "", "", nil, &apiError{Status: http.StatusBadRequest, Code: "invalid_tool_choice", Message: policyErr.Error()}
	}
	req.toolSpecs = toolSpecs
	req.toolPolicy = policy
	if len(toolSpecs) > 0 {
		log.Printf("chat: tool bridge enabled for %d tool(s): %s (choice=%s parallel=%v)",
			len(toolSpecs), toolNames(toolSpecs), policy.Mode, policy.Parallel)
	} else if policy.Mode == toolChoiceNone && hasTools(req.Tools) {
		log.Printf("chat: tool_choice=none; disabling tool bridge")
	} else if hasTools(req.Tools) {
		log.Printf("chat: request carries tools but no valid function definitions; treating as plain text")
	}
	if id := identityFrom(r.Context()); id != nil && !id.allowsModel(model) {
		if tr != nil {
			tr.setError("model_not_allowed")
		}
		return "", "", nil, &apiError{
			Status:  http.StatusForbidden,
			Code:    "model_not_allowed",
			Message: fmt.Sprintf("model %q is not allowed for this api key", model),
		}
	}
	if !s.modelAllowed(r.Context(), model) {
		if tr != nil {
			tr.setError("model_not_allowed")
		}
		log.Printf("chat: rejected disallowed model %q", model)
		return "", "", nil, &apiError{
			Status:  http.StatusForbidden,
			Code:    "model_not_allowed",
			Message: fmt.Sprintf("model %q is not served by this gateway; it only proxies the ad-supported free models", model),
		}
	}
	req.cachedDirective = s.directiveFor(req)
	res = s.resolveSession(r, req)
	if tr != nil {
		tr.setSessionSource(res.Selection.Source)
	}
	return model, res.Selection.Key, res, nil
}

// bindChatContext applies the request-wide timeout and attaches the resolved
// session. The returned cancel is always safe to call.
func (s *Server) bindChatContext(r *http.Request, res *sessionResolution) (*http.Request, context.CancelFunc) {
	ctx := r.Context()
	cancel := func() {}
	if d := s.cfg.Upstream.RequestTimeout.Std(); d > 0 {
		ctx, cancel = context.WithTimeout(ctx, d)
	}
	ctx = context.WithValue(ctx, sessionCtxKey{}, res)
	return r.WithContext(ctx), cancel
}

// blockingResult is the aggregated output of one non-streaming turn.
type blockingResult struct {
	usage             turnUsage
	Text              string
	Reasoning         string
	ToolCalls         []openAIToolCall
	ReasoningFallback bool
}

// runBlocking executes one non-streaming turn and aggregates its output. The
// protocol adapters format the result into their own response shape.
func (s *Server) runBlocking(ctx context.Context, req *chatRequest, model, key string) (blockingResult, *apiError) {
	var sb strings.Builder
	var reasoningBuf strings.Builder
	var toolCalls []openAIToolCall
	tr := traceFrom(ctx)
	mark := func() {
		if tr != nil {
			tr.markFirstContent()
		}
	}
	_, err := s.runWithRotation(ctx, key, req, model, turnHandlers{
		text: func(text string) error {
			mark()
			sb.WriteString(text)
			return nil
		},
		reasoning: func(text string) error {
			if tr != nil {
				tr.markFirstFrame()
				tr.markFirstReasoning()
			}
			reasoningBuf.WriteString(text)
			return nil
		},
		tools: func(calls []openAIToolCall) error {
			mark()
			toolCalls = append(toolCalls, calls...)
			return nil
		},
	})
	out := blockingResult{usage: req.usage, Text: sb.String(), Reasoning: reasoningBuf.String(), ToolCalls: toolCalls}
	if err != nil && sb.Len() == 0 && len(toolCalls) == 0 &&
		errors.Is(err, errEmptyTurn) &&
		s.reasoningFallbackAllowed(req) && reasoningBuf.Len() > 0 {
		// The model spent the turn thinking and never produced visible text.
		// Surface that reasoning as the answer instead of failing with empty.
		mark()
		out.Text = reasoningBuf.String()
		out.ReasoningFallback = true
		log.Printf("chat: turn produced only reasoning; using it as content (key=%q model=%q)", key, model)
		err = nil
	}
	if err != nil {
		log.Printf("chat: jam exchange failed (key=%q model=%q): %v", key, model, err)
	}
	if err != nil {
		aerr := s.classifyChatError(err, ctx)
		if tr != nil {
			tr.setError(aerr.Code)
		}
		return out, aerr
	}
	if out.Text == "" && len(out.ToolCalls) == 0 {
		if tr != nil {
			tr.setError("upstream_empty")
		}
		log.Printf("chat: turn produced no text (key=%q model=%q)", key, model)
		return out, &apiError{
			Status:  http.StatusServiceUnavailable,
			Code:    "upstream_empty",
			Message: "the model completed the turn without producing text",
		}
	}
	return out, nil
}

// chatStreamSink serialises one chat protocol's streaming response.
type chatStreamSink interface {
	// Start writes any protocol preamble (message_start, response.created, ...).
	Start(id string, created int64)
	Reasoning(text string) error
	Content(text string) error
	ToolCalls(calls []openAIToolCall) error
	// Error reports an in-stream failure after the HTTP status was already 200.
	Error(code, msg string)
	// Finish writes the terminal frame(s). reason is "stop" or "tool_calls".
	Finish(reason string)
}

// sseStream serialises SSE frames with a shared write mutex and idle timestamp
// so the heartbeat goroutine and the request goroutine never interleave bytes.
type sseStream struct {
	w        http.ResponseWriter
	flusher  http.Flusher
	mu       sync.Mutex
	lastData atomic.Int64
}

func newSSEStream(w http.ResponseWriter) *sseStream {
	st := &sseStream{w: w}
	st.flusher, _ = w.(http.Flusher)
	st.lastData.Store(time.Now().UnixNano())
	return st
}

func (e *sseStream) begin() {
	e.w.Header().Set("Content-Type", "text/event-stream")
	e.w.Header().Set("Cache-Control", "no-cache")
	e.w.Header().Set("Connection", "keep-alive")
	e.w.Header().Set("X-Accel-Buffering", "no")
	e.w.WriteHeader(http.StatusOK)
	if e.flusher != nil {
		e.flusher.Flush()
	}
}

// send writes one named (or unnamed when event == "") SSE data frame.
func (e *sseStream) send(event string, v any) {
	b, _ := json.Marshal(v)
	var frame bytes.Buffer
	frame.Grow(len(b) + len(event) + 16)
	if event != "" {
		frame.WriteString("event: ")
		frame.WriteString(event)
		frame.WriteByte('\n')
	}
	frame.WriteString("data: ")
	frame.Write(b)
	frame.WriteString("\n\n")
	e.mu.Lock()
	_, _ = e.w.Write(frame.Bytes())
	if f, ok := e.w.(http.Flusher); ok {
		f.Flush()
	}
	e.lastData.Store(time.Now().UnixNano())
	e.mu.Unlock()
}

// sendRaw writes a pre-formatted data payload such as "[DONE]".
func (e *sseStream) sendRaw(payload string) {
	var frame bytes.Buffer
	frame.Grow(len(payload) + 10)
	frame.WriteString("data: ")
	frame.WriteString(payload)
	frame.WriteString("\n\n")
	e.mu.Lock()
	_, _ = e.w.Write(frame.Bytes())
	if f, ok := e.w.(http.Flusher); ok {
		f.Flush()
	}
	e.lastData.Store(time.Now().UnixNano())
	e.mu.Unlock()
}

// runStreamChat drives one streaming turn and feeds the protocol sink. It owns
// headers, heartbeat, reasoning-only fallback and in-stream error reporting.
func (s *Server) runStreamChat(w http.ResponseWriter, r *http.Request, req *chatRequest, model, key string, newSink func(*sseStream) chatStreamSink) {
	st := newSSEStream(w)
	st.begin()
	stopHB := startSSEHeartbeat(w, st.flusher, &st.mu, &st.lastData, s.cfg.Server.HeartbeatInterval.Std())
	defer stopHB()
	sink := newSink(st)

	id := "chatcmpl-capy-" + nowString()
	created := time.Now().Unix()
	sink.Start(id, created)

	var reasoningBuf strings.Builder
	emitted := 0
	toolCalls := 0
	_, exErr := s.runWithRotation(r.Context(), key, req, model, turnHandlers{
		text: func(text string) error {
			emitted++
			if tr := traceFrom(r.Context()); tr != nil {
				tr.markFirstContent()
			}
			return sink.Content(text)
		},
		reasoning: func(text string) error {
			if tr := traceFrom(r.Context()); tr != nil {
				tr.markFirstReasoning()
			}
			reasoningBuf.WriteString(text)
			return sink.Reasoning(text)
		},
		tools: func(calls []openAIToolCall) error {
			if tr := traceFrom(r.Context()); tr != nil {
				tr.markFirstContent()
			}
			toolCalls += len(calls)
			return sink.ToolCalls(calls)
		},
	})
	if emitted == 0 && toolCalls == 0 &&
		(exErr == nil || errors.Is(exErr, errEmptyTurn)) &&
		s.reasoningFallbackAllowed(req) && reasoningBuf.Len() > 0 {
		txt := reasoningBuf.String()
		emitted++
		if tr := traceFrom(r.Context()); tr != nil {
			tr.markFirstContent()
		}
		_ = sink.Content(txt)
		log.Printf("chat stream: turn produced only reasoning; using it as content (key=%q model=%q)", key, model)
		exErr = nil
	}
	if exErr != nil {
		log.Printf("chat stream: jam exchange failed (key=%q model=%q): %v", key, model, exErr)
	}
	if exErr != nil || (emitted == 0 && toolCalls == 0) {
		code, msg := streamErrorInfo(exErr)
		if tr := traceFrom(r.Context()); tr != nil {
			tr.setError(code)
		}
		sink.Error(code, msg)
	}
	finishReason := "stop"
	if toolCalls > 0 {
		finishReason = "tool_calls"
	}
	sink.Finish(finishReason)
}

// newOpenAIChatSink renders chat.completion.chunk frames compatible with the
// OpenAI Chat Completions streaming contract.
type openAIChatSink struct {
	st      *sseStream
	req     *chatRequest
	id      string
	created int64
	started bool
	failed  bool
}

func newOpenAIChatSink(st *sseStream, req *chatRequest) *openAIChatSink {
	return &openAIChatSink{st: st, req: req}
}

func (o *openAIChatSink) chunk(delta map[string]any, finish *string) {
	o.st.send("", map[string]any{
		"id":      o.id,
		"object":  "chat.completion.chunk",
		"created": o.created,
		"model":   o.req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finishOr(finish),
		}},
	})
}

func (o *openAIChatSink) Start(id string, created int64) {
	o.id, o.created = id, created
	o.started = true
	o.st.send("", map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   o.req.Model,
		"choices": []map[string]any{{
			"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil,
		}},
	})
}

func (o *openAIChatSink) Reasoning(text string) error {
	o.chunk(map[string]any{"reasoning_content": text}, nil)
	return nil
}

func (o *openAIChatSink) Content(text string) error {
	t := text
	o.chunk(map[string]any{"content": t}, nil)
	return nil
}

func (o *openAIChatSink) ToolCalls(calls []openAIToolCall) error {
	for i, tc := range calls {
		o.chunk(map[string]any{"tool_calls": []map[string]any{{
			"index": i,
			"id":    tc.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      tc.Function.Name,
				"arguments": tc.Function.Arguments,
			},
		}}}, nil)
	}
	return nil
}

func (o *openAIChatSink) Error(code, msg string) {
	o.failed = true
	o.st.send("", map[string]any{
		"error": map[string]string{"code": code, "message": msg},
	})
}

func (o *openAIChatSink) Finish(reason string) {
	if o.failed {
		o.st.sendRaw("[DONE]")
		return
	}
	finish := reason
	o.chunk(map[string]any{}, &finish)
	if o.req.StreamOptions != nil && o.req.StreamOptions.IncludeUsage {
		o.st.send("", map[string]any{
			"id":      o.id,
			"object":  "chat.completion.chunk",
			"created": o.created,
			"model":   o.req.Model,
			"choices": []any{},
			"usage":   o.req.usage.chat(),
		})
	}
	o.st.sendRaw("[DONE]")
}
