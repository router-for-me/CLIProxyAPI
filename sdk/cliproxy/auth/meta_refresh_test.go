package auth

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestMetaDCARefreshCredentialIsProviderScoped(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth *Auth
		want bool
	}{
		{"meta", &Auth{Provider: "meta", Metadata: map[string]any{"dca_token": "dca:valid"}}, true},
		{"meta attributes", &Auth{Provider: "meta", Attributes: map[string]string{"dca_token": "dca:valid"}}, true},
		{"non-meta", &Auth{Provider: "codex", Metadata: map[string]any{"dca_token": "dca:valid"}}, false},
		{"empty", &Auth{Provider: "meta", Metadata: map[string]any{"dca_token": " "}}, false},
		{"existing oauth", &Auth{Provider: "codex", Metadata: map[string]any{"refresh_token": "refresh"}}, true},
		{"explicit apikey metadata with refresh token", &Auth{Provider: "kimi", Metadata: map[string]any{"auth_kind": "apikey", "refresh_token": "refresh"}}, false},
		{"explicit apikey attribute with refresh token", &Auth{Provider: "copilot", Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}, Metadata: map[string]any{"refresh_token": "refresh"}}, false},
		{"explicit apikey meta with dca token", &Auth{Provider: "meta", Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}, Metadata: map[string]any{"dca_token": "dca:valid"}}, false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := authHasRefreshCredential(tc.auth); got != tc.want {
				t.Fatalf("refresh eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

type apiKeyGuardRefreshExecutor struct {
	id    string
	calls atomic.Int32
}

func (e *apiKeyGuardRefreshExecutor) Identifier() string { return e.id }
func (e *apiKeyGuardRefreshExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *apiKeyGuardRefreshExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}
func (e *apiKeyGuardRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.calls.Add(1)
	return auth.Clone(), nil
}
func (e *apiKeyGuardRefreshExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *apiKeyGuardRefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestForceRefreshSkipsExplicitAPIKeyCredentials(t *testing.T) {
	m := NewManager(nil, nil, nil)
	kimiExec := &apiKeyGuardRefreshExecutor{id: "kimi"}
	codexExec := &apiKeyGuardRefreshExecutor{id: "codex"}
	m.RegisterExecutor(kimiExec)
	m.RegisterExecutor(codexExec)

	apiKeyAuth := &Auth{
		ID:         "kimi-static.json",
		Provider:   "kimi",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "kimi",
			"auth_kind":     "apikey",
			"access_token":  "static-token",
			"refresh_token": "stray-refresh-token",
		},
		Runtime: struct{}{},
	}
	siwcAuth := &Auth{
		ID:         "codex-siwc.json",
		Provider:   "codex",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "codex",
			"auth_kind":     "apikey",
			"use_siwc":      true,
			"access_token":  "outer-token",
			"refresh_token": "siwc-refresh-token",
		},
	}
	if _, errReg := m.Register(context.Background(), apiKeyAuth); errReg != nil {
		t.Fatalf("Register(apiKeyAuth) error = %v", errReg)
	}
	if _, errReg := m.Register(context.Background(), siwcAuth); errReg != nil {
		t.Fatalf("Register(siwcAuth) error = %v", errReg)
	}

	if _, errForce := m.ForceRefreshAuth(context.Background(), apiKeyAuth.ID); errForce == nil {
		t.Fatal("ForceRefreshAuth(apikey) succeeded, want error")
	}
	if got := kimiExec.calls.Load(); got != 0 {
		t.Fatalf("ForceRefreshAuth(apikey) called Refresh %d times, want 0", got)
	}

	results := m.ForceRefreshAll(context.Background())
	for _, res := range results {
		if res.ID == apiKeyAuth.ID {
			t.Fatalf("ForceRefreshAll() unexpectedly included apikey credential: %+v", res)
		}
	}
	if got := kimiExec.calls.Load(); got != 0 {
		t.Fatalf("ForceRefreshAll() called apikey Refresh %d times, want 0", got)
	}
	if got := codexExec.calls.Load(); got != 1 {
		t.Fatalf("ForceRefreshAll() called Codex SIWC Refresh %d times, want 1", got)
	}

	// File-backed plugin credential carrying only Attributes["api_key"] (as loaded by FileTokenStore.List)
	// must also be blocked from ForceRefreshAuth and ForceRefreshAll.
	pluginExec := &apiKeyGuardRefreshExecutor{id: "acme"}
	m.RegisterExecutor(pluginExec)
	pluginFileStoreAuth := &Auth{
		ID:       "acme-filestore.json",
		FileName: "acme-filestore.json",
		Provider: "acme",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAPIKey:        "sk-plugin-key",
			AttributePath:          "/auths/acme-filestore.json",
			AttributeSource:        "/auths/acme-filestore.json",
			AttributeSourceBackend: AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":          "acme",
			"refresh_token": "stray-plugin-refresh",
		},
	}
	if _, errReg := m.Register(context.Background(), pluginFileStoreAuth); errReg != nil {
		t.Fatalf("Register(pluginFileStoreAuth) error = %v", errReg)
	}
	if _, errForce := m.ForceRefreshAuth(context.Background(), pluginFileStoreAuth.ID); errForce == nil {
		t.Fatal("ForceRefreshAuth(file-backed plugin api_key) succeeded, want error")
	}
	if authHasRefreshCredential(pluginFileStoreAuth) {
		t.Fatal("authHasRefreshCredential(file-backed plugin api_key) = true, want false")
	}
	results = m.ForceRefreshAll(context.Background())
	for _, res := range results {
		if res.ID == pluginFileStoreAuth.ID {
			t.Fatalf("ForceRefreshAll() unexpectedly included file-backed plugin api_key: %+v", res)
		}
	}
	if got := pluginExec.calls.Load(); got != 0 {
		t.Fatalf("file-backed plugin api_key called Refresh %d times, want 0", got)
	}

	// Non-Codex provider carrying use_siwc=true must NOT override explicit apikey classification.
	nonCodexSIWC := &Auth{
		ID:         "kimi-use-siwc-apikey.json",
		Provider:   "kimi",
		Status:     StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey},
		Metadata: map[string]any{
			"type":          "kimi",
			"auth_kind":     "apikey",
			"use_siwc":      true,
			"refresh_token": "stray-refresh",
		},
	}
	if IsCodexUseSIWC(nonCodexSIWC) {
		t.Fatal("IsCodexUseSIWC(kimi) = true, want false")
	}
	if got := nonCodexSIWC.AuthKind(); got != AuthKindAPIKey {
		t.Fatalf("non-Codex use_siwc AuthKind() = %q, want %q", got, AuthKindAPIKey)
	}
	if authHasRefreshCredential(nonCodexSIWC) {
		t.Fatal("authHasRefreshCredential(non-Codex use_siwc apikey) = true, want false")
	}
}

