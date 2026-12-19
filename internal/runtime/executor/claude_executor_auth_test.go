package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutorDuplicateMetadataIsRequestScoped(t *testing.T) {
	testCases := []struct {
		name string
		run  func(context.Context, *ClaudeExecutor, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) error
	}{
		{
			name: "execute",
			run: func(ctx context.Context, executor *ClaudeExecutor, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errExecute := executor.Execute(ctx, auth, req, opts)
				return errExecute
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context, executor *ClaudeExecutor, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
				_, errStream := executor.ExecuteStream(ctx, auth, req, opts)
				return errStream
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			upstreamCalled := false
			transport := roundTripperFunc(func(*http.Request) (*http.Response, error) {
				upstreamCalled = true
				return nil, errors.New("unexpected upstream request")
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{
				Provider:   "claude",
				Attributes: map[string]string{"api_key": "sk-ant-oat-duplicate-metadata", "auth_kind": "oauth"},
				Metadata: map[string]any{
					"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
					claudeauth.ClaudeDeviceIDsMetadataKey: []string{
						"0000000000000000000000000000000000000000000000000000000000000000",
					},
				},
			}
			req := cliproxyexecutor.Request{
				Model: "claude-opus-5",
				Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hello"}],` +
					`"metadata":{"user_id":"{}"},"metadata":{"user_id":"{}"}}`),
			}
			errRun := testCase.run(ctx, NewClaudeExecutor(&config.Config{}), auth, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
			if errRun == nil {
				t.Fatal("duplicate metadata error = nil")
			}
			if upstreamCalled {
				t.Fatal("duplicate metadata reached upstream")
			}
			var requestErr cliproxyexecutor.RequestScopedError
			if !errors.As(errRun, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
				t.Fatalf("duplicate metadata error = %T %v, want request-scoped", errRun, errRun)
			}
			var statusErr interface{ StatusCode() int }
			if !errors.As(errRun, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
				t.Fatalf("duplicate metadata error = %T %v, want HTTP 400", errRun, errRun)
			}
		})
	}
}

func TestClaudeExecutorPrepareRequestAuthPopulatesCredentialIdentity(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(_ context.Context, _ *cliproxyauth.Auth, accessToken string) (*claudeauth.OAuthProfile, error) {
		if accessToken != "sk-ant-oat-prepare" {
			t.Fatalf("access token = %q, want selected credential token", accessToken)
		}
		profile := &claudeauth.OAuthProfile{}
		profile.Account.UUID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		profile.Account.Email = "user@example.com"
		profile.Organization.UUID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		profile.Organization.Name = "Example Org"
		profile.Organization.OrganizationType = " claude_max "
		profile.Organization.RateLimitTier = " default_claude_max_20x "
		return profile, nil
	}
	auth := &cliproxyauth.Auth{
		ID: "claude-old-credential",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat-prepare",
		},
		Metadata: map[string]any{"type": "claude"},
	}

	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for missing credential identity")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	deviceIDs := claudeauth.NormalizeDeviceIDPool(prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	if len(deviceIDs) != claudeauth.ClaudeDevicePoolSize {
		t.Fatalf("device pool length = %d, want %d", len(deviceIDs), claudeauth.ClaudeDevicePoolSize)
	}
	if got := prepared.Metadata["account_uuid"]; got != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account_uuid = %#v, want upstream profile account", got)
	}
	if got := prepared.Metadata["organization_uuid"]; got != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" {
		t.Fatalf("organization_uuid = %#v, want upstream profile organization", got)
	}
	if got := prepared.Metadata["organization_type"]; got != "claude_max" {
		t.Fatalf("organization_type = %#v, want claude_max", got)
	}
	if got := prepared.Metadata["rate_limit_tier"]; got != "default_claude_max_20x" {
		t.Fatalf("rate_limit_tier = %#v, want default_claude_max_20x", got)
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after identity was populated")
	}
}

func TestClaudeExecutorPrepareRequestAuthMigratesFiveDevicesToOne(t *testing.T) {
	legacy := []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"1111111111111111111111111111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222222222222222222222222222",
		"3333333333333333333333333333333333333333333333333333333333333333",
		"4444444444444444444444444444444444444444444444444444444444444444",
	}
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		t.Fatal("profile lookup should not run when account UUID is already present")
		return nil, nil
	}
	auth := &cliproxyauth.Auth{
		ID:         "claude-five-device-credential",
		Attributes: map[string]string{"api_key": "sk-ant-oat-five-device"},
		Metadata: map[string]any{
			"account_uuid":                        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			claudeauth.ClaudeDeviceIDsMetadataKey: legacy,
		},
	}
	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for legacy five-device pool")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	deviceIDs, ok := prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey].([]string)
	if !ok || len(deviceIDs) != 1 || deviceIDs[0] != legacy[0] {
		t.Fatalf("prepared device IDs = %#v, want first legacy device only", prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after single-device migration")
	}
}

