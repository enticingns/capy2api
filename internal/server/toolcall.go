package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// The gateway exposes Capy's agent as an OpenAI-compatible chat model. When a
// caller sends `tools`, Capy has no way to receive the OpenAI tool schema, so
// the gateway bridges it through the final text: the model is told to answer
// with a small JSON envelope for a tool call and with plain text otherwise.
// This is intentionally a prompt-level bridge; Capy's own device tools stay
// disabled to avoid invisible tool loops that only add latency.

const (
	toolCallSentinel  = "capy_tool_call"
	toolCallsSentinel = "capy_tool_calls"
)

// errInvalidToolCall marks a reply that looked like a tool call but could not
// be used. runWithRotation gives it one corrective retry before returning it.
var errInvalidToolCall = errors.New("invalid tool call")

type toolCallError struct{ reason string }

func (e *toolCallError) Error() string        { return "invalid tool call: " + e.reason }
func (e *toolCallError) Unwrap() error        { return errInvalidToolCall }
func (e *toolCallError) AccountNeutral() bool { return true }

func invalidTool(reason string) error { return &toolCallError{reason: reason} }

type toolSpec struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

type toolChoiceMode string

const (
	toolChoiceAuto     toolChoiceMode = "auto"
	toolChoiceNone     toolChoiceMode = "none"
	toolChoiceRequired toolChoiceMode = "required"
	toolChoiceNamed    toolChoiceMode = "named"
)

// toolPolicy is the request's tool_choice/parallel_tool_calls contract.
// Mode is empty until resolved so callers can distinguish "not parsed yet".
type toolPolicy struct {
	Mode     toolChoiceMode
	Name     string
	Parallel bool
}

func defaultToolPolicy() toolPolicy {
	return toolPolicy{Mode: toolChoiceAuto, Parallel: true}
}

// parseToolPolicy understands the OpenAI string forms plus the legacy
// {"type":"function","function":{"name":...}} object form.
func parseToolPolicy(raw json.RawMessage, parallel *bool) (toolPolicy, error) {
	p := defaultToolPolicy()
	if parallel != nil {
		p.Parallel = *parallel
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return p, nil
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "auto":
			p.Mode = toolChoiceAuto
		case "none":
			p.Mode = toolChoiceNone
		case "required", "any":
			p.Mode = toolChoiceRequired
		default:
			return p, fmt.Errorf("unsupported tool_choice %q", s)
		}
		return p, nil
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return p, errors.New("tool_choice must be a string or an object")
	}
	switch strings.ToLower(strings.TrimSpace(obj.Type)) {
	case "", "auto":
		p.Mode = toolChoiceAuto
	case "none":
		p.Mode = toolChoiceNone
	case "required", "any":
		p.Mode = toolChoiceRequired
	case "function":
		name := strings.TrimSpace(obj.Function.Name)
		if name == "" {
			name = strings.TrimSpace(obj.Name)
		}
		if name == "" {
			return p, errors.New("tool_choice function requires a name")
		}
		p.Mode = toolChoiceNamed
		p.Name = name
	default:
		return p, fmt.Errorf("unsupported tool_choice type %q", obj.Type)
	}
	return p, nil
}

// resolveTools applies tool_choice to the advertised tool list:
//   - none: disable bridging entirely;
//   - named: expose only the requested function (and fail fast if unknown);
//   - required: require at least one valid function tool.
func resolveTools(req *chatRequest) ([]toolSpec, toolPolicy, error) {
	p, err := parseToolPolicy(req.ToolChoice, req.ParallelToolCalls)
	if err != nil {
		return nil, p, err
	}
	specs := parseToolSpecs(req.Tools)
	switch p.Mode {
	case toolChoiceNone:
		specs = nil
	case toolChoiceNamed:
		var filtered []toolSpec
		for _, sp := range specs {
			if sp.Name == p.Name {
				filtered = append(filtered, sp)
				break
			}
		}
		if len(filtered) == 0 {
			return nil, p, fmt.Errorf("tool_choice names unknown tool %q; available: %s", p.Name, toolNames(specs))
		}
		specs = filtered
	case toolChoiceRequired:
		if len(specs) == 0 {
			return nil, p, errors.New("tool_choice requires at least one valid function tool")
		}
	}
	return specs, p, nil
}

