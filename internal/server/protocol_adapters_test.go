package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"capy2api/internal/config"
)

// parseSSE extracts (event, data) pairs from an SSE body. Comments such as
// ": keepalive" are ignored.
func parseSSE(t *testing.T, body string) ([]string, []map[string]any) {
	t.Helper()
	var events []string
	var payloads []map[string]any
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" || strings.HasPrefix(block, ":") {
			continue
		}
		var event, data string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		if data == "" || data == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(data), &obj); err != nil {
			t.Fatalf("bad SSE data %q: %v", data, err)
		}
		events = append(events, event)
		payloads = append(payloads, obj)
	}
	return events, payloads
}

func TestAnthropicToChatConversion(t *testing.T) {
	raw := `{
		"model": "particle/particle-1",
		"system": [{"type":"text","text":"You are a coding agent."}],
		"tools": [{"name":"get_weather","description":"Weather lookup",
			"input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],
		"tool_choice": {"type":"any","disable_parallel_tool_use":true},
		"messages": [
			{"role":"user","content":[{"type":"text","text":"Weather in Beijing?"}]},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"need tool"},
				{"type":"text","text":"Checking."},
				{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Beijing"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"20C sunny"}]},
				{"type":"text","text":"Answer in one line."}
			]}
		]
	}`
	var ar anthropicRequest
	if err := json.Unmarshal([]byte(raw), &ar); err != nil {
		t.Fatal(err)
	}
	req, err := anthropicToChat(&ar)
	if err != nil {
		t.Fatalf("anthropicToChat: %v", err)
	}
	if req.Model != "particle/particle-1" || len(req.Messages) != 5 {
		t.Fatalf("model=%q messages=%d (%+v)", req.Model, len(req.Messages), req.Messages)
	}
	if req.Messages[0].Role != "system" || textContent(req.Messages[0].Content) != "You are a coding agent." {
		t.Fatalf("system message = %+v", req.Messages[0])
	}
	if req.Messages[1].Role != "user" || textContent(req.Messages[1].Content) != "Weather in Beijing?" {
		t.Fatalf("user message = %+v", req.Messages[1])
	}
	asst := req.Messages[2]
	if asst.Role != "assistant" || textContent(asst.Content) != "Checking." || len(asst.ToolCalls) != 1 {
		t.Fatalf("assistant message = %+v", asst)
	}
	if asst.ToolCalls[0].ID != "toolu_1" || asst.ToolCalls[0].Function.Name != "get_weather" ||
		asst.ToolCalls[0].Function.Arguments != `{"city":"Beijing"}` {
		t.Fatalf("tool call = %+v", asst.ToolCalls[0])
	}
	if req.Messages[3].Role != "tool" || req.Messages[3].ToolCallID != "toolu_1" ||
		textContent(req.Messages[3].Content) != "20C sunny" {
		t.Fatalf("tool result message = %+v", req.Messages[3])
	}
	if req.Messages[4].Role != "user" || textContent(req.Messages[4].Content) != "Answer in one line." {
		t.Fatalf("trailing user message = %+v", req.Messages[4])
	}
	specs := parseToolSpecs(req.Tools)
	if len(specs) != 1 || specs[0].Name != "get_weather" || !strings.Contains(string(specs[0].Parameters), `"city"`) {
		t.Fatalf("tools = %+v", specs)
	}
	policy, err := parseToolPolicy(req.ToolChoice, req.ParallelToolCalls)
	if err != nil || policy.Mode != toolChoiceRequired || policy.Parallel {
		t.Fatalf("policy = %+v err=%v", policy, err)
	}
}

