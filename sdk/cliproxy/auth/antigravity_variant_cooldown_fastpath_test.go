package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type variantCooldownFastPathFixture struct {
	manager      *Manager
	authA, authB *Auth
	req          cliproxyexecutor.Request
	opts         cliproxyexecutor.Options
	attempts     *[]string
	notFoundOnA  *bool
	routeModel   string
	targetHigh   string
}

// newVariantCooldownFastPathFixture registers two Antigravity credentials with
// no plugin scheduler, so selection runs through the built-in scheduler, and
// cools down only the executed variant on A with an upstream 404.
func newVariantCooldownFastPathFixture(t *testing.T) variantCooldownFastPathFixture {
	t.Helper()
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
		ID:         "ag-fast-a-" + suffix,
		Provider:   provider,
		Status:     StatusActive,
		Attributes: map[string]string{"priority": "1"},
		Metadata:   map[string]any{"refresh_token": "refresh-a-" + suffix},
	}
	authB := &Auth{
		ID:         "ag-fast-b-" + suffix,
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

	var attempts []string
	notFoundOnA := true
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(attemptCtx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			attempts = append(attempts, auth.ID)
			selected := SelectAntigravityModel(attemptCtx, auth, req.Model, "high", nil)
			if errCheck := CheckAntigravityTargetModel(attemptCtx, auth, selected.ID, time.Now(), false); errCheck != nil {
				return cliproxyexecutor.Response{}, RejectAntigravityTarget(errCheck)
			}
			cliproxyexecutor.SetUpstreamAttemptModel(attemptCtx, selected.ID)
			if auth.ID == authA.ID && notFoundOnA {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotFound, Message: "Requested entity was not found."}
			}
			return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
		},
	})
	if manager.hasPluginScheduler() || !manager.useSchedulerFastPath() {
		t.Fatal("precondition: the built-in scheduler fast path must be active")
	}

	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	req := cliproxyexecutor.Request{Model: routeModel, Payload: body}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body}

	_, _ = manager.Execute(ctx, []string{provider}, req, opts)
	cooled, ok := manager.GetByID(authA.ID)
	if !ok {
		t.Fatalf("GetByID(%s) not found", authA.ID)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, targetHigh, time.Now()); !blocked {
		t.Fatalf("precondition: auth A is not blocked for %s after the 404", targetHigh)
	}
	if blocked, _, _ := isAuthBlockedForModel(cooled, routeModel, time.Now()); blocked {
		t.Fatalf("precondition: auth A is blocked for route model %s; the test needs a variant-only cooldown", routeModel)
	}
	notFoundOnA = false
	attempts = nil

	return variantCooldownFastPathFixture{
		manager: manager, authA: authA, authB: authB, req: req, opts: opts,
		attempts: &attempts, notFoundOnA: &notFoundOnA, routeModel: routeModel, targetHigh: targetHigh,
	}
}

// The built-in scheduler must not pick a credential that is cooling down on
// the variant the request resolves to while another credential can serve it.
// Otherwise a request that cannot fail over (for example a bound multi-turn
// request) fails with "All credentials for model ... are cooling down".
func TestAntigravityVariantCooldownBuiltinPickSkipsCooledCredential(t *testing.T) {
	f := newVariantCooldownFastPathFixture(t)
	for i := 0; i < 3; i++ {
		picked, _, errPick := f.manager.pickNext(context.Background(), "antigravity", f.routeModel, f.opts, map[string]struct{}{})
		if errPick != nil {
			t.Fatalf("pickNext #%d: %v", i, errPick)
		}
		if picked.ID != f.authB.ID {
			t.Fatalf("pickNext #%d = %s, want %s (A is cooling down on %s)", i, picked.ID, f.authB.ID, f.targetHigh)
		}
	}
}

// Execute uses the mixed-provider fast path; it must go straight to the
// credential that can serve the variant instead of attempting the cooled one.
func TestAntigravityVariantCooldownBuiltinExecuteAvoidsCooledCredential(t *testing.T) {
	f := newVariantCooldownFastPathFixture(t)
	for i := 0; i < 3; i++ {
		*f.attempts = nil
		resp, errExec := f.manager.Execute(context.Background(), []string{"antigravity"}, f.req, f.opts)
		if errExec != nil || string(resp.Payload) != f.authB.ID {
			t.Fatalf("Execute #%d = %q (err=%v), want %q", i, string(resp.Payload), errExec, f.authB.ID)
		}
		if len(*f.attempts) != 1 || (*f.attempts)[0] != f.authB.ID {
			t.Fatalf("Execute #%d attempts = %v, want only %s", i, *f.attempts, f.authB.ID)
		}
	}
}

