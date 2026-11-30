package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestFindAllAntigravityCreditsCandidateAuths_PrefersKnownCreditsThenUnknown(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	models := []*registry.ModelInfo{{ID: "claude-sonnet-4-6"}, {ID: "gemini-3-flash"}}
	for _, id := range []string{"zz-credits", "aa-unknown", "mm-no"} {
		reg.RegisterClient(id, "antigravity", models)
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}

	m := &Manager{
		auths: map[string]*Auth{
			"zz-credits": {ID: "zz-credits", Provider: "antigravity"},
			"aa-unknown": {ID: "aa-unknown", Provider: "antigravity"},
			"mm-no":      {ID: "mm-no", Provider: "antigravity"},
		},
		executors: map[string]ProviderExecutor{
			"antigravity": schedulerTestExecutor{},
		},
	}

	SetAntigravityCreditsHint("zz-credits", AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	})
	SetAntigravityCreditsHint("mm-no", AntigravityCreditsHint{
		Known:     true,
		Available: false,
		UpdatedAt: time.Now(),
	})

	opts := cliproxyexecutor.Options{}

	candidates, errCandidates := m.findAllAntigravityCreditsCandidateAuths(context.Background(), "claude-sonnet-4-6", opts)
	if errCandidates != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths() error = %v", errCandidates)
	}
	if len(candidates) != 2 {
		t.Fatalf("candidates len = %d, want 2", len(candidates))
	}
	if candidates[0].auth.ID != "zz-credits" {
		t.Fatalf("candidates[0].auth.ID = %q, want %q", candidates[0].auth.ID, "zz-credits")
	}
	if candidates[1].auth.ID != "aa-unknown" {
		t.Fatalf("candidates[1].auth.ID = %q, want %q", candidates[1].auth.ID, "aa-unknown")
	}

	nonClaude, errNonClaude := m.findAllAntigravityCreditsCandidateAuths(context.Background(), "gemini-3-flash", opts)
	if errNonClaude != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(non claude) error = %v", errNonClaude)
	}
	if len(nonClaude) != 0 {
		t.Fatalf("nonClaude len = %d, want 0", len(nonClaude))
	}

	pinnedOpts := cliproxyexecutor.Options{
		Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "aa-unknown"},
	}
	pinned, errPinned := m.findAllAntigravityCreditsCandidateAuths(context.Background(), "claude-sonnet-4-6", pinnedOpts)
	if errPinned != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(pinned) error = %v", errPinned)
	}
	if len(pinned) != 1 {
		t.Fatalf("pinned len = %d, want 1", len(pinned))
	}
	if pinned[0].auth.ID != "aa-unknown" {
		t.Fatalf("pinned[0].auth.ID = %q, want %q", pinned[0].auth.ID, "aa-unknown")
	}

	// Once the negative hint expires (>= 10 minutes), mm-no should be retried as an unknown candidate.
	SetAntigravityCreditsHint("mm-no", AntigravityCreditsHint{
		Known:     true,
		Available: false,
		UpdatedAt: time.Now().Add(-10*time.Minute - time.Second),
	})
	t.Cleanup(func() {
		SetAntigravityCreditsHint("zz-credits", AntigravityCreditsHint{})
		SetAntigravityCreditsHint("mm-no", AntigravityCreditsHint{})
	})

	afterExpiry, errAfterExpiry := m.findAllAntigravityCreditsCandidateAuths(context.Background(), "claude-sonnet-4-6", opts)
	if errAfterExpiry != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(after expiry) error = %v", errAfterExpiry)
	}
	if len(afterExpiry) != 3 {
		t.Fatalf("afterExpiry candidates len = %d, want 3", len(afterExpiry))
	}
	if afterExpiry[0].auth.ID != "zz-credits" || afterExpiry[1].auth.ID != "aa-unknown" || afterExpiry[2].auth.ID != "mm-no" {
		t.Fatalf("afterExpiry order = [%s, %s, %s], want [zz-credits, aa-unknown, mm-no]",
			afterExpiry[0].auth.ID, afterExpiry[1].auth.ID, afterExpiry[2].auth.ID)
	}
}

