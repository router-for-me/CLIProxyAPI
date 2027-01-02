package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A cooldown recorded on the upstream variant that an Antigravity request
// resolves to must keep that credential out of the candidates, otherwise the
// executor rejects it locally while another credential is still available.
func TestAntigravityVariantCooldownExcludesCandidate(t *testing.T) {
	withQuotaCooldownEnabled(t)

	const (
		provider   = "antigravity"
		routeModel = "gemini-4-hydrogen-xhigh"
		targetHigh = "gemini-4-hydrogen-high"
		targetLow  = "gemini-4-hydrogen-low"
	)
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)

	suffix := t.Name()
	authA := &Auth{
		ID:         "ag-variant-a-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "1"},
		Metadata:   map[string]any{"refresh_token": "refresh-a-" + suffix},
	}
	authB := &Auth{
		ID:         "ag-variant-b-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "0"},
		Metadata:   map[string]any{"refresh_token": "refresh-b-" + suffix},
	}
	models := map[string]string{
		routeModel: "MODEL_GEMINI_4_HYDROGEN_XHIGH",
		targetHigh: "MODEL_GEMINI_4_HYDROGEN_HIGH",
		targetLow:  "MODEL_GEMINI_4_HYDROGEN_LOW",
	}
	groups := map[string]map[string]int{
		"gemini-4-hydrogen": {"low": 65536, "high": 65536, "xhigh": 65536},
	}
	for _, candidate := range []*Auth{authA, authB} {
		registered, errRegister := manager.Register(WithSkipPersist(ctx), candidate)
		if errRegister != nil {
			t.Fatalf("Register(%s): %v", candidate.ID, errRegister)
		}
		if !StoreAntigravityModelCatalog(ctx, registered, models, groups, nil) {
			t.Fatalf("StoreAntigravityModelCatalog(%s) = false", registered.ID)
		}
		registry.GetGlobalRegistry().RegisterClient(registered.ID, provider, []*registry.ModelInfo{
			{ID: routeModel},
			{ID: targetHigh},
			{ID: targetLow},
		})
		id := registered.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	notFoundOnA := true
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(attemptCtx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			selected := SelectAntigravityModel(attemptCtx, auth, req.Model, "high", nil)
			if selected.ID != targetHigh {
				t.Fatalf("SelectAntigravityModel(%s) = %q, want %q", auth.ID, selected.ID, targetHigh)
			}
			if errCheck := CheckAntigravityTargetModel(attemptCtx, auth, selected.ID, time.Now(), false); errCheck != nil {
				return cliproxyexecutor.Response{}, RejectAntigravityTarget(errCheck)
			}
			cliproxyexecutor.SetUpstreamAttemptModel(attemptCtx, selected.ID)
			if auth.ID == authA.ID && notFoundOnA {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotFound, Message: "model not found"}
			}
			return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
		},
	})

	scheduler := &fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	}
	manager.SetPluginScheduler(scheduler)

	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	req := cliproxyexecutor.Request{Model: routeModel, Payload: body}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body}

	// The upstream 404 on the executed variant cools down only that variant on A.
	_, _ = manager.Execute(ctx, []string{provider}, req, opts)
	cooled, ok := manager.GetByID(authA.ID)
	if !ok {
		t.Fatalf("GetByID(%s) not found", authA.ID)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, targetHigh, time.Now()); !blocked {
		t.Fatalf("auth A is not blocked for %s after the 404; precondition failed", targetHigh)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, routeModel, time.Now()); blocked {
		t.Fatalf("auth A is blocked for route model %s; the test needs a variant-only cooldown", routeModel)
	}

	notFoundOnA = false
	scheduler.requests = nil
	resp, errExec := manager.Execute(ctx, []string{provider}, req, opts)
	if len(scheduler.requests) == 0 {
		t.Fatal("plugin scheduler was not consulted")
	}
	for _, candidate := range scheduler.requests[0].Candidates {
		if candidate.ID == authA.ID {
			t.Fatalf("plugin scheduler candidates include %s, which is cooling down on %s", authA.ID, targetHigh)
		}
	}
	if errExec != nil || string(resp.Payload) != authB.ID {
		t.Fatalf("Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authB.ID)
	}
}

