package helps

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

func TestSameOriginRedirectRefusesCrossOriginSameHostDifferentPort(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/collect?token=secret-query", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	client := &http.Client{}
	InstallSameOriginRedirectPolicy(client)

	req, errReq := http.NewRequest(http.MethodGet, source.URL+"/start", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequest error = %v", errReq)
	}
	req.Header.Set("Authorization", "Bearer secret-auth")
	req.Header.Set("x-api-key", "secret-api-key")
	req.Header.Set("x-goog-api-key", "secret-goog-key")
	req.Header.Set("Cookie", "session=secret-cookie")

	resp, errDo := client.Do(req)
	if errDo == nil {
		_ = resp.Body.Close()
		t.Fatal("expected cross-origin redirect error, got nil")
	}
	if !strings.Contains(errDo.Error(), "refusing cross-origin redirect") {
		t.Fatalf("unexpected error message: %v", errDo)
	}
	var urlErr *url.Error
	if !errors.As(errDo, &urlErr) || urlErr.Err == nil {
		t.Fatalf("expected *url.Error wrapping redirect guard error, got %T: %v", errDo, errDo)
	}
	// Go's net/http wraps CheckRedirect errors in *url.Error{URL: targetURL};
	// verify the guard's own error text contains no query parameters or credentials.
	guardErrMsg := urlErr.Err.Error()
	for _, secret := range []string{"secret-auth", "secret-api-key", "secret-goog-key", "secret-cookie", "secret-query"} {
		if strings.Contains(guardErrMsg, secret) {
			t.Fatalf("redirect guard error leaked secret %q: %s", secret, guardErrMsg)
		}
	}
	for _, secret := range []string{"secret-auth", "secret-api-key", "secret-goog-key", "secret-cookie"} {
		if strings.Contains(errDo.Error(), secret) {
			t.Fatalf("error leaked secret %q: %v", secret, errDo)
		}
	}
	if targetHits.Load() != 0 {
		t.Fatalf("target server received %d requests, want 0", targetHits.Load())
	}
}

func TestSameOriginRedirectRefusesDifferentHost(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	targetURL := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL+"/next", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	client := &http.Client{}
	InstallSameOriginRedirectPolicy(client)

	req, errReq := http.NewRequest(http.MethodGet, source.URL+"/start", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequest error = %v", errReq)
	}
	req.Header.Set("Authorization", "Bearer secret-auth")
	req.Header["x-api-key"] = []string{"secret-api-key"}
	req.Header["x-goog-api-key"] = []string{"secret-goog-key"}

	resp, errDo := client.Do(req)
	if errDo == nil {
		_ = resp.Body.Close()
		t.Fatal("expected cross-origin host redirect error, got nil")
	}
	if !strings.Contains(errDo.Error(), "refusing cross-origin redirect") {
		t.Fatalf("unexpected error message: %v", errDo)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("target server received %d requests, want 0", targetHits.Load())
	}
}

func TestSameOriginRedirectAllowsSameOriginPathRedirect(t *testing.T) {
	t.Parallel()

	var finalHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		finalHeaders = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{}
	InstallSameOriginRedirectPolicy(client)

	req, errReq := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequest error = %v", errReq)
	}
	req.Header.Set("Authorization", "Bearer same-origin-token")
	req.Header.Set("x-api-key", "same-origin-key")
	req.Header.Set("x-goog-api-key", "same-origin-goog")

	resp, errDo := client.Do(req)
	if errDo != nil {
		t.Fatalf("same-origin redirect failed: %v", errDo)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("close body error: %v", errClose)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := finalHeaders.Get("Authorization"); got != "Bearer same-origin-token" {
		t.Fatalf("Authorization = %q, want preserved", got)
	}
	if got := finalHeaders.Get("x-api-key"); got != "same-origin-key" {
		t.Fatalf("x-api-key = %q, want preserved", got)
	}
	if got := finalHeaders.Get("x-goog-api-key"); got != "same-origin-goog" {
		t.Fatalf("x-goog-api-key = %q, want preserved", got)
	}
}

func TestSameOriginRedirectStopsAfterTenRedirects(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{}
	InstallSameOriginRedirectPolicy(client)

	req, errReq := http.NewRequest(http.MethodGet, srv.URL+"/loop", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequest error = %v", errReq)
	}

	resp, errDo := client.Do(req)
	if errDo == nil {
		_ = resp.Body.Close()
		t.Fatal("expected max redirect error, got nil")
	}
	if !strings.Contains(errDo.Error(), "stopped after 10 redirects") {
		t.Fatalf("unexpected error message: %v", errDo)
	}
}