func TestResolveCodexAPIKeyConfigIgnoresFileBackedAuthWithSharedBaseURL(t *testing.T) {
	cfg := &internalconfig.Config{
		CodexKey: []internalconfig.CodexKey{{
			APIKey:  "sk-config-codex",
			BaseURL: "https://codex.shared.example/v1",
			Models:  []internalconfig.CodexModel{{Name: "upstream-config-model", Alias: "alias-model"}},
		}},
	}
	fileAuth := &Auth{
		ID:       "codex-file.json",
		FileName: "codex-file.json",
		Provider: "codex",
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributePath:          "/auths/codex-file.json",
			AttributeSource:        "/auths/codex-file.json",
			AttributeSourceBackend: AuthSourceFile,
			"base_url":             "https://codex.shared.example/v1",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"auth_kind":    "apikey",
			"access_token": "file-codex-token",
		},
	}
	if entry := resolveCodexAPIKeyConfig(cfg, fileAuth); entry != nil {
		t.Fatalf("resolveCodexAPIKeyConfig(file auth with shared base_url) = %+v, want nil", entry)
	}

	configAuth := &Auth{
		ID:       "codex:0",
		Provider: "codex",
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributeAPIKey:        "sk-config-codex",
			AttributeSource:        "config:codex",
			AttributeSourceBackend: AuthSourceConfig,
			"base_url":             "https://codex.shared.example/v1",
		},
	}
	if entry := resolveCodexAPIKeyConfig(cfg, configAuth); entry == nil || entry.APIKey != "sk-config-codex" {
		t.Fatalf("resolveCodexAPIKeyConfig(config auth) = %+v, want sk-config-codex", entry)
	}
}

