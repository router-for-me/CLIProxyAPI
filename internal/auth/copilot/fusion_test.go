package copilot

import (
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestCopilotFusionPlanValidation(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var models []Model
	if err := json.Unmarshal([]byte(`[{"id":"solver","supported_endpoints":["/chat/completions"],"capabilities":{"supports":{"reasoning_effort":["low","medium","high"]}}}]`), &models); err != nil {
		t.Fatal(err)
	}
	catalog := NewCatalog(models, now)
	for _, tc := range []struct {
		name, path     string
		value          any
		header, effort string
		valid          bool
	}{
		{"header optional", "", nil, "", "medium", true},
		{"mismatched header", "", nil, "other", "", false},
		{"expired token", "session.expires_at", now.Unix(), "", "", false},
		{"missing token", "session.token", "", "", "", false},
		{"case-sensitive role", "steps.0.role", "Generation", "", "", false},
		{"missing concrete model", "steps.0.model_id", "other", "", "", false},
		{"numeric version", "plan_version", 2, "", "", false},
		{"wrong mode", "fusion_mode", HydraFusionMax, "", "", false},
		{"invalid effort", "steps.0.reasoning_effort", "HIGH", "", "", false},
		{"clamp high", "steps.0.reasoning_effort", "xhigh", "", "high", true},
		{"clamp low", "steps.0.reasoning_effort", "none", "", "low", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"fusion_mode":"hydrafusion","plan_version":"2","fusion_pattern":"solo","session":{"token":"grant"},"steps":[{"role":"generation","model_id":"solver","reasoning_effort":"medium"}]}`)
			_ = doc.Set("session.expires_at", now.Add(time.Hour).Unix())
			if tc.path != "" {
				_ = doc.Set(tc.path, tc.value)
			}
			sel, ok := parseFusionPlan(doc.Bytes(), tc.header, HydraFusion, catalog, now, nil)
			if ok != tc.valid || (ok && (sel.SessionToken != "grant" || sel.Plan.Steps[0].Effort != tc.effort)) {
				t.Fatalf("valid=%t, selection=%+v", ok, sel)
			}
		})
	}
}
