package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type antigravityContPinTestExecutor struct {
	mu          sync.Mutex
	selectedIDs []string
}

func (e *antigravityContPinTestExecutor) Identifier() string { return "antigravity" }

func (e *antigravityContPinTestExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.selectedIDs = append(e.selectedIDs, auth.ID)
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`)}, nil
}

func (e *antigravityContPinTestExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.selectedIDs = append(e.selectedIDs, auth.ID)
	e.mu.Unlock()
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *antigravityContPinTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *antigravityContPinTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (e *antigravityContPinTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAntigravityContinuationTokenPinsToIssuingCredentialAndFailsWhenUnavailable(t *testing.T) {
	const (
		model = "gemini-cont-pin-test"
		token = "cont-tok-pin-strict-a"
	)
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	exec := &antigravityContPinTestExecutor{}
	m.RegisterExecutor(exec)

	authA := &Auth{ID: "ag-pin-auth-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "ag-pin-auth-b", Provider: "antigravity", Status: StatusActive}
	if _, errReg := m.Register(context.Background(), authA); errReg != nil {
		t.Fatalf("Register authA error: %v", errReg)
	}
	if _, errReg := m.Register(context.Background(), authB); errReg != nil {
		t.Fatalf("Register authB error: %v", errReg)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: model, Type: "antigravity"}})
	reg.RegisterClient(authB.ID, "antigravity", []*registry.ModelInfo{{ID: model, Type: "antigravity"}})
	t.Cleanup(func() {
		reg.UnregisterClient(authA.ID)
		reg.UnregisterClient(authB.ID)
	})

	callerScope := cliproxysession.AntigravityContinuationCallerScope("", map[string]any{
		cliproxyexecutor.CallerScopeMetadataKey: "caller-antigravity-cont-pin",
	})
	cliproxysession.RememberAntigravityContinuationAuth(callerScope, token, authA.ID)

	opts := cliproxyexecutor.Options{
		Stream:       true,
		SourceFormat: sdktranslator.FormatGemini,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-antigravity-cont-pin",
		},
	}
	leg2Req := cliproxyexecutor.Request{
		Model:   model,
		Payload: []byte(`{"continuationToken":"` + token + `"}`),
	}

	for i := 0; i < 3; i++ {
		res, errStream := m.ExecuteStream(context.Background(), []string{"antigravity"}, leg2Req, opts)
		if errStream != nil {
			t.Fatalf("leg2 call %d ExecuteStream error: %v", i+1, errStream)
		}
		for range res.Chunks {
		}
	}
	exec.mu.Lock()
	if len(exec.selectedIDs) != 3 {
		exec.mu.Unlock()
		t.Fatalf("selectedIDs = %v, want 3 calls to %s", exec.selectedIDs, authA.ID)
	}
	for i, id := range exec.selectedIDs {
		if id != authA.ID {
			exec.mu.Unlock()
			t.Fatalf("call %d routed to %q, want strictly pinned %q", i+1, id, authA.ID)
		}
	}
	exec.mu.Unlock()

	disabledA := authA.Clone()
	disabledA.Disabled = true
	disabledA.Status = StatusDisabled
	if _, errUpd := m.Update(context.Background(), disabledA); errUpd != nil {
		t.Fatalf("Update authA error: %v", errUpd)
	}

	_, errUnavail := m.ExecuteStream(context.Background(), []string{"antigravity"}, leg2Req, opts)
	if errUnavail == nil {
		t.Fatal("expected error when pinned issuing credential authA is unavailable, got nil")
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.selectedIDs) != 3 {
		t.Fatalf("expected no fallback call to authB when authA is unavailable; selectedIDs = %v", exec.selectedIDs)
	}
}

type antigravityContHomeDispatcher struct {
	mu           sync.Mutex
	calls        int
	pinnedIDs    []string
	auths        []Auth
	unavailable  map[string]bool
	mismatchAuth *Auth
}

func (d *antigravityContHomeDispatcher) HeartbeatOK() bool       { return true }
func (d *antigravityContHomeDispatcher) AbortAmbiguousDispatch() {}

func (d *antigravityContHomeDispatcher) RPopAuth(ctx context.Context, model, sessionID string, headers http.Header, authCount int) ([]byte, error) {
	return d.RPopAuthWithSessionHierarchy(ctx, model, sessionID, "", headers, authCount, "", nil, nil, "")
}

func (d *antigravityContHomeDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _, _, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pinnedAuthID string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.pinnedIDs = append(d.pinnedIDs, pinnedAuthID)
	if pinnedAuthID != "" {
		if d.unavailable[pinnedAuthID] {
			if d.mismatchAuth != nil {
				return json.Marshal(homeAuthDispatchResponse{Auth: *d.mismatchAuth})
			}
			return nil, home.ErrAuthNotFound
		}
		for _, a := range d.auths {
			if a.ID == pinnedAuthID {
				return json.Marshal(homeAuthDispatchResponse{Auth: a})
			}
		}
		return nil, home.ErrAuthNotFound
	}
	if len(d.auths) == 0 {
		return nil, home.ErrAuthNotFound
	}
	selected := d.auths[(d.calls-1)%len(d.auths)]
	return json.Marshal(homeAuthDispatchResponse{Auth: selected})
}

type homeCopilotLookupTestExecutor struct {
	antigravityContPinTestExecutor
	callerScope string
	owner       string
}

func (*homeCopilotLookupTestExecutor) Identifier() string { return "copilot" }

func (e *homeCopilotLookupTestExecutor) ContinuationAuth(_ cliproxyexecutor.Request, opts cliproxyexecutor.Options) string {
	e.callerScope = stringMetadataValue(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	return e.owner
}

func TestLegacyContinuationAuthPinsOwner(t *testing.T) {
	lookup := &homeCopilotLookupTestExecutor{owner: "legacy-owner"}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(lookup)
	opts, err := m.withContinuationAuth(t.Context(), []string{lookup.Identifier()}, cliproxyexecutor.Request{}, cliproxyexecutor.Options{})
	if got := pinnedAuthIDFromMetadata(opts.Metadata); err != nil || got != lookup.owner {
		t.Fatalf("pinned auth = %q, error = %v, want %q", got, err, lookup.owner)
	}
}

func TestAntigravityContinuationTokenPinsViaHomeEntryPoint(t *testing.T) {
	const (
		model = "gemini-cont-home-pin-test"
		token = "cont-tok-home-pin-strict-a"
	)
	authA := Auth{ID: "home-ag-pin-auth-a", Provider: "antigravity", Status: StatusActive}
	authB := Auth{ID: "home-ag-pin-auth-b", Provider: "antigravity", Status: StatusActive}

	disp := &antigravityContHomeDispatcher{
		auths:       []Auth{authA, authB},
		unavailable: make(map[string]bool),
	}
	exec := &antigravityContPinTestExecutor{}
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	m.PublishHomeDispatch(disp, executionregistry.New(), 1)
	m.RegisterExecutor(exec)
	lookup := &homeCopilotLookupTestExecutor{}
	m.RegisterExecutor(lookup)

	const apiKey = "home-continuation-test-key"
	callerScope := cliproxysession.CallerScope(apiKey)
	cliproxysession.RememberAntigravityContinuationAuth(callerScope, token, authA.ID)

	leg2Req := cliproxyexecutor.Request{
		Model:   model,
		Payload: []byte(`{"continuationToken":"` + token + `"}`),
	}
	unaryOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		Headers:      http.Header{"Authorization": {"Bearer " + apiKey}},
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
	}
	streamOpts := unaryOpts
	streamOpts.Stream = true
	headerScope := homeContinuationCallerScope(t.Context(), unaryOpts.Headers)

	for _, tc := range []struct {
		name         string
		ctx          context.Context
		optsMetadata map[string]any
		reqMetadata  map[string]any
		copilotScope string
	}{
		{"options", t.Context(), unaryOpts.Metadata, nil, callerScope},
		{"request", t.Context(), nil, unaryOpts.Metadata, headerScope},
		{"context_api_key", coreusage.WithAPIKey(t.Context(), apiKey), nil, nil, headerScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup.callerScope = ""
			req, opts := leg2Req, unaryOpts
			req.Metadata, opts.Metadata = tc.reqMetadata, tc.optsMetadata
			if _, errExec := m.Execute(tc.ctx, []string{"home"}, req, opts); errExec != nil {
				t.Fatalf("Home Execute: %v", errExec)
			}
			opts.Stream = true
			res, errStream := m.ExecuteStream(tc.ctx, []string{"home"}, req, opts)
			if errStream != nil {
				t.Fatalf("Home ExecuteStream: %v", errStream)
			}
			for range res.Chunks {
			}
			if lookup.callerScope != tc.copilotScope {
				t.Fatalf("Copilot lookup scope = %q, want %q", lookup.callerScope, tc.copilotScope)
			}
		})
	}

	disp.mu.Lock()
	if len(disp.pinnedIDs) != 6 {
		disp.mu.Unlock()
		t.Fatalf("Home dispatch pinnedIDs = %v, want 6 pinned calls to %s", disp.pinnedIDs, authA.ID)
	}
	for i, pinned := range disp.pinnedIDs {
		if pinned != authA.ID {
			disp.mu.Unlock()
			t.Fatalf("Home dispatch call %d pinnedAuthID = %q, want %q", i+1, pinned, authA.ID)
		}
	}
	disp.mu.Unlock()

	exec.mu.Lock()
	if len(exec.selectedIDs) != 6 {
		exec.mu.Unlock()
		t.Fatalf("executor selectedIDs = %v, want 6 calls strictly on %s", exec.selectedIDs, authA.ID)
	}
	for i, id := range exec.selectedIDs {
		if id != authA.ID {
			exec.mu.Unlock()
			t.Fatalf("executor call %d routed to %q, want strictly pinned %q", i+1, id, authA.ID)
		}
	}
	exec.mu.Unlock()

	// Even if authA becomes unavailable (and Home attempts to return authB), Home must fail without calling authB.
	disp.mu.Lock()
	disp.unavailable[authA.ID] = true
	disp.mismatchAuth = &authB
	disp.mu.Unlock()

	if _, errExec := m.Execute(context.Background(), []string{"home"}, leg2Req, unaryOpts); errExec == nil {
		t.Fatal("expected Home Execute error when pinned authA is unavailable, got nil")
	}
	if _, errStream := m.ExecuteStream(context.Background(), []string{"home"}, leg2Req, streamOpts); errStream == nil {
		t.Fatal("expected Home ExecuteStream error when pinned authA is unavailable, got nil")
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.selectedIDs) != 6 {
		t.Fatalf("expected 0 fallback calls to authB when pinned authA is unavailable; selectedIDs = %v", exec.selectedIDs)
	}
}

func TestAntigravityContinuationUnknownTokenFailsBeforeSelection(t *testing.T) {
	t.Run("local_antigravity_unknown_or_wrong_scope_sends_zero_upstream_calls", func(t *testing.T) {
		const model = "gemini-cont-unknown-local"
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &antigravityContPinTestExecutor{}
		m.RegisterExecutor(exec)

		authA := &Auth{ID: "ag-unknown-auth-a", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "ag-unknown-auth-b", Provider: "antigravity", Status: StatusActive}
		if _, errReg := m.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("Register authA error: %v", errReg)
		}
		if _, errReg := m.Register(context.Background(), authB); errReg != nil {
			t.Fatalf("Register authB error: %v", errReg)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: model, Type: "antigravity"}})
		reg.RegisterClient(authB.ID, "antigravity", []*registry.ModelInfo{{ID: model, Type: "antigravity"}})
		t.Cleanup(func() {
			reg.UnregisterClient(authA.ID)
			reg.UnregisterClient(authB.ID)
		})

		// Remember a token under another caller scope so cross-caller lookup also fails cleanly.
		otherScope := cliproxysession.AntigravityContinuationCallerScope("", map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-other-owner",
		})
		cliproxysession.RememberAntigravityContinuationAuth(otherScope, "other-caller-cont-tok", authA.ID)

		for _, tc := range []struct {
			name  string
			token string
		}{
			{name: "unknown_token", token: "evicted-or-unknown-cont-tok"},
			{name: "wrong_caller_scope", token: "other-caller-cont-tok"},
		} {
			req := cliproxyexecutor.Request{
				Model:   model,
				Payload: []byte(`{"continuationToken":"` + tc.token + `"}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatGemini,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-unowned-local",
				},
			}
			_, errExec := m.Execute(context.Background(), []string{"antigravity"}, req, opts)
			var authErr *Error
			if !errors.As(errExec, &authErr) || authErr == nil || authErr.Code != "continuation_auth_not_found" || authErr.HTTPStatus != http.StatusNotFound {
				t.Fatalf("%s Execute error = %T %v, want continuation_auth_not_found (404)", tc.name, errExec, errExec)
			}
			opts.Stream = true
			_, errStream := m.ExecuteStream(context.Background(), []string{"antigravity"}, req, opts)
			authErr = nil
			if !errors.As(errStream, &authErr) || authErr == nil || authErr.Code != "continuation_auth_not_found" || authErr.HTTPStatus != http.StatusNotFound {
				t.Fatalf("%s ExecuteStream error = %T %v, want continuation_auth_not_found (404)", tc.name, errStream, errStream)
			}
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.selectedIDs) != 0 {
			t.Fatalf("expected 0 upstream calls for unknown/evicted continuationToken, got %v", exec.selectedIDs)
		}
	})

	t.Run("home_unknown_token_fails_before_dispatch_and_sends_zero_upstream_calls", func(t *testing.T) {
		const model = "gemini-cont-unknown-home"
		disp := &antigravityContHomeDispatcher{
			auths: []Auth{
				{ID: "home-unknown-auth-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-unknown-auth-b", Provider: "antigravity", Status: StatusActive},
			},
			unavailable: make(map[string]bool),
		}
		exec := &antigravityContPinTestExecutor{}
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		m.PublishHomeDispatch(disp, executionregistry.New(), 1)
		m.RegisterExecutor(exec)

		req := cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"request":{"continuationToken":"home-evicted-cont-tok"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-unowned-home",
			},
		}

		_, errExec := m.Execute(context.Background(), []string{"home"}, req, opts)
		var authErr *Error
		if !errors.As(errExec, &authErr) || authErr == nil || authErr.Code != "continuation_auth_not_found" || authErr.HTTPStatus != http.StatusNotFound {
			t.Fatalf("Home Execute error = %T %v, want continuation_auth_not_found (404)", errExec, errExec)
		}
		opts.Stream = true
		_, errStream := m.ExecuteStream(context.Background(), []string{"home"}, req, opts)
		authErr = nil
		if !errors.As(errStream, &authErr) || authErr == nil || authErr.Code != "continuation_auth_not_found" || authErr.HTTPStatus != http.StatusNotFound {
			t.Fatalf("Home ExecuteStream error = %T %v, want continuation_auth_not_found (404)", errStream, errStream)
		}

		disp.mu.Lock()
		dispatchCalls := disp.calls
		disp.mu.Unlock()
		if dispatchCalls != 0 {
			t.Fatalf("Home dispatcher calls = %d, want 0 (must fail before credential selection)", dispatchCalls)
		}
		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.selectedIDs) != 0 {
			t.Fatalf("expected 0 upstream calls in Home mode for unknown continuationToken, got %v", exec.selectedIDs)
		}
	})
}