type toolDefinition struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// parseToolSpecs reads the OpenAI `tools` array into usable function specs.
// Unknown entries and duplicates are ignored rather than failing the request,
// since many clients send a mixture of function and built-in tool entries.
func parseToolSpecs(raw json.RawMessage) []toolSpec {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var defs []toolDefinition
	if err := json.Unmarshal(raw, &defs); err != nil {
		return nil
	}
	out := make([]toolSpec, 0, len(defs))
	seen := make(map[string]bool, len(defs))
	for _, d := range defs {
		if d.Type != "" && d.Type != "function" {
			continue
		}
		name := strings.TrimSpace(d.Function.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		params := bytes.TrimSpace(d.Function.Parameters)
		if len(params) == 0 || string(params) == "null" {
			params = json.RawMessage(`{"type":"object"}`)
		}
		out = append(out, toolSpec{
			Name:        name,
			Description: strings.TrimSpace(d.Function.Description),
			Parameters:  append(json.RawMessage(nil), params...),
		})
	}
	return out
}

// toolBridgeDirective is prepended for requests carrying tools. It keeps
// Capy's own tools off and asks for a deterministic JSON envelope instead.
func toolBridgeDirective(specs []toolSpec) string {
	return toolBridgeDirectivePolicy(specs, defaultToolPolicy())
}

func toolBridgeDirectivePolicy(specs []toolSpec, p toolPolicy) string {
	var b strings.Builder
	b.WriteString("Answer in text only. Do not call any built-in device tools, run commands, or read or write files.\n")
	b.WriteString("To call a client tool, reply with ONLY a single JSON object in this exact shape, with no markdown fence and no prose around it:\n")
	b.WriteString(`{"capy_tool_call":{"name":"<tool_name>","arguments":{...}}}` + "\n")
	if p.Parallel {
		b.WriteString("If more than one tool call is needed, use " + `{"capy_tool_calls":[{"name":"...","arguments":{...}}]}` + ".\n")
	}
	b.WriteString("Rules:\n")
	b.WriteString("- name must be exactly one of the listed tools\n")
	b.WriteString("- arguments must be a JSON object matching that tool's parameter schema\n")
	b.WriteString("- do not invent tools or parameters\n")
	switch p.Mode {
	case toolChoiceRequired:
		b.WriteString("- you MUST call at least one tool on this turn; do not answer in plain text\n")
	case toolChoiceNamed:
		fmt.Fprintf(&b, "- you MUST call the tool %q on this turn; do not call any other tool and do not answer in plain text\n", p.Name)
	default:
		b.WriteString("- if no tool is needed, answer normally in plain text without the JSON envelope\n")
	}
	if !p.Parallel {
		b.WriteString("- call at most one tool per turn; do not use capy_tool_calls\n")
	}
	b.WriteString("\nClient tools:\n")
	for _, s := range sortedToolSpecs(specs) {
		desc := s.Description
		if desc == "" {
			desc = "(no description)"
		}
		fmt.Fprintf(&b, "- %s: %s\n  parameters (JSON Schema): %s\n", s.Name, desc, canonicalJSON(s.Parameters))
	}
	return strings.TrimSpace(b.String())
}

// toolCatalogDirective is the cache-stable half of the tool bridge prompt: it
// depends only on the sorted tool catalog and a generation tag, never on the
// per-turn tool_choice or parallel_tool_calls values. Changing those values
// therefore keeps the same Capy jam (and its prompt cache) alive; the volatile
// constraint travels in the latest turn via toolTurnPolicyConstraint.
func toolCatalogDirective(specs []toolSpec, generation string) string {
	if generation == "" {
		generation = defaultPromptGeneration
	}
	var b strings.Builder
	b.WriteString("Prompt cache generation: " + generation + ".\n")
	b.WriteString("Answer in text only. Do not call any built-in device tools, run commands, or read or write files.\n")
	b.WriteString("To call a client tool, reply with ONLY a single JSON object in this exact shape, with no markdown fence and no prose around it:\n")
	b.WriteString(`{"capy_tool_call":{"name":"<tool_name>","arguments":{...}}}` + "\n")
	b.WriteString("When more than one tool call is permitted for the turn, you may instead reply with " +
		`{"capy_tool_calls":[{"name":"...","arguments":{...}}]}` + ".\n")
	b.WriteString("Rules:\n")
	b.WriteString("- name must be exactly one of the listed tools\n")
	b.WriteString("- arguments must be a JSON object matching that tool's parameter schema\n")
	b.WriteString("- do not invent tools or parameters\n")
	b.WriteString("- obey any tool policy stated at the end of the user's turn\n")
	b.WriteString("\nClient tools:\n")
	for _, s := range sortedToolSpecs(specs) {
		desc := s.Description
		if desc == "" {
			desc = "(no description)"
		}
		fmt.Fprintf(&b, "- %s: %s\n  parameters (JSON Schema): %s\n", s.Name, desc, canonicalJSON(s.Parameters))
	}
	return strings.TrimSpace(b.String())
}

// toolTurnPolicyConstraint is the per-turn suffix carrying tool_choice and
// parallel_tool_calls. It is appended to the latest user turn only, so it never
// changes the jam-level instruction signature or the cached prefix.
func toolTurnPolicyConstraint(p toolPolicy) string {
	if p.Mode == "" || p.Mode == toolChoiceAuto {
		if !p.Parallel {
			return "Tool policy for this turn: call at most one tool; do not use capy_tool_calls."
		}
		return ""
	}
	switch p.Mode {
	case toolChoiceNone:
		return "Tool policy for this turn: do NOT call any tool; answer normally in plain text without the JSON envelope."
	case toolChoiceRequired:
		msg := "Tool policy for this turn: you MUST call at least one tool using the JSON envelope; do not answer in plain text."
		if !p.Parallel {
			msg += " Call exactly one tool this turn; do not use capy_tool_calls."
		}
		return msg
	case toolChoiceNamed:
		msg := fmt.Sprintf("Tool policy for this turn: you MUST call the tool %q using the JSON envelope; do not call any other tool and do not answer in plain text.", p.Name)
		if !p.Parallel {
			msg += " Call exactly one tool this turn; do not use capy_tool_calls."
		}
		return msg
	default:
		return ""
	}
}

// defaultPromptGeneration is used when config.cache_generation is empty. Bump
// promptTemplateVersion whenever a prompt template change should invalidate
// warm jams; operators can add a config tag on top.
const (
	promptTemplateVersion   = "tools-stable-v2"
	defaultPromptGeneration = promptTemplateVersion
)

func (s *Server) promptGeneration() string {
	if g := strings.TrimSpace(s.cfg.CacheGeneration); g != "" {
		return promptTemplateVersion + "+" + g
	}
	return defaultPromptGeneration
}

func sortedToolSpecs(specs []toolSpec) []toolSpec {
	out := append([]toolSpec(nil), specs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// canonicalJSON renders a JSON value with deterministic key ordering so the
// same schema produces the same directive bytes regardless of client key order.
func canonicalJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return strings.TrimSpace(string(raw))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(b)
}

func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return strings.TrimSpace(string(raw))
}

// openAIToolCall is the wire shape returned in OpenAI responses.
type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIToolFunction `json:"function"`
}

type openAIToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func newToolCallID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "call_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("call_%d", time.Now().UnixNano())
}

// toolCallPrefixState classifies an accumulated assistant prefix:
//
//	0 = empty/whitespace only (keep waiting)
//	1 = could still become a tool-call JSON envelope (keep buffering)
//	2 = definitely ordinary text (flush now)
//
// Ordinary answers that do not start with `{` are flushed on the first delta,
// so the tool bridge adds no latency to the common text path.
func toolCallPrefixState(s string) int {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" {
		return 0
	}
	if strings.HasPrefix(t, "```") {
		nl := strings.IndexByte(t, '\n')
		if nl < 0 {
			return 1
		}
		rest := strings.TrimSpace(t[nl+1:])
		if strings.HasPrefix(rest, "json") {
			rest = strings.TrimSpace(rest[4:])
		} else if strings.HasPrefix(rest, "JSON") {
			rest = strings.TrimSpace(rest[4:])
		}
		t = rest
		if t == "" {
			return 1
		}
	}
	if t[0] != '{' {
		return 2
	}
	rest := strings.TrimLeft(t[1:], " \t\r\n")
	if rest == "" {
		return 1
	}
	if rest[0] != '"' {
		return 2
	}
	key := rest[1:]
	for _, cand := range []string{toolCallSentinel, toolCallsSentinel, "tool_calls", "function_call"} {
		if strings.HasPrefix(cand, key) {
			return 1
		}
		if strings.HasPrefix(key, cand) {
			if len(key) == len(cand) || key[len(cand)] == '"' {
				return 1
			}
		}
	}
	return 2
}

