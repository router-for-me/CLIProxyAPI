package pluginhost

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type accountIDNoopUsagePlugin struct{}

func (accountIDNoopUsagePlugin) HandleUsage(context.Context, coreusage.Record) {}

func TestUsageReporterToPluginAndRedisPropagatesAccountIDWithoutLeakingSecret(t *testing.T) {
	const upstreamSecret = "sk-ant-plugin-usage-secret"
	const authID = "claude:apikey:aabbcc-e2e"

	gotCh := make(chan pluginapi.UsageRecord, 4)
	plugin := usagePluginFunc(func(_ context.Context, record pluginapi.UsageRecord) {
		if record.AuthID != authID {
			return
		}
		gotCh <- record
	})
	host := newHostWithRecords(capabilityRecord{
		id: "usage-account-id",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		}},
	})
	adapter := &usageAdapter{
		host:     host,
		pluginID: "usage-account-id",
	}

	const sinkName = "test-issue-9212-plugin-usage-e2e"
	coreusage.DefaultManager().RegisterNamed(sinkName, adapter)
	t.Cleanup(func() {
		coreusage.DefaultManager().RegisterNamed(sinkName, accountIDNoopUsagePlugin{})
	})

	prevQueueEnabled := redisqueue.Enabled()
	prevStatsEnabled := redisqueue.UsageStatisticsEnabled()
	redisqueue.SetEnabled(true)
	redisqueue.SetUsageStatisticsEnabled(true)
	t.Cleanup(func() {
		redisqueue.SetUsageStatisticsEnabled(prevStatsEnabled)
		redisqueue.SetEnabled(prevQueueEnabled)
	})
	redisSub, unsubRedis := redisqueue.SubscribeUsage()
	defer unsubRedis()

	configAuth := &coreauth.Auth{
		ID:       authID,
		Provider: "claude",
		Attributes: map[string]string{
			coreauth.AttributeAPIKey:              upstreamSecret,
			coreauth.AttributeSource:              "config:claude[aabbcc]",
			coreauth.AttributeConfiguredAccountID: "  acct-plugin-1  ",
		},
	}
	reporter := helps.NewUsageReporter(context.Background(), "claude", "claude-sonnet-4", configAuth)
	reporter.Publish(context.Background(), coreusage.Detail{InputTokens: 12, OutputTokens: 8, TotalTokens: 20})

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()

	var gotRecord pluginapi.UsageRecord
	select {
	case gotRecord = <-gotCh:
	case <-timer.C:
		t.Fatal("timed out waiting for plugin UsageRecord")
	}
	if gotRecord.AccountID != "acct-plugin-1" {
		t.Fatalf("plugin UsageRecord.AccountID = %q, want %q", gotRecord.AccountID, "acct-plugin-1")
	}
	if gotRecord.Source != "acct-plugin-1" {
		t.Fatalf("plugin UsageRecord.Source = %q, want %q", gotRecord.Source, "acct-plugin-1")
	}
	rawRecord, errMarshal := json.Marshal(gotRecord)
	if errMarshal != nil {
		t.Fatalf("json.Marshal(gotRecord) error = %v", errMarshal)
	}
	if strings.Contains(string(rawRecord), upstreamSecret) {
		t.Fatalf("plugin UsageRecord leaked upstream API key: %s", string(rawRecord))
	}

	// Verify the real Redis usage queue payload emitted from the same UsageReporter.Publish call.
	for {
		select {
		case rawRedis := <-redisSub:
			var decoded map[string]any
			if errUnmarshal := json.Unmarshal(rawRedis, &decoded); errUnmarshal != nil {
				continue
			}
			if id, _ := decoded["auth_id"].(string); id != authID {
				continue
			}
			if got, _ := decoded["account_id"].(string); got != "acct-plugin-1" {
				t.Fatalf("redis usage account_id = %q, want %q", got, "acct-plugin-1")
			}
			if got, _ := decoded["source"].(string); got != "acct-plugin-1" {
				t.Fatalf("redis usage source = %q, want %q", got, "acct-plugin-1")
			}
			if strings.Contains(string(rawRedis), upstreamSecret) {
				t.Fatalf("redis usage payload leaked upstream API key: %s", string(rawRedis))
			}
			return
		case <-timer.C:
			t.Fatal("timed out waiting for redis usage payload")
		}
	}
}

