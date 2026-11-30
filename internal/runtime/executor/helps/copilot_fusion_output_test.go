package helps

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestFusionPromptLineEndings(t *testing.T) {
	for name, asset := range map[string]string{
		"judge": fusionJudgeSystem, "critic": fusionCriticSystem, "phases": fusionPhases, "evidence": fusionUnavailable,
	} {
		t.Run(name, func(t *testing.T) {
			lf := strings.ReplaceAll(asset, "\r\n", "\n")
			if got := fusionPromptText(strings.ReplaceAll(lf, "\n", "\r\n")); got != strings.TrimSuffix(lf, "\n") {
				t.Fatal("CRLF checkout changed the CLI template")
			}
		})
	}
	review := FusionReview{Task: "first\r\nsecond"}
	user, err := review.render("judge")
	if err != nil || !strings.Contains(user, review.Task) {
		t.Fatal("rendering changed client line endings")
	}
}

func TestCopilotFusionToolStreamHidesProvisionalBlocks(t *testing.T) {
	for _, tc := range []struct {
		format translator.Format
		events []string
	}{
		{translator.FormatOpenAIResponse, []string{
			`{"type":"response.created","response":{"id":"resp","output":[]}}`,
			`{"type":"response.output_text.delta","delta":"PRIVATE draft without output_index"}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"private","summary":[{"text":"PRIVATE"}]}}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc","call_id":"client-action","name":"lookup"}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`,
			`{"type":"response.completed","response":{"id":"resp","output_text":"PRIVATE","output":[{"type":"message","content":[{"type":"output_text","text":"PRIVATE"}]},{"type":"function_call","id":"fc","call_id":"client-action","name":"lookup","arguments":"{}"}]}}`,
		}},
		{translator.FormatClaude, []string{
			`{"type":"message_start","message":{"type":"message","content":[{"type":"text","text":"PRIVATE"}]}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"PRIVATE"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"PRIVATE"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"client-action","name":"lookup"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`{"type":"message_stop"}`,
		}},
	} {
		t.Run(tc.format.String(), func(t *testing.T) {
			wire := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
			output, err := ReadFusionOutput(t.Context(), strings.NewReader(wire), tc.format, true, func([]byte) error { return nil })
			if err != nil || !output.Tools {
				t.Fatalf("phase tools=%v, err=%v", output.Tools, err)
			}
			public := string(output.ToolBody(tc.format, true, nil))
			if strings.Contains(public, "PRIVATE") || !strings.Contains(public, "client-action") || !strings.Contains(public, `":0`) || !strings.Contains(public, "{}") {
				t.Fatalf("incorrect public tool stream: %s", public)
			}
		})
	}
}

func TestCopilotFusionOnlyShortensTheRepairSummary(t *testing.T) {
	draft := strings.Repeat("ü", 6000) + " beyond repair boundary"
	plan := &CopilotAutoPlan{}
	review, _ := plan.NewFusionReview([]byte(`{"messages":[{"role":"user","content":"Original task"}]}`), translator.FormatOpenAI, draft)
	for _, pattern := range []string{"cascade", "critique"} {
		body, err := review.Request(pattern)
		if err != nil || !strings.Contains(string(body), draft) {
			t.Fatalf("%s reviewer did not receive the full draft: %v", pattern, err)
		}
	}
	revision, err := review.Handoff("critique", `{"assessment":"revise","feedback":"fix","defect":{"target":"example","evidence":"missing example"}}`, "")
	if err != nil || !strings.Contains(revision, draft) {
		t.Fatalf("revision lost the full draft: %v", err)
	}
	repair, err := review.Handoff("cascade", `{"score":2,"rationale":"insufficient evidence"}`, "")
	if err != nil || !strings.Contains(repair, strings.Repeat("ü", 6000)) || strings.Contains(repair, "beyond repair boundary") || !strings.Contains(repair, "Primary summary truncated: true") {
		t.Fatal("incorrect bounded repair summary")
	}
}
