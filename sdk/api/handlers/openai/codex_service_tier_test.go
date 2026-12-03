package openai

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestModelsDropsUltrafastWhenProMaxDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	m := auth.NewManager(nil, nil, nil)
	a := &auth.Auth{ID: "catalog-tier-test", Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"plan_type": "promax", "auth_kind": "oauth"}}
	if _, err := m.Register(auth.WithSkipPersist(context.Background()), a); err != nil {
		t.Fatal(err)
	}
	raw, _ := registry.GetCodexClientModelsSnapshot()
	slug := ojson.GetBytes(raw, `models.#(service_tiers.#(id=="ultrafast")).slug`).String()
	if slug == "" {
		t.Fatal("expected a catalog model advertising ultrafast")
	}
	r := registry.GetGlobalRegistry()
	r.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: slug}})
	t.Cleanup(func() { r.UnregisterClient(a.ID) })
	h := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, m))
	check := func(want bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/v1/models?client_version=0.169.0", nil)
		h.OpenAIModels(c)
		found := false
		ojson.GetBytes(w.Body.Bytes(), "models").ForEach(func(_, model ojson.Result) bool {
			if model.Get("slug").String() == slug {
				model.Get("service_tiers").ForEach(func(_, tier ojson.Result) bool { found = found || tier.Get("id").String() == "ultrafast"; return true })
			}
			return true
		})
		if found != want {
			t.Fatalf("ultrafast=%v want=%v body=%s", found, want, w.Body.String())
		}
	}
	check(true)
	a.Disabled = true
	a.Status = auth.StatusDisabled
	if _, err := m.Update(auth.WithSkipPersist(context.Background()), a); err != nil {
		t.Fatal(err)
	}
	check(false)
}
