package signature

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/json"
)

func buildCleanSingleMessageToolUseSignaturePayload(tb testing.TB, count int) []byte {
	tb.Helper()
	parts := make([]map[string]any, 0, count)
	for i := range count {
		parts = append(parts, map[string]any{
			"type":  "tool_use",
			"id":    fmt.Sprintf("toolu_%04d", i),
			"name":  "Read",
			"input": map[string]any{"file_path": fmt.Sprintf("/tmp/file_%04d.go", i)},
		})
	}
	payload, errMarshal := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5",
		"messages": []map[string]any{
			{"role": "assistant", "content": parts},
		},
	})
	if errMarshal != nil {
		tb.Fatalf("marshal clean tool_use payload: %v", errMarshal)
	}
	return payload
}

func TestClaudeIssue8933_SignatureSanitizeCleanToolUseAvoidsRootLookups(t *testing.T) {
	payload := buildCleanSingleMessageToolUseSignaturePayload(t, 200)

	t.Run("SanitizeClaudeMessagesForClaudeUpstream", func(t *testing.T) {
		var (
			out    []byte
			report SignatureSanitizeReport
		)
		allocs := testing.AllocsPerRun(5, func() {
			out, report = SanitizeClaudeMessagesForClaudeUpstream(payload, "claude-sonnet-4-5")
		})
		if !bytes.Equal(out, payload) {
			t.Fatalf("clean payload bytes changed")
		}
		if report.DroppedSignatures != 0 || report.DroppedBlocks != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
		if allocs >= 50 {
			t.Fatalf("SanitizeClaudeMessagesForClaudeUpstream allocated too much on clean tool_use blocks: got %.1f, want < 50", allocs)
		}
	})

	t.Run("SanitizeClaudeMessagesSignaturesForModel", func(t *testing.T) {
		var (
			out    []byte
			report SignatureSanitizeReport
		)
		allocs := testing.AllocsPerRun(5, func() {
			out, report = SanitizeClaudeMessagesSignaturesForModel(payload, "claude-sonnet-4-5")
		})
		if !bytes.Equal(out, payload) {
			t.Fatalf("clean payload bytes changed")
		}
		if report.DroppedSignatures != 0 || report.DroppedBlocks != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
		if allocs >= 50 {
			t.Fatalf("SanitizeClaudeMessagesSignaturesForModel allocated too much on clean tool_use blocks: got %.1f, want < 50", allocs)
		}
	})
}

func TestClaudeIssue8933_SignatureSanitizeToolUseSemanticsPreserved(t *testing.T) {
	cases := []struct {
		name            string
		dropToolSigs    bool
		payload         string
		wantDroppedSigs int
		wantBytes       string
	}{
		{
			name:            "drop tool provenance strips all and prunes empty extra_content",
			dropToolSigs:    true,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s1","thoughtSignature":"s2","thought_signature":"s3","extra_content":{"google":{"thought_signature":"s4"}},"model":"claude-opus-4-1"}]}]}`,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "drop tool provenance preserves extra_content siblings",
			dropToolSigs:    true,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"thought_signature":"s4","keep":true}}}]}]}`,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"keep":true}}}]}]}`,
		},
		{
			name:            "drop tool provenance prunes pre-existing empty extra_content",
			dropToolSigs:    true,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{}}}]}]}`,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "drop tool provenance preserves non-object extra_content",
			dropToolSigs:    true,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":null}]}]}`,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":null}]}]}`,
		},
		{
			name:            "model sanitize drops invalid extra_content signature and prunes empty wrapper",
			dropToolSigs:    false,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"thought_signature":"skip_thought_signature_validator"}}}]}]}`,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "model sanitize prunes pre-existing empty extra_content",
			dropToolSigs:    false,
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{}}]}]}`,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				out    []byte
				report SignatureSanitizeReport
			)
			if tc.dropToolSigs {
				out, report = SanitizeClaudeMessagesForClaudeUpstream([]byte(tc.payload), "claude-sonnet-4-5")
			} else {
				out, report = SanitizeClaudeMessagesSignaturesForModel([]byte(tc.payload), "claude-sonnet-4-5")
			}
			if report.DroppedSignatures != tc.wantDroppedSigs {
				t.Fatalf("DroppedSignatures = %d, want %d (out=%s)", report.DroppedSignatures, tc.wantDroppedSigs, string(out))
			}
			if string(out) != tc.wantBytes {
				t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), tc.wantBytes)
			}
		})
	}
}

func TestClaudeIssue8933_SignatureSanitizeDuplicateKeysSemanticsPreserved(t *testing.T) {
	t.Run("duplicate extra_content on Gemini target preserves bypass replacement and report", func(t *testing.T) {
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"keep":1},"extra_content":{"google":{"thought_signature":null}}}]}]}`)
		out, report := SanitizeClaudeMessagesSignaturesForModel(payload, "gemini-3.5-flash")
		wantBytes := `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"keep":1,"google":{"thought_signature":"skip_thought_signature_validator"}},"extra_content":{"google":{"thought_signature":null}}}]}]}`
		if string(out) != wantBytes {
			t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), wantBytes)
		}
		if report.ReplacedSignatures != 1 || report.DroppedSignatures != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
	})

	t.Run("duplicate extra_content on Claude upstream strips and reports", func(t *testing.T) {
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"keep":1},"extra_content":{"google":{"thought_signature":"s"}}}]}]}`)
		out, report := SanitizeClaudeMessagesForClaudeUpstream(payload, "claude-sonnet-4-5")
		if report.DroppedSignatures != 1 {
			t.Fatalf("DroppedSignatures = %d, want 1 (out=%s)", report.DroppedSignatures, string(out))
		}
		if string(out) != string(payload) {
			t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), string(payload))
		}
	})

	t.Run("duplicate content key in message preserves legacy report and bytes", func(t *testing.T) {
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}],"content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`)
		out, report := SanitizeClaudeMessagesForClaudeUpstream(payload, "claude-sonnet-4-5")
		if report.DroppedSignatures != 1 {
			t.Fatalf("DroppedSignatures = %d, want 1 (out=%s)", report.DroppedSignatures, string(out))
		}
		if string(out) != string(payload) {
			t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), string(payload))
		}
	})

	t.Run("duplicate messages key at root preserves legacy report and bytes", func(t *testing.T) {
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`)
		out, report := SanitizeClaudeMessagesForClaudeUpstream(payload, "claude-sonnet-4-5")
		if report.DroppedSignatures != 1 {
			t.Fatalf("DroppedSignatures = %d, want 1 (out=%s)", report.DroppedSignatures, string(out))
		}
		if string(out) != string(payload) {
			t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), string(payload))
		}
	})

	t.Run("duplicate content key in message on model sanitize preserves empty extra_content fallback", func(t *testing.T) {
		payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}],"content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{}}]}]}`)
		out, report := SanitizeClaudeMessagesSignaturesForModel(payload, "claude-sonnet-4-5")
		if report.DroppedSignatures != 0 || report.ReplacedSignatures != 0 {
			t.Fatalf("unexpected report: %+v", report)
		}
		if string(out) != string(payload) {
			t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", string(out), string(payload))
		}
	})
}
