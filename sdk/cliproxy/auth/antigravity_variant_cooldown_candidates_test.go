package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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
