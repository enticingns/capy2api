package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Anthropic Messages API compatibility layer.
//
// Clients such as Claude Code speak /v1/messages: tools use the flat
// {name, description, input_schema} shape, history stores tool calls as
// tool_use blocks and results as tool_result blocks, and responses use content
// blocks with Anthropic stop reasons and SSE event names. The gateway converts
// requests into the internal chatRequest and renders the shared streaming core
// back into Anthropic frames.

type anthropicRequest struct {
	OutputConfig struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
	Model      string             `json:"model"`
	System     json.RawMessage    `json:"system,omitempty"`
	Messages   []anthropicMessage `json:"messages"`
	Tools      []anthropicTool    `json:"tools,omitempty"`
	ToolChoice json.RawMessage    `json:"tool_choice,omitempty"`
	Stream     bool               `json:"stream,omitempty"`
	MaxTokens  int                `json:"max_tokens,omitempty"`
	Metadata   *struct {
		UserID string `json:"user_id"`
	} `json:"metadata,omitempty"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	Type        string          `json:"type,omitempty"`
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Thinking  string          `json:"thinking"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

func anthropicImage(b anthropicBlock) chatImage {
	src := b.Source
	mediaType := strings.TrimSpace(src.MediaType)
	if strings.EqualFold(strings.TrimSpace(src.Type), "base64") || strings.TrimSpace(src.Data) != "" {
		data := strings.TrimSpace(src.Data)
		if data != "" {
			if mediaType == "" {
				mediaType = "application/octet-stream"
			}
			return chatImage{URL: "data:" + mediaType + ";base64," + data, MediaType: mediaType}
		}
	}
	if u := strings.TrimSpace(src.URL); u != "" {
		return chatImage{URL: u, MediaType: mediaType}
	}
	return chatImage{URL: "unsupported://anthropic-image/" + strings.TrimSpace(src.Type), MediaType: mediaType}
}

// anthropicToChat converts a Messages API request into the internal chat
// request. Text, tool_use and tool_result blocks map to standard OpenAI-style
// roles so the rest of the pipeline (session lineage, tool bridge) works
// unchanged.
func anthropicToChat(ar *anthropicRequest) (*chatRequest, error) {
	if ar == nil {
		return nil, errors.New("empty request")
	}
	req := &chatRequest{
		ReasoningEffort: ar.OutputConfig.Effort,
		Model:           ar.Model,
		Stream:          ar.Stream,
	}
	if ar.Metadata != nil {
		req.User = strings.TrimSpace(ar.Metadata.UserID)
	}
	if sys := anthropicText(ar.System); strings.TrimSpace(sys) != "" {
		req.Messages = append(req.Messages, chatMessage{Role: "system", Content: jsonString(sys)})
	}
	for i, m := range ar.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		trimmed := bytes.TrimSpace(m.Content)
		if len(trimmed) == 0 || string(trimmed) == "null" {
			continue
		}
		var asString string
		if err := json.Unmarshal(trimmed, &asString); err == nil {
			req.Messages = append(req.Messages, chatMessage{Role: role, Content: jsonString(asString)})
			continue
		}
		var blocks []anthropicBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return nil, fmt.Errorf("messages[%d].content must be a string or an array of blocks", i)
		}
		if role == "assistant" {
			var textParts []string
			var calls []messageToolCall
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						textParts = append(textParts, b.Text)
					}
				case "tool_use":
					name := strings.TrimSpace(b.Name)
					if name == "" {
						continue
					}
					args := "{}"
					if len(bytes.TrimSpace(b.Input)) > 0 {
						if normalized, err := normalizeArguments(b.Input); err == nil {
							args = normalized
						} else {
							args = compactJSON(b.Input)
						}
					}
					id := strings.TrimSpace(b.ID)
					if id == "" {
						id = newToolCallID()
					}
					var tc messageToolCall
					tc.ID = id
					tc.Type = "function"
					tc.Function.Name = name
					tc.Function.Arguments = args
					calls = append(calls, tc)
				}
			}
			if len(textParts) > 0 || len(calls) > 0 {
				req.Messages = append(req.Messages, chatMessage{
					Role:      "assistant",
					Content:   jsonString(strings.Join(textParts, "\n\n")),
					ToolCalls: calls,
				})
			}
			continue
		}
		// user (or other non-assistant) message: tool_result blocks become
		// role=tool messages, text blocks stay in one user message after them.
		var textParts []string
		var images []chatImage
		for _, b := range blocks {
			switch b.Type {
			case "tool_result":
				body := anthropicText(b.Content)
				if b.IsError && body != "" {
					body = "Error: " + body
				}
				req.Messages = append(req.Messages, chatMessage{
					Role:       "tool",
					ToolCallID: strings.TrimSpace(b.ToolUseID),
					Content:    jsonString(body),
				})
			case "text":
				if b.Text != "" {
					textParts = append(textParts, b.Text)
				}
			case "image":
				images = append(images, anthropicImage(b))
			}
		}
		if len(textParts) > 0 || len(images) > 0 {
			req.Messages = append(req.Messages, chatMessage{
				Role:    role,
				Content: jsonString(strings.Join(textParts, "\n\n")),
				Images:  images,
			})
		}
	}
	// Tools: Anthropic flatten shape -> OpenAI nested function shape.
	if len(ar.Tools) > 0 {
		defs := make([]toolDefinition, 0, len(ar.Tools))
		for _, t := range ar.Tools {
			name := strings.TrimSpace(t.Name)
			if name == "" || (t.Type != "" && t.Type != "custom" && t.Type != "function") {
				continue
			}
			var def toolDefinition
			def.Type = "function"
			def.Function.Name = name
			def.Function.Description = t.Description
			params := bytes.TrimSpace(t.InputSchema)
			if len(params) == 0 || string(params) == "null" {
				params = json.RawMessage(`{"type":"object"}`)
			}
			def.Function.Parameters = params
			defs = append(defs, def)
		}
		if len(defs) > 0 {
			raw, err := json.Marshal(defs)
			if err != nil {
				return nil, err
			}
			req.Tools = raw
		}
	}
	if len(bytes.TrimSpace(ar.ToolChoice)) > 0 && string(bytes.TrimSpace(ar.ToolChoice)) != "null" {
		choice, parallel, err := anthropicToolChoice(ar.ToolChoice)
		if err != nil {
			return nil, err
		}
		req.ToolChoice = choice
		req.ParallelToolCalls = parallel
	}
	return req, nil
}