func stripCodeFence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") {
		return t
	}
	if nl := strings.IndexByte(t, '\n'); nl >= 0 {
		t = t[nl+1:]
	} else {
		return t
	}
	t = strings.TrimSpace(t)
	t = strings.TrimSuffix(t, "```")
	return strings.TrimSpace(t)
}

// toolGate buffers only the prefix that could be a tool-call envelope. Once
// the text is clearly ordinary it flushes everything and passes later chunks
// straight through, preserving streaming latency.
type toolGate struct {
	specs     []toolSpec
	policy    toolPolicy
	emitText  func(string) error
	emitTools func([]openAIToolCall) error
	onToken   func()

	buf         strings.Builder
	decided     bool
	textEmitted bool
	toolCalls   int
}

func newToolGate(specs []toolSpec, emitText func(string) error, emitTools func([]openAIToolCall) error, onToken func()) *toolGate {
	return newToolGatePolicy(specs, defaultToolPolicy(), emitText, emitTools, onToken)
}

func newToolGatePolicy(specs []toolSpec, policy toolPolicy, emitText func(string) error, emitTools func([]openAIToolCall) error, onToken func()) *toolGate {
	if policy.Mode == "" {
		policy = defaultToolPolicy()
	}
	return &toolGate{specs: specs, policy: policy, emitText: emitText, emitTools: emitTools, onToken: onToken}
}

func (g *toolGate) forced() bool {
	return g.policy.Mode == toolChoiceRequired || g.policy.Mode == toolChoiceNamed
}

func (g *toolGate) Write(chunk string) error {
	if chunk == "" {
		return nil
	}
	if g.onToken != nil {
		g.onToken()
		g.onToken = nil
	}
	if g.forced() {
		// Forced tool choice must not leak plain text to the client before we
		// know whether a valid tool envelope follows; hold it for Finish so the
		// corrective retry can replace it cleanly.
		g.buf.WriteString(chunk)
		return nil
	}
	if g.decided {
		g.textEmitted = true
		if g.emitText == nil {
			return nil
		}
		return g.emitText(chunk)
	}
	g.buf.WriteString(chunk)
	if toolCallPrefixState(g.buf.String()) == 2 {
		g.decided = true
		text := g.buf.String()
		g.buf.Reset()
		g.textEmitted = true
		if g.emitText != nil {
			return g.emitText(text)
		}
	}
	return nil
}

