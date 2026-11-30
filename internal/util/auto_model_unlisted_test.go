package util_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestResolveAutoModelNeverReturnsUnlistedModel(t *testing.T) {
	global := registry.GetGlobalRegistry()
	const clientID = "auto-unlisted-client"
	const unlistedID = "auto-unlisted-newest"
	const listedID = "auto-listed-older"
	global.RegisterClient(clientID, "auto-unlisted-provider", []*registry.ModelInfo{
		{ID: listedID, Object: "model", Created: 4102444800},
		{ID: unlistedID, Object: "model", Created: 4102444800 + 1000, Unlisted: true},
	})
	t.Cleanup(func() { global.UnregisterClient(clientID) })

	got := util.ResolveAutoModel("auto")
	if got == unlistedID {
		t.Fatalf("ResolveAutoModel(auto) = %q, an unlisted model", got)
	}
	if got != listedID {
		t.Fatalf("ResolveAutoModel(auto) = %q, want %q", got, listedID)
	}
}
