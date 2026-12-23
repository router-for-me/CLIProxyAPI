package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestNormalizeKimiToolChangesDoc(t *testing.T) {
	const run = `{"name":"run","input_schema":{"type":"object"}}`
	const keep = `{"name":"keep","input_schema":{"type":"object"}}`
	const removeRun = `{"role":"system","content":[{"type":"tool_removal","tool":{"type":"tool_reference","name":"run"}}]}`
	const turns = `{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},`
	const after = `{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"go"}`
	tests := []struct {
		name     string
		provider string
		in       string
		want     string
	}{
		{
			name:     "removing every tool drops tools and tool_choice",
			provider: "kimi",
			in:       `{"messages":[` + turns + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `],"tool_choice":{"type":"any"}}`,
			want:     `{"messages":[` + after + `]}`,
		},
		{
			name:     "removing the forced tool downgrades tool_choice to auto",
			provider: "kimi",
			in:       `{"messages":[` + turns + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `,` + keep + `],"tool_choice":{"type":"tool","name":"run","disable_parallel_tool_use":true}}`,
			want:     `{"messages":[` + after + `],"tools":[` + keep + `],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`,
		},
		{
			name:     "tool_choice for a remaining tool is kept",
			provider: "kimi",
			in:       `{"messages":[` + turns + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `,` + keep + `],"tool_choice":{"type":"tool","name":"keep"}}`,
			want:     `{"messages":[` + after + `],"tools":[` + keep + `],"tool_choice":{"type":"tool","name":"keep"}}`,
		},
		{
			name:     "addition without top-level tools declares the tool",
			provider: "kimi",
			in:       `{"messages":[` + turns + `{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":` + run + `}}]},{"role":"user","content":"go"}]}`,
			want:     `{"messages":[` + after + `],"tools":[` + run + `]}`,
		},
		{
			name:     "same-role turns with message metadata are not merged",
			provider: "kimi",
			in:       `{"messages":[{"role":"user","content":"hi","id":"m1"},` + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `,` + keep + `]}`,
			want:     `{"messages":[{"role":"user","content":"hi","id":"m1"},{"role":"user","content":"go"}],"tools":[` + keep + `]}`,
		},
		{
			name:     "merging an empty string adds no text block",
			provider: "kimi",
			in:       `{"messages":[{"role":"user","content":""},` + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `,` + keep + `]}`,
			want:     `{"messages":[{"role":"user","content":[{"type":"text","text":"go"}]}],"tools":[` + keep + `]}`,
		},
		{
			name:     "merging an empty array keeps the other turn",
			provider: "kimi",
			in:       `{"messages":[{"role":"user","content":"go"},` + removeRun + `,{"role":"user","content":[]}],"tools":[` + run + `,` + keep + `]}`,
			want:     `{"messages":[{"role":"user","content":[{"type":"text","text":"go"}]}],"tools":[` + keep + `]}`,
		},
		{
			name:     "merging two empty turns keeps the first",
			provider: "kimi",
			in:       `{"messages":[{"role":"user","content":""},` + removeRun + `,{"role":"user","content":[]}],"tools":[` + run + `,` + keep + `]}`,
			want:     `{"messages":[{"role":"user","content":""}],"tools":[` + keep + `]}`,
		},
		{
			name:     "other providers are untouched",
			provider: "claude",
			in:       `{"messages":[` + turns + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `],"tool_choice":{"type":"any"}}`,
			want:     `{"messages":[` + turns + removeRun + `,{"role":"user","content":"go"}],"tools":[` + run + `],"tool_choice":{"type":"any"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDocString(tt.in)
			if err := NormalizeKimiToolChangesDoc(tt.provider, doc); err != nil {
				t.Fatalf("NormalizeKimiToolChangesDoc() error = %v", err)
			}
			if got := doc.String(); got != tt.want {
				t.Errorf("NormalizeKimiToolChangesDoc() = %s, want %s", got, tt.want)
			}
		})
	}
}
