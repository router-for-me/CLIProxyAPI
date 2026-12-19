package management

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestIsCacheableQuotaAPICall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		method string
		rawURL string
		data   string
		want   bool
	}{
		{name: "claude usage", method: http.MethodGet, rawURL: "https://api.anthropic.com/api/oauth/usage", want: true},
		{name: "claude usage with query", method: http.MethodGet, rawURL: "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1", want: true},
		{name: "codex usage", method: http.MethodGet, rawURL: "https://chatgpt.com/backend-api/wham/usage", want: true},
		{name: "grok billing", method: http.MethodGet, rawURL: "https://cli-chat-proxy.grok.com/v1/billing?format=credits", want: true},
		{name: "post mutation never cached", method: http.MethodPost, rawURL: "https://api.anthropic.com/api/oauth/usage", want: false},
		{name: "get with body never cached", method: http.MethodGet, rawURL: "https://api.anthropic.com/api/oauth/usage", data: "{}", want: false},
		{name: "non-quota endpoint never cached", method: http.MethodGet, rawURL: "https://api.anthropic.com/api/oauth/profile", want: false},
		{name: "http scheme never cached", method: http.MethodGet, rawURL: "http://api.anthropic.com/api/oauth/usage", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("parse url: %v", err)
			}
			if got := isCacheableQuotaAPICall(tc.method, parsed, tc.data); got != tc.want {
				t.Fatalf("isCacheableQuotaAPICall(%s, %s) = %v, want %v", tc.method, tc.rawURL, got, tc.want)
			}
		})
	}
}