type blockingRefreshExecutor struct {
	provider  string
	started   chan struct{}
	release   chan struct{}
	refreshFn func(*Auth) (*Auth, error)
}

func (e *blockingRefreshExecutor) Identifier() string { return e.provider }
func (e *blockingRefreshExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}
func (e *blockingRefreshExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}
func (e *blockingRefreshExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	close(e.started)
	<-e.release
	return e.refreshFn(a)
}
func (e *blockingRefreshExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}
func (e *blockingRefreshExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func TestConcurrentSwitchToAPIKeyDiscardsInFlightOAuthRefresh(t *testing.T) {
	cases := []struct {
		name      string
		refreshFn func(*Auth) (*Auth, error)
	}{
		{
			name: "in-flight success does not overwrite access_token",
			refreshFn: func(a *Auth) (*Auth, error) {
				next := a.Clone()
				next.Metadata["access_token"] = "stale-rotated-oauth-token"
				return next, nil
			},
		},
		{
			name: "in-flight unauthorized failure does not disable or record refresh error",
			refreshFn: func(*Auth) (*Auth, error) {
				return nil, &Error{
					Code:       "invalid_grant",
					Message:    "refresh token invalid",
					HTTPStatus: http.StatusUnauthorized,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &blockingRefreshExecutor{
				provider:  "kimi",
				started:   make(chan struct{}),
				release:   make(chan struct{}),
				refreshFn: tc.refreshFn,
			}
			m := NewManager(nil, nil, nil)
			m.RegisterExecutor(exec)

			initial := &Auth{
				ID:       "kimi-switch.json",
				FileName: "kimi-switch.json",
				Provider: "kimi",
				Status:   StatusActive,
				Attributes: map[string]string{
					AttributeAuthKind: AuthKindOAuth,
					AttributePath:     "/auths/kimi-switch.json",
					AttributeSource:   "/auths/kimi-switch.json",
				},
				Metadata: map[string]any{
					"type":          "kimi",
					"access_token":  "static-token-unchanged",
					"refresh_token": "rt-old",
				},
			}
			if _, errReg := m.Register(context.Background(), initial); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			done := make(chan error, 1)
			go func() {
				_, errForce := m.ForceRefreshAuth(context.Background(), initial.ID)
				done <- errForce
			}()

			<-exec.started

			switched, ok := m.GetByID(initial.ID)
			if !ok || switched == nil {
				t.Fatal("GetByID() missing auth")
			}
			switched.Attributes[AttributeAuthKind] = AuthKindAPIKey
			switched.Metadata["auth_kind"] = AuthKindAPIKey
			if _, errUpd := m.Update(context.Background(), switched); errUpd != nil {
				t.Fatalf("Update(switch to apikey) error = %v", errUpd)
			}

			close(exec.release)
			<-done

			got, ok := m.GetByID(initial.ID)
			if !ok || got == nil {
				t.Fatal("GetByID() missing auth after refresh")
			}
			if got.AuthKind() != AuthKindAPIKey {
				t.Fatalf("AuthKind() = %q, want %q", got.AuthKind(), AuthKindAPIKey)
			}
			if token, _ := got.Metadata["access_token"].(string); token != "static-token-unchanged" {
				t.Fatalf("access_token = %q, want static-token-unchanged", token)
			}
			if got.Disabled || got.Status == StatusDisabled || got.Unavailable || got.RefreshError != nil || got.LastError != nil || got.RefreshFailures != 0 {
				t.Fatalf("auth unexpectedly mutated by stale refresh: disabled=%t status=%v unavailable=%t refreshErr=%v lastErr=%v failures=%d", got.Disabled, got.Status, got.Unavailable, got.RefreshError, got.LastError, got.RefreshFailures)
			}
		})
	}
}

func TestDevinAPIKeyDoesNotScheduleQuotaRevalidationLoop(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	devinAPIKey := &Auth{
		ID:       "devin-apikey.json",
		FileName: "devin-apikey.json",
		Provider: "devin",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAuthKind: AuthKindAPIKey,
			AttributePath:     "/auths/devin-apikey.json",
			AttributeSource:   "/auths/devin-apikey.json",
		},
		Metadata: map[string]any{
			"type":         "devin",
			"auth_kind":    "apikey",
			"access_token": "devin-static-key",
		},
		LastRefreshedAt: now.Add(-time.Hour),
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(2 * time.Hour),
		},
	}

	if at, due := DevinQuotaRevalidateAt(devinAPIKey, now); due || !at.IsZero() {
		t.Fatalf("DevinQuotaRevalidateAt(devin apikey) = (%v, %t), want (zero, false)", at, due)
	}
	check := (RefreshPolicy{}).CredentialCheck(devinAPIKey, now, time.Minute, true, standaloneRefreshCapabilities(devinAPIKey))
	if !check.Next.IsZero() {
		t.Fatalf("CredentialCheck(devin apikey under quota cooldown) = %+v, want zero Next", check)
	}
	m := NewManager(nil, nil, nil)
	if next, ok := m.nextRefreshCheckAt(now, devinAPIKey, time.Minute); ok || !next.IsZero() {
		t.Fatalf("nextRefreshCheckAt(devin apikey) = (%v, %t), want (zero, false)", next, ok)
	}
}