// Pending reports whether the gate still holds undecided text.
func (g *toolGate) Pending() bool { return !g.decided && g.buf.Len() > 0 }

// Finish resolves the buffered text. A valid tool-call envelope is emitted as
// OpenAI tool_calls; anything else is flushed as normal assistant text.
func (g *toolGate) Finish() error {
	if g.decided {
		return nil
	}
	text := g.buf.String()
	g.buf.Reset()
	forced := g.forced()
	if strings.TrimSpace(text) == "" {
		if forced {
			g.decided = true
			return invalidTool("tool_choice requires a tool call, but the model returned no tool call")
		}
		if text == "" {
			return nil
		}
		g.decided = true
		g.textEmitted = true
		if g.emitText != nil {
			return g.emitText(text)
		}
		return nil
	}
	calls, matched, err := parseToolCallsPolicy(text, g.specs, g.policy)
	if matched {
		if err != nil {
			return err
		}
		g.decided = true
		g.toolCalls = len(calls)
		if g.emitTools == nil {
			return nil
		}
		return g.emitTools(calls)
	}
	if forced {
		g.decided = true
		return invalidTool("tool_choice requires a tool call, but the model answered in plain text")
	}
	g.decided = true
	g.textEmitted = true
	if g.emitText != nil {
		return g.emitText(text)
	}
	return nil
}

func (g *toolGate) ToolCallCount() int { return g.toolCalls }

type rawToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Function  *struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function,omitempty"`
}

func (r rawToolCall) effective() (string, json.RawMessage) {
	name := strings.TrimSpace(r.Name)
	args := r.Arguments
	if r.Function != nil {
		if name == "" {
			name = strings.TrimSpace(r.Function.Name)
		}
		if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
			args = r.Function.Arguments
		}
	}
	return name, args
}

func hasToolEnvelopeKey(body string) bool {
	for _, key := range []string{toolCallSentinel, toolCallsSentinel, "tool_calls", "function_call"} {
		if strings.Contains(body, `"`+key+`"`) {
			return true
		}
	}
	return false
}

// extractToolEnvelopeObject scans for a balanced JSON object containing a
// recognized envelope key. Models occasionally add a short preamble or trailing
// note around an otherwise valid envelope; recovering the object lets the call
// succeed instead of forcing a corrective retry.
func extractToolEnvelopeObject(text string) (string, bool) {
	for pos := 0; pos < len(text); pos++ {
		if text[pos] != '{' {
			continue
		}
		if obj, end, ok := balancedObjectAt(text, pos); ok {
			if hasToolEnvelopeKey(obj) {
				return obj, true
			}
			pos = end
		}
	}
	return "", false
}

func balancedObjectAt(text string, start int) (string, int, bool) {
	depth := 0
	inString, escaped := false, false
	for i := start; i < len(text); i++ {
		c := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1], i, true
			}
		}
	}
	return "", 0, false
}

func parseToolCallsPolicy(text string, specs []toolSpec, p toolPolicy) ([]openAIToolCall, bool, error) {
	calls, matched, err := parseToolCalls(text, specs)
	if !matched || err != nil {
		return calls, matched, err
	}
	if !p.Parallel && len(calls) > 1 {
		return nil, true, invalidTool("parallel tool calls are disabled by parallel_tool_calls=false")
	}
	if p.Mode == toolChoiceNamed {
		for _, c := range calls {
			if c.Function.Name != p.Name {
				return nil, true, invalidTool(fmt.Sprintf("tool_choice requires tool %q, got %q", p.Name, c.Function.Name))
			}
		}
	}
	return calls, true, nil
}