// When every credential is cooling down only on the resolved variant, the
// candidates are left to the executor as before: its local target rejection
// records the attempted credential (which a same-credential credits retry of a
// bound request needs) and carries the variant's own cooldown as the cause.
func TestAntigravityVariantCooldownKeepsLastCandidateForExecutor(t *testing.T) {
	withQuotaCooldownEnabled(t)

	const (
		provider   = "antigravity"
		routeModel = "gemini-4-hydrogen-xhigh"
		targetHigh = "gemini-4-hydrogen-high"
		targetLow  = "gemini-4-hydrogen-low"
	)
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)

	suffix := t.Name()
	registered, errRegister := manager.Register(WithSkipPersist(ctx), &Auth{
		ID:       "ag-variant-only-" + suffix,
		Provider: provider,
		Status:   StatusActive,
		Metadata: map[string]any{"refresh_token": "refresh-only-" + suffix},
	})
	if errRegister != nil {
		t.Fatalf("Register: %v", errRegister)
	}
	models := map[string]string{
		routeModel: "MODEL_GEMINI_4_HYDROGEN_XHIGH",
		targetHigh: "MODEL_GEMINI_4_HYDROGEN_HIGH",
		targetLow:  "MODEL_GEMINI_4_HYDROGEN_LOW",
	}
	groups := map[string]map[string]int{
		"gemini-4-hydrogen": {"low": 65536, "high": 65536, "xhigh": 65536},
	}
	if !StoreAntigravityModelCatalog(ctx, registered, models, groups, nil) {
		t.Fatal("StoreAntigravityModelCatalog = false")
	}
	registry.GetGlobalRegistry().RegisterClient(registered.ID, provider, []*registry.ModelInfo{
		{ID: routeModel},
		{ID: targetHigh},
		{ID: targetLow},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(registered.ID) })

	executorCalls := 0
	var rejected error
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(attemptCtx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			executorCalls++
			selected := SelectAntigravityModel(attemptCtx, auth, req.Model, "high", nil)
			if errCheck := CheckAntigravityTargetModel(attemptCtx, auth, selected.ID, time.Now(), false); errCheck != nil {
				rejected = errCheck
				return cliproxyexecutor.Response{}, RejectAntigravityTarget(errCheck)
			}
			cliproxyexecutor.SetUpstreamAttemptModel(attemptCtx, selected.ID)
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotFound, Message: "model not found"}
		},
	})
	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 0 {
				return pluginapi.SchedulerPickResponse{}, false, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: req.Candidates[0].ID}, true, nil
		},
	})

	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	req := cliproxyexecutor.Request{Model: routeModel, Payload: body}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body}

	// The upstream 404 on the executed variant cools down only that variant.
	_, _ = manager.Execute(ctx, []string{provider}, req, opts)
	cooled, ok := manager.GetByID(registered.ID)
	if !ok {
		t.Fatalf("GetByID(%s) not found", registered.ID)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, targetHigh, time.Now()); !blocked {
		t.Fatalf("auth is not blocked for %s after the 404; precondition failed", targetHigh)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, routeModel, time.Now()); blocked {
		t.Fatalf("auth is blocked for route model %s; the test needs a variant-only cooldown", routeModel)
	}

	executorCalls, rejected = 0, nil
	_, errExec := manager.Execute(ctx, []string{provider}, req, opts)
	if errExec == nil {
		t.Fatal("Execute succeeded; want the variant cooldown error")
	}
	if executorCalls != 1 || rejected == nil {
		t.Fatalf("executor calls = %d, local target rejection = %v; want the sole credential handed to the executor (err=%v)", executorCalls, rejected, errExec)
	}
}

