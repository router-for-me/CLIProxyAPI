package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// A data-plane response must not add to headers the host owns: the CORS headers are installed by
// the host middleware before the plugin runs, and a second value makes browsers reject the
// response. Security-sensitive upstream headers stay out as well.
func TestServeDataPlaneHTTPKeepsHostOwnedResponseHeaders(t *testing.T) {
	route := pluginapi.DataPlaneRoute{
		Method: http.MethodPost,
		Path:   "/v1/kimi/tools",
		Handler: dataPlaneHandlerFunc(func(context.Context, pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
			return pluginapi.DataPlaneResponse{
				StatusCode: http.StatusOK,
				Headers: http.Header{
					"Access-Control-Allow-Origin":      []string{"*"},
					"access-control-allow-origin":      []string{"https://upstream.example"},
					"Access-Control-Allow-Credentials": []string{"true"},
					"X-Cpa-Trace-Id":                   []string{"spoofed"},
					"Set-Cookie":                       []string{"upstream=1; Path=/"},
					"Content-Encoding":                 []string{"gzip"},
					"X-Upstream-Safe":                  []string{"kept"},
				},
				Body: []byte(`{"ok":true}`),
			}, nil
		}),
	}
	host := newDataPlaneHostForTest("kimi-tools", 5, &dataPlaneRegistrarDouble{routes: []pluginapi.DataPlaneRoute{route}})
	host.RegisterDataPlaneRoutes(context.Background(), nil)

	rec := httptest.NewRecorder()
	// What the host middleware has already put on the response.
	rec.Header().Set("Access-Control-Allow-Origin", "*")
	rec.Header().Set("X-Cpa-Trace-Id", "host-trace")
	if !host.ServeDataPlaneHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/kimi/tools", nil)) {
		t.Fatal("ServeDataPlaneHTTP() = false, want true")
	}
	got := rec.Header()
	if values := got.Values("Access-Control-Allow-Origin"); len(values) != 1 || values[0] != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want exactly the host value [*]", values)
	}
	for _, name := range []string{"Access-Control-Allow-Credentials", "Set-Cookie"} {
		if len(got.Values(name)) != 0 {
			t.Fatalf("%s = %q, want none from a plugin response", name, got.Values(name))
		}
	}
	if got.Get("X-Cpa-Trace-Id") != "host-trace" {
		t.Fatalf("X-Cpa-Trace-Id = %q, want the host value", got.Get("X-Cpa-Trace-Id"))
	}
	// A raw passthrough keeps the encoding of the body it returns.
	if got.Get("X-Upstream-Safe") != "kept" || got.Get("Content-Encoding") != "gzip" {
		t.Fatalf("ordinary headers were dropped: safe = %q, encoding = %q", got.Get("X-Upstream-Safe"), got.Get("Content-Encoding"))
	}
}