func parseToolCalls(text string, specs []toolSpec) ([]openAIToolCall, bool, error) {
	body := stripCodeFence(text)
	if !hasToolEnvelopeKey(body) {
		return nil, false, nil
	}
	if obj, ok := extractToolEnvelopeObject(body); ok {
		body = obj
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return nil, true, invalidTool("reply is not a valid JSON object: " + err.Error())
	}
	var raws []rawToolCall
	switch {
	case hasRawKey(obj, toolCallsSentinel):
		if err := json.Unmarshal(obj[toolCallsSentinel], &raws); err != nil {
			return nil, true, invalidTool("capy_tool_calls must be an array of {name, arguments}: " + err.Error())
		}
	case hasRawKey(obj, toolCallSentinel):
		var one rawToolCall
		if err := json.Unmarshal(obj[toolCallSentinel], &one); err != nil {
			return nil, true, invalidTool("capy_tool_call must be an object with name and arguments: " + err.Error())
		}
		raws = []rawToolCall{one}
	case hasRawKey(obj, "tool_calls"):
		if err := json.Unmarshal(obj["tool_calls"], &raws); err != nil {
			return nil, true, invalidTool("tool_calls must be an array of tool calls: " + err.Error())
		}
	case hasRawKey(obj, "function_call"):
		var one rawToolCall
		if err := json.Unmarshal(obj["function_call"], &one); err != nil {
			return nil, true, invalidTool("function_call must be an object with name and arguments: " + err.Error())
		}
		raws = []rawToolCall{one}
	default:
		return nil, true, invalidTool("JSON object does not contain capy_tool_call")
	}
	if len(raws) == 0 {
		return nil, true, invalidTool("tool call list is empty")
	}
	byName := make(map[string]toolSpec, len(specs))
	for _, sp := range specs {
		byName[sp.Name] = sp
	}
	calls := make([]openAIToolCall, 0, len(raws))
	for i, rc := range raws {
		name, rawArgs := rc.effective()
		if name == "" {
			return nil, true, invalidTool(fmt.Sprintf("tool call #%d has no name", i+1))
		}
		sp, ok := byName[name]
		if !ok {
			return nil, true, invalidTool(fmt.Sprintf("unknown tool %q; allowed: %s", name, toolNames(specs)))
		}
		args, err := normalizeArguments(rawArgs)
		if err != nil {
			return nil, true, invalidTool(fmt.Sprintf("tool %q: %v", name, err))
		}
		if err := validateToolArguments(sp, args); err != nil {
			return nil, true, invalidTool(fmt.Sprintf("tool %q: %v", name, err))
		}
		calls = append(calls, openAIToolCall{
			ID:       newToolCallID(),
			Type:     "function",
			Function: openAIToolFunction{Name: name, Arguments: args},
		})
	}
	return calls, true, nil
}

func hasRawKey(obj map[string]json.RawMessage, key string) bool {
	_, ok := obj[key]
	return ok
}

func toolNames(specs []toolSpec) string {
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}

func normalizeArguments(raw json.RawMessage) (string, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return "{}", nil
	}
	if t[0] == '"' {
		var inner string
		if err := json.Unmarshal(t, &inner); err != nil {
			return "", errors.New("arguments string is not valid JSON")
		}
		t = []byte(strings.TrimSpace(inner))
		if len(t) == 0 {
			return "{}", nil
		}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(t, &obj); err != nil || obj == nil {
		return "", errors.New("arguments must be a JSON object")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, t); err != nil {
		return "", errors.New("arguments are not valid JSON")
	}
	return buf.String(), nil
}

