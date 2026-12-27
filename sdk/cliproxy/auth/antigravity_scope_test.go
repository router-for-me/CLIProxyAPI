package auth

import "testing"

func TestAntigravityAICodeScopePolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		state    AntigravityAICodeScopeState
		block    bool
	}{
		{"legacy", map[string]any{"scope": "other"}, AICodeScopeUnknown, false},
		{"granted", map[string]any{"aicode_scope_granted": true}, AICodeScopeGranted, false},
		{"refused", map[string]any{"aicode_scope_granted": false}, AICodeScopeDenied, true},
		{"wrong type", map[string]any{"aicode_scope_granted": "true"}, AICodeScopeInvalid, true},
		{"null", map[string]any{"aicode_scope_granted": nil}, AICodeScopeInvalid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AntigravityAICodeScope(tc.metadata); got != tc.state {
				t.Fatalf("scope = %v, want %v", got, tc.state)
			}
			a := &Auth{Provider: "antigravity", Metadata: tc.metadata}
			for _, view := range []*Auth{a, {Provider: a.Provider, Metadata: a.SchedulingMetadata()}} {
				for _, mode := range []string{"auto", "v1alpha", "v1internal", ""} {
					want := tc.block && (mode == "auto" || mode == "v1alpha")
					if got := AntigravityCatalogScopeDenied(view, mode); got != want {
						t.Fatalf("mode %q: blocked = %v, want %v", mode, got, want)
					}
				}
			}
		})
	}
}