func TestAnthropicStreamSinkEvents(t *testing.T) {
	rec := httptest.NewRecorder()
	st := newSSEStream(rec)
	st.begin()
	sink := newAnthropicSink(st, "particle/particle-1")
	sink.Start("", 0)
	_ = sink.Reasoning("think ")
	_ = sink.Reasoning("more")
	_ = sink.Content("Hello ")
	_ = sink.Content("world")
	_ = sink.ToolCalls([]openAIToolCall{{
		ID: "call_1", Type: "function",
		Function: openAIToolFunction{Name: "get_weather", Arguments: `{"city":"Beijing"}`},
	}})
	sink.Finish("tool_calls")

	events, payloads := parseSSE(t, rec.Body.String())
	want := []string{
		"message_start",
		"content_block_start",
		"content_block_delta", "content_block_delta",
		"content_block_delta", // signature_delta
		"content_block_stop",
		"content_block_start",
		"content_block_delta", "content_block_delta",
		"content_block_stop",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	if len(events) != len(want) {
		t.Fatalf("event count=%d want %d:\n%v", len(events), len(want), events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event[%d]=%q want %q", i, events[i], want[i])
		}
		if payloads[i]["type"] != want[i] {
			t.Fatalf("payload[%d].type=%v want %q", i, payloads[i]["type"], want[i])
		}
	}
	// Thinking delta text and signature delta.
	if d := payloads[2]["delta"].(map[string]any); d["type"] != "thinking_delta" || d["thinking"] != "think " {
		t.Fatalf("thinking delta = %+v", d)
	}
	if d := payloads[4]["delta"].(map[string]any); d["type"] != "signature_delta" || d["signature"] == "" {
		t.Fatalf("signature delta = %+v", d)
	}
	// Text deltas.
	if d := payloads[7]["delta"].(map[string]any); d["type"] != "text_delta" || d["text"] != "Hello " {
		t.Fatalf("text delta = %+v", d)
	}
	// Tool use block.
	toolStart := payloads[10]["content_block"].(map[string]any)
	if toolStart["type"] != "tool_use" || toolStart["name"] != "get_weather" || payloads[10]["index"].(float64) != 2 {
		t.Fatalf("tool_use start = %+v", payloads[10])
	}
	if d := payloads[11]["delta"].(map[string]any); d["type"] != "input_json_delta" || d["partial_json"] != `{"city":"Beijing"}` {
		t.Fatalf("input_json_delta = %+v", d)
	}
	md := payloads[13]["delta"].(map[string]any)
	if md["stop_reason"] != "tool_use" {
		t.Fatalf("message_delta = %+v", payloads[13])
	}
}

func TestAnthropicStreamSinkErrorHasNoMessageStop(t *testing.T) {
	rec := httptest.NewRecorder()
	st := newSSEStream(rec)
	st.begin()
	sink := newAnthropicSink(st, "m")
	sink.Start("", 0)
	sink.Error("upstream_error", "boom")
	sink.Finish("stop")
	events, payloads := parseSSE(t, rec.Body.String())
	if len(events) != 2 || events[1] != "error" {
		t.Fatalf("events = %v", events)
	}
	errObj := payloads[1]["error"].(map[string]any)
	if errObj["message"] != "boom" || errObj["type"] != "api_error" {
		t.Fatalf("error payload = %+v", payloads[1])
	}
}

func TestAnthropicMessageResponseNonStream(t *testing.T) {
	out := blockingResult{
		Text:      "Checking.",
		ToolCalls: []openAIToolCall{{ID: "call_1", Type: "function", Function: openAIToolFunction{Name: "get_weather", Arguments: `{"city":"Beijing"}`}}},
	}
	resp := anthropicMessageResponse("m", out)
	if resp["stop_reason"] != "tool_use" || resp["type"] != "message" {
		t.Fatalf("resp = %+v", resp)
	}
	content := resp["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content = %+v", content)
	}
	block := content[1].(map[string]any)
	if block["type"] != "tool_use" || block["name"] != "get_weather" || block["id"] != "call_1" {
		t.Fatalf("tool block = %+v", block)
	}
	input := block["input"].(map[string]any)
	if input["city"] != "Beijing" {
		t.Fatalf("input = %+v", input)
	}
}

