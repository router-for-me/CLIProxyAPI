package auth

import (
	"crypto/sha256"
	"net/http"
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
