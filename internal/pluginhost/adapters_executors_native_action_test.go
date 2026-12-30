package pluginhost

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"gopkg.in/yaml.v3"
)

func registerPluginProviderTestModel(t *testing.T, authID, provider string, models ...string) {
	t.Helper()
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	registry.GetGlobalRegistry().RegisterClient(authID, provider, infos)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
}

// TestExecutorAdapterNativeActionPayloadKeepsUpstreamModel guards the shared plugin
// executor preparation path against chat model rewriting: native embedding payloads must
// keep the upstream resource-form model instead of the bare request model, while chat
// requests still get the bare model applied.
func TestExecutorAdapterNativeActionPayloadKeepsUpstreamModel(t *testing.T) {
	const provider = "plugin-provider"
	registerPluginProviderTestModel(t, t.Name()+"-models", provider, "gemini-embedding-001", "gemini-2.5-pro")

	for _, tc := range []struct {
		name    string
		action  string
		model   string
		payload string
		want    string
	}{
		{
			name:    "embedContent keeps resource form",
			action:  helps.GeminiEmbedContentAction,
			model:   "gemini-embedding-001",
			payload: `{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"hi"}]}}`,
			want:    "models/gemini-embedding-001",
		},
		{
			name:    "chat request uses bare model",
			model:   "gemini-2.5-pro",
			payload: `{"model":"models/gemini-2.5-pro","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			want:    "gemini-2.5-pro",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-native-" + tc.name})
			host := newHostWithRecords(record)

			var gotPayload []byte
			exec := &fakeExecutor{
				identifier: provider,
				execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
					gotPayload = append([]byte(nil), req.Payload...)
					return pluginapi.ExecutorResponse{
						Payload: []byte(`{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`),
						Headers: http.Header{"Content-Type": []string{"application/json"}},
					}, nil
				},
			}
			adapter := newExecutorAdapterForRecordForTest(host, record, exec,
				[]sdktranslator.Format{sdktranslator.FormatGemini},
				[]sdktranslator.Format{sdktranslator.FormatGemini},
			)

			req := coreexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}
			if tc.action != "" {
				req.Metadata = map[string]any{coreexecutor.RequestActionMetadataKey: tc.action}
			}
			auth := &coreauth.Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{"type": "oauth"}}
			if _, errExecute := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
				t.Fatalf("adapter.Execute() error = %v", errExecute)
			}
			if len(gotPayload) == 0 {
				t.Fatal("plugin executor received an empty payload")
			}
			if got := ojson.GetBytesNoCopy(gotPayload, "model").String(); got != tc.want {
				t.Fatalf("plugin payload model = %q, want %q; payload=%s", got, tc.want, gotPayload)
			}
		})
	}
}

// TestExecutorAdapterNativeDecisionsPublishesUsageFromAction guards credential-backed
// plugin accounting: Decisions responses carry snake_case totals that the protocol-only
// parser cannot read, so the action must select the Decisions usage shape.
func TestExecutorAdapterNativeDecisionsPublishesUsageFromAction(t *testing.T) {
	const provider = "plugin-provider"
	capture := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, t.Name(), capture)

	record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-native-decisions"})
	host := newHostWithRecords(record)
	exec := &fakeExecutor{
		identifier: provider,
		execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"answers":{},"usage":{"total_input_tokens":4,"total_output_tokens":0,"total_tokens":4}}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}
	adapter := newExecutorAdapterForRecordForTest(host, record, exec,
		[]sdktranslator.Format{sdktranslator.FormatGemini},
		[]sdktranslator.Format{sdktranslator.FormatGemini},
	)

	req := coreexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"model":"gemini-decision-1","input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{coreexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}
	auth := &coreauth.Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{"type": "oauth"}}
	if _, errExecute := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("adapter.Execute() error = %v", errExecute)
	}

	rec := capture.waitRecord(t, 2*time.Second)
	if rec.Detail.InputTokens != 4 || rec.Detail.OutputTokens != 0 || rec.Detail.TotalTokens != 4 {
		t.Fatalf("usage = %d/%d/%d, want 4/0/4", rec.Detail.InputTokens, rec.Detail.OutputTokens, rec.Detail.TotalTokens)
	}
}

// homeLocalGrantDigest mirrors the digest computation validateHomeLocalExecutorGrant
// performs, so a test can install a grant that passes local authorization.
func homeLocalGrantDigest(t *testing.T, configYAML []byte) string {
	t.Helper()
	var values map[string]any
	if errUnmarshal := yaml.Unmarshal(configYAML, &values); errUnmarshal != nil {
		t.Fatalf("unmarshal plugin config: %v", errUnmarshal)
	}
	raw, errMarshal := yaml.Marshal(values)
	if errMarshal != nil {
		t.Fatalf("marshal plugin config: %v", errMarshal)
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// TestExecutorAdapterNativeActionAllowsResourceFormUnderHomeGrant guards Home local
// executor authorization for native actions: the prepared payload carries the resource-form
// model (models/<id>), which must compare equal to the bare model Home authorized.
func TestExecutorAdapterNativeActionAllowsResourceFormUnderHomeGrant(t *testing.T) {
	const grantModel = "gemini-embedding-001"
	host := New()
	configYAML := []byte("enabled: true\n")
	loaded := &loadedPlugin{configYAML: configYAML}
	host.mu.Lock()
	host.loaded["home-native-embed"] = loaded
	host.mu.Unlock()

	var gotPayload []byte
	adapter := newCurrentExecutorAdapterForTest(host, "home-native-embed", &fakeExecutor{
		identifier: "plugin-provider",
		execute: func(_ context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			gotPayload = append([]byte(nil), req.Payload...)
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatGemini}, []sdktranslator.Format{sdktranslator.FormatGemini})
	adapter.homePlugin = loaded

	grant := homeplugins.LocalExecutorGrant{
		Plugin:       "home-native-embed",
		Version:      adapter.version,
		ConfigDigest: homeLocalGrantDigest(t, configYAML),
		Model:        grantModel,
		Valid:        func() bool { return true },
	}

	for _, tc := range []struct {
		name    string
		model   string
		wantErr bool
	}{
		{name: "resource form passes", model: grantModel},
		{name: "different model is rejected", model: "gemini-embedding-2", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotPayload = nil
			grantCtx := homeplugins.WithLocalExecutorGrant(context.Background(), grant)
			req := coreexecutor.Request{
				Model:    tc.model,
				Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]},"model":"models/` + tc.model + `"}`),
				Metadata: map[string]any{coreexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
			}
			_, errExecute := adapter.Execute(grantCtx, nil, req, coreexecutor.Options{
				SourceFormat:    sdktranslator.FormatGemini,
				OriginalRequest: req.Payload,
			})
			if tc.wantErr {
				var authErr *coreauth.Error
				if !errors.As(errExecute, &authErr) || authErr.Code != "local_executor_model_changed" {
					t.Fatalf("Execute() error = %v, want local_executor_model_changed", errExecute)
				}
				return
			}
			if errExecute != nil {
				t.Fatalf("Execute() error = %v, want the grant to accept the resource-form model", errExecute)
			}
			if got := ojson.GetBytesNoCopy(gotPayload, "model").String(); got != "models/"+grantModel {
				t.Fatalf("plugin payload model = %q, want %q", got, "models/"+grantModel)
			}
		})
	}
}

