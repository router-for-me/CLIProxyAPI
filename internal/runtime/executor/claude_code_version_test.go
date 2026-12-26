package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A release between two turns must not change an unsigned billing header, which a gateway
// caches as part of the prompt. A signed one differs in every request anyway.
func TestClaudeExecutorVersionBetweenTurns(t *testing.T) {
	const before, after = "2.1.88888", "2.1.99999"
	for _, testCase := range []struct {
		name         string
		attributes   map[string]string
		wantNextTurn string
	}{
		{name: "gateway", attributes: map[string]string{"api_key": "sk-test", "cloak_mode": "always", "base_url": "https://gateway.example.com"}, wantNextTurn: before},
		{name: "gateway with CLI profile", attributes: map[string]string{"api_key": "sk-test", "fingerprint_profile": "claude-code-cli", "base_url": "https://gateway.example.com"}, wantNextTurn: before},
		{name: "API key", attributes: map[string]string{"api_key": "sk-test", "cloak_mode": "always"}, wantNextTurn: before},
		{name: "signed API key", attributes: map[string]string{"api_key": "sk-test", "fingerprint_profile": "claude-code-cli"}, wantNextTurn: after},
		{name: "signed login", attributes: map[string]string{"api_key": "sk-ant-oat01-test"}, wantNextTurn: after},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var system, userAgent string
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				system, userAgent = ojson.GetBytes(body, "system.0.text").String(), req.Header.Get("User-Agent")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","model":"claude-opus-5-6","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
				}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{ID: "version-between-turns-" + testCase.name, Attributes: testCase.attributes, Metadata: claudeOAuthTestMetadata()}
			executor := NewClaudeExecutor(&config.Config{})
			assertVersion := func(messages, want string) {
				t.Helper()
				request := cliproxyexecutor.Request{Model: "claude-opus-5-6", Payload: []byte(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[` + messages + `]}`)}
				if _, errExecute := executor.Execute(ctx, auth, request, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}); errExecute != nil {
					t.Fatal(errExecute)
				}
				if !strings.Contains(system, "cc_version="+want+".") || userAgent != "claude-cli/"+want+" (external, cli)" {
					t.Fatalf("billing header %q and User-Agent %q, want version %s in both", system, userAgent, want)
				}
			}

			const firstTurn = `{"role":"user","content":"hello"}`
			t.Cleanup(helps.SetClaudeCodeVersionForTest(before))
			assertVersion(firstTurn, before)
			helps.SetClaudeCodeVersionForTest(after)
			assertVersion(firstTurn+`,{"role":"assistant","content":"hi"},{"role":"user","content":"and now?"}`, testCase.wantNextTurn)
			assertVersion(`{"role":"user","content":"another conversation"}`, after)
		})
	}
}

// A release refresh that lands while a request is being built must not leave the
// billing header and the User-Agent on different versions.
func TestClaudeExecutorKeepsOneVersionPerRequestAcrossRefresh(t *testing.T) {
	const before, after = "2.1.88888", "2.1.99999"
	for _, stabilize := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("stabilize=%t/stream=%t", stabilize, stream), func(t *testing.T) {
				t.Cleanup(helps.SetClaudeCodeVersionForTest(before))
				refreshed := false
				// Cloaking asks for the date after it has read the billing version
				// and before the request headers are built.
				claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time {
					helps.SetClaudeCodeVersionForTest(after)
					refreshed = true
					return time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
				}
				t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })

				cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{StabilizeDeviceProfile: &stabilize}}
				body, headers := runClaudeExecutorCapture(t, cfg, "always", stream, "claude-opus-5-6",
					[]byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hello"}]}`))
				if !refreshed {
					t.Fatal("the refresh did not land while the request was being built")
				}
				if got, want := headers.Get("User-Agent"), "claude-cli/"+before+" (external, cli)"; got != want {
					t.Errorf("User-Agent = %q, want %q", got, want)
				}
				if got, want := ojson.GetBytes(body, "system.0.text").String(), "cc_version="+before+"."+computeFingerprint("hello", before)+";"; !strings.Contains(got, want) {
					t.Errorf("billing header = %q, want it to contain %q", got, want)
				}
			})
		}
	}
}