func TestSwitchFromFailedOAuthToAPIKeyClearsStaleRenewalState(t *testing.T) {
	now := time.Now().UTC()
	m := NewManager(nil, nil, nil)

	failedOAuth := &Auth{
		ID:                   "kimi-failed-oauth.json",
		FileName:             "kimi-failed-oauth.json",
		Provider:             "kimi",
		Status:               StatusError,
		Unavailable:          true,
		StatusMessage:        "unauthorized (refresh token invalid)",
		RequiresSignIn:       true,
		RefreshFailures:      3,
		NextRefreshAfter:     now.Add(time.Hour),
		RejectedRefreshToken: "rt-revoked",
		RefreshError: &Error{
			Code:       "invalid_grant",
			Message:    "refresh token revoked",
			HTTPStatus: http.StatusUnauthorized,
		},
		LastError: &Error{
			Code:       "unauthorized",
			Message:    "refresh token revoked",
			HTTPStatus: http.StatusUnauthorized,
		},
		Attributes: map[string]string{
			AttributeAuthKind: AuthKindOAuth,
			AttributePath:     "/auths/kimi-failed-oauth.json",
			AttributeSource:   "/auths/kimi-failed-oauth.json",
		},
		Metadata: map[string]any{
			"type":          "kimi",
			"access_token":  "static-token-unchanged",
			"refresh_token": "rt-revoked",
		},
	}
	if _, errReg := m.Register(context.Background(), failedOAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	switched, ok := m.GetByID(failedOAuth.ID)
	if !ok || switched == nil {
		t.Fatal("GetByID() missing auth")
	}
	switched.Attributes[AttributeAuthKind] = AuthKindAPIKey
	switched.Metadata["auth_kind"] = AuthKindAPIKey
	if _, errUpd := m.Update(context.Background(), switched); errUpd != nil {
		t.Fatalf("Update() error = %v", errUpd)
	}

	got, ok := m.GetByID(failedOAuth.ID)
	if !ok || got == nil {
		t.Fatal("GetByID() missing updated auth")
	}
	if got.AuthKind() != AuthKindAPIKey {
		t.Fatalf("AuthKind() = %q, want apikey", got.AuthKind())
	}
	if got.RequiresSignIn || got.RefreshError != nil || got.RejectedRefreshToken != "" || got.RefreshFailures != 0 || !got.NextRefreshAfter.IsZero() {
		t.Fatalf("stale OAuth renewal state survived switch to apikey: requiresSignIn=%t refreshErr=%v rejectedRT=%q failures=%d nextRefresh=%v",
			got.RequiresSignIn, got.RefreshError, got.RejectedRefreshToken, got.RefreshFailures, got.NextRefreshAfter)
	}
	if got.Unavailable || got.Status != StatusActive || got.LastError != nil {
		t.Fatalf("stale OAuth refresh unavailability survived switch to apikey: unavailable=%t status=%v lastErr=%v", got.Unavailable, got.Status, got.LastError)
	}

	// Verify active Quota cooldown is preserved on an active auth while OAuth renewal state is cleared.
	activeWithQuota := &Auth{
		ID:                   "kimi-active-quota.json",
		FileName:             "kimi-active-quota.json",
		Provider:             "kimi",
		Status:               StatusActive,
		Unavailable:          true,
		RequiresSignIn:       true,
		RejectedRefreshToken: "rt-quota",
		RefreshError:         &Error{Code: "invalid_grant", Message: "revoked", HTTPStatus: http.StatusUnauthorized},
		Quota: QuotaState{
			Exceeded:      true,
			Reason:        "quota",
			NextRecoverAt: now.Add(time.Hour),
		},
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"type": "kimi", "access_token": "tok", "refresh_token": "rt-quota"},
	}
	if _, errReg := m.Register(context.Background(), activeWithQuota); errReg != nil {
		t.Fatalf("Register(activeWithQuota) error = %v", errReg)
	}
	swQuota, _ := m.GetByID(activeWithQuota.ID)
	swQuota.Attributes[AttributeAuthKind] = AuthKindAPIKey
	swQuota.Metadata["auth_kind"] = AuthKindAPIKey
	if _, errUpd := m.Update(context.Background(), swQuota); errUpd != nil {
		t.Fatalf("Update(activeWithQuota) error = %v", errUpd)
	}
	gotQuota, _ := m.GetByID(activeWithQuota.ID)
	if !gotQuota.Quota.Exceeded || !gotQuota.Quota.NextRecoverAt.After(now) {
		t.Fatalf("active Quota cooldown lost: %+v", gotQuota.Quota)
	}
	if gotQuota.RequiresSignIn || gotQuota.RefreshError != nil || gotQuota.RejectedRefreshToken != "" {
		t.Fatalf("stale OAuth renewal state survived on quota-cooled apikey auth: %+v", gotQuota)
	}

	// Verify manual Disabled is preserved while OAuth renewal state is cleared.
	manuallyDisabled := &Auth{
		ID:                   "kimi-disabled.json",
		FileName:             "kimi-disabled.json",
		Provider:             "kimi",
		Disabled:             true,
		Status:               StatusDisabled,
		RequiresSignIn:       true,
		RejectedRefreshToken: "rt-disabled",
		RefreshError:         &Error{Code: "invalid_grant", Message: "revoked", HTTPStatus: http.StatusUnauthorized},
		Attributes:           map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:             map[string]any{"type": "kimi", "access_token": "tok", "refresh_token": "rt-disabled"},
	}
	if _, errReg := m.Register(context.Background(), manuallyDisabled); errReg != nil {
		t.Fatalf("Register(manuallyDisabled) error = %v", errReg)
	}
	swDisabled, _ := m.GetByID(manuallyDisabled.ID)
	swDisabled.Attributes[AttributeAuthKind] = AuthKindAPIKey
	swDisabled.Metadata["auth_kind"] = AuthKindAPIKey
	if _, errUpd := m.Update(context.Background(), swDisabled); errUpd != nil {
		t.Fatalf("Update(manuallyDisabled) error = %v", errUpd)
	}
	gotDisabled, _ := m.GetByID(manuallyDisabled.ID)
	if !gotDisabled.Disabled || gotDisabled.Status != StatusDisabled {
		t.Fatalf("manual Disabled lost: disabled=%t status=%v", gotDisabled.Disabled, gotDisabled.Status)
	}
	if gotDisabled.RequiresSignIn || gotDisabled.RefreshError != nil || gotDisabled.RejectedRefreshToken != "" {
		t.Fatalf("stale OAuth renewal state survived on disabled apikey auth: %+v", gotDisabled)
	}
}