func TestHomeContinuationFieldUsesResolvedProvider(t *testing.T) {
	for _, provider := range []string{"openai", "antigravity"} {
		t.Run(provider, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			disp := &antigravityContHomeDispatcher{auths: []Auth{{ID: "resolved-" + provider, Provider: provider, Status: StatusActive}}}
			m.PublishHomeDispatch(disp, executionregistry.New(), 1)
			m.RegisterExecutor(scriptedFailoverExecutor{provider: provider})

			req := cliproxyexecutor.Request{Model: "home-continuation-field", Payload: []byte(`{"continuationToken":"unrecognized-field-value"}`)}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAI,
				Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "test-resolved-provider"},
			}
			check := func(err error) {
				t.Helper()
				if provider == "openai" {
					if err != nil {
						t.Fatalf("non-Antigravity provider was blocked: %v", err)
					}
					return
				}
				var bindingErr *Error
				if !errors.As(err, &bindingErr) || bindingErr.Code != "continuation_auth_not_found" {
					t.Fatalf("Antigravity error = %v, want missing binding", err)
				}
			}
			_, errExec := m.Execute(t.Context(), []string{"home"}, req, opts)
			check(errExec)
			opts.Stream = true
			res, errStream := m.ExecuteStream(t.Context(), []string{"home"}, req, opts)
			check(errStream)
			if res != nil {
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error: %v", chunk.Err)
					}
				}
			}
			if disp.calls != 2 {
				t.Fatalf("Home dispatch calls = %d, want 2", disp.calls)
			}
		})
	}
}

func TestHomeContinuationGuardRejectsMismatchedProvider(t *testing.T) {
	ctx := context.WithValue(t.Context(), homeAntigravityContinuationKey{}, homeAntigravityContinuation{owner: "issuing-auth"})
	if err := checkHomeAntigravityContinuation(ctx, "openai", "issuing-auth"); !isRequestStopError(err) {
		t.Fatalf("guard error = %v, want terminal failure on provider mismatch", err)
	}
}
