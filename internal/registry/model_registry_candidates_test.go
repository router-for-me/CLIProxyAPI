package registry

import (
	"slices"
	"sync"
	"testing"
)

func newIsolatedTestRegistry() *ModelRegistry {
	return &ModelRegistry{
		models:                make(map[string]*ModelRegistration),
		clientModels:          make(map[string][]string),
		clientModelInfos:      make(map[string]map[string]*ModelInfo),
		clientModelCandidates: make(map[string]clientModelCandidateEntry),
		clientProviders:       make(map[string]string),
		clientEpochs:          make(map[string]uint64),
		clientGenerations:     make(map[string]uint64),
		availableModelsCache:  make(map[string]availableModelsCacheEntry),
		webSearchClientCounts: make(map[string]int),
		mutex:                 &sync.RWMutex{},
	}
}

func TestModelRegistryCandidatesLifecycleAndProviderAggregation(t *testing.T) {
	reg := newIsolatedTestRegistry()

	// Stale epoch must be rejected without writing candidates.
	if _, ok := reg.ReplaceClientModelsWithCandidates("ag-1", "antigravity", 99, []*ModelInfo{{ID: "m1"}}, []*ModelInfo{{ID: "m1"}}); ok {
		t.Fatal("ReplaceClientModelsWithCandidates succeeded with stale epoch")
	}
	if got := reg.GetModelCandidatesByProvider("antigravity"); len(got) != 0 {
		t.Fatalf("unexpected candidates after rejected replace: %+v", got)
	}

	// Register two clients with overlapping and distinct candidates; verify deterministic merge and WebSearch OR.
	ep1, ok := reg.ReplaceClientModelsWithCandidates("ag-b", "antigravity", 0,
		[]*ModelInfo{{ID: "alias-a"}},
		[]*ModelInfo{{ID: "gemini-4-hydrogen-medium"}, {ID: "gemini-4-hydrogen-low", SupportsWebSearch: true}},
	)
	if !ok {
		t.Fatal("ReplaceClientModelsWithCandidates(ag-b) failed")
	}
	ep2, ok := reg.ReplaceClientModelsWithCandidates("ag-a", "antigravity", 0,
		nil, // simulates 100% wildcard exclusion
		[]*ModelInfo{{ID: "gemini-4-hydrogen-low", SupportsWebSearch: false}, {ID: "gemini-4-hydrogen-sonar"}},
	)
	if !ok {
		t.Fatal("ReplaceClientModelsWithCandidates(ag-a) failed")
	}
	if len(reg.GetModelsForClient("ag-a")) != 0 {
		t.Fatal("all-excluded client ag-a must not expose routable models")
	}

	got := reg.GetModelCandidatesByProvider("antigravity")
	gotIDs := make([]string, 0, len(got))
	var lowWebSearch bool
	for _, m := range got {
		gotIDs = append(gotIDs, m.ID)
		if m.ID == "gemini-4-hydrogen-low" {
			lowWebSearch = m.SupportsWebSearch
		}
	}
	wantIDs := []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-sonar"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("GetModelCandidatesByProvider = %v, want %v", gotIDs, wantIDs)
	}
	if !lowWebSearch {
		t.Fatal("expected merged candidate gemini-4-hydrogen-low to retain SupportsWebSearch=true")
	}

	// Mutating returned slice entries must not mutate registry state.
	got[0].ID = "mutated"
	if reg.GetModelCandidatesByProvider("antigravity")[0].ID != "gemini-4-hydrogen-low" {
		t.Fatal("caller mutation leaked into registry candidates")
	}

	// Revocation via ReplaceClientModels(..., nil) clears candidates for ag-b.
	if _, ok := reg.ReplaceClientModels("ag-b", "antigravity", ep1, nil); !ok {
		t.Fatal("ReplaceClientModels(ag-b, nil) failed")
	}
	afterRevoke := reg.GetModelCandidatesByProvider("antigravity")
	afterRevokeIDs := []string{}
	for _, m := range afterRevoke {
		afterRevokeIDs = append(afterRevokeIDs, m.ID)
	}
	if !slices.Equal(afterRevokeIDs, []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-sonar"}) {
		t.Fatalf("after revoking ag-b: got %v, want [gemini-4-hydrogen-low gemini-4-hydrogen-sonar]", afterRevokeIDs)
	}

	// Unregistering an all-excluded client (no clientModels entry) still clears its candidates.
	if !reg.UnregisterClientIfEpochCurrent("ag-a", ep2, func() bool { return true }) {
		t.Fatal("UnregisterClientIfEpochCurrent(ag-a) failed")
	}
	if remaining := reg.GetModelCandidatesByProvider("antigravity"); len(remaining) != 0 {
		t.Fatalf("expected no candidates after unregistering all clients, got %+v", remaining)
	}
}

