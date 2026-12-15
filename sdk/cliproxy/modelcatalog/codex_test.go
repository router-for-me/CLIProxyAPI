package modelcatalog

import (
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const testCodexClientModels = `{"models":[{
	"slug":"example","display_name":"Example","description":"Model",
	"base_instructions":"Test","minimal_client_version":"1","visibility":"list",
	"context_window":1000,"max_context_window":2000,"priority":1,
	"default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],
	"supports_reasoning_effort_updates":true,"use_responses_lite":true
}]}`

func TestParseCodexClientModelsRejectsInvalidEffortUpdates(t *testing.T) {
	for _, raw := range []string{`"true"`, `"false"`, `1`, `{}`, `[]`, `null`} {
		t.Run(raw, func(t *testing.T) {
			doc := ojson.NewDocString(testCodexClientModels)
			if err := doc.SetRaw("models.0.supports_reasoning_effort_updates", raw); err != nil {
				t.Fatal(err)
			}
			_, err := ParseCodexClientModels(doc.Bytes())
			if err == nil || !strings.Contains(err.Error(), "example") || !strings.Contains(err.Error(), "supports_reasoning_effort_updates") {
				t.Fatalf("expected an error identifying the model and field, got %v", err)
			}
		})
	}
}

func TestCodexClientModelCapabilities(t *testing.T) {
	catalog, err := ParseCodexClientModels([]byte(testCodexClientModels))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"exact slug", "example", true},
		{"unknown", "unknown", false},
		{"case mismatch", "EXAMPLE", false},
		{"qualified alias", "tenant/example", false},
		{"suffix", "example(high)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := catalog.SupportsConfigurationUpdate(tc.id); got != tc.want {
				t.Errorf("SupportsConfigurationUpdate(%q) = %t, want %t", tc.id, got, tc.want)
			}
		})
	}
	// Existing Lite and level lookups remain case-insensitive.
	levels := catalog.ThinkingLevels(" EXAMPLE ")
	if !catalog.UsesResponsesLite(" EXAMPLE ") || !slices.Equal(levels, []string{"low", "high"}) {
		t.Fatalf("unexpected template capabilities: levels=%v", levels)
	}
	levels[0] = "changed"
	if catalog.ThinkingLevels("example")[0] != "low" {
		t.Fatal("mutating returned levels changed the catalog")
	}
}