func TestFindAllAntigravityCreditsCandidateAuths_ExcludesCredentialWideLockouts(t *testing.T) {
	const model = "claude-sonnet-4-6"
	reg := registry.GetGlobalRegistry()
	future := time.Now().Add(30 * time.Minute)
	auths := map[string]*Auth{
		"ag-lockout-healthy": {
			ID:       "ag-lockout-healthy",
			Provider: "antigravity",
			Status:   StatusActive,
		},
		"ag-lockout-credential": {
			ID:                   "ag-lockout-credential",
			Provider:             "antigravity",
			Status:               StatusActive,
			credentialRetryAfter: future,
		},
		"ag-lockout-nonauth": {
			ID:                          "ag-lockout-nonauth",
			Provider:                    "antigravity",
			Status:                      StatusActive,
			nonAuthCredentialRetryAfter: future,
		},
		"ag-lockout-signin": {
			ID:             "ag-lockout-signin",
			Provider:       "antigravity",
			Status:         StatusActive,
			RequiresSignIn: true,
		},
		"ag-lockout-expired": {
			ID:                          "ag-lockout-expired",
			Provider:                    "antigravity",
			Status:                      StatusActive,
			credentialRetryAfter:        time.Now().Add(-time.Minute),
			nonAuthCredentialRetryAfter: time.Now().Add(-time.Minute),
		},
	}
	for id := range auths {
		reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}

	m := &Manager{
		auths: auths,
		executors: map[string]ProviderExecutor{
			"antigravity": schedulerTestExecutor{},
		},
	}

	candidates, errCandidates := m.findAllAntigravityCreditsCandidateAuths(context.Background(), model, cliproxyexecutor.Options{})
	if errCandidates != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths() error = %v", errCandidates)
	}
	got := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		got = append(got, candidate.auth.ID)
	}
	want := []string{"ag-lockout-expired", "ag-lockout-healthy"}
	if len(got) != len(want) {
		t.Fatalf("candidate ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidate ids = %v, want %v", got, want)
		}
	}
}

func TestFindAllAntigravityCreditsCandidateAuths_HomeKVUnavailableReturnsError(t *testing.T) {
	homekv.SetCurrent(homekv.New(internalconfig.HomeConfig{Enabled: false}))
	t.Cleanup(homekv.ClearCurrent)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("ag-home-kv", "antigravity", []*registry.ModelInfo{{ID: "claude-sonnet-4-6"}})
	t.Cleanup(func() { reg.UnregisterClient("ag-home-kv") })

	m := &Manager{
		auths: map[string]*Auth{
			"ag-home-kv": {ID: "ag-home-kv", Provider: "antigravity"},
		},
		executors: map[string]ProviderExecutor{
			"antigravity": schedulerTestExecutor{},
		},
	}

	candidates, errCandidates := m.findAllAntigravityCreditsCandidateAuths(context.Background(), "claude-sonnet-4-6", cliproxyexecutor.Options{})
	if errCandidates == nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths() error = nil, candidates=%#v", candidates)
	}
	if status := statusCodeFromError(errCandidates); status != http.StatusServiceUnavailable {
		t.Fatalf("statusCodeFromError() = %d, want %d; err=%v", status, http.StatusServiceUnavailable, errCandidates)
	}
	if !strings.Contains(errCandidates.Error(), "home kv store unavailable") {
		t.Fatalf("error = %v, want home kv store unavailable", errCandidates)
	}
}

func TestCreditsCandidatesDoNotSwitchFromAttemptedCredential(t *testing.T) {
	const model = "claude-sonnet-4-6"
	const original, other = "credits-test-original", "credits-test-other"
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{original, other} {
		reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	m := &Manager{
		auths: map[string]*Auth{
			original: {ID: original, Provider: "antigravity"},
			other:    {ID: other, Provider: "antigravity"},
		},
		executors: map[string]ProviderExecutor{"antigravity": schedulerTestExecutor{}},
	}
	for _, tc := range []struct {
		name     string
		attempts []string
		refused  bool
		want     string
	}{
		{name: "no original"},
		{name: "one original", attempts: []string{original}, want: original},
		{name: "original refused", attempts: []string{original}, refused: true},
		{name: "ambiguous original", attempts: []string{original, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withRequestAttemptedAuths(withRequestRefusedAuths(t.Context()))
			for _, id := range tc.attempts {
				recordRequestAttemptedAuth(ctx, id)
			}
			if tc.refused {
				recordRequestRefusedAuth(ctx, original)
			}
			got, errCandidates := m.findAllAntigravityCreditsCandidateAuths(ctx, model, cliproxyexecutor.Options{})
			if errCandidates != nil {
				t.Fatal(errCandidates)
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("got %d candidates, want none", len(got))
				}
			} else if len(got) != 1 || got[0].auth.ID != tc.want {
				t.Fatalf("candidates = %+v, want only %s", got, tc.want)
			}
		})
	}
}
