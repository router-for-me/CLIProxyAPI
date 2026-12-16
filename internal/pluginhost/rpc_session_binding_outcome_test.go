package pluginhost

import (
	"maps"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRPCSessionBindingOutcomeRequiresAdvisorAndOptIn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		registration string
		wantAdvisor  bool
	}{
		{"legacy advisor", `{"schema_version":14,"capabilities":{"session_binding_advisor":true,"session_binding_outcome_observer":true}}`, true},
		{"no opt-in", `{"schema_version":15,"capabilities":{"session_binding_advisor":true}}`, true},
		{"scheduler only", `{"schema_version":15,"capabilities":{"scheduler":true,"session_binding_outcome_observer":true}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &rawRegisterTestClient{registerJSON: tc.registration}
			plugin, errRegister := registerRPCPlugin(t.Context(), nil, "advisor", client, pluginabi.MethodPluginRegister, nil)
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			if (plugin.Capabilities.SessionBindingAdvisor != nil) != tc.wantAdvisor || plugin.Capabilities.SessionBindingOutcomeObserver != nil {
				t.Fatalf("unexpected advisor or observer for %s", tc.registration)
			}
		})
	}
}

func TestRPCSessionBindingOutcomePayload(t *testing.T) {
	client := &rawRegisterTestClient{registerJSON: `{"schema_version":15,"capabilities":{"session_binding_advisor":true,"session_binding_outcome_observer":true}}`}
	plugin, errRegister := registerRPCPlugin(t.Context(), nil, "advisor", client, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	observer := plugin.Capabilities.SessionBindingOutcomeObserver
	if observer == nil || !rpcCapabilitiesFromPlugin(plugin).SessionBindingOutcomeObserver {
		t.Fatal("advisor did not register the outcome observer")
	}
	for _, tc := range []struct {
		outcome pluginapi.SessionBindingOutcome
		want    map[string]string
	}{
		{pluginapi.SessionBindingOutcome{Provider: "claude", Result: pluginapi.SessionBindingApplied, SelectionID: "pick-1"},
			map[string]string{"provider": "claude", "result": "applied", "selection_id": "pick-1"}},
		{pluginapi.SessionBindingOutcome{Provider: "claude", Result: pluginapi.SessionBindingSuperseded},
			map[string]string{"provider": "claude", "result": "superseded"}},
		{pluginapi.SessionBindingOutcome{Provider: "claude", Result: pluginapi.SessionBindingUnbound},
			map[string]string{"provider": "claude", "result": "unbound"}},
	} {
		if errNotify := observer.OnSessionBindingOutcome(t.Context(), tc.outcome); errNotify != nil {
			t.Fatal(errNotify)
		}
		var got map[string]string
		if errDecode := json.Unmarshal(client.lastWireRequest, &got); errDecode != nil {
			t.Fatal(errDecode)
		}
		if client.lastMethod != pluginabi.MethodSessionBindingOutcome || !maps.Equal(got, tc.want) {
			t.Fatalf("got %s %s, want session_binding.outcome %v", client.lastMethod, client.lastWireRequest, tc.want)
		}
	}
}
