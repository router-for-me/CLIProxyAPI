package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue7749SameIDHomeDispatcher struct {
	homeAuth *Auth
}

func (d *issue7749SameIDHomeDispatcher) RPopAuth(_ context.Context, _ string, _ string, _ http.Header, _ int) ([]byte, error) {
	return json.Marshal(homeAuthDispatchResponse{Auth: *d.homeAuth.Clone()})
}

func (d *issue7749SameIDHomeDispatcher) HeartbeatOK() bool { return true }

func (d *issue7749SameIDHomeDispatcher) AbortAmbiguousDispatch() {}

type issue7749HomeRefreshExecutor struct {
	mu           sync.Mutex
	seenTokens   []string
	refreshCalls atomic.Int32
}

func (e *issue7749HomeRefreshExecutor) Identifier() string { return "antigravity" }

func (e *issue7749HomeRefreshExecutor) refreshIfExpiring(ctx context.Context, auth *Auth) (*Auth, error) {
	updated, err := RefreshExecutionAuth(ctx, auth, func(_ context.Context, latest *Auth) (*Auth, error) {
		if latest != nil && testStringValue(latest.Metadata["access_token"]) == "local-valid-token" {
			// Local token looks fresh; returning (nil, nil) would adopt the local credential if Home leaked into m.auths.
			return nil, nil
		}
		e.refreshCalls.Add(1)
		out := latest.Clone()
		if out.Metadata == nil {
			out.Metadata = map[string]any{}
		}
		out.Metadata["access_token"] = "home-refreshed-token"
		RecordAntigravityOAuthRefresh(latest, out)
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	if updated != nil {
		return updated, nil
	}
	return auth, nil
}

func (e *issue7749HomeRefreshExecutor) recordToken(auth *Auth) {
	e.mu.Lock()
	e.seenTokens = append(e.seenTokens, testStringValue(auth.Metadata["access_token"]))
	e.mu.Unlock()
}

func (e *issue7749HomeRefreshExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	effective, err := e.refreshIfExpiring(ctx, auth)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	e.recordToken(effective)
	return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
}

func (e *issue7749HomeRefreshExecutor) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	effective, err := e.refreshIfExpiring(ctx, auth)
	if err != nil {
		return nil, err
	}
	e.recordToken(effective)
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue7749HomeRefreshExecutor) CountTokens(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	effective, err := e.refreshIfExpiring(ctx, auth)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	e.recordToken(effective)
	return cliproxyexecutor.Response{Payload: []byte("1")}, nil
}

func (e *issue7749HomeRefreshExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue7749HomeRefreshExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestIssue7749HomeExecutionRefreshDoesNotUseSameIDLocalAuth(t *testing.T) {
	paths := []struct {
		name string
		run  func(*Manager, context.Context) error
	}{
		{
			name: "Execute",
			run: func(m *Manager, ctx context.Context) error {
				_, err := m.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: "test-model"}, cliproxyexecutor.Options{})
				return err
			},
		},
		{
			name: "CountTokens",
			run: func(m *Manager, ctx context.Context) error {
				_, err := m.ExecuteCount(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: "test-model"}, cliproxyexecutor.Options{})
				return err
			},
		},
		{
			name: "ExecuteStream",
			run: func(m *Manager, ctx context.Context) error {
				res, err := m.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: "test-model"}, cliproxyexecutor.Options{Stream: true})
				if err != nil {
					return err
				}
				if res != nil && res.Chunks != nil {
					for range res.Chunks {
					}
				}
				return nil
			},
		},
	}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			exec := &issue7749HomeRefreshExecutor{}
			homeAuth := &Auth{
				ID:       "same-id-7749",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"access_token": "home-expiring-token", "source": "home"},
			}
			manager := NewManager(&requestPrepareStore{}, nil, nil)
			manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			manager.PublishHomeDispatch(&issue7749SameIDHomeDispatcher{homeAuth: homeAuth}, executionregistry.New(), 1)
			manager.RegisterExecutor(exec)

			localAuth := &Auth{
				ID:       "same-id-7749",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"access_token": "local-valid-token", "source": "local"},
			}
			if _, errReg := manager.Register(WithSkipPersist(context.Background()), localAuth); errReg != nil {
				t.Fatalf("Register local auth: %v", errReg)
			}

			if errRun := tc.run(manager, context.Background()); errRun != nil {
				t.Fatalf("%s error = %v", tc.name, errRun)
			}

			exec.mu.Lock()
			tokens := append([]string(nil), exec.seenTokens...)
			exec.mu.Unlock()
			if len(tokens) != 1 || tokens[0] != "home-refreshed-token" {
				t.Fatalf("%s used tokens %v, want [home-refreshed-token]", tc.name, tokens)
			}
			if exec.refreshCalls.Load() != 1 {
				t.Fatalf("%s Home refresh calls = %d, want 1", tc.name, exec.refreshCalls.Load())
			}

			current, ok := manager.GetByID("same-id-7749")
			if !ok || current == nil {
				t.Fatal("local auth disappeared")
			}
			if got := testStringValue(current.Metadata["access_token"]); got != "local-valid-token" {
				t.Fatalf("local auth access_token = %q, want unchanged local-valid-token", got)
			}
		})
	}
}

