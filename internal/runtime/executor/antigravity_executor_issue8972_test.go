package executor

import (
	"context"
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

func TestAntigravityIssue8972_ExecutorClaudeToolIDFallbackAndPayloadBarrier(t *testing.T) {
	const claudeModel = "claude-sonnet-5-5-high"
	missingIDPayload := `{"request":{"contents":[{"role":"user","parts":[{"text":"run tool"}]},{"role":"model","parts":[{"functionCall":{"name":"run_command","args":{"command":"printf TOOL_ID_OK"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"run_command","response":{"output":"TOOL_ID_OK"}}}]}]}}`

	t.Run("v1internal direct FormatAntigravity passthrough repairs missing IDs before FinalizePayloadDoc", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"contents.1.parts.0.functionCall.id": "user_override_id"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-8972-v1internal",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-8972"},
		}
		sel := cliproxyauth.AntigravityModelSelection{ID: claudeModel}

		// Plain build without user override synthesizes matching IDs.
		plainExec := NewAntigravityExecutor(&config.Config{})
		builtPlain, errPlain := plainExec.buildRequestForModelDocRouted(
			context.Background(),
			auth,
			"tok-8972",
			sel,
			ojson.NewDocString(missingIDPayload),
			true,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errPlain != nil {
			t.Fatalf("buildRequestForModelDocRouted(plain) error = %v", errPlain)
		}
		fcID := ojson.GetBytesNoCopy(builtPlain.payload, "request.contents.1.parts.0.functionCall.id").String()
		frID := ojson.GetBytesNoCopy(builtPlain.payload, "request.contents.2.parts.0.functionResponse.id").String()
		if fcID == "" || fcID != frID {
			t.Fatalf("v1internal plain IDs = (%q, %q), want non-empty matching pair; payload=%s", fcID, frID, string(builtPlain.payload))
		}

		// With user payload override, FinalizePayloadDoc remains the final semantic barrier.
		req := cliproxyexecutor.Request{Model: claudeModel, Payload: []byte(missingIDPayload)}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, OriginalRequest: []byte(missingIDPayload)}
		finalize := helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), claudeModel, "antigravity", "request", []byte(missingIDPayload), req, opts, claudeModel)
		ctx := helps.WithPayloadFinalizer(context.Background(), finalize)
		builtOverride, errOverride := exec.buildRequestForModelDocRouted(
			ctx,
			auth,
			"tok-8972",
			sel,
			ojson.NewDocString(missingIDPayload),
			true,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errOverride != nil {
			t.Fatalf("buildRequestForModelDocRouted(override) error = %v", errOverride)
		}
		if got := ojson.GetBytesNoCopy(builtOverride.payload, "request.contents.1.parts.0.functionCall.id").String(); got != "user_override_id" {
			t.Fatalf("FinalizePayloadDoc override was overwritten: got %q, want user_override_id; payload=%s", got, string(builtOverride.payload))
		}
		if got := ojson.GetBytesNoCopy(builtOverride.payload, "request.contents.2.parts.0.functionResponse.id").String(); got != fcID {
			t.Fatalf("functionResponse.id = %q, want %q; payload=%s", got, fcID, string(builtOverride.payload))
		}
	})

	t.Run("v1alpha and v1internal fallback both carry repaired IDs", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-aicode-8972","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			t.Fatalf("unexpected HTTP call to %s", req.URL.String())
			return nil, nil
		})
		aicodeExec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		})
		aicodeAuth := &cliproxyauth.Auth{
			ID:                "auth-8972-aicode",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-8972",
				"refresh_token": "rt-8972-aicode",
				"project_id":    "proj-8972-aicode",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		sel := cliproxyauth.AntigravityModelSelection{ID: claudeModel}

		built, errBuild := aicodeExec.buildRequestForModelDocRouted(
			ctx,
			aicodeAuth,
			"broad-tok-8972",
			sel,
			ojson.NewDocString(missingIDPayload),
			true,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			true,
		)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted(v1alpha) error = %v", errBuild)
		}
		if !built.usingAICode {
			t.Fatal("expected usingAICode=true")
		}
		v1aCallID := ojson.GetBytesNoCopy(built.payload, "contents.1.parts.0.functionCall.id").String()
		v1aRespID := ojson.GetBytesNoCopy(built.payload, "contents.2.parts.0.functionResponse.id").String()
		if v1aCallID == "" || v1aCallID != v1aRespID {
			t.Fatalf("v1alpha IDs = (%q, %q), want non-empty matching pair; payload=%s", v1aCallID, v1aRespID, string(built.payload))
		}

		_, fbPayload, _, errFallback := aicodeExec.buildFallbackV1InternalRequest(ctx, aicodeAuth, built)
		if errFallback != nil {
			t.Fatalf("buildFallbackV1InternalRequest() error = %v", errFallback)
		}
		fbCallID := ojson.GetBytesNoCopy(fbPayload, "request.contents.1.parts.0.functionCall.id").String()
		fbRespID := ojson.GetBytesNoCopy(fbPayload, "request.contents.2.parts.0.functionResponse.id").String()
		if fbCallID != v1aCallID || fbRespID != v1aCallID {
			t.Fatalf("v1internal fallback IDs = (%q, %q), want (%q, %q); payload=%s", fbCallID, fbRespID, v1aCallID, v1aCallID, string(fbPayload))
		}
	})

	t.Run("Gemini target leaves missing tool IDs untouched", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "auth-8972-gemini",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-8972"},
		}
		built, errBuild := exec.buildRequestForModelDocRouted(
			context.Background(),
			auth,
			"tok-8972",
			cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"},
			ojson.NewDocString(missingIDPayload),
			true,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted(gemini) error = %v", errBuild)
		}
		if ojson.GetBytesNoCopy(built.payload, "request.contents.1.parts.0.functionCall.id").Exists() {
			t.Fatalf("Gemini model must not synthesize functionCall.id; payload=%s", string(built.payload))
		}
	})

	t.Run("CountTokens repairs missing IDs for Claude before FinalizePayloadDoc", func(t *testing.T) {
		raw := []byte(missingIDPayload)
		captured := captureAntigravityCountTokensBody(
			t,
			&config.Config{},
			"issue8972-count-claude",
			cliproxyexecutor.Request{Model: claudeModel, Payload: raw},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: raw,
			},
		)
		fcID := ojson.GetBytesNoCopy(captured, "request.contents.1.parts.0.functionCall.id").String()
		frID := ojson.GetBytesNoCopy(captured, "request.contents.2.parts.0.functionResponse.id").String()
		if fcID == "" || fcID != frID {
			t.Fatalf("CountTokens Claude IDs = (%q, %q), want non-empty matching pair; wire=%s", fcID, frID, string(captured))
		}

		// User payload override still wins as final semantic barrier in CountTokens.
		overrideCfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"contents.1.parts.0.functionCall.id": "ct_override_id"},
				}},
			},
		}
		capturedOverride := captureAntigravityCountTokensBody(
			t,
			overrideCfg,
			"issue8972-count-override",
			cliproxyexecutor.Request{Model: claudeModel, Payload: raw},
			cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: raw,
			},
		)
		if got := ojson.GetBytesNoCopy(capturedOverride, "request.contents.1.parts.0.functionCall.id").String(); got != "ct_override_id" {
			t.Fatalf("CountTokens override id = %q, want ct_override_id; wire=%s", got, string(capturedOverride))
		}
	})
}