func TestAPICallQuotaCacheCoalescesAndCachesTTL(t *testing.T) {
	t.Parallel()

	var upstreamHits atomic.Int32
	gate := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit := upstreamHits.Add(1)
		if hit == 1 {
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"hit":%d}`, hit)
	}))
	defer upstream.Close()

	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	h := &Handler{
		cfg: &config.Config{SDKConfig: sdkconfig.SDKConfig{}},
		apiCallCache: apiCallQuotaCache{
			nowFunc: func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			},
			cacheableFunc: func(method string, parsedURL *url.URL, data string) bool {
				return method == http.MethodGet && data == "" && parsedURL.Path == "/api/oauth/usage"
			},
		},
	}
	router := gin.New()
	router.POST("/", h.APICall)

	callOnce := func(extraBodyHeader, outerCacheControl string) (*httptest.ResponseRecorder, apiCallResponse) {
		headerJSON := `{"Authorization":"Bearer tok-a","User-Agent":"test"}`
		if extraBodyHeader != "" {
			headerJSON = `{"Authorization":"Bearer tok-a","User-Agent":"test",` + extraBodyHeader + `}`
		}
		body := fmt.Sprintf(`{"method":"GET","url":"%s/api/oauth/usage","header":%s}`, upstream.URL, headerJSON)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if outerCacheControl != "" {
			req.Header.Set("Cache-Control", outerCacheControl)
		}
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var out apiCallResponse
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return rec, out
	}

	// 8 concurrent callers coalesce into 1 upstream request.
	const callers = 8
	var wg sync.WaitGroup
	wg.Add(callers)
	results := make([]apiCallResponse, callers)
	for i := range callers {
		go func(idx int) {
			defer wg.Done()
			_, results[idx] = callOnce("", "")
		}(i)
	}
	// Wait briefly for waiters to attach to the singleflight entry, then release upstream.
	for upstreamHits.Load() == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := upstreamHits.Load(); got != 1 {
		t.Fatalf("upstream hits during concurrent burst = %d, want 1", got)
	}
	for i, res := range results {
		if res.Body != `{"hit":1}` {
			t.Fatalf("caller %d body = %q, want %q", i, res.Body, `{"hit":1}`)
		}
	}

	// Subsequent call within TTL serves from cache without hitting upstream.
	rec, res := callOnce("", "")
	if got := rec.Header().Get("X-CLIProxy-Cache"); got != "hit" {
		t.Fatalf("X-CLIProxy-Cache = %q, want %q", got, "hit")
	}
	if res.Body != `{"hit":1}` || upstreamHits.Load() != 1 {
		t.Fatalf("expected cache hit; body=%q hits=%d", res.Body, upstreamHits.Load())
	}

	// Cache-Control: no-cache bypasses cache and refreshes the cached value.
	rec, res = callOnce(`"Cache-Control":"no-cache"`, "")
	if got := rec.Header().Get("X-CLIProxy-Cache"); got != "bypass" {
		t.Fatalf("X-CLIProxy-Cache on bypass = %q, want %q", got, "bypass")
	}
	if res.Body != `{"hit":2}` || upstreamHits.Load() != 2 {
		t.Fatalf("expected bypass hit=2; body=%q hits=%d", res.Body, upstreamHits.Load())
	}

	// Regular call now sees the refreshed cached entry.
	rec, res = callOnce("", "")
	if rec.Header().Get("X-CLIProxy-Cache") != "hit" || res.Body != `{"hit":2}` || upstreamHits.Load() != 2 {
		t.Fatalf("expected cached refreshed entry; body=%q hits=%d", res.Body, upstreamHits.Load())
	}

	// After TTL expires, upstream is queried again.
	clockMu.Lock()
	now = now.Add(apiCallQuotaSuccessTTL + time.Second)
	clockMu.Unlock()
	rec, res = callOnce("", "")
	if rec.Header().Get("X-CLIProxy-Cache") != "miss" || res.Body != `{"hit":3}` || upstreamHits.Load() != 3 {
		t.Fatalf("expected miss after TTL; cache=%q body=%q hits=%d", rec.Header().Get("X-CLIProxy-Cache"), res.Body, upstreamHits.Load())
	}
}

func TestAPICallQuotaCacheCaches429RetryAfterAndNeverCaches5xxOr401(t *testing.T) {
	t.Parallel()

	var statusToServe atomic.Int32
	var retryAfter atomic.Value
	retryAfter.Store("120")
	var hits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		code := int(statusToServe.Load())
		if code == http.StatusTooManyRequests {
			if v, _ := retryAfter.Load().(string); v != "" {
				w.Header().Set("Retry-After", v)
			}
		}
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"status":%d,"hit":%d}`, code, hits.Load())
	}))
	defer upstream.Close()

	now := time.Unix(1_700_000_000, 0)
	h := &Handler{
		cfg: &config.Config{SDKConfig: sdkconfig.SDKConfig{}},
		apiCallCache: apiCallQuotaCache{
			nowFunc: func() time.Time { return now },
			cacheableFunc: func(method string, parsedURL *url.URL, data string) bool {
				return method == http.MethodGet && data == "" && parsedURL.Path == "/api/oauth/usage"
			},
		},
	}
	router := gin.New()
	router.POST("/", h.APICall)

	call := func(token string) (*httptest.ResponseRecorder, apiCallResponse) {
		body := fmt.Sprintf(`{"method":"GET","url":"%s/api/oauth/usage","header":{"Authorization":"Bearer %s"}}`, upstream.URL, token)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		var out apiCallResponse
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return rec, out
	}

	// 429 with Retry-After: 120 is cached for 120s.
	statusToServe.Store(http.StatusTooManyRequests)
	_, first := call("tok-1")
	if first.StatusCode != http.StatusTooManyRequests || hits.Load() != 1 {
		t.Fatalf("first 429: status=%d hits=%d", first.StatusCode, hits.Load())
	}
	now = now.Add(90 * time.Second)
	rec, second := call("tok-1")
	if rec.Header().Get("X-CLIProxy-Cache") != "hit" || second.StatusCode != http.StatusTooManyRequests || hits.Load() != 1 {
		t.Fatalf("expected cached 429 at +90s; cache=%q hits=%d", rec.Header().Get("X-CLIProxy-Cache"), hits.Load())
	}

	// A different token/credential never shares the 429 cache entry.
	statusToServe.Store(http.StatusOK)
	_, other := call("tok-2")
	if other.StatusCode != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("distinct token should not share cache; status=%d hits=%d", other.StatusCode, hits.Load())
	}

	// After 120s elapses, tok-1 queries upstream again and recovers.
	now = now.Add(31 * time.Second)
	_, recovered := call("tok-1")
	if recovered.StatusCode != http.StatusOK || hits.Load() != 3 {
		t.Fatalf("expected recovery after Retry-After; status=%d hits=%d", recovered.StatusCode, hits.Load())
	}

	// 401 and 500 responses are never cached.
	statusToServe.Store(http.StatusUnauthorized)
	_, _ = call("tok-err")
	_, _ = call("tok-err")
	if hits.Load() != 5 {
		t.Fatalf("401 should not be cached; hits=%d, want 5", hits.Load())
	}
	statusToServe.Store(http.StatusInternalServerError)
	_, _ = call("tok-err")
	_, _ = call("tok-err")
	if hits.Load() != 7 {
		t.Fatalf("500 should not be cached; hits=%d, want 7", hits.Load())
	}
}