func TestClaudeExecutorPrepareRequestAuthIgnoresFreshTimestampWithoutIdentity(t *testing.T) {
	calls := 0
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		calls++
		return nil, fmt.Errorf("profile unavailable")
	}
	const previousCheckedAt = "2999-01-01T00:00:00Z"
	auth := &cliproxyauth.Auth{
		ID:         "claude-profile-unavailable",
		Attributes: map[string]string{"api_key": "sk-ant-oat-profile-unavailable"},
		Metadata: map[string]any{
			"type":                                "claude",
			claudeAccountProfileCheckedAtKey:      previousCheckedAt,
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{"0000000000000000000000000000000000000000000000000000000000000000"},
		},
	}

	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v, want the request to continue without account identity", errPrepare)
	}
	if prepared != auth {
		t.Fatalf("PrepareRequestAuth() auth = %p, want the same auth %p", prepared, auth)
	}
	if calls != 1 {
		t.Fatalf("profile calls = %d, want 1", calls)
	}
	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false after failed profile lookup; lookup must remain retryable")
	}
	if got := claudeauth.ReadMetadataString(&auth.Metadata, claudeAccountProfileCheckedAtKey); got != previousCheckedAt {
		t.Fatalf("profile checked timestamp = %q, want prior value preserved without suppressing retry", got)
	}
	if got := claudeauth.ReadMetadataString(&auth.Metadata, "account_uuid"); got != "" {
		t.Fatalf("account_uuid = %q, want it left empty so a later selection retries the lookup", got)
	}
}

