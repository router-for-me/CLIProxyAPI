package auth

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestOpenCodePublishedPrefixesKeepNamespacesPartitioned(t *testing.T) {
	if !UsesPublishedCredentialModels("opencode") {
		t.Fatal("opencode must use published credential models")
	}
	prefixes := PublishedModelPrefixes("opencode")
	if len(prefixes) != 2 || prefixes[0] != "opencode/" || prefixes[1] != "opencode-go/" {
		t.Fatalf("prefixes = %v", prefixes)
	}
	if got := PublishedModelPrefixes("copilot"); len(got) != 1 || got[0] != "copilot/" {
		t.Fatalf("copilot prefixes = %v", got)
	}

	routes := []*registry.ModelInfo{
		{ID: "opencode/kimi-k2.5", SourceModelID: "opencode/kimi-k2.5"},
		{ID: "opencode-go/kimi-k2.5", SourceModelID: "opencode-go/kimi-k2.5"},
	}
	states := map[string]*ModelState{
		"opencode/kimi-k2.5":    {Status: StatusActive},
		"opencode-go/kimi-k2.5": {Status: StatusError},
	}
	sourceFields := func(info *registry.ModelInfo) (string, string) {
		return info.SourceModelID, info.MetadataModelID
	}
	for _, qualified := range []string{"opencode/kimi-k2.5", "opencode-go/kimi-k2.5"} {
		if got := PublishedFeedbackModel("opencode", qualified, states, routes, sourceFields); got != qualified {
			t.Fatalf("PublishedFeedbackModel(%q) = %q", qualified, got)
		}
	}
	if got := PublishedFeedbackModel("opencode", "kimi-k2.5", states, routes, sourceFields); got != "kimi-k2.5" {
		t.Fatalf("ambiguous bare feedback mapped to %q", got)
	}

	singleNamespaceRoutes := []*registry.ModelInfo{
		{ID: "opencode/kimi-k2.5", SourceModelID: "opencode/kimi-k2.5"},
	}
	singleNamespaceStates := map[string]*ModelState{
		"opencode/kimi-k2.5": {Status: StatusActive},
	}
	if got := PublishedFeedbackModel("opencode", "kimi-k2.5", singleNamespaceStates, singleNamespaceRoutes, sourceFields); got != "kimi-k2.5" {
		t.Fatalf("single-namespace bare feedback mapped to %q", got)
	}
	if got := PublishedFeedbackModel("opencode", "kimi-k2.5", singleNamespaceStates, singleNamespaceRoutes, func(*registry.ModelInfo) (string, string) {
		return "", "opencode/kimi-k2.5"
	}); got != "kimi-k2.5" {
		t.Fatalf("bare metadata feedback mapped to %q", got)
	}

	for _, qualified := range []string{"opencode/kimi-k2.5", "opencode-go/kimi-k2.5"} {
		keys := ResolveCredentialModelKeys("opencode", qualified, "", map[string]*ModelState{
			"kimi-k2.5": {Status: StatusError, Unavailable: true},
			qualified:   {Status: StatusActive},
		}, identityModelState)
		if keys.Current != qualified || keys.Legacy != "" || keys.Canonical != qualified {
			t.Fatalf("ResolveCredentialModelKeys(%q) = %+v", qualified, keys)
		}
	}
}

func TestMergeCredentialModelFeedbackKeepsOpenCodeNamespacesSeparated(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	shared := &Auth{Provider: "opencode", ModelStates: map[string]*ModelState{
		"opencode/kimi-k2.5":    {Status: StatusActive, UpdatedAt: now, LastObservedAt: now},
		"opencode-go/kimi-k2.5": {Status: StatusActive, UpdatedAt: now, LastObservedAt: now},
	}}
	local := &Auth{Provider: "opencode", ModelStates: map[string]*ModelState{
		"kimi-k2.5": {Status: StatusError, Unavailable: true, NextRetryAfter: now.Add(time.Hour), LastError: &Error{HTTPStatus: 429}, UpdatedAt: now.Add(time.Second)},
	}}
	if MergeCredentialModelFeedback(shared, local, now.Add(time.Second), false, false) {
		t.Fatal("bare legacy key must not merge into OpenCode namespaces")
	}
	if len(shared.ModelStates) != 2 {
		t.Fatalf("state keys = %v", shared.ModelStates)
	}
	if !shared.ModelStates["opencode/kimi-k2.5"].Unavailable == false || shared.ModelStates["opencode-go/kimi-k2.5"].Unavailable {
		t.Fatal("qualified namespace states were modified")
	}
}

func TestPublishedMigrationMapsDoNotCreateBareOpenCodeAliases(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	auth := &Auth{Provider: "opencode"}
	models := []*registry.ModelInfo{
		{ID: "opencode/kimi-k2.5", SourceModelID: "opencode/kimi-k2.5"},
		{ID: "opencode-go/kimi-k2.5", SourceModelID: "opencode-go/kimi-k2.5"},
	}
	authoritative, routes := manager.buildPublishedModelMigrationMaps(auth, models)
	if authoritative["opencode/kimi-k2.5"] == "" || authoritative["opencode-go/kimi-k2.5"] == "" {
		t.Fatalf("authoritative targets = %v", authoritative)
	}
	if _, exists := routes["kimi-k2.5"]; exists {
		t.Fatalf("bare opencode alias was created: %v", routes)
	}
	if len(routes) != 0 {
		t.Fatalf("qualified routes should not create legacy migration aliases: %v", routes)
	}
}
