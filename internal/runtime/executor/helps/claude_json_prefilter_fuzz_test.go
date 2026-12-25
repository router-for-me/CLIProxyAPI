package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

// referenceIsClaudeTitleHelperRequest is isClaudeTitleHelperRequest without
// the jsonMayContainASCII pre-filter (the v8.0.11 implementation).
func referenceIsClaudeTitleHelperRequest(body []byte) bool {
	props := ojson.GetBytes(body, "output_config.format.schema.properties")
	if props.Exists() {
		if props.Get("title").Exists() && len(props.Map()) == 1 {
			return isClaudeTitleHelperInstruction(body)
		}
		return false
	}
	matchesSystemTitleInstruction := func(t string) bool {
		return strings.Contains(t, "naming a coding session") ||
			strings.Contains(t, "Return a short title") ||
			strings.Contains(t, "Write the title in the predominant language")
	}
	system := ojson.GetBytes(body, "system")
	if system.IsArray() {
		for _, part := range system.Array() {
			if matchesSystemTitleInstruction(part.Get("text").String()) {
				return true
			}
		}
	} else if matchesSystemTitleInstruction(system.String()) {
		return true
	}
	messages := ojson.GetBytes(body, "messages")
	if messages.IsArray() {
		for _, msg := range messages.Array() {
			if msg.Get("role").String() == "system" {
				content := msg.Get("content")
				if content.IsArray() {
					for _, part := range content.Array() {
						if matchesSystemTitleInstruction(part.Get("text").String()) {
							return true
						}
					}
				} else if matchesSystemTitleInstruction(content.String()) {
					return true
				}
			}
		}
	}
	return false
}

// referenceClaudePayloadHas1hTTL is ClaudePayloadHas1hTTL without the
// jsonMayContainASCII pre-filter (the v8.0.11 implementation).
func referenceClaudePayloadHas1hTTL(payload []byte) bool {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	if topCC := ojson.GetBytes(payload, "cache_control"); topCC.IsObject() && topCC.Get("ttl").String() == "1h" {
		return true
	}
	has1h := false
	checkBlock := func(item ojson.Result) bool {
		cc := item.Get("cache_control")
		if cc.IsObject() && cc.Get("ttl").String() == "1h" {
			has1h = true
			return false
		}
		return true
	}
	for _, key := range []string{"tools", "system"} {
		if arr := ojson.GetBytes(payload, key); arr.IsArray() {
			arr.ForEach(func(_, item ojson.Result) bool {
				return checkBlock(item)
			})
			if has1h {
				return true
			}
		}
	}
	if messages := ojson.GetBytes(payload, "messages"); messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, item ojson.Result) bool {
					return checkBlock(item)
				})
			}
			return !has1h
		})
	}
	return has1h
}

