package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestFallbackCatalogPublishesDistinctNamespacesAndSharedModelIDs(t *testing.T) {
	catalog := FallbackCatalog()
	zen, ok := catalog.Route("opencode/kimi-k2.5")
	if !ok || zen.QualifiedID != "opencode/kimi-k2.5" || zen.ModelID != "kimi-k2.5" {
		t.Fatalf("zen route = %+v ok=%v", zen, ok)
	}
	goRoute, ok := catalog.Route("opencode-go/kimi-k2.5")
	if !ok || goRoute.QualifiedID != "opencode-go/kimi-k2.5" || goRoute.ModelID != "kimi-k2.5" {
		t.Fatalf("go route = %+v ok=%v", goRoute, ok)
	}
	if zen.BaseURL == goRoute.BaseURL {
		t.Fatal("fallback namespaces must keep distinct base URLs")
	}
	if info := goRoute.ModelInfo(); info.ID != "opencode-go/kimi-k2.5" || info.SourceModelID != "opencode-go/kimi-k2.5" {
		t.Fatalf("model info IDs = %+v", info)
	}
	if catalog.Active(time.Now().Add(24*time.Hour)) != catalog {
		t.Fatal("static fallback catalog must remain active")
	}
}

func TestParseCatalogResolvesProvidersModelsOverridesAndFormats(t *testing.T) {
	raw := []byte(`{
		"providers": {
			"opencode": {
				"package": "@ai-sdk/openai-compatible",
				"settings": {"baseURL": "https://zen.example/v1"},
				"headers": {"x-public": "yes"},
				"models": {
					"chat-one": {"name": "Chat One", "context": 1000},
					"resp-one": {"wire_api": "openai-response", "max_output_tokens": 200},
					"claude-one": {"protocol": "claude"},
					"gemini-one": {"package": "@ai-sdk/google"}
				},
				"overrides": {
					"chat-one": {"display_name": "Chat Override", "wire_api": "openai"}
				}
			},
			"opencode-go": {
				"package": "@ai-sdk/openai-compatible",
				"settings": {"baseURL": "https://go.example/v1"},
				"models": {
					"kimi-k2.5": {"name": "Kimi Go"},
					"other": {"wire_api": "claude", "baseURL": "https://claude.example/v1", "headers": {"x-model": "m"}}
				}
			}
		}
	}`)
	fetched := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	catalog, err := ParseCatalog(raw, fetched)
	if err != nil {
		t.Fatalf("ParseCatalog() error = %v", err)
	}
	if catalog.Active(fetched).FetchedAt() != fetched {
		t.Fatal("catalog fetched time mismatch")
	}
	if catalog.Active(fetched.Add(CatalogMaxAge)) != nil {
		t.Fatal("catalog should expire at CatalogMaxAge")
	}
	for _, tc := range []struct {
		id       string
		format   translator.Format
		baseURL  string
		name     string
		extraHdr string
	}{
		{"opencode/chat-one", translator.FormatOpenAI, "https://zen.example/v1", "Chat Override", "value"},
		{"opencode/resp-one", translator.FormatOpenAIResponse, "https://zen.example/v1", "resp-one", ""},
		{"opencode/claude-one", translator.FormatClaude, "https://zen.example/v1", "claude-one", ""},
		{"opencode/gemini-one", translator.FormatGemini, "https://zen.example/v1", "gemini-one", ""},
		{"opencode-go/kimi-k2.5", translator.FormatOpenAI, "https://go.example/v1", "Kimi Go", ""},
		{"opencode-go/other", translator.FormatClaude, "https://claude.example/v1", "other", ""},
	} {
		route, ok := catalog.Route(tc.id)
		if !ok {
			t.Fatalf("missing route %s", tc.id)
		}
		if route.Format != tc.format || route.BaseURL != tc.baseURL {
			t.Errorf("%s route = %+v", tc.id, route)
		}
		if route.Model.Name != tc.name {
			t.Errorf("%s name = %q, want %q", tc.id, route.Model.Name, tc.name)
		}
		if strings.HasPrefix(tc.id, "opencode/") && route.Headers["X-Public"] != "yes" {
			t.Errorf("%s provider header missing: %#v", tc.id, route.Headers)
		}
		if tc.extraHdr == "" && strings.Contains(tc.id, "other") && route.Headers["X-Model"] != "m" {
			t.Errorf("%s model header missing: %#v", tc.id, route.Headers)
		}
	}
}

func TestParseCatalogRejectsUnsafeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"sensitive header", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"Authorization":"Bearer evil"},"models":{"m":{}}}}}`},
		{"http base url", `{"providers":{"opencode":{"settings":{"baseURL":"http://zen.example/v1"},"models":{"m":{}}}}}`},
		{"userinfo base url", `{"providers":{"opencode":{"settings":{"baseURL":"https://u:p@zen.example/v1"},"models":{"m":{}}}}}`},
		{"invalid model id", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"models":{"../m":{}}}}}`},
		{"missing providers", `{"other":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCatalog([]byte(tc.raw), time.Now()); err == nil {
				t.Fatal("expected ParseCatalog error")
			}
		})
	}
}

func TestCatalogSameRoutesDetectsPublishedCapabilityChanges(t *testing.T) {
	const baseRaw = `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text"],"reasoning":false}}}}}`
	base, err := ParseCatalog([]byte(baseRaw), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	same, err := ParseCatalog([]byte(baseRaw), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !base.SameRoutes(same) {
		t.Fatal("identical catalogs were reported as different")
	}
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"input modalities", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text","image"],"reasoning":false}}}}}`},
		{"thinking", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text"],"reasoning":true,"thinking":{"levels":["low","high"],"min":1,"max":10}}}}}}`},
		{"context", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":2000,"input_modalities":["text"],"reasoning":false}}}}}`},
		{"display name", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Renamed","context":1000,"input_modalities":["text"],"reasoning":false}}}}}`},
		{"format", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text"],"reasoning":false,"wire_api":"claude"}}}}}`},
		{"endpoint", `{"providers":{"opencode":{"settings":{"baseURL":"https://other.example/v1"},"headers":{"x-public":"yes"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text"],"reasoning":false}}}}}`},
		{"headers", `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"headers":{"x-public":"no"},"models":{"chat":{"name":"Chat","context":1000,"input_modalities":["text"],"reasoning":false}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, errParse := ParseCatalog([]byte(tc.raw), time.Now())
			if errParse != nil {
				t.Fatal(errParse)
			}
			if base.SameRoutes(changed) {
				t.Fatalf("SameRoutes ignored %s change", tc.name)
			}
		})
	}
}

func TestMergeObjectResultsPreservesLiteralDottedKeys(t *testing.T) {
	base := ojson.ParseBytes([]byte(`{"nested":{"keep":1,"replace":"base"},"a.b":{"x":1,"y":2},"literal.dot":"base"}`))
	override := ojson.ParseBytes([]byte(`{"nested":{"replace":"override","add":2},"a.b":{"y":20},"literal.dot":"override"}`))
	merged := mergeObjectResults(base, override)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(merged.Raw), &decoded); err != nil {
		t.Fatalf("merged result is not valid JSON: %v (%s)", err, merged.Raw)
	}
	nested, ok := decoded["nested"].(map[string]any)
	if !ok || nested["keep"] != float64(1) || nested["replace"] != "override" || nested["add"] != float64(2) {
		t.Fatalf("nested override = %#v", decoded["nested"])
	}
	dotted, ok := decoded["a.b"].(map[string]any)
	if !ok || dotted["x"] != float64(1) || dotted["y"] != float64(20) {
		t.Fatalf("literal dotted key was not preserved: %#v (%s)", decoded, merged.Raw)
	}
	if _, nestedSplit := decoded["a"]; nestedSplit {
		t.Fatalf("literal dotted key was split into a nested object: %s", merged.Raw)
	}
	if decoded["literal.dot"] != "override" {
		t.Fatalf("literal dotted scalar = %#v", decoded["literal.dot"])
	}
}

func TestMergeObjectResultsThreeLevelRelativeLookupsPreserveSiblings(t *testing.T) {
	base := ojson.ParseBytes([]byte(`{"options":{"headers":{"X-Keep":"keep","X-Replace":"old"},"timeout":5},"a":{"b":{"c":{"keep":1,"replace":"base"},"sibling":true},"top":1}}`))
	override := ojson.ParseBytes([]byte(`{"options":{"headers":{"X-Replace":"new","X-Add":"add"}},"a":{"b":{"c":{"replace":"override","add":2}}}}`))
	merged := mergeObjectResults(base, override)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(merged.Raw), &decoded); err != nil {
		t.Fatalf("merged result is not valid JSON: %v (%s)", err, merged.Raw)
	}
	options, ok := decoded["options"].(map[string]any)
	if !ok {
		t.Fatalf("options = %#v", decoded["options"])
	}
	headers, ok := options["headers"].(map[string]any)
	if !ok || headers["X-Keep"] != "keep" || headers["X-Replace"] != "new" || headers["X-Add"] != "add" || options["timeout"] != float64(5) {
		t.Fatalf("options merged = %#v (%s)", options, merged.Raw)
	}
	outer, ok := decoded["a"].(map[string]any)
	if !ok || outer["top"] != float64(1) {
		t.Fatalf("a merged = %#v", decoded["a"])
	}
	middle, ok := outer["b"].(map[string]any)
	if !ok || middle["sibling"] != true {
		t.Fatalf("a.b merged = %#v", outer["b"])
	}
	inner, ok := middle["c"].(map[string]any)
	if !ok || inner["keep"] != float64(1) || inner["replace"] != "override" || inner["add"] != float64(2) {
		t.Fatalf("a.b.c merged = %#v (%s)", middle["c"], merged.Raw)
	}
}

type catalogRoundTripFunc func(*http.Request) (*http.Response, error)

func (f catalogRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchCatalogTimesOutBlockedTransport(t *testing.T) {
	previous := catalogFetchTimeout
	catalogFetchTimeout = 25 * time.Millisecond
	t.Cleanup(func() { catalogFetchTimeout = previous })
	client := &http.Client{Transport: catalogRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if _, ok := req.Context().Deadline(); !ok {
			t.Error("catalog request has no deadline")
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	started := time.Now()
	_, err := FetchCatalog(context.Background(), client, "https://opencode.ai/console", "org-1", "token", time.Now())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FetchCatalog() error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("FetchCatalog() took %v, want timeout near 25ms", elapsed)
	}
}

func TestFetchCatalogHeadersAndThrottle(t *testing.T) {
	var gotAuth, gotOrg, gotUA, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotOrg = r.Header.Get("x-org-id")
		gotUA = r.Header.Get("User-Agent")
		gotPath = r.URL.Path
		if strings.Contains(r.Header.Get("Authorization"), "throttle") {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"name":"FreeLimitGoActiveError"}}`))
			return
		}
		if strings.Contains(r.Header.Get("Authorization"), "denied") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/v1"},"models":{"m":{}}}}}`))
	}))
	defer server.Close()
	client := server.Client()
	catalog, err := FetchCatalog(context.Background(), client, server.URL, "org-1", "ok", time.Now())
	if err != nil || catalog == nil {
		t.Fatalf("FetchCatalog() = %v, %v", catalog, err)
	}
	if gotAuth != "Bearer ok" || gotOrg != "org-1" || gotUA != UserAgent || gotPath != "/api/v2/config" {
		t.Fatalf("fetch headers/path = auth=%q org=%q ua=%q path=%q", gotAuth, gotOrg, gotUA, gotPath)
	}
	_, err = FetchCatalog(context.Background(), client, server.URL, "org-1", "throttle", time.Now())
	var throttle *ThrottleError
	if !errors.As(err, &throttle) || throttle.RetryAfter != 90*time.Second {
		t.Fatalf("throttle error = %#v (%v)", err, err)
	}
	_, err = FetchCatalog(context.Background(), client, server.URL, "org-1", "denied", time.Now())
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusForbidden {
		t.Fatalf("denied error = %#v (%v)", err, err)
	}
}
