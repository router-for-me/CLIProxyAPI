package auth

import (
	"maps"
	"testing"
)

func TestAntigravityPickerPresence(t *testing.T) {
	const rows = `"models":{"gemini-demo-high":{},"gemini-demo-sonar":{}}`
	const groups = `{"groups":[{"modelIds":["gemini-demo-sonar"]}]}`
	empty := map[string]struct{}{}
	sonar := map[string]struct{}{"gemini-demo-sonar": {}}
	for _, tc := range []struct {
		fields string
		set    map[string]struct{}
	}{
		{"", nil}, {`,"agentModelSorts":[]`, empty}, {`,"agentModelSorts":[{"groups":[{"modelIds":[]}]}]`, empty},
		{`,"agentModelSorts":[` + groups + `,` + groups + `]`, sonar},
		{`,"agentModelSorts":[{"groups":[{"modelIds":["gemini-demo-sonar","unknown-id"]}]}]`, nil},
		{`,"agentModelSorts":[` + groups + `,{"groups":[]}]`, nil},
		{`,"agentModelSorts":[` + groups + `,{}]`, nil}, {`,"agentModelSorts":[{"groups":[{}]}]`, nil},
		{`,"agentModelSorts":[{"groups":[{"modelIds":[1]}]}]`, nil},
		{`,"agentModelSorts":[` + groups + `],"partial":true`, nil}, {`,"agentModelSorts":[` + groups + `],"nextPageToken":"test-page"`, nil},
		{`,"agentModelSorts":[],"agentModelSorts":[` + groups + `]`, nil},
	} {
		h, ok := ParseAntigravityModelCapabilityHints([]byte(`{` + rows + tc.fields + `}`))
		if !ok || (h.PickerModelIDs == nil) != (tc.set == nil) || !maps.Equal(h.PickerModelIDs, tc.set) {
			t.Errorf("%s: picker=%#v parse=%v", tc.fields, h.PickerModelIDs, ok)
		}
	}
}