func TestConcurrentPrepareDoesNotOverwriteSwitchedAPIKey(t *testing.T) {
	m := NewManager(nil, nil, nil)
	ctx := context.Background()

	initial := &Auth{
		ID:       "meta-prepare-race.json",
		FileName: "meta-prepare-race.json",
		Provider: "meta",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindOAuth,
			AttributeSourceBackend: AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "meta",
			"dca_token":    "dca:original",
			"access_token": "old-minted",
		},
	}
	registered, errReg := m.Register(ctx, initial)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	base := registered.Clone()

	// Switch the credential to apikey with a static key while a DCA prepare is in flight.
	switched := registered.Clone()
	switched.Attributes[AttributeAuthKind] = AuthKindAPIKey
	switched.Metadata["auth_kind"] = AuthKindAPIKey
	switched.Metadata["access_token"] = "sk-new-static-key"
	if _, errUpd := m.Update(ctx, switched); errUpd != nil {
		t.Fatalf("Update(switch to apikey) error = %v", errUpd)
	}

	// Stale OAuth prepare finishes with a newly minted DCA key and commits via non-strict updateModePrepare.
	prepared := base.Clone()
	prepared.Attributes[AttributeAPIKey] = "sk-stale-minted-dca"
	prepared.Metadata["access_token"] = "sk-stale-minted-dca"
	if _, errPrep := m.UpdatePreparedAuth(ctx, base, prepared); errPrep != nil {
		t.Fatalf("UpdatePreparedAuth() error = %v", errPrep)
	}

	got, ok := m.GetByID(initial.ID)
	if !ok || got == nil {
		t.Fatal("GetByID() missing auth")
	}
	if got.AuthKind() != AuthKindAPIKey {
		t.Fatalf("AuthKind() = %q, want apikey", got.AuthKind())
	}
	if tok, _ := got.Metadata["access_token"].(string); tok != "sk-new-static-key" {
		t.Fatalf("stale prepare overwrote access_token: got %q, want sk-new-static-key", tok)
	}
	if staleKey := got.Attributes[AttributeAPIKey]; staleKey != "" {
		t.Fatalf("stale prepare wrote Attributes[api_key] = %q, want empty", staleKey)
	}
}