func TestRegisterClientIfEpochCurrentWithCandidates(t *testing.T) {
	reg := newIsolatedTestRegistry()
	const (
		clientID = "wb-auth-1"
		provider = "workbuddy"
	)

	// Stale epoch or rejected publish fence must leave registry and candidates untouched.
	if ok := reg.RegisterClientIfEpochCurrentWithCandidates(clientID, provider, 99,
		[]*ModelInfo{{ID: "m-keep"}}, []*ModelInfo{{ID: "m-keep"}, {ID: "m-excluded"}}, func() bool { return true }); ok {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates succeeded with stale epoch")
	}
	if ok := reg.RegisterClientIfEpochCurrentWithCandidates(clientID, provider, 0,
		[]*ModelInfo{{ID: "m-keep"}}, []*ModelInfo{{ID: "m-keep"}, {ID: "m-excluded"}}, func() bool { return false }); ok {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates succeeded despite publish returning false")
	}
	if got := reg.GetModelCandidatesByProvider(provider); len(got) != 0 {
		t.Fatalf("unexpected candidates after rejected registration: %+v", got)
	}

	// Empty routable models with non-empty candidates (wildcard exclusion) must advance epoch and retain candidates.
	if ok := reg.RegisterClientIfEpochCurrentWithCandidates(clientID, provider, 0,
		nil, []*ModelInfo{{ID: "m-excluded"}, {ID: "m-keep"}}, func() bool { return true }); !ok {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates(wildcard) failed")
	}
	ep1 := reg.ClientRegistrationEpoch(clientID)
	if ep1 == 0 {
		t.Fatal("expected epoch to advance on empty-model candidate registration")
	}
	if routed := reg.GetModelsForClient(clientID); len(routed) != 0 {
		t.Fatalf("expected 0 routable models, got %+v", routed)
	}
	got := reg.GetModelCandidatesByProvider(provider)
	if len(got) != 2 || got[0].ID != "m-excluded" || got[1].ID != "m-keep" {
		t.Fatalf("candidates = %+v, want [m-excluded m-keep]", got)
	}

	// RegisterClientIfEpochCurrent (without candidates) clears previously stored candidates.
	if ok := reg.RegisterClientIfEpochCurrent(clientID, provider, ep1, []*ModelInfo{{ID: "m-keep"}}, func() bool { return true }); !ok {
		t.Fatal("RegisterClientIfEpochCurrent failed")
	}
	if cleared := reg.GetModelCandidatesByProvider(provider); len(cleared) != 0 {
		t.Fatalf("expected candidates cleared by RegisterClientIfEpochCurrent, got %+v", cleared)
	}

	// Re-record candidates and verify UnregisterClientIfEpochCurrent clears them.
	ep2 := reg.ClientRegistrationEpoch(clientID)
	if ok := reg.RegisterClientIfEpochCurrentWithCandidates(clientID, provider, ep2,
		nil, []*ModelInfo{{ID: "m-keep"}}, func() bool { return true }); !ok {
		t.Fatal("RegisterClientIfEpochCurrentWithCandidates(re-record) failed")
	}
	ep3 := reg.ClientRegistrationEpoch(clientID)
	if ok := reg.UnregisterClientIfEpochCurrent(clientID, ep3, func() bool { return true }); !ok {
		t.Fatal("UnregisterClientIfEpochCurrent failed")
	}
	if remaining := reg.GetModelCandidatesByProvider(provider); len(remaining) != 0 {
		t.Fatalf("expected no candidates after unregister, got %+v", remaining)
	}
}
