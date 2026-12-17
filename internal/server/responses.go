package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// OpenAI Responses API compatibility layer.
//
// /v1/responses has a different request/response grammar from Chat
// Completions: input is a list of message/function_call/function_call_output
// items, tools are flat function definitions, and streaming uses named events
// (response.output_text.delta, response.function_call_arguments.delta, ...).
// This adapter converts in both directions and shares the chat pipeline.

type responsesRequest struct {
	Reasoning struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Model             string          `json:"model"`
	Input             json.RawMessage `json:"input"`
	Instructions      string          `json:"instructions,omitempty"`
	Tools             json.RawMessage `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	Stream            bool            `json:"stream,omitempty"`
	MaxOutputTokens   int             `json:"max_output_tokens,omitempty"`
	User              string          `json:"user,omitempty"`
	PromptCacheKey    string          `json:"prompt_cache_key,omitempty"`
	PreviousResponse  string          `json:"previous_response_id,omitempty"`
}

type responsesInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Function    *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function,omitempty"`
}

func responsesToChat(rr *responsesRequest) (*chatRequest, error) {
	if rr == nil {
		return nil, errors.New("empty request")
	}
	if strings.TrimSpace(rr.PreviousResponse) != "" {
		return nil, errors.New("previous_response_id is unsupported; resend the conversation history")
	}
	req := &chatRequest{
		ReasoningEffort: rr.Reasoning.Effort,
		Model:           rr.Model,
		Stream:          rr.Stream,
		User:            rr.User,
		PromptCacheKey:  rr.PromptCacheKey,
	}
	if strings.TrimSpace(rr.Instructions) != "" {
		req.Messages = append(req.Messages, chatMessage{Role: "system", Content: jsonString(rr.Instructions)})
	}
	input := bytes.TrimSpace(rr.Input)
	if len(input) == 0 || string(input) == "null" {
		return req, nil
	}
	var asString string
	if json.Unmarshal(input, &asString) == nil {
		req.Messages = append(req.Messages, chatMessage{Role: "user", Content: jsonString(asString)})
	} else {
		var items []responsesInputItem
		if err := json.Unmarshal(input, &items); err != nil {
			return nil, errors.New("input must be a string or an array of items")
		}
		for i, it := range items {
			typ := strings.ToLower(strings.TrimSpace(it.Type))
			role := strings.ToLower(strings.TrimSpace(it.Role))
			if typ == "" && role != "" {
				typ = "message"
			}
			switch typ {
			case "message":
				if role == "" {
					role = "user"
				}
				text, images := responsesContentParts(it.Content)
				if text == "" && (role != "user" || len(images) == 0) {
					continue
				}
				if role == "developer" || role == "system" {
					req.Messages = append(req.Messages, chatMessage{Role: role, Content: jsonString(text)})
				} else if role == "assistant" {
					req.Messages = append(req.Messages, chatMessage{Role: "assistant", Content: jsonString(text)})
				} else {
					req.Messages = append(req.Messages, chatMessage{Role: "user", Content: jsonString(text), Images: images})
				}
			case "function_call", "custom_tool_call":
				name := strings.TrimSpace(it.Name)
				if name == "" {
					return nil, fmt.Errorf("input[%d]: function_call requires name", i)
				}
				args := "{}"
				if raw := bytes.TrimSpace(it.Arguments); len(raw) > 0 && string(raw) != "null" {
					var s string
					if json.Unmarshal(raw, &s) == nil {
						if strings.TrimSpace(s) != "" {
							args = s
						}
					} else if normalized, err := normalizeArguments(raw); err == nil {
						args = normalized
					} else {
						args = compactJSON(raw)
					}
				}
				callID := strings.TrimSpace(it.CallID)
				if callID == "" {
					callID = strings.TrimSpace(it.ID)
				}
				if callID == "" {
					callID = newToolCallID()
				}
				var tc messageToolCall
				tc.ID = callID
				tc.Type = "function"
				tc.Function.Name = name
				tc.Function.Arguments = args
				if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "assistant" {
					req.Messages[n-1].ToolCalls = append(req.Messages[n-1].ToolCalls, tc)
				} else {
					req.Messages = append(req.Messages, chatMessage{Role: "assistant", ToolCalls: []messageToolCall{tc}, Content: jsonString("")})
				}
			case "function_call_output", "custom_tool_call_output":
				out := responsesContentText(it.Output)
				req.Messages = append(req.Messages, chatMessage{
					Role:       "tool",
					ToolCallID: strings.TrimSpace(it.CallID),
					Content:    jsonString(out),
				})
			case "reasoning", "item_reference":
				// Reasoning items carry no Capy-side meaning and item_reference
				// points into server-side state this stateless gateway does not keep.
				continue
			default:
				if role != "" {
					if text := responsesContentText(it.Content); text != "" {
						req.Messages = append(req.Messages, chatMessage{Role: role, Content: jsonString(text)})
					}
				}
			}
		}
	}
	if len(bytes.TrimSpace(rr.Tools)) > 0 && string(bytes.TrimSpace(rr.Tools)) != "null" {
		var defs []responsesTool
		if err := json.Unmarshal(rr.Tools, &defs); err == nil {
			var out []toolDefinition
			for _, d := range defs {
				typ := strings.ToLower(strings.TrimSpace(d.Type))
				if typ != "" && typ != "function" {
					continue // built-in host tools cannot be executed by this bridge
				}
				name := strings.TrimSpace(d.Name)
				desc := d.Description
				params := d.Parameters
				if d.Function != nil {
					if name == "" {
						name = strings.TrimSpace(d.Function.Name)
					}
					if desc == "" {
						desc = d.Function.Description
					}
					if len(bytes.TrimSpace(params)) == 0 {
						params = d.Function.Parameters
					}
				}
				if name == "" {
					continue
				}
				var def toolDefinition
				def.Type = "function"
				def.Function.Name = name
				def.Function.Description = desc
				if p := bytes.TrimSpace(params); len(p) == 0 || string(p) == "null" {
					def.Function.Parameters = json.RawMessage(`{"type":"object"}`)
				} else {
					def.Function.Parameters = p
				}
				out = append(out, def)
			}
			if len(out) > 0 {
				raw, err := json.Marshal(out)
				if err != nil {
					return nil, err
				}
				req.Tools = raw
			}
		}
	}
	if len(bytes.TrimSpace(rr.ToolChoice)) > 0 && string(bytes.TrimSpace(rr.ToolChoice)) != "null" {
		choice, err := responsesToolChoice(rr.ToolChoice)
		if err != nil {
			return nil, err
		}
		req.ToolChoice = choice
	}
	req.ParallelToolCalls = rr.ParallelToolCalls
	return req, nil
}

