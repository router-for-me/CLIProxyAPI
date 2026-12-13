package registry

import "testing"

func TestDevinSWE16SlowRemoved_Issue9053(t *testing.T) {
	// The Devin catalog no longer exposes swe-1-6-slow: SWE-1.6 has a single
	// tier whose model id is swe-1-6.
	foundSWE16 := false
	for _, m := range GetDevinModels() {
		if m == nil {
			continue
		}
		if m.ID == "swe-1-6-slow" {
			t.Fatalf("Devin catalog should not contain swe-1-6-slow: %+v", m)
		}
		if m.ID == "swe-1-6" {
			foundSWE16 = true
		}
	}
	if !foundSWE16 {
		t.Fatal("expected the Devin catalog to keep swe-1-6")
	}
	if m := LookupDevinModel("devin/swe-1-6-slow"); m != nil {
		t.Fatalf("LookupDevinModel(\"devin/swe-1-6-slow\") = %+v, want nil", m)
	}

	// A later catalog update must not resurrect the removed model.
	payloadWithoutSlow := []byte(`{"devin": [{"id": "devin/swe-2", "display_name": "SWE-2"}]}`)
	if _, errUpdate := loadDevinModelsFromBytes(payloadWithoutSlow, "test-issue-9053"); errUpdate != nil {
		t.Fatalf("loadDevinModelsFromBytes failed: %v", errUpdate)
	}
	t.Cleanup(func() {
		if _, errRestore := loadDevinModelsFromBytes(embeddedDevinModelsJSON, "embed"); errRestore != nil {
			t.Errorf("loadDevinModelsFromBytes restore failed: %v", errRestore)
		}
	})
	for _, m := range GetDevinModels() {
		if m != nil && m.ID == "swe-1-6-slow" {
			t.Fatalf("swe-1-6-slow reappeared after a catalog update: %+v", m)
		}
	}
}
