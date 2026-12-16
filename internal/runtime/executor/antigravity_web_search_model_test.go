package executor

import (
	"context"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityPrepareRequestUsesWebSearchExecutionModel(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("ag-websearch-prepare", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon"},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	reg.RegisterClient("ag-websearch-prepare-no-search", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient("ag-websearch-prepare")
		reg.UnregisterClient("ag-websearch-prepare-no-search")
	})

	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := newIssue7881TestAuth("ag-websearch-prepare")
	// A translated web_search envelope names the requested model; the executor
	// resolves it against the selected credential's catalog.
	payload := []byte(`{"model":"gemini-4-neon","requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"search"}]}]}}`)
	req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}

	prepared, errPrepare := exec.prepareAntigravityRequest(context.Background(), auth, req, opts, "gemini-4-neon", false, false)
	if errPrepare != nil {
		t.Fatalf("prepareAntigravityRequest error: %v", errPrepare)
	}
	if prepared.model.ID != "gemini-3.5-flash-lite" {
		t.Fatalf("prepared model = %q, want the account web-search model", prepared.model.ID)
	}
	doc := ojson.NewDoc(prepared.translated)
	if got := doc.Get("requestType").String(); got != "web_search" {
		t.Fatalf("requestType = %q, want web_search", got)
	}

	// A credential whose own catalog has no web-search model is rejected
	// instead of naming a model from the provider-wide union.
	noSearch := newIssue7881TestAuth("ag-websearch-prepare-no-search")
	if _, errNoSearch := exec.prepareAntigravityRequest(context.Background(), noSearch, req, opts, "gemini-4-neon", false, false); errNoSearch == nil {
		t.Fatalf("credential without a web-search model should be rejected")
	}
}

func TestAntigravityPrepareRequestCountTokensUsesWebSearchExecutionModel(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("ag-websearch-count", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon"},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { reg.UnregisterClient("ag-websearch-count") })

	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := newIssue7881TestAuth("ag-websearch-count")
	payload := []byte(`{"model":"gemini-4-neon","requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"search"}]}]}}`)
	req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}

	prepared, errPrepare := exec.prepareAntigravityRequest(context.Background(), auth, req, opts, "gemini-4-neon", false, true)
	if errPrepare != nil {
		t.Fatalf("prepareAntigravityRequest(countTokens) error: %v", errPrepare)
	}
	if prepared.model.ID != "gemini-3.5-flash-lite" {
		t.Fatalf("prepared model = %q, want the account web-search model", prepared.model.ID)
	}
	doc := ojson.NewDoc(prepared.translated)
	if got := doc.Get("requestType").String(); got != "web_search" {
		t.Fatalf("requestType = %q, want web_search", got)
	}
}

