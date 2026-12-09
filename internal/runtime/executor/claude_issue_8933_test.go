package executor

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
)

func buildCleanSingleMessageToolUsePayload(tb testing.TB, count int) []byte {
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

func buildLongSessionClaudeCodePayload(tb testing.TB, toolUseBlocks int, toolResultSize int, toolInputSize int) []byte {
	tb.Helper()
	resultText := strings.Repeat("r", toolResultSize)
	inputPadding := ""
	if toolInputSize > 0 {
		inputPadding = strings.Repeat("i", toolInputSize)
	}
	messages := make([]map[string]any, 0, toolUseBlocks*2)
	for i := range toolUseBlocks {
		id := fmt.Sprintf("toolu_%04d", i)
		input := map[string]any{"file_path": fmt.Sprintf("/src/pkg/file_%04d.go", i)}
		if inputPadding != "" {
			input["content"] = inputPadding
		}
		messages = append(messages,
			map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{
						"type":  "tool_use",
						"id":    id,
						"name":  "Read",
						"input": input,
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []map[string]any{
					{
						"type":        "tool_result",
						"tool_use_id": id,
						"content":     resultText,
					},
				},
			},
		)
	}
	payload, errMarshal := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 1024,
		"messages":   messages,
	})
	if errMarshal != nil {
		tb.Fatalf("marshal long session payload: %v", errMarshal)
	}
	return payload
}

func TestClaudeIssue8933_CleanToolUseAvoidsRootLookups(t *testing.T) {
	payload := buildCleanSingleMessageToolUsePayload(t, 200)

	var (
		report   sigcompat.SignatureSanitizeReport
		modified bool
		out      []byte
	)
	allocs := testing.AllocsPerRun(5, func() {
		doc := ojson.NewDoc(payload)
		report, modified = sanitizeClaudeMessagesForClaudeUpstreamDoc(doc, "claude-sonnet-4-5", false)
		out = doc.Bytes()
	})

	if modified {
		t.Fatalf("expected modified=false for clean tool_use blocks")
	}
	if report.DroppedSignatures != 0 || report.DroppedBlocks != 0 {
		t.Fatalf("unexpected sanitize report: %+v", report)
	}
	if !bytes.Equal(out, payload) {
		t.Fatalf("clean payload bytes changed")
	}
	// With 200 clean tool_use blocks in one message, avoiding per-part path formatting
	// and root-relative doc.Get probes keeps allocations O(1) instead of O(N).
	if allocs >= 50 {
		t.Fatalf("clean tool_use sanitization performed too many allocations: got %.1f, want < 50", allocs)
	}
}

func TestClaudeIssue8933_ToolUseProvenanceSemanticsPreserved(t *testing.T) {
	cases := []struct {
		name            string
		payload         string
		wantModified    bool
		wantDroppedSigs int
		wantBytes       string
	}{
		{
			name:            "clean tool_use unchanged",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"p":"a"}}]}]}`,
			wantModified:    false,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"p":"a"}}]}]}`,
		},
		{
			name:            "single signature field stripped",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"sig"}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "all provenance fields stripped and empty extra_content pruned",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s1","thoughtSignature":"s2","thought_signature":"s3","extra_content":{"google":{"thought_signature":"s4"}},"model":"claude-opus-4-1"}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "extra_content google sibling preserved",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"thought_signature":"s4","keep":true}}}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"keep":true}}}]}]}`,
		},
		{
			name:            "extra_content sibling preserved while empty google pruned",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{"thought_signature":"s4"},"other":1}}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"other":1}}]}]}`,
		},
		{
			name:            "pre-existing empty extra_content pruned",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{}}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "pre-existing empty extra_content google pruned with parent",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"google":{}}}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "non-empty unrelated extra_content preserved unchanged",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"other":1}}]}]}`,
			wantModified:    false,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"other":1}}]}]}`,
		},
		{
			name:            "non-object extra_content null preserved unchanged",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":null}]}]}`,
			wantModified:    false,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":null}]}]}`,
		},
		{
			name:            "non-object extra_content string preserved unchanged",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":"raw"}]}]}`,
			wantModified:    false,
			wantDroppedSigs: 0,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":"raw"}]}]}`,
		},
		{
			name:            "null and empty provenance fields still stripped",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":null,"model":""}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}]}`,
		},
		{
			name:            "mixed clean and dirty tool_use with thinking and commentary",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"drop me","signature":""},{"type":"tool_use","id":"t1","name":"Read","input":{"p":"1"}},{"type":"tool_use","id":"t2","name":"Edit","input":{"p":"2"},"signature":"bad","extra_content":{"google":{"thought_signature":"bad2"}}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"tool_result","tool_use_id":"t2","content":"ok"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"note","signature":"cpa:commentary:v1"},{"type":"tool_use","id":"t3","name":"Bash","input":{"cmd":"ls"},"model":"gemini-3"}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 3,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"p":"1"}},{"type":"tool_use","id":"t2","name":"Edit","input":{"p":"2"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"tool_result","tool_use_id":"t2","content":"ok"}]},{"role":"assistant","content":[{"type":"text","text":"note"},{"type":"tool_use","id":"t3","name":"Bash","input":{"cmd":"ls"}}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			report, modified := sanitizeClaudeMessagesForClaudeUpstreamDoc(doc, "claude-sonnet-4-5", false)
			if modified != tc.wantModified {
				t.Fatalf("modified = %v, want %v (out=%s)", modified, tc.wantModified, doc.String())
			}
			if report.DroppedSignatures != tc.wantDroppedSigs {
				t.Fatalf("DroppedSignatures = %d, want %d (out=%s)", report.DroppedSignatures, tc.wantDroppedSigs, doc.String())
			}
			if got := doc.String(); got != tc.wantBytes {
				t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", got, tc.wantBytes)
			}
		})
	}
}

