package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestIsAntigravityImageModel(t *testing.T) {
	t.Run("static and legacy image models", func(t *testing.T) {
		for _, model := range []string{
			"gemini-3.1-flash-image",
			"gemini-3-pro-image-preview",
			"gemini-nano-banana-3",
			"Gemini-Nano-Banana-3",
			"gemini-nano-banana-3(high)",
			"Gemini-Nano-Banana-3(HIGH)",
			"gemini-nano-banana-3-high",
			"antigravity/gemini-nano-banana-3",
			"antigravity/Gemini-Nano-Banana-3",
			"models/gemini-nano-banana-3",
			"Models/Gemini-Nano-Banana-3",
		} {
			if !IsAntigravityImageModel(model) {
				t.Errorf("IsAntigravityImageModel(%q) = false, want true", model)
			}
		}

		for _, model := range []string{
			"",
			"   ",
			"gemini-3-flash",
			"gemini-4-neon-xhigh",
			"claude-sonnet-4-6",
		} {
			if IsAntigravityImageModel(model) {
				t.Errorf("IsAntigravityImageModel(%q) = true, want false", model)
			}
		}
	})

	t.Run("dynamic antigravity image output capability", func(t *testing.T) {
		const (
			clientID = "test-ag-dynamic-image-model"
			modelID  = "gemini-future-banana-9"
		)
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(clientID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        modelID,
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text", "image"},
			},
		})
		t.Cleanup(func() { reg.UnregisterClient(clientID) })

		if !IsAntigravityImageModel(modelID) {
			t.Fatalf("IsAntigravityImageModel(%q) = false, want true from registered output modalities", modelID)
		}
		if AntigravityPayloadIsAgentOrder(ojson.NewDocString(`{"request":{"contents":[]}}`), modelID) {
			t.Fatalf("AntigravityPayloadIsAgentOrder(%q) = true, want false", modelID)
		}
	})

	t.Run("explicit non-image registry override vetoes static fallback", func(t *testing.T) {
		const clientID = "test-ag-nb3-text-only-override"
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(clientID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        "gemini-nano-banana-3",
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text"},
			},
		})
		t.Cleanup(func() { reg.UnregisterClient(clientID) })

		if IsAntigravityImageModel("gemini-nano-banana-3") {
			t.Fatal("IsAntigravityImageModel(gemini-nano-banana-3) = true, want false when registered antigravity entry declares text-only output")
		}
	})

	t.Run("explicit non-image registry override also vetoes legacy image-named model", func(t *testing.T) {
		const clientID = "test-ag-flash-image-text-only-override"
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(clientID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        "gemini-3.1-flash-image",
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text"},
			},
		})
		t.Cleanup(func() { reg.UnregisterClient(clientID) })

		if IsAntigravityImageModel("gemini-3.1-flash-image") {
			t.Fatal("IsAntigravityImageModel(gemini-3.1-flash-image) = true, want false when registered antigravity entry declares text-only output")
		}
	})

	t.Run("auth-scoped classification handles prefixed dynamic models, prefixed vetoes, and multi-account isolation", func(t *testing.T) {
		reg := registry.GetGlobalRegistry()
		authPrefixedImg := &cliproxyauth.Auth{ID: "test-ag-auth-prefixed-img", Provider: "antigravity", Prefix: "work"}
		authPrefixedVeto := &cliproxyauth.Auth{ID: "test-ag-auth-prefixed-veto", Provider: "antigravity", Prefix: "team"}
		authTextOnly := &cliproxyauth.Auth{ID: "test-ag-auth-text-only", Provider: "antigravity"}
		authImage := &cliproxyauth.Auth{ID: "test-ag-auth-image", Provider: "antigravity"}

		reg.RegisterClient(authPrefixedImg.ID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        "work/gemini-future-banana-9",
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text", "image"},
			},
		})
		reg.RegisterClient(authPrefixedVeto.ID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        "team/gemini-nano-banana-3",
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text"},
			},
		})
		reg.RegisterClient(authTextOnly.ID, "antigravity", []*registry.ModelInfo{
			{
				ID:                        "gemini-nano-banana-3",
				Type:                      "antigravity",
				SupportedOutputModalities: []string{"text"},
			},
		})
		reg.RegisterClient(authImage.ID, "antigravity", []*registry.ModelInfo{
			{
				ID:   "gemini-nano-banana-3",
				Type: "antigravity",
			},
		})
		t.Cleanup(func() {
			reg.UnregisterClient(authPrefixedImg.ID)
			reg.UnregisterClient(authPrefixedVeto.ID)
			reg.UnregisterClient(authTextOnly.ID)
			reg.UnregisterClient(authImage.ID)
		})

		if !IsAntigravityImageModelForAuth(authPrefixedImg, "gemini-future-banana-9") {
			t.Fatal("prefixed dynamic image model returned false for bare selection.ID")
		}
		if IsAntigravityImageModelForAuth(authPrefixedVeto, "gemini-nano-banana-3") {
			t.Fatal("prefixed text-only override failed to veto static fallback for bare selection.ID")
		}
		if IsAntigravityImageModelForAuth(authTextOnly, "gemini-nano-banana-3") {
			t.Fatal("text-only credential returned true")
		}
		if !IsAntigravityImageModelForAuth(authImage, "gemini-nano-banana-3") {
			t.Fatal("sibling credential with sparse gemini-nano-banana-3 was polluted by another credential's text-only override")
		}
	})
}

func TestAntigravityPayloadIsAgentOrder_NanoBanana3(t *testing.T) {
	noReqType := ojson.NewDocString(`{"request":{"contents":[]}}`)
	agentReqType := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[]}}`)

	if AntigravityPayloadIsAgentOrder(noReqType, "gemini-nano-banana-3") {
		t.Fatal("AntigravityPayloadIsAgentOrder(gemini-nano-banana-3, no requestType) = true, want false")
	}
	if AntigravityPayloadIsAgentOrder(agentReqType, "gemini-nano-banana-3") {
		t.Fatal("AntigravityPayloadIsAgentOrder(gemini-nano-banana-3, agent) = true, want false")
	}
	if !AntigravityPayloadIsAgentOrder(noReqType, "gemini-3-flash") {
		t.Fatal("AntigravityPayloadIsAgentOrder(gemini-3-flash, no requestType) = false, want true")
	}
}
