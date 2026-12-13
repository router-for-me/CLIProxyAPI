package cliproxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestDevinBareModelNamesRouteToDevin(t *testing.T) {
	wireModels := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, wire, errRead := helps.ReadConnectFrame(req.Body)
		if errRead != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, body, errDecode := helps.FinalizeDevinPayload(wire, func(body []byte) []byte { return body })
		if errDecode != nil {
			t.Errorf("decode Devin upstream request: %v", errDecode)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wireModels <- ojson.ParseBytes(body).Get("model").String()
		textFrame := protowire.AppendString(protowire.AppendTag(nil, 3, protowire.BytesType), "hello from Devin")
		response := append(helps.WrapConnectEnvelope(textFrame), helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{}`))...)
		w.Header().Set("Content-Type", "application/connect+proto")
		_, _ = w.Write(response)
	}))
	t.Cleanup(upstream.Close)

	// Keep the published catalog small: everything but swe-2 is excluded.
	var excluded []string
	for _, model := range registry.GetDevinModels() {
		if model.ID != "swe-2" {
			excluded = append(excluded, "devin/"+model.ID)
		}
	}
	cfg := &config.Config{OAuthExcludedModels: map[string][]string{"devin": excluded}}
	cfg.Devin.BareModelNames = true
	auth := &coreauth.Auth{
		ID: t.Name(), Provider: "devin", Status: coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth", "api_key": "mock-token", "base_url": upstream.URL},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 0)
	auth, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service := &Service{cfg: cfg, coreManager: manager}
	if !service.refreshModelRegistrationForAuth(auth) {
		t.Fatal("failed to publish Devin catalog")
	}

	chat := openai.NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router := gin.New()
	router.GET("/v1/models", chat.OpenAIModels)
	router.POST("/v1/chat/completions", chat.ChatCompletions)

	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var listed []string
	for _, entry := range ojson.GetBytesNoCopy(list.Body.Bytes(), "data").Array() {
		listed = append(listed, entry.Get("id").String())
	}
	for _, want := range []string{"swe-2", "devin/swe-2", "swe-2-high"} {
		if !slices.Contains(listed, want) {
			t.Fatalf("listed models = %v, want %q", listed, want)
		}
	}
	for _, excludedID := range []string{"gpt-6-astra", "devin/gpt-6-astra"} {
		if slices.Contains(listed, excludedID) {
			t.Fatalf("excluded model %q has a route: %v", excludedID, listed)
		}
	}

	// An effort variant name, as Antigravity clients send it, runs that effort on Devin.
	for _, id := range []string{"swe-2(high)", "devin/swe-2(high)", "swe-2-high"} {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+id+`","messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "hello from Devin") {
			t.Fatalf("request to %q returned %d: %s", id, recorder.Code, recorder.Body)
		}
		select {
		case got := <-wireModels:
			if got != "swe-2-high" {
				t.Fatalf("request to %q reached Devin as %q, want swe-2-high", id, got)
			}
		default:
			t.Fatalf("request to %q did not reach Devin", id)
		}
	}
}

func TestDevinBareRoutesPublishOnlyResolvableEffortVariants(t *testing.T) {
	var models []*ModelInfo
	for _, model := range registry.GetDevinModels() {
		switch model.ID {
		case "gemini-4-neon", "claude-opus-5-5", "claude-opus-4-6":
			clone := *model
			clone.ID = "devin/" + model.ID
			models = append(models, &clone)
		}
	}
	routes := map[string]*ModelInfo{}
	for _, route := range devinBareRoutes(models) {
		routes[route.ID] = route
	}
	for _, want := range []string{"gemini-4-neon", "gemini-4-neon-high", "gemini-4-neon-xhigh", "claude-opus-5-5-high", "claude-opus-4-6"} {
		if routes[want] == nil {
			t.Errorf("missing route %q", want)
		}
	}
	if got := routes["gemini-4-neon-xhigh"]; got != nil && got.SourceModelID != "devin/gemini-4-neon-xhigh" {
		t.Errorf("gemini-4-neon-xhigh source = %q", got.SourceModelID)
	}
	// Devin runs claude-opus-4-6 with effort as claude-opus-4-6-thinking, so a -high name would lie.
	// "max" names distinct models elsewhere (gpt-5.1-codex-max), so it gets no variant.
	for _, unwanted := range []string{"claude-opus-4-6-high", "claude-opus-5-5-max"} {
		if routes[unwanted] != nil {
			t.Errorf("unexpected route %q", unwanted)
		}
	}
}
