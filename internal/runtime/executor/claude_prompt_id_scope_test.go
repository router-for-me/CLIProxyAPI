package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// upstreamPromptID sends one request through a fresh executor and returns the
// prompt ID Anthropic would see, checking that header and billing tag agree.
func upstreamPromptID(t *testing.T, authID string, headers http.Header, payload []byte) string {
	t.Helper()
	var header, billing string
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		billing = ojson.GetBytes(body, "system.0.text").String()
		for name, values := range req.Header {
			if strings.EqualFold(name, "X-Claude-Code-Prompt-Id") && len(values) > 0 {
				header = values[0]
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_scope","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         authID,
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-prompt-scope"},
	}
	if _, errExec := NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         headers,
	}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	tag := extractTag(billing, "cc_prompt_id=")
	if !helps.IsValidClaudePromptID(tag) {
		t.Fatalf("billing = %q, want a valid cc_prompt_id", billing)
	}
	if header != tag {
		t.Fatalf("X-Claude-Code-Prompt-Id = %q, want billing cc_prompt_id %q", header, tag)
	}
	return tag
}

// A prompt ID derived only from the message text is identical for the same text
// on every account, so it links accounts and unrelated conversations upstream.
func TestClaudePromptIDIsScopedToCredentialAndSession(t *testing.T) {
	const (
		turn1 = `{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`
		turn2 = `{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"ok"},{"role":"user","content":"continue"}]}`
	)
	session := func(id string) http.Header {
		return http.Header{"User-Agent": {"third-party-client/1.0"}, "X-Session-Affinity": {id}}
	}
	const sessionA, sessionB = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"

	base := upstreamPromptID(t, t.Name()+"-a", session(sessionA), []byte(turn1))
	if got := upstreamPromptID(t, t.Name()+"-b", session(sessionA), []byte(turn1)); got == base {
		t.Errorf("two credentials share prompt ID %s for the same session", got)
	}
	if got := upstreamPromptID(t, t.Name()+"-a", session(sessionB), []byte(turn1)); got == base {
		t.Errorf("two sessions share prompt ID %s for the same text", got)
	}
	if got := upstreamPromptID(t, t.Name()+"-a", session(sessionA), []byte(turn2)); got != base {
		t.Errorf("prompt ID changed within a conversation: %s, want %s", got, base)
	}

	// Without any session signal the ID must still survive the next turn.
	noSession := http.Header{"User-Agent": {"third-party-client/1.0"}}
	anonymous := upstreamPromptID(t, t.Name()+"-c", noSession, []byte(turn1))
	if got := upstreamPromptID(t, t.Name()+"-c", noSession, []byte(turn2)); got != anonymous {
		t.Errorf("prompt ID without a session changed across turns: %s, want %s", got, anonymous)
	}

	// Some clients send a billing header whose cch changes on every request, which
	// also changes the content-derived session. The prompt ID must not follow it.
	billed := func(cch, rest string) []byte {
		return []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351.abc; cc_entrypoint=cli; cch=` + cch + `;"},{"type":"text","text":"instructions"}],"messages":[{"role":"user","content":"hello"}` + rest + `]}`)
	}
	billedFirst := upstreamPromptID(t, t.Name()+"-f", noSession, billed("aaaaa", ""))
	if got := upstreamPromptID(t, t.Name()+"-f", noSession, billed("bbbbb", `,{"role":"assistant","content":"ok"},{"role":"user","content":"continue"}`)); got != billedFirst {
		t.Errorf("prompt ID followed the per-request cch: %s, want %s", got, billedFirst)
	}

	// Native Claude Code keeps its own session ID on every credential, so the
	// credential itself has to separate the prompt IDs.
	native := buildIssue8671NativePayload(t, "x-anthropic-billing-header: cc_version=2.1.351.000; cc_entrypoint=cli;", "hello")
	nativeHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.351 (external, cli)")
	first := upstreamPromptID(t, t.Name()+"-d", nativeHeaders, native)
	if got := upstreamPromptID(t, t.Name()+"-e", nativeHeaders, native); got == first {
		t.Errorf("two credentials share prompt ID %s for one native session", got)
	}
}