func TestResolveAPIKeyConfigIsolatesNonCodexFileBackedAuth(t *testing.T) {
	cfg := &internalconfig.Config{
		XAIKey: []internalconfig.XAIKey{
			{
				APIKey:  "sk-config-xai",
				BaseURL: "https://shared.xai.example/v1",
			},
		},
		MetaKey: []internalconfig.MetaKey{
			{
				APIKey:  "sk-config-meta",
				BaseURL: "https://shared.meta.example/v1",
			},
		},
	}
	xaiFile := &Auth{
		ID:       "xai-file.json",
		FileName: "xai-file.json",
		Provider: "xai",
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributeSource:        "/auths/xai-file.json",
			AttributeSourceBackend: AuthSourceFile,
			"base_url":             "https://shared.xai.example/v1",
		},
		Metadata: map[string]any{"type": "xai", "auth_kind": "apikey", "access_token": "sk-file-xai"},
	}
	if entry := resolveXAIAPIKeyConfig(cfg, xaiFile); entry != nil {
		t.Fatalf("resolveXAIAPIKeyConfig(xai file auth) matched config entry %+v, want nil", entry)
	}
	metaFile := &Auth{
		ID:       "meta-file.json",
		FileName: "meta-file.json",
		Provider: "meta",
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributeSource:        "/auths/meta-file.json",
			AttributeSourceBackend: AuthSourceFile,
			"base_url":             "https://shared.meta.example/v1",
		},
		Metadata: map[string]any{"type": "meta", "auth_kind": "apikey", "access_token": "sk-file-meta"},
	}
	if entry := resolveMetaAPIKeyConfig(cfg, metaFile); entry != nil {
		t.Fatalf("resolveMetaAPIKeyConfig(meta file auth) matched config entry %+v, want nil", entry)
	}
}

