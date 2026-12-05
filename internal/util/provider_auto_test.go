// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: router-for-me/CLIProxyAPI

package util_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type autoConfigProvider struct {
	cfg *config.Config
}

func (p autoConfigProvider) ConfigSnapshot() *config.Config { return p.cfg }

func autoCompatConfig(alias string, disabled bool) *config.Config {
	return &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{
			{
				Name:     "decision",
				Disabled: disabled,
				Models: []config.OpenAICompatibilityModel{
					{Name: "auto/offline", Alias: alias},
				},
			},
		},
	}
}

func TestResolveAutoModelWithConfig(t *testing.T) {
	if got := util.ResolveAutoModelWithConfig("stub-model", nil); got != "stub-model" {
		t.Fatalf("non-auto model changed: %q", got)
	}

	if got := util.ResolveAutoModelWithConfig("auto", autoConfigProvider{cfg: autoCompatConfig("auto", false)}); got != "auto" {
		t.Fatalf("guarded auto = %q, want auto", got)
	}

	const fallbackModel = "registry-fallback-model"
	registry.GetGlobalRegistry().RegisterClient("auto-resolver-test-client", "openai-compatibility", []*registry.ModelInfo{{ID: fallbackModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("auto-resolver-test-client") })

	if got := util.ResolveAutoModelWithConfig("auto", autoConfigProvider{cfg: autoCompatConfig("stub-model", false)}); got != fallbackModel {
		t.Fatalf("alias-absent auto = %q, want %q", got, fallbackModel)
	}
	if got := util.ResolveAutoModelWithConfig("auto", nil); got != fallbackModel {
		t.Fatalf("nil-provider auto = %q, want %q", got, fallbackModel)
	}
	if got := util.ResolveAutoModelWithConfig("auto", autoConfigProvider{cfg: autoCompatConfig("auto", true)}); got != fallbackModel {
		t.Fatalf("disabled-alias auto = %q, want %q", got, fallbackModel)
	}
}
