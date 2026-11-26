// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: router-for-me/CLIProxyAPI

package handlers

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestGetRequestDetailsAutoConfigAware(t *testing.T) {
	const fallbackModel = "routing-registry-fallback"
	registry.GetGlobalRegistry().RegisterClient("routing-auto-test-client", "openai-compatibility", []*registry.ModelInfo{
		{ID: "auto", Created: 1},
		{ID: "stub-model", Created: 1},
		{ID: fallbackModel, Created: 2},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("routing-auto-test-client") })

	manager := coreauth.NewManager(nil, nil, nil)
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	withAlias := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{Name: "decision", Models: []config.OpenAICompatibilityModel{{Name: "auto/offline", Alias: "auto"}}},
		},
	}

	manager.SetConfig(withAlias)
	_, normalized, errMsg := handler.getRequestDetailsWithOptions("auto", false, false)
	if errMsg != nil {
		t.Fatalf("alias configured: unexpected error: %v", errMsg.Error)
	}
	if normalized != "auto" {
		t.Fatalf("alias configured: normalized = %q, want auto", normalized)
	}

	manager.SetConfig(&config.Config{})
	_, normalized, errMsg = handler.getRequestDetailsWithOptions("auto", false, false)
	if errMsg != nil {
		t.Fatalf("alias absent: unexpected error: %v", errMsg.Error)
	}
	if normalized != fallbackModel {
		t.Fatalf("alias absent: normalized = %q, want %q", normalized, fallbackModel)
	}

	_, normalized, errMsg = handler.getRequestDetailsWithOptions("stub-model", false, false)
	if errMsg != nil {
		t.Fatalf("stub-model: unexpected error: %v", errMsg.Error)
	}
	if normalized != "stub-model" {
		t.Fatalf("stub-model: normalized = %q, want stub-model", normalized)
	}

	manager.SetConfig(withAlias)
	_, normalized, errMsg = handler.getRequestDetailsWithOptions("stub-model", false, false)
	if errMsg != nil {
		t.Fatalf("stub-model with alias: unexpected error: %v", errMsg.Error)
	}
	if normalized != "stub-model" {
		t.Fatalf("stub-model with alias: normalized = %q, want stub-model", normalized)
	}
}
