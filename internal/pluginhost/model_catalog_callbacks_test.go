package pluginhost

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostModelCatalogInjectedSource(t *testing.T) {
	host := New()
	const id = "injected-only-catalog"
	const globalID = "global-only-catalog"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(globalID, "claude", []*registry.ModelInfo{{ID: globalID}})
	t.Cleanup(func() { reg.UnregisterClient(globalID) })
	entries := []registry.AvailableModelCatalogEntry{
		{Info: &registry.ModelInfo{ID: "z-other"}, Providers: []string{"codex"}},
		{Info: &registry.ModelInfo{ID: id, Thinking: &registry.ThinkingSupport{Levels: []string{"high"}}}, Providers: []string{"claude", "codex"}},
	}
	host.SetModelCatalogSource(func(ctx context.Context, provider string) ([]registry.AvailableModelCatalogEntry, error) {
		if provider != "" && provider != "claude" {
			t.Fatalf("unexpected provider %q", provider)
		}
		return entries, nil
	})
	query := func(h *Host, raw string) []pluginapi.HostModelCatalogEntry {
		t.Helper()
		reply, err := h.callFromPlugin(t.Context(), pluginabi.MethodHostModelCatalog, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		out, errDecode := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](reply)
		if errDecode != nil {
			t.Fatal(errDecode)
		}
		return out.Models
	}
	all := query(host, "{}")
	if len(all) != 2 || all[0].ID != id || all[1].ID != "z-other" || entries[0].Info.ID != "z-other" {
		t.Fatalf("unexpected catalog or source mutation: %+v", all)
	}
	if other := query(New(), `{"model":"global-only-catalog"}`); len(other) != 1 {
		t.Fatal("catalog override affected another host")
	}
	key, ok := wire.Lookup(wire.Host, pluginabi.MethodHostModelCatalog)
	if !ok {
		t.Fatal("missing binary catalog callback")
	}
	req, err := encodeV2(key, wire.Request, pluginapi.HostModelCatalogRequest{Provider: " Claude "})
	if err != nil {
		t.Fatal(err)
	}
	reply, errReply := host.fromV2(t.Context(), req)
	if errReply != nil {
		t.Fatal(errReply)
	}
	var out pluginapi.HostModelCatalogResponse
	if errDecode := decodeV2(reply, &out); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(out.Models) != 1 || out.Models[0].ID != id || !reflect.DeepEqual(out.Models[0].Providers, []string{"claude"}) || !reflect.DeepEqual(out.Models[0].Thinking.Levels, []string{"high"}) {
		t.Fatalf("unexpected binary catalog: %+v", out)
	}
	if got := query(host, `{"model":"global-only-catalog"}`); got == nil || len(got) != 0 {
		t.Fatalf("empty local result fell back to global catalog: %+v", got)
	}
	sourceErr := errors.New("catalog not ready")
	host.SetModelCatalogSource(func(context.Context, string) ([]registry.AvailableModelCatalogEntry, error) {
		return nil, sourceErr
	})
	if _, errSource := host.handleHostModelCatalog(t.Context(), pluginapi.HostModelCatalogRequest{}); !errors.Is(errSource, sourceErr) {
		t.Fatalf("source error = %v", errSource)
	}
	host.SetModelCatalogSource(nil)
	if got := query(host, `{"model":"global-only-catalog"}`); len(got) != 1 {
		t.Fatal("nil source did not restore the default registry")
	}
}