// responsesContentText flattens string or content-block array payloads used by
// function_call_output and similar fields. User message conversion uses
// responsesContentParts so image blocks survive into the multimodal pipeline.
func responsesContentText(raw json.RawMessage) string {
	text, _ := responsesContentParts(raw)
	if text == "" {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			var s string
			if json.Unmarshal(trimmed, &s) != nil {
				return compactJSON(raw)
			}
		}
	}
	return text
}

func responsesContentParts(raw json.RawMessage) (string, []chatImage) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s, nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ImageURL  json.RawMessage `json:"image_url"`
		URL       string          `json:"url"`
		MediaType string          `json:"media_type"`
		Filename  string          `json:"filename"`
		FileID    string          `json:"file_id"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		var images []chatImage
		for _, b := range blocks {
			switch b.Type {
			case "input_text", "output_text", "text", "summary_text", "":
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case "input_image", "image":
				img := chatImage{MediaType: strings.TrimSpace(b.MediaType), Filename: strings.TrimSpace(b.Filename)}
				if len(bytes.TrimSpace(b.ImageURL)) > 0 {
					var us string
					if json.Unmarshal(b.ImageURL, &us) == nil {
						img.URL = strings.TrimSpace(us)
					} else {
						var obj struct {
							URL       string `json:"url"`
							MediaType string `json:"media_type"`
							Filename  string `json:"filename"`
						}
						if json.Unmarshal(b.ImageURL, &obj) == nil {
							img.URL = strings.TrimSpace(obj.URL)
							if img.MediaType == "" {
								img.MediaType = strings.TrimSpace(obj.MediaType)
							}
							if img.Filename == "" {
								img.Filename = strings.TrimSpace(obj.Filename)
							}
						}
					}
				}
				if img.URL == "" {
					img.URL = strings.TrimSpace(b.URL)
				}
				if img.URL == "" && strings.TrimSpace(b.FileID) != "" {
					// OpenAI-hosted file_id references need a files download
					// endpoint this bridge does not support; surface a clear
					// validation error instead of silently dropping the image.
					img.URL = "file_id:" + strings.TrimSpace(b.FileID)
				}
				if img.URL != "" {
					images = append(images, img)
				}
			}
		}
		return strings.Join(parts, "\n\n"), images
	}
	return compactJSON(raw), nil
}

func responsesToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return trimmed, nil
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, errors.New("tool_choice must be a string or an object")
	}
	switch strings.ToLower(strings.TrimSpace(obj.Type)) {
	case "", "auto":
		return json.RawMessage(`"auto"`), nil
	case "none":
		return json.RawMessage(`"none"`), nil
	case "required", "any":
		return json.RawMessage(`"required"`), nil
	case "function":
		name := strings.TrimSpace(obj.Name)
		if name == "" {
			name = strings.TrimSpace(obj.Function.Name)
		}
		if name == "" {
			return nil, errors.New("tool_choice function requires a name")
		}
		b, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": name}})
		return b, nil
	default:
		return nil, fmt.Errorf("unsupported tool_choice type %q", obj.Type)
	}
}

func responsesBaseResponse(id, model string, created int64, status string) map[string]any {
	resp := map[string]any{
		"id":                  id,
		"object":              "response",
		"created_at":          created,
		"status":              status,
		"model":               model,
		"output":              []any{},
		"parallel_tool_calls": true,
		"error":               nil,
		"incomplete_details":  nil,
		"usage":               nil,
	}
	return resp
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	tr := traceFrom(r.Context())
	body, tooLarge, err := readChatBody(w, r, int64(s.maxBodyMB())<<20)
	if tooLarge {
		if tr != nil {
			tr.setError("request_too_large")
		}
		writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body exceeds %d MB limit (server.max_body_mb)", s.maxBodyMB()))
		return
	}
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var rr responsesRequest
	if err := json.Unmarshal(body, &rr); err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	creq, err := responsesToChat(&rr)
	if err != nil {
		if tr != nil {
			tr.setError("invalid_request")
		}
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	model, key, res, aerr := s.prepareChat(r, creq)
	if aerr != nil {
		writeErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	r, cancel := s.bindChatContext(r, res)
	defer cancel()
	if creq.Stream {
		s.runStreamChat(w, r, creq, model, key, func(st *sseStream) chatStreamSink {
			sink := newResponsesSink(st, model)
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
		writeErr(w, aerr.Status, aerr.Code, aerr.Message)
		return
	}
	resp := responsesMessageResponse(model, out)
	if rr.ParallelToolCalls != nil {
		resp["parallel_tool_calls"] = *rr.ParallelToolCalls
	}
	writeJSON(w, http.StatusOK, resp)
}

func responsesMessageResponse(model string, out blockingResult) map[string]any {
	id := "resp_" + nowString()
	resp := responsesBaseResponse(id, model, time.Now().Unix(), "completed")
	output := make([]any, 0, 1+len(out.ToolCalls))
	if out.Text != "" {
		output = append(output, map[string]any{
			"id":     "msg_" + nowString(),
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{{
				"type":        "output_text",
				"text":        out.Text,
				"annotations": []any{},
			}},
		})
	}
	for _, tc := range out.ToolCalls {
		output = append(output, responsesFunctionCallItem(tc, true))
	}
	resp["output"] = output
	resp["usage"] = out.usage.responses()
	return resp
}

func responsesFunctionCallItem(tc openAIToolCall, completed bool) map[string]any {
	status := "in_progress"
	if completed {
		status = "completed"
	}
	return map[string]any{
		"id":        "fc_" + strings.TrimPrefix(tc.ID, "call_"),
		"type":      "function_call",
		"status":    status,
		"call_id":   tc.ID,
		"name":      tc.Function.Name,
		"arguments": tc.Function.Arguments,
	}
}

// responsesSink renders the shared stream as OpenAI Responses SSE events.
type responsesSink struct {
	req       *chatRequest
	st        *sseStream
	model     string
	id        string
	created   int64
	seq       int
	output    []any
	textOpen  bool
	textID    string
	textIndex int
	textBuf   strings.Builder
	failed    bool
	failCode  string
	failMsg   string
}

func newResponsesSink(st *sseStream, model string) *responsesSink {
	return &responsesSink{st: st, model: model}
}

func (rs *responsesSink) send(event string, payload map[string]any) {
	payload["type"] = event
	payload["sequence_number"] = rs.seq
	rs.seq++
	rs.st.send(event, payload)
}

func (rs *responsesSink) snapshot(status string, output []any) map[string]any {
	resp := responsesBaseResponse(rs.id, rs.model, rs.created, status)
	if rs.req != nil && rs.req.ParallelToolCalls != nil {
		resp["parallel_tool_calls"] = *rs.req.ParallelToolCalls
	}
	if output != nil {
		resp["output"] = output
	}
	return resp
}

func (rs *responsesSink) Start(_ string, created int64) {
	rs.id = "resp_" + nowString()
	rs.created = created
	rs.send("response.created", map[string]any{"response": rs.snapshot("in_progress", []any{})})
	rs.send("response.in_progress", map[string]any{"response": rs.snapshot("in_progress", []any{})})
}

func (rs *responsesSink) Reasoning(string) error { return nil }

func (rs *responsesSink) openText() {
	if rs.textOpen {
		return
	}
	rs.textOpen = true
	rs.textID = "msg_" + nowString()
	rs.textIndex = len(rs.output)
	rs.textBuf.Reset()
	rs.send("response.output_item.added", map[string]any{
		"output_index": rs.textIndex,
		"item": map[string]any{
			"id":      rs.textID,
			"type":    "message",
			"status":  "in_progress",
			"role":    "assistant",
			"content": []any{},
		},
	})
	rs.send("response.content_part.added", map[string]any{
		"item_id":       rs.textID,
		"output_index":  rs.textIndex,
		"content_index": 0,
		"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

func (rs *responsesSink) finalizeText() {
	if !rs.textOpen {
		return
	}
	text := rs.textBuf.String()
	rs.send("response.output_text.done", map[string]any{
		"item_id":       rs.textID,
		"output_index":  rs.textIndex,
		"content_index": 0,
		"text":          text,
	})
	part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	rs.send("response.content_part.done", map[string]any{
		"item_id":       rs.textID,
		"output_index":  rs.textIndex,
		"content_index": 0,
		"part":          part,
	})
	item := map[string]any{
		"id":      rs.textID,
		"type":    "message",
		"status":  "completed",
		"role":    "assistant",
		"content": []any{part},
	}
	rs.send("response.output_item.done", map[string]any{
		"output_index": rs.textIndex,
		"item":         item,
	})
	rs.output = append(rs.output, item)
	rs.textOpen = false
	rs.textBuf.Reset()
}

func (rs *responsesSink) Content(text string) error {
	if text == "" {
		return nil
	}
	rs.openText()
	rs.textBuf.WriteString(text)
	rs.send("response.output_text.delta", map[string]any{
		"item_id":       rs.textID,
		"output_index":  rs.textIndex,
		"content_index": 0,
		"delta":         text,
	})
	return nil
}

func (rs *responsesSink) ToolCalls(calls []openAIToolCall) error {
	rs.finalizeText()
	for _, tc := range calls {
		idx := len(rs.output)
		item := responsesFunctionCallItem(tc, false)
		item["arguments"] = ""
		itemID, _ := item["id"].(string)
		rs.send("response.output_item.added", map[string]any{
			"output_index": idx,
			"item":         item,
		})
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		rs.send("response.function_call_arguments.delta", map[string]any{
			"item_id":      itemID,
			"output_index": idx,
			"delta":        args,
		})
		rs.send("response.function_call_arguments.done", map[string]any{
			"item_id":      itemID,
			"output_index": idx,
			"arguments":    args,
		})
		done := responsesFunctionCallItem(tc, true)
		rs.send("response.output_item.done", map[string]any{
			"output_index": idx,
			"item":         done,
		})
		rs.output = append(rs.output, done)
	}
	return nil
}

func (rs *responsesSink) Error(code, msg string) {
	rs.failed = true
	rs.failCode, rs.failMsg = code, msg
	rs.send("error", map[string]any{
		"code":    code,
		"message": msg,
		"param":   nil,
	})
}

func (rs *responsesSink) Finish(reason string) {
	if rs.failed {
		resp := rs.snapshot("failed", rs.output)
		resp["error"] = map[string]any{"code": rs.failCode, "message": rs.failMsg}
		rs.send("response.failed", map[string]any{"response": resp})
		return
	}
	rs.finalizeText()
	resp := rs.snapshot("completed", rs.output)
	var usage turnUsage
	if rs.req != nil {
		usage = rs.req.usage
	}
	resp["usage"] = usage.responses()
	rs.send("response.completed", map[string]any{"response": resp})
}
