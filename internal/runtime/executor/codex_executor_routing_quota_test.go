package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexRoutingQuotaUsesOriginalOAuthAndAccountTransport(t *testing.T) {
	calls := 0
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != "https://chatgpt.com/backend-api/wham/usage" || req.Method != http.MethodGet {
			t.Fatalf("unexpected probe %s %s", req.Method, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer original-oauth" || req.Header.Get("ChatGPT-Account-Id") != "test-account" {
			t.Fatal("probe did not use original account OAuth")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"rate_limit":{"allowed":true,"primary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_at":2000000000}}}`)), Header: make(http.Header)}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	auth := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "original-oauth", "account_id": "test-account", "siwc_access_token": "other-partition"}}
	headers, err := NewCodexAutoExecutor(&config.Config{}).FetchRoutingQuota(ctx, auth)
	if err != nil || headers.Get("X-Codex-Primary-Window-Minutes") != "10080" || calls != 1 {
		t.Fatalf("probe result = %v, %v, calls %d", headers, err, calls)
	}
	_, err = NewCodexExecutor(&config.Config{}).FetchRoutingQuota(ctx, &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"api_key": "test-key"}})
	if err != nil || calls != 1 {
		t.Fatal("API key account must not probe ChatGPT")
	}
}

func TestCodexRoutingQuotaRejectsRedirect(t *testing.T) {
	calls := 0
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://elsewhere.invalid/quota"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	_, err := NewCodexExecutor(&config.Config{}).FetchRoutingQuota(ctx, &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "original-oauth"}})
	if err == nil || calls != 1 {
		t.Fatalf("redirect err %v, calls %d", err, calls)
	}
}