func TestHostModelCatalogReturnsPublishedModelsWithMetadata(t *testing.T) {
	reg := registry.GetGlobalRegistry()

	const (
		claudeClientID   = "issue9213-client-claude"
		openaiClientID   = "issue9213-client-openai"
		disabledClientID = "issue9213-client-disabled"
		quotaClientID    = "issue9213-client-quota"
		secretHeaderVal  = "issue9213-top-secret-header-token"
	)

	reg.RegisterClient(claudeClientID, "claude", []*registry.ModelInfo{
		{
			ID:                         "issue9213-claude-pro",
			Created:                    1735689600,
			OwnedBy:                    "anthropic",
			Type:                       "claude",
			DisplayName:                "Claude Pro Catalog",
			Name:                       "models/claude-pro",
			Version:                    "2026-01",
			Description:                "Flagship Claude model",
			InputTokenLimit:            200000,
			OutputTokenLimit:           64000,
			SupportedGenerationMethods: []string{"messages"},
			ContextLength:              200000,
			MaxContextLength:           250000,
			MaxCompletionTokens:        64000,
			SupportedParameters:        []string{"temperature", "thinking"},
			SupportedInputModalities:   []string{"TEXT", "IMAGE"},
			SupportedOutputModalities:  []string{"TEXT"},
			SupportsWebSearch:          true,
			SupportsDecisions:          true,
			UserDefined:                true,
			Thinking: &registry.ThinkingSupport{
				Min:            1024,
				Max:            32768,
				ZeroAllowed:    true,
				DynamicAllowed: true,
				DisableType:    "between_tools",
				Levels:         []string{"low", "high"},
				Modes:          []string{"ultra", "persistent"},
			},
			Config: &registry.ModelConfig{
				OverrideHeader: map[string]string{"authorization": secretHeaderVal},
			},
		},
		{
			ID:          "issue9213-shared-model",
			Object:      "model",
			OwnedBy:     "multi",
			DisplayName: "Shared Model",
		},
	})
	reg.RegisterClient(openaiClientID, "openai", []*registry.ModelInfo{
		{
			ID:          "issue9213-shared-model",
			Object:      "model",
			OwnedBy:     "multi",
			DisplayName: "Shared Model",
		},
	})
	reg.RegisterClient(disabledClientID, "openai", []*registry.ModelInfo{
		{
			ID:          "issue9213-disabled-only",
			DisplayName: "Disabled Only Model",
		},
	})
	reg.SuspendClientModel(disabledClientID, "issue9213-disabled-only", "disabled")

	reg.RegisterClient(quotaClientID, "codex", []*registry.ModelInfo{
		{
			ID:          "issue9213-quota-cooled",
			DisplayName: "Quota Cooled Model",
		},
	})
	reg.SetModelQuotaExceeded(quotaClientID, "issue9213-quota-cooled")

	t.Cleanup(func() {
		reg.UnregisterClient(claudeClientID)
		reg.UnregisterClient(openaiClientID)
		reg.UnregisterClient(disabledClientID)
		reg.UnregisterClient(quotaClientID)
	})

	host := New()
	rawResp, errCall := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, nil)
	if errCall != nil {
		t.Fatalf("callFromPlugin(host.model.catalog, nil) error = %v", errCall)
	}
	if strings.Contains(string(rawResp), secretHeaderVal) {
		t.Fatalf("host.model.catalog leaked internal override_header secret: %s", string(rawResp))
	}

	resp, errDecode := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawResp)
	if errDecode != nil {
		t.Fatalf("decode host.model.catalog response: %v", errDecode)
	}

	byID := make(map[string]pluginapi.HostModelCatalogEntry, len(resp.Models))
	for _, entry := range resp.Models {
		byID[entry.ID] = entry
	}

	gotClaude, okClaude := byID["issue9213-claude-pro"]
	if !okClaude {
		t.Fatalf("missing issue9213-claude-pro in catalog: %+v", resp.Models)
	}
	if gotClaude.Object != "model" ||
		gotClaude.Created != 1735689600 ||
		gotClaude.OwnedBy != "anthropic" ||
		gotClaude.Type != "claude" ||
		gotClaude.DisplayName != "Claude Pro Catalog" ||
		gotClaude.Name != "models/claude-pro" ||
		gotClaude.Version != "2026-01" ||
		gotClaude.Description != "Flagship Claude model" ||
		gotClaude.InputTokenLimit != 200000 ||
		gotClaude.OutputTokenLimit != 64000 ||
		!reflect.DeepEqual(gotClaude.SupportedGenerationMethods, []string{"messages"}) ||
		gotClaude.ContextLength != 200000 ||
		gotClaude.MaxContextLength != 250000 ||
		gotClaude.MaxCompletionTokens != 64000 ||
		!reflect.DeepEqual(gotClaude.SupportedParameters, []string{"temperature", "thinking"}) ||
		!reflect.DeepEqual(gotClaude.SupportedInputModalities, []string{"TEXT", "IMAGE"}) ||
		!reflect.DeepEqual(gotClaude.SupportedOutputModalities, []string{"TEXT"}) ||
		!gotClaude.SupportsWebSearch ||
		!gotClaude.SupportsDecisions ||
		!gotClaude.UserDefined {
		t.Fatalf("unexpected issue9213-claude-pro metadata: %+v", gotClaude)
	}
	if gotClaude.Thinking == nil ||
		gotClaude.Thinking.Min != 1024 ||
		gotClaude.Thinking.Max != 32768 ||
		!gotClaude.Thinking.ZeroAllowed ||
		!gotClaude.Thinking.DynamicAllowed ||
		gotClaude.Thinking.DisableType != "between_tools" ||
		!reflect.DeepEqual(gotClaude.Thinking.Levels, []string{"low", "high"}) ||
		!reflect.DeepEqual(gotClaude.Thinking.Modes, []string{"ultra", "persistent"}) {
		t.Fatalf("unexpected thinking metadata: %+v", gotClaude.Thinking)
	}
	if !reflect.DeepEqual(gotClaude.Providers, []string{"claude"}) {
		t.Fatalf("issue9213-claude-pro providers = %v, want [claude]", gotClaude.Providers)
	}

	gotShared, okShared := byID["issue9213-shared-model"]
	if !okShared {
		t.Fatalf("missing issue9213-shared-model in catalog")
	}
	if !reflect.DeepEqual(gotShared.Providers, []string{"claude", "openai"}) {
		t.Fatalf("issue9213-shared-model providers = %v, want [claude openai]", gotShared.Providers)
	}

	if _, okDisabled := byID["issue9213-disabled-only"]; okDisabled {
		t.Fatalf("disabled model issue9213-disabled-only should not appear in catalog")
	}
	if gotQuota, okQuota := byID["issue9213-quota-cooled"]; !okQuota || gotQuota.DisplayName != "Quota Cooled Model" {
		t.Fatalf("quota-cooled model should remain listed, got %+v (present=%v)", gotQuota, okQuota)
	}

	// Verify suspending one provider removes it from the shared model's providers while keeping the model listed.
	reg.SuspendClientModel(openaiClientID, "issue9213-shared-model", "disabled")
	rawAfterSuspend, errAfterSuspend := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"model":"issue9213-shared-model"}`))
	if errAfterSuspend != nil {
		t.Fatalf("callFromPlugin after provider suspend error = %v", errAfterSuspend)
	}
	respAfterSuspend, errDecodeAfter := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawAfterSuspend)
	if errDecodeAfter != nil {
		t.Fatalf("decode response after provider suspend: %v", errDecodeAfter)
	}
	if len(respAfterSuspend.Models) != 1 || !reflect.DeepEqual(respAfterSuspend.Models[0].Providers, []string{"claude"}) {
		t.Fatalf("shared model after openai suspend = %+v, want providers [claude]", respAfterSuspend.Models)
	}
}

func TestHostModelCatalogFilterByModelAndProvider(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const (
		claudeClientID = "issue9213-filter-claude"
		openaiClientID = "issue9213-filter-openai"
	)
	reg.RegisterClient(claudeClientID, "claude", []*registry.ModelInfo{
		{ID: "issue9213-filter-a", DisplayName: "Filter A"},
		{ID: "issue9213-filter-shared", DisplayName: "Shared Claude Display"},
	})
	reg.RegisterClient(openaiClientID, "openai", []*registry.ModelInfo{
		{ID: "issue9213-filter-b", DisplayName: "Filter B"},
		{ID: "issue9213-filter-shared", DisplayName: "Shared OpenAI Display"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(claudeClientID)
		reg.UnregisterClient(openaiClientID)
	})

	host := New()

	rawByModel, errModel := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"model":" issue9213-filter-a "}`))
	if errModel != nil {
		t.Fatalf("callFromPlugin(model filter) error = %v", errModel)
	}
	respByModel, errDecodeModel := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawByModel)
	if errDecodeModel != nil {
		t.Fatalf("decode model filter response: %v", errDecodeModel)
	}
	if len(respByModel.Models) != 1 || respByModel.Models[0].ID != "issue9213-filter-a" || respByModel.Models[0].DisplayName != "Filter A" {
		t.Fatalf("model filter models = %+v, want single issue9213-filter-a", respByModel.Models)
	}

	rawByProvider, errProvider := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"provider":" OpenAI "}`))
	if errProvider != nil {
		t.Fatalf("callFromPlugin(provider filter) error = %v", errProvider)
	}
	respByProvider, errDecodeProvider := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawByProvider)
	if errDecodeProvider != nil {
		t.Fatalf("decode provider filter response: %v", errDecodeProvider)
	}
	foundB := false
	for _, entry := range respByProvider.Models {
		if entry.ID == "issue9213-filter-a" {
			t.Fatalf("claude-only model leaked into openai provider filter: %+v", entry)
		}
		if entry.ID == "issue9213-filter-b" {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("expected issue9213-filter-b in openai provider filter, got %+v", respByProvider.Models)
	}

	// Verify combined model + provider filter returns provider-scoped entry.
	combinedReq, errMarshalCombined := json.Marshal(pluginapi.HostModelCatalogRequest{
		Model:    "issue9213-filter-shared",
		Provider: "openai",
	})
	if errMarshalCombined != nil {
		t.Fatalf("marshal combined request: %v", errMarshalCombined)
	}
	rawCombined, errCombined := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, combinedReq)
	if errCombined != nil {
		t.Fatalf("callFromPlugin(combined filter) error = %v", errCombined)
	}
	respCombined, errDecodeCombined := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawCombined)
	if errDecodeCombined != nil {
		t.Fatalf("decode combined filter response: %v", errDecodeCombined)
	}
	if len(respCombined.Models) != 1 ||
		respCombined.Models[0].ID != "issue9213-filter-shared" ||
		respCombined.Models[0].DisplayName != "Shared OpenAI Display" ||
		!reflect.DeepEqual(respCombined.Models[0].Providers, []string{"openai"}) {
		t.Fatalf("combined filter models = %+v, want Shared OpenAI Display on [openai]", respCombined.Models)
	}

	// Verify provider filter never returns a model hidden globally by mixed provider states
	// (one provider quota-cooled, another provider disabled).
	const (
		mixedClientA = "issue9213-mixed-prov-a"
		mixedClientB = "issue9213-mixed-prov-b"
	)
	reg.RegisterClient(mixedClientA, "issue9213-mixed-a", []*registry.ModelInfo{
		{ID: "issue9213-mixed-hidden", DisplayName: "Mixed A"},
	})
	reg.RegisterClient(mixedClientB, "issue9213-mixed-b", []*registry.ModelInfo{
		{ID: "issue9213-mixed-hidden", DisplayName: "Mixed B"},
	})
	reg.SetModelQuotaExceeded(mixedClientA, "issue9213-mixed-hidden")
	reg.SuspendClientModel(mixedClientB, "issue9213-mixed-hidden", "disabled")
	t.Cleanup(func() {
		reg.UnregisterClient(mixedClientA)
		reg.UnregisterClient(mixedClientB)
	})
	rawMixedA, errMixedA := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"provider":"issue9213-mixed-a"}`))
	if errMixedA != nil {
		t.Fatalf("callFromPlugin(mixed provider filter) error = %v", errMixedA)
	}
	respMixedA, errDecodeMixedA := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawMixedA)
	if errDecodeMixedA != nil {
		t.Fatalf("decode mixed provider filter response: %v", errDecodeMixedA)
	}
	if len(respMixedA.Models) != 0 {
		t.Fatalf("provider filter returned globally hidden model: %+v", respMixedA.Models)
	}

	// Verify repeated provider-filtered queries remain deterministic across multiple credentials
	// of the same provider with differing metadata.
	const (
		multiCred1 = "issue9213-multi-cred-1"
		multiCred2 = "issue9213-multi-cred-2"
	)
	reg.RegisterClient(multiCred1, "issue9213-stable-prov", []*registry.ModelInfo{
		{ID: "issue9213-stable-model", DisplayName: "First Cred", ContextLength: 100000},
	})
	reg.RegisterClient(multiCred2, "issue9213-stable-prov", []*registry.ModelInfo{
		{ID: "issue9213-stable-model", DisplayName: "Second Cred", ContextLength: 200000},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(multiCred1)
		reg.UnregisterClient(multiCred2)
	})
	for i := 0; i < 20; i++ {
		rawStable, errStable := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"provider":"issue9213-stable-prov"}`))
		if errStable != nil {
			t.Fatalf("iteration %d: callFromPlugin(stable provider) error = %v", i, errStable)
		}
		respStable, errDecodeStable := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawStable)
		if errDecodeStable != nil {
			t.Fatalf("iteration %d: decode stable provider response: %v", i, errDecodeStable)
		}
		if len(respStable.Models) != 1 || respStable.Models[0].DisplayName != "Second Cred" || respStable.Models[0].ContextLength != 200000 {
			t.Fatalf("iteration %d: unstable provider metadata = %+v", i, respStable.Models)
		}
	}

	rawMissing, errMissing := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte(`{"model":"issue9213-does-not-exist"}`))
	if errMissing != nil {
		t.Fatalf("callFromPlugin(missing model) error = %v", errMissing)
	}
	if !strings.Contains(string(rawMissing), `"models":[]`) {
		t.Fatalf("missing model response = %s, want empty JSON array []", string(rawMissing))
	}
}

func TestHostModelCatalogValidationAndClosedInstance(t *testing.T) {
	host := New()
	if _, errInvalid := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte("{invalid")); errInvalid == nil || !strings.Contains(errInvalid.Error(), "decode host model catalog request") {
		t.Fatalf("invalid JSON error = %v, want decode host model catalog request error", errInvalid)
	}

	// Whitespace-only and empty-object requests are accepted.
	if _, errSpaces := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte("   ")); errSpaces != nil {
		t.Fatalf("whitespace request error = %v, want nil", errSpaces)
	}
	if _, errEmpty := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelCatalog, []byte("{}")); errEmpty != nil {
		t.Fatalf("empty object request error = %v, want nil", errEmpty)
	}

	closedInstance := &hostCallbackInstance{}
	closedInstance.closed.Store(true)
	ctx := withHostCallbackIdentity(context.Background(), "plugin-a", closedInstance)
	if _, errClosed := host.callFromPlugin(ctx, pluginabi.MethodHostModelCatalog, []byte("{}")); errClosed == nil || !strings.Contains(errClosed.Error(), "closed") {
		t.Fatalf("closed instance error = %v, want closed instance error", errClosed)
	}
}

func TestHostModelCatalogBinaryV2(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const clientID = "issue9213-v2-client"
	reg.RegisterClient(clientID, "claude", []*registry.ModelInfo{
		{
			ID:                  "issue9213-v2-model",
			DisplayName:         "V2 Display Name",
			OwnedBy:             "anthropic",
			ContextLength:       200000,
			MaxCompletionTokens: 64000,
			Thinking: &registry.ThinkingSupport{
				Min:    1024,
				Max:    16384,
				Levels: []string{"low", "high"},
				Modes:  []string{"ultra", "persistent"},
			},
		},
	})
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	key, ok := wire.Lookup(wire.Host, pluginabi.MethodHostModelCatalog)
	if !ok || !key.Valid() {
		t.Fatalf("wire.Lookup(Host, host.model.catalog) = (%+v, %v), want valid key", key, ok)
	}
	reqFrame, errEncode := encodeV2(key, wire.Request, pluginapi.HostModelCatalogRequest{
		Model: "issue9213-v2-model",
	})
	if errEncode != nil {
		t.Fatalf("encodeV2() error = %v", errEncode)
	}
	host := New()
	replyFrame, errV2 := host.fromV2(context.Background(), reqFrame)
	if errV2 != nil {
		t.Fatalf("host.fromV2(host.model.catalog) error = %v", errV2)
	}
	var out pluginapi.HostModelCatalogResponse
	if errDecode := decodeV2(replyFrame, &out); errDecode != nil {
		t.Fatalf("decodeV2() error = %v", errDecode)
	}
	if len(out.Models) != 1 ||
		out.Models[0].ID != "issue9213-v2-model" ||
		out.Models[0].Object != "model" ||
		out.Models[0].DisplayName != "V2 Display Name" ||
		out.Models[0].OwnedBy != "anthropic" ||
		out.Models[0].ContextLength != 200000 ||
		out.Models[0].MaxCompletionTokens != 64000 ||
		out.Models[0].Thinking == nil ||
		!reflect.DeepEqual(out.Models[0].Thinking.Levels, []string{"low", "high"}) ||
		!reflect.DeepEqual(out.Models[0].Thinking.Modes, []string{"ultra", "persistent"}) ||
		!reflect.DeepEqual(out.Models[0].Providers, []string{"claude"}) {
		t.Fatalf("v2 response models = %+v, want issue9213-v2-model with full metadata", out.Models)
	}
}

type catalogCallbackPluginClient struct {
	call func(ctx context.Context, method string, request []byte) ([]byte, error)
}

func (c catalogCallbackPluginClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	return c.call(ctx, method, request)
}

func (c catalogCallbackPluginClient) Shutdown() {}

func TestHostModelCatalogCallableFromUsageAndRoutingPlugins(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const clientID = "issue9213-usage-router-client"
	reg.RegisterClient(clientID, "claude", []*registry.ModelInfo{
		{ID: "issue9213-routed-model", DisplayName: "Routed Display Name", OwnedBy: "anthropic"},
	})
	t.Cleanup(func() { reg.UnregisterClient(clientID) })

	host := New()

	var routeObservedDisplayName string
	var usageObservedDisplayName string

	adapter := &rpcPluginAdapter{
		id:   "issue9213-plugin",
		host: host,
		client: catalogCallbackPluginClient{
			call: func(ctx context.Context, method string, request []byte) ([]byte, error) {
				switch method {
				case pluginabi.MethodModelRoute:
					rawCatalog, errCatalog := host.callFromPlugin(ctx, pluginabi.MethodHostModelCatalog, []byte(`{"model":"issue9213-routed-model"}`))
					if errCatalog != nil {
						return nil, errCatalog
					}
					catalog, errDec := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawCatalog)
					if errDec != nil {
						return nil, errDec
					}
					if len(catalog.Models) == 1 {
						routeObservedDisplayName = catalog.Models[0].DisplayName
					}
					return marshalRPCResult(pluginapi.ModelRouteResponse{
						Handled:    true,
						TargetKind: pluginapi.ModelRouteTargetProvider,
						Target:     "claude",
					})
				case pluginabi.MethodUsageHandle:
					rawCatalog, errCatalog := host.callFromPlugin(ctx, pluginabi.MethodHostModelCatalog, []byte(`{"model":"issue9213-routed-model"}`))
					if errCatalog != nil {
						return nil, errCatalog
					}
					catalog, errDec := decodeRPCEnvelope[pluginapi.HostModelCatalogResponse](rawCatalog)
					if errDec != nil {
						return nil, errDec
					}
					if len(catalog.Models) == 1 {
						usageObservedDisplayName = catalog.Models[0].DisplayName
					}
					return marshalRPCResult(rpcEmptyResponse{})
				default:
					return marshalRPCResult(rpcEmptyResponse{})
				}
			},
		},
	}

	routeResp, errRoute := adapter.RouteModel(context.Background(), pluginapi.ModelRouteRequest{
		RequestedModel: "issue9213-routed-model",
	})
	if errRoute != nil {
		t.Fatalf("adapter.RouteModel() error = %v", errRoute)
	}
	if !routeResp.Handled || routeObservedDisplayName != "Routed Display Name" {
		t.Fatalf("routing plugin observed display_name = %q (handled=%v), want Routed Display Name", routeObservedDisplayName, routeResp.Handled)
	}

	if errUsage := adapter.deliverUsage(context.Background(), pluginapi.UsageRecord{
		Model: "issue9213-routed-model",
	}); errUsage != nil {
		t.Fatalf("adapter.deliverUsage() error = %v", errUsage)
	}
	if usageObservedDisplayName != "Routed Display Name" {
		t.Fatalf("usage plugin observed display_name = %q, want Routed Display Name", usageObservedDisplayName)
	}
}