type issue7749PrepAndHTTPExecutor struct {
	id          string
	hostToSet   string
	seenHTTPCtx context.Context
	seenReqCtx  context.Context
	prepareFn   func(req *http.Request, auth *Auth) error
}

func (e *issue7749PrepAndHTTPExecutor) Identifier() string { return e.id }
func (e *issue7749PrepAndHTTPExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *issue7749PrepAndHTTPExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}
func (e *issue7749PrepAndHTTPExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *issue7749PrepAndHTTPExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}
func (e *issue7749PrepAndHTTPExecutor) PrepareRequest(req *http.Request, auth *Auth) error {
	if e.prepareFn != nil {
		return e.prepareFn(req, auth)
	}
	if e.hostToSet != "" {
		req.Host = e.hostToSet
	}
	req.Header.Set("Authorization", "Bearer prepared-tok")
	return nil
}
func (e *issue7749PrepAndHTTPExecutor) HttpRequest(ctx context.Context, _ *Auth, req *http.Request) (*http.Response, error) {
	e.seenHTTPCtx = ctx
	e.seenReqCtx = req.Context()
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return &http.Response{StatusCode: http.StatusOK}, nil
}

func TestIssue7749InjectCredentialsConcurrentWithMarkResultNoRace(t *testing.T) {
	exec := &issue7749PrepAndHTTPExecutor{id: "issue7749-race"}
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)

	auth := &Auth{
		ID:       "cred-race-7749",
		Provider: "issue7749-race",
		Status:   StatusActive,
		Metadata: map[string]any{"access_token": "tok-1"},
	}
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register auth: %v", errReg)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.test/api", nil)
			_ = manager.InjectCredentials(req, "cred-race-7749")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			manager.MarkResult(context.Background(), Result{
				AuthID:   "cred-race-7749",
				Provider: "issue7749-race",
				Model:    "model-" + string(rune('a'+(i%10))),
				Success:  i%2 == 0,
			})
		}
	}()
	wg.Wait()
}

func TestIssue7749ManagerHttpRequestNilContextPreservesRequestContext(t *testing.T) {
	type reqCtxKey struct{}

	exec := &issue7749PrepAndHTTPExecutor{id: "issue7749-httpctx"}
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)

	auth := &Auth{
		ID:       "cred-httpctx-7749",
		Provider: "issue7749-httpctx",
		Status:   StatusActive,
	}

	reqCtx, cancel := context.WithCancel(context.WithValue(context.Background(), reqCtxKey{}, "req-marker-7749"))
	cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "https://example.test/api", nil)

	_, errHTTP := manager.HttpRequest(nil, auth, req)
	if !errors.Is(errHTTP, context.Canceled) {
		t.Fatalf("Manager.HttpRequest(nil, auth, canceledReq) error = %v, want context.Canceled", errHTTP)
	}
	if exec.seenHTTPCtx == nil || exec.seenHTTPCtx.Value(reqCtxKey{}) != "req-marker-7749" {
		t.Fatalf("executor HttpRequest ctx value = %v, want req-marker-7749 from req.Context()", exec.seenHTTPCtx)
	}
}

