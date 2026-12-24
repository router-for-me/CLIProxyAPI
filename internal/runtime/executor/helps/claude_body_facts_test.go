package helps

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestClaudeBodyFactsMatchBody(t *testing.T) {
	paths := []string{"model", "max_tokens", "messages", "system", "tools", "speed", "thread", "thinking",
		"thinking.type", "thinking.block_binding", "output_config.timing", "thread.previous_message_id"}
	headers := []http.Header{nil, {"X-Claude-Code-Agent-Id": {"a"}}, {"Anthropic-Beta": {"extended-cache-ttl-2025-04-11"}}}
	for name, body := range map[string]string{
		"empty":              ``,
		"object":             `{"model":"m","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive","block_binding":null},"speed":"fast"}`,
		"duplicate keys":     `{"model":"first","thinking":{"type":"a"},"model":"second","thinking":{"type":"b"}}`,
		"later duplicate":    `{"thinking":{"type":"a"},"thinking":{"block_binding":{}}}`,
		"escaped key":        `{"mod\u0065l":"m","thinking":{"typ\u0065":"disabled"}}`,
		"parent is a string": `{"thinking":"{\"type\":\"disabled\"}","thread":"x"}`,
		"parent is an array": `{"thinking":[{"type":"disabled"}],"thread":[]}`,
		"parent is null":     `{"thinking":null,"output_config":null}`,
		"truncated":          `{"model":"m","thinking":{"type":"disabled"},"messages":[{"role":"us`,
		"trailing data":      `{"model":"m"} {"speed":"fast"}`,
		"array":              `[{"model":"m"}]`,
		"string":             `"{\"model\":\"m\"}"`,
		"quota probe":        `{"max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`,
		"title helper":       `{"system":"Return a short title","messages":[{"role":"user","content":"x"}]}`,
		"subagent":           `{"system":[{"type":"text","text":"cc_is_subagent=true"}]}`,
		"1h ttl":             `{"messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(body)
			facts := NewClaudeBodyFacts(raw)
			for _, path := range paths {
				got, want := facts.Get(path), ojson.GetBytesNoCopy(raw, path)
				if got.Type != want.Type || got.Raw != want.Raw || got.String() != want.String() {
					t.Errorf("Get(%q) = %v %q, want %v %q", path, got.Type, got.Raw, want.Type, want.Raw)
				}
			}
			// Twice: the second answer comes from the kept result.
			for range 2 {
				if got, want := facts.IsQuotaProbe(), IsClaudeQuotaProbeRequest(raw); got != want {
					t.Errorf("IsQuotaProbe() = %v, want %v", got, want)
				}
				if got, want := facts.IsProbeOrHelper(), IsClaudeProbeOrHelperRequest(raw); got != want {
					t.Errorf("IsProbeOrHelper() = %v, want %v", got, want)
				}
				if got, want := facts.Has1hTTL(), ClaudePayloadHas1hTTL(raw); got != want {
					t.Errorf("Has1hTTL() = %v, want %v", got, want)
				}
				for _, header := range headers {
					if got, want := facts.IsSubagent(header), IsClaudeSubagentRequest(header, raw); got != want {
						t.Errorf("IsSubagent(%v) = %v, want %v", header, got, want)
					}
					if got, want := facts.SubagentRequests1h(header), ClaudeSubagentRequests1h(header, raw); got != want {
						t.Errorf("SubagentRequests1h(%v) = %v, want %v", header, got, want)
					}
				}
			}
		})
	}
}
