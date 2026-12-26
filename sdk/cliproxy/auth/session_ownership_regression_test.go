package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravitySessionPrefersLatestOverStaleExactBinding(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	a := &Auth{ID: "account-a", Provider: "antigravity", Status: StatusActive}
	b := &Auth{ID: "account-b", Provider: "antigravity", Status: StatusActive}
	c := &Auth{ID: "account-c", Provider: "antigravity", Status: StatusActive}
	const modelA, modelB = "gemini-3-flash", "claude-sonnet-4-6"
	opts := func(caller string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			Headers:         http.Header{"X-Session-Id": {"stale-exact"}},
			OriginalRequest: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn"}]}]}}`),
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller},
		}
	}
	id, _, _ := extractExplicitSessionIDsWithAliases(opts("").Headers, opts("").OriginalRequest, opts("").Metadata)
	id = cliproxysession.BoundSessionIdentity(id)
	if id == "" {
		t.Fatal("test request did not provide an explicit session")
	}
	for _, caller := range []string{"", "caller-a"} {
		exactKey := sessionAffinityCacheKey("antigravity", id, modelA, caller)
		latestKey := sessionAffinityCacheKey("antigravity", id, modelB, caller)
		selector.cache.setSessionAliasesPreserveForeignOwners(a.ID, "antigravity", id, exactKey, false, []string{exactKey}, nil, caller)
		selector.cache.setSessionAliasesPreserveForeignOwners(b.ID, "antigravity", id, latestKey, false, []string{latestKey}, nil, caller)
		if authID, ok := selector.cache.Get(exactKey); !ok || authID != b.ID {
			t.Fatalf("sibling binding = (%q, %t), want verified new owner %q", authID, ok, b.ID)
		}
		// Simulate a legacy cache key that does not participate in selection ordering.
		selector.cache.CompareAndDelete(exactKey, b.ID)
		selector.cache.Set(exactKey, a.ID)
		if got, ok := selector.boundAuthForRequest([]string{"antigravity"}, modelA, opts(caller)); !ok || got != b.ID {
			t.Fatalf("boundAuthForRequest() = (%q, %t), want %q", got, ok, b.ID)
		}
		if caller == "" {
			if got, status := selector.LookupAffinity("antigravity", modelA, id); got != b.ID || status != "bound" {
				t.Fatalf("LookupAffinity() = (%q, %q), want latest credential", got, status)
			}
		}
		keepalive := opts(caller)
		keepalive.OriginalRequest = []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if got, err := selector.Pick(t.Context(), "antigravity", modelA, keepalive, []*Auth{a, b}); err != nil || got == nil || got.ID != b.ID {
			t.Fatalf("keepalive Pick() = (%v, %v), want latest credential", got, err)
		}
		if got, ok := selector.cache.Get(exactKey); !ok || got != a.ID {
			t.Fatalf("keepalive unexpectedly changed exact binding: (%q, %t)", got, ok)
		}
		if got, err := selector.Pick(t.Context(), "antigravity", modelA, opts(caller), []*Auth{a, b}); err != nil || got == nil || got.ID != b.ID {
			t.Fatalf("Pick() = (%v, %v), want latest credential", got, err)
		}
		if got, err := selector.Pick(t.Context(), "antigravity", modelA, opts(caller), []*Auth{a}); err == nil || got != nil {
			t.Fatalf("Pick() = (%v, %v), must not fall back to the stale account", got, err)
		}
	}
	if got, err := selector.Pick(t.Context(), "antigravity", modelA, opts("caller-b"), []*Auth{c}); err != nil || got == nil || got.ID != c.ID {
		t.Fatalf("another caller inherited the session: Pick() = (%v, %v)", got, err)
	}
}