// Under session affinity with rebind-on: never, another healthy credential
// cannot serve a session already bound to a credential whose resolved variant
// is quota-cooled. Keep that bound credential in the selector's candidates so
// it still reaches local target rejection and can retry with its own credits,
// while unbound requests still skip the cooled credential.
func TestAntigravityVariantCooldownRebindNeverPreservesBoundForCreditsRetry(t *testing.T) {
	withQuotaCooldownEnabled(t)

	const (
		provider   = "antigravity"
		routeModel = "claude-opus-5-5-high"
		targetLow  = "claude-opus-5-5-low"
		group      = "claude-opus-5-5"
	)
	ctx := context.Background()
	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnNever,
	})
	manager := NewManager(nil, affinity, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetConfig(&internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})

	suffix := t.Name()
	authA := &Auth{
		ID:         "ag-rebind-never-a-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "1"},
		Metadata:   map[string]any{"refresh_token": "refresh-a-" + suffix},
	}
	authB := &Auth{
		ID:         "ag-rebind-never-b-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "0"},
		Metadata:   map[string]any{"refresh_token": "refresh-b-" + suffix},
	}
	models := map[string]string{
		routeModel: "MODEL_CLAUDE_OPUS_5_5_HIGH",
		targetLow:  "MODEL_CLAUDE_OPUS_5_5_LOW",
	}
	groups := map[string]map[string]int{
		group: {"low": 50000, "high": 60000},
	}
	for _, candidate := range []*Auth{authA, authB} {
		registered, errRegister := manager.Register(WithSkipPersist(ctx), candidate)
		if errRegister != nil {
			t.Fatalf("Register(%s): %v", candidate.ID, errRegister)
		}
		if !StoreAntigravityModelCatalog(ctx, registered, models, groups, nil) {
			t.Fatalf("StoreAntigravityModelCatalog(%s) = false", registered.ID)
		}
		registry.GetGlobalRegistry().RegisterClient(registered.ID, provider, []*registry.ModelInfo{
			{ID: routeModel},
			{ID: targetLow},
		})
		id := registered.ID
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(id)
			SetAntigravityCreditsHint(id, AntigravityCreditsHint{})
		})
	}
	SetAntigravityCreditsHint(authA.ID, AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	})

	calls := make(map[string]int)
	creditsCalls := make(map[string]int)
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(attemptCtx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			calls[auth.ID]++
			useCredits := AntigravityCreditsRequested(attemptCtx)
			selected := SelectAntigravityModel(attemptCtx, auth, req.Model, "low", nil)
			if selected.ID != targetLow {
				t.Fatalf("SelectAntigravityModel(%s) = %q, want %q", auth.ID, selected.ID, targetLow)
			}
			if errCheck := CheckAntigravityTargetModel(attemptCtx, auth, selected.ID, time.Now(), useCredits); errCheck != nil {
				return cliproxyexecutor.Response{}, RejectAntigravityTarget(errCheck)
			}
			cliproxyexecutor.SetUpstreamAttemptModel(attemptCtx, selected.ID)
			if useCredits {
				creditsCalls[auth.ID]++
				return cliproxyexecutor.Response{Payload: []byte(auth.ID + ":credits")}, nil
			}
			return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
		},
	})

	body := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`)
	req := cliproxyexecutor.Request{Model: routeModel, Payload: body}
	boundOpts := cliproxyexecutor.Options{
		Headers:         http.Header{"Session-Id": []string{"ag-rebind-never-credits-" + suffix}},
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: body,
	}

	// Turn 1: bind the session to higher-priority authA.
	resp, errExec := manager.Execute(ctx, []string{provider}, req, boundOpts)
	if errExec != nil || string(resp.Payload) != authA.ID {
		t.Fatalf("Turn 1 Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authA.ID)
	}

	// Put authA's targetLow variant into quota cooldown while routeModel stays healthy.
	retryAfter := 155 * time.Hour
	coolCtx := manager.newUpstreamAttemptContext(ctx)
	cliproxyexecutor.SetUpstreamAttemptModel(coolCtx, targetLow)
	manager.MarkResult(coolCtx, Result{
		AuthID:     authA.ID,
		Provider:   provider,
		Model:      routeModel,
		RouteModel: routeModel,
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "QUOTA_EXHAUSTED"},
	})
	cooled, ok := manager.GetByID(authA.ID)
	if !ok {
		t.Fatalf("GetByID(%s) not found", authA.ID)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, targetLow, time.Now()); !blocked {
		t.Fatalf("precondition: authA is not blocked for %s", targetLow)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, routeModel, time.Now()); blocked {
		t.Fatalf("precondition: authA is blocked for route model %s", routeModel)
	}

	// An unbound session under the same rebind-on: never selector must skip
	// variant-cooled authA and pick healthy authB.
	unboundOpts := cliproxyexecutor.Options{
		Headers:         http.Header{"Session-Id": []string{"ag-rebind-never-unbound-" + suffix}},
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: body,
	}
	calls[authA.ID], calls[authB.ID] = 0, 0
	resp, errExec = manager.Execute(ctx, []string{provider}, req, unboundOpts)
	if errExec != nil || string(resp.Payload) != authB.ID {
		t.Fatalf("Unbound Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authB.ID)
	}
	if calls[authA.ID] != 0 {
		t.Fatalf("unbound session called variant-cooled authA %d times, want 0", calls[authA.ID])
	}

	// Turn 2: bound session must reach authA's local target rejection and succeed via authA credits without touching authB.
	calls[authA.ID], calls[authB.ID] = 0, 0
	creditsCalls[authA.ID], creditsCalls[authB.ID] = 0, 0
	resp, errExec = manager.Execute(ctx, []string{provider}, req, boundOpts)
	if errExec != nil || string(resp.Payload) != authA.ID+":credits" {
		t.Fatalf("Turn 2 Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authA.ID+":credits")
	}
	if calls[authB.ID] != 0 {
		t.Fatalf("rebind-on=never called healthy authB %d times, want 0", calls[authB.ID])
	}
	if creditsCalls[authA.ID] != 1 {
		t.Fatalf("authA credits calls = %d, want 1", creditsCalls[authA.ID])
	}
}

// An unsigned LCP-routed Claude keepalive that trims its last user turn to "."
// matches the bound session with IsFork == true; pickLCP resolves it through
// the latest session binding rather than treating it as a new fork. Keep the
// bound variant-cooled credential in the candidate list so the executor runs
// local target rejection and same-credential credits fallback instead of
// returning bare session_auth_unavailable.
func TestAntigravityVariantCooldownKeepaliveForkLikeLCPCreditsFallback(t *testing.T) {
	withQuotaCooldownEnabled(t)

	const (
		provider   = "antigravity"
		routeModel = "claude-opus-5-5-high"
		targetLow  = "claude-opus-5-5-low"
		group      = "claude-opus-5-5"
	)
	ctx := context.Background()
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL: 10 * time.Minute,
	})

	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetConfig(&internalconfig.Config{
		QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true},
	})

	suffix := t.Name()
	authA := &Auth{
		ID:         "ag-lcp-ka-a-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "1"},
		Metadata:   map[string]any{"refresh_token": "refresh-a-" + suffix},
	}
	authB := &Auth{
		ID:         "ag-lcp-ka-b-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "0"},
		Metadata:   map[string]any{"refresh_token": "refresh-b-" + suffix},
	}
	models := map[string]string{
		routeModel: "MODEL_CLAUDE_OPUS_5_5_HIGH",
		targetLow:  "MODEL_CLAUDE_OPUS_5_5_LOW",
	}
	groups := map[string]map[string]int{
		group: {"low": 50000, "high": 60000},
	}
	for _, candidate := range []*Auth{authA, authB} {
		registered, errRegister := manager.Register(WithSkipPersist(ctx), candidate)
		if errRegister != nil {
			t.Fatalf("Register(%s): %v", candidate.ID, errRegister)
		}
		if !StoreAntigravityModelCatalog(ctx, registered, models, groups, nil) {
			t.Fatalf("StoreAntigravityModelCatalog(%s) = false", candidate.ID)
		}
		registry.GetGlobalRegistry().RegisterClient(registered.ID, provider, []*registry.ModelInfo{
			{ID: routeModel},
			{ID: targetLow},
		})
		id := registered.ID
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(id)
			SetAntigravityCreditsHint(id, AntigravityCreditsHint{})
		})
	}
	SetAntigravityCreditsHint(authA.ID, AntigravityCreditsHint{
		Known:     true,
		Available: true,
		UpdatedAt: time.Now(),
	})

	calls := make(map[string]int)
	creditsCalls := make(map[string]int)
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(attemptCtx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			calls[auth.ID]++
			useCredits := AntigravityCreditsRequested(attemptCtx)
			selected := SelectAntigravityModel(attemptCtx, auth, req.Model, "low", nil)
			if selected.ID != targetLow {
				t.Fatalf("SelectAntigravityModel(%s) = %q, want %q", auth.ID, selected.ID, targetLow)
			}
			if errCheck := CheckAntigravityTargetModel(attemptCtx, auth, selected.ID, time.Now(), useCredits); errCheck != nil {
				return cliproxyexecutor.Response{}, RejectAntigravityTarget(errCheck)
			}
			cliproxyexecutor.SetUpstreamAttemptModel(attemptCtx, selected.ID)
			if useCredits {
				creditsCalls[auth.ID]++
				return cliproxyexecutor.Response{Payload: []byte(auth.ID + ":credits")}, nil
			}
			return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
		},
	})

	// Bind an unsigned 3-turn Claude conversation on authA via LCP.
	callerScope := "caller-lcp-ka-" + suffix
	turnBody := []byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"shared root prompt"},{"role":"assistant","content":"shared root reply"},{"role":"user","content":"deeper original question"}]}`)
	resp, errExec := manager.Execute(ctx, []string{provider}, cliproxyexecutor.Request{
		Model:   routeModel,
		Payload: turnBody,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: turnBody,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
	})
	if errExec != nil || string(resp.Payload) != authA.ID {
		t.Fatalf("Turn 1 Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authA.ID)
	}

	// Keepalive trims the trailing user turn to ".", producing an LCP match with IsFork == true.
	keepaliveBody := []byte(`{"labels":{"prompt_cache_keep_alive":"true"},"thinking":{"type":"adaptive"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"shared root prompt"},{"role":"assistant","content":"shared root reply"},{"role":"user","content":"."}]}`)
	ns := selector.lcpNamespaceForProvider(provider, routeModel, map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope})
	kaTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatClaude, keepaliveBody)
	kaFPs, kaMinLen, kaTails, kaEnv := selector.matcher.PrepareExt(kaTurns)
	rawMatch, okRaw := selector.matcher.PeekFingerprintsWithContext(ns, kaFPs, kaTails, kaEnv, kaMinLen)
	if !okRaw || !rawMatch.IsFork {
		t.Fatalf("precondition: PeekFingerprintsWithContext() = (%+v, %v), want ok=true and IsFork=true", rawMatch, okRaw)
	}

	// Put authA's targetLow variant into quota cooldown while routeModel stays healthy.
	retryAfter := 155 * time.Hour
	coolCtx := manager.newUpstreamAttemptContext(ctx)
	cliproxyexecutor.SetUpstreamAttemptModel(coolCtx, targetLow)
	manager.MarkResult(coolCtx, Result{
		AuthID:     authA.ID,
		Provider:   provider,
		Model:      routeModel,
		RouteModel: routeModel,
		Success:    false,
		RetryAfter: &retryAfter,
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Message: "QUOTA_EXHAUSTED"},
	})

	calls[authA.ID], calls[authB.ID] = 0, 0
	creditsCalls[authA.ID], creditsCalls[authB.ID] = 0, 0
	resp, errExec = manager.Execute(ctx, []string{provider}, cliproxyexecutor.Request{
		Model:   routeModel,
		Payload: keepaliveBody,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: keepaliveBody,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
	})
	if errExec != nil || string(resp.Payload) != authA.ID+":credits" {
		t.Fatalf("Keepalive Execute = %q (err=%v), want %q", string(resp.Payload), errExec, authA.ID+":credits")
	}
	if calls[authB.ID] != 0 {
		t.Fatalf("keepalive called healthy authB %d times, want 0", calls[authB.ID])
	}
	if creditsCalls[authA.ID] != 1 {
		t.Fatalf("authA credits calls = %d, want 1", creditsCalls[authA.ID])
	}
}