func TestPluginExecutorAndModelProjectionsExcludeConfiguredAccountID(t *testing.T) {
	configAuth := &coreauth.Auth{
		ID:       "claude:apikey:isolation",
		Provider: "claude",
		Attributes: map[string]string{
			coreauth.AttributeAPIKey:              "sk-ant-iso",
			"base_url":                            "https://api.anthropic.com",
			coreauth.AttributeConfiguredAccountID: "acct-private-1",
		},
	}

	host := New()
	execReq := buildExecutorRequestForCall(t.Context(), host, "claude", configAuth, coreexecutor.Request{Model: "claude-sonnet-4"}, coreexecutor.Options{}, false)
	if _, leaked := execReq.AuthAttributes[coreauth.AttributeConfiguredAccountID]; leaked {
		t.Fatalf("ExecutorRequest.AuthAttributes leaked %s: %#v", coreauth.AttributeConfiguredAccountID, execReq.AuthAttributes)
	}
	if execReq.AuthAttributes["base_url"] != "https://api.anthropic.com" {
		t.Fatalf("ExecutorRequest.AuthAttributes lost base_url: %#v", execReq.AuthAttributes)
	}

	var capturedModelAttrs map[string]string
	modelProvider := modelProviderFunc{
		modelsForAuth: func(_ context.Context, req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
			capturedModelAttrs = req.Attributes
			return pluginapi.ModelResponse{}, nil
		},
	}
	record := capabilityRecord{
		id: "model-isolation",
		plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
			ModelProvider:      modelProvider,
			Executor:           &fakeExecutor{identifier: "claude"},
			ExecutorModelScope: pluginapi.ExecutorModelScopeOAuth,
		}},
	}
	host = newHostWithRecords(record)
	modelRes := host.ModelsForAuth(context.Background(), configAuth)
	if !modelRes.Handled {
		t.Fatalf("ModelsForAuth() Handled = false, want true")
	}
	if _, leaked := capturedModelAttrs[coreauth.AttributeConfiguredAccountID]; leaked {
		t.Fatalf("AuthModelRequest.Attributes leaked %s: %#v", coreauth.AttributeConfiguredAccountID, capturedModelAttrs)
	}
	if capturedModelAttrs["base_url"] != "https://api.anthropic.com" {
		t.Fatalf("AuthModelRequest.Attributes lost base_url: %#v", capturedModelAttrs)
	}
}

func TestHostAuthCallbacksExposeConfigAPIKeyAccountIDWithoutLeakingSecret(t *testing.T) {
	const secret = "sk-ant-super-secret-config-key"
	configAuth := &coreauth.Auth{
		ID:       "claude:apikey:aabbccddeeff",
		Provider: "claude",
		Label:    "claude-apikey",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeSource:              "config:claude[aabbccddeeff]",
			coreauth.AttributeConfigIndex:         "0",
			coreauth.AttributeAPIKey:              secret,
			"base_url":                            "https://api.anthropic.com",
			coreauth.AttributeConfiguredAccountID: "acct-shared-billing",
		},
	}
	configAuth.EnsureIndex()

	host := New()
	host.SetAuthManager(coreauth.NewManager(nil, nil, nil))
	if _, errReg := host.currentAuthManager().Register(context.Background(), configAuth); errReg != nil {
		t.Fatalf("Register(configAuth) error = %v", errReg)
	}

	rawList, errList := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthList, nil)
	if errList != nil {
		t.Fatalf("host.auth.list error = %v", errList)
	}
	if strings.Contains(string(rawList), secret) {
		t.Fatalf("host.auth.list leaked raw config API key: %s", string(rawList))
	}
	listResp, errDecodeList := decodeRPCEnvelope[rpcHostAuthListResponse](rawList)
	if errDecodeList != nil {
		t.Fatalf("decode list response: %v", errDecodeList)
	}
	if len(listResp.Files) != 1 {
		t.Fatalf("len(listResp.Files) = %d, want 1", len(listResp.Files))
	}
	entry := listResp.Files[0]
	if entry.ID != configAuth.ID || entry.AuthIndex != configAuth.Index {
		t.Errorf("list entry identity = (id=%q index=%q), want (%q, %q)", entry.ID, entry.AuthIndex, configAuth.ID, configAuth.Index)
	}
	if entry.AccountID != "acct-shared-billing" {
		t.Errorf("list entry AccountID = %q, want %q", entry.AccountID, "acct-shared-billing")
	}
	if entry.Source != coreauth.AuthSourceConfig || !entry.RuntimeOnly {
		t.Errorf("list entry source/runtimeOnly = (%q, %v), want (%q, true)", entry.Source, entry.RuntimeOnly, coreauth.AuthSourceConfig)
	}
	if entry.AccountType != "api_key" || entry.Account != "" {
		t.Errorf("list entry account_type/account = (%q, %q), want (api_key, empty)", entry.AccountType, entry.Account)
	}

	reqRaw, errMarshal := json.Marshal(rpcHostAuthGetRequest{AuthIndex: configAuth.Index})
	if errMarshal != nil {
		t.Fatalf("json.Marshal() error = %v", errMarshal)
	}
	rawRuntime, errRuntime := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthGetRuntime, reqRaw)
	if errRuntime != nil {
		t.Fatalf("host.auth.get_runtime error = %v", errRuntime)
	}
	if strings.Contains(string(rawRuntime), secret) {
		t.Fatalf("host.auth.get_runtime leaked raw config API key: %s", string(rawRuntime))
	}
	runtimeResp, errDecodeRuntime := decodeRPCEnvelope[pluginapi.HostAuthGetRuntimeResponse](rawRuntime)
	if errDecodeRuntime != nil {
		t.Fatalf("decode get_runtime response: %v", errDecodeRuntime)
	}
	if runtimeResp.Auth.AccountID != "acct-shared-billing" {
		t.Fatalf("runtimeResp.Auth.AccountID = %q, want %q", runtimeResp.Auth.AccountID, "acct-shared-billing")
	}
	if runtimeResp.Auth.Account != "" {
		t.Fatalf("runtimeResp.Auth.Account = %q, want empty", runtimeResp.Auth.Account)
	}

	// Physical file fetch must still fail for config-backed API keys.
	rawGet, errGet := host.callFromPlugin(context.Background(), pluginabi.MethodHostAuthGet, reqRaw)
	if errGet == nil {
		if _, errDecodeGet := decodeRPCEnvelope[rpcHostAuthGetResponse](rawGet); errDecodeGet == nil {
			t.Fatalf("host.auth.get unexpectedly succeeded for config-backed API key: %s", string(rawGet))
		}
	}
}