// bs is one backslash; the seeds below build JSON escapes from it.
const bs = `\`

var prefilterSeeds = []string{
	``,
	`{}`,
	`not json`,
	`{"system":"naming a coding session"}`,
	`{"system":"naming a` + bs + `u0020coding session"}`,
	`{"system":[{"text":"Return a short ` + bs + `u0074itle"}]}`,
	`{"system":"Return a short title`,
	`{"messages":[{"role":"system","content":[{"text":"Write the title in the predominant language"}]}]}`,
	`{"messages":[{"role":"system","content":"naming a coding session"}`,
	`{"output_config":{"format":{"schema":{"properties":{"title":{}}}}},"messages":[{"content":"<session>"}]}`,
	`{"output_` + bs + `u0063onfig":{"format":{"schema":{"properties":{"title":{}}}}},"system":"Return a short title"}`,
	`{"output_config":{"format":{"schema":{"properties":{"title":{},"x":{}}}}}}`,
	`{"system":"` + bs + `ud83d` + bs + `ude00 naming a coding session"}`,
	`{"system":"` + bs + `/naming a coding session` + bs + `"}`,
	`{"system":"` + bs + bs + `u0041 naming"}`,
	`{"system":"` + bs + `u00`,
	`{"messages":[{"content":[{"cache_control":{"ttl":"1h"}}]}]}`,
	`{"messages":[{"content":[{"cache_control":{"ttl":"` + bs + `u0031h"}}]}]}`,
	`{"tools":[{"cache_control":{"ttl":"1` + bs + `u0068"}}]}`,
	`{"system":[{"cache_control":{"ttl":"5m"}}],"note":"1h"}`,
	`{"tools":[{"cache_control":{"ttl":"1h"}}]}`,
	`{"messages":[{"content":[{"cache_control":{"ttl":1}}]}]}`,
	`{"model":"claude-opus-5-6","output_config":{"effort":"high"},"messages":[{"role":"user","content":"hello"}]}`,
	`{"model":"claude-opus-5-6","output_config":{"effort":"high"},"messages":[{"role":"user","content":"<session>snippet</session>"}]}`,
	`{"messages":[{"role":"sys` + bs + `u0074em","content":"naming a coding session"}]}`,
	`{"system":[{"cache_control":{"ttl":"1h"}}],"broken":`,
	`{"model":"a","model":"b","system":[{"type":"text","text":"Return a short title"}],"system":"ignored"}`,
}

func checkPrefilterEquivalence(t *testing.T, body []byte) {
	t.Helper()
	wantTitle := referenceIsClaudeTitleHelperRequest(body)
	if got := isClaudeTitleHelperRequest(body); got != wantTitle {
		t.Fatalf("isClaudeTitleHelperRequest(%q) = %v, reference %v", body, got, wantTitle)
	}
	want1h := referenceClaudePayloadHas1hTTL(body)
	if got := ClaudePayloadHas1hTTL(body); got != want1h {
		t.Fatalf("ClaudePayloadHas1hTTL(%q) = %v, reference %v", body, got, want1h)
	}
	summary := ParseClaudeRequestBodySummary(body)
	if got := summary.Has1hTTL(); got != want1h {
		t.Fatalf("summary.Has1hTTL(%q) = %v, reference %v", body, got, want1h)
	}
	// On malformed JSON, ojson.Result.ForEach and ojson.Get may disagree (e.g.
	// leading commas like {,"system":...}); on valid JSON every classifier must
	// match the standalone helpers identically, and malformed inputs must not panic.
	if ojson.ValidBytes(body) {
		if got := summary.IsTitleHelper(); got != wantTitle {
			t.Fatalf("summary.IsTitleHelper(%q) = %v, reference %v", body, got, wantTitle)
		}
		if got, want := summary.IsQuotaProbe(), IsClaudeQuotaProbeRequest(body); got != want {
			t.Fatalf("summary.IsQuotaProbe(%q) = %v, standalone %v", body, got, want)
		}
		if got, want := summary.IsProbeOrHelper(), IsClaudeProbeOrHelperRequest(body); got != want {
			t.Fatalf("summary.IsProbeOrHelper(%q) = %v, standalone %v", body, got, want)
		}
		if got, want := summary.IsSubagentBody(), IsClaudeSubagentRequest(nil, body); got != want {
			t.Fatalf("summary.IsSubagentBody(%q) = %v, standalone %v", body, got, want)
		}
	} else {
		_ = summary.IsProbeOrHelper()
		_ = summary.IsSubagentBody()
	}
}

func TestPrefilterMatchesReferenceOnSeeds(t *testing.T) {
	for _, seed := range prefilterSeeds {
		checkPrefilterEquivalence(t, []byte(seed))
	}
}

// FuzzPrefilterMatchesReference checks the pre-filtered classifiers against
// the full walks on arbitrary bytes: go test -fuzz FuzzPrefilterMatchesReference
func FuzzPrefilterMatchesReference(f *testing.F) {
	for _, seed := range prefilterSeeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		checkPrefilterEquivalence(t, body)
	})
}