func TestAntigravityPrepareRequestResolvesSameModelSearchAgainstCredentialCatalog(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	// Account A serves gemini-4-neon without web search and only advertises
	// gemini-3.5-flash-lite for search; account B advertises gemini-4-neon
	// itself for search. The provider-wide lookup names gemini-4-neon, which
	// equals A's selected model, so A's own catalog must still decide.
	reg.RegisterClient("ag-websearch-acct-a", "antigravity", []*registry.ModelInfo{
		{ID: "slot-a/gemini-4-neon", MetadataModelID: "gemini-4-neon"},
		{ID: "slot-a/gemini-3.5-flash-lite", MetadataModelID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	reg.RegisterClient("ag-websearch-acct-b", "antigravity", []*registry.ModelInfo{
		{ID: "slot-b/gemini-4-neon", MetadataModelID: "gemini-4-neon", SupportsWebSearch: true},
	})
	t.Cleanup(func() {
		reg.UnregisterClient("ag-websearch-acct-a")
		reg.UnregisterClient("ag-websearch-acct-b")
	})

	if got := registry.AntigravityWebSearchExecutionModel("gemini-4-neon"); got != "gemini-4-neon" {
		t.Fatalf("provider-wide execution model = %q, want gemini-4-neon from account B", got)
	}
	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := newIssue7881TestAuth("ag-websearch-acct-a")
	payload := []byte(`{"model":"gemini-4-neon","requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"search"}]}]}}`)
	req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}

	prepared, errPrepare := exec.prepareAntigravityRequest(context.Background(), auth, req, opts, "gemini-4-neon", false, false)
	if errPrepare != nil {
		t.Fatalf("prepareAntigravityRequest error: %v", errPrepare)
	}
	if prepared.model.ID != "gemini-3.5-flash-lite" {
		t.Fatalf("prepared model = %q, want account A's search model", prepared.model.ID)
	}
}

func TestAntigravityWebSearchExecutionModelKeepsSearchCapableSelection(t *testing.T) {
	client := newFakeAntigravityKVClient()
	useFakeAntigravityKVClient(t, client, true, nil)
	auth := newIssue7865TestAuth("ag-websearch-variant")
	setReviewThinkingGroupSnapshot(t, client, auth, strings.Repeat("c", 64), map[string]bool{reviewLow: false})
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{
		{ID: reviewHigh, SupportsWebSearch: true},
		{ID: reviewLow},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	// Requesting the high variant with a low thinking level selects reviewLow,
	// which is not search-capable; resolution stays inside search-capable entries.
	selected, okSelected := antigravityWebSearchExecutionModelForCredential(context.Background(), &config.Config{}, auth, reviewHigh, thinking.LevelLow)
	if !okSelected {
		t.Fatal("expected a search-capable selection")
	}
	if selected.ID != "gemini-3.5-flash-lite" {
		t.Fatalf("selected = %q, want gemini-3.5-flash-lite", selected.ID)
	}

	// Without another search-capable entry the request is rejected instead of
	// naming the non-search-capable variant.
	reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{
		{ID: reviewHigh, SupportsWebSearch: true},
		{ID: reviewLow},
	})
	if selected, ok := antigravityWebSearchExecutionModelForCredential(context.Background(), &config.Config{}, auth, reviewHigh, thinking.LevelLow); ok {
		t.Fatalf("selected %q, want rejection when the thinking variant is not search-capable", selected.ID)
	}
}

func TestAntigravityWebSearchSelectionSupportsSynthesizedFamilyVariant(t *testing.T) {
	veto := false
	models := []*registry.ModelInfo{{ID: "gemini-4-neon", SupportsWebSearch: true}}
	// A bare family route restored from persisted hints resolves to a variant
	// that is not a separately published registry record.
	if !antigravityWebSearchSelectionSupportsSearch(models, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-neon-high", WebSearch: true}) {
		t.Fatal("expected search-capable synthesized variant to be accepted")
	}
	if antigravityWebSearchSelectionSupportsSearch(models, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-neon-low"}) {
		t.Fatal("expected non-search synthesized variant to be rejected")
	}
	// A published record for the selected variant still decides, including an explicit veto.
	vetoModels := []*registry.ModelInfo{
		{ID: "gemini-4-neon-high", SupportsWebSearch: true, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &veto}},
	}
	if antigravityWebSearchSelectionSupportsSearch(vetoModels, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-neon-high", WebSearch: true}) {
		t.Fatal("expected explicitly vetoed variant to be rejected")
	}
}

func TestAntigravityWebSearchExecutionModelSkipsExplicitlyVetoedCredentialEntry(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	veto := false
	reg.RegisterClient("ag-websearch-veto", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon", SupportsWebSearch: true, NativeCapabilities: &registry.NativeCapabilities{WebSearch: &veto}},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
	})
	t.Cleanup(func() { reg.UnregisterClient("ag-websearch-veto") })
	auth := newIssue7881TestAuth("ag-websearch-veto")
	selected, okSelected := antigravityWebSearchExecutionModelForCredential(context.Background(), &config.Config{}, auth, "gemini-4-neon", "")
	if !okSelected || selected.ID != "gemini-3.5-flash-lite" {
		t.Fatalf("selected = %+v ok=%v, want gemini-3.5-flash-lite", selected, okSelected)
	}
}

func TestAntigravityWebSearchSelectionHonorsExplicitNegativeCapability(t *testing.T) {
	models := []*registry.ModelInfo{{ID: "gemini-4-neon-high", SupportsWebSearch: true}}
	// The credential catalog explicitly disabled search for the selected model
	// even though a published registry record still advertises support.
	if antigravityWebSearchSelectionSupportsSearch(models, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-neon-high", WebSearch: false, WebSearchExplicit: true}) {
		t.Fatal("expected explicit negative capability to override the registry match")
	}
}

func TestAntigravityPrepareRequestWebSearchTriesNextCooledDownCandidate(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient("ag-websearch-cooldown", "antigravity", []*registry.ModelInfo{
		{ID: "gemini-4-neon"},
		{ID: "gemini-3.5-flash-lite", SupportsWebSearch: true},
		{ID: "gemini-3.5-flash", SupportsWebSearch: true},
	})
	t.Cleanup(func() { reg.UnregisterClient("ag-websearch-cooldown") })

	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := newIssue7881TestAuth("ag-websearch-cooldown")
	if errMark := markAntigravityShortCooldownRequired(context.Background(), auth, "gemini-3.5-flash-lite", time.Now(), 2*time.Minute); errMark != nil {
		t.Fatalf("markAntigravityShortCooldownRequired error: %v", errMark)
	}
	payload := []byte(`{"model":"gemini-3.5-flash-lite","requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"search"}]}]}}`)
	req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}

	prepared, errPrepare := exec.prepareAntigravityRequest(context.Background(), auth, req, opts, "gemini-4-neon", false, false)
	if errPrepare != nil {
		t.Fatalf("prepareAntigravityRequest error: %v", errPrepare)
	}
	if prepared.model.ID != "gemini-3.5-flash" {
		t.Fatalf("prepared model = %q, want the next healthy search-capable model", prepared.model.ID)
	}
}
