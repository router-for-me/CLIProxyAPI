package chat_completions

import (
	"io"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const capturedGeminiToolCallThoughtSignature = "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"

func TestConvertOpenAIRequestToGemini_ToolCallSignatureCompatibility(t *testing.T) {
	tests := []struct {
		name          string
		rawSignature  string
		wantSignature string
	}{
		{
			name:          "Gemini signature is preserved",
			rawSignature:  "gemini#" + capturedGeminiToolCallThoughtSignature,
			wantSignature: capturedGeminiToolCallThoughtSignature,
		},
		{
			name:          "unknown signature uses bypass",
			rawSignature:  "not-a-provider-signature",
			wantSignature: signature.GeminiSkipThoughtSignatureValidator,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gemini-3.5-flash",
				"messages": [{
					"role": "assistant",
					"tool_calls": [{
						"id": "call_123",
						"type": "function",
						"function": {"name": "lookup", "arguments": "{\"q\":\"Paris\"}"},
						"extra_content": {"google": {"thought_signature": "` + tt.rawSignature + `"}}
					}]
				}]
			}`)

			output, _ := ConvertOpenAIRequestToGemini("gemini-3.5-flash", input, false)
			if got := ojson.GetBytesNoCopy(output, "contents.0.parts.0.thoughtSignature").String(); got != tt.wantSignature {
				t.Fatalf("thoughtSignature = %q, want %q. Output: %s", got, tt.wantSignature, output)
			}
		})
	}
}

func TestConvertOpenAIRequestToGemini_ParallelToolCallsOnlyFirstGetsBypass(t *testing.T) {
	t.Run("unsigned_parallel_siblings_and_skipped_non_function", func(t *testing.T) {
		input := []byte(`{
			"model": "gemini-3.5-flash",
			"messages": [{
				"role": "assistant",
				"tool_calls": [
					{"id": "skip_0", "type": "custom", "function": {"name": "ignored", "arguments": "{}"}},
					{"id": "call_1", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "call_2", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}},
					{"id": "call_3", "type": "function", "function": {"name": "tool_c", "arguments": "{}"}}
				]
			}]
		}`)

		output, errConvert := ConvertOpenAIRequestToGemini("gemini-3.5-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToGemini error: %v", errConvert)
		}
		parts := ojson.GetBytesNoCopy(output, "contents.0.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("parts = %d, want 3; output=%s", len(parts), output)
		}
		if got := parts[0].Get("thoughtSignature").String(); got != signature.GeminiSkipThoughtSignatureValidator {
			t.Fatalf("parts[0].thoughtSignature = %q, want %q; output=%s", got, signature.GeminiSkipThoughtSignatureValidator, output)
		}
		if parts[1].Get("thoughtSignature").Exists() {
			t.Fatalf("parts[1] sibling must not have thoughtSignature; output=%s", output)
		}
		if parts[2].Get("thoughtSignature").Exists() {
			t.Fatalf("parts[2] sibling must not have thoughtSignature; output=%s", output)
		}

		logger := log.StandardLogger()
		oldLevel := logger.GetLevel()
		oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
		oldOutput := logger.Out
		logger.SetLevel(log.DebugLevel)
		logger.SetOutput(io.Discard)
		hook := logtest.NewLocal(logger)
		t.Cleanup(func() {
			logger.SetLevel(oldLevel)
			logger.ReplaceHooks(oldHooks)
			logger.SetOutput(oldOutput)
		})

		_ = signature.SanitizeGeminiRequestThoughtSignatures(output, "contents")
		if entries := hook.AllEntries(); len(entries) != 0 {
			t.Fatalf("expected zero sanitizer debug logs on freshly translated parallel tool calls, got %d: %v", len(entries), entries[0].Message)
		}
	})

	t.Run("sibling_incompatible_and_bypass_dropped_while_valid_gemini_preserved", func(t *testing.T) {
		input := []byte(`{
			"model": "gemini-3.5-flash",
			"messages": [{
				"role": "assistant",
				"tool_calls": [
					{"id": "call_1", "type": "function", "function": {"name": "tool_a", "arguments": "{}"}},
					{"id": "call_2", "type": "function", "function": {"name": "tool_b", "arguments": "{}"}, "extra_content": {"google": {"thought_signature": "not-a-provider-signature"}}},
					{"id": "call_3", "type": "function", "function": {"name": "tool_c", "arguments": "{}"}, "extra_content": {"google": {"thought_signature": "skip_thought_signature_validator"}}},
					{"id": "call_4", "type": "function", "function": {"name": "tool_d", "arguments": "{}"}, "extra_content": {"google": {"thought_signature": "gemini#` + capturedGeminiToolCallThoughtSignature + `"}}}
				]
			}]
		}`)

		output, errConvert := ConvertOpenAIRequestToGemini("gemini-3.5-flash", input, false)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToGemini error: %v", errConvert)
		}
		parts := ojson.GetBytesNoCopy(output, "contents.0.parts").Array()
		if len(parts) != 4 {
			t.Fatalf("parts = %d, want 4; output=%s", len(parts), output)
		}
		if got := parts[0].Get("thoughtSignature").String(); got != signature.GeminiSkipThoughtSignatureValidator {
			t.Fatalf("parts[0].thoughtSignature = %q, want bypass; output=%s", got, output)
		}
		if parts[1].Get("thoughtSignature").Exists() {
			t.Fatalf("parts[1] incompatible sibling signature should be omitted; output=%s", output)
		}
		if parts[2].Get("thoughtSignature").Exists() {
			t.Fatalf("parts[2] sibling bypass sentinel should be omitted; output=%s", output)
		}
		if got := parts[3].Get("thoughtSignature").String(); got != capturedGeminiToolCallThoughtSignature {
			t.Fatalf("parts[3].thoughtSignature = %q, want %q; output=%s", got, capturedGeminiToolCallThoughtSignature, output)
		}
	})
}
