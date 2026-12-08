package pluginhost

import (
	"context"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRoutingQuotaBridgeUsesDeclaredProviderAndCredential(t *testing.T) {
	provider := &testQuotaProvider{identifier: "new-provider", fetchFn: func(ctx context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
		if req.AuthID != "test" || req.AuthIndex == "" || req.Metadata["test-marker"] != "present" {
			t.Fatal("missing credential context")
		}
		return pluginapi.QuotaFetchResponse{Groups: []pluginapi.QuotaGroup{{Buckets: []pluginapi.QuotaBucket{{Window: "weekly", RemainingFraction: 0.8, ResetTime: time.Now().Add(24 * time.Hour).Format(time.RFC3339)}}}}}, nil
	}}
	h := newHostWithRecords(capabilityRecord{id: "new-quota-plugin", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{QuotaProvider: provider}}})
	if h.QuotaProviderPluginIDs(context.Background())["new-provider"] != "new-quota-plugin" {
		t.Fatal("declared quota provider not discoverable")
	}
	quota, err := h.FetchRoutingQuotaSnapshot(context.Background(), &coreauth.Auth{ID: "test", Provider: "new-provider", Metadata: map[string]any{"test-marker": "present"}})
	if err != nil || quota == nil || len(quota.Windows) != 1 || quota.Windows[0].PeriodSeconds != 604800 {
		t.Fatalf("quota=%v err=%v", quota, err)
	}
}