func TestMixedLCPRollbackTouchesOnlyMatchedNamespace(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	ag := &Auth{ID: "ag", Provider: "antigravity", Status: StatusActive}
	other := &Auth{ID: "other", Provider: "claude", Status: StatusActive}
	model := "gemini-3-flash"
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"answer"}]},{"role":"user","parts":[{"text":"second"}]}]}}`)
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: payload,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-rollback"},
	}
	mixedNS := lcpAffinityNamespace("mixed", model, opts.Metadata)
	agNS := lcpAffinityNamespace("antigravity", model, opts.Metadata)
	turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, payload)
	fp, minPrefix, tail, env := selector.matcher.PrepareExt(turns)
	first := selector.matcher.BindFingerprintsWithContext(mixedNS, fp, tail, env, minPrefix, ag.ID)
	second := selector.matcher.BindFingerprintsWithSessionID(agNS, fp, tail, env, minPrefix, ag.ID, first.SessionID)
	if first.SessionID == "" || second.SessionID == "" || second.AccessNumber <= first.AccessNumber {
		t.Fatalf("could not seed independent generations: mixed=%+v ag=%+v", first, second)
	}
	got, err := selector.Pick(t.Context(), "mixed", model, opts, []*Auth{ag, other})
	if err != nil || got == nil || got.ID != ag.ID {
		t.Fatalf("Pick() = (%v, %v), want AG owner", got, err)
	}
	if _, exists := opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey]; exists {
		t.Fatal("untouched mixed namespace inherited the AG generation")
	}
	if gen, _ := opts.Metadata[lcpAntigravityMirrorGenerationMetadataKey].(uint64); gen <= second.AccessNumber {
		t.Fatalf("mirror generation = %d, want selection generation newer than %d", gen, second.AccessNumber)
	}
	selector.OnResult(Result{AuthID: ag.ID, Provider: "antigravity", Model: model, Options: opts, Error: &Error{HTTPStatus: http.StatusTooManyRequests}})
	if _, ok := selector.matcher.PeekFingerprintsWithContext(agNS, fp, tail, env, minPrefix); ok {
		t.Fatal("credential-attributed failure did not remove the touched AG binding")
	}
	if match, ok := selector.matcher.PeekFingerprintsWithContext(mixedNS, fp, tail, env, minPrefix); !ok || match.AccessNumber != first.AccessNumber {
		t.Fatalf("rollback removed or changed the untouched mixed binding: %+v, %t", match, ok)
	}
}

func TestAntigravityRequestRejectsOtherAccountBeforeRoutePlanning(t *testing.T) {
	ctx := withRequestAttemptedAuths(t.Context())
	first := &Auth{ID: "stable-id", Metadata: map[string]any{"refresh_token": "first-grant", "access_token": "first-token"}}
	refreshed := &Auth{ID: first.ID, Metadata: map[string]any{"refresh_token": "first-grant", "access_token": "second-token"}}
	replaced := &Auth{ID: first.ID, Metadata: map[string]any{"refresh_token": "other-grant"}}
	check := func(provider string, credential *Auth) error {
		_, _, err := prepareRequestAfterAuth(ctx, nil, credential, provider, cliproxyexecutor.Request{}, cliproxyexecutor.Options{}, "")
		return err
	}
	if err := check("antigravity", first); err != nil {
		t.Fatal(err)
	}
	if err := check("antigravity", refreshed); err != nil {
		t.Fatalf("same grant after refresh was blocked: %v", err)
	}
	for _, attempt := range []struct {
		provider string
		auth     *Auth
	}{{"antigravity", replaced}, {"openai", first}} {
		if err := check(attempt.provider, attempt.auth); !isRequestStopError(err) {
			t.Fatalf("different account/provider was not stopped: %v", err)
		}
	}
}

func TestAntigravityRequestAllowsOrdinaryFailoverButLocksOnUnauthorized(t *testing.T) {
	a := &Auth{ID: "a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-a", "access_token": "access-a"}}
	b := &Auth{ID: "b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-b"}}
	openaiAuth := &Auth{ID: "o", Provider: "openai"}
	scrubbingExec := &issue8943Executor{id: "antigravity", scrubbing: true}
	nonScrubbingExec := &issue8943Executor{id: "antigravity", scrubbing: false}
	cases := []struct {
		name                      string
		req                       cliproxyexecutor.Request
		wantBlockWithScrubExec    bool
		wantBlockWithoutScrubExec bool
		wantBlockCrossProvider    bool
	}{
		{
			name: "plain",
			req:  cliproxyexecutor.Request{Payload: []byte(`{"contents":[{"role":"user","parts":[{"functionCall":{"args":{"signature":"ordinary tool data"}}}]}]}`)},
		},
		{
			name:                      "thought_signature_allows_only_scrubbing_antigravity_failover",
			req:                       cliproxyexecutor.Request{Payload: []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"private"}]}]}`)},
			wantBlockWithScrubExec:    false,
			wantBlockWithoutScrubExec: true,
			wantBlockCrossProvider:    true,
		},
		{
			name:                      "continuation_token_blocks_ordinary_failover",
			req:                       cliproxyexecutor.Request{Payload: []byte(`{"request":{"aicode":{"continuationToken":"cont-private"}}}`)},
			wantBlockWithScrubExec:    true,
			wantBlockWithoutScrubExec: true,
			wantBlockCrossProvider:    true,
		},
	}
	for _, tc := range cases {
		ctx := withAntigravityRequestCredentialTracking(t.Context(), tc.req, cliproxyexecutor.Options{})
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, a.Provider, scrubbingExec, a, true); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, b.Provider, scrubbingExec, b, false); (err != nil) != tc.wantBlockWithScrubExec {
			t.Fatalf("%s (scrubbing exec): unexpected retry decision: %v", tc.name, err)
		}
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, b.Provider, nonScrubbingExec, b, false); (err != nil) != tc.wantBlockWithoutScrubExec {
			t.Fatalf("%s (non-scrubbing exec): unexpected retry decision: %v", tc.name, err)
		}
		if err := verifyAntigravityRequestCredentialForExecutor(ctx, openaiAuth.Provider, scrubbingExec, openaiAuth, false); (err != nil) != tc.wantBlockCrossProvider {
			t.Fatalf("%s (cross-provider): unexpected retry decision: %v", tc.name, err)
		}
		lockAntigravityRequestAfterUnauthorized(ctx, a.Provider, &Error{HTTPStatus: http.StatusUnauthorized})
		if err := verifyAntigravityRequestCredential(ctx, b.Provider, b, false); !isRequestStopError(err) {
			t.Fatalf("unauthorized attempt could switch accounts: %v", err)
		}
		refreshed := a.Clone()
		refreshed.Metadata["refresh_token"] = "rotated-a"
		refreshed.Metadata["access_token"] = "renewed-a"
		if err := verifyPreparedAntigravityCredential(ctx, a.Provider, a, refreshed); !isRequestStopError(err) {
			t.Fatalf("unproven replacement was accepted: %v", err)
		}
		RecordAntigravityOAuthRefresh(a, refreshed)
		if err := verifyPreparedAntigravityCredential(ctx, a.Provider, a, refreshed); err != nil {
			t.Fatalf("verified same-account refresh was rejected: %v", err)
		}
		refreshed.Attributes = map[string]string{"base_url": "https://other.example"}
		if err := verifyPreparedAntigravityCredential(ctx, a.Provider, a, refreshed); !isRequestStopError(err) {
			t.Fatalf("OAuth renewal allowed a route replacement: %v", err)
		}
	}
}

func TestHomeImplicitSessionWithoutLCPIsCallerScoped(t *testing.T) {
	m := NewManager(nil, nil, nil)
	resolve := func(caller, payload string) string {
		return m.resolveHomeDispatchSession(cliproxyexecutor.Options{OriginalRequest: []byte(payload), Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller}}).sessionID
	}
	const first = `{"messages":[{"role":"user","content":"first"}]}`
	const second = `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}]}`
	id := resolve("caller-a", first)
	if id == "" || resolve("caller-a", second) != id || resolve("caller-b", second) == id {
		t.Fatal("Home did not retain the no-LCP implicit session within the caller boundary")
	}
}

