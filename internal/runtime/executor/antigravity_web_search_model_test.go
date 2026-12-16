package executor

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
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
	payload := []byte(`{"model":"gemini-4-neon","max_tokens":64,"messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":5}]}`)
	req := cliproxyexecutor.Request{Model: "gemini-4-neon", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude}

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
	if got := doc.Get("model").String(); got != "gemini-3.5-flash-lite" {
		t.Fatalf("translated model = %q, want gemini-3.5-flash-lite", got)
	}

	// A credential whose own catalog has no web-search model is rejected
	// instead of naming a model from the provider-wide union.
	noSearch := newIssue7881TestAuth("ag-websearch-prepare-no-search")
	if _, errNoSearch := exec.prepareAntigravityRequest(context.Background(), noSearch, req, opts, "gemini-4-neon", false, false); errNoSearch == nil {
		t.Fatalf("credential without a web-search model should be rejected")
	}
}
