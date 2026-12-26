package executor

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Captured from Claude Code 2.1.351, 2.1.354 and 2.1.358 on fifteen models: only an
// API key used directly against api.anthropic.com requests the verification status.
func TestCyberVerificationBetaMatchesNativeConditions(t *testing.T) {
	const (
		beta     = "cyber-verification-status-2026-10-26"
		messages = "https://api.anthropic.com/v1/messages?beta=true"
		opus     = `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	)
	cloaked := map[string]string{"api_key": "sk-ant-api03-test", "cloak_mode": "always"}
	for _, testCase := range []struct {
		name     string
		url      string
		attrs    map[string]string
		body     string
		incoming http.Header
		// want is the beta with its neighbours, or empty if it must be absent.
		want string
	}{
		{name: "api key", url: messages, attrs: cloaked, body: opus, want: claudeMidConvSystemClearAtBeta + "," + beta + "," + claudeEffortBeta},
		{name: "api key requested by caller", url: messages, attrs: cloaked, body: opus, incoming: http.Header{"Anthropic-Beta": {beta}}, want: claudeMidConvSystemClearAtBeta + "," + beta + "," + claudeEffortBeta},
		{name: "api key without neighbouring betas", url: messages, attrs: cloaked, body: strings.Replace(opus, "opus-5-6", "haiku-4-5-20251001", 1), want: claudeThinkingTokenCountBeta + "," + beta},
		{name: "claude.ai login", url: messages, attrs: map[string]string{"api_key": "sk-ant-oat01-test"}, body: opus},
		{name: "claude.ai login requested by caller", url: messages, attrs: map[string]string{"api_key": "sk-ant-oat01-test"}, body: opus, incoming: http.Header{"Anthropic-Beta": {beta}}},
		{name: "api key imitating a claude.ai login", url: messages, attrs: map[string]string{"api_key": "sk-ant-api03-test", "fingerprint_profile": "claude-code-cli"}, body: opus},
		{name: "gateway", url: "https://gateway.example.com/v1/messages?beta=true", attrs: cloaked, body: opus},
		{name: "caller-owned api key", url: messages, attrs: map[string]string{"api_key": "sk-ant-api03-test", "cloak_mode": "never"}, body: opus},
		{name: "count tokens", url: "https://api.anthropic.com/v1/messages/count_tokens?beta=true", attrs: cloaked, body: opus},
		{name: "quota probe", url: messages, attrs: cloaked, body: `{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, testCase.url, nil)
			auth := &cliproxyauth.Auth{Attributes: testCase.attrs}
			if errApply := applyClaudeHeaders(request, auth, testCase.attrs["api_key"], false, nil, []byte(testCase.body), &config.Config{}, testCase.incoming, false); errApply != nil {
				t.Fatalf("applyClaudeHeaders() error = %v", errApply)
			}
			got := request.Header.Get("Anthropic-Beta")
			if testCase.want == "" {
				if strings.Contains(got, beta) {
					t.Fatalf("Anthropic-Beta = %q, want no %s", got, beta)
				}
				return
			}
			if !strings.Contains(got, testCase.want) || strings.Count(got, beta) != 1 {
				t.Fatalf("Anthropic-Beta = %q, want it to contain %q once", got, testCase.want)
			}
		})
	}
}
