package executor

import (
	"bytes"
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

func buildIssue8671NativePayload(t *testing.T, billingText, userText string) []byte {
	t.Helper()
	doc := ojson.NewDoc([]byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"system":[{"type":"text","text":""},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>date</system-reminder>"},{"type":"text","text":""}]}],"metadata":{"user_id":""}}`))
	if errSet := doc.Set("system.0.text", billingText); errSet != nil {
		t.Fatal(errSet)
	}
	if errSet := doc.Set("messages.0.content.1.text", userText); errSet != nil {
		t.Fatal(errSet)
	}
	if errSet := doc.Set("metadata.user_id", claudeNativeHelperUserID); errSet != nil {
		t.Fatal(errSet)
	}
	return doc.Bytes()
}

func buildIssue8671NativeHeaders(userAgent string) http.Header {
	return http.Header{
		"User-Agent":                  {userAgent},
		"X-App":                       {"cli"},
		"Anthropic-Beta":              {"claude-code-20250219,oauth-2025-04-20,extended-cache-ttl-2025-04-11"},
		"X-Stainless-Package-Version": {"0.129.0"},
		"X-Stainless-Runtime-Version": {"v26.12.2"},
		"X-Stainless-Os":              {"MacOS"},
		"X-Stainless-Arch":            {"arm64"},
	}
}

func newIssue8671Config(stabilize bool) *config.Config {
	return &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent:              "claude-cli/2.1.354 (external, cli)",
			PackageVersion:         "0.128.0",
			RuntimeVersion:         "v26.12.1",
			OS:                     "MacOS",
			Arch:                   "arm64",
			StabilizeDeviceProfile: &stabilize,
		},
	}
}

func TestClaudeExecutor_StabilizeDeviceProfileAlignsBillingAndEntrypoint_Issue8671(t *testing.T) {
	const userPrompt = "Explain the Claude billing header fingerprint."
	clientFP := computeFingerprint(userPrompt, "2.1.331")
	baselineFP := computeFingerprint(userPrompt, "2.1.354")
	if clientFP == baselineFP {
		t.Fatalf("test prompt produced identical fingerprints %q for 2.1.331 and 2.1.354", clientFP)
	}
	incomingBilling := "x-anthropic-billing-header: cc_version=2.1.331." + clientFP + "; cc_entrypoint=sdk-cli;"
	wantBillingPrefix := "x-anthropic-billing-header: cc_version=2.1.354." + baselineFP + "; cc_entrypoint=sdk-cli; cch="

	for _, path := range []string{"messages", "stream"} {
		t.Run(path, func(t *testing.T) {
			helps.ResetClaudeDeviceProfileCache()
			t.Cleanup(helps.ResetClaudeDeviceProfileCache)

			var seenBody []byte
			var seenHeaders http.Header
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var errRead error
				seenBody, errRead = io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				seenHeaders = req.Header.Clone()
				contentType := "application/json"
				respBody := `{"id":"msg_8671","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
				if path == "stream" {
					contentType = "text/event-stream"
					respBody = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_8671\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {contentType}},
					Body:       io.NopCloser(strings.NewReader(respBody)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{
				ID:         "auth-issue-8671-" + path,
				Metadata:   claudeOAuthTestMetadata(),
				Attributes: map[string]string{"api_key": "sk-ant-oat-issue-8671"},
			}
			payload := buildIssue8671NativePayload(t, incomingBilling, userPrompt)
			incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")
			executor := NewClaudeExecutor(newIssue8671Config(true))
			req := cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: payload,
				Headers:         incomingHeaders,
			}

			switch path {
			case "messages":
				if _, errExec := executor.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			case "stream":
				result, errStream := executor.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			}

			if gotUA := seenHeaders.Get("User-Agent"); gotUA != "claude-cli/2.1.354 (external, sdk-cli)" {
				t.Errorf("User-Agent = %q, want %q", gotUA, "claude-cli/2.1.354 (external, sdk-cli)")
			}
			gotBilling := ojson.GetBytes(seenBody, "system.0.text").String()
			if !strings.HasPrefix(gotBilling, wantBillingPrefix) {
				t.Errorf("system.0.text = %q, want prefix %q", gotBilling, wantBillingPrefix)
			}
			if strings.Contains(gotBilling, "cch=00000;") {
				t.Errorf("system.0.text = %q, want finalized CCH signature instead of placeholder", gotBilling)
			}
			resigned, errSign := signAnthropicMessagesBody(seenBody)
			if errSign != nil {
				t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
			}
			if !bytes.Equal(resigned, seenBody) {
				t.Errorf("outgoing CCH does not match rewritten body\n got: %s\nwant: %s", gotBilling, ojson.GetBytes(resigned, "system.0.text").String())
			}
		})
	}
}

func TestClaudeExecutor_StabilizeDeviceProfileLeavesUnreproducibleFingerprint_Issue8671(t *testing.T) {
	helps.ResetClaudeDeviceProfileCache()
	t.Cleanup(helps.ResetClaudeDeviceProfileCache)

	const userPrompt = "Explain the Claude billing header fingerprint."
	realFP := computeFingerprint(userPrompt, "2.1.331")
	fakeFP := "000"
	if realFP == fakeFP {
		fakeFP = "fff"
	}
	incomingBilling := "x-anthropic-billing-header: cc_version=2.1.331." + fakeFP + "; cc_entrypoint=sdk-cli;"

	var seenBody []byte
	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8671_unrepro","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "auth-issue-8671-unrepro",
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-issue-8671-unrepro"},
	}
	payload := buildIssue8671NativePayload(t, incomingBilling, userPrompt)
	incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")
	executor := NewClaudeExecutor(newIssue8671Config(true))

	if _, errExec := executor.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         incomingHeaders,
	}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if gotUA := seenHeaders.Get("User-Agent"); gotUA != "claude-cli/2.1.354 (external, sdk-cli)" {
		t.Errorf("User-Agent = %q, want %q", gotUA, "claude-cli/2.1.354 (external, sdk-cli)")
	}
	gotBilling := ojson.GetBytes(seenBody, "system.0.text").String()
	wantPrefix := "x-anthropic-billing-header: cc_version=2.1.331." + fakeFP + "; cc_entrypoint=sdk-cli; cch="
	if !strings.HasPrefix(gotBilling, wantPrefix) {
		t.Errorf("system.0.text = %q, want unreproducible fingerprint left unchanged with prefix %q", gotBilling, wantPrefix)
	}
}

func TestClaudeExecutor_StabilizeDeviceProfileOffAndCloakNeverPreserveClient_Issue8671(t *testing.T) {
	const userPrompt = "Explain the Claude billing header fingerprint."
	clientFP := computeFingerprint(userPrompt, "2.1.331")
	incomingBilling := "x-anthropic-billing-header: cc_version=2.1.331." + clientFP + "; cc_entrypoint=sdk-cli;"

	for _, tc := range []struct {
		name      string
		stabilize bool
		cloakMode string
	}{
		{name: "stabilize-off", stabilize: false},
		{name: "cloak-never", stabilize: true, cloakMode: "never"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetClaudeDeviceProfileCache()
			t.Cleanup(helps.ResetClaudeDeviceProfileCache)

			var seenBody []byte
			var seenHeaders http.Header
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var errRead error
				seenBody, errRead = io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				seenHeaders = req.Header.Clone()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8671_pass","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
					Request:    req,
				}, nil
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			attrs := map[string]string{"api_key": "sk-ant-oat-issue-8671-" + tc.name}
			if tc.cloakMode != "" {
				attrs["cloak_mode"] = tc.cloakMode
			}
			auth := &cliproxyauth.Auth{
				ID:         "auth-issue-8671-" + tc.name,
				Metadata:   claudeOAuthTestMetadata(),
				Attributes: attrs,
			}
			payload := buildIssue8671NativePayload(t, incomingBilling, userPrompt)
			incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")
			executor := NewClaudeExecutor(newIssue8671Config(tc.stabilize))

			if _, errExec := executor.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: payload,
				Headers:         incomingHeaders,
			}); errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}

			if gotUA := seenHeaders.Get("User-Agent"); gotUA != "claude-cli/2.1.331 (external, sdk-cli)" {
				t.Errorf("User-Agent = %q, want %q", gotUA, "claude-cli/2.1.331 (external, sdk-cli)")
			}
			gotBilling := ojson.GetBytes(seenBody, "system.0.text").String()
			wantPrefix := "x-anthropic-billing-header: cc_version=2.1.331." + clientFP + "; cc_entrypoint=sdk-cli; cch="
			if !strings.HasPrefix(gotBilling, wantPrefix) {
				t.Errorf("system.0.text = %q, want prefix %q", gotBilling, wantPrefix)
			}
		})
	}
}

func TestClaudeExecutor_StabilizeDeviceProfileCountTokensPreservesEntrypoint_Issue8671(t *testing.T) {
	helps.ResetClaudeDeviceProfileCache()
	t.Cleanup(helps.ResetClaudeDeviceProfileCache)

	var seenHeaders http.Header
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenHeaders = req.Header.Clone()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"input_tokens":12}`)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "auth-issue-8671-count-tokens",
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-issue-8671-ct"},
	}
	payload := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
	incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")
	executor := NewClaudeExecutor(newIssue8671Config(true))

	if _, errCount := executor.CountTokens(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         incomingHeaders,
	}); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}

	if gotUA := seenHeaders.Get("User-Agent"); gotUA != "claude-cli/2.1.354 (external, sdk-cli)" {
		t.Errorf("count_tokens User-Agent = %q, want %q", gotUA, "claude-cli/2.1.354 (external, sdk-cli)")
	}
}

