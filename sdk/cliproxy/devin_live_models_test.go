package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"google.golang.org/protobuf/encoding/protowire"
)

// devinModelConfigsTestBody encodes a GetCliModelConfigs response listing
// one config per (uid, label).
func devinModelConfigsTestBody(configs ...[2]string) []byte {
	var body []byte
	for _, c := range configs {
		var sub []byte
		sub = protowire.AppendString(protowire.AppendTag(sub, 1, protowire.BytesType), c[1])
		sub = protowire.AppendVarint(protowire.AppendTag(sub, 10, protowire.VarintType), 2)
		sub = protowire.AppendVarint(protowire.AppendTag(sub, 18, protowire.VarintType), 1050000)
		sub = protowire.AppendString(protowire.AppendTag(sub, 22, protowire.BytesType), c[0])
		body = protowire.AppendBytes(protowire.AppendTag(body, 1, protowire.BytesType), sub)
	}
	return body
}

func TestDevinRegistersModelsListedUpstream(t *testing.T) {
	var calls atomic.Int32
	var gotAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != helps.DevinCliModelConfigsPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// The first fetch fails; the retry timer must recover on its own.
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(devinModelConfigsTestBody(
			[2]string{"gpt-live-test-astra-low", "GPT-Live-Test Astra Low"},
			[2]string{"gpt-live-test-astra-high", "GPT-Live-Test Astra High"},
			[2]string{"swe-2", "SWE-2"},
		))
	}))
	defer upstream.Close()
	previousRetry := devinLiveModelsRetryAfter
	devinLiveModelsRetryAfter = 20 * time.Millisecond
	t.Cleanup(func() { devinLiveModelsRetryAfter = previousRetry })

	auth := &coreauth.Auth{
		ID: "devin-live-models-test", Provider: "devin", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "key-1", "base_url": upstream.URL},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	modelRegistry := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(auth.ID)
		devinLiveModels.Lock()
		if entry := devinLiveModels.byAuth[auth.ID]; entry != nil && entry.timer != nil {
			entry.timer.Stop()
		}
		delete(devinLiveModels.byAuth, auth.ID)
		devinLiveModels.Unlock()
	})

	listed := func() map[string]*ModelInfo {
		out := make(map[string]*ModelInfo)
		for _, model := range modelRegistry.GetModelsForClient(auth.ID) {
			out[model.ID] = model
		}
		return out
	}

	service.registerModelsForAuth(context.Background(), auth)
	// Until the first fetch succeeds the auth serves the static catalog.
	if _, ok := listed()["devin/gpt-6-astra"]; !ok {
		t.Fatal("static catalog was not registered before the first fetch")
	}

	// The retry's result re-registers the auth with the upstream list.
	var models map[string]*ModelInfo
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		models = listed()
		if _, ok := models["devin/gpt-live-test-astra"]; ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	live, ok := models["devin/gpt-live-test-astra"]
	if !ok {
		t.Fatal("upstream-only model was not registered")
	}
	if got, _ := gotAuth.Load().(string); got != "Basic key-1-key-1" {
		t.Fatalf("Authorization = %q", got)
	}
	if live.Thinking == nil || len(live.Thinking.Levels) != 2 || live.Thinking.Levels[0] != "low" || live.Thinking.Levels[1] != "high" {
		t.Fatalf("thinking levels = %+v, want [low high]", live.Thinking)
	}
	if _, ok := models["devin/swe-2"]; !ok {
		t.Fatal("model listed upstream and in the static catalog was dropped")
	}
	if _, ok := models["devin/gpt-6-astra"]; ok {
		t.Fatal("static model the account does not list is still registered")
	}
	if _, ok := models["devin/swe-1-6-slow"]; !ok {
		t.Fatal("built-in model was dropped")
	}

	// Requests for the new model reach Devin with a per-effort wire UID.
	if uid := helps.ResolveDevinChatModelUID("devin/gpt-live-test-astra", "high", 0); uid != "gpt-live-test-astra-high" {
		t.Fatalf("wire UID = %q, want gpt-live-test-astra-high", uid)
	}
}