func TestHomeLCPRequiresConcreteProviderAndSameCaller(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	model := "claude-sonnet-4-6"
	payload := []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"second"}]}`)
	opts := func(caller string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller, cliproxyexecutor.RequestedModelMetadataKey: model},
		}
	}
	routed := withHomeAffinityProvider(opts("caller-a"), []string{"antigravity"})
	first := manager.resolveHomeDispatchSession(routed)
	if first.sessionID == "" {
		t.Fatal("trusted Claude-to-Antigravity route did not produce an LCP session")
	}
	selector.OnResult(Result{AuthID: "ag-a", Provider: "antigravity", Model: model, Options: routed, Success: true})
	if same := manager.resolveHomeDispatchSession(withHomeAffinityProvider(opts("caller-a"), []string{"antigravity"})); same.sessionID != first.sessionID || same.matchedLCPAuthID != "ag-a" {
		t.Fatalf("trusted same-caller route did not reuse its binding: %+v", same)
	}
	if unknown := manager.resolveHomeDispatchSession(opts("caller-a")); unknown.sessionID == "" || unknown.sessionID == first.sessionID || isRealHomeBoundAuthID(unknown.matchedLCPAuthID) {
		t.Fatalf("unverified provider should get an isolated pending Home route: %+v", unknown)
	}
	for _, o := range []cliproxyexecutor.Options{
		withHomeAffinityProvider(opts("caller-a"), []string{"claude"}),
		withHomeAffinityProvider(opts("caller-b"), []string{"antigravity"}),
	} {
		if isolated := manager.resolveHomeDispatchSession(o); isolated.sessionID == "" || isolated.sessionID == first.sessionID || isolated.matchedLCPAuthID == "ag-a" {
			t.Fatalf("another provider or caller inherited the AG session: %+v", isolated)
		}
	}
}

func TestReleaseVerifiedAliasDoesNotCrossCallerScope(t *testing.T) {
	s := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer s.Stop()
	const id, alias, provider = "session:release-scope-cascade", "header:release-scope-alias", "antigravity"
	keyA := sessionAffinityCacheKey(provider, id, "model-1", "caller-a")
	keyAlias := sessionAffinityCacheKey(provider, alias, "model-1", "caller-a")
	keyOtherModel := sessionAffinityCacheKey(provider, id, "model-2", "caller-a")
	keyOtherCaller := sessionAffinityCacheKey(provider, id, "model-2", "caller-b")
	s.cache.setSessionAliasesPreserveForeignOwners("account-a", provider, id, keyA, false, []string{keyA}, []sessionAliasCandidate{{sessionID: alias, cacheKey: keyAlias, verifiedSameSession: true}}, "caller-a")
	s.cache.setSessionAliasesPreserveForeignOwners("account-a", provider, id, keyOtherModel, false, []string{keyOtherModel}, nil, "caller-a")
	s.cache.setSessionAliasesPreserveForeignOwners("account-b", provider, id, keyOtherCaller, false, []string{keyOtherCaller}, nil, "caller-b")
	epoch := s.cache.InvalidationEpoch()
	if got := s.InvalidateSession(alias); got.CacheRemoved != 2 {
		t.Fatalf("release of verified alias removed %d groups, want both models for caller-a", got.CacheRemoved)
	}
	if got, ok := s.cache.Get(keyOtherCaller); !ok || got != "account-b" {
		t.Fatal("alias release crossed caller scopes")
	}
	if prev, _, found := s.cache.releasedSessionHistory([]string{provider}, []string{id}, "caller-a"); !found || prev != "account-a" {
		t.Fatalf("released history = %q, %t", prev, found)
	}
	if _, _, found := s.cache.releasedSessionHistory([]string{provider}, []string{id}, "caller-b"); found {
		t.Fatal("released history crossed caller scopes")
	}
	if s.cache.setSessionAliasesPreserveForeignOwnersIfEpoch("account-a", provider, id, keyOtherModel, false, []string{keyOtherModel}, nil, nil, epoch, []string{id}, "caller-a") {
		t.Fatal("in-flight canonical bind resurrected the released alias group")
	}
	if !s.cache.setSessionAliasesPreserveForeignOwnersIfEpoch("account-b", provider, id, keyOtherCaller, false, []string{keyOtherCaller}, nil, nil, epoch, []string{id}, "caller-b") {
		t.Fatal("the release watermark blocked another caller's canonical bind")
	}
}

type homeOwnershipRouteDispatcher struct {
	homeVertexDispatchStub
	pinned []string
	auths  []Auth
}

func (d *homeOwnershipRouteDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, sessionID, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pinned string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sessionIDs) >= len(d.auths) {
		return nil, errors.New("unexpected redispatch")
	}
	auth := d.auths[len(d.sessionIDs)]
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.pinned = append(d.pinned, pinned)
	return json.Marshal(homeAuthDispatchResponse{Auth: auth})
}

func TestExecuteHomeDefaultRoutePinsImplicitSessionToVerifiedProviderAndCaller(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &homeOwnershipRouteDispatcher{auths: []Auth{
		{ID: "vertex-a", Provider: "vertex"}, {ID: "vertex-a", Provider: "vertex"},
		{ID: "vertex-b", Provider: "vertex"}, {ID: "vertex-a", Provider: "google"},
	}}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	calls := 0
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "vertex"},
		onExecute: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			calls++
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"ack"}]},{"role":"user","parts":[{"text":"second"}]}]}`)
	execute := func(caller string) error {
		_, err := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{Model: "gemini-2.5-pro", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatGemini,
			Headers:      http.Header{"Authorization": {"Bearer " + caller}},
		})
		return err
	}
	for _, caller := range []string{"caller-a", "caller-a", "caller-b"} {
		if err := execute(caller); err != nil {
			t.Fatalf("ordinary Home dispatch for %s failed: %v", caller, err)
		}
	}
	if err := execute("caller-a"); err == nil {
		t.Fatal("same auth ID under a different provider reached the executor")
	}
	if len(dispatcher.sessionIDs) != 4 || calls != 3 {
		t.Fatalf("dispatches = %v, upstream executions = %d", dispatcher.sessionIDs, calls)
	}
	first, second, third := dispatcher.sessionIDs[0], dispatcher.sessionIDs[1], dispatcher.sessionIDs[2]
	if first == "" || second != first || third == "" || third == first || dispatcher.pinned[1] != "vertex-a" || dispatcher.pinned[2] != "" || dispatcher.pinned[3] != "vertex-a" {
		t.Fatalf("sessions = %v, pins = %v", dispatcher.sessionIDs, dispatcher.pinned)
	}
}

type ownershipPreparer struct {
	calls   int
	replace bool
}

func (*ownershipPreparer) ShouldPrepareRequestAuth(*Auth) bool { return true }
func (p *ownershipPreparer) PrepareRequestAuth(_ context.Context, auth *Auth) (*Auth, error) {
	p.calls++
	if p.replace {
		auth.ID = "different-account"
	}
	return auth, nil
}

func TestAntigravityPreparationChecksExistingBindingBeforeAndAfterPreparer(t *testing.T) {
	m := NewManager(nil, nil, nil)
	ctx := withRequestAttemptedAuths(t.Context())
	makeAuth := func(id string) *Auth {
		return &Auth{ID: id, Provider: "antigravity", Metadata: map[string]any{"refresh_token": id + "-grant"}}
	}
	a, b := makeAuth("prep-owner-a"), makeAuth("prep-owner-b")
	if _, err := m.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareRequestAfterAuth(ctx, nil, a, a.Provider, cliproxyexecutor.Request{}, cliproxyexecutor.Options{}, ""); err != nil {
		t.Fatal(err)
	}
	p := &ownershipPreparer{replace: true}
	if _, err := m.PrepareRequestAuth(ctx, p, b); !isRequestStopError(err) || p.calls != 0 {
		t.Fatalf("preparing another account: calls=%d err=%v", p.calls, err)
	}
	if _, err := m.PrepareRequestAuth(ctx, p, a); !isRequestStopError(err) || p.calls != 1 {
		t.Fatalf("preparer substituted another account: calls=%d err=%v", p.calls, err)
	}
}

func TestAntigravityUnauthorizedRefreshPropagatesExplicitPolicyStop(t *testing.T) {
	const model, id = "gemini-2.5-pro", "policy-stop-refresh-ag"
	stop := errors.New("explicit stop from refresh")
	exec := &unauthorizedRefreshExecutor{id: "antigravity", tokenInvalid: map[string]struct{}{"stale": {}}, refreshErr: wrapRequestStopError(stop)}
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(exec)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if _, err := m.Register(t.Context(), &Auth{ID: id, Provider: "antigravity", Metadata: map[string]any{"access_token": "stale", "refresh_token": "stable-grant"}}); err != nil {
		t.Fatal(err)
	}
	_, err := m.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if !errors.Is(err, stop) || exec.RefreshCalls() != 1 || len(exec.ExecuteCalls()) != 1 {
		t.Fatalf("refresh stop was swallowed: err=%v refreshes=%d executions=%v", err, exec.RefreshCalls(), exec.ExecuteCalls())
	}
}

