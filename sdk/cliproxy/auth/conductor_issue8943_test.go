package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type issue8943StatusError struct {
	code       int
	msg        string
	retryAfter *time.Duration
}

func (e *issue8943StatusError) Error() string              { return e.msg }
func (e *issue8943StatusError) StatusCode() int            { return e.code }
func (e *issue8943StatusError) RetryAfter() *time.Duration { return e.retryAfter }

type issue8943CallRecord struct {
	authID       string
	crossAccount bool
}

type issue8943Executor struct {
	id            string
	mu            sync.Mutex
	calls         []issue8943CallRecord
	failAuthID    string
	failFirstAny  bool
	failErr       error
	failActive    bool
	prepareFailID string
	prepareErr    error
	scrubbing     bool
}

func (e *issue8943Executor) Identifier() string {
	if e.id != "" {
		return e.id
	}
	return "antigravity"
}

func (e *issue8943Executor) SupportsAntigravityCrossAccountSignatureScrubbing() bool {
	return e.scrubbing
}

func (e *issue8943Executor) ShouldPrepareRequestAuth(auth *Auth) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prepareFailID != "" && auth != nil && auth.ID == e.prepareFailID
}

func (e *issue8943Executor) PrepareRequestAuth(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	failID := e.prepareFailID
	errPrep := e.prepareErr
	e.mu.Unlock()
	if failID != "" && auth != nil && auth.ID == failID && errPrep != nil {
		return auth, errPrep
	}
	return auth, nil
}

func (e *issue8943Executor) recordAndMaybeFail(authID string, opts cliproxyexecutor.Options) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	crossAccount, _ := opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool)
	e.calls = append(e.calls, issue8943CallRecord{
		authID:       authID,
		crossAccount: crossAccount,
	})
	if e.failActive && e.failErr != nil {
		if e.failFirstAny && e.failAuthID == "" {
			e.failAuthID = authID
		}
		if authID == e.failAuthID {
			return e.failErr
		}
	}
	return nil
}

func (e *issue8943Executor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errFail := e.recordAndMaybeFail(auth.ID, opts); errFail != nil {
		return cliproxyexecutor.Response{}, errFail
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *issue8943Executor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if errFail := e.recordAndMaybeFail(auth.ID, opts); errFail != nil {
		return nil, errFail
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *issue8943Executor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue8943Executor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if errFail := e.recordAndMaybeFail(auth.ID, opts); errFail != nil {
		return cliproxyexecutor.Response{}, errFail
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":42}`)}, nil
}

func (e *issue8943Executor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *issue8943Executor) resetCallsAndArmFailure(authID string, failFirstAny bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = nil
	e.failAuthID = authID
	e.failFirstAny = failFirstAny
	e.failErr = err
	e.failActive = true
}

func (e *issue8943Executor) snapshotCalls() []issue8943CallRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]issue8943CallRecord, len(e.calls))
	copy(out, e.calls)
	return out
}

func registerIssue8943Auth(t *testing.T, mgr *Manager, id, provider, email, model string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient(id)
	})
	if _, errReg := mgr.Register(t.Context(), &Auth{
		ID:       id,
		Provider: provider,
		Status:   StatusActive,
		Metadata: map[string]any{
			"email":         email,
			"project_id":    "proj-" + id,
			"refresh_token": "rt-" + id,
		},
	}); errReg != nil {
		t.Fatalf("register %s: %v", id, errReg)
	}
}

type issue8943HomePluginDispatcher struct {
	mu      sync.Mutex
	calls   int
	entries []homeAuthDispatchResponse
}

func (*issue8943HomePluginDispatcher) HeartbeatOK() bool       { return true }
func (*issue8943HomePluginDispatcher) AbortAmbiguousDispatch() {}

func (d *issue8943HomePluginDispatcher) RPopAuth(_ context.Context, _, _ string, _ http.Header, _ int) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.calls >= len(d.entries) {
		return nil, home.ErrAuthNotFound
	}
	entry := d.entries[d.calls]
	d.calls++
	return json.Marshal(entry)
}

type issue8943PluginResolver struct {
	execs map[string]ProviderExecutor
}

func (r *issue8943PluginResolver) HomeExecutorPlugins() map[string][]string {
	out := make(map[string][]string, len(r.execs))
	for id := range r.execs {
		out[id] = []string{"antigravity"}
	}
	return out
}

func (r *issue8943PluginResolver) ResolveHomePluginExecutor(pluginID, _ string) (ProviderExecutor, error) {
	exec, ok := r.execs[pluginID]
	if !ok {
		return nil, errors.New("plugin not found")
	}
	return exec, nil
}