func TestClaudeIssue8933_ToolUseProvenanceAfterPriorDocEdits(t *testing.T) {
	payload := `{"model":"old","stream":false,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}},{"type":"tool_use","id":"t2","name":"Edit","input":{},"signature":"bad","extra_content":{"google":{"thought_signature":"bad2"}}}]}]}`
	doc := ojson.NewDocString(payload)
	if errSet := doc.Set("model", "claude-sonnet-4-5"); errSet != nil {
		t.Fatalf("doc.Set(model) error = %v", errSet)
	}
	if errSet := doc.Set("stream", true); errSet != nil {
		t.Fatalf("doc.Set(stream) error = %v", errSet)
	}

	report, modified := sanitizeClaudeMessagesForClaudeUpstreamDoc(doc, "claude-sonnet-4-5", false)
	if !modified {
		t.Fatalf("expected modified=true")
	}
	if report.DroppedSignatures != 1 {
		t.Fatalf("DroppedSignatures = %d, want 1", report.DroppedSignatures)
	}
	want := `{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}},{"type":"tool_use","id":"t2","name":"Edit","input":{}}]}]}`
	if got := doc.String(); got != want {
		t.Fatalf("output mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestClaudeIssue8933_DuplicateKeysPreserveLegacySemantics(t *testing.T) {
	cases := []struct {
		name            string
		payload         string
		wantModified    bool
		wantDroppedSigs int
		wantBytes       string
	}{
		{
			name:            "duplicate extra_content in tool_use",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"keep":1},"extra_content":{"google":{"thought_signature":null}}}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"extra_content":{"keep":1},"extra_content":{"google":{"thought_signature":null}}}]}]}`,
		},
		{
			name:            "duplicate content key in message",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}],"content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}],"content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`,
		},
		{
			name:            "duplicate messages key at root",
			payload:         `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`,
			wantModified:    true,
			wantDroppedSigs: 1,
			wantBytes:       `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{},"signature":"s"}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			report, modified := sanitizeClaudeMessagesForClaudeUpstreamDoc(doc, "claude-sonnet-4-5", false)
			if modified != tc.wantModified {
				t.Fatalf("modified = %v, want %v (out=%s)", modified, tc.wantModified, doc.String())
			}
			if report.DroppedSignatures != tc.wantDroppedSigs {
				t.Fatalf("DroppedSignatures = %d, want %d (out=%s)", report.DroppedSignatures, tc.wantDroppedSigs, doc.String())
			}
			if got := doc.String(); got != tc.wantBytes {
				t.Fatalf("output bytes mismatch:\n got: %s\nwant: %s", got, tc.wantBytes)
			}
		})
	}
}

func BenchmarkSanitizeClaudeMessagesForClaudeUpstreamDoc_LongSession(b *testing.B) {
	cases := []struct {
		name           string
		toolUseBlocks  int
		toolResultSize int
		toolInputSize  int
		priorDocEdits  bool
	}{
		{name: "100_ToolUse_8KBResult", toolUseBlocks: 100, toolResultSize: 8 << 10},
		{name: "200_ToolUse_8KBResult", toolUseBlocks: 200, toolResultSize: 8 << 10},
		{name: "400_ToolUse_8KBResult", toolUseBlocks: 400, toolResultSize: 8 << 10},
		{name: "800_ToolUse_8KBResult", toolUseBlocks: 800, toolResultSize: 8 << 10},
		{name: "200_ToolUse_8KBInput_8KBResult_PriorEdits", toolUseBlocks: 200, toolResultSize: 8 << 10, toolInputSize: 8 << 10, priorDocEdits: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			payload := buildLongSessionClaudeCodePayload(b, tc.toolUseBlocks, tc.toolResultSize, tc.toolInputSize)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				doc := ojson.NewDoc(payload)
				if tc.priorDocEdits {
					_ = doc.Set("model", "claude-sonnet-4-5")
					_ = doc.Set("stream", true)
				}
				_, modified := sanitizeClaudeMessagesForClaudeUpstreamDoc(doc, "claude-sonnet-4-5", false)
				if modified {
					b.Fatal("expected clean long-session payload not to be modified")
				}
			}
		})
	}
}