func TestInstallSameOriginRedirectPolicyPreservesExistingCheckRedirect(t *testing.T) {
	t.Parallel()

	var previousCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/done", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)

	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			previousCalls.Add(1)
			return nil
		},
	}
	InstallSameOriginRedirectPolicy(client)

	resp, errDo := client.Get(srv.URL + "/start")
	if errDo != nil {
		t.Fatalf("same-origin redirect failed: %v", errDo)
	}
	if errClose := resp.Body.Close(); errClose != nil {
		t.Fatalf("close body error: %v", errClose)
	}
	if previousCalls.Load() != 1 {
		t.Fatalf("previous CheckRedirect called %d times, want 1", previousCalls.Load())
	}

	crossReq, errReq := http.NewRequest(http.MethodGet, other.URL+"/start", nil)
	if errReq != nil {
		t.Fatalf("http.NewRequest error = %v", errReq)
	}
	initReq, errInit := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
	if errInit != nil {
		t.Fatalf("http.NewRequest error = %v", errInit)
	}
	if errCross := client.CheckRedirect(crossReq, []*http.Request{initReq}); errCross == nil {
		t.Fatal("expected cross-origin redirect error, got nil")
	}
	if previousCalls.Load() != 1 {
		t.Fatalf("previous CheckRedirect should not run on refused cross-origin redirect, calls=%d", previousCalls.Load())
	}
}

func TestSameOriginCheckRedirectDefaultPortNormalizationAndEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		via     []string
		target  string
		wantErr bool
	}{
		{
			name:   "http explicit 80 matches implicit 80",
			via:    []string{"http://example.com:80/a"},
			target: "http://example.com/b",
		},
		{
			name:   "https explicit 443 matches implicit 443",
			via:    []string{"https://example.com/a"},
			target: "https://example.com:443/b",
		},
		{
			name:   "case-insensitive scheme host and trailing dot match",
			via:    []string{"HTTPS://Example.COM./a"},
			target: "https://example.com:443/b",
		},
		{
			name:    "scheme mismatch refused",
			via:     []string{"http://example.com:443/a"},
			target:  "https://example.com:443/b",
			wantErr: true,
		},
		{
			name:    "non-default port mismatch refused",
			via:     []string{"https://example.com:8443/a"},
			target:  "https://example.com/b",
			wantErr: true,
		},
		{
			name:    "cross-origin previous hop refused even if target matches initial",
			via:     []string{"https://example.com/start", "https://evil.example/bounce"},
			target:  "https://example.com/final",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viaReqs := make([]*http.Request, 0, len(tc.via))
			for _, raw := range tc.via {
				parsed, errParse := url.Parse(raw)
				if errParse != nil {
					t.Fatalf("url.Parse(%q) error = %v", raw, errParse)
				}
				viaReqs = append(viaReqs, &http.Request{URL: parsed})
			}
			targetURL, errTarget := url.Parse(tc.target)
			if errTarget != nil {
				t.Fatalf("url.Parse(%q) error = %v", tc.target, errTarget)
			}
			req := &http.Request{
				URL: targetURL,
				Header: http.Header{
					"authorization":  {"Bearer secret"},
					"x-api-key":      {"secret-key"},
					"x-goog-api-key": {"secret-goog"},
					"cookie":         {"sid=secret"},
				},
			}
			errCheck := SameOriginCheckRedirect(req, viaReqs)
			if tc.wantErr && errCheck == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tc.wantErr && errCheck != nil {
				t.Fatalf("unexpected error: %v", errCheck)
			}
			if tc.wantErr && len(req.Header) != 0 {
				t.Fatalf("expected credential headers stripped on refused request, got %v", req.Header)
			}
		})
	}
}

func TestExecutorHTTPClientConstructorsEnforceSameOriginRedirect(t *testing.T) {
	t.Parallel()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/redirected", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	ctx := httptransport.WithDecorator(context.Background(), func(next http.RoundTripper) http.RoundTripper {
		return next
	})

	clients := []struct {
		name   string
		client *http.Client
	}{
		{name: "NewProxyAwareHTTPClient", client: NewProxyAwareHTTPClient(ctx, nil, nil, 0)},
		{name: "NewDevinHTTPClient", client: NewDevinHTTPClient(ctx, nil, nil, 0)},
		{name: "NewUtlsHTTPClient", client: NewUtlsHTTPClient(ctx, nil, nil, 0)},
		{name: "NewMetaHTTPClient", client: NewMetaHTTPClient(ctx, nil, nil, "", MetaTransportLaneRelay, 0)},
	}

	for _, tc := range clients {
		t.Run(tc.name, func(t *testing.T) {
			before := targetHits.Load()
			resp, errDo := tc.client.Get(source.URL + "/start")
			if errDo == nil {
				_ = resp.Body.Close()
				t.Fatalf("%s followed cross-origin redirect", tc.name)
			}
			if !strings.Contains(errDo.Error(), "refusing cross-origin redirect") {
				t.Fatalf("%s unexpected error: %v", tc.name, errDo)
			}
			if targetHits.Load() != before {
				t.Fatalf("%s sent request to cross-origin target", tc.name)
			}
		})
	}
}
