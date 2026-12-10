package pluginhost

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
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