// TestExecutorAdapterNativeActionRejectsChatOnlyPlugin guards native actions against chat
// request translation: a plugin that only accepts chat formats must be rejected instead of
// receiving a chat payload stripped of the native content/requests/input/questions fields.
func TestExecutorAdapterNativeActionRejectsChatOnlyPlugin(t *testing.T) {
	const provider = "plugin-provider"
	var calls int

	record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-chat-only"})
	host := newHostWithRecords(record)
	adapter := newExecutorAdapterForRecordForTest(host, record, &fakeExecutor{
		identifier: provider,
		execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			calls++
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatOpenAI}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	for _, action := range []string{helps.GeminiEmbedContentAction, helps.GeminiBatchEmbedContentsAction, helps.GeminiDecisionsAction} {
		t.Run(action, func(t *testing.T) {
			req := coreexecutor.Request{
				Model:    "gemini-embedding-001",
				Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]},"requests":[{"content":{"parts":[{"text":"hi"}]}}],"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
				Metadata: map[string]any{coreexecutor.RequestActionMetadataKey: action},
			}
			auth := &coreauth.Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{"type": "oauth"}}
			_, errExecute := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
			if errExecute == nil {
				t.Fatal("Execute() error = nil, want the chat-only plugin to reject the native action")
			}
			if !strings.Contains(errExecute.Error(), "does not support native action") {
				t.Fatalf("Execute() error = %v, want a native action format rejection", errExecute)
			}
			if calls != 0 {
				t.Fatalf("plugin calls = %d, want 0", calls)
			}
		})
	}
}