func TestClaudeExecutor_StabilizeDeviceProfilePayloadBarrierOrdering_Issue8671(t *testing.T) {
	helps.ResetClaudeDeviceProfileCache()
	t.Cleanup(helps.ResetClaudeDeviceProfileCache)

	const userPrompt = "Explain the Claude billing header fingerprint."
	clientFP := computeFingerprint(userPrompt, "2.1.331")
	baselineFP := computeFingerprint(userPrompt, "2.1.354")
	incomingBilling := "x-anthropic-billing-header: cc_version=2.1.331." + clientFP + "; cc_entrypoint=sdk-cli;"

	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8671_barrier","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "auth-issue-8671-barrier",
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-issue-8671-barrier"},
	}
	payload := buildIssue8671NativePayload(t, incomingBilling, userPrompt)
	incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")
	sessionID := helps.ClaudeAgentSessionUUIDForRequestWithCredential(incomingHeaders, payload, payload, true, auth, "sk-ant-oat-issue-8671-barrier")

	cfg := newIssue8671Config(true)
	promptID := deriveClaudeDeterministicPromptID(auth, sessionID, userPrompt)
	wantPreSignBilling := "x-anthropic-billing-header: cc_version=2.1.354." + baselineFP + "; cc_entrypoint=sdk-cli; cch=00000; cc_prompt_id=" + promptID + "; cc_turn_origin=sdk; cc_prompt_index=1; cc_turn_index=1; cc_exact_input=true;"
	cfg.Payload = config.PayloadConfig{
		Override: []config.PayloadRule{
			{
				Models: []config.PayloadModelRule{
					{
						Name:     "claude-sonnet-4-6",
						Protocol: "claude",
						// Matching the rewritten billing text ensures billing version rewriting
						// runs before user payload rules and before final CCH signing.
						Match: []map[string]any{
							{"system.0.text": wantPreSignBilling},
						},
					},
				},
				Params: map[string]any{"max_tokens": 2048},
			},
		},
	}

	if _, errExec := NewClaudeExecutor(cfg).Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         incomingHeaders,
	}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if gotMaxTokens := ojson.GetBytes(seenBody, "max_tokens").Int(); gotMaxTokens != 2048 {
		t.Errorf("max_tokens = %d, want 2048 from payload override", gotMaxTokens)
	}
	gotBilling := ojson.GetBytes(seenBody, "system.0.text").String()
	wantPrefix := "x-anthropic-billing-header: cc_version=2.1.354." + baselineFP + "; cc_entrypoint=sdk-cli; cch="
	if !strings.HasPrefix(gotBilling, wantPrefix) {
		t.Errorf("system.0.text = %q, want prefix %q", gotBilling, wantPrefix)
	}
	resigned, errSign := signAnthropicMessagesBody(seenBody)
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	if !bytes.Equal(resigned, seenBody) {
		t.Errorf("CCH must be signed after payload override and billing rewrite")
	}
}