func TestV2WireRoundTripPreservesAccountID(t *testing.T) {
	usageKey, okUsage := wire.Lookup(wire.Plugin, pluginabi.MethodUsageHandle)
	if !okUsage {
		t.Fatal("missing wire method for usage.handle")
	}
	usageFrame, errEncodeUsage := encodeV2(usageKey, wire.Request, pluginapi.UsageRecord{
		Provider:  "claude",
		AuthID:    "claude:apikey:aabbcc",
		AccountID: "acct-wire-usage",
	})
	if errEncodeUsage != nil {
		t.Fatalf("encodeV2(usage) error = %v", errEncodeUsage)
	}
	var gotUsage pluginapi.UsageRecord
	if errDecodeUsage := decodeV2(usageFrame, &gotUsage); errDecodeUsage != nil {
		t.Fatalf("decodeV2(usage) error = %v", errDecodeUsage)
	}
	if gotUsage.AccountID != "acct-wire-usage" {
		t.Fatalf("wire UsageRecord.AccountID = %q, want %q", gotUsage.AccountID, "acct-wire-usage")
	}

	wsKey, okWS := wire.Lookup(wire.Plugin, pluginabi.MethodWebSocketResponseEvent)
	if !okWS {
		t.Fatal("missing wire method for websocket.response_event")
	}
	wsFrame, errEncodeWS := encodeV2(wsKey, wire.Request, rpcWebSocketResponseEvent{
		WebSocketResponseEvent: pluginapi.WebSocketResponseEvent{
			Provider:  "codex",
			AuthID:    "codex:apikey:112233",
			AccountID: "acct-wire-ws",
		},
	})
	if errEncodeWS != nil {
		t.Fatalf("encodeV2(ws) error = %v", errEncodeWS)
	}
	var gotWS rpcWebSocketResponseEvent
	if errDecodeWS := decodeV2(wsFrame, &gotWS); errDecodeWS != nil {
		t.Fatalf("decodeV2(ws) error = %v", errDecodeWS)
	}
	if gotWS.AccountID != "acct-wire-ws" {
		t.Fatalf("wire WebSocketResponseEvent.AccountID = %q, want %q", gotWS.AccountID, "acct-wire-ws")
	}

	runtimeKey, okRuntime := wire.Lookup(wire.Host, pluginabi.MethodHostAuthGetRuntime)
	if !okRuntime {
		t.Fatal("missing wire method for host.auth.get_runtime")
	}
	runtimeFrame, errEncodeRuntime := encodeV2(runtimeKey, wire.Success, pluginapi.HostAuthGetRuntimeResponse{
		Auth: pluginapi.HostAuthFileEntry{
			ID:        "claude:apikey:aabbcc",
			Name:      "claude:apikey:aabbcc",
			AccountID: "acct-wire-runtime",
		},
	})
	if errEncodeRuntime != nil {
		t.Fatalf("encodeV2(host.auth.get_runtime) error = %v", errEncodeRuntime)
	}
	var gotRuntime pluginapi.HostAuthGetRuntimeResponse
	if errDecodeRuntime := decodeV2(runtimeFrame, &gotRuntime); errDecodeRuntime != nil {
		t.Fatalf("decodeV2(host.auth.get_runtime) error = %v", errDecodeRuntime)
	}
	if gotRuntime.Auth.AccountID != "acct-wire-runtime" {
		t.Fatalf("wire HostAuthGetRuntimeResponse.Auth.AccountID = %q, want %q", gotRuntime.Auth.AccountID, "acct-wire-runtime")
	}
}