func TestReleasePreventsLateMixedLCPResultFromRecreatingUntouchedMirror(t *testing.T) {
	s := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer s.Stop()
	const model = "gemini-3-flash"
	ag := &Auth{ID: "ag-release", Provider: "antigravity", Status: StatusActive}
	other := &Auth{ID: "other-release", Provider: "claude", Status: StatusActive}
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"text":"answer"}]},{"role":"user","parts":[{"text":"second"}]}]}}`)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, OriginalRequest: payload, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "release-mixed"}}
	turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, payload)
	fp, minPrefix, tail, env := s.matcher.PrepareExt(turns)
	agNS := lcpAffinityNamespace("antigravity", model, opts.Metadata)
	mixedNS := lcpAffinityNamespace("mixed", model, opts.Metadata)
	bound := s.matcher.BindFingerprintsWithContext(agNS, fp, tail, env, minPrefix, ag.ID)
	if auth, err := s.Pick(t.Context(), "mixed", model, opts, []*Auth{ag, other}); err != nil || auth == nil || auth.ID != ag.ID {
		t.Fatalf("Pick = (%v, %v)", auth, err)
	}
	if gen, _ := opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey].(uint64); gen != 0 {
		t.Fatalf("untouched mixed namespace unexpectedly got a rollback generation: %d", gen)
	}
	if release := s.InvalidateSession(bound.SessionID); release.LCPRemoved != 1 {
		t.Fatalf("InvalidateSession removed %d LCP groups, want 1", release.LCPRemoved)
	}
	s.OnResult(Result{AuthID: ag.ID, Provider: "antigravity", Model: model, Options: opts, Success: true})
	for _, ns := range []string{mixedNS, agNS} {
		if _, ok := s.matcher.PeekFingerprintsWithContext(ns, fp, tail, env, minPrefix); ok {
			t.Fatalf("late success recreated released session in %s", ns)
		}
	}
}

func TestAntigravityRequestCredentialScopeSetAndMetadataBackfill(t *testing.T) {
	const (
		scopeCloud  = "https://www.googleapis.com/auth/cloud-platform"
		scopeAICode = "https://www.googleapis.com/auth/aicode"
	)

	baseCredential := func() *Auth {
		return &Auth{
			ID:       "ag-same-account",
			Provider: "antigravity",
			Metadata: map[string]any{
				"refresh_token": "grant-stable",
				"access_token":  "access-v1",
				"account_id":    "acct-1",
				"project_id":    "proj-1",
				"scope":         scopeCloud + " " + scopeAICode,
			},
		}
	}

	verify := func(t *testing.T, before, after *Auth) error {
		t.Helper()
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{}, cliproxyexecutor.Options{})
		if errCommit := verifyAntigravityRequestCredential(ctx, before.Provider, before, true); errCommit != nil {
			t.Fatalf("commit before credential: %v", errCommit)
		}
		return verifyPreparedAntigravityCredential(ctx, before.Provider, before, after)
	}

	assertRejected503 := func(t *testing.T, err error) {
		t.Helper()
		if !isRequestStopError(err) || !isAntigravityCredentialReplayError(err) || statusCodeFromError(err) != http.StatusServiceUnavailable {
			t.Fatalf("err = %v (status=%d, stop=%t, replay=%t), want HTTP 503 replay stop error", err, statusCodeFromError(err), isRequestStopError(err), isAntigravityCredentialReplayError(err))
		}
	}

	t.Run("allows reordered and whitespace-normalized OAuth scope set", func(t *testing.T) {
		before := baseCredential()
		after := before.Clone()
		after.Metadata["access_token"] = "access-v2"
		after.Metadata["scope"] = "  " + scopeAICode + "   " + scopeCloud + "  " + scopeAICode
		if err := verify(t, before, after); err != nil {
			t.Fatalf("reordered scope was rejected: %v", err)
		}
	})

	t.Run("allows empty-to-non-empty email and aicode_scope_granted backfill on matching identity", func(t *testing.T) {
		before := baseCredential()
		after := before.Clone()
		after.Metadata["access_token"] = "access-v2"
		after.Metadata["email"] = "User@Example.com"
		after.Attributes = map[string]string{"email": "user@example.com"}
		after.Metadata["aicode_scope_granted"] = true
		if err := verify(t, before, after); err != nil {
			t.Fatalf("same-account metadata backfill was rejected: %v", err)
		}
	})

	t.Run("allows lazy aicode_scope_granted backfill when scope is absent", func(t *testing.T) {
		for _, granted := range []bool{true, false} {
			before := baseCredential()
			delete(before.Metadata, "scope")
			after := before.Clone()
			after.Metadata["aicode_scope_granted"] = granted
			if err := verify(t, before, after); err != nil {
				t.Fatalf("lazy aicode_scope_granted=%t backfill was rejected: %v", granted, err)
			}
		}
	})

	t.Run("allows rotated refresh_token with verified lineage plus scope reorder and backfill", func(t *testing.T) {
		before := baseCredential()
		after := before.Clone()
		after.Metadata["refresh_token"] = "grant-rotated"
		after.Metadata["access_token"] = "access-v2"
		after.Metadata["scope"] = scopeAICode + " " + scopeCloud
		after.Metadata["email"] = "user@example.com"
		after.Metadata["aicode_scope_granted"] = true
		RecordAntigravityOAuthRefresh(before, after)
		if err := verify(t, before, after); err != nil {
			t.Fatalf("verified refresh with scope reorder and backfill was rejected: %v", err)
		}
	})

	t.Run("allows case-normalized email sync into attributes", func(t *testing.T) {
		before := baseCredential()
		before.Metadata["email"] = "User@Example.com"
		after := before.Clone()
		after.Metadata["email"] = "user@example.com"
		after.Attributes = map[string]string{"email": "user@example.com"}
		if err := verify(t, before, after); err != nil {
			t.Fatalf("case-normalized email sync was rejected: %v", err)
		}
	})

	t.Run("rejects added or removed scope tokens", func(t *testing.T) {
		before := baseCredential()
		removed := before.Clone()
		removed.Metadata["scope"] = scopeCloud
		assertRejected503(t, verify(t, before, removed))

		added := before.Clone()
		added.Metadata["scope"] = scopeCloud + " " + scopeAICode + " openid"
		assertRejected503(t, verify(t, before, added))

		emptyBefore := baseCredential()
		delete(emptyBefore.Metadata, "scope")
		populatedAfter := emptyBefore.Clone()
		populatedAfter.Metadata["scope"] = scopeAICode
		assertRejected503(t, verify(t, emptyBefore, populatedAfter))
	})

	t.Run("rejects email change, removal, or conflicting metadata and attributes", func(t *testing.T) {
		before := baseCredential()
		before.Metadata["email"] = "alice@example.com"

		changed := before.Clone()
		changed.Metadata["email"] = "bob@example.com"
		assertRejected503(t, verify(t, before, changed))

		cleared := before.Clone()
		delete(cleared.Metadata, "email")
		assertRejected503(t, verify(t, before, cleared))

		beforeEmpty := baseCredential()
		conflicting := beforeEmpty.Clone()
		conflicting.Metadata["email"] = "alice@example.com"
		conflicting.Attributes = map[string]string{"email": "bob@example.com"}
		assertRejected503(t, verify(t, beforeEmpty, conflicting))
	})

	t.Run("rejects aicode_scope_granted flip, removal, or contradiction with known scope", func(t *testing.T) {
		beforeTrue := baseCredential()
		beforeTrue.Metadata["aicode_scope_granted"] = true
		flipped := beforeTrue.Clone()
		flipped.Metadata["aicode_scope_granted"] = false
		assertRejected503(t, verify(t, beforeTrue, flipped))

		cleared := beforeTrue.Clone()
		delete(cleared.Metadata, "aicode_scope_granted")
		assertRejected503(t, verify(t, beforeTrue, cleared))

		beforeNoAICodeScope := baseCredential()
		beforeNoAICodeScope.Metadata["scope"] = scopeCloud
		contradictory := beforeNoAICodeScope.Clone()
		contradictory.Metadata["aicode_scope_granted"] = true
		assertRejected503(t, verify(t, beforeNoAICodeScope, contradictory))

		beforeAttrOnlyContradiction := baseCredential()
		beforeAttrOnlyContradiction.Metadata["scope"] = scopeCloud
		beforeAttrOnlyContradiction.Attributes = map[string]string{"aicode_scope_granted": "true"}
		afterSyncContradiction := beforeAttrOnlyContradiction.Clone()
		afterSyncContradiction.Metadata["aicode_scope_granted"] = true
		assertRejected503(t, verify(t, beforeAttrOnlyContradiction, afterSyncContradiction))
	})

	t.Run("rejects backfill when underlying identity mismatches or is absent", func(t *testing.T) {
		before := baseCredential()

		diffGrant := before.Clone()
		diffGrant.Metadata["refresh_token"] = "other-grant"
		diffGrant.Metadata["email"] = "user@example.com"
		assertRejected503(t, verify(t, before, diffGrant))

		diffAccount := before.Clone()
		diffAccount.Metadata["account_id"] = "acct-2"
		diffAccount.Metadata["email"] = "user@example.com"
		assertRejected503(t, verify(t, before, diffAccount))

		diffProject := before.Clone()
		diffProject.Metadata["project_id"] = "proj-2"
		diffProject.Metadata["email"] = "user@example.com"
		assertRejected503(t, verify(t, before, diffProject))

		projectOnlyBefore := &Auth{ID: "ag-shared-proj", Provider: "antigravity", Metadata: map[string]any{"project_id": "shared-proj"}}
		projectOnlyAfterEmail := projectOnlyBefore.Clone()
		projectOnlyAfterEmail.Metadata["email"] = "user@example.com"
		assertRejected503(t, verify(t, projectOnlyBefore, projectOnlyAfterEmail))

		projectOnlyAfterFlag := projectOnlyBefore.Clone()
		projectOnlyAfterFlag.Metadata["aicode_scope_granted"] = true
		assertRejected503(t, verify(t, projectOnlyBefore, projectOnlyAfterFlag))

		anonymousBefore := &Auth{ID: "ag-anon", Provider: "antigravity", Metadata: map[string]any{}}
		anonymousAfter := anonymousBefore.Clone()
		anonymousAfter.Metadata["email"] = "user@example.com"
		anonymousAfter.Metadata["aicode_scope_granted"] = true
		assertRejected503(t, verify(t, anonymousBefore, anonymousAfter))
	})
}

func TestHasAntigravityBoundRequestMaterialRejectsNonStrings(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{name: "thoughtSignature_false", payload: `{"contents":[{"parts":[{"thoughtSignature":false}]}]}`},
		{name: "thoughtSignature_true", payload: `{"contents":[{"parts":[{"thoughtSignature":true}]}]}`},
		{name: "thought_signature_number", payload: `{"contents":[{"parts":[{"thought_signature":0}]}]}`},
		{name: "signature_object", payload: `{"messages":[{"content":[{"signature":{}}]}]}`},
		{name: "encrypted_content_array", payload: `{"input":[{"reasoning":{"encrypted_content":[]}}]}`},
		{name: "continuationToken_number", payload: `{"request":{"continuationToken":0}}`},
		{name: "continuation_token_bool", payload: `{"continuation_token":false}`},
		{name: "signature_null", payload: `{"contents":[{"parts":[{"thoughtSignature":null}]}]}`},
	}

	a := &Auth{ID: "ag-a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-a", "access_token": "access-a"}}
	b := &Auth{ID: "ag-b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-b", "access_token": "access-b"}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if hasAntigravityBoundRequestMaterial([]byte(tc.payload)) {
				t.Fatalf("hasAntigravityBoundRequestMaterial(%s) = true, want false", tc.payload)
			}
			if hasAntigravitySignedRequestMaterial([]byte(tc.payload)) {
				t.Fatalf("hasAntigravitySignedRequestMaterial(%s) = true, want false", tc.payload)
			}
			ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{Payload: []byte(tc.payload)}, cliproxyexecutor.Options{})
			if err := verifyAntigravityRequestCredential(ctx, a.Provider, a, true); err != nil {
				t.Fatalf("initial credential commit failed: %v", err)
			}
			if err := verifyAntigravityRequestCredential(ctx, b.Provider, b, false); err != nil {
				t.Fatalf("non-string field unexpectedly blocked ordinary failover: %v", err)
			}
		})
	}

	mixedBoundPayload := []byte(`{"contents":[{"parts":[{"thoughtSignature":false,"signature":"real-bound-sig"}]}]}`)
	if !hasAntigravityBoundRequestMaterial(mixedBoundPayload) {
		t.Fatal("expected valid string part signature beside non-string thoughtSignature to remain bound")
	}
	mixedSignedPayload := []byte(`{"contents":[{"parts":[{"thoughtSignature":false,"thought_signature":"real-scrubbable-sig"}]}]}`)
	if !hasAntigravitySignedRequestMaterial(mixedSignedPayload) {
		t.Fatal("expected valid string thought_signature beside non-string thoughtSignature to be detected as signed")
	}
	if hasAntigravityBoundRequestMaterial(mixedSignedPayload) {
		t.Fatal("expected scrubbable thought_signature payload not to be marked non-transferable bound material")
	}
}

func TestHasAntigravityBoundRequestMaterialScansAICodeAndToolContainers(t *testing.T) {
	// Unscrubbed containers (aicode, non-canonical signature keys on parts/tools,
	// nested tool_response.extra_content, continuationToken) MUST stay bound.
	boundCases := []struct {
		name    string
		payload string
	}{
		{name: "aicode_direct_thoughtSignature", payload: `{"aicode":{"thoughtSignature":"bound-aicode-sig"}}`},
		{name: "aicode_nested_contents_sig", payload: `{"aicode":{"contents":[{"parts":[{"thoughtSignature":"bound-aicode-content-sig"}]}]}}`},
		{name: "request_aicode_continuation", payload: `{"request":{"aicode":{"continuationToken":"aicode-cont-tok"}}}`},
		{name: "toolResponse_signature", payload: `{"contents":[{"role":"model","parts":[{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","signature":"bound-toolresp-sig"}}]}]}`},
		{name: "tool_response_extra_content_sig", payload: `{"contents":[{"role":"model","parts":[{"tool_response":{"extra_content":{"google":{"thought_signature":"bound-tool-resp-ec-sig"}}}}]}]}`},
		{name: "part_raw_signature", payload: `{"contents":[{"role":"model","parts":[{"signature":"bound-part-sig"}]}]}`},
		{name: "raw_messages_signature_without_translated_format", payload: `{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"bound-raw-msg-sig"}]}]}`},
	}

	// Only signature structures guaranteed to be scrubbed and ownership-verified
	// by AntigravityExecutor may fail over across scrubbing Antigravity credentials.
	scrubbableSignedCases := []struct {
		name         string
		sourceFormat sdktranslator.Format
		payload      string
	}{
		{name: "contents_thoughtSignature", payload: `{"contents":[{"role":"model","parts":[{"thoughtSignature":"scrubbable-part-sig"}]}]}`},
		{name: "toolCall_thoughtSignature", payload: `{"contents":[{"role":"model","parts":[{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","thoughtSignature":"scrubbable-toolcall-sig"}}]}]}`},
		{name: "tool_call_thought_signature", payload: `{"contents":[{"role":"model","parts":[{"tool_call":{"thought_signature":"scrubbable-tool-call-sig"}}]}]}`},
		{name: "part_extra_content_google_sig", payload: `{"contents":[{"role":"model","parts":[{"extra_content":{"google":{"thought_signature":"scrubbable-ec-sig"}}}]}]}`},
		{name: "claude_messages_thinking_signature", sourceFormat: sdktranslator.FormatClaude, payload: `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"scrubbable-claude-sig"}]}]}`},
		{name: "openai_responses_encrypted_content", sourceFormat: sdktranslator.FormatOpenAIResponse, payload: `{"input":[{"type":"reasoning","encrypted_content":"scrubbable-resp-sig"}]}`},
	}

	a := &Auth{ID: "ag-a", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-a", "access_token": "access-a"}}
	b := &Auth{ID: "ag-b", Provider: "antigravity", Metadata: map[string]any{"refresh_token": "grant-b", "access_token": "access-b"}}
	scrubbingExec := &issue8943Executor{id: "antigravity", scrubbing: true}
	nonScrubbingExec := &issue8943Executor{id: "antigravity", scrubbing: false}

	for _, tc := range boundCases {
		t.Run(tc.name, func(t *testing.T) {
			if !hasAntigravityBoundRequestMaterial([]byte(tc.payload)) {
				t.Fatalf("hasAntigravityBoundRequestMaterial(%s) = false, want true", tc.payload)
			}
			ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{Payload: []byte(tc.payload)}, cliproxyexecutor.Options{})
			if err := verifyAntigravityRequestCredentialForExecutor(ctx, a.Provider, scrubbingExec, a, true); err != nil {
				t.Fatalf("initial credential commit failed: %v", err)
			}
			if err := verifyAntigravityRequestCredentialForExecutor(ctx, b.Provider, scrubbingExec, b, false); !isRequestStopError(err) {
				t.Fatalf("bound container did not block cross-account failover: %v", err)
			}
		})
	}

	for _, tc := range scrubbableSignedCases {
		t.Run(tc.name, func(t *testing.T) {
			bound, signed := classifyAntigravityRequestMaterialForFormat(tc.sourceFormat, []byte(tc.payload))
			if bound || !signed {
				t.Fatalf("classifyAntigravityRequestMaterialForFormat(%q, %s) = (bound=%v, signed=%v), want (false, true)", tc.sourceFormat, tc.payload, bound, signed)
			}
			ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{Payload: []byte(tc.payload)}, cliproxyexecutor.Options{SourceFormat: tc.sourceFormat})
			if err := verifyAntigravityRequestCredentialForExecutor(ctx, a.Provider, scrubbingExec, a, true); err != nil {
				t.Fatalf("initial credential commit failed: %v", err)
			}
			if err := verifyAntigravityRequestCredentialForExecutor(ctx, b.Provider, scrubbingExec, b, false); err != nil {
				t.Fatalf("scrubbable signature container unexpectedly blocked scrubbing Antigravity failover: %v", err)
			}
			if err := verifyAntigravityRequestCredentialForExecutor(ctx, b.Provider, nonScrubbingExec, b, false); !isRequestStopError(err) {
				t.Fatalf("scrubbable signature container did not block non-scrubbing executor failover: %v", err)
			}
		})
	}

	unboundCases := []struct {
		name    string
		payload string
	}{
		{name: "aicode_ordinary_metadata", payload: `{"aicode":{"experience":"antigravity","enabledCredits":["GOOGLE_ONE_AI"],"files":[{"signature":"source-code"}]}}`},
		{name: "toolCall_args_signature", payload: `{"contents":[{"role":"model","parts":[{"toolCall":{"toolType":"GOOGLE_SEARCH_WEB","args":{"signature":"ordinary tool arg"}}}]}]}`},
		{name: "toolResponse_response_signature", payload: `{"contents":[{"role":"model","parts":[{"toolResponse":{"toolType":"GOOGLE_SEARCH_WEB","response":{"signature":"ordinary tool output"}}}]}]}`},
		{name: "toolCall_bypass_sentinel", payload: `{"contents":[{"role":"model","parts":[{"toolCall":{"thoughtSignature":"skip_thought_signature_validator"}}]}]}`},
	}

	for _, tc := range unboundCases {
		t.Run(tc.name, func(t *testing.T) {
			if hasAntigravityBoundRequestMaterial([]byte(tc.payload)) {
				t.Fatalf("hasAntigravityBoundRequestMaterial(%s) = true, want false", tc.payload)
			}
			if hasAntigravitySignedRequestMaterial([]byte(tc.payload)) {
				t.Fatalf("hasAntigravitySignedRequestMaterial(%s) = true, want false", tc.payload)
			}
		})
	}
}

func TestSessionAffinityOnResultMarksCrossAccountForNonEmptyCallerScope(t *testing.T) {
	t.Run("marks cross-provider peer group in same callerScope without crossing tenants", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		defer selector.Stop()

		const (
			callerA     = "caller-auth-key-a"
			callerB     = "caller-auth-key-b"
			modelClaude = "claude-sonnet-4-6"
			modelAG     = "gemini-3-flash"
		)
		headers := http.Header{"X-Session-Id": {"scope-xa-cross-provider"}}
		primaryID, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
		primaryID = cliproxysession.BoundSessionIdentity(primaryID)
		if primaryID == "" {
			t.Fatal("expected non-empty bound primary session ID")
		}

		// Seed callerA's session across two providers (claude + antigravity).
		keyAClaude := sessionAffinityCacheKey("claude", primaryID, modelClaude, callerA)
		keyAAG := sessionAffinityCacheKey("antigravity", primaryID, modelAG, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("claude-auth-1", "claude", primaryID, keyAClaude, false, []string{keyAClaude}, nil, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("ag-auth-2", "antigravity", primaryID, keyAAG, false, []string{keyAAG}, nil, callerA)

		// Seed identical session ID for callerB and unscoped "" to verify tenant isolation.
		keyBClaude := sessionAffinityCacheKey("claude", primaryID, modelClaude, callerB)
		keyUnscopedClaude := sessionAffinityCacheKey("claude", primaryID, modelClaude, "")
		selector.cache.setSessionAliasesPreserveForeignOwners("claude-auth-1", "claude", primaryID, keyBClaude, false, []string{keyBClaude}, nil, callerB)
		selector.cache.setSessionAliasesPreserveForeignOwners("claude-auth-1", "claude", primaryID, keyUnscopedClaude, false, []string{keyUnscopedClaude}, nil, "")

		selector.OnResult(Result{
			AuthID:   "ag-auth-2",
			Provider: "antigravity",
			Model:    modelAG,
			Success:  true,
			Options: cliproxyexecutor.Options{
				Headers: headers,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey:          callerA,
					cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
				},
			},
		})

		if _, _, _, xaAClaude, ok := selector.cache.PeekWithBinding(keyAClaude); !ok || !xaAClaude {
			t.Fatalf("callerA cross-provider peer = (xa=%v, ok=%v), want (true, true)", xaAClaude, ok)
		}
		if _, _, _, xaAAG, ok := selector.cache.PeekWithBinding(keyAAG); !ok || !xaAAG {
			t.Fatalf("callerA antigravity binding = (xa=%v, ok=%v), want (true, true)", xaAAG, ok)
		}
		if _, _, _, xaB, ok := selector.cache.PeekWithBinding(keyBClaude); !ok || xaB {
			t.Fatalf("callerB isolated binding = (xa=%v, ok=%v), want (false, true)", xaB, ok)
		}
		if _, _, _, xaUnscoped, ok := selector.cache.PeekWithBinding(keyUnscopedClaude); !ok || xaUnscoped {
			t.Fatalf("unscoped isolated binding = (xa=%v, ok=%v), want (false, true)", xaUnscoped, ok)
		}
	})

	t.Run("marks primary session peer when fallbackKey is touched in non-empty callerScope", func(t *testing.T) {
		selector := NewSessionAffinitySelector(&RoundRobinSelector{})
		defer selector.Stop()

		const (
			callerA = "caller-auth-key-fallback"
			callerB = "caller-auth-key-other"
			model1  = "gemini-3-flash"
			model2  = "claude-sonnet-4-6"
		)
		payload := []byte(`{"prompt_cache_key":"pck-scope-rot-2","conversation":"conv-scope-1"}`)
		primaryID, fallbackID, _ := extractExplicitSessionIDsWithAliases(nil, payload, nil)
		primaryID = cliproxysession.BoundSessionIdentity(primaryID)
		fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)
		if primaryID == "" || fallbackID == "" {
			t.Fatalf("expected non-empty primary=%q and fallback=%q", primaryID, fallbackID)
		}

		// Model 1 has only the fallback conversation binding; Model 2 has primaryID bound independently.
		fallbackKeyM1 := sessionAffinityCacheKey("antigravity", fallbackID, model1, callerA)
		primaryKeyM2 := sessionAffinityCacheKey("antigravity", primaryID, model2, callerA)
		otherCallerKey := sessionAffinityCacheKey("antigravity", primaryID, model2, callerB)
		selector.cache.setSessionAliasesPreserveForeignOwners("ag-auth-2", "antigravity", fallbackID, fallbackKeyM1, false, []string{fallbackKeyM1}, nil, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("ag-auth-2", "antigravity", primaryID, primaryKeyM2, false, []string{primaryKeyM2}, nil, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("ag-auth-2", "antigravity", primaryID, otherCallerKey, false, []string{otherCallerKey}, nil, callerB)

		selector.OnResult(Result{
			AuthID:   "ag-auth-2",
			Provider: "antigravity",
			Model:    model1,
			Success:  true,
			Options: cliproxyexecutor.Options{
				OriginalRequest: payload,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey:          callerA,
					cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
				},
			},
		})

		if _, _, _, xaPrimaryM2, ok := selector.cache.PeekWithBinding(primaryKeyM2); !ok || !xaPrimaryM2 {
			t.Fatalf("callerA primary sibling binding = (xa=%v, ok=%v), want (true, true)", xaPrimaryM2, ok)
		}
		if _, _, _, xaOther, ok := selector.cache.PeekWithBinding(otherCallerKey); !ok || xaOther {
			t.Fatalf("callerB isolated binding = (xa=%v, ok=%v), want (false, true)", xaOther, ok)
		}
	})

	t.Run("preserves protected per-model rebind-never peer on different credential in non-empty callerScope", func(t *testing.T) {
		const protectedModel = "claude-opus-4-6"
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:       &RoundRobinSelector{},
			RebindOnModels: []string{protectedModel},
		})
		defer selector.Stop()

		const (
			callerA = "caller-protected-scope"
			modelAG = "gemini-3-flash"
		)
		headers := http.Header{"X-Session-Id": {"scope-xa-protected"}}
		primaryID, _, _ := extractExplicitSessionIDsWithAliases(headers, nil, nil)
		primaryID = cliproxysession.BoundSessionIdentity(primaryID)

		keyProtected := sessionAffinityCacheKey("claude", primaryID, protectedModel, callerA)
		keyAG := sessionAffinityCacheKey("antigravity", primaryID, modelAG, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("claude-auth-1", "claude", primaryID, keyProtected, false, []string{keyProtected}, nil, callerA)
		selector.cache.setSessionAliasesPreserveForeignOwners("ag-auth-2", "antigravity", primaryID, keyAG, false, []string{keyAG}, nil, callerA)

		selector.OnResult(Result{
			AuthID:   "ag-auth-2",
			Provider: "antigravity",
			Model:    modelAG,
			Success:  true,
			Options: cliproxyexecutor.Options{
				Headers: headers,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey:          callerA,
					cliproxyexecutor.CrossAccountFailoverMetadataKey: true,
				},
			},
		})

		if _, _, _, xaProtected, ok := selector.cache.PeekWithBinding(keyProtected); !ok || xaProtected {
			t.Fatalf("protected per-model binding = (xa=%v, ok=%v), want (false, true)", xaProtected, ok)
		}
	})
}

