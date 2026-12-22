package helps

import (
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageReporterCapturesOutboundTarget(t *testing.T) {
	for _, tc := range []struct {
		provider, rawURL, endpoint, origin string
	}{
		{"codex", "https://api.openai.com/v1/responses", "POST /v1/responses", "https://api.openai.com"},
		{"claude", "https://api.anthropic.com/v1/messages?beta=true", "POST /v1/messages", "https://api.anthropic.com"},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/models/m:streamGenerateContent?alt=sse", "POST /v1beta/models/m:streamGenerateContent", "https://generativelanguage.googleapis.com"},
		{"custom", "https://example.com/v1/chat/completions", "POST /v1/chat/completions", "https://example.com"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			reporter := NewUsageReporter(t.Context(), tc.provider, "model", nil)
			unused := NewUsageReporter(t.Context(), tc.provider, "model", nil)
			if got := reporter.buildRecord(usage.Detail{}, true); got.UpstreamEndpoint != "" || got.UpstreamOrigin != "" || got.UpstreamTransport != "" {
				t.Fatalf("local failure has an outbound target: %+v", got)
			}
			transportErr := errors.New("transport failed")
			base := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, transportErr
			})}
			client := reporter.TrackHTTPClient(base)
			if tc.provider == "gemini" {
				client = reporter.TrackHTTPClientRoundTripOnly(base)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.rawURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Do(req); !errors.Is(err, transportErr) {
				t.Fatalf("Do error = %v, want transport error", err)
			}
			record := reporter.buildRecord(usage.Detail{}, true)
			if record.UpstreamEndpoint != tc.endpoint || record.UpstreamOrigin != tc.origin || record.UpstreamTransport != "http" {
				t.Fatalf("record target = (%q, %q, %q)", record.UpstreamEndpoint, record.UpstreamOrigin, record.UpstreamTransport)
			}
			reporter.ObserveUpstreamWebsocket("wss://example.com/responses")
			next := reporter.buildRecord(usage.Detail{}, false)
			if next.UpstreamEndpoint != "/responses" || next.UpstreamTransport != "websocket" || record.UpstreamTransport != "http" {
				t.Fatal("target snapshot or replacement is incorrect")
			}
			if got := unused.buildRecord(usage.Detail{}, true); got.UpstreamEndpoint != "" {
				t.Fatalf("separate reporter inherited target: %q", got.UpstreamEndpoint)
			}
		})
	}
}