// TestExecutorAdapterNativeActionRejectsChatOnlyOutputPlugin guards native responses
// against chat response translation: a plugin that accepts Gemini input but declares only
// chat output formats must be rejected before execution, because converting a chat response
// back to Gemini would return HTTP 200 with a chat-shaped body and discard the native
// embedding data or decision answers.
func TestExecutorAdapterNativeActionRejectsChatOnlyOutputPlugin(t *testing.T) {
	const provider = "plugin-provider"
	var calls int

	record := normalizeTestCapabilityRecord(capabilityRecord{id: "executor-gemini-in-chat-out"})
	host := newHostWithRecords(record)
	adapter := newExecutorAdapterForRecordForTest(host, record, &fakeExecutor{
		identifier: provider,
		execute: func(context.Context, pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			calls++
			return pluginapi.ExecutorResponse{
				Payload: []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`),
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		},
	}, []sdktranslator.Format{sdktranslator.FormatGemini}, []sdktranslator.Format{sdktranslator.FormatOpenAI})

	for _, action := range []string{helps.GeminiEmbedContentAction, helps.GeminiDecisionsAction} {
		t.Run(action, func(t *testing.T) {
			req := coreexecutor.Request{
				Model:    "gemini-embedding-001",
				Payload:  []byte(`{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"hi"}]}}`),
				Metadata: map[string]any{coreexecutor.RequestActionMetadataKey: action},
			}
			auth := &coreauth.Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{"type": "oauth"}}
			_, errExecute := adapter.Execute(context.Background(), auth, req, coreexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
			if errExecute == nil {
				t.Fatal("Execute() error = nil, want the chat-only-output plugin to reject the native action")
			}
			if !strings.Contains(errExecute.Error(), "does not support native action") {
				t.Fatalf("Execute() error = %v, want a native action format rejection", errExecute)
			}
			if calls != 0 {
				t.Fatalf("plugin calls = %d, want 0", calls)
			}
		})
	}
}

// TestHostRouteModelSkipsChatOnlyExecutorForNativeAction guards model router readiness:
// a higher-priority router that targets a chat-only executor plugin must be skipped for
// a native Gemini action before committing to that route, allowing a lower-priority
// native-capable route to handle the request.
func TestHostRouteModelSkipsChatOnlyExecutorForNativeAction(t *testing.T) {
	host := newRouteModelHostWithRecords(
		capabilityRecord{
			id:       "native-fallback",
			priority: 1,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				Executor:              &fakeExecutor{identifier: "native-provider"},
				ExecutorInputFormats:  []string{"gemini"},
				ExecutorOutputFormats: []string{"gemini"},
				ModelRouter: modelRouterFunc(func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
					return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetSelf}, nil
				}),
			}},
		},
		capabilityRecord{
			id: "chat-only-executor",
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				Executor:              &fakeExecutor{identifier: "chat-provider"},
				ExecutorInputFormats:  []string{"openai"},
				ExecutorOutputFormats: []string{"openai"},
			}},
		},
		capabilityRecord{
			id:       "high-router",
			priority: 20,
			plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
				Executor:              &fakeExecutor{identifier: "high-provider"},
				ExecutorInputFormats:  []string{"gemini"},
				ExecutorOutputFormats: []string{"gemini"},
				ModelRouter: modelRouterFunc(func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
					return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "chat-only-executor"}, nil
				}),
			}},
		},
	)

	routeReq := pluginapi.ModelRouteRequest{
		RequestedModel: "gemini-embedding-001",
		SourceFormat:   "gemini",
		Body:           []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata:       map[string]any{coreexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}
	if host.executorPluginReady("chat-only-executor", routeReq) {
		t.Fatal("executorPluginReady accepted a chat-only executor for a native Gemini action")
	}
	if !host.executorPluginReady("native-fallback", routeReq) {
		t.Fatal("executorPluginReady rejected a native-capable executor for a native Gemini action")
	}
	resp, ok := host.RouteModel(context.Background(), routeReq)
	if !ok || resp.Target != "native-fallback" {
		t.Fatalf("RouteModel() = %#v, %v; want native-capable fallback", resp, ok)
	}
}
