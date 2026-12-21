//go:build windows

package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue9229WinRoundTripFunc func(*http.Request) (*http.Response, error)

func (f issue9229WinRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type issue9229WinClaudeExecutor struct {
	client *http.Client
}

func (e *issue9229WinClaudeExecutor) Identifier() string { return "claude" }

func (e *issue9229WinClaudeExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return sdkauth.RefreshClaude(ctx, nil, auth, e.client, nil)
}

func (e *issue9229WinClaudeExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue9229WinClaudeExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *issue9229WinClaudeExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue9229WinClaudeExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type issue9229WinCodexExecutor struct {
	client     *http.Client
	journalDir string
}

func (e *issue9229WinCodexExecutor) Identifier() string { return "codex" }

func (e *issue9229WinCodexExecutor) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	svc := sdkauth.NewCodexGrantClient(nil, "", e.client)
	svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: e.journalDir})
	if _, errRefresh := sdkauth.RefreshCodexGrants(ctx, svc, auth, time.Now()); errRefresh != nil {
		return nil, errRefresh
	}
	return auth, nil
}

func (e *issue9229WinCodexExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue9229WinCodexExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *issue9229WinCodexExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue9229WinCodexExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestRefreshAuthFiles_ManualForceRefreshBypassesWindowsStandby_Issue9229(t *testing.T) {
	gin.SetMode(gin.TestMode)

	prevClaudeCheck := claudeauth.CheckClaudeWindowsReadiness
	prevCodexCheck := codexauth.CheckCodexWindowsReadiness
	t.Cleanup(func() {
		claudeauth.CheckClaudeWindowsReadiness = prevClaudeCheck
		codexauth.CheckCodexWindowsReadiness = prevCodexCheck
	})

	claudeauth.CheckClaudeWindowsReadiness = func(context.Context) error {
		return fmt.Errorf("Claude renewal deferred until interactive Windows wake: Modern Standby display off: %w", baseauth.ErrRefreshDeferred)
	}
	codexauth.CheckCodexWindowsReadiness = func(_ context.Context, label string) error {
		return fmt.Errorf("%s renewal deferred until interactive Windows wake: Modern Standby display off: %w", label, baseauth.ErrRefreshDeferred)
	}

	var claudeTokenCalls atomic.Int32
	claudeClient := &http.Client{
		Transport: issue9229WinRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case claudeauth.RefreshTokenURL:
				claudeTokenCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-fresh-access","refresh_token":"claude-fresh-refresh","expires_in":28800}`)),
					Request:    req,
				}, nil
			case claudeauth.ProfileURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
					Request:    req,
				}, nil
			default:
				t.Fatalf("unexpected Claude OAuth URL %s", req.URL)
				return nil, nil
			}
		}),
	}

	var codexTokenCalls atomic.Int32
	codexClient := &http.Client{
		Transport: issue9229WinRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			codexTokenCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"codex-fresh-access","refresh_token":"codex-fresh-refresh","expires_in":3600}`)),
				Request:    req,
			}, nil
		}),
	}

	authDir := t.TempDir()
	if errWrite := os.WriteFile(filepath.Join(authDir, "claude-expired.json"), []byte(`{"type":"claude","refresh_token":"claude-old-refresh","access_token":"claude-old-access"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errWrite := os.WriteFile(filepath.Join(authDir, "codex-expired.json"), []byte(`{"type":"codex","refresh_token":"codex-old-refresh","access_token":"codex-old-access"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	expiredAt := time.Now().Add(-1 * time.Hour).Format(time.RFC3339)
	claudeCred := &coreauth.Auth{
		ID:       "claude-expired.json",
		Provider: "claude",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "claude-old-access",
			"refresh_token": "claude-old-refresh",
			"expired":       expiredAt,
		},
	}
	codexCred := &coreauth.Auth{
		ID:       "codex-expired.json",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "codex-old-access",
			"refresh_token": "codex-old-refresh",
			"expired":       expiredAt,
		},
	}

	if _, errNonForced := sdkauth.RefreshClaude(context.Background(), nil, claudeCred.Clone(), claudeClient, nil); !errors.Is(errNonForced, baseauth.ErrRefreshDeferred) {
		t.Fatalf("non-forced RefreshClaude() error = %v, want ErrRefreshDeferred", errNonForced)
	}

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&issue9229WinClaudeExecutor{client: claudeClient})
	manager.RegisterExecutor(&issue9229WinCodexExecutor{client: codexClient, journalDir: t.TempDir()})
	if _, errReg := manager.Register(context.Background(), claudeCred); errReg != nil {
		t.Fatal(errReg)
	}
	if _, errReg := manager.Register(context.Background(), codexCred); errReg != nil {
		t.Fatal(errReg)
	}

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	engine := gin.New()
	engine.POST("/auth-files/refresh", h.RefreshAuthFiles)

	reqAll := httptest.NewRequest(http.MethodPost, "/auth-files/refresh?all=true", nil)
	wAll := httptest.NewRecorder()
	engine.ServeHTTP(wAll, reqAll)
	if wAll.Code != http.StatusOK {
		t.Fatalf("refresh?all=true status = %d, body = %s", wAll.Code, wAll.Body.String())
	}
	var allResp struct {
		OK      bool                          `json:"ok"`
		Results []coreauth.ForceRefreshResult `json:"results"`
	}
	if errUnmarshal := json.Unmarshal(wAll.Body.Bytes(), &allResp); errUnmarshal != nil {
		t.Fatalf("unmarshal refresh?all=true response: %v", errUnmarshal)
	}
	for _, res := range allResp.Results {
		if !res.Success {
			t.Fatalf("refresh?all=true failed for %s: %s", res.ID, res.Error)
		}
	}
	if claudeTokenCalls.Load() != 1 || codexTokenCalls.Load() != 1 {
		t.Fatalf("refresh?all=true calls = claude:%d codex:%d, want 1/1", claudeTokenCalls.Load(), codexTokenCalls.Load())
	}
}