func TestRewriteClaudeBillingHeaderVersion_Issue8671(t *testing.T) {
	const msg = "Hello from Claude Code 2.1.331"
	fp331 := computeFingerprint(msg, "2.1.331")
	fp321 := computeFingerprint(msg, "2.1.351")

	tests := []struct {
		name      string
		billing   string
		targetVer string
		want      string
		wantChg   bool
	}{
		{
			name:      "rewrites reproducible version and preserves trailing tags",
			billing:   "x-anthropic-billing-header: cc_version=2.1.331." + fp331 + "; cc_entrypoint=sdk-cli; cc_workload=cron; cc_turn_origin=human;",
			targetVer: "2.1.351",
			want:      "x-anthropic-billing-header: cc_version=2.1.351." + fp321 + "; cc_entrypoint=sdk-cli; cc_workload=cron; cc_turn_origin=human;",
			wantChg:   true,
		},
		{
			name:      "skips when fingerprint does not match first user text",
			billing:   "x-anthropic-billing-header: cc_version=2.1.331.zzz; cc_entrypoint=sdk-cli;",
			targetVer: "2.1.351",
			want:      "x-anthropic-billing-header: cc_version=2.1.331.zzz; cc_entrypoint=sdk-cli;",
			wantChg:   false,
		},
		{
			name:      "skips when version has no fingerprint suffix",
			billing:   "x-anthropic-billing-header: cc_version=2.1.331; cc_entrypoint=sdk-cli;",
			targetVer: "2.1.351",
			want:      "x-anthropic-billing-header: cc_version=2.1.331; cc_entrypoint=sdk-cli;",
			wantChg:   false,
		},
		{
			name:      "skips when already at target version",
			billing:   "x-anthropic-billing-header: cc_version=2.1.351." + fp321 + "; cc_entrypoint=sdk-cli;",
			targetVer: "2.1.351",
			want:      "x-anthropic-billing-header: cc_version=2.1.351." + fp321 + "; cc_entrypoint=sdk-cli;",
			wantChg:   false,
		},
		{
			name:      "ignores non-billing text",
			billing:   "You are Claude Code; cc_version=2.1.331." + fp331 + ";",
			targetVer: "2.1.351",
			want:      "You are Claude Code; cc_version=2.1.331." + fp331 + ";",
			wantChg:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := rewriteClaudeBillingHeaderVersion(tc.billing, msg, tc.targetVer)
			if changed != tc.wantChg || got != tc.want {
				t.Fatalf("rewriteClaudeBillingHeaderVersion() = (%q, %v), want (%q, %v)", got, changed, tc.want, tc.wantChg)
			}
		})
	}

	t.Run("unsigned path skips rewriting when cch is already present", func(t *testing.T) {
		billing := "x-anthropic-billing-header: cc_version=2.1.331." + fp331 + "; cc_entrypoint=sdk-cli; cch=abcde;"
		doc := ojson.NewDoc(buildIssue8671NativePayload(t, billing, msg))
		if errRewrite := rewriteClaudeBillingHeaderVersionDoc(doc, "2.1.351", false); errRewrite != nil {
			t.Fatalf("rewriteClaudeBillingHeaderVersionDoc() error = %v", errRewrite)
		}
		if got := doc.Get("system.0.text").String(); got != billing {
			t.Fatalf("system.0.text = %q, want unchanged %q when allowSignedRewrite is false", got, billing)
		}
	})

	t.Run("does not treat 3-digit patch number as fingerprint when suffix is absent", func(t *testing.T) {
		const collidingMsg = "abcdafgKijklmnopqrsto"
		if fp := computeFingerprint(collidingMsg, "2.1"); fp != "331" {
			t.Fatalf("expected deterministic collision fixture computeFingerprint(%q, 2.1) = 331, got %q", collidingMsg, fp)
		}
		billing := "x-anthropic-billing-header: cc_version=2.1.331; cc_entrypoint=sdk-cli;"
		got, changed := rewriteClaudeBillingHeaderVersion(billing, collidingMsg, "2.1.351")
		if changed || got != billing {
			t.Fatalf("rewriteClaudeBillingHeaderVersion() = (%q, %v), want unchanged (%q, false)", got, changed, billing)
		}
	})
}

