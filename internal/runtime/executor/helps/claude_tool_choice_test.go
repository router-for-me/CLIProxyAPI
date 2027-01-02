package helps

import (
	"bytes"
	"testing"
)

func TestClaude56PreservesExplicitToolChoice(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5-6", "claude-opus-5-6", "anthropic/claude-opus-5-6"} {
		for _, choice := range []string{`{"type":"any"}`, `{"type":"tool","name":"lookup"}`, `{"type":"auto"}`} {
			payload := []byte(`{"tool_choice":` + choice + `,"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)
			got := NormalizeClaudeToolChoice("claude", model, payload)
			if !bytes.Equal(got, payload) {
				t.Errorf("%s with %s changed to %s", model, choice, got)
			}
		}
	}
}
