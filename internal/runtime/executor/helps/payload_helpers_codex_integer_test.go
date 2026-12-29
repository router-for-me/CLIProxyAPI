package helps

import (
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestApplyPayloadConfigWithTrackedPathsForExecutorCodexIntegerNormalizationUsesExecutor(t *testing.T) {
	headers := make(http.Header)
	headers.Set("User-Agent", "codex_cli_rs/0.1")
	input := []byte(`{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}}]}`)

	tests := []struct {
		name     string
		executor string
		model    string
		protocol string
		wantType string
	}{
		{name: "Codex executor with another protocol keeps number", executor: "codex", model: "model", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "number"},
		{name: "xAI executor with Codex protocol normalizes", executor: "xai", model: "model", protocol: sdktranslator.FormatCodex.String(), wantType: "integer"},
		{name: "Copilot OpenAI GPT Responses keeps number", executor: copilot.Provider, model: "gpt-6-astra", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "number"},
		{name: "Copilot OpenAI o3 Responses keeps number", executor: copilot.Provider, model: "o3", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "number"},
		{name: "Copilot OpenAI o4-mini Responses keeps number", executor: copilot.Provider, model: "o4-mini", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "number"},
		{name: "Copilot OpenAI Decisions keeps number", executor: copilot.Provider, model: "gpt-6-luna-decisions", protocol: sdktranslator.FormatOpenAIDecisions.String(), wantType: "number"},
		{name: "Copilot MAI Code Responses normalizes", executor: copilot.Provider, model: "mai-code-2", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "integer"},
		{name: "Copilot Grok Responses normalizes", executor: copilot.Provider, model: "grok-4.7", protocol: sdktranslator.FormatOpenAIResponse.String(), wantType: "integer"},
		{name: "Copilot Claude Messages normalizes", executor: copilot.Provider, model: "claude-sonnet-5.5", protocol: sdktranslator.FormatClaude.String(), wantType: "integer"},
		{name: "Copilot OpenAI Chat normalizes", executor: copilot.Provider, model: "gpt-4.1", protocol: sdktranslator.FormatOpenAI.String(), wantType: "integer"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := ApplyPayloadConfigWithTrackedPathsForExecutor(nil, tt.executor, tt.model, tt.protocol, "", "", input, nil, "", "", headers)
			if typ := ojson.GetBytes(got, "tools.0.parameters.properties.yield_time_ms.type").String(); typ != tt.wantType {
				t.Fatalf("yield_time_ms.type = %q, want %q; payload=%s", typ, tt.wantType, got)
			}
		})
	}
}

func TestApplyPayloadConfigWithRequestForExecutorDoc_CopilotDoesNotEnableCodexImageGenerationTracking(t *testing.T) {
	if isCodexTargetExecutor(copilot.Provider) {
		t.Fatal("isCodexTargetExecutor(copilot) = true, want false")
	}
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "copilot/gpt-6-astra"}},
				Params: map[string]any{"max_output_tokens": 128},
			}},
		},
	}
	doc := ojson.NewDocString(`{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}}]}`)
	headers := http.Header{"User-Agent": {"codex_cli_rs/0.171.0"}}
	ApplyPayloadConfigWithRequestForExecutorDoc(cfg, copilot.Provider, "gpt-6-astra", sdktranslator.FormatOpenAIResponse.String(), sdktranslator.FormatOpenAIResponse.String(), "", doc, nil, "gpt-6-astra", "/v1/responses", headers, "copilot/gpt-6-astra")
	if got := doc.Get("tools.0.parameters.properties.yield_time_ms.type").String(); got != "number" {
		t.Fatalf("yield_time_ms.type = %q, want number; doc=%s", got, doc.String())
	}
	if got := doc.Get("max_output_tokens").Int(); got != 128 {
		t.Fatalf("max_output_tokens = %d, want 128; doc=%s", got, doc.String())
	}
}

func TestApplyPayloadConfigWithRequestForExecutorDoc_CopilotModelRewriteDefersCodexIntegerNormalization(t *testing.T) {
	headers := http.Header{"User-Agent": {"codex_cli_rs/0.171.0"}}
	baseDoc := `{"model":"gpt-6-astra","tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}}]}`

	t.Run("unmatched conditional model rule still normalizes mai-code-2", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:  "mai-code-2",
						Match: []map[string]any{{"trigger": true}},
					}},
					Params: map[string]any{"model": "gpt-6-astra"},
				}},
			},
		}
		doc := ojson.NewDocString(`{"model":"mai-code-2","tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"yield_time_ms":{"type":"number"}}}}]}`)
		ApplyPayloadConfigWithRequestForExecutorDoc(cfg, copilot.Provider, "mai-code-2", sdktranslator.FormatOpenAIResponse.String(), sdktranslator.FormatOpenAIResponse.String(), "", doc, nil, "mai-code-2", "/v1/responses", headers)
		if got := doc.Get("model").String(); got != "mai-code-2" {
			t.Fatalf("model = %q, want mai-code-2", got)
		}
		if got := doc.Get("tools.0.parameters.properties.yield_time_ms.type").String(); got != "integer" {
			t.Fatalf("yield_time_ms.type = %q, want integer; doc=%s", got, doc.String())
		}
	})

	t.Run("override gpt-6-astra to mai-code-2 with same-value explicit type override keeps user value", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-6-astra"}},
					Params: map[string]any{
						"model": "mai-code-2",
						"tools.0.parameters.properties.yield_time_ms.type": "number",
					},
				}},
			},
		}
		doc := ojson.NewDocString(baseDoc)
		ApplyPayloadConfigWithRequestForExecutorDoc(cfg, copilot.Provider, "gpt-6-astra", sdktranslator.FormatOpenAIResponse.String(), sdktranslator.FormatOpenAIResponse.String(), "", doc, nil, "gpt-6-astra", "/v1/responses", headers)
		if got := doc.Get("model").String(); got != "mai-code-2" {
			t.Fatalf("model = %q, want mai-code-2", got)
		}
		if got := doc.Get("tools.0.parameters.properties.yield_time_ms.type").String(); got != "number" {
			t.Fatalf("yield_time_ms.type = %q, want number; doc=%s", got, doc.String())
		}
	})
}
