package auth

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type recordingSIWCExecutor struct {
	id        string
	onExecute func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	onStream  func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

func (e *recordingSIWCExecutor) Identifier() string { return e.id }

func (e *recordingSIWCExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.onExecute != nil {
		return e.onExecute(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *recordingSIWCExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if e.onStream != nil {
		return e.onStream(ctx, auth, req, opts)
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *recordingSIWCExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *recordingSIWCExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *recordingSIWCExecutor) HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error) {
	return nil, nil
}

func registerTestCodexModels(t *testing.T, authID string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "codex", []*registry.ModelInfo{
		{ID: "gpt-5.4"},
		{ID: "gpt-image-2.6"},
	})
	t.Cleanup(func() {
		reg.UnregisterClient(authID)
	})
}

func TestManagerExecuteOpenAIImageSelectsOuterTrackWhenSIWCExpiredOrRejected(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)
	past := now.Add(-2 * time.Hour).Format(time.RFC3339)

	manager := NewManager(nil, nil, nil)
	var pickedAuthID string
	var wasSIWCForReq bool
	manager.RegisterExecutor(&recordingSIWCExecutor{
		id: "codex",
		onExecute: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			pickedAuthID = auth.ID
			wasSIWCForReq = IsCodexUseSIWCForRequest(ctx, auth, opts.Headers)
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	auth := &Auth{
		ID:                  "codex-siwc-expired-outer-valid",
		Provider:            "codex",
		Status:              StatusActive,
		RejectedAccessToken: "",
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-valid-token",
			"expired":      future,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-expired-token",
				"expired":      past,
			},
		},
	}
	auth.RejectedSIWCAccessToken = "siwc-expired-token"

	registerTestCodexModels(t, auth.ID)
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	// 1. Default (non-Codex, non-image) request must see this auth as blocked because SIWC is expired/rejected.
	_, errNonImage := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","input":"hi"}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-response"),
		Headers:      http.Header{"User-Agent": []string{"Python-urllib/3.14"}},
	})
	if errNonImage == nil {
		t.Fatal("expected non-Codex non-image request to fail when SIWC token is expired/rejected")
	}

	// 2. OpenAI image request with non-Codex UA must succeed because it uses the outer credential track.
	_, errImage := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
		Model:   "gpt-image-2.6",
		Payload: []byte(`{"model":"gpt-image-2.6","prompt":"a cat"}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Headers:      http.Header{"User-Agent": []string{"Python-urllib/3.14"}},
		Metadata:     map[string]any{"request_path": "/v1/images/generations"},
	})
	if errImage != nil {
		t.Fatalf("expected OpenAI image request to select outer-valid auth despite expired SIWC, got error: %v", errImage)
	}
	if pickedAuthID != auth.ID {
		t.Fatalf("pickedAuthID = %q, want %q", pickedAuthID, auth.ID)
	}
	if wasSIWCForReq {
		t.Fatal("IsCodexUseSIWCForRequest was true during image execution, want false")
	}
}

func TestManagerExecuteOpenAIImageBlocksWhenOuterExpiredEvenIfSIWCValid(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)
	past := now.Add(-2 * time.Hour).Format(time.RFC3339)

	manager := NewManager(nil, nil, nil)
	var pickedAuthID string
	manager.RegisterExecutor(&recordingSIWCExecutor{
		id: "codex",
		onExecute: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			pickedAuthID = auth.ID
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	// Auth 1: outer token is expired, SIWC token is valid.
	authOuterExpired := &Auth{
		ID:       "codex-1-outer-expired",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-expired-token",
			"expired":      past,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-valid-token",
				"expired":      future,
			},
		},
	}
	// Auth 2: outer token is valid, SIWC token is valid.
	authOuterValid := &Auth{
		ID:       "codex-2-outer-valid",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-valid-token-2",
			"expired":      future,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-valid-token-2",
				"expired":      future,
			},
		},
	}

	registerTestCodexModels(t, authOuterExpired.ID)
	registerTestCodexModels(t, authOuterValid.ID)
	if _, err := manager.Register(context.Background(), authOuterExpired); err != nil {
		t.Fatalf("Register authOuterExpired error: %v", err)
	}
	if _, err := manager.Register(context.Background(), authOuterValid); err != nil {
		t.Fatalf("Register authOuterValid error: %v", err)
	}

	// Image request must skip authOuterExpired and pick authOuterValid.
	_, errImage := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
		Model:   "gpt-image-2.6",
		Payload: []byte(`{"model":"gpt-image-2.6","prompt":"a cat"}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Headers:      http.Header{"User-Agent": []string{"Python-urllib/3.14"}},
		Metadata:     map[string]any{"request_path": "/v1/images/generations"},
	})
	if errImage != nil {
		t.Fatalf("Execute image error: %v", errImage)
	}
	if pickedAuthID != authOuterValid.ID {
		t.Fatalf("pickedAuthID = %q, want %q (authOuterExpired should be skipped for image request)", pickedAuthID, authOuterValid.ID)
	}
}

