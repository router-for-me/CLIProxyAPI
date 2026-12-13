package auth

import (
	"crypto/sha256"
	"net/http"
	"strconv"

	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodelease"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodeModeSelectionAndWireCredential(t *testing.T) {
	const model = "code-mode-test-claude"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	ctx := WithSkipPersist(t.Context())
	scope := codemodelease.Scope{Organization: "one-org", Policy: sha256.Sum256([]byte("policy"))}
	var members []codemodelease.Credential
	for _, name := range []string{"approved-a", "approved-b", "unapproved"} {
		id := t.Name() + "-" + name
		token := "fixture-" + name
		a := &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: map[string]any{
			"access_token": token, "organization_uuid": "one-org", "expired": time.Now().Add(time.Hour).Format(time.RFC3339),
		}}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := manager.Register(ctx, a); err != nil {
			t.Fatal(err)
		}
		if name != "unapproved" {
			members = append(members, codemodelease.Credential{ID: codemodelease.CredentialID(id), Scope: scope, Token: codemodelease.Fingerprint(token)})
		}
	}
	leases := codemodelease.NewRegistry()
	id, err := leases.Issue("caller", members, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	approval, err := leases.Resolve(id, "caller")
	if err != nil {
		t.Fatal(err)
	}
	ctx = manager.WithCodeModeApproval(ctx, approval, func(codemodelease.Credential) bool { return true })
	tried := map[string]struct{}{string(members[0].ID): {}}
	selected, _, _, err := manager.pickNextMixed(ctx, []string{"claude"}, model, executor.Options{}, tried)
	if err != nil || selected == nil || selected.ID != string(members[1].ID) {
		t.Fatalf("approved failover not selected: %v", err)
	}
	tried[selected.ID] = struct{}{}
	if _, _, _, err := manager.pickNextMixed(ctx, []string{"claude"}, model, executor.Options{}, tried); err == nil {
		t.Fatal("exhausted approval widened to an unapproved account")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+CodeModeCredential(selected))
	if err := ValidateCodeModeSend(req, selected); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer replacement-token")
	if err := ValidateCodeModeSend(req, selected); err == nil {
		t.Fatal("accepted a different wire token under the same credential ID")
	}
	req.Header.Set("Authorization", "Bearer "+CodeModeCredential(selected))
	selected.Disabled = true
	if _, err := manager.Update(ctx, selected); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCodeModeSend(req, selected); err == nil {
		t.Fatal("accepted a credential disabled after selection")
	}
}

func TestCodeModePoolResetRequiresEveryEligibleAccountAndTrustedWindow(t *testing.T) {
	const model = "code-mode-reset-test-model"
	now := time.Now().Truncate(time.Second)
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	base := WithSkipPersist(t.Context())
	scope := codemodelease.Scope{Organization: "org", Policy: sha256.Sum256([]byte("policy"))}
	var members []codemodelease.Credential
	makeCandidate := func(name string, wait time.Duration, leased bool) *Auth {
		id := t.Name() + "-" + name
		auth := &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: map[string]any{
			"access_token": name, "organization_uuid": "org", "expired": now.Add(time.Hour).Format(time.RFC3339),
		}}
		if wait > 0 {
			auth.Unavailable = true
			auth.NextRetryAfter = now.Add(wait + time.Second)
			auth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: auth.NextRetryAfter, cooldownSignals: rejectedClaudeSignalsForCooldown("claude", http.Header{
				"Anthropic-Ratelimit-Unified-5h-Status":      {"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Reset":       {strconv.FormatInt(now.Add(wait).Unix(), 10)},
				"Anthropic-Ratelimit-Unified-Overage-Status": {"rejected"},
			})}
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := m.Register(base, auth); err != nil {
			t.Fatal(err)
		}
		if leased {
			members = append(members, codemodelease.Credential{ID: codemodelease.CredentialID(id), Scope: scope, Token: codemodelease.Fingerprint(name)})
		}
		return auth
	}
	makeCandidate("later", 22*time.Minute, true)
	first := makeCandidate("earlier", 8*time.Minute, true)
	makeCandidate("ready-but-not-approved", 0, false)
	leases := codemodelease.NewRegistry()
	id, err := leases.Issue("caller", members, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	lease, err := leases.Resolve(id, "caller")
	if err != nil {
		t.Fatal(err)
	}
	ctx := m.WithCodeModeApproval(base, lease, func(codemodelease.Credential) bool { return true })
	cause := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "test 429"}
	result := func() error {
		return m.annotateCodeModePoolExhaustion(ctx, []string{"claude"}, model, executor.Options{}, cause, now)
	}
	value := func() string { return CodeModePoolResetHeaderValue(ctx, result(), now) }
	if got, want := value(), "v1;"+scope.Label()+";"+strconv.FormatInt(first.NextRetryAfter.Unix(), 10); got != want {
		t.Fatalf("reset=%q want %q", got, want)
	}
	if got := CodeModePoolResetHeaderValue(base, result(), now); got != "" {
		t.Fatalf("unleased response reported %q", got)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Auth)
	}{
		{"unknown reset", func(a *Auth) { delete(a.Quota.cooldownSignals, "Anthropic-Ratelimit-Unified-5h-Reset") }},
		{"overage enabled", func(a *Auth) { a.Quota.cooldownSignals["Anthropic-Ratelimit-Unified-Overage-Status"] = "allowed" }},
		{"unrelated cooldown", func(a *Auth) {
			a.NextRetryAfter = a.NextRetryAfter.Add(time.Minute)
			a.Quota.NextRecoverAt = a.NextRetryAfter
		}},
		{"ready account", func(a *Auth) { a.Unavailable = false; a.NextRetryAfter = time.Time{}; a.Quota = QuotaState{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := first.Clone()
			tc.mutate(next)
			// Populate this case's scheduler snapshot directly: Update reconciles
			// and preserves the existing runtime cooldown across auth-file edits.
			m.mu.Lock()
			m.auths[first.ID] = next
			m.mu.Unlock()
			if got := value(); got != "" {
				t.Fatalf("unproven pool reset=%q", got)
			}
		})
	}
}
