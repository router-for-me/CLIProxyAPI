package antigravity

import "testing"

func TestBusinessAICodeParentResource(t *testing.T) {
	for _, tc := range []struct {
		parent, wantProject, wantLocation string
	}{
		{"projects/acme-prod", "acme-prod", ""},
		{" projects/acme-prod/locations/Europe ", "acme-prod", "europe"},
		{"projects/acme-prod/locations/us-central1", "acme-prod", "us-central1"},
		{"", "", ""},
		{"acme-prod", "", ""},
		{"projects/", "", ""},
		{"projects/acme prod", "", ""},
		{"projects/acme-prod/locations", "", ""},
		{"projects/acme-prod/locations/bad_location", "", ""},
		{"projects/acme-prod/regions/europe", "", ""},
		{"folders/acme-prod", "", ""},
	} {
		project, location := BusinessAICodeParentResource(tc.parent)
		if project != tc.wantProject || location != tc.wantLocation {
			t.Errorf("BusinessAICodeParentResource(%q) = (%q, %q), want (%q, %q)", tc.parent, project, location, tc.wantProject, tc.wantLocation)
		}
	}
}

func TestAICodeTokenScopePartitioning(t *testing.T) {
	// An entry without a recorded scope predates scope tracking and is an AICode token.
	if !AICodeTokenScopeMatches("", AICodeScope) || !AICodeTokenScopeMatches(BusinessAICodeScope, BusinessAICodeScope) {
		t.Fatal("a token must serve the scope it was minted for")
	}
	if AICodeTokenScopeMatches("", BusinessAICodeScope) || AICodeTokenScopeMatches(BusinessAICodeScope, AICodeScope) {
		t.Fatal("a token must not serve another scope")
	}
	if got := AICodeTokenFlightKey("cred", AICodeScope); got != "cred" {
		t.Fatalf("consumer flight key = %q, want the bare cache key", got)
	}
	if got := AICodeTokenFlightKey("cred", BusinessAICodeScope); got == "cred" || got == AICodeTokenFlightKey("cred", "") {
		t.Fatalf("business flight key = %q, want it distinct from the consumer key", got)
	}
}