func TestIssue7749PrepareRequestPreservesHostMutation(t *testing.T) {
	type origKey struct{}
	type preparerKey struct{}

	exec := &issue7749PrepAndHTTPExecutor{
		id:        "issue7749-host",
		hostToSet: "custom-host.example.test",
		prepareFn: func(req *http.Request, _ *Auth) error {
			req.Host = "custom-host.example.test"
			req.Header.Set("Authorization", "Bearer prepared-tok")
			*req = *req.WithContext(context.WithValue(req.Context(), preparerKey{}, "from-preparer"))
			return nil
		},
	}
	manager := NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)

	auth := &Auth{
		ID:       "cred-host-7749",
		Provider: "issue7749-host",
		Status:   StatusActive,
	}
	registered, errReg := manager.Register(context.Background(), auth)
	if errReg != nil {
		t.Fatalf("Register auth: %v", errReg)
	}

	t.Run("InjectCredentials", func(t *testing.T) {
		origCtx := context.WithValue(context.Background(), origKey{}, "keep-7749")
		req, _ := http.NewRequestWithContext(origCtx, http.MethodGet, "https://original.example.test/v1", nil)
		if errInj := manager.InjectCredentials(req, registered.ID); errInj != nil {
			t.Fatalf("InjectCredentials error = %v", errInj)
		}
		if req.Host != "custom-host.example.test" {
			t.Fatalf("req.Host = %q, want custom-host.example.test", req.Host)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer prepared-tok" {
			t.Fatalf("Authorization = %q, want Bearer prepared-tok", got)
		}
		if req.Context().Value(origKey{}) != "keep-7749" {
			t.Fatal("InjectCredentials lost original req.Context value")
		}
		if got := req.Context().Value(preparerKey{}); got != "from-preparer" {
			t.Fatalf("InjectCredentials dropped preparer context value: got %v, want from-preparer", got)
		}
		if fn, ok := req.Context().Value(executionAuthRefreshContextKey{}).(executionAuthRefreshHandler); ok && fn != nil {
			t.Fatal("InjectCredentials leaked executionAuthRefreshContextKey onto request context")
		}
	})

	t.Run("PrepareHttpRequest", func(t *testing.T) {
		origCtx := context.WithValue(context.Background(), origKey{}, "keep-prep-7749")
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://original.example.test/v1", nil)
		if errPrep := manager.PrepareHttpRequest(origCtx, registered.Clone(), req); errPrep != nil {
			t.Fatalf("PrepareHttpRequest error = %v", errPrep)
		}
		if req.Host != "custom-host.example.test" {
			t.Fatalf("req.Host = %q, want custom-host.example.test", req.Host)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer prepared-tok" {
			t.Fatalf("Authorization = %q, want Bearer prepared-tok", got)
		}
		if req.Context().Value(origKey{}) != "keep-prep-7749" {
			t.Fatal("PrepareHttpRequest lost caller ctx value")
		}
		if got := req.Context().Value(preparerKey{}); got != "from-preparer" {
			t.Fatalf("PrepareHttpRequest dropped preparer context value: got %v, want from-preparer", got)
		}
		if fn, ok := req.Context().Value(executionAuthRefreshContextKey{}).(executionAuthRefreshHandler); ok && fn != nil {
			t.Fatal("PrepareHttpRequest leaked executionAuthRefreshContextKey onto request context")
		}
	})
}

type issue8712RefreshEvaluatorSpy struct {
	mu       sync.Mutex
	snapshot *Auth
}

func (s *issue8712RefreshEvaluatorSpy) ShouldRefresh(_ time.Time, auth *Auth) bool {
	s.mu.Lock()
	if auth != nil {
		s.snapshot = auth.Clone()
	}
	s.mu.Unlock()
	return false
}

