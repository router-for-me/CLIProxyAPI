package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type antigravityCapabilityExecutor struct {
	scrubbing bool
	reporting bool
}

func (e antigravityCapabilityExecutor) Identifier() string { return "antigravity" }
func (e antigravityCapabilityExecutor) Execute(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}
func (e antigravityCapabilityExecutor) ExecuteStream(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
	return pluginapi.ExecutorStreamResponse{}, nil
}
func (e antigravityCapabilityExecutor) CountTokens(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	return pluginapi.ExecutorResponse{}, nil
}
func (e antigravityCapabilityExecutor) HttpRequest(context.Context, pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	return pluginapi.ExecutorHTTPResponse{}, nil
}
func (e antigravityCapabilityExecutor) SupportsAntigravityCrossAccountSignatureScrubbing() bool {
	return e.scrubbing
}
func (e antigravityCapabilityExecutor) ReportsAntigravityBusinessAttempt() bool {
	return e.reporting
}

func TestExecutorAdapterForwardsAntigravityCapabilities(t *testing.T) {
	tests := []struct {
		name          string
		caps          pluginapi.Capabilities
		wantScrubbing bool
		wantReporting bool
	}{
		{
			name: "declared in registration capabilities",
			caps: pluginapi.Capabilities{
				Executor: antigravityCapabilityExecutor{},
				ExecutorSupportsAntigravityCrossAccountSignatureScrubbing: true,
				ExecutorReportsAntigravityBusinessAttempt:                 true,
			},
			wantScrubbing: true,
			wantReporting: true,
		},
		{
			name: "implemented by executor",
			caps: pluginapi.Capabilities{
				Executor: antigravityCapabilityExecutor{scrubbing: true, reporting: true},
			},
			wantScrubbing: true,
			wantReporting: true,
		},
		{
			name: "defaults to false",
			caps: pluginapi.Capabilities{
				Executor: antigravityCapabilityExecutor{},
			},
		},
		{
			name: "no executor defaults to false",
			caps: pluginapi.Capabilities{
				ExecutorSupportsAntigravityCrossAccountSignatureScrubbing: true,
				ExecutorReportsAntigravityBusinessAttempt:                 true,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			record := capabilityRecord{id: "agy", plugin: pluginapi.Plugin{Capabilities: tc.caps}}
			adapter := newExecutorAdapterRegistration(nil, record, "antigravity", tc.caps.Executor).adapter
			if got := adapter.SupportsAntigravityCrossAccountSignatureScrubbing(); got != tc.wantScrubbing {
				t.Fatalf("SupportsAntigravityCrossAccountSignatureScrubbing() = %v, want %v", got, tc.wantScrubbing)
			}
			if got := adapter.ReportsAntigravityBusinessAttempt(); got != tc.wantReporting {
				t.Fatalf("ReportsAntigravityBusinessAttempt() = %v, want %v", got, tc.wantReporting)
			}

			// Only scrubbing crosses the RPC boundary. Attempt reporting
			// stays host-side for RPC executors (no reporting callback),
			// so rpcCapabilities carries no reporting flag to forward.
			rpcCaps := rpcCapabilitiesFromPlugin(pluginapi.Plugin{Capabilities: tc.caps})
			if rpcCaps.ExecutorAntigravityScrubbing != tc.wantScrubbing {
				t.Fatalf("rpc ExecutorAntigravityScrubbing = %v, want %v", rpcCaps.ExecutorAntigravityScrubbing, tc.wantScrubbing)
			}
		})
	}

	var nilAdapter *executorAdapter
	if nilAdapter.SupportsAntigravityCrossAccountSignatureScrubbing() || nilAdapter.ReportsAntigravityBusinessAttempt() {
		t.Fatal("nil adapter must report both capabilities as false")
	}
}
