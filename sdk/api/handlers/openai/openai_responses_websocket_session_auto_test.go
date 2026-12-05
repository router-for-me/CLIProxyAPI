// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: router-for-me/CLIProxyAPI

package openai

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestResponsesWebsocketResolvedModelNameConfigAware(t *testing.T) {
	const fallbackModel = "ws-registry-fallback"
	registry.GetGlobalRegistry().RegisterClient("ws-auto-resolver-test-client", "openai-compatibility", []*registry.ModelInfo{
		{ID: fallbackModel, Created: 2},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("ws-auto-resolver-test-client") })

	manager := coreauth.NewManager(nil, nil, nil)
	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	withAlias := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{Name: "decision", Models: []config.OpenAICompatibilityModel{{Name: "auto/offline", Alias: "auto"}}},
		},
	}

	manager.SetConfig(withAlias)
	if got := h.responsesWebsocketResolvedModelName("auto"); got != "auto" {
		t.Fatalf("alias configured: resolved = %q, want auto", got)
	}

	manager.SetConfig(&config.Config{})
	if got := h.responsesWebsocketResolvedModelName("auto"); got != fallbackModel {
		t.Fatalf("alias absent: resolved = %q, want %q", got, fallbackModel)
	}

	manager.SetConfig(withAlias)
	if got := h.responsesWebsocketResolvedModelName("stub-model"); got != "stub-model" {
		t.Fatalf("stub-model: resolved = %q, want stub-model", got)
	}
}
