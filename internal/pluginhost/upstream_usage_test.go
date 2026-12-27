package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestExecutorUsageTracksLastHostRequestPerAttempt(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final?token=hidden", http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"total_tokens":5}}`))
	}))
	t.Cleanup(upstream.Close)
	const provider = "test-host-usage"
	capture := newTestUsageCapturePlugin(provider)
	registerTestUsagePlugin(t, t.Name(), capture)
	record := normalizeTestCapabilityRecord(capabilityRecord{id: provider})
	host := newHostWithRecords(record)
	plugin := &fakeExecutor{
		identifier: provider,
		execute: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
			if req.Model == "opaque" {
				return pluginapi.ExecutorResponse{Payload: []byte(`{"choices":[]}`)}, nil
			}
			if _, errFirst := req.HTTPClient.Do(ctx, pluginapi.HTTPRequest{URL: upstream.URL + "/first"}); errFirst != nil {
				return pluginapi.ExecutorResponse{}, errFirst
			}
			// The host client still belongs to this execution if the plugin supplies its own context.
			resp, err := req.HTTPClient.Do(context.Background(), pluginapi.HTTPRequest{URL: upstream.URL + "/redirect", Method: http.MethodPost})
			return pluginapi.ExecutorResponse{Payload: resp.Body}, err
		},
		executeStream: func(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorStreamResponse, error) {
			resp, err := req.HTTPClient.DoStream(ctx, pluginapi.HTTPRequest{URL: upstream.URL + "/stream?key=private"})
			if err != nil {
				return pluginapi.ExecutorStreamResponse{}, err
			}
			for range resp.Chunks {
			}
			chunks := make(chan pluginapi.ExecutorStreamChunk)
			close(chunks)
			return pluginapi.ExecutorStreamResponse{Chunks: chunks}, nil
		},
	}
	formats := []sdktranslator.Format{sdktranslator.FormatOpenAI}
	adapter := newExecutorAdapterForRecordForTest(host, record, plugin, formats, formats)
	adapter.provider = provider
	auth := &coreauth.Auth{ID: t.Name(), Provider: provider, Attributes: map[string]string{"base_url": "https://configured.invalid"}}
	ctx := t.Context()
	for _, tc := range []struct{ model, endpoint string }{{"buffered", "POST /final"}, {"stream", "GET /stream"}, {"opaque", ""}} {
		req := coreexecutor.Request{Model: tc.model, Payload: []byte(`{}`)}
		opts := coreexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: tc.model == "stream"}
		if opts.Stream {
			result, errStream := adapter.ExecuteStream(ctx, auth, req, opts)
			if errStream != nil {
				t.Fatal(errStream)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		} else if _, errExecute := adapter.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatal(errExecute)
		}
		got := capture.waitRecord(t, 3*time.Second)
		want := usage.UpstreamTarget{}
		if tc.endpoint != "" {
			want = usage.UpstreamTarget{UpstreamOrigin: upstream.URL, UpstreamEndpoint: tc.endpoint, UpstreamTransport: "http"}
		}
		if got.UpstreamTarget != want {
			t.Errorf("%s target = %+v, want %+v", tc.model, got.UpstreamTarget, want)
		}
	}
}