func validateToolArguments(spec toolSpec, argsJSON string) error {
	if len(bytes.TrimSpace(spec.Parameters)) == 0 {
		return nil
	}
	var schema struct {
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
	}
	if err := json.Unmarshal(spec.Parameters, &schema); err != nil {
		return nil // an unusable schema should not block tool calls
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return errors.New("arguments must be a JSON object")
	}
	for _, name := range schema.Required {
		if _, ok := args[name]; !ok {
			return fmt.Errorf("missing required argument %q", name)
		}
	}
	denyExtra := strings.TrimSpace(string(schema.AdditionalProperties)) == "false"
	for name, raw := range args {
		prop, ok := schema.Properties[name]
		if !ok {
			if denyExtra {
				return fmt.Errorf("unexpected argument %q", name)
			}
			continue
		}
		var ps struct {
			Type json.RawMessage   `json:"type"`
			Enum []json.RawMessage `json:"enum"`
		}
		if json.Unmarshal(prop, &ps) != nil {
			continue
		}
		if typ := schemaTypeName(ps.Type); typ != "" && !matchesJSONType(raw, typ) {
			return fmt.Errorf("argument %q must be of type %s", name, typ)
		}
		if len(ps.Enum) > 0 && !matchesEnum(raw, ps.Enum) {
			return fmt.Errorf("argument %q must be one of the allowed values", name)
		}
	}
	return nil
}

func schemaTypeName(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
		// Union types (for example ["string","null"]) are accepted when any
		// listed type matches; the caller only checks one, so skip strictness.
		return ""
	}
	return ""
}

func matchesJSONType(raw json.RawMessage, typ string) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return typ == "null"
	}
	switch typ {
	case "object":
		return t[0] == '{'
	case "array":
		return t[0] == '['
	case "string":
		return t[0] == '"'
	case "boolean":
		return string(t) == "true" || string(t) == "false"
	case "null":
		return string(t) == "null"
	case "number", "integer":
		var f float64
		if json.Unmarshal(t, &f) != nil {
			return false
		}
		if typ == "integer" {
			return f == math.Trunc(f)
		}
		return true
	}
	return true
}

func matchesEnum(raw json.RawMessage, options []json.RawMessage) bool {
	var val any
	if json.Unmarshal(raw, &val) != nil {
		return false
	}
	got, _ := json.Marshal(val)
	for _, opt := range options {
		var ov any
		if json.Unmarshal(opt, &ov) == nil {
			want, _ := json.Marshal(ov)
			if bytes.Equal(got, want) {
				return true
			}
		}
	}
	return false
}

func toolCorrectionPrompt(specs []toolSpec, reason string) string {
	return toolCorrectionPromptPolicy(specs, reason, defaultToolPolicy())
}

func toolCorrectionPromptPolicy(specs []toolSpec, reason string, p toolPolicy) string {
	msg := "Your previous reply could not be used as a tool call: " + reason + ". " +
		"Reply again with ONLY the JSON object " +
		`{"capy_tool_call":{"name":"<tool_name>","arguments":{...}}}` +
		" using one of these tools: " + toolNames(specs) + ". " +
		"Do not wrap it in markdown, and make arguments a valid JSON object matching the schema. "
	if hint := toolSchemaHint(specs); hint != "" {
		msg += hint + " "
	}
	switch p.Mode {
	case toolChoiceRequired:
		msg += "You MUST call a tool on this turn; plain text is not allowed."
	case toolChoiceNamed:
		msg += fmt.Sprintf("You MUST call the tool %q on this turn; plain text is not allowed.", p.Name)
	default:
		msg += "If no tool is actually needed, answer the user's request in plain text without the JSON envelope."
	}
	if !p.Parallel {
		msg += " Call exactly one tool on this turn."
	}
	return msg
}

// toolSchemaHint renders a compact reminder of the allowed parameter schemas
// for the corrective retry prompt. Very large schemas are truncated so the
// retry prompt stays bounded.
func toolSchemaHint(specs []toolSpec) string {
	if len(specs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, sp := range sortedToolSpecs(specs) {
		schema := canonicalJSON(sp.Parameters)
		if len(schema) > 600 {
			schema = schema[:600] + "…"
		}
		fmt.Fprintf(&b, "%s: %s; ", sp.Name, schema)
	}
	return "Parameter schemas: " + strings.TrimSpace(b.String()) + "."
}
