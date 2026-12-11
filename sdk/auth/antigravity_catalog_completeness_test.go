package auth

import "testing"

// The family catalog is observed only from a whole response. A valid
// groupedModels object inside a partial or paginated response is not evidence
// of the complete family list, exactly as it is not evidence of the complete
// picker; otherwise the family status would read complete with an empty or
// truncated family list.
//
// The base payload is the smallest one the family grouping test observes.
func TestCredentialModelFamilyGroupingRequiresWholeResponse(t *testing.T) {
	const base = `{"models":{},"groupedModels":{}}`
	for _, tc := range []struct {
		name       string
		payload    string
		wantFamily bool
	}{
		{name: "complete response", payload: `{` + base[1:], wantFamily: true},
		{name: "explicitly not partial", payload: `{"partial":false,` + base[1:], wantFamily: true},
		{name: "empty next page token", payload: `{"nextPageToken":"",` + base[1:], wantFamily: true},
		{name: "explicitly complete", payload: `{"complete":true,` + base[1:], wantFamily: true},
		{name: "partial", payload: `{"partial":true,` + base[1:], wantFamily: false},
		{name: "snake partial", payload: `{"is_partial":true,` + base[1:], wantFamily: false},
		{name: "incomplete", payload: `{"incomplete":true,` + base[1:], wantFamily: false},
		{name: "truncated", payload: `{"truncated":true,` + base[1:], wantFamily: false},
		{name: "hasMore", payload: `{"hasMore":true,` + base[1:], wantFamily: false},
		{name: "next page token", payload: `{"nextPageToken":"page-2",` + base[1:], wantFamily: false},
		{name: "explicitly not complete", payload: `{"complete":false,` + base[1:], wantFamily: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hints, ok := ParseAntigravityModelCapabilityHints([]byte(tc.payload))
			if !ok && tc.wantFamily {
				t.Fatalf("the catalog response was not parsed: %s", tc.payload)
			}
			if hints.FamilyCatalogObserved != tc.wantFamily {
				t.Fatalf("FamilyCatalogObserved = %t, want %t for %s", hints.FamilyCatalogObserved, tc.wantFamily, tc.payload)
			}
		})
	}
}

// The picker and the family catalog share one completeness rule, so the same
// indicator that rejects the picker also rejects the family observation.
func TestCredentialCatalogObservationsShareCompletenessRule(t *testing.T) {
	const picker = `"agentModelSorts":[{"groups":[{"modelIds":[]}]}]`
	const groups = `"groupedModels":{},"models":{}`
	for _, indicator := range []string{`"partial":true`, `"hasMore":true`, `"nextPageToken":"p2"`, `"complete":false`} {
		hints, _ := ParseAntigravityModelCapabilityHints([]byte(`{` + indicator + `,` + groups + `,` + picker + `}`))
		if hints.PickerModelIDs != nil {
			t.Fatalf("%s: the picker was observed from an incomplete response", indicator)
		}
		if hints.FamilyCatalogObserved {
			t.Fatalf("%s: the family catalog was observed while the picker was not; the two observations disagree", indicator)
		}
	}
	hints, _ := ParseAntigravityModelCapabilityHints([]byte(`{` + groups + `,` + picker + `}`))
	if hints.PickerModelIDs == nil || !hints.FamilyCatalogObserved {
		t.Fatalf("a complete response must observe both the picker and the family catalog")
	}
}
