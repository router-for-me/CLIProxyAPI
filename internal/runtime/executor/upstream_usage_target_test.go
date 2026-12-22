package executor

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func registerUpstreamUsageCapture(t *testing.T, authID string) <-chan usage.Record {
	t.Helper()
	capture := &malformedFunctionCallUsageCapture{authID: authID, records: make(chan usage.Record, 8)}
	usage.RegisterNamedPlugin(t.Name()+"/upstream-target", capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name()+"/upstream-target", malformedFunctionCallUsageNoop{})
	})
	return capture.records
}

func awaitUpstreamUsage(t *testing.T, records <-chan usage.Record) usage.Record {
	t.Helper()
	select {
	case record := <-records:
		return record
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream usage record")
		return usage.Record{}
	}
}

func assertUpstreamUsageTarget(t *testing.T, record usage.Record, endpoint, origin, transport string) {
	t.Helper()
	if record.UpstreamEndpoint != endpoint || record.UpstreamOrigin != origin || record.UpstreamTransport != transport {
		t.Fatalf("usage target = (%q, %q, %q), want (%q, %q, %q)", record.UpstreamEndpoint, record.UpstreamOrigin, record.UpstreamTransport, endpoint, origin, transport)
	}
}

func TestUpstreamUsageTargetCodexHTTPFallback(t *testing.T) {
	var upgrades, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			upgrades.Add(1)
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"model\":\"gpt-5.4\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"total_tokens\":6}}}\n\n")
	}))
	defer server.Close()
	exec := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}})
	auth := &cliproxyauth.Auth{
		ID: t.Name(), Provider: "codex",
		Attributes: map[string]string{"api_key": "sk-test", "base_url": server.URL + "/v1"},
	}
	records := registerUpstreamUsageCapture(t, auth.ID)
	_, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{"model":"gpt-5.4","input":"hello"}`)}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
	if err != nil {
		t.Fatal(err)
	}
	if upgrades.Load() != 1 || requests.Load() != 1 {
		t.Fatalf("websocket attempts = %d, HTTP attempts = %d", upgrades.Load(), requests.Load())
	}
	record := awaitUpstreamUsage(t, records)
	assertUpstreamUsageTarget(t, record, "POST /v1/responses", server.URL, "http")
	if record.Failed {
		t.Fatal("HTTP fallback usage reported failure")
	}
}
