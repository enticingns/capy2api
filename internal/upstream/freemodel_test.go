package upstream

import (
	"encoding/json"
	"testing"
)

// Real catalogue shapes captured 2026-12-01. The distinction that matters:
// a null pricing object is NOT a free model, while an explicit 0/0 is.
//
// particle/particle-1 is the only zero-priced model; the cyber models report
// pricing:null and were wrongly classified as free until Pricing became a
// pointer.
const catalogSnippet = `[
  {"id":"particle/particle-1","name":"Particle-1","provider":"particle","auth":"capy",
   "pricing":{"input":0,"output":0,"cacheRead":0},"ads":null,"unavailable":null},
  {"id":"openai/gpt-6-cyber","name":"GPT-6 Cyber","provider":"openai","auth":"capy",
   "pricing":null,"ads":null,"unavailable":null},
  {"id":"openai/gpt-5.6-cyber","name":"GPT-5.6 Cyber","provider":"openai","auth":"capy",
   "pricing":null,"ads":null,"unavailable":null},
  {"id":"anthropic/claude-opus-5-5","name":"Claude Opus 5.5","provider":"anthropic","auth":"capy",
   "pricing":{"input":5,"output":25,"cacheRead":0.5},"ads":null,"unavailable":null}
]`

func decodeCatalog(t *testing.T) []Model {
	t.Helper()
	var out []Model
	if err := json.Unmarshal([]byte(catalogSnippet), &out); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	return out
}

func TestNullPricingIsNotFree(t *testing.T) {
	for _, m := range decodeCatalog(t) {
		switch m.ID {
		case "openai/gpt-6-cyber", "openai/gpt-5.6-cyber":
			if m.IsFree() {
				t.Fatalf("%s has pricing:null and must not be treated as free", m.ID)
			}
			if m.Pricing != nil {
				t.Fatalf("%s pricing should decode to nil", m.ID)
			}
		}
	}
}

func TestZeroPricingIsFree(t *testing.T) {
	for _, m := range decodeCatalog(t) {
		if m.ID == "particle/particle-1" && !m.IsFree() {
			t.Fatal("particle/particle-1 has pricing 0/0 and must be free")
		}
	}
}

func TestPaidModelIsNotFree(t *testing.T) {
	for _, m := range decodeCatalog(t) {
		if m.ID == "anthropic/claude-opus-5-5" && m.IsFree() {
			t.Fatal("a model priced 5/25 must not be free")
		}
	}
}

func TestFreeModelUnion(t *testing.T) {
	// Reproduce ListFreeModels's merge logic over the two sources without HTTP.
	var got []string
	seen := map[string]bool{}
	for _, m := range decodeCatalog(t) {
		if m.IsFree() && !seen[m.ID] {
			seen[m.ID] = true
			got = append(got, m.ID)
		}
	}
	// routing source
	for _, id := range []string{
		"deepseek/deepseek-v4.1-flash-ads",
		"zai/glm-5.3-flash-ads",
	} {
		if !seen[id] {
			seen[id] = true
			got = append(got, id)
		}
	}
	want := map[string]bool{
		"particle/particle-1":              true,
		"deepseek/deepseek-v4.1-flash-ads": true,
		"zai/glm-5.3-flash-ads":            true,
	}
	if len(got) != len(want) {
		t.Fatalf("free set = %v (len %d), want %d entries", got, len(got), len(want))
	}
	for _, id := range got {
		if !want[id] {
			t.Fatalf("unexpected free model %q in %v", id, got)
		}
	}
}