func TestAPIKeyMetadataUpdatePreservesInferenceVerifiedAndAdoptedAt(t *testing.T) {
	m := NewManager(nil, nil, nil)
	ctx := context.Background()
	verifiedAt := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	adoptedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	apiKeyAuth := &Auth{
		ID:                      "kimi-verified.json",
		FileName:                "kimi-verified.json",
		Provider:                "kimi",
		Status:                  StatusActive,
		AdoptedAt:               adoptedAt,
		InferenceVerified:       true,
		LastInferenceVerifiedAt: verifiedAt,
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributeSourceBackend: AuthSourceFile,
		},
		Metadata: map[string]any{
			"type":         "kimi",
			"auth_kind":    "apikey",
			"access_token": "sk-unchanged",
			"note":         "before",
		},
	}
	if _, errReg := m.Register(ctx, apiKeyAuth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	updated, ok := m.GetByID(apiKeyAuth.ID)
	if !ok || updated == nil {
		t.Fatal("GetByID() missing auth")
	}
	updated.Metadata["note"] = "after"
	updated.Attributes["note"] = "after"
	if _, errUpd := m.Update(ctx, updated); errUpd != nil {
		t.Fatalf("Update(note only) error = %v", errUpd)
	}

	got, _ := m.GetByID(apiKeyAuth.ID)
	if !got.InferenceVerified || !got.LastInferenceVerifiedAt.Equal(verifiedAt) {
		t.Fatalf("non-credential update wiped InferenceVerified: verified=%t at=%v want=(true, %v)", got.InferenceVerified, got.LastInferenceVerifiedAt, verifiedAt)
	}
	if !got.AdoptedAt.Equal(adoptedAt) {
		t.Fatalf("non-credential update reset AdoptedAt: got %v, want %v", got.AdoptedAt, adoptedAt)
	}
}

func TestMergeExistingAuthMetadataDoesNotInheritStaleAPIKeyKindOntoOAuthLogin(t *testing.T) {
	freshCopilotOAuth := &Auth{
		ID:       "copilot-12345.json",
		FileName: "copilot-12345.json",
		Provider: "copilot",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "copilot",
			"account_id":    "12345",
			"access_token":  "fresh-copilot-tok",
			"refresh_token": "gho_fresh_device_flow",
		},
	}
	MergeExistingAuthMetadata(freshCopilotOAuth, map[string]any{
		"type":      "copilot",
		"auth_kind": "apikey",
		"prefix":    "team",
		"priority":  5,
	})
	if got := freshCopilotOAuth.Metadata["prefix"]; got != "team" {
		t.Fatalf("prefix not preserved: %v", got)
	}
	if freshCopilotOAuth.AuthKind() == AuthKindAPIKey || freshCopilotOAuth.Metadata["auth_kind"] == "apikey" {
		t.Fatalf("fresh OAuth login inherited stale auth_kind=apikey: kind=%q meta=%v", freshCopilotOAuth.AuthKind(), freshCopilotOAuth.Metadata)
	}
}

func TestRuntimeOnlyPluginFileAPIKeyDisallowsForceRefresh(t *testing.T) {
	virtualPluginAPIKey := &Auth{
		ID:       "acme.json#0",
		FileName: "acme.json",
		Provider: "acme",
		Attributes: map[string]string{
			AttributeAuthKind:      "setup_token",
			AttributeAPIKey:        "sk-static-virtual",
			AttributeRuntimeOnly:   "true",
			AttributeSourceBackend: AuthSourceFile,
			AttributePath:          "/auths/acme.json",
		},
		Metadata: map[string]any{
			"type":          "acme",
			"refresh_token": "rt-stale",
		},
	}
	if !authDisallowsRefresh(virtualPluginAPIKey) {
		t.Fatal("authDisallowsRefresh(runtime_only file plugin setup_token+api_key) = false, want true")
	}
}

func TestFileBackedPluginAuthIsolatedFromOpenAICompatConfig(t *testing.T) {
	cfg := &internalconfig.Config{
		OpenAICompatibility: []internalconfig.OpenAICompatibility{
			{
				Name:    "shared-compat",
				BaseURL: "https://config.example/v1",
				Models:  []internalconfig.OpenAICompatibilityModel{{Name: "upstream-model", Alias: "alias-model"}},
			},
		},
	}
	filePluginAuth := &Auth{
		ID:       "plugin-compat.json",
		FileName: "plugin-compat.json",
		Provider: "shared-compat",
		Attributes: map[string]string{
			AttributeAuthKind:      AuthKindAPIKey,
			AttributeSourceBackend: AuthSourceFile,
			AttributePath:          "/auths/plugin-compat.json",
			"compat_name":          "shared-compat",
			"provider_key":         "shared-compat",
		},
	}
	if got := resolveOpenAICompatConfigForAuth(cfg, filePluginAuth, "shared-compat", "shared-compat"); got != nil {
		t.Fatalf("resolveOpenAICompatConfigForAuth(file-backed plugin auth) = %+v, want nil", got)
	}
}
