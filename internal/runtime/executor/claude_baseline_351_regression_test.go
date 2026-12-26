package executor

import (
	"net/http"
	"net/http/httptest"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestApplyClaudeHeadersUsesMeasuredBaseline351RequestClass(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: "baseline-351", Metadata: map[string]any{"access_token": "sk-ant-oat01-baseline-351"}}
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
	body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}]}`)

	if errApply := applyClaudeHeaders(req, auth, "sk-ant-oat01-baseline-351", false, nil, body, nil, nil, false); errApply != nil {
		t.Fatalf("applyClaudeHeaders() error = %v", errApply)
	}
	if got, want := req.Header.Get("User-Agent"), defaultClaudeUserAgent(); got != want {
		t.Errorf("User-Agent = %q, want measured baseline %q", got, want)
	}
	if got := req.Header.Get("X-Claude-1P-Request-Class"); got != "main" {
		t.Errorf("X-Claude-1P-Request-Class = %q, want main", got)
	}
}

func TestApplyClaudeHeadersRequestClassPatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		version string
		want1P  string
	}{
		{version: "2.1.321", want1P: ""},
		{version: "2.1.345", want1P: "main"},
		{version: "2.1.346", want1P: "main"},
		{version: "2.1.351", want1P: "main"},
		{version: "2.1.354", want1P: "main"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			auth := &cliproxyauth.Auth{ID: "baseline-" + tc.version, Metadata: map[string]any{"access_token": "sk-ant-oat01-baseline"}}
			req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
			body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}]}`)
			incoming := http.Header{"User-Agent": {"claude-cli/" + tc.version + " (external, cli)"}}

			if errApply := applyClaudeHeaders(req, auth, "sk-ant-oat01-baseline", false, nil, body, nil, incoming, true); errApply != nil {
				t.Fatalf("applyClaudeHeaders() error = %v", errApply)
			}
			if got := req.Header.Get("X-Claude-1P-Request-Class"); got != tc.want1P {
				t.Errorf("X-Claude-1P-Request-Class = %q, want %q", got, tc.want1P)
			}
			if got := req.Header.Get("X-Claude-Code-Request-Class"); got != "main" {
				t.Errorf("X-Claude-Code-Request-Class = %q, want legacy main", got)
			}
		})
	}
}
