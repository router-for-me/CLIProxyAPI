package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestApplyClaudeCloakingDropsDefaultAutoToolChoiceIssue9414(t *testing.T) {
	tests := []struct {
		name       string
		choice     string
		cloakMode  string
		wantExists bool
	}{
		{name: "exact auto dropped when cloaked", choice: `{"type":"auto"}`},
		{name: "auto with disable parallel true kept", choice: `{"type":"auto","disable_parallel_tool_use":true}`, wantExists: true},
		{name: "auto with disable parallel false kept", choice: `{"type":"auto","disable_parallel_tool_use":false}`, wantExists: true},
		{name: "any kept", choice: `{"type":"any"}`, wantExists: true},
		{name: "tool kept", choice: `{"type":"tool","name":"lookup"}`, wantExists: true},
		{name: "none kept", choice: `{"type":"none"}`, wantExists: true},
		{name: "exact auto kept when not cloaked", choice: `{"type":"auto"}`, cloakMode: "never", wantExists: true},
		{name: "auto with extra key kept", choice: `{"type":"auto","name":"lookup"}`, wantExists: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := []byte(`{"model":"claude-opus-5-5","max_tokens":1024,"tools":[{"name":"lookup","description":"lookup","input_schema":{"type":"object"}}],"tool_choice":` + tt.choice + `,"messages":[{"role":"user","content":"hello"}]}`)
			auth := directClaudeOAuthAuth()
			if tt.cloakMode != "" {
				auth.Attributes["cloak_mode"] = tt.cloakMode
			}

			got, cloaked, err := applyCloaking(directClaudeMessagesContext(), &config.Config{}, auth, payload, "sk-ant-oat-direct-messages-test", false, false)
			if err != nil {
				t.Fatalf("applyCloaking() error = %v", err)
			}
			if wantCloaked := tt.cloakMode != "never"; cloaked != wantCloaked {
				t.Fatalf("applyCloaking() cloaked = %v, want %v", cloaked, wantCloaked)
			}
			if exists := ojson.GetBytes(got, "tool_choice").Exists(); exists != tt.wantExists {
				t.Fatalf("tool_choice exists = %v, want %v; body: %s", exists, tt.wantExists, got)
			}
			if tt.wantExists && ojson.GetBytes(got, "tool_choice").Raw != tt.choice {
				t.Fatalf("tool_choice = %s, want %s", ojson.GetBytes(got, "tool_choice").Raw, tt.choice)
			}
		})
	}
}

func TestApplyClaudeCloakingKeepsAutoToolChoiceOnProbeIssue9414(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":1,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"quota"}]}`)
	got, cloaked, err := applyCloaking(directClaudeMessagesContext(), &config.Config{}, directClaudeOAuthAuth(), payload, "sk-ant-oat-direct-messages-test", false, false)
	if err != nil {
		t.Fatalf("applyCloaking() error = %v", err)
	}
	if !cloaked {
		t.Fatal("applyCloaking() cloaked = false, want true")
	}
	if gotChoice := ojson.GetBytes(got, "tool_choice").Raw; gotChoice != `{"type":"auto"}` {
		t.Fatalf("probe tool_choice = %s, want exact auto kept; body: %s", gotChoice, got)
	}
}

func TestClaudeExecutorCloakedAutoToolChoicePayloadRuleRemainsFinalIssue9414(t *testing.T) {
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","model":"claude-opus-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "claude-opus-5-5"}},
		Params: map[string]any{"tool_choice": map[string]any{"type": "auto"}},
	}}}}
	auth := directClaudeOAuthAuth()
	auth.Attributes["base_url"] = "https://api.anthropic.com"
	payload := []byte(`{"model":"claude-opus-5-5","max_tokens":1024,"tools":[{"name":"lookup","description":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"hello"}]}`)

	_, err := NewClaudeExecutor(cfg).Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-opus-5-5",
		Payload: payload,
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := ojson.GetBytes(seenBody, "tool_choice.type").String(); got != "auto" {
		t.Fatalf("payload rule tool_choice.type = %q, want auto; body: %s", got, seenBody)
	}
}