// anthropicToolChoice maps Anthropic's tool_choice object to the OpenAI form.
func anthropicToolChoice(raw json.RawMessage) (json.RawMessage, *bool, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		rawOut, _ := json.Marshal(s)
		return rawOut, nil, nil
	}
	var obj struct {
		Type                   string `json:"type"`
		Name                   string `json:"name"`
		DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, nil, errors.New("tool_choice must be a string or an object")
	}
	var parallel *bool
	if obj.DisableParallelToolUse {
		f := false
		parallel = &f
	}
	switch strings.ToLower(strings.TrimSpace(obj.Type)) {
	case "", "auto":
		return json.RawMessage(`"auto"`), parallel, nil
	case "any":
		return json.RawMessage(`"required"`), parallel, nil
	case "none":
		return json.RawMessage(`"none"`), parallel, nil
	case "tool":
		name := strings.TrimSpace(obj.Name)
		if name == "" {
			return nil, nil, errors.New("tool_choice type=tool requires name")
		}
		b, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": name}})
		return b, parallel, nil
	default:
		return nil, nil, fmt.Errorf("unsupported tool_choice type %q", obj.Type)
	}
}

// anthropicText flattens a string or content-block array into plain text.
// Used for system prompts and tool_result payloads.
func anthropicText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var blocks []anthropicBlock
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" || b.Type == "" {
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func jsonString(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func writeAnthropicErr(w http.ResponseWriter, status int, code, msg string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusNotFound:
		typ = "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		typ = "request_too_large"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "api_error"
	case status == http.StatusRequestTimeout:
		typ = "api_error"
	}
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	tr := traceFrom(r.Context())
	body, tooLarge, err := readChatBody(w, r, int64(s.maxBodyMB())<<20)
	if tooLarge {
		if tr != nil {
			tr.setError("request_too_large")
		}
		writeAnthropicErr(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit (server.max_body_mb)", s.maxBodyMB()))
		return
	}
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var ar anthropicRequest
	if err := json.Unmarshal(body, &ar); err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	creq, err := anthropicToChat(&ar)
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	model, key, res, aerr := s.prepareChat(r, creq)
	if aerr != nil {
		writeAnthropicErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	r, cancel := s.bindChatContext(r, res)
	defer cancel()
	if creq.Stream {
		s.runStreamChat(w, r, creq, model, key, func(st *sseStream) chatStreamSink {
			sink := newAnthropicSink(st, model)
			sink.req = creq
			return sink
		})
		return
	}
	out, aerr := s.runBlocking(r.Context(), creq, model, key)
	if aerr != nil {
		if aerr.RetryAfter > 0 {
			w.Header().Set("Retry-After", fmt.Sprintf("%d", aerr.RetryAfter))
		}
		writeAnthropicErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	writeJSON(w, http.StatusOK, anthropicMessageResponse(model, out))
}

// handleAnthropicCountTokens answers /v1/messages/count_tokens with a local
// estimate. No upstream call is made; the number is only used by clients to
// stay under a context budget and does not need to be exact.
func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	body, tooLarge, err := readChatBody(w, r, int64(s.maxBodyMB())<<20)
	if tooLarge {
		writeAnthropicErr(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit (server.max_body_mb)", s.maxBodyMB()))
		return
	}
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var ar anthropicRequest
	if err := json.Unmarshal(body, &ar); err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	creq, err := anthropicToChat(&ar)
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var text strings.Builder
	for _, m := range creq.Messages {
		text.WriteString(textContent(m.Content))
		text.WriteString("\n")
		for _, tc := range m.ToolCalls {
			text.WriteString(tc.Function.Name)
			text.WriteString(tc.Function.Arguments)
			text.WriteString("\n")
		}
	}
	text.Write(creq.Tools)
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": estimateTokens(text.String())})
}

// estimateTokens is a cheap heuristic: ASCII prose averages ~4 chars/token,
// CJK and other non-ASCII runes average ~1 token each.
func estimateTokens(s string) int {
	ascii, nonASCII := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	n := (ascii+3)/4 + nonASCII
	if n == 0 && len(s) > 0 {
		n = 1
	}
	return n
}

func anthropicMessageResponse(model string, out blockingResult) map[string]any {
	content := make([]any, 0, 2+len(out.ToolCalls))
	if out.Reasoning != "" && !out.ReasoningFallback {
		content = append(content, map[string]any{
			"type":      "thinking",
			"thinking":  out.Reasoning,
			"signature": base64.StdEncoding.EncodeToString([]byte(out.Reasoning)),
		})
	}
	if out.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": out.Text})
	}
	stopReason := "end_turn"
	for _, tc := range out.ToolCalls {
		stopReason = "tool_use"
		var input any = map[string]any{}
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			var parsed any
			if json.Unmarshal([]byte(tc.Function.Arguments), &parsed) == nil {
				input = parsed
			}
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Function.Name,
			"input": input,
		})
	}
	return map[string]any{
		"id":            "msg_" + nowString(),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         out.usage.anthropic(),
	}
}