func TestIssue8943_AntigravityThoughtSignatureMidRequestFailover(t *testing.T) {
	const model = "gemini-4-neon"
	quotaReset := 2*time.Hour + 26*time.Minute + 5*time.Second
	quotaErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        `{"error":{"code":429,"message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h26m5s.","status":"RESOURCE_EXHAUSTED"}}`,
		retryAfter: &quotaReset,
	}
	transientErr := &issue8943StatusError{
		code: http.StatusServiceUnavailable,
		msg:  "upstream unavailable",
	}

	turn1Payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 alpha"}]},{"role":"model","parts":[{"text":"reply 1 alpha"}]},{"role":"user","parts":[{"text":"turn 2 beta"}]}]}}`)
	turn2SignedPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 alpha"}]},{"role":"model","parts":[{"text":"reply 1 alpha","thoughtSignature":"sig-account-a-private"}]},{"role":"user","parts":[{"text":"turn 2 beta"}]},{"role":"model","parts":[{"text":"reply 2 beta","thoughtSignature":"sig-account-a-turn2"}]},{"role":"user","parts":[{"text":"turn 3 gamma"}]}]}}`)
	turn2BoundContinuationPayload := []byte(`{"request":{"aicode":{"continuationToken":"cont-bound-8943"},"contents":[{"role":"user","parts":[{"text":"turn 1 alpha"}]},{"role":"model","parts":[{"text":"reply 1 alpha"}]},{"role":"user","parts":[{"text":"turn 2 beta"}]},{"role":"model","parts":[{"text":"reply 2 beta"}]},{"role":"user","parts":[{"text":"turn 3 gamma"}]}]}}`)
	turn2BoundAICodeSigPayload := []byte(`{"aicode":{"experience":"antigravity","thoughtSignature":"sig-aicode-private"},"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 alpha"}]},{"role":"model","parts":[{"text":"reply 1 alpha"}]},{"role":"user","parts":[{"text":"turn 2 beta"}]},{"role":"model","parts":[{"text":"reply 2 beta"}]},{"role":"user","parts":[{"text":"turn 3 gamma"}]}]}}`)
	openAITurn1 := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"turn 1 alpha"},{"role":"assistant","content":"reply 1 alpha"},{"role":"user","content":"turn 2 beta"}]}`)
	openAITurn2 := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"turn 1 alpha"},{"role":"assistant","content":"reply 1 alpha"},{"role":"user","content":"turn 2 beta"},{"role":"assistant","content":"reply 2 beta"},{"role":"user","content":"turn 3 gamma"}]}`)

	type testCase struct {
		name           string
		op             string
		rebindOn       string
		sourceFormat   sdktranslator.Format
		turn1Payload   []byte
		turn1Original  []byte
		turn2Payload   []byte
		turn2Original  []byte
		failFirstAny   bool
		failErr        error
		wantSuccess    bool
		wantFailover   bool
		wantStatusCode int
	}

	cases := []testCase{
		{
			name:          "stream_lcp_openai_429_quota_exceeding_ceiling_fails_over",
			op:            "stream",
			sourceFormat:  sdktranslator.FormatOpenAI,
			turn1Payload:  turn1Payload,
			turn1Original: openAITurn1,
			turn2Payload:  turn2SignedPayload,
			turn2Original: openAITurn2,
			failErr:       quotaErr,
			wantSuccess:   true,
			wantFailover:  true,
		},
		{
			name:         "stream_429_quota_exceeding_ceiling_fails_over",
			op:           "stream",
			turn2Payload: turn2SignedPayload,
			failErr:      quotaErr,
			wantSuccess:  true,
			wantFailover: true,
		},
		{
			name:         "execute_429_quota_exceeding_ceiling_fails_over",
			op:           "execute",
			turn2Payload: turn2SignedPayload,
			failErr:      quotaErr,
			wantSuccess:  true,
			wantFailover: true,
		},
		{
			name:         "count_429_quota_exceeding_ceiling_fails_over",
			op:           "count",
			turn2Payload: turn2SignedPayload,
			failFirstAny: true,
			failErr:      quotaErr,
			wantSuccess:  true,
			wantFailover: true,
		},
		{
			name:         "stream_503_transient_fails_over",
			op:           "stream",
			turn2Payload: turn2SignedPayload,
			failErr:      transientErr,
			wantSuccess:  true,
			wantFailover: true,
		},
		{
			name:           "rebind_never_preserves_pin_and_blocks_failover",
			op:             "stream",
			rebindOn:       "never",
			turn2Payload:   turn2SignedPayload,
			failErr:        quotaErr,
			wantSuccess:    false,
			wantFailover:   false,
			wantStatusCode: http.StatusTooManyRequests,
		},
		{
			name:           "continuation_token_remains_bound_and_blocks_failover",
			op:             "stream",
			turn2Payload:   turn2BoundContinuationPayload,
			failErr:        quotaErr,
			wantSuccess:    false,
			wantFailover:   false,
			wantStatusCode: http.StatusTooManyRequests,
		},
		{
			name:           "aicode_signature_remains_bound_and_blocks_failover",
			op:             "stream",
			turn2Payload:   turn2BoundAICodeSigPayload,
			failErr:        quotaErr,
			wantSuccess:    false,
			wantFailover:   false,
			wantStatusCode: http.StatusTooManyRequests,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &WeightedRoundRobinSelector{},
				RebindOn: tc.rebindOn,
			})
			t.Cleanup(selector.Stop)
			mgr := NewManager(nil, selector, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			mgr.SetConfig(&internalconfig.Config{
				RequestRetry:     3,
				MaxRetryInterval: 30,
			})
			exec := &issue8943Executor{scrubbing: true}
			mgr.RegisterExecutor(exec)

			idA := "ag-issue8943-a-" + tc.name
			idB := "ag-issue8943-b-" + tc.name
			registerIssue8943Auth(t, mgr, idA, "antigravity", idA+"@example.com", model)
			registerIssue8943Auth(t, mgr, idB, "antigravity", idB+"@example.com", model)

			sourceFmt := tc.sourceFormat
			if sourceFmt == "" {
				sourceFmt = sdktranslator.FormatAntigravity
			}
			t1Payload := tc.turn1Payload
			if len(t1Payload) == 0 {
				t1Payload = turn1Payload
			}
			t1Original := tc.turn1Original
			if len(t1Original) == 0 {
				t1Original = t1Payload
			}
			t2Original := tc.turn2Original
			if len(t2Original) == 0 {
				t2Original = tc.turn2Payload
			}

			var turn1Meta, turn2Meta map[string]any
			if tc.sourceFormat == sdktranslator.FormatOpenAI {
				turn1Meta = map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-issue8943-" + tc.name}
				turn2Meta = map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-issue8943-" + tc.name}
			}

			// Turn 1 establishes a session binding on one credential.
			_, errTurn1 := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: t1Payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sourceFmt,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: t1Original,
				Metadata:        turn1Meta,
			})
			if errTurn1 != nil {
				t.Fatalf("turn 1 failed: %v", errTurn1)
			}
			turn1Calls := exec.snapshotCalls()
			if len(turn1Calls) != 1 {
				t.Fatalf("turn 1 calls = %d, want 1", len(turn1Calls))
			}
			boundID := turn1Calls[0].authID
			siblingID := idB
			if boundID == idB {
				siblingID = idA
			}

			if tc.failFirstAny {
				exec.resetCallsAndArmFailure("", true, tc.failErr)
			} else {
				exec.resetCallsAndArmFailure(boundID, false, tc.failErr)
			}

			req := cliproxyexecutor.Request{
				Model:   model,
				Payload: tc.turn2Payload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sourceFmt,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				Stream:          tc.op == "stream",
				OriginalRequest: t2Original,
				Metadata:        turn2Meta,
			}

			var errTurn2 error
			switch tc.op {
			case "stream":
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, req, opts)
				if errStream != nil {
					errTurn2 = errStream
				} else {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errTurn2 = chunk.Err
						}
					}
				}
			case "execute":
				_, errTurn2 = mgr.Execute(t.Context(), []string{"antigravity"}, req, opts)
			case "count":
				_, errTurn2 = mgr.ExecuteCount(t.Context(), []string{"antigravity"}, req, opts)
			default:
				t.Fatalf("unknown op %q", tc.op)
			}

			calls := exec.snapshotCalls()
			if tc.wantSuccess {
				if errTurn2 != nil {
					t.Fatalf("turn 2 error = %v, want nil after failover from %s to %s (calls=%+v)", errTurn2, boundID, siblingID, calls)
				}
				if tc.failFirstAny {
					if len(calls) != 2 || calls[0].authID == calls[1].authID {
						t.Fatalf("turn 2 calls = %+v, want 2 distinct credentials", calls)
					}
				} else if len(calls) != 2 || calls[0].authID != boundID || calls[1].authID != siblingID {
					t.Fatalf("turn 2 calls = %+v, want [%s, %s]", calls, boundID, siblingID)
				}
				if tc.wantFailover && !calls[1].crossAccount {
					t.Fatalf("turn 2 sibling attempt did not set CrossAccountFailoverMetadataKey: %+v", calls[1])
				}
				return
			}

			var sc interface{ StatusCode() int }
			if !errors.As(errTurn2, &sc) || sc.StatusCode() != tc.wantStatusCode {
				t.Fatalf("turn 2 error = %v, want HTTP %d", errTurn2, tc.wantStatusCode)
			}
			for _, call := range calls {
				if call.authID == siblingID {
					t.Fatalf("blocked request unexpectedly replayed onto sibling %s: calls=%+v", siblingID, calls)
				}
			}
		})
	}
}

