package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type codexModelsCaptureExecutor struct {
	request    *http.Request
	authIDs    []string
	status     int
	header     http.Header
	body       string
	httpErr    error
	httpCalled int
}

func (e *codexModelsCaptureExecutor) Identifier() string { return "codex" }

func (e *codexModelsCaptureExecutor) Execute(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *codexModelsCaptureExecutor) ExecuteStream(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, nil
}

func (e *codexModelsCaptureExecutor) Refresh(_ context.Context, a *auth.Auth) (*auth.Auth, error) {
	return a, nil
}

func (e *codexModelsCaptureExecutor) CountTokens(context.Context, *auth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}

func (e *codexModelsCaptureExecutor) PrepareRequest(req *http.Request, a *auth.Auth) error {
	if token, _ := a.Metadata["access_token"].(string); strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return nil
}

func (e *codexModelsCaptureExecutor) HttpRequest(_ context.Context, selected *auth.Auth, req *http.Request) (*http.Response, error) {
	e.httpCalled++
	if e.httpErr != nil {
		return nil, e.httpErr
	}
	e.request = req.Clone(req.Context())
	e.authIDs = append(e.authIDs, selected.ID)
	status := e.status
	if status == 0 {
		status = http.StatusOK
	}
	header := e.header
	if header == nil {
		header = http.Header{"Content-Type": []string{"application/json"}}
	}
	return &http.Response{StatusCode: status, Header: header.Clone(), Body: io.NopCloser(strings.NewReader(e.body))}, nil
}

func registerCodexModelsAuth(t *testing.T, server *Server, credential *auth.Auth) {
	t.Helper()
	if _, err := server.handlers.AuthManager.Register(context.Background(), credential); err != nil {
		t.Fatalf("register auth %s: %v", credential.ID, err)
	}
}

func codexOAuthCredential() *auth.Auth {
	return &auth.Auth{
		ID:       "codex-oauth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{"access_token": "codex-token", "account_id": "account-123"},
	}
}

func serveCodexModels(server *Server, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/backend-api/codex/models?client_version=0.177.1", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	rr := httptest.NewRecorder()
	server.engine.ServeHTTP(rr, req)
	return rr
}

func TestCodexModelsForwardsToCodexBackend(t *testing.T) {
	server := newTestServer(t)
	executor := &codexModelsCaptureExecutor{
		header: http.Header{"Content-Type": []string{"application/json"}, "Etag": []string{`W/"catalog-1"`}},
		body:   `{"models":[{"slug":"gpt-upstream"}]}`,
	}
	server.handlers.AuthManager.RegisterExecutor(executor)
	registerCodexModelsAuth(t, server, codexOAuthCredential())

	rr := serveCodexModels(server, http.Header{"Originator": []string{"codex_exec"}, "Version": []string{"0.177.1"}})

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rr.Code, http.StatusOK, rr.Body.String())
	}
	if executor.request == nil {
		t.Fatal("Codex executor did not receive a request")
	}
	if got, want := executor.request.Method, http.MethodGet; got != want {
		t.Fatalf("upstream method = %q, want %q", got, want)
	}
	if got, want := executor.request.URL.String(), "https://chatgpt.com/backend-api/codex/models?client_version=0.177.1"; got != want {
		t.Fatalf("upstream URL = %q, want %q", got, want)
	}
	for name, want := range map[string]string{
		"Authorization":      "Bearer codex-token",
		"Chatgpt-Account-Id": "account-123",
		"Originator":         "codex_exec",
		"Version":            "0.177.1",
	} {
		if got := executor.request.Header.Get(name); got != want {
			t.Fatalf("upstream %s = %q, want %q", name, got, want)
		}
	}
	if got, want := rr.Body.String(), executor.body; got != want {
		t.Fatalf("body = %q, want upstream catalog %q", got, want)
	}
	if got, want := rr.Header().Get("ETag"), `W/"catalog-1"`; got != want {
		t.Fatalf("ETag = %q, want %q", got, want)
	}
}

func TestCodexModelsPassesThroughNotModified(t *testing.T) {
	server := newTestServer(t)
	executor := &codexModelsCaptureExecutor{status: http.StatusNotModified, header: http.Header{"Etag": []string{`W/"catalog-1"`}}}
	server.handlers.AuthManager.RegisterExecutor(executor)
	registerCodexModelsAuth(t, server, codexOAuthCredential())

	rr := serveCodexModels(server, http.Header{"If-None-Match": []string{`W/"catalog-1"`}})

	if rr.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want %d; body=%s", rr.Code, http.StatusNotModified, rr.Body.String())
	}
	if got := executor.request.Header.Get("If-None-Match"); got != `W/"catalog-1"` {
		t.Fatalf("upstream If-None-Match = %q", got)
	}
	if got := rr.Header().Get("ETag"); got != `W/"catalog-1"` {
		t.Fatalf("ETag = %q", got)
	}
	if rr.Body.Len() != 0 {
		t.Fatalf("304 body = %q, want empty", rr.Body.String())
	}
}

func TestCodexModelsFallsBackToLocalCatalog(t *testing.T) {
	tests := []struct {
		name       string
		credential *auth.Auth
		executor   *codexModelsCaptureExecutor
		wantCalls  int
	}{
		{name: "no credential", executor: &codexModelsCaptureExecutor{}},
		{
			name: "api key credential",
			credential: &auth.Auth{
				ID:         "codex-api-key",
				Provider:   "codex",
				Status:     auth.StatusActive,
				Attributes: map[string]string{auth.AttributeAPIKey: "sk-test", "base_url": "https://api.example.com/v1"},
			},
			executor: &codexModelsCaptureExecutor{},
		},
		{name: "upstream error status", credential: codexOAuthCredential(), executor: &codexModelsCaptureExecutor{status: http.StatusUnauthorized, body: `{"detail":"expired"}`}, wantCalls: 1},
		{name: "upstream transport error", credential: codexOAuthCredential(), executor: &codexModelsCaptureExecutor{httpErr: io.ErrUnexpectedEOF}, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServer(t)
			server.handlers.AuthManager.RegisterExecutor(tt.executor)
			if tt.credential != nil {
				registerCodexModelsAuth(t, server, tt.credential)
			}

			rr := serveCodexModels(server, nil)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body=%s", rr.Code, http.StatusOK, rr.Body.String())
			}
			if !strings.HasPrefix(rr.Body.String(), `{"models":`) {
				t.Fatalf("body = %q, want the local Codex client catalog", rr.Body.String())
			}
			if tt.executor.httpCalled != tt.wantCalls {
				t.Fatalf("upstream calls = %d, want %d", tt.executor.httpCalled, tt.wantCalls)
			}
		})
	}
}