func TestManagerExecuteStreamOpenAIImage401RejectsOuterTokenNotSIWC(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)

	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(&recordingSIWCExecutor{
		id: "codex",
		onStream: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			ch := make(chan cliproxyexecutor.StreamChunk, 1)
			ch <- cliproxyexecutor.StreamChunk{
				Err: &Error{
					Code:       "unauthorized",
					Message:    "outer token rejected during stream",
					HTTPStatus: http.StatusUnauthorized,
				},
			}
			close(ch)
			return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
		},
	})

	auth := &Auth{
		ID:       "codex-stream-401",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-stream-token",
			"expired":      future,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-stream-token",
				"expired":      future,
			},
		},
	}
	registerTestCodexModels(t, auth.ID)
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register error: %v", err)
	}

	sr, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
		Model:   "gpt-image-2.6",
		Payload: []byte(`{"model":"gpt-image-2.6","prompt":"a cat","stream":true}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai-image"),
		Headers:      http.Header{"User-Agent": []string{"Python-urllib/3.14"}},
		Metadata:     map[string]any{"request_path": "/v1/images/generations"},
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream error: %v", errStream)
	}
	for range sr.Chunks {
	}

	updated, ok := manager.GetByID(auth.ID)
	if !ok || updated == nil {
		t.Fatal("expected auth to remain registered")
	}
	if updated.RejectedAccessToken != "outer-stream-token" {
		t.Fatalf("RejectedAccessToken = %q, want %q", updated.RejectedAccessToken, "outer-stream-token")
	}
	if updated.RejectedSIWCAccessToken != "" {
		t.Fatalf("RejectedSIWCAccessToken = %q, want empty (SIWC token must not be marked rejected on image stream 401)", updated.RejectedSIWCAccessToken)
	}
}

func TestHomeDispatchHeadersSynthesizesCodexUserAgentForImageRequests(t *testing.T) {
	ctx := WithCodexClientRequest(context.Background(), true)
	in := http.Header{"User-Agent": []string{"Python-urllib/3.14"}}
	out := homeDispatchHeaders(ctx, in)
	if got := out.Get("User-Agent"); got != "codex_cli_rs" {
		t.Fatalf("homeDispatchHeaders User-Agent = %q, want codex_cli_rs", got)
	}
	if got := in.Get("User-Agent"); got != "Python-urllib/3.14" {
		t.Fatalf("original headers mutated: User-Agent = %q", got)
	}
}

func TestIsCodexClientUserAgentRecognizesCodexACPAndBypassesSIWC(t *testing.T) {
	const fullACPUA = "@agentclientprotocol/codex-acp/0.166.0 (Mac OS 27.2.0; arm64) unknown (@agentclientprotocol/codex-acp; 2.6.0)"

	cases := []struct {
		name      string
		userAgent string
		wantCodex bool
	}{
		{name: "full codex-acp UA", userAgent: fullACPUA, wantCodex: true},
		{name: "bare codex-acp prefix", userAgent: "codex-acp/0.166.0", wantCodex: true},
		{name: "underscore codex_acp variant", userAgent: "codex_acp/0.166.0", wantCodex: true},
		{name: "case-insensitive codex-acp", userAgent: "@AgentClientProtocol/Codex-ACP/0.166.0", wantCodex: true},
		{name: "non-codex curl", userAgent: "curl/8.7.1", wantCodex: false},
		{name: "empty UA", userAgent: "", wantCodex: false},
	}

	auth := &Auth{
		ID:       "codex-siwc-acp-test",
		Provider: "codex",
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-token",
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-token",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCodexClientUserAgent(tc.userAgent); got != tc.wantCodex {
				t.Fatalf("IsCodexClientUserAgent(%q) = %v, want %v", tc.userAgent, got, tc.wantCodex)
			}
			headers := http.Header{
				"User-Agent": []string{tc.userAgent},
				"Originator": []string{"@agentclientprotocol/codex-acp"},
			}
			wantUseSIWC := !tc.wantCodex
			if got := IsCodexUseSIWCForRequest(context.Background(), auth, headers); got != wantUseSIWC {
				t.Fatalf("IsCodexUseSIWCForRequest(%q) = %v, want %v", tc.userAgent, got, wantUseSIWC)
			}
		})
	}
}

func TestIsCodexClientUserAgentRecognizesCodexVSCodeAndBypassesSIWC(t *testing.T) {
	const versionedVSCodeUA = "codex_vscode/0.180.0-alpha.5.1"
	const fullVSCodeUA = "codex_vscode/0.180.0-alpha.5.1 (Mac OS 26.5.2; arm64) vscode/1.111.0 (codex_vscode; 0.180.0-alpha.5.1)"

	cases := []struct {
		name      string
		userAgent string
		wantCodex bool
	}{
		{name: "versioned codex_vscode UA", userAgent: versionedVSCodeUA, wantCodex: true},
		{name: "full codex_vscode UA", userAgent: fullVSCodeUA, wantCodex: true},
		{name: "bare codex_vscode product", userAgent: "codex_vscode", wantCodex: true},
		{name: "case-insensitive trimmed codex_vscode", userAgent: "  Codex_VSCode/0.180.0  ", wantCodex: true},
		{name: "space boundary codex_vscode", userAgent: "codex_vscode (Ubuntu 22.4.0; x86_64)", wantCodex: true},
		{name: "tab boundary codex_vscode", userAgent: "codex_vscode\t(Ubuntu 22.4.0; x86_64)", wantCodex: true},
		{name: "unrelated underscore suffix proxy", userAgent: "codex_vscode_proxy/1", wantCodex: false},
		{name: "unrelated hyphen suffix proxy", userAgent: "codex_vscode-proxy/1", wantCodex: false},
		{name: "unrelated prefix before codex_vscode", userAgent: "my_codex_vscode/0.180.0", wantCodex: false},
		{name: "codex_vscode not leading product", userAgent: "proxy codex_vscode/0.180.0", wantCodex: false},
		{name: "other client", userAgent: "other/1", wantCodex: false},
		{name: "empty UA", userAgent: "", wantCodex: false},
	}

	auth := &Auth{
		ID:       "codex-siwc-vscode-test",
		Provider: "codex",
		Attributes: map[string]string{
			"use_siwc": "true",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-token",
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-token",
			},
		},
	}
	extraCtx := WithCodexExtraUserAgents(context.Background(), []string{"codex_vscode"})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCodexClientUserAgent(tc.userAgent); got != tc.wantCodex {
				t.Fatalf("IsCodexClientUserAgent(%q) = %v, want %v", tc.userAgent, got, tc.wantCodex)
			}
			headers := http.Header{
				"User-Agent": []string{tc.userAgent},
				"Originator": []string{"codex_vscode"},
			}
			wantUseSIWC := !tc.wantCodex
			if got := IsCodexUseSIWCForRequest(context.Background(), auth, headers); got != wantUseSIWC {
				t.Fatalf("IsCodexUseSIWCForRequest(default, %q) = %v, want %v", tc.userAgent, got, wantUseSIWC)
			}
			if got := IsCodexUseSIWCForRequest(extraCtx, auth, headers); got != wantUseSIWC {
				t.Fatalf("IsCodexUseSIWCForRequest(extra, %q) = %v, want %v", tc.userAgent, got, wantUseSIWC)
			}
		})
	}

	dispatchIn := http.Header{"User-Agent": []string{versionedVSCodeUA}}
	dispatchOut := homeDispatchHeaders(context.Background(), dispatchIn)
	if got := dispatchOut.Get("User-Agent"); got != versionedVSCodeUA {
		t.Fatalf("homeDispatchHeaders User-Agent = %q, want %q", got, versionedVSCodeUA)
	}
}

func TestManagerExecuteCodexExtraUserAgentsBypassSIWC(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)

	cfg, errParse := internalconfig.ParseConfigBytes([]byte("client:\n  codex:\n    extra-user-agents:\n      - orca_desktop\n"))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes error: %v", errParse)
	}

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	var lastUseSIWC bool
	manager.RegisterExecutor(&recordingSIWCExecutor{
		id: "codex",
		onExecute: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			lastUseSIWC = IsCodexUseSIWCForRequest(ctx, auth, opts.Headers)
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	auth := &Auth{
		ID:       "codex-siwc-extra-ua-test",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-token",
			"expired":      future,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-token",
				"expired":      future,
			},
		},
	}
	registerTestCodexModels(t, auth.ID)
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register error: %v", errReg)
	}

	cases := []struct {
		name        string
		userAgent   string
		wantUseSIWC bool
	}{
		{name: "configured orca_desktop bypasses SIWC", userAgent: "orca_desktop/0.177.3 (Mac OS 27.2.0; arm64) unknown (orca_desktop; 0.0.0)", wantUseSIWC: false},
		{name: "built-in codex_cli_rs always bypasses SIWC", userAgent: "codex_cli_rs/0.177.3", wantUseSIWC: false},
		{name: "unconfigured client still uses SIWC", userAgent: "curl/8.7.1", wantUseSIWC: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
				Model:   "gpt-5.4",
				Payload: []byte(`{"model":"gpt-5.4","input":"hi"}`),
			}, cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString("openai-response"),
				Headers:      http.Header{"User-Agent": []string{tc.userAgent}},
			})
			if errExec != nil {
				t.Fatalf("Execute error: %v", errExec)
			}
			if lastUseSIWC != tc.wantUseSIWC {
				t.Fatalf("IsCodexUseSIWCForRequest(%q) = %v, want %v", tc.userAgent, lastUseSIWC, tc.wantUseSIWC)
			}
		})
	}

	// Verify homeDispatchHeaders synthesizes codex_cli_rs for configured extra UA clients
	// so remote Home workers also recognize the request as a Codex client.
	extraCtx := WithCodexExtraUserAgents(context.Background(), cfg.Client.Codex.ExtraUserAgents)
	extraHeaders := http.Header{"User-Agent": []string{"orca_desktop/0.177.3 (Mac OS 27.2.0; arm64) unknown (orca_desktop; 0.0.0)"}}
	extraCtx = WithCodexClientRequest(extraCtx, IsCodexClientRequest(extraCtx, extraHeaders))
	dispatched := homeDispatchHeaders(extraCtx, extraHeaders)
	if got := dispatched.Get("User-Agent"); got != "codex_cli_rs" {
		t.Fatalf("homeDispatchHeaders User-Agent for extra UA = %q, want codex_cli_rs", got)
	}
	if !IsCodexClientUserAgent("orca_desktop/0.177.3", "orca_desktop") {
		t.Fatal("IsCodexClientUserAgent did not match configured extra UA")
	}
	if !IsCodexClientUserAgent("codex_cli_rs/0.177.3", "orca_desktop") {
		t.Fatal("IsCodexClientUserAgent lost built-in Codex UA support when extra UAs are configured")
	}
}

func TestCodexExtraUserAgentsFromContextReturnsImmutableCopy(t *testing.T) {
	ctx := WithCodexExtraUserAgents(context.Background(), []string{"orca_desktop", "T3 Code/"})
	got := CodexExtraUserAgentsFromContext(ctx)
	if !slices.Equal(got, []string{"orca_desktop", "T3 Code/"}) {
		t.Fatalf("CodexExtraUserAgentsFromContext = %#v, want [orca_desktop T3 Code/]", got)
	}
	got[0] = "mutated"
	again := CodexExtraUserAgentsFromContext(ctx)
	if !slices.Equal(again, []string{"orca_desktop", "T3 Code/"}) {
		t.Fatalf("mutating returned slice modified context snapshot: %#v", again)
	}
	emptyCtx := WithCodexExtraUserAgents(context.Background(), nil)
	preserved := WithCodexExtraUserAgentsIfUnset(emptyCtx, []string{"orca_desktop"})
	if gotEmpty := CodexExtraUserAgentsFromContext(preserved); len(gotEmpty) != 0 {
		t.Fatalf("WithCodexExtraUserAgentsIfUnset overwrote explicit empty snapshot: %#v", gotEmpty)
	}
}

type headerRecordingHomeDispatcher struct {
	auths   []Auth
	headers []http.Header
}

func (*headerRecordingHomeDispatcher) HeartbeatOK() bool { return true }

func (d *headerRecordingHomeDispatcher) RPopAuth(_ context.Context, _ string, _ string, headers http.Header, count int) ([]byte, error) {
	d.headers = append(d.headers, headers.Clone())
	if count < 1 || count > len(d.auths) {
		return nil, home.ErrAuthNotFound
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: d.auths[count-1]})
}

func (d *headerRecordingHomeDispatcher) RPopAuthWithPolicy(ctx context.Context, model string, sessionID string, headers http.Header, count int, _ string) ([]byte, error) {
	return d.RPopAuth(ctx, model, sessionID, headers, count)
}

func (*headerRecordingHomeDispatcher) AbortAmbiguousDispatch() {}

func TestStandaloneSelectionHonorsConfiguredCodexExtraUserAgents(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)
	past := now.Add(-2 * time.Hour).Format(time.RFC3339)

	cfg := &internalconfig.Config{
		SDKConfig: internalconfig.SDKConfig{
			Client: internalconfig.ClientConfig{
				Codex: internalconfig.CodexClientConfig{
					ExtraUserAgents: []string{"orca_desktop"},
				},
			},
		},
	}

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(&recordingSIWCExecutor{id: "codex"})

	auth := &Auth{
		ID:       "codex-standalone-select-extra-ua",
		Provider: "codex",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeCodexAlphaSearch: "true",
		},
		Metadata: map[string]any{
			"type":         "codex",
			"access_token": "outer-valid-token",
			"expired":      future,
			"use_siwc":     true,
			"siwc": map[string]any{
				"access_token": "siwc-expired-token",
				"expired":      past,
			},
		},
	}
	registerTestCodexModels(t, auth.ID)
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	orcaOpts := cliproxyexecutor.Options{
		Headers: http.Header{"User-Agent": []string{"orca_desktop/0.177.3 (Mac OS 27.2.0; arm64) unknown (orca_desktop; 0.0.0)"}},
	}
	curlOpts := cliproxyexecutor.Options{
		Headers: http.Header{"User-Agent": []string{"curl/8.7.1"}},
	}

	if selected, errSel := manager.SelectAuth(context.Background(), "codex", "gpt-5.4", orcaOpts); errSel != nil || selected == nil || selected.ID != auth.ID {
		t.Fatalf("SelectAuth(orca) = %v, %v; want %s", selected, errSel, auth.ID)
	}
	if selected, errSel := manager.SelectAuthByKind(context.Background(), "codex", "", AuthKindOAuth, orcaOpts); errSel != nil || selected == nil || selected.ID != auth.ID {
		t.Fatalf("SelectAuthByKind(orca) = %v, %v; want %s", selected, errSel, auth.ID)
	}
	if selected, errSel := manager.SelectAuthWithCredentialPolicy(context.Background(), "codex", "gpt-5.4", CredentialPolicyCodexAlphaSearchV1, orcaOpts); errSel != nil || selected == nil || selected.ID != auth.ID {
		t.Fatalf("SelectAuthWithCredentialPolicy(orca) = %v, %v; want %s", selected, errSel, auth.ID)
	}
	if selected, errSel := manager.SelectAuthByKind(context.Background(), "codex", "", AuthKindOAuth, curlOpts); errSel == nil || selected != nil {
		t.Fatalf("SelectAuthByKind(curl) = %v, %v; want error because SIWC token is expired", selected, errSel)
	}

	// Verify Home standalone selection synthesizes codex_cli_rs User-Agent for configured extra UA
	// without caller pre-attaching WithCodexClientRequest.
	homeDispatcher := &headerRecordingHomeDispatcher{
		auths: []Auth{
			{
				ID:         "home-codex-oauth",
				Provider:   "codex",
				Attributes: map[string]string{AttributeCodexAlphaSearch: "true"},
				Metadata:   map[string]any{"type": "codex", "access_token": "outer-valid-token"},
			},
		},
	}
	homeManager := NewManager(nil, nil, nil)
	homeCfg := &internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
		SDKConfig: internalconfig.SDKConfig{
			Client: internalconfig.ClientConfig{
				Codex: internalconfig.CodexClientConfig{
					ExtraUserAgents: []string{"orca_desktop"},
				},
			},
		},
	}
	homeManager.SetConfig(homeCfg)
	homeReg := executionregistry.New()
	homeManager.PublishHomeDispatch(homeDispatcher, homeReg, 1)
	homeManager.RegisterExecutor(&recordingSIWCExecutor{id: "codex"})

	selKind, errKind := homeManager.SelectHomeAuthByKind(context.Background(), "codex", "gpt-5.4", AuthKindOAuth, orcaOpts)
	if errKind != nil || selKind == nil {
		t.Fatalf("SelectHomeAuthByKind(orca) = %v, %v", selKind, errKind)
	}
	selKind.End("done")

	selPolicy, errPolicy := homeManager.SelectHomeAuthWithCredentialPolicy(context.Background(), "codex", "gpt-5.4", CredentialPolicyCodexAlphaSearchV1, orcaOpts)
	if errPolicy != nil || selPolicy == nil {
		t.Fatalf("SelectHomeAuthWithCredentialPolicy(orca) = %v, %v", selPolicy, errPolicy)
	}
	selPolicy.End("done")

	selCurl, errCurl := homeManager.SelectHomeAuthByKind(context.Background(), "codex", "gpt-5.4", AuthKindOAuth, curlOpts)
	if errCurl != nil || selCurl == nil {
		t.Fatalf("SelectHomeAuthByKind(curl) = %v, %v", selCurl, errCurl)
	}
	selCurl.End("done")

	if len(homeDispatcher.headers) != 3 {
		t.Fatalf("recorded home dispatch header count = %d, want 3", len(homeDispatcher.headers))
	}
	if got := homeDispatcher.headers[0].Get("User-Agent"); got != "codex_cli_rs" {
		t.Fatalf("SelectHomeAuthByKind(orca) dispatched User-Agent = %q, want codex_cli_rs", got)
	}
	if got := homeDispatcher.headers[1].Get("User-Agent"); got != "codex_cli_rs" {
		t.Fatalf("SelectHomeAuthWithCredentialPolicy(orca) dispatched User-Agent = %q, want codex_cli_rs", got)
	}
	if got := homeDispatcher.headers[2].Get("User-Agent"); got != "curl/8.7.1" {
		t.Fatalf("SelectHomeAuthByKind(curl) dispatched User-Agent = %q, want curl/8.7.1", got)
	}
}

func TestExecuteStreamKeepsCodexExtraUserAgentsSnapshotAcrossHotReload(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(2 * time.Hour).Format(time.RFC3339)
	orcaUA := "orca_desktop/0.177.3 (Mac OS 27.2.0; arm64) unknown (orca_desktop; 0.0.0)"

	cases := []struct {
		name               string
		initialExtra       []string
		reloadedExtra      []string
		wantRejectedAccess string
		wantRejectedSIWC   string
	}{
		{
			name:               "empty to configured stays on SIWC partition",
			initialExtra:       nil,
			reloadedExtra:      []string{"orca_desktop"},
			wantRejectedAccess: "siwc-stream-token",
			wantRejectedSIWC:   "siwc-stream-token",
		},
		{
			name:               "configured to empty stays on outer partition",
			initialExtra:       []string{"orca_desktop"},
			reloadedExtra:      nil,
			wantRejectedAccess: "outer-stream-token",
			wantRejectedSIWC:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enteredStream := make(chan struct{})
			reloadDone := make(chan struct{})

			manager := NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{
				SDKConfig: internalconfig.SDKConfig{
					Client: internalconfig.ClientConfig{
						Codex: internalconfig.CodexClientConfig{
							ExtraUserAgents: tc.initialExtra,
						},
					},
				},
			})
			manager.RegisterExecutor(&recordingSIWCExecutor{
				id: "codex",
				onStream: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					close(enteredStream)
					<-reloadDone
					ch := make(chan cliproxyexecutor.StreamChunk, 2)
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.created\"}\n\n")}
					ch <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				},
			})

			authID := "codex-hot-reload-" + tc.name
			auth := &Auth{
				ID:       authID,
				Provider: "codex",
				Status:   StatusActive,
				Metadata: map[string]any{
					"type":         "codex",
					"access_token": "outer-stream-token",
					"expired":      future,
					"use_siwc":     true,
					"siwc": map[string]any{
						"access_token": "siwc-stream-token",
						"expired":      future,
					},
				},
			}
			registerTestCodexModels(t, auth.ID)
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			doneReload := make(chan struct{})
			go func() {
				<-enteredStream
				manager.SetConfig(&internalconfig.Config{
					SDKConfig: internalconfig.SDKConfig{
						Client: internalconfig.ClientConfig{
							Codex: internalconfig.CodexClientConfig{
								ExtraUserAgents: tc.reloadedExtra,
							},
						},
					},
				})
				close(reloadDone)
				close(doneReload)
			}()

			streamRes, errStream := manager.ExecuteStream(
				context.Background(),
				[]string{"codex"},
				cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{}`)},
				cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
					Headers:      http.Header{"User-Agent": []string{orcaUA}},
				},
			)
			<-doneReload
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}
			var sawErr error
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					sawErr = chunk.Err
				}
			}
			if sawErr == nil {
				t.Fatal("expected stream 401 error chunk")
			}

			updated, ok := manager.GetByID(auth.ID)
			if !ok || updated == nil {
				t.Fatalf("GetByID(%q) missing", auth.ID)
			}
			if updated.RejectedAccessToken != tc.wantRejectedAccess {
				t.Fatalf("RejectedAccessToken = %q, want %q", updated.RejectedAccessToken, tc.wantRejectedAccess)
			}
			if updated.RejectedSIWCAccessToken != tc.wantRejectedSIWC {
				t.Fatalf("RejectedSIWCAccessToken = %q, want %q", updated.RejectedSIWCAccessToken, tc.wantRejectedSIWC)
			}
		})
	}

	// Verify that when a request already has a snapshotted ExtraUserAgents list and
	// initial false decision (e.g. original User-Agent was non-Codex), rewriting
	// opts.Headers to a configured extra UA still keeps stream 401 token rejection
	// aligned with the outer partition selected by the executor.
	t.Run("rewritten header aligns stream 401 rejection with outer partition", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		manager.SetConfig(&internalconfig.Config{
			SDKConfig: internalconfig.SDKConfig{
				Client: internalconfig.ClientConfig{
					Codex: internalconfig.CodexClientConfig{
						ExtraUserAgents: []string{"orca_desktop"},
					},
				},
			},
		})
		var executorSawSIWC bool
		manager.RegisterExecutor(&recordingSIWCExecutor{
			id: "codex",
			onStream: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				executorSawSIWC = IsCodexUseSIWCForRequest(ctx, auth, opts.Headers)
				ch := make(chan cliproxyexecutor.StreamChunk, 2)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.created\"}\n\n")}
				ch <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}}
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		})

		auth := &Auth{
			ID:       "codex-rewritten-header-extra-ua",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":         "codex",
				"access_token": "outer-rewritten-token",
				"expired":      future,
				"use_siwc":     true,
				"siwc": map[string]any{
					"access_token": "siwc-rewritten-token",
					"expired":      future,
				},
			},
		}
		registerTestCodexModels(t, auth.ID)
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		baseCtx := WithCodexExtraUserAgents(context.Background(), []string{"orca_desktop"})
		baseCtx = WithCodexClientRequest(baseCtx, false)
		streamRes, errStream := manager.ExecuteStream(
			baseCtx,
			[]string{"codex"},
			cliproxyexecutor.Request{Model: "gpt-5.4", Payload: []byte(`{}`)},
			cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
				Headers:      http.Header{"User-Agent": []string{orcaUA}},
			},
		)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}
		if executorSawSIWC {
			t.Fatal("executor saw SIWC = true for rewritten configured extra UA, want false")
		}
		updated, ok := manager.GetByID(auth.ID)
		if !ok || updated == nil {
			t.Fatalf("GetByID(%q) missing", auth.ID)
		}
		if updated.RejectedAccessToken != "outer-rewritten-token" {
			t.Fatalf("RejectedAccessToken = %q, want outer-rewritten-token", updated.RejectedAccessToken)
		}
		if updated.RejectedSIWCAccessToken != "" {
			t.Fatalf("RejectedSIWCAccessToken = %q, want empty", updated.RejectedSIWCAccessToken)
		}
	})
}