// anthropicSink renders the shared stream as Anthropic SSE events. Blocks are
// opened lazily and must be closed in order: thinking -> text -> tool_use.
type anthropicSink struct {
	req         *chatRequest
	st          *sseStream
	model       string
	id          string
	nextIndex   int
	openType    string
	openIndex   int
	thinkingBuf strings.Builder
	failed      bool
}

func newAnthropicSink(st *sseStream, model string) *anthropicSink {
	return &anthropicSink{st: st, model: model}
}

func (a *anthropicSink) send(event string, payload map[string]any) {
	payload["type"] = event
	a.st.send(event, payload)
}

func (a *anthropicSink) Start(_ string, _ int64) {
	a.id = "msg_" + nowString()
	a.send("message_start", map[string]any{
		"message": map[string]any{
			"id":            a.id,
			"type":          "message",
			"role":          "assistant",
			"model":         a.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (a *anthropicSink) ensureBlock(typ string) {
	if a.openType == typ {
		return
	}
	a.closeOpen()
	idx := a.nextIndex
	a.nextIndex++
	a.openType = typ
	a.openIndex = idx
	block := map[string]any{"type": typ}
	switch typ {
	case "thinking":
		block["thinking"] = ""
	case "text":
		block["text"] = ""
	}
	a.send("content_block_start", map[string]any{
		"index":         idx,
		"content_block": block,
	})
}

func (a *anthropicSink) closeOpen() {
	if a.openType == "" {
		return
	}
	if a.openType == "thinking" && a.thinkingBuf.Len() > 0 {
		a.send("content_block_delta", map[string]any{
			"index": a.openIndex,
			"delta": map[string]any{
				"type":      "signature_delta",
				"signature": base64.StdEncoding.EncodeToString([]byte(a.thinkingBuf.String())),
			},
		})
	}
	a.send("content_block_stop", map[string]any{"index": a.openIndex})
	a.openType = ""
	a.thinkingBuf.Reset()
}

func (a *anthropicSink) Reasoning(text string) error {
	if text == "" {
		return nil
	}
	a.ensureBlock("thinking")
	a.thinkingBuf.WriteString(text)
	a.send("content_block_delta", map[string]any{
		"index": a.openIndex,
		"delta": map[string]any{"type": "thinking_delta", "thinking": text},
	})
	return nil
}

func (a *anthropicSink) Content(text string) error {
	if text == "" {
		return nil
	}
	a.ensureBlock("text")
	a.send("content_block_delta", map[string]any{
		"index": a.openIndex,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
	return nil
}

func (a *anthropicSink) ToolCalls(calls []openAIToolCall) error {
	for _, tc := range calls {
		a.closeOpen()
		idx := a.nextIndex
		a.nextIndex++
		a.send("content_block_start", map[string]any{
			"index": idx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": map[string]any{},
			},
		})
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		a.send("content_block_delta", map[string]any{
			"index": idx,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
		})
		a.send("content_block_stop", map[string]any{"index": idx})
	}
	return nil
}

func (a *anthropicSink) Error(code, msg string) {
	a.failed = true
	a.st.send("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": msg},
	})
}

func (a *anthropicSink) Finish(reason string) {
	if a.failed {
		return
	}
	a.closeOpen()
	stop := "end_turn"
	if reason == "tool_calls" {
		stop = "tool_use"
	}
	var usage turnUsage
	if a.req != nil {
		usage = a.req.usage
	}
	a.send("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": usage.anthropic(),
	})
	a.send("message_stop", map[string]any{})
}
