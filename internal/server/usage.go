package server

import "capy2api/internal/upstream"

// Count committed events already read by the exchange. Do not block the
// response on a second HTTP request when a transport omits accounting.
type turnUsage struct{ upstream.Usage }

func (u *turnUsage) add(v *upstream.Usage) {
	if v == nil {
		return
	}
	u.InputTokens += v.InputTokens
	u.OutputTokens += v.OutputTokens
	u.CacheReadTokens += v.CacheReadTokens
	u.CacheWriteTokens += v.CacheWriteTokens
	u.ReasoningTokens += v.ReasoningTokens
}
func (u turnUsage) openAI(input, output string) map[string]any {
	return map[string]any{input: u.InputTokens, output: u.OutputTokens, "total_tokens": u.InputTokens + u.OutputTokens, input + "_details": map[string]any{"cached_tokens": u.CacheReadTokens}, output + "_details": map[string]any{"reasoning_tokens": u.ReasoningTokens}}
}
func (u turnUsage) chat() map[string]any      { return u.openAI("prompt_tokens", "completion_tokens") }
func (u turnUsage) responses() map[string]any { return u.openAI("input_tokens", "output_tokens") }
func (u turnUsage) anthropic() map[string]any {
	return map[string]any{"input_tokens": max(0, u.InputTokens-u.CacheReadTokens-u.CacheWriteTokens), "output_tokens": u.OutputTokens, "cache_read_input_tokens": u.CacheReadTokens, "cache_creation_input_tokens": u.CacheWriteTokens}
}