type antigravityTargetRejectExecutor struct {
	scriptedFailoverExecutor
	count func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
}

func (e antigravityTargetRejectExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.count != nil {
		return e.count(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func TestAntigravitySignedRequestFailsOverAfterLocalTargetRejection(t *testing.T) {
	const (
		provider   = "antigravity"
		routeModel = "gemini-4-neon-xhigh"
		targetHigh = "gemini-4-neon-high"
	)
	signedPayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"thoughtSignature":"sig-prev-turn"},{"text":"ok"}]},{"role":"user","parts":[{"text":"next"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	keepalivePayload := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)

	newFixture := func(t *testing.T, markUpstream bool) (*Manager, *Auth, *Auth, map[string]int) {
		t.Helper()
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		suffix := t.Name()
		authA := &Auth{
			ID:         "ag-target-reject-a-" + suffix,
			Provider:   provider,
			Status:     StatusActive,
			Attributes: map[string]string{"priority": "1"},
			Metadata:   map[string]any{"refresh_token": "refresh-a-" + suffix},
		}
		authB := &Auth{
			ID:         "ag-target-reject-b-" + suffix,
			Provider:   provider,
			Status:     StatusActive,
			Attributes: map[string]string{"priority": "0"},
			Metadata:   map[string]any{"refresh_token": "refresh-b-" + suffix},
		}
		reg := registry.GetGlobalRegistry()
		for _, candidate := range []*Auth{authA, authB} {
			if _, err := m.Register(WithSkipPersist(t.Context()), candidate); err != nil {
				t.Fatalf("Register(%s): %v", candidate.ID, err)
			}
			reg.RegisterClient(candidate.ID, provider, []*registry.ModelInfo{{ID: routeModel}, {ID: targetHigh}})
			id := candidate.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
		}

		// Seed a 404 cooldown on the late target model only (routeModel remains eligible).
		m.MarkResult(t.Context(), Result{
			AuthID:   authA.ID,
			Provider: provider,
			Model:    targetHigh,
			Success:  false,
			Error:    &Error{HTTPStatus: http.StatusNotFound, Message: "NOT_FOUND"},
		})

		calls := make(map[string]int)
		rejectOrSucceed := func(attemptCtx context.Context, auth *Auth) error {
			calls[auth.ID]++
			if auth.ID == authA.ID {
				if markUpstream {
					cliproxyexecutor.MarkUpstreamAttempt(attemptCtx)
				}
				return RejectAntigravityTarget(&Error{HTTPStatus: http.StatusNotFound, Message: "model in cooldown"})
			}
			return nil
		}
		m.RegisterExecutor(antigravityTargetRejectExecutor{
			scriptedFailoverExecutor: scriptedFailoverExecutor{
				provider: provider,
				execute: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					if err := rejectOrSucceed(attemptCtx, auth); err != nil {
						return cliproxyexecutor.Response{}, err
					}
					return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
				},
				stream: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
					if err := rejectOrSucceed(attemptCtx, auth); err != nil {
						return nil, err
					}
					ch := make(chan cliproxyexecutor.StreamChunk, 1)
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
					close(ch)
					return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
				},
			},
			count: func(attemptCtx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if err := rejectOrSucceed(attemptCtx, auth); err != nil {
					return cliproxyexecutor.Response{}, err
				}
				return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
			},
		})
		return m, authA, authB, calls
	}

	t.Run("stream_local_target_reject_fails_over", func(t *testing.T) {
		m, authA, authB, calls := newFixture(t, false)
		res, err := m.ExecuteStream(t.Context(), []string{provider}, cliproxyexecutor.Request{Model: routeModel, Payload: signedPayload}, cliproxyexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: signedPayload,
		})
		if err != nil {
			t.Fatalf("ExecuteStream() error = %v, want failover to %s", err, authB.ID)
		}
		chunk := <-res.Chunks
		if string(chunk.Payload) != authB.ID {
			t.Fatalf("ExecuteStream() payload = %q, want %q", string(chunk.Payload), authB.ID)
		}
		if calls[authA.ID] != 1 || calls[authB.ID] != 1 {
			t.Fatalf("calls = %v, want 1 each for %s and %s", calls, authA.ID, authB.ID)
		}
	})

	t.Run("execute_local_target_reject_fails_over", func(t *testing.T) {
		m, authA, authB, calls := newFixture(t, false)
		resp, err := m.Execute(t.Context(), []string{provider}, cliproxyexecutor.Request{Model: routeModel, Payload: signedPayload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: signedPayload,
		})
		if err != nil {
			t.Fatalf("Execute() error = %v, want failover to %s", err, authB.ID)
		}
		if string(resp.Payload) != authB.ID {
			t.Fatalf("Execute() payload = %q, want %q", string(resp.Payload), authB.ID)
		}
		if calls[authA.ID] != 1 || calls[authB.ID] != 1 {
			t.Fatalf("calls = %v, want 1 each for %s and %s", calls, authA.ID, authB.ID)
		}
	})

	t.Run("count_local_target_reject_fails_over", func(t *testing.T) {
		m, authA, authB, calls := newFixture(t, false)
		resp, err := m.ExecuteCount(t.Context(), []string{provider}, cliproxyexecutor.Request{Model: routeModel, Payload: signedPayload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: signedPayload,
		})
		if err != nil {
			t.Fatalf("ExecuteCount() error = %v, want failover to %s", err, authB.ID)
		}
		if string(resp.Payload) != authB.ID {
			t.Fatalf("ExecuteCount() payload = %q, want %q", string(resp.Payload), authB.ID)
		}
		if calls[authA.ID] != 1 || calls[authB.ID] != 1 {
			t.Fatalf("calls = %v, want 1 each for %s and %s", calls, authA.ID, authB.ID)
		}
	})

	t.Run("upstream_attempt_still_blocks_replay", func(t *testing.T) {
		m, authA, authB, calls := newFixture(t, true)
		_, err := m.ExecuteStream(t.Context(), []string{provider}, cliproxyexecutor.Request{Model: routeModel, Payload: signedPayload}, cliproxyexecutor.Options{
			Stream:          true,
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: signedPayload,
		})
		if err == nil || !strings.Contains(err.Error(), "model in cooldown") {
			t.Fatalf("ExecuteStream() error = %v, want preserved upstream error after blocked replay", err)
		}
		if calls[authA.ID] != 1 || calls[authB.ID] != 0 {
			t.Fatalf("calls = %v, want authA=1 authB=0", calls)
		}
	})

	t.Run("keepalive_never_releases_credential_lock", func(t *testing.T) {
		authA := &Auth{ID: "ag-keepalive-a", Provider: provider, Metadata: map[string]any{"refresh_token": "grant-a"}}
		authB := &Auth{ID: "ag-keepalive-b", Provider: provider, Metadata: map[string]any{"refresh_token": "grant-b"}}
		ctx := withAntigravityRequestCredentialTracking(t.Context(), cliproxyexecutor.Request{Payload: keepalivePayload}, cliproxyexecutor.Options{OriginalRequest: keepalivePayload})
		if err := verifyAntigravityRequestCredential(ctx, provider, authA, true); err != nil {
			t.Fatal(err)
		}
		finalizeAntigravityRequestCredentialAttempt(ctx, provider, authA, RejectAntigravityTarget(&Error{HTTPStatus: http.StatusNotFound, Message: "model in cooldown"}))
		if err := verifyAntigravityRequestCredential(ctx, provider, authB, false); !isRequestStopError(err) {
			t.Fatalf("keepalive allowed failover after local target rejection: %v", err)
		}
	})
}