// A failed profile lookup says nothing about the access token. The request must still
// reach Messages with the caller's identity untouched, and Messages decides: a valid
// token succeeds, an invalid one comes back as the upstream 401.
func TestClaudeExecutorProfileFailureStillLetsMessagesDecideAuthentication(t *testing.T) {
	const callerUserID = "user_caller-account_account_caller-session_session_caller-device"
	testCases := []struct {
		name       string
		profileErr error
		status     int
	}{
		{name: "profile 401", profileErr: statusErr{code: http.StatusUnauthorized, msg: "profile unauthorized"}, status: http.StatusOK},
		{name: "profile 503", profileErr: statusErr{code: http.StatusServiceUnavailable, msg: "profile unavailable"}, status: http.StatusServiceUnavailable},
		{name: "profile transport failure", profileErr: errors.New("profile endpoint unreachable"), status: http.StatusOK},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messagesCalls := 0
			receivedPath := ""
			receivedUserID := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				messagesCalls++
				receivedPath = r.URL.Path
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read Messages request: %v", errRead)
					return
				}
				receivedUserID = ojson.GetBytesNoCopy(body, "metadata.user_id").String()
				if testCase.status != http.StatusOK {
					w.WriteHeader(testCase.status)
					_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"mock unauthorized"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg_mock","type":"message","role":"assistant","model":"claude-sonnet-5","content":[{"type":"text","text":"mock ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
			}))
			defer server.Close()

			executor := NewClaudeExecutor(&config.Config{})
			executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
				return nil, testCase.profileErr
			}
			auth := &cliproxyauth.Auth{
				Provider:   "claude",
				Attributes: map[string]string{"api_key": "sk-ant-oat-profile-failure", "base_url": server.URL},
				Metadata:   map[string]any{claudeauth.ClaudeDeviceIDsMetadataKey: []string{"0000000000000000000000000000000000000000000000000000000000000000"}},
			}
			prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
			if errPrepare != nil || prepared != auth {
				t.Fatalf("PrepareRequestAuth() = (%#v, %v), want original auth and no error", prepared, errPrepare)
			}
			resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-5",
				Payload: []byte(`{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":"` + callerUserID + `"}}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})

			if messagesCalls != 1 {
				t.Fatalf("Messages calls = %d, want 1 (path %q)", messagesCalls, receivedPath)
			}
			if receivedUserID != callerUserID {
				t.Fatalf("metadata.user_id sent upstream = %q, want the caller's %q", receivedUserID, callerUserID)
			}
			if testCase.status != http.StatusOK {
				var status interface{ StatusCode() int }
				if !errors.As(errExecute, &status) || status.StatusCode() != testCase.status {
					t.Fatalf("Execute() error = %T %v, want upstream %d", errExecute, errExecute, testCase.status)
				}
				return
			}
			if errExecute != nil {
				t.Fatalf("Execute() error = %v, want Messages success", errExecute)
			}
			if !strings.Contains(string(resp.Payload), "mock ok") {
				t.Fatalf("response payload = %s, want mock success", resp.Payload)
			}
		})
	}
}

func TestClaudeExecutorPrepareRequestAuthSetupTokenBypassesProfile(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		t.Fatal("profile fetcher should NOT be called for setup-tokens")
		return nil, nil
	}
	auth := &cliproxyauth.Auth{
		ID: "claude-setuptoken.json",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat01-test-setup-token-value",
		},
		Metadata: map[string]any{
			"type":   "claude",
			"scopes": "user:inference user:ccr_inference user:file_upload",
		},
	}

	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for missing setup-token identity")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	if prepared == nil {
		t.Fatal("prepared auth is nil")
	}
	accountUUID := claudeauth.ReadMetadataString(&prepared.Metadata, "account_uuid")
	if accountUUID == "" {
		t.Fatal("account_uuid is empty after setup-token preparation")
	}
	deviceIDs := claudeauth.NormalizeDeviceIDPool(prepared.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	if len(deviceIDs) != 1 {
		t.Fatalf("device pool length = %d, want 1", len(deviceIDs))
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after setup-token identity was populated")
	}
}

func TestClaudeExecutorPrepareRequestAuth403ScopeFallback(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	fetchCalls := 0
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		fetchCalls++
		return nil, fmt.Errorf("fetch Claude OAuth profile failed with status 403: permission_error: OAuth token does not meet scope requirement any_of(user:profile, user:office)")
	}
	auth := &cliproxyauth.Auth{
		ID: "claude-scope-restricted-credential",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat01-scope-restricted",
		},
		Metadata: map[string]any{
			"type":          "claude",
			"refresh_token": "dummy-refresh-token",
		},
	}

	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for missing identity")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() with 403 error = %v, want fallback success", errPrepare)
	}
	if prepared == nil {
		t.Fatal("prepared auth is nil")
	}
	if fetchCalls != 1 {
		t.Fatalf("fetchCalls = %d, want 1", fetchCalls)
	}
	accountUUID := claudeauth.ReadMetadataString(&prepared.Metadata, "account_uuid")
	if accountUUID == "" {
		t.Fatal("account_uuid is empty after 403 fallback")
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after 403 identity was populated")
	}
}

func TestClaudeExecutorPrepareRequestAuthSkipAccountProfileConfig(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		t.Fatal("profile fetcher should NOT be called when skip_account_profile is true")
		return nil, nil
	}
	auth := &cliproxyauth.Auth{
		ID: "claude-skip-profile.json",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat01-skip-profile",
		},
		Metadata: map[string]any{
			"type":                 "claude",
			"skip_account_profile": true,
		},
	}

	if !executor.ShouldPrepareRequestAuth(auth) {
		t.Fatal("ShouldPrepareRequestAuth() = false for missing identity")
	}
	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	if prepared == nil {
		t.Fatal("prepared auth is nil")
	}
	accountUUID := claudeauth.ReadMetadataString(&prepared.Metadata, "account_uuid")
	if accountUUID == "" {
		t.Fatal("account_uuid is empty after skip_account_profile preparation")
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after identity was populated")
	}
}

func TestClaudeExecutorPrepareRequestAuthEmptyAccountUUIDInProfileFallback(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	fetchCalls := 0
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		fetchCalls++
		return &claudeauth.OAuthProfile{}, nil
	}
	auth := &cliproxyauth.Auth{
		ID: "claude-empty-uuid-in-profile",
		Attributes: map[string]string{
			"api_key": "sk-ant-oat01-empty-uuid",
		},
		Metadata: map[string]any{
			"type": "claude",
		},
	}

	prepared, errPrepare := executor.PrepareRequestAuth(context.Background(), auth)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v, want fallback on empty UUID", errPrepare)
	}
	if prepared == nil {
		t.Fatal("prepared auth is nil")
	}
	if fetchCalls != 1 {
		t.Fatalf("fetchCalls = %d, want 1", fetchCalls)
	}
	accountUUID := claudeauth.ReadMetadataString(&prepared.Metadata, "account_uuid")
	if accountUUID == "" {
		t.Fatal("account_uuid is empty after fallback")
	}
	if executor.ShouldPrepareRequestAuth(prepared) {
		t.Fatal("ShouldPrepareRequestAuth() = true after identity was populated")
	}
}

func TestClaudeExecutorRefreshSyncsAndClearsPlanMetadata(t *testing.T) {
	t.Run("authoritative profile downgrade clears stale rate_limit_tier", func(t *testing.T) {
		executor := NewClaudeExecutor(&config.Config{})
		executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
			return &claudeauth.ClaudeTokenData{
				AccessToken:      "new-access",
				RefreshToken:     "new-refresh",
				Email:            "user@example.com",
				AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
				OrganizationName: "Example Org",
				OrganizationType: "claude_pro",
				RateLimitTier:    "",
				ProfileResolved:  true,
				Expire:           "2099-01-01T00:00:00Z",
			}, nil
		}
		origStorage := &claudeauth.ClaudeTokenStorage{
			OrganizationType: "claude_max",
			RateLimitTier:    "default_claude_max_20x",
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-downgrade",
			Provider: "claude",
			Storage:  origStorage,
			Attributes: map[string]string{
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
			Metadata: map[string]any{
				"type":              "claude",
				"refresh_token":     "old-refresh",
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
		}

		refreshed, errRefresh := executor.Refresh(context.Background(), auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if got := refreshed.Metadata["organization_type"]; got != "claude_pro" {
			t.Fatalf("Metadata[organization_type] = %#v, want claude_pro", got)
		}
		if got, exists := refreshed.Metadata["rate_limit_tier"]; exists {
			t.Fatalf("Metadata[rate_limit_tier] = %#v, want deleted after authoritative profile omitted it", got)
		}
		if got := refreshed.Attributes["organization_type"]; got != "claude_pro" {
			t.Fatalf("Attributes[organization_type] = %q, want claude_pro", got)
		}
		if got, exists := refreshed.Attributes["rate_limit_tier"]; exists {
			t.Fatalf("Attributes[rate_limit_tier] = %q, want deleted", got)
		}
		updatedStorage, okStorage := refreshed.Storage.(*claudeauth.ClaudeTokenStorage)
		if !okStorage || updatedStorage == nil {
			t.Fatalf("refreshed.Storage = %T, want *claudeauth.ClaudeTokenStorage", refreshed.Storage)
		}
		if updatedStorage.OrganizationType != "claude_pro" || updatedStorage.RateLimitTier != "" {
			t.Fatalf("updatedStorage plan = %q/%q, want claude_pro/empty", updatedStorage.OrganizationType, updatedStorage.RateLimitTier)
		}
		if origStorage.OrganizationType != "claude_max" || origStorage.RateLimitTier != "default_claude_max_20x" {
			t.Fatalf("origStorage was mutated in place: %#v", origStorage)
		}
	})

	t.Run("transient profile failure preserves cached plan metadata", func(t *testing.T) {
		executor := NewClaudeExecutor(&config.Config{})
		executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
			return &claudeauth.ClaudeTokenData{
				AccessToken:     "new-access",
				RefreshToken:    "new-refresh",
				ProfileResolved: false,
				Expire:          "2099-01-01T00:00:00Z",
			}, nil
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-profile-fail",
			Provider: "claude",
			Metadata: map[string]any{
				"type":              "claude",
				"refresh_token":     "old-refresh",
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
		}

		refreshed, errRefresh := executor.Refresh(context.Background(), auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if refreshed.Metadata["organization_type"] != "claude_max" || refreshed.Metadata["rate_limit_tier"] != "default_claude_max_20x" {
			t.Fatalf("cached plan metadata was not preserved on profile failure: %#v", refreshed.Metadata)
		}
	})

	t.Run("token response plan updates when profile lookup fails", func(t *testing.T) {
		executor := NewClaudeExecutor(&config.Config{})
		executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
			return &claudeauth.ClaudeTokenData{
				AccessToken:      "new-access",
				RefreshToken:     "new-refresh",
				OrganizationType: "claude_pro",
				RateLimitTier:    "default_claude_pro",
				ProfileResolved:  false,
				Expire:           "2099-01-01T00:00:00Z",
			}, nil
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-token-fallback",
			Provider: "claude",
			Metadata: map[string]any{
				"type":              "claude",
				"refresh_token":     "old-refresh",
				"organization_type": "claude_max",
				"rate_limit_tier":   "default_claude_max_20x",
			},
		}

		refreshed, errRefresh := executor.Refresh(context.Background(), auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if refreshed.Metadata["organization_type"] != "claude_pro" || refreshed.Metadata["rate_limit_tier"] != "default_claude_pro" {
			t.Fatalf("token response plan metadata was not applied: %#v", refreshed.Metadata)
		}
	})
}