func TestClaudeExecutor_StabilizeDeviceProfileStringSystemRewritesAndResigns_Issue8671(t *testing.T) {
	helps.ResetClaudeDeviceProfileCache()
	t.Cleanup(helps.ResetClaudeDeviceProfileCache)

	const userPrompt = "Explain the Claude billing header fingerprint."
	clientFP := computeFingerprint(userPrompt, "2.1.331")
	baselineFP := computeFingerprint(userPrompt, "2.1.354")
	incomingBilling := "x-anthropic-billing-header: cc_version=2.1.331." + clientFP + "; cc_entrypoint=sdk-cli; cch=abcde;"

	doc := ojson.NewDoc([]byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"system":"","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>date</system-reminder>"},{"type":"text","text":""}]}],"metadata":{"user_id":""}}`))
	if errSet := doc.Set("system", incomingBilling); errSet != nil {
		t.Fatal(errSet)
	}
	if errSet := doc.Set("messages.0.content.1.text", userPrompt); errSet != nil {
		t.Fatal(errSet)
	}
	if errSet := doc.Set("metadata.user_id", claudeNativeHelperUserID); errSet != nil {
		t.Fatal(errSet)
	}
	payload := doc.Bytes()

	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		seenBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_8671_str_sys","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{
		ID:         "auth-issue-8671-string-system",
		Metadata:   claudeOAuthTestMetadata(),
		Attributes: map[string]string{"api_key": "sk-ant-oat-issue-8671-str"},
	}
	incomingHeaders := buildIssue8671NativeHeaders("claude-cli/2.1.331 (external, sdk-cli)")

	if _, errExec := NewClaudeExecutor(newIssue8671Config(true)).Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
		Headers:         incomingHeaders,
	}); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	system := ojson.GetBytes(seenBody, "system")
	if !system.IsArray() || len(system.Array()) != 1 {
		t.Fatalf("system = %s, want single normalized billing block", system.Raw)
	}
	gotBilling := system.Get("0.text").String()
	wantPrefix := "x-anthropic-billing-header: cc_version=2.1.354." + baselineFP + "; cc_entrypoint=sdk-cli; cch="
	if !strings.HasPrefix(gotBilling, wantPrefix) {
		t.Fatalf("system.0.text = %q, want prefix %q", gotBilling, wantPrefix)
	}
	if strings.Contains(gotBilling, "cch=abcde;") {
		t.Fatalf("system.0.text = %q, stale CCH must be resigned", gotBilling)
	}
	resigned, errSign := signAnthropicMessagesBody(seenBody)
	if errSign != nil {
		t.Fatalf("signAnthropicMessagesBody() error = %v", errSign)
	}
	if !bytes.Equal(resigned, seenBody) {
		t.Fatalf("outgoing CCH does not match normalized string-system body")
	}
}