func TestIssue8943_SignedRequestBlocksCrossProviderAndPluginFailover(t *testing.T) {
	const model = "gemini-4-neon"
	quotaReset := 2 * time.Hour
	quotaErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        "quota exhausted",
		retryAfter: &quotaReset,
	}
	signedPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-a-private"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)

	t.Run("antigravity_does_not_fail_over_to_other_provider", func(t *testing.T) {
		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetRetryConfig(3, 30*time.Second, 0)
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		agExec.resetCallsAndArmFailure("", true, quotaErr)
		openaiExec := &issue8943Executor{id: "openai"}
		mgr.RegisterExecutor(agExec)
		mgr.RegisterExecutor(openaiExec)

		registerIssue8943Auth(t, mgr, "ag-f2-only", "antigravity", "ag-f2@example.com", model)
		registerIssue8943Auth(t, mgr, "openai-f2-sibling", "openai", "openai-f2@example.com", model)

		// Give antigravity higher priority so it runs first and fails 429.
		if a, ok := mgr.GetByID("ag-f2-only"); ok {
			a.Attributes = map[string]string{"priority": "10"}
			_, _ = mgr.Update(t.Context(), a)
		}

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity", "openai"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: signedPayload,
		})
		var sc interface{ StatusCode() int }
		if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("Execute() error = %v, want HTTP 429", errExec)
		}
		if len(openaiExec.snapshotCalls()) != 0 {
			t.Fatalf("signed Antigravity request unexpectedly failed over to openai: %+v", openaiExec.snapshotCalls())
		}
	})

	t.Run("home_plugin_executor_blocked_for_signed_failover", func(t *testing.T) {
		agExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		agExec.resetCallsAndArmFailure("ag-home-f2-a", false, quotaErr)
		pluginExec := &issue8943Executor{id: "antigravity", scrubbing: true}

		disp := &issue8943HomePluginDispatcher{
			entries: []homeAuthDispatchResponse{
				{
					Model: model,
					Auth: Auth{
						ID:       "ag-home-f2-a",
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"},
					},
				},
				{
					Model:          model,
					ExecutorPlugin: "custom-plugin",
					Auth: Auth{
						ID:       "ag-home-f2-b",
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "rt-b", "access_token": "tok-b"},
					},
				},
			},
		}

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		mgr.SetRetryConfig(3, 30*time.Second, 0)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		mgr.SetHomePluginExecutorResolver(&issue8943PluginResolver{
			execs: map[string]ProviderExecutor{"custom-plugin": pluginExec},
		})
		mgr.RegisterExecutor(agExec)

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: signedPayload,
		})
		var sc interface{ StatusCode() int }
		if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("Execute() error = %v, want preserved HTTP 429", errExec)
		}
		if len(pluginExec.snapshotCalls()) != 0 {
			t.Fatalf("signed Antigravity request unexpectedly replayed onto Home plugin executor: %+v", pluginExec.snapshotCalls())
		}
	})

	t.Run("home_prepare_failure_blocks_plugin_executor_redispatch", func(t *testing.T) {
		prepErr := &Error{Code: "prepare_failed", Message: "transient prepare failure", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
		agExec := &issue8943Executor{
			id:            "antigravity",
			scrubbing:     true,
			prepareFailID: "ag-home-f2-prep-a",
			prepareErr:    prepErr,
		}
		pluginExec := &issue8943Executor{id: "antigravity", scrubbing: true}

		disp := &issue8943HomePluginDispatcher{
			entries: []homeAuthDispatchResponse{
				{
					Model: model,
					Auth: Auth{
						ID:       "ag-home-f2-prep-a",
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"},
					},
				},
				{
					Model:          model,
					ExecutorPlugin: "custom-plugin",
					Auth: Auth{
						ID:       "ag-home-f2-prep-b",
						Provider: "antigravity",
						Status:   StatusActive,
						Metadata: map[string]any{"refresh_token": "rt-b", "access_token": "tok-b"},
					},
				},
			},
		}

		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		mgr.SetRetryConfig(3, 30*time.Second, 0)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		mgr.SetHomePluginExecutorResolver(&issue8943PluginResolver{
			execs: map[string]ProviderExecutor{"custom-plugin": pluginExec},
		})
		mgr.RegisterExecutor(agExec)

		_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: signedPayload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want blocked plugin redispatch error")
		}
		if len(pluginExec.snapshotCalls()) != 0 {
			t.Fatalf("signed Antigravity request after prepare failure unexpectedly replayed onto Home plugin executor: %+v", pluginExec.snapshotCalls())
		}
	})

	t.Run("home_prepare_failure_on_plugin_or_openai_blocks_antigravity_redispatch", func(t *testing.T) {
		prepErr := &Error{Code: "prepare_failed", Message: "transient prepare failure", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
		for _, tc := range []struct {
			name          string
			firstProvider string
			firstPlugin   string
			providers     []string
		}{
			{name: "from_plugin", firstProvider: "antigravity", firstPlugin: "custom-plugin", providers: []string{"antigravity"}},
			{name: "from_openai", firstProvider: "openai", firstPlugin: "", providers: []string{"openai", "antigravity"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				firstID := "ag-home-f2-src-" + tc.name
				agExec := &issue8943Executor{
					id:            "antigravity",
					scrubbing:     true,
					prepareFailID: firstID,
					prepareErr:    prepErr,
				}
				openaiExec := &issue8943Executor{
					id:            "openai",
					prepareFailID: firstID,
					prepareErr:    prepErr,
				}
				pluginExec := &issue8943Executor{
					id:            "antigravity",
					scrubbing:     true,
					prepareFailID: firstID,
					prepareErr:    prepErr,
				}

				disp := &issue8943HomePluginDispatcher{
					entries: []homeAuthDispatchResponse{
						{
							Model:          model,
							ExecutorPlugin: tc.firstPlugin,
							Auth: Auth{
								ID:       firstID,
								Provider: tc.firstProvider,
								Status:   StatusActive,
								Metadata: map[string]any{"refresh_token": "rt-src", "access_token": "tok-src"},
							},
						},
						{
							Model: model,
							Auth: Auth{
								ID:       "ag-home-f2-target-" + tc.name,
								Provider: "antigravity",
								Status:   StatusActive,
								Metadata: map[string]any{"refresh_token": "rt-dst", "access_token": "tok-dst"},
							},
						},
					},
				}

				mgr := NewManager(nil, &RoundRobinSelector{}, nil)
				mgr.SetRetryConfig(3, 30*time.Second, 0)
				mgr.SetConfig(&internalconfig.Config{
					Home: internalconfig.HomeConfig{Enabled: true},
				})
				mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
				mgr.SetHomePluginExecutorResolver(&issue8943PluginResolver{
					execs: map[string]ProviderExecutor{"custom-plugin": pluginExec},
				})
				mgr.RegisterExecutor(agExec)
				mgr.RegisterExecutor(openaiExec)

				_, errExec := mgr.Execute(t.Context(), tc.providers, cliproxyexecutor.Request{
					Model:   model,
					Payload: signedPayload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					OriginalRequest: signedPayload,
				})
				if errExec == nil {
					t.Fatalf("%s: Execute() error = nil, want blocked redispatch", tc.name)
				}
				if len(agExec.snapshotCalls()) != 0 {
					t.Fatalf("%s: signed request unexpectedly replayed onto antigravity after incompatible source prepare failure: %+v", tc.name, agExec.snapshotCalls())
				}
			})
		}
	})

	t.Run("home_prepare_failure_then_same_auth_refresh_on_committed_b_succeeds", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: signedPayload,
		})
		scrubExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		authA := &Auth{ID: "ag-home-f2-refresh-a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"}}
		authB := &Auth{ID: "ag-home-f2-refresh-b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-b", "access_token": "tok-b"}}

		// Account A dispatched then fails prepare (uncommitted).
		recordRequestDispatchedAuth(ctx, "antigravity", scrubExec, authA.ID)
		// Account B dispatched, verified with scrubbing executor, then refreshes before commit and after commit.
		recordRequestDispatchedAuth(ctx, "antigravity", scrubExec, authB.ID)
		if errVerify := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", scrubExec, authB, false); errVerify != nil {
			t.Fatalf("verify B with scrubbing executor error = %v", errVerify)
		}
		// Nested refresh inside prepare (executor == nil) before commit must succeed for verified B.
		if errPreCommitRefresh := verifyAntigravityRequestCredential(ctx, "antigravity", authB, false); errPreCommitRefresh != nil {
			t.Fatalf("same-auth refresh on verified B before commit error = %v", errPreCommitRefresh)
		}
		// Commit B, then mid-execution same-auth refresh (executor == nil) must succeed.
		if errCommit := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", scrubExec, authB, true); errCommit != nil {
			t.Fatalf("commit B error = %v", errCommit)
		}
		if errPostCommitRefresh := verifyAntigravityRequestCredential(ctx, "antigravity", authB, false); errPostCommitRefresh != nil {
			t.Fatalf("same-auth refresh on committed B error = %v", errPostCommitRefresh)
		}
		// Explicit plugin redispatch (executor == nil via ForExecutor) back to a previously
		// verified auth must NEVER inherit the stale verifiedScrubbingIDs cache.
		if errPluginReplay := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", nil, authA, false); !isAntigravityCredentialReplayError(errPluginReplay) {
			t.Fatalf("explicit plugin redispatch after verified scrubbing check error = %v, want antigravityCredentialReplayError", errPluginReplay)
		}
	})

	t.Run("previously_verified_auth_redispatched_as_plugin_is_rejected", func(t *testing.T) {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: signedPayload,
		})
		scrubExec := &issue8943Executor{id: "antigravity", scrubbing: true}
		authA := &Auth{ID: "ag-home-f2-cache-a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"}}
		authB := &Auth{ID: "ag-home-f2-cache-b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "rt-b", "access_token": "tok-b"}}

		// B passes scrubbing verification once (e.g. prepare later fails before commit).
		if errVerifyB := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", scrubExec, authB, false); errVerifyB != nil {
			t.Fatalf("initial verify B error = %v", errVerifyB)
		}
		// A is committed.
		if errCommitA := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", scrubExec, authA, true); errCommitA != nil {
			t.Fatalf("commit A error = %v", errCommitA)
		}
		// Home subsequently redispatches B as a plugin (explicit nil executor via ForExecutor);
		// stale verifiedScrubbingIDs[B] must NOT allow plugin replay and must be evicted.
		if errPluginB := verifyAntigravityRequestCredentialForExecutor(ctx, "antigravity", nil, authB, false); !isAntigravityCredentialReplayError(errPluginB) {
			t.Fatalf("plugin redispatch to previously verified B error = %v, want antigravityCredentialReplayError", errPluginB)
		}
		attempts := requestAttemptedAuthsFromContext(ctx)
		attempts.mu.Lock()
		_, stillCached := attempts.verifiedScrubbingIDs[authB.ID]
		attempts.mu.Unlock()
		if stillCached {
			t.Fatalf("verifiedScrubbingIDs[%q] was not evicted after explicit plugin rejection", authB.ID)
		}
	})
}