func TestResponsesToChatConversion(t *testing.T) {
	raw := `{
		"model":"particle/particle-1",
		"instructions":"Be precise.",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"What is the weather?"}]},
			{"type":"function_call","call_id":"call_abc","name":"get_weather","arguments":"{\"city\":\"Beijing\"}"},
			{"type":"function_call_output","call_id":"call_abc","output":"20C sunny"}
		],
		"tools":[{"type":"function","name":"get_weather","description":"Weather",
			"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],
		"tool_choice":{"type":"function","name":"get_weather"},
		"parallel_tool_calls":false,
		"stream":true
	}`
	var rr responsesRequest
	if err := json.Unmarshal([]byte(raw), &rr); err != nil {
		t.Fatal(err)
	}
	req, err := responsesToChat(&rr)
	if err != nil {
		t.Fatalf("responsesToChat: %v", err)
	}
	if !req.Stream || len(req.Messages) != 4 {
		t.Fatalf("stream=%v messages=%d (%+v)", req.Stream, len(req.Messages), req.Messages)
	}
	if req.Messages[0].Role != "system" || textContent(req.Messages[0].Content) != "Be precise." {
		t.Fatalf("system = %+v", req.Messages[0])
	}
	if req.Messages[1].Role != "user" || textContent(req.Messages[1].Content) != "What is the weather?" {
		t.Fatalf("user = %+v", req.Messages[1])
	}
	asst := req.Messages[2]
	if asst.Role != "assistant" || len(asst.ToolCalls) != 1 || asst.ToolCalls[0].ID != "call_abc" ||
		asst.ToolCalls[0].Function.Name != "get_weather" || asst.ToolCalls[0].Function.Arguments != `{"city":"Beijing"}` {
		t.Fatalf("assistant tool call = %+v", asst)
	}
	if req.Messages[3].Role != "tool" || req.Messages[3].ToolCallID != "call_abc" || textContent(req.Messages[3].Content) != "20C sunny" {
		t.Fatalf("tool output = %+v", req.Messages[3])
	}
	specs := parseToolSpecs(req.Tools)
	if len(specs) != 1 || specs[0].Name != "get_weather" {
		t.Fatalf("tools = %+v", specs)
	}
	policy, err := parseToolPolicy(req.ToolChoice, req.ParallelToolCalls)
	if err != nil || policy.Mode != toolChoiceNamed || policy.Name != "get_weather" || policy.Parallel {
		t.Fatalf("policy = %+v err=%v", policy, err)
	}
}

func TestResponsesStreamSinkEvents(t *testing.T) {
	rec := httptest.NewRecorder()
	st := newSSEStream(rec)
	st.begin()
	sink := newResponsesSink(st, "particle/particle-1")
	sink.Start("", 123)
	_ = sink.Content("Hello ")
	_ = sink.ToolCalls([]openAIToolCall{{
		ID: "call_1", Type: "function",
		Function: openAIToolFunction{Name: "get_weather", Arguments: `{"city":"Beijing"}`},
	}})
	sink.Finish("tool_calls")

	events, payloads := parseSSE(t, rec.Body.String())
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(want) {
		t.Fatalf("event count=%d want %d:\n%v", len(events), len(want), events)
	}
	for i := range want {
		if events[i] != want[i] || payloads[i]["type"] != want[i] {
			t.Fatalf("event[%d]=%q payload.type=%v want %q", i, events[i], payloads[i]["type"], want[i])
		}
		if seq, ok := payloads[i]["sequence_number"].(float64); !ok || int(seq) != i {
			t.Fatalf("payload[%d] sequence_number=%v want %d", i, payloads[i]["sequence_number"], i)
		}
	}
	if payloads[4]["delta"] != "Hello " {
		t.Fatalf("text delta = %+v", payloads[4])
	}
	if payloads[9]["delta"] != `{"city":"Beijing"}` {
		t.Fatalf("arguments delta = %+v", payloads[9])
	}
	completed := payloads[12]["response"].(map[string]any)
	if completed["status"] != "completed" {
		t.Fatalf("completed = %+v", completed)
	}
	output := completed["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output = %+v", output)
	}
	if output[0].(map[string]any)["type"] != "message" || output[1].(map[string]any)["type"] != "function_call" {
		t.Fatalf("output types = %+v", output)
	}
}

