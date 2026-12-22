package pluginhost

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Header names are case-insensitive on the wire and a plugin passes them on as it
// received them; http.Header lookups only find canonical keys.
func TestModelExecutionRequestCanonicalizesPluginHeaders(t *testing.T) {
	req := modelExecutionRequestFromPlugin(pluginapi.HostModelExecutionRequest{
		Headers: http.Header{
			"content-encoding": []string{"gzip"},
			"CONTENT-TYPE":     []string{"application/json"},
			"X-Trace":          []string{"a", "b"},
		},
	}, "")
	if got := req.Headers.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := req.Headers.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := req.Headers.Values("X-Trace"); len(got) != 2 {
		t.Fatalf("X-Trace = %v, want both values", got)
	}
	if len(req.Headers) != 3 {
		t.Fatalf("header count = %d, want 3 canonical keys: %v", len(req.Headers), req.Headers)
	}
}