func TestIssue8943_SignedRequestMaterialRestrictsCreditsFallbackToExecutedAuths(t *testing.T) {
	const model = "claude-sonnet-5-5-high"
	reg := registry.GetGlobalRegistry()
	idA := "ag-issue8943-credits-a"
	idB := "ag-issue8943-credits-b"
	idC := "ag-issue8943-credits-c"
	for _, id := range []string{idA, idB, idC} {
		reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
		cid := id
		t.Cleanup(func() {
			reg.UnregisterClient(cid)
			EvictAntigravityCreditsHint(cid)
		})
	}

	cfg := &internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	}
	mgr := NewManager(nil, &FillFirstSelector{}, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(&issue8943Executor{scrubbing: true})

	cooldownUntil := time.Now().Add(10 * time.Minute)
	newQuotaAuth := func(id string) *Auth {
		return &Auth{
			ID:       id,
			Provider: "antigravity",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				model: {
					Status:         StatusActive,
					Unavailable:    true,
					NextRetryAfter: cooldownUntil,
					Quota: QuotaState{
						Exceeded:      true,
						NextRecoverAt: cooldownUntil,
					},
				},
			},
		}
	}
	for _, id := range []string{idA, idB, idC} {
		regAuth, errReg := mgr.Register(t.Context(), newQuotaAuth(id))
		if errReg != nil {
			t.Fatalf("register %s: %v", id, errReg)
		}
		SetAntigravityCreditsHintForAuth(regAuth, AntigravityCreditsHint{Known: true, Available: true, CreditAmount: 100, MinCreditAmount: 1, UpdatedAt: time.Now()})
	}

	signedPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thought":true,"thoughtSignature":"sig-a-private"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)
	req := cliproxyexecutor.Request{Model: model, Payload: signedPayload}
	opts := cliproxyexecutor.Options{OriginalRequest: signedPayload}

	// Before any upstream execution, signed request must not spill onto unattempted cooled-down accounts.
	ctxNone := withAntigravityRequestCredentialTracking(t.Context(), req, opts)
	candsNone, errNone := mgr.findAllAntigravityCreditsCandidateAuths(ctxNone, model, opts)
	if errNone != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(none) error = %v", errNone)
	}
	if len(candsNone) != 0 {
		t.Fatalf("unattempted signed request candidates = %d, want 0", len(candsNone))
	}

	// A actually executed and hit a credits-eligible error; B was selected (attempted)
	// but rejected locally without executing a business request; C was never selected.
	// Only A may be admitted to credits fallback.
	ctxMixed := withAntigravityRequestCredentialTracking(t.Context(), req, opts)
	recordRequestAttemptedAuth(ctxMixed, idA)
	recordRequestExecutedAuth(ctxMixed, idA)
	recordRequestCreditsEligibleAuth(ctxMixed, idA)
	recordRequestAttemptedAuth(ctxMixed, idB)

	candsMixed, errMixed := mgr.findAllAntigravityCreditsCandidateAuths(ctxMixed, model, opts)
	if errMixed != nil {
		t.Fatalf("findAllAntigravityCreditsCandidateAuths(mixed) error = %v", errMixed)
	}
	if len(candsMixed) != 1 || candsMixed[0].auth.ID != idA {
		t.Fatalf("signed request candidates = %v, want only executed credential [%s]", candsMixed, idA)
	}
}

