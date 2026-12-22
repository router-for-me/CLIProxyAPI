package registry

import "testing"

func TestUnauthorizedPeerPreservesQuotaDiscovery(t *testing.T) {
	r := newTestModelRegistry()
	models := []*ModelInfo{{ID: "demo", Object: "model"}}
	r.RegisterClient("first", "codex", models)
	r.SetModelQuotaExceeded("first", "demo")
	check := func(want int) {
		t.Helper()
		for view, n := range map[string]int{
			"openai":   len(r.GetAvailableModels("openai")),
			"provider": len(r.GetAvailableModelsByProvider("codex")),
			"catalog":  len(r.GetAvailableModelCatalog()),
			"filtered": len(r.GetAvailableModelCatalogByProvider("codex")),
		} {
			if n != want {
				t.Errorf("%s listed %d models, want %d", view, n, want)
			}
		}
	}
	check(1)
	r.RegisterClient("second", "codex", models)
	r.SuspendClientModel("second", "demo", "unauthorized")
	check(1)
	r.SuspendClientModel("first", "demo", "unauthorized")
	check(0)
}
