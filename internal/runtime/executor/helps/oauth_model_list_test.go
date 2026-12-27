package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNewClaudeModelListRequestHeaders(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cfg           *config.Config
		wantUserAgent string
	}{
		{"default identity", nil, defaultClaudeFingerprintUserAgent},
		{"configured user agent", &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{UserAgent: "claude-cli/9.9.9 (external, cli)"}}, "claude-cli/9.9.9 (external, cli)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, errRequest := NewClaudeModelListRequest(context.Background(), tc.cfg, "https://api.anthropic.com/v1/models?limit=1000", "claude-token")
			if errRequest != nil {
				t.Fatalf("NewClaudeModelListRequest() error = %v", errRequest)
			}
			if req.Method != http.MethodGet || req.URL.String() != "https://api.anthropic.com/v1/models?limit=1000" {
				t.Fatalf("request = %s %s", req.Method, req.URL)
			}
			for header, want := range map[string]string{
				"Authorization":     "Bearer claude-token",
				"Accept":            "application/json",
				"Anthropic-Version": "2023-06-01",
				"Anthropic-Beta":    "oauth-2025-04-20",
				"User-Agent":        tc.wantUserAgent,
			} {
				if got := req.Header.Get(header); got != want {
					t.Fatalf("%s = %q, want %q", header, got, want)
				}
			}
			if req.Header.Get("X-Stainless-Package-Version") == "" {
				t.Fatal("the Claude Code SDK headers are missing")
			}
		})
	}
	if _, errRequest := NewClaudeModelListRequest(context.Background(), nil, "://bad", "token"); errRequest == nil {
		t.Fatal("NewClaudeModelListRequest accepted an invalid endpoint")
	}
}

func TestNewCodexModelListRequestHeaders(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cfg           *config.Config
		auth          *cliproxyauth.Auth
		wantUserAgent string
		wantAccount   string
	}{
		{"default identity with account", nil, &cliproxyauth.Auth{Metadata: map[string]any{"account_id": " acct-1 "}}, CodexUserAgent, "acct-1"},
		{"configured user agent", &config.Config{CodexHeaderDefaults: config.CodexHeaderDefaults{UserAgent: "codex_cli_rs/0.114.0"}}, &cliproxyauth.Auth{}, "codex_cli_rs/0.114.0", ""},
		{"blank account", nil, &cliproxyauth.Auth{Metadata: map[string]any{"account_id": "  "}}, CodexUserAgent, ""},
		{"no credential", nil, nil, CodexUserAgent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, errRequest := NewCodexModelListRequest(context.Background(), tc.cfg, tc.auth, "https://chatgpt.com/backend-api/codex/models?client_version="+CodexClientVersion, "codex-token")
			if errRequest != nil {
				t.Fatalf("NewCodexModelListRequest() error = %v", errRequest)
			}
			for header, want := range map[string]string{
				"Authorization":      "Bearer codex-token",
				"Accept":             "application/json",
				"User-Agent":         tc.wantUserAgent,
				"Originator":         CodexOriginator,
				"Chatgpt-Account-Id": tc.wantAccount,
			} {
				if got := req.Header.Get(header); got != want {
					t.Fatalf("%s = %q, want %q", header, got, want)
				}
			}
		})
	}
	if _, errRequest := NewCodexModelListRequest(context.Background(), nil, nil, "://bad", "token"); errRequest == nil {
		t.Fatal("NewCodexModelListRequest accepted an invalid endpoint")
	}
}

func TestCodexUserAgentNamesTheClientVersion(t *testing.T) {
	if !strings.HasPrefix(CodexUserAgent, "codex-tui/"+CodexClientVersion+" ") {
		t.Fatalf("CodexUserAgent %q does not name client version %s", CodexUserAgent, CodexClientVersion)
	}
}

func TestFetchModelList(t *testing.T) {
	large := strings.Repeat("x", ModelListMaxBodyBytes+1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/exact":
			_, _ = w.Write([]byte(large[:ModelListMaxBodyBytes]))
		case "/large":
			_, _ = w.Write([]byte(large))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
		}
	}))
	defer server.Close()

	fetch := func(path string) ([]byte, error) {
		req, errRequest := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+path, nil)
		if errRequest != nil {
			t.Fatalf("http.NewRequestWithContext() error = %v", errRequest)
		}
		return FetchModelList(context.Background(), nil, &cliproxyauth.Auth{}, req)
	}

	if body, errFetch := fetch("/ok"); errFetch != nil || string(body) != `{"data":[]}` {
		t.Fatalf("fetch /ok = %q, %v", body, errFetch)
	}
	if body, errFetch := fetch("/exact"); errFetch != nil || len(body) != ModelListMaxBodyBytes {
		t.Fatalf("fetch of a body at the cap = %d bytes, %v", len(body), errFetch)
	}
	if _, errFetch := fetch("/large"); errFetch == nil || !strings.Contains(errFetch.Error(), "exceeds") {
		t.Fatalf("fetch of a body over the cap error = %v, want it refused", errFetch)
	}
	if _, errFetch := fetch("/forbidden"); errFetch == nil || !strings.Contains(errFetch.Error(), "403") {
		t.Fatalf("fetch of a 403 error = %v, want the status", errFetch)
	}

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	req, errRequest := http.NewRequestWithContext(context.Background(), http.MethodGet, closedURL, nil)
	if errRequest != nil {
		t.Fatalf("http.NewRequestWithContext() error = %v", errRequest)
	}
	if _, errFetch := FetchModelList(context.Background(), nil, &cliproxyauth.Auth{}, req); errFetch == nil {
		t.Fatal("fetch from a closed server succeeded")
	}
}

func TestFetchModelListAppliesCredentialHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()

	for _, tc := range []struct {
		name        string
		auth        *cliproxyauth.Auth
		wantAccount string
		wantGateway string
	}{
		{"overrides", &cliproxyauth.Auth{
			Metadata: map[string]any{"account_id": "acct-login"},
			Attributes: map[string]string{
				"header:Chatgpt-Account-Id": "acct-workspace",
				"header:X-Gateway-Key":      "gateway-key",
				"header:X-From-Client":      "$X-Client",
			},
		}, "acct-workspace", "gateway-key"},
		{"no overrides", &cliproxyauth.Auth{Metadata: map[string]any{"account_id": "acct-login"}}, "acct-login", ""},
		{"no credential", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, errRequest := NewCodexModelListRequest(context.Background(), nil, tc.auth, server.URL, "codex-token")
			if errRequest != nil {
				t.Fatalf("NewCodexModelListRequest() error = %v", errRequest)
			}
			if _, errFetch := FetchModelList(context.Background(), nil, tc.auth, req); errFetch != nil {
				t.Fatalf("FetchModelList() error = %v", errFetch)
			}
			for header, want := range map[string]string{
				"Authorization":      "Bearer codex-token",
				"Chatgpt-Account-Id": tc.wantAccount,
				"X-Gateway-Key":      tc.wantGateway,
				"X-From-Client":      "",
			} {
				if value := got.Get(header); value != want {
					t.Fatalf("%s = %q, want %q", header, value, want)
				}
			}
		})
	}
}