func TestIssue8943_InterceptorInjectedBoundMaterialBlocksFailover(t *testing.T) {
	const model = "gemini-4-neon"
	quotaReset := 2 * time.Hour
	quotaErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        "quota exhausted",
		retryAfter: &quotaReset,
	}
	initialSigned := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-a-private"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)

	cases := []struct {
		name         string
		injectedBody []byte
	}{
		{
			name:         "injected_continuation_token",
			injectedBody: []byte(`{"request":{"aicode":{"continuationToken":"injected-cont-tok"},"contents":[{"role":"user","parts":[{"text":"continue"}]}]}}`),
		},
		{
			name:         "injected_aicode_signature",
			injectedBody: []byte(`{"aicode":{"experience":"antigravity","thoughtSignature":"injected-aicode-sig"},"request":{"contents":[{"role":"user","parts":[{"text":"continue"}]}]}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(nil, &FillFirstSelector{}, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			exec := &issue8943Executor{scrubbing: true}
			exec.resetCallsAndArmFailure("", true, quotaErr)
			mgr.RegisterExecutor(exec)

			idA := "ag-f5-a-" + tc.name
			idB := "ag-f5-b-" + tc.name
			registerIssue8943Auth(t, mgr, idA, "antigravity", idA+"@example.com", model)
			registerIssue8943Auth(t, mgr, idB, "antigravity", idB+"@example.com", model)

			_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: initialSigned,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: initialSigned,
				RequestAfterAuthInterceptor: func(_ context.Context, _ cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: tc.injectedBody}
				},
			})
			var sc interface{ StatusCode() int }
			if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
				t.Fatalf("Execute() error = %v, want HTTP 429", errExec)
			}
			calls := exec.snapshotCalls()
			if len(calls) != 1 {
				t.Fatalf("calls = %+v, want exactly 1 attempt (interceptor-injected bound material must block failover)", calls)
			}
		})
	}
}

func TestIssue8943_HomePrepareFailureMarksCrossAccountFailoverOnNextDispatch(t *testing.T) {
	const model = "gemini-4-neon"
	signedPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-home-f6"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)
	prepErr := &Error{Code: "prepare_failed", Message: "transient prepare failure", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}

	for _, streamMode := range []bool{false, true} {
		modeName := "execute"
		if streamMode {
			modeName = "stream"
		}
		t.Run(modeName, func(t *testing.T) {
			exec := &issue8943Executor{
				id:            "antigravity",
				scrubbing:     true,
				prepareFailID: "ag-home-f6-a-" + modeName,
				prepareErr:    prepErr,
			}
			disp := &issue8943HomePluginDispatcher{
				entries: []homeAuthDispatchResponse{
					{
						Model: model,
						Auth: Auth{
							ID:       "ag-home-f6-a-" + modeName,
							Provider: "antigravity",
							Status:   StatusActive,
							Metadata: map[string]any{"refresh_token": "rt-a", "access_token": "tok-a"},
						},
					},
					{
						Model: model,
						Auth: Auth{
							ID:       "ag-home-f6-b-" + modeName,
							Provider: "antigravity",
							Status:   StatusActive,
							Metadata: map[string]any{"refresh_token": "rt-b", "access_token": "tok-b"},
						},
					},
				},
			}

			mgr := NewManager(nil, &RoundRobinSelector{}, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			mgr.RegisterExecutor(exec)

			req := cliproxyexecutor.Request{Model: model, Payload: signedPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				Stream:          streamMode,
				OriginalRequest: signedPayload,
			}
			var errRun error
			if !streamMode {
				_, errRun = mgr.Execute(t.Context(), []string{"antigravity"}, req, opts)
			} else {
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, req, opts)
				if errStream != nil {
					errRun = errStream
				} else {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
						}
					}
				}
			}
			if errRun != nil {
				t.Fatalf("%s error = %v, want nil after Home redispatch", modeName, errRun)
			}
			calls := exec.snapshotCalls()
			if len(calls) != 1 || calls[0].authID != "ag-home-f6-b-"+modeName {
				t.Fatalf("calls = %+v, want single execution on ag-home-f6-b-%s", calls, modeName)
			}
			if !calls[0].crossAccount {
				t.Fatalf("Home redispatch after prepare failure did not set CrossAccountFailoverMetadataKey: %+v", calls[0])
			}
		})
	}
}

func TestIssue8943_ClaudeToolUseInputNestedToolResponseSignatureStaysBound(t *testing.T) {
	toolResultPayload := []byte(`{"model":"claude-sonnet-5-5-high","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"output","thoughtSignature":"unscrubbed-tool-result-sig"}]}]}]}`)
	if boundTR, signedTR := classifyAntigravityRequestMaterialForFormat(sdktranslator.FormatClaude, toolResultPayload); !boundTR {
		t.Fatalf("classifyAntigravityRequestMaterialForFormat(FormatClaude, tool_result.content[].thoughtSignature) = (bound=%v, signed=%v), want bound=true", boundTR, signedTR)
	}

	payload := []byte(`{"model":"claude-sonnet-5-5-high","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"inspect","input":{"toolResponse":{"signature":"unscrubbed-arg-sig"}}}]},{"role":"user","content":"continue"}]}`)
	bound, signed := classifyAntigravityRequestMaterialForFormat(sdktranslator.FormatClaude, payload)
	if !bound {
		t.Fatalf("classifyAntigravityRequestMaterialForFormat(FormatClaude, tool_use.input.toolResponse.signature) = (bound=%v, signed=%v), want bound=true", bound, signed)
	}

	const model = "claude-sonnet-5-5-high"
	quotaReset := 2 * time.Hour
	quotaErr := &issue8943StatusError{
		code:       http.StatusTooManyRequests,
		msg:        "quota exhausted",
		retryAfter: &quotaReset,
	}
	mgr := NewManager(nil, &FillFirstSelector{}, nil)
	mgr.SetRetryConfig(3, 30*time.Second, 0)
	exec := &issue8943Executor{scrubbing: true}
	exec.resetCallsAndArmFailure("", true, quotaErr)
	mgr.RegisterExecutor(exec)

	registerIssue8943Auth(t, mgr, "ag-f1-tooluse-a", "antigravity", "tooluse-a@example.com", model)
	registerIssue8943Auth(t, mgr, "ag-f1-tooluse-b", "antigravity", "tooluse-b@example.com", model)

	_, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: payload,
	})
	var sc interface{ StatusCode() int }
	if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("Execute() error = %v, want HTTP 429", errExec)
	}
	if calls := exec.snapshotCalls(); len(calls) != 1 {
		t.Fatalf("calls = %+v, want exactly 1 attempt (Claude tool_use.input signature must remain bound)", calls)
	}
}

