package executor

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// BenchmarkApplyClaudeHeadersLargeBody builds the upstream headers for a native
// Claude Code turn over a long conversation: 4 MB, 60% of it screenshots, with
// the top-level keys Claude Code sends after messages.
func BenchmarkApplyClaudeHeadersLargeBody(b *testing.B) {
	var sb strings.Builder
	sb.WriteString(`{"model":"claude-opus-5-5","messages":[`)
	output := strings.Repeat(`line of tool output with \"quotes\", tabs\t and a reset `, 40)
	image := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 10000)
	for i := range 700 {
		fmt.Fprintf(&sb, `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"ls"}}]},`, i)
		fmt.Fprintf(&sb, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":[{"type":"text","text":"%s"}`, i, output)
		if i%70 == 0 {
			fmt.Fprintf(&sb, `,{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}`, image)
		}
		sb.WriteString(`]}]},`)
	}
	sb.WriteString(`{"role":"user","content":[{"type":"text","text":"go on","cache_control":{"type":"ephemeral","ttl":"1h"}}]}],`)
	sb.WriteString(`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354; cc_entrypoint=cli;"},{"type":"text","text":"You are Claude Code."}],`)
	sb.WriteString(`"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"metadata":{"user_id":"u"},"max_tokens":64000,`)
	sb.WriteString(`"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"stream":true}`)
	body := []byte(sb.String())

	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "sk-ant-oat01-bench"}}
	incoming := http.Header{
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,effort-2025-11-24"},
		"User-Agent":     {"claude-cli/2.1.354 (external, cli)"},
	}
	cfg := &config.Config{}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		req, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", http.NoBody)
		if errRequest != nil {
			b.Fatal(errRequest)
		}
		if errHeaders := applyClaudeHeaders(req, auth, "sk-ant-oat01-bench", true, nil, body, cfg, incoming, true, "11111111-1111-4111-8111-111111111111"); errHeaders != nil {
			b.Fatal(errHeaders)
		}
	}
}