func TestResponsesStreamSinkErrorEvent(t *testing.T) {
	rec := httptest.NewRecorder()
	st := newSSEStream(rec)
	st.begin()
	sink := newResponsesSink(st, "m")
	sink.Start("", 123)
	sink.Error("upstream_error", "boom")
	sink.Finish("stop")
	events, payloads := parseSSE(t, rec.Body.String())
	want := []string{"response.created", "response.in_progress", "error", "response.failed"}
	if len(events) != len(want) {
		t.Fatalf("events=%v want=%v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event[%d]=%q want %q", i, events[i], want[i])
		}
	}
	failed := payloads[3]["response"].(map[string]any)
	if failed["status"] != "failed" || failed["error"].(map[string]any)["code"] != "upstream_error" {
		t.Fatalf("failed response = %+v", failed)
	}
}

func TestModelListingCapabilitiesAndRetrieve(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = "test-key"
	cfg.Models.Allow = []string{"particle/particle-1"}
	s := New(cfg, nil, nil, nil)
	mux := http.NewServeMux()
	s.Routes(mux)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Data) != 1 {
		t.Fatalf("list body=%s err=%v", rec.Body.String(), err)
	}
	obj := list.Data[0]
	if obj["supports_reasoning"] != true {
		t.Fatalf("supports_reasoning missing: %+v", obj)
	}
	mods, _ := obj["modalities"].(map[string]any)
	if mods == nil {
		t.Fatalf("modalities missing: %+v", obj)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/models/particle/particle-1", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("retrieve status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["id"] != "particle/particle-1" {
		t.Fatalf("retrieve body=%s err=%v", rec.Body.String(), err)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/models/unknown/model", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdapterAuthAndErrorShapes(t *testing.T) {
	cfg := config.Defaults()
	cfg.APIKey = "test-key"
	s := New(cfg, nil, nil, nil)
	mux := http.NewServeMux()
	s.Routes(mux)

	// Anthropic endpoint: missing key must produce Anthropic's error envelope.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anthropic auth status=%d body=%s", rec.Code, rec.Body.String())
	}
	var aerr struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &aerr); err != nil || aerr.Type != "error" || aerr.Error.Type != "authentication_error" {
		t.Fatalf("anthropic auth body=%s err=%v", rec.Body.String(), err)
	}

	// Anthropic endpoint with valid key but malformed JSON -> 400 Anthropic error.
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{bad`))
	req.Header.Set("x-api-key", "test-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid_request_error"`) {
		t.Fatalf("anthropic invalid body status=%d body=%s", rec.Code, rec.Body.String())
	}

	// count_tokens is local and needs no upstream.
	body := `{"model":"m","system":"You are helpful.","messages":[{"role":"user","content":"hello world"}]}`
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("x-api-key", "test-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("count_tokens status=%d body=%s", rec.Code, rec.Body.String())
	}
	var count struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &count); err != nil || count.InputTokens <= 0 {
		t.Fatalf("count_tokens body=%s err=%v", rec.Body.String(), err)
	}

	// Responses endpoint keeps the OpenAI error envelope.
	req = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"invalid_api_key"`) {
		t.Fatalf("responses auth status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":123}`))
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("responses invalid input status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestResponsesMessageResponseNonStream(t *testing.T) {
	out := blockingResult{
		Text:      "Sunny",
		ToolCalls: []openAIToolCall{{ID: "call_9", Type: "function", Function: openAIToolFunction{Name: "get_weather", Arguments: `{}`}}},
	}
	resp := responsesMessageResponse("m", out)
	if resp["object"] != "response" || resp["status"] != "completed" {
		t.Fatalf("resp = %+v", resp)
	}
	output := resp["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output = %+v", output)
	}
	if output[0].(map[string]any)["type"] != "message" {
		t.Fatalf("message item = %+v", output[0])
	}
	fc := output[1].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_9" || fc["name"] != "get_weather" {
		t.Fatalf("function_call item = %+v", fc)
	}
	usage := resp["usage"].(map[string]any)
	if usage["total_tokens"] != 0 {
		t.Fatalf("usage = %+v", usage)
	}
}