func (s *issue8712RefreshEvaluatorSpy) lastSnapshot() *Auth {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshot.Clone()
}

func TestIssue8712ExecutionAuthRefreshPreservesActiveCooldowns(t *testing.T) {
	runRefresh := func(t *testing.T, seed func(now time.Time) *Auth) (preCommit *Auth, saved *Auth) {
		t.Helper()
		now := time.Now()
		spy := &issue8712RefreshEvaluatorSpy{}
		manager := NewManager(nil, nil, nil)
		auth := seed(now)
		auth.Runtime = spy
		registered, errReg := manager.Register(context.Background(), auth)
		if errReg != nil {
			t.Fatalf("Register auth: %v", errReg)
		}

		ctx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
		_, errRefresh := RefreshExecutionAuth(ctx, registered.Clone(), func(_ context.Context, latest *Auth) (*Auth, error) {
			out := latest.Clone()
			if out.Metadata == nil {
				out.Metadata = map[string]any{}
			}
			out.Metadata["access_token"] = "refreshed-access-token"
			RecordAntigravityOAuthRefresh(latest, out)
			return out, nil
		})
		if errRefresh != nil {
			t.Fatalf("RefreshExecutionAuth error = %v", errRefresh)
		}

		got, ok := manager.GetByID(registered.ID)
		if !ok || got == nil {
			t.Fatalf("auth %s missing after refresh", registered.ID)
		}
		return spy.lastSnapshot(), got
	}

	t.Run("preserves active forceCooldownUntil", func(t *testing.T) {
		var forceUntil time.Time
		preCommit, saved := runRefresh(t, func(now time.Time) *Auth {
			forceUntil = now.Add(20 * time.Minute)
			return &Auth{
				ID:                  "cred-8712-force",
				Provider:            "antigravity",
				Status:              StatusError,
				StatusMessage:       ErrorCodeForceCooldown,
				Unavailable:         true,
				LastError:           &Error{Code: ErrorCodeForceCooldown, Message: "force cooldown", HTTPStatus: http.StatusTooManyRequests},
				forceCooldownSeeded: true,
				forceCooldownUntil:  forceUntil,
				Metadata:            map[string]any{"access_token": "old-token", "refresh_token": "rt-1"},
			}
		})
		if preCommit == nil {
			t.Fatal("expected pre-commit snapshot via RefreshEvaluator")
		}
		if preCommit.Status != StatusError || !preCommit.Unavailable {
			t.Fatalf("pre-commit status/unavailable = %q/%v, want %q/true", preCommit.Status, preCommit.Unavailable, StatusError)
		}
		if preCommit.LastError == nil || preCommit.LastError.Code != ErrorCodeForceCooldown {
			t.Fatalf("pre-commit LastError = %+v, want %q", preCommit.LastError, ErrorCodeForceCooldown)
		}
		if !preCommit.NextRetryAfter.Equal(forceUntil) {
			t.Fatalf("pre-commit NextRetryAfter = %v, want %v (via updateAggregatedAvailability)", preCommit.NextRetryAfter, forceUntil)
		}
		if saved.Status != StatusError || !saved.Unavailable {
			t.Fatalf("saved status/unavailable = %q/%v, want %q/true", saved.Status, saved.Unavailable, StatusError)
		}
		if saved.LastError == nil || saved.LastError.Code != ErrorCodeForceCooldown {
			t.Fatalf("saved LastError = %+v, want %q", saved.LastError, ErrorCodeForceCooldown)
		}
		if saved.StatusMessage != ErrorCodeForceCooldown {
			t.Fatalf("saved StatusMessage = %q, want %q", saved.StatusMessage, ErrorCodeForceCooldown)
		}
		if !effectiveAuthForceUntil(saved).Equal(forceUntil) {
			t.Fatalf("saved effectiveAuthForceUntil = %v, want %v", effectiveAuthForceUntil(saved), forceUntil)
		}
	})

	t.Run("preserves active quota cooldown", func(t *testing.T) {
		var recoverAt time.Time
		preCommit, saved := runRefresh(t, func(now time.Time) *Auth {
			recoverAt = now.Add(15 * time.Minute)
			return &Auth{
				ID:            "cred-8712-quota",
				Provider:      "antigravity",
				Status:        StatusError,
				StatusMessage: "quota",
				Unavailable:   true,
				LastError:     &Error{Code: "quota", Message: "quota exceeded", HTTPStatus: http.StatusTooManyRequests},
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: recoverAt,
				},
				Metadata: map[string]any{"access_token": "old-token", "refresh_token": "rt-1"},
			}
		})
		if preCommit == nil {
			t.Fatal("expected pre-commit snapshot via RefreshEvaluator")
		}
		if preCommit.Status != StatusError || !preCommit.Unavailable {
			t.Fatalf("pre-commit status/unavailable = %q/%v, want %q/true", preCommit.Status, preCommit.Unavailable, StatusError)
		}
		if saved.Status != StatusError || !saved.Unavailable {
			t.Fatalf("saved status/unavailable = %q/%v, want %q/true", saved.Status, saved.Unavailable, StatusError)
		}
		if saved.LastError == nil || saved.LastError.Code != "quota" {
			t.Fatalf("saved LastError = %+v, want quota error", saved.LastError)
		}
		if saved.StatusMessage != "quota" {
			t.Fatalf("saved StatusMessage = %q, want %q", saved.StatusMessage, "quota")
		}
		if !saved.Quota.Exceeded || !saved.Quota.NextRecoverAt.Equal(recoverAt) {
			t.Fatalf("saved Quota = %+v, want Exceeded=true NextRecoverAt=%v", saved.Quota, recoverAt)
		}
	})

	t.Run("reconciles overlapping 401 while preserving active 403 VALIDATION_REQUIRED credentialRetryAfter", func(t *testing.T) {
		var validationUntil time.Time
		preCommit, saved := runRefresh(t, func(now time.Time) *Auth {
			validationUntil = now.Add(15 * time.Minute)
			unauthUntil := now.Add(30 * time.Minute)
			valErr := &Error{Code: "validation_required", Message: "VALIDATION_REQUIRED", HTTPStatus: http.StatusForbidden}
			return &Auth{
				ID:                          "cred-8712-val-overlap",
				Provider:                    "antigravity",
				Status:                      StatusError,
				StatusMessage:               "unauthorized",
				Unavailable:                 true,
				NextRetryAfter:              unauthUntil,
				LastError:                   &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized},
				credentialRetryAfter:        unauthUntil,
				nonAuthCredentialRetryAfter: validationUntil,
				nonAuthCredentialLastError:  valErr,
				Metadata:                    map[string]any{"access_token": "old-token", "refresh_token": "rt-1"},
			}
		})
		if preCommit == nil {
			t.Fatal("expected pre-commit snapshot via RefreshEvaluator")
		}
		if preCommit.Status != StatusError || !preCommit.Unavailable {
			t.Fatalf("pre-commit status/unavailable = %q/%v, want %q/true", preCommit.Status, preCommit.Unavailable, StatusError)
		}
		if !preCommit.credentialRetryAfter.Equal(validationUntil) || !preCommit.NextRetryAfter.Equal(validationUntil) {
			t.Fatalf("pre-commit credRetry/nextRetry = %v/%v, want %v", preCommit.credentialRetryAfter, preCommit.NextRetryAfter, validationUntil)
		}
		if preCommit.LastError == nil || preCommit.LastError.Message != "VALIDATION_REQUIRED" {
			t.Fatalf("pre-commit LastError = %+v, want VALIDATION_REQUIRED", preCommit.LastError)
		}
		if saved.Status != StatusError || !saved.Unavailable {
			t.Fatalf("saved status/unavailable = %q/%v, want %q/true", saved.Status, saved.Unavailable, StatusError)
		}
		if !saved.credentialRetryAfter.Equal(validationUntil) || !saved.NextRetryAfter.Equal(validationUntil) {
			t.Fatalf("saved credRetry/nextRetry = %v/%v, want %v", saved.credentialRetryAfter, saved.NextRetryAfter, validationUntil)
		}
		if saved.LastError == nil || saved.LastError.Message != "VALIDATION_REQUIRED" {
			t.Fatalf("saved LastError = %+v, want VALIDATION_REQUIRED", saved.LastError)
		}
	})

	t.Run("preserves pure 403 VALIDATION_REQUIRED credentialRetryAfter when NextRetryAfter is unset", func(t *testing.T) {
		var validationUntil time.Time
		preCommit, saved := runRefresh(t, func(now time.Time) *Auth {
			validationUntil = now.Add(15 * time.Minute)
			valErr := &Error{Code: "validation_required", Message: "VALIDATION_REQUIRED", HTTPStatus: http.StatusForbidden}
			return &Auth{
				ID:                          "cred-8712-val-only",
				Provider:                    "antigravity",
				Status:                      StatusError,
				StatusMessage:               "VALIDATION_REQUIRED",
				Unavailable:                 true,
				LastError:                   valErr,
				credentialRetryAfter:        validationUntil,
				nonAuthCredentialRetryAfter: validationUntil,
				nonAuthCredentialLastError:  valErr,
				Metadata:                    map[string]any{"access_token": "old-token", "refresh_token": "rt-1"},
			}
		})
		if preCommit == nil {
			t.Fatal("expected pre-commit snapshot via RefreshEvaluator")
		}
		if preCommit.Status != StatusError || !preCommit.Unavailable {
			t.Fatalf("pre-commit status/unavailable = %q/%v, want %q/true", preCommit.Status, preCommit.Unavailable, StatusError)
		}
		if !preCommit.NextRetryAfter.Equal(validationUntil) {
			t.Fatalf("pre-commit NextRetryAfter = %v, want %v", preCommit.NextRetryAfter, validationUntil)
		}
		if saved.Status != StatusError || !saved.Unavailable {
			t.Fatalf("saved status/unavailable = %q/%v, want %q/true", saved.Status, saved.Unavailable, StatusError)
		}
		if !saved.credentialRetryAfter.Equal(validationUntil) || !saved.NextRetryAfter.Equal(validationUntil) {
			t.Fatalf("saved credRetry/nextRetry = %v/%v, want %v", saved.credentialRetryAfter, saved.NextRetryAfter, validationUntil)
		}
		if saved.LastError == nil || saved.LastError.Message != "VALIDATION_REQUIRED" {
			t.Fatalf("saved LastError = %+v, want VALIDATION_REQUIRED", saved.LastError)
		}
	})

	t.Run("clears pure 401 unauthorized cooldown on successful execution refresh", func(t *testing.T) {
		_, saved := runRefresh(t, func(now time.Time) *Auth {
			unauthUntil := now.Add(30 * time.Minute)
			unauthErr := &Error{Code: "unauthorized", Message: "unauthorized", HTTPStatus: http.StatusUnauthorized}
			return &Auth{
				ID:                   "cred-8712-unauth-clear",
				Provider:             "antigravity",
				Status:               StatusError,
				StatusMessage:        "unauthorized",
				Unavailable:          true,
				NextRetryAfter:       unauthUntil,
				RefreshFailures:      2,
				LastError:            unauthErr,
				credentialRetryAfter: unauthUntil,
				ModelStates: map[string]*ModelState{
					"gemini-2.5-pro": {
						Status:         StatusError,
						StatusMessage:  "unauthorized",
						Unavailable:    true,
						NextRetryAfter: unauthUntil,
						LastError:      cloneError(unauthErr),
					},
				},
				Metadata: map[string]any{"access_token": "old-token", "refresh_token": "rt-1"},
			}
		})
		if saved.Status != StatusActive || saved.Unavailable {
			t.Fatalf("saved status/unavailable = %q/%v, want %q/false", saved.Status, saved.Unavailable, StatusActive)
		}
		if saved.LastError != nil || saved.StatusMessage != "" || saved.RefreshFailures != 0 {
			t.Fatalf("saved error/msg/failures = %+v/%q/%d, want nil/empty/0", saved.LastError, saved.StatusMessage, saved.RefreshFailures)
		}
		if !saved.credentialRetryAfter.IsZero() || !saved.NextRetryAfter.IsZero() {
			t.Fatalf("saved credRetry/nextRetry = %v/%v, want zero", saved.credentialRetryAfter, saved.NextRetryAfter)
		}
		if ms := saved.ModelStates["gemini-2.5-pro"]; ms != nil && (ms.Unavailable || ms.Status != StatusActive || ms.LastError != nil) {
			t.Fatalf("model state not cleared: %+v", ms)
		}
	})
}