func TestIssue8943_FirstErrorProactiveRefreshRevokedGrant401LocksSignedRequest(t *testing.T) {
	const model = "gemini-4-neon"
	revokedErr := &antigravityOAuthRefreshStatusErr{
		code:                 http.StatusUnauthorized,
		msg:                  "invalid_grant",
		cause:                antigravity.TerminalOAuthGrantError("invalid_grant"),
		terminalUnauthorized: true,
		credentialScoped:     true,
	}
	signedPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-a-private"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)

	for _, streamMode := range []bool{false, true} {
		modeName := "execute"
		if streamMode {
			modeName = "stream"
		}
		t.Run(modeName, func(t *testing.T) {
			mgr := NewManager(nil, &FillFirstSelector{}, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			exec := &issue8943Executor{scrubbing: true}
			exec.resetCallsAndArmFailure("", true, revokedErr)
			mgr.RegisterExecutor(exec)

			registerIssue8943Auth(t, mgr, "ag-f3-revoked-a-"+modeName, "antigravity", "f3-a@example.com", model)
			registerIssue8943Auth(t, mgr, "ag-f3-revoked-b-"+modeName, "antigravity", "f3-b@example.com", model)

			req := cliproxyexecutor.Request{Model: model, Payload: signedPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				Stream:          streamMode,
				OriginalRequest: signedPayload,
			}
			var errRun error
			if !streamMode {
				_, errRun = mgr.Execute(t.Context(), []string{"antigravity"}, req, opts)
			} else {
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, req, opts)
				if errStream != nil {
					errRun = errStream
				} else {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
						}
					}
				}
			}
			var sc interface{ StatusCode() int }
			if !errors.As(errRun, &sc) || sc.StatusCode() != http.StatusUnauthorized {
				t.Fatalf("%s error = %v, want HTTP 401", modeName, errRun)
			}
			if calls := exec.snapshotCalls(); len(calls) != 1 {
				t.Fatalf("%s calls = %+v, want exactly 1 attempt (initial revoked-grant 401 must lock signed request)", modeName, calls)
			}
		})

		t.Run("prepare_request_auth_"+modeName, func(t *testing.T) {
			mgr := NewManager(nil, &FillFirstSelector{}, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			firstID := "ag-f3-prep-revoked-a-" + modeName
			secondID := "ag-f3-prep-revoked-b-" + modeName
			exec := &issue8943Executor{
				scrubbing:     true,
				prepareFailID: firstID,
				prepareErr:    revokedErr,
			}
			mgr.RegisterExecutor(exec)

			registerIssue8943Auth(t, mgr, firstID, "antigravity", "f3-prep-a@example.com", model)
			registerIssue8943Auth(t, mgr, secondID, "antigravity", "f3-prep-b@example.com", model)
			if a, ok := mgr.GetByID(firstID); ok {
				a.Attributes = map[string]string{"priority": "20"}
				_, _ = mgr.Update(t.Context(), a)
			}

			req := cliproxyexecutor.Request{Model: model, Payload: signedPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				Stream:          streamMode,
				OriginalRequest: signedPayload,
			}
			var errRun error
			if !streamMode {
				_, errRun = mgr.Execute(t.Context(), []string{"antigravity"}, req, opts)
			} else {
				res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, req, opts)
				if errStream != nil {
					errRun = errStream
				} else {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
						}
					}
				}
			}
			var sc interface{ StatusCode() int }
			if !errors.As(errRun, &sc) || sc.StatusCode() != http.StatusUnauthorized {
				t.Fatalf("prepare %s error = %v, want HTTP 401", modeName, errRun)
			}
			if calls := exec.snapshotCalls(); len(calls) != 0 {
				t.Fatalf("prepare %s calls = %+v, want 0 execution calls (PrepareRequestAuth revoked-grant 401 must lock signed request before sibling B)", modeName, calls)
			}
		})
	}
}