// When the only credential left is cooling down on the variant, the built-in
// path keeps the previous behavior: the executor rejects the target locally.
func TestAntigravityVariantCooldownBuiltinKeepsLastCandidateForExecutor(t *testing.T) {
	f := newVariantCooldownFastPathFixture(t)
	if _, errDisable := f.manager.Update(WithSkipPersist(context.Background()), &Auth{
		ID: f.authB.ID, Provider: "antigravity", Status: StatusDisabled, Disabled: true,
		Attributes: map[string]string{"priority": "0"},
	}); errDisable != nil {
		t.Fatalf("disable B: %v", errDisable)
	}
	picked, _, errPick := f.manager.pickNext(context.Background(), "antigravity", f.routeModel, f.opts, map[string]struct{}{})
	if errPick != nil {
		t.Fatalf("pickNext: %v", errPick)
	}
	if picked.ID != f.authA.ID {
		t.Fatalf("pickNext = %s, want %s (the last remaining credential)", picked.ID, f.authA.ID)
	}
}

type countingVariantKVClient struct {
	kvstore.KVClient
	gets atomic.Int64
}

func (c *countingVariantKVClient) KVGet(context.Context, string) ([]byte, bool, error) {
	c.gets.Add(1)
	return nil, false, nil
}

// Healthy warmed Antigravity credentials retain populated ModelStates from past
// successes. Selection must short-circuit credentials without any active
// model-state blocker instead of opening the KV catalog under Manager.mu.RLock.
func TestAntigravityVariantCooldownSkipsCatalogLookupWhenHealthy(t *testing.T) {
	withQuotaCooldownEnabled(t)

	const (
		provider   = "antigravity"
		routeModel = "gemini-4-hydrogen-xhigh"
		targetHigh = "gemini-4-hydrogen-high"
	)
	ctx := context.Background()
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 0)

	suffix := t.Name()
	authA := &Auth{
		ID:       "ag-healthy-a-" + suffix,
		Provider: provider,
		Status:   StatusActive,
		Metadata: map[string]any{"refresh_token": "refresh-a-" + suffix},
		ModelStates: map[string]*ModelState{
			routeModel: {Status: StatusActive},
			targetHigh: {Status: StatusActive, NextRetryAfter: time.Now().Add(-time.Minute)},
		},
	}
	registered, errRegister := manager.Register(WithSkipPersist(ctx), authA)
	if errRegister != nil {
		t.Fatalf("Register(%s): %v", authA.ID, errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(registered.ID, provider, []*registry.ModelInfo{
		{ID: routeModel},
		{ID: targetHigh},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(registered.ID) })
	manager.RegisterExecutor(scriptedFailoverExecutor{
		provider: provider,
		execute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
		},
	})

	spyKV := &countingVariantKVClient{}
	prevProvider := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) {
		return spyKV, true, nil
	})
	t.Cleanup(func() {
		kvstore.RegisterHomeProvider(prevProvider)
	})

	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body}

	if _, _, errPick := manager.pickNext(ctx, provider, routeModel, opts, map[string]struct{}{}); errPick != nil {
		t.Fatalf("pickNext: %v", errPick)
	}
	if _, _, _, errPick := manager.pickNextMixed(ctx, []string{provider}, routeModel, opts, map[string]struct{}{}); errPick != nil {
		t.Fatalf("pickNextMixed: %v", errPick)
	}
	if _, errAvail := manager.availableAuthsForRouteModelForRequest(ctx, []*Auth{registered}, provider, routeModel, time.Now(), false, opts); errAvail != nil {
		t.Fatalf("availableAuthsForRouteModelForRequest: %v", errAvail)
	}
	if got := spyKV.gets.Load(); got != 0 {
		t.Fatalf("KVGet calls for healthy warmed credential = %d, want 0", got)
	}
}