func TestDetachExecutionAuthRefresh(t *testing.T) {
	t.Run("detaches request-scoped lock ownership, version pointer, and callback while preserving manager persistence", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			auth := &Auth{
				ID:       "cred-detach-8848",
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{
					"access_token":  "old-tok",
					"refresh_token": "rt-old",
				},
			}
			registered, errReg := manager.Register(context.Background(), auth)
			if errReg != nil {
				t.Fatalf("Register auth: %v", errReg)
			}

			expectedVersion := registered.CredentialVersion
			callbackCalled := false
			parentCtx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{
				holdRefreshLock: true,
				expectedEpoch:   registered.RegistrationEpoch,
				expectedVersion: &expectedVersion,
				onAuthUpdated: func(_ *Auth) {
					callbackCalled = true
				},
			})
			detachedCtx := DetachExecutionAuthRefresh(parentCtx)

			// Hold the per-credential refresh lock to verify the detached coordinator
			// does not inherit holdRefreshLock: true and must wait for lock release.
			releaseLock, errLock := manager.lockRefreshContext(context.Background(), registered.ID)
			if errLock != nil {
				t.Fatalf("lockRefreshContext: %v", errLock)
			}

			refreshStarted := make(chan struct{})
			refreshDone := make(chan error, 1)
			go func() {
				_, errRefresh := RefreshExecutionAuth(detachedCtx, registered.Clone(), func(_ context.Context, latest *Auth) (*Auth, error) {
					close(refreshStarted)
					out := latest.Clone()
					out.Metadata["access_token"] = "new-tok"
					out.Metadata["refresh_token"] = "rt-new"
					RecordAntigravityOAuthRefresh(latest, out)
					return out, nil
				})
				refreshDone <- errRefresh
			}()

			synctest.Wait()
			select {
			case <-refreshStarted:
				releaseLock()
				t.Fatal("detached execution auth refresh bypassed per-credential refresh lock")
			default:
			}

			releaseLock()
			if errRefresh := <-refreshDone; errRefresh != nil {
				t.Fatalf("detached RefreshExecutionAuth error = %v", errRefresh)
			}
			if callbackCalled {
				t.Fatal("detached RefreshExecutionAuth invoked parent request-scoped onAuthUpdated callback")
			}
			if expectedVersion != registered.CredentialVersion {
				t.Fatalf("detached RefreshExecutionAuth mutated parent expectedVersion = %d, want %d", expectedVersion, registered.CredentialVersion)
			}
			got, ok := manager.GetByID(registered.ID)
			if !ok || got == nil {
				t.Fatalf("auth %s missing after detached refresh", registered.ID)
			}
			if gotTok, _ := got.Metadata["access_token"].(string); gotTok != "new-tok" {
				t.Fatalf("manager access_token = %q, want new-tok", gotTok)
			}
			if gotRT, _ := got.Metadata["refresh_token"].(string); gotRT != "rt-new" {
				t.Fatalf("manager refresh_token = %q, want rt-new", gotRT)
			}
		})
	})

	t.Run("does not reattach coordinator when executionAuthRefreshContextKey was explicitly cleared", func(t *testing.T) {
		manager := NewManager(nil, nil, nil)
		parentCtx := manager.withExecutionAuthRefresh(context.Background(), executionAuthRefreshOptions{})
		clearedCtx := context.WithValue(parentCtx, executionAuthRefreshContextKey{}, nil)
		detachedCtx := DetachExecutionAuthRefresh(clearedCtx)
		if fn, ok := detachedCtx.Value(executionAuthRefreshContextKey{}).(executionAuthRefreshHandler); ok && fn != nil {
			t.Fatal("DetachExecutionAuthRefresh re-attached a cleared coordinator")
		}
	})

	t.Run("proactive refreshAuth attaches a detachable coordinator that serializes and persists follow-up refreshes", func(t *testing.T) {
		store := newMemoryAuthTestStore()
		manager := NewManager(store, nil, nil)

		bgDone := make(chan error, 1)
		var seenPrevRT atomic.Value
		exec := &issue8848ProactiveDetachExecutor{
			onRefresh: func(ctx context.Context, auth *Auth) (*Auth, error) {
				out := auth.Clone()
				out.Metadata["access_token"] = "tok-1"
				out.Metadata["refresh_token"] = "rt-1"
				RecordAntigravityOAuthRefresh(auth, out)

				detachedCtx := DetachExecutionAuthRefresh(ctx)
				go func(authCopy *Auth) {
					_, errFollowUp := RefreshExecutionAuth(detachedCtx, authCopy, func(_ context.Context, latest *Auth) (*Auth, error) {
						seenPrevRT.Store(testStringValue(latest.Metadata["refresh_token"]))
						next := latest.Clone()
						next.Metadata["access_token"] = "tok-2"
						next.Metadata["refresh_token"] = "rt-2"
						RecordAntigravityOAuthRefresh(latest, next)
						return next, nil
					})
					bgDone <- errFollowUp
				}(out.Clone())

				return out, nil
			},
		}
		manager.RegisterExecutor(exec)

		registered, errReg := manager.Register(context.Background(), &Auth{
			ID:       "cred-proactive-detach-8848",
			FileName: "cred-proactive-detach-8848.json",
			Provider: "antigravity",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  "tok-0",
				"refresh_token": "rt-0",
				"expired":       time.Now().Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if errReg != nil {
			t.Fatalf("Register auth: %v", errReg)
		}

		manager.refreshAuth(context.Background(), registered.ID)

		if errFollowUp := <-bgDone; errFollowUp != nil {
			t.Fatalf("detached follow-up RefreshExecutionAuth error = %v", errFollowUp)
		}
		if prevRT, _ := seenPrevRT.Load().(string); prevRT != "rt-1" {
			t.Fatalf("follow-up refresh observed refresh_token = %q, want rt-1", prevRT)
		}

		gotMgr, okMgr := manager.GetByID(registered.ID)
		if !okMgr || gotMgr == nil {
			t.Fatalf("auth %s missing in manager", registered.ID)
		}
		if gotRT := testStringValue(gotMgr.Metadata["refresh_token"]); gotRT != "rt-2" {
			t.Fatalf("manager refresh_token = %q, want rt-2", gotRT)
		}
		if gotTok := testStringValue(gotMgr.Metadata["access_token"]); gotTok != "tok-2" {
			t.Fatalf("manager access_token = %q, want tok-2", gotTok)
		}

		store.mu.Lock()
		stored := store.auths[registered.ID].Clone()
		store.mu.Unlock()
		if stored == nil {
			t.Fatalf("auth %s missing in store", registered.ID)
		}
		if gotRT := testStringValue(stored.Metadata["refresh_token"]); gotRT != "rt-2" {
			t.Fatalf("store refresh_token = %q, want rt-2", gotRT)
		}
		if gotTok := testStringValue(stored.Metadata["access_token"]); gotTok != "tok-2" {
			t.Fatalf("store access_token = %q, want tok-2", gotTok)
		}
	})
}

type issue8848ProactiveDetachExecutor struct {
	onRefresh func(ctx context.Context, auth *Auth) (*Auth, error)
}

func (e *issue8848ProactiveDetachExecutor) Identifier() string { return "antigravity" }

func (e *issue8848ProactiveDetachExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue8848ProactiveDetachExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *issue8848ProactiveDetachExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	return e.onRefresh(ctx, auth)
}

func (e *issue8848ProactiveDetachExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *issue8848ProactiveDetachExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}
