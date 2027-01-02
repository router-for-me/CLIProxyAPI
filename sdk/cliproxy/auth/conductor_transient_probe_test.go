package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSingleCodexTransientProbeAdmissionAndBackoff(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive}
	m.auths[credential.ID] = credential
	const model = "gpt-6.2"
	newRequest := func() (context.Context, *inFlightScope) {
		scope := m.beginInFlight("")
		t.Cleanup(scope.end)
		return contextWithInFlightScope(context.Background(), scope), scope
	}
	initial, _ := newRequest()
	staleSeq := m.NextExecutionSeq()
	report := func(ctx context.Context, status int, retryAfter *time.Duration) {
		result := Result{AuthID: credential.ID, Provider: "codex", Model: model, ExecutionSeq: m.NextExecutionSeq(), Success: status == http.StatusOK, RetryAfter: retryAfter}
		if !result.Success {
			result.Error = &Error{HTTPStatus: status, Message: http.StatusText(status)}
		}
		m.MarkResult(ctx, result)
	}
	report(initial, http.StatusBadGateway, nil)
	state := existingModelState(credential, model)
	if state.transientProbeDelay != 10*time.Second {
		t.Fatalf("initial delay = %v", state.transientProbeDelay)
	}
	checkInitialBlocked, _ := newRequest()
	if err := m.claimTransientProbe(checkInitialBlocked, credential, model, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("admitted a probe before the deadline")
	}

	expire := func() {
		state.NextRetryAfter = time.Now().Add(-time.Second)
		state.nonQuotaCooldownUntil = state.NextRetryAfter
		state.nonCapacityCooldownUntil = state.NextRetryAfter
		state.nonAuthNonQuotaCooldownUntil = state.NextRetryAfter
		state.nonAuthNonCapacityCooldownUntil = state.NextRetryAfter
	}
	expire()
	m.MarkResult(initial, Result{AuthID: credential.ID, Provider: "codex", Model: model, ExecutionSeq: staleSeq, Success: true})
	if state.transientProbeDelay != 10*time.Second {
		t.Fatal("success from before the cooldown cleared the pending probe")
	}

	request := pluginapi.SchedulerPickRequest{
		Providers:  []string{"codex"},
		Candidates: schedulerAuthCandidates([]*Auth{credential}),
	}
	m.presentTransientProbeCandidate(&request, []*Auth{credential}, model)
	if got := request.Candidates[0].Status; got != string(StatusActive) {
		t.Fatalf("plugin candidate status = %q", got)
	}
	admitted := make(chan context.Context, 16)
	var group sync.WaitGroup
	for range 16 {
		ctx, _ := newRequest()
		group.Go(func() {
			if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err == nil {
				admitted <- ctx
			}
		})
	}
	group.Wait()
	if len(admitted) != 1 {
		t.Fatalf("admitted %d probes, want 1", len(admitted))
	}
	winner := <-admitted
	report(winner, http.StatusServiceUnavailable, nil)
	if state.transientProbeDelay != 20*time.Second {
		t.Fatalf("second delay = %v", state.transientProbeDelay)
	}
	if err := m.claimTransientProbe(winner, credential, model, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("retry admitted before the new backoff elapsed")
	}
	expire()
	if err := m.claimTransientProbe(winner, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("the same request could not claim a later probe: %v", err)
	}
	for _, transportErr := range []error{io.EOF, syscall.ECONNRESET} {
		m.MarkResult(winner, Result{
			AuthID: credential.ID, Provider: "codex", Model: model,
			ExecutionSeq: m.NextExecutionSeq(), Error: resultErrorFromError(transportErr),
		})
		if state.transientProbeDelay != 20*time.Second || state.transientProbeOwner != nil {
			t.Fatalf("transport failure %v changed the delay or retained ownership", transportErr)
		}
		if err := m.claimTransientProbe(winner, credential, model, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("retry after %v could not claim another probe: %v", transportErr, err)
		}
	}
	inFlightScopeFromContext(winner).end()
	expire()
	cancelled, cancelledScope := newRequest()
	if err := m.claimTransientProbe(cancelled, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatal(err)
	}
	cancelledScope.end()
	replacement, _ := newRequest()
	if err := m.claimTransientProbe(replacement, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("a finished request held the probe slot: %v", err)
	}
	report(replacement, http.StatusOK, nil)
	if state.transientProbeDelay != 0 || state.transientProbeOwner != nil {
		t.Fatal("successful probe did not clear the backoff")
	}
}

func TestSingleCodexTransientProbeKeepsProtectedErrors(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		retryAfter *time.Duration
		second     bool
	}{
		{name: "unauthorized", status: http.StatusUnauthorized},
		{name: "quota", status: http.StatusTooManyRequests},
		{name: "retry-after", status: http.StatusServiceUnavailable, retryAfter: new(2 * time.Minute)},
		{name: "multiple credentials", status: http.StatusBadGateway, second: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
			credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive}
			m.auths[credential.ID] = credential
			if test.second {
				m.auths["other"] = &Auth{ID: "other", Provider: "codex", Status: StatusActive}
			}
			scope := m.beginInFlight("")
			defer scope.end()
			ctx := contextWithInFlightScope(context.Background(), scope)
			m.MarkResult(ctx, Result{
				AuthID: credential.ID, Provider: "codex", Model: "gpt-6.2", ExecutionSeq: m.NextExecutionSeq(),
				Error: &Error{HTTPStatus: test.status, Message: http.StatusText(test.status)}, RetryAfter: test.retryAfter,
			})
			state := existingModelState(credential, "gpt-6.2")
			if state != nil && state.transientProbeDelay != 0 {
				t.Fatal("unexpected transient probe")
			}
			if test.retryAfter != nil && (state == nil || time.Until(state.NextRetryAfter) < *test.retryAfter-time.Second) {
				t.Fatal("reported Retry-After was shortened")
			}
		})
	}
}

func TestSingleCodexTransientProbeThroughPlugin(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	m.SetRetryConfig(0, 0, 0)
	executor := &probeCountExecutor{inFlightFailThenBlockExecutor: newInFlightFailThenBlockExecutor("codex")}
	m.RegisterExecutor(executor)
	const authID = "single-probe-plugin-test"
	const model = "gpt-6.2"
	registerInFlightAuth(t, m, authID, "codex", model)
	m.SetPluginScheduler(&fakePluginScheduler{
		pick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			if len(req.Candidates) == 1 && req.Candidates[0].Status == string(StatusActive) {
				return pluginapi.SchedulerPickResponse{Handled: true, AuthID: authID}, true, nil
			}
			return pluginapi.SchedulerPickResponse{Handled: true, Reject: true}, true, nil
		},
	})
	executor.releaseOnce.Do(func() { close(executor.release) })

	request := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":"hi"}`)}
	run := func() error {
		_, err := m.Execute(context.Background(), []string{"codex"}, request, cliproxyexecutor.Options{})
		return err
	}
	if err := run(); err == nil {
		t.Fatal("expected the first call to fail upstream")
	}
	if err := run(); err == nil || executor.calls.Load() != 1 {
		t.Fatalf("admitted upstream call before probe deadline, calls = %d, err = %v", executor.calls.Load(), err)
	}
	m.mu.Lock()
	auth := m.auths[authID]
	state := existingModelState(auth, model)
	if state == nil || state.transientProbeDelay != transientProbeInitialDelay {
		m.mu.Unlock()
		t.Fatal("upstream failure did not arm a probe")
	}
	past := time.Now().Add(-time.Second)
	state.NextRetryAfter = past
	state.nonQuotaCooldownUntil = past
	state.nonCapacityCooldownUntil = past
	state.nonAuthNonQuotaCooldownUntil = past
	state.nonAuthNonCapacityCooldownUntil = past
	m.mu.Unlock()

	if _, err := m.ExecuteCount(context.Background(), []string{"codex"}, request, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("count after the cooldown did not reach the executor: %v", err)
	}
	if state.transientProbeDelay != transientProbeInitialDelay || state.transientProbeOwner != nil {
		t.Fatal("count modified the pending probe")
	}
	executor.countErr = errors.New("tokenizer failed")
	if _, err := m.ExecuteCount(context.Background(), []string{"codex"}, request, cliproxyexecutor.Options{}); !errors.Is(err, executor.countErr) {
		t.Fatalf("count returned %v, want the local tokenizer error", err)
	}
	if state.transientProbeDelay != transientProbeInitialDelay || state.transientProbeOwner != nil {
		t.Fatal("failed local count modified the pending probe")
	}

	if err := run(); err != nil || executor.calls.Load() != 2 {
		t.Fatalf("probe did not pass the plugin, calls = %d, err = %v", executor.calls.Load(), err)
	}
	if err := run(); err != nil || executor.calls.Load() != 3 {
		t.Fatalf("normal execution did not resume, calls = %d, err = %v", executor.calls.Load(), err)
	}
}

type probeCountExecutor struct {
	*inFlightFailThenBlockExecutor
	countErr error
}

func (e *probeCountExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, e.countErr
}

func TestSingleCodexTransientProbeHonorsCoolingReload(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	const model = "gpt-6.2"
	owner := m.beginInFlight("")
	defer owner.end()
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive}
	state := ensureModelState(credential, model)
	state.transientProbeDelay = transientProbeInitialDelay
	state.transientProbeOwner = owner
	state.NextRetryAfter = time.Now().Add(time.Second)
	state.Unavailable = true
	m.auths[credential.ID] = credential

	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true, DisableCooling: true})
	for range 2 {
		scope := m.beginInFlight("")
		defer scope.end()
		ctx := contextWithInFlightScope(context.Background(), scope)
		if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("probe gate still enabled after disabling cooling: %v", err)
		}
	}
}

func TestSingleCodexTransientProbeUsesRequestedModelFailure(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive}
	m.auths[credential.ID] = credential
	scope := m.beginInFlight("")
	defer scope.end()
	ctx := contextWithInFlightScope(context.Background(), scope)
	const model = "gpt-6.2"
	m.MarkResult(ctx, Result{
		AuthID: credential.ID, Provider: "codex", Model: model, ExecutionSeq: m.NextExecutionSeq(),
		Error: &Error{HTTPStatus: http.StatusBadGateway, Message: "Bad Gateway"},
	})
	m.MarkResult(ctx, Result{
		AuthID: credential.ID, Provider: "codex", Model: "other", ExecutionSeq: m.NextExecutionSeq(),
		Error: &Error{HTTPStatus: http.StatusNotFound, Message: "model not found"},
	})
	state := existingModelState(credential, model)
	if state.transientProbeDelay != transientProbeInitialDelay || statusCodeFromResult(credential.LastError) != http.StatusNotFound {
		t.Fatal("test setup did not leave the armed probe with an unrelated credential summary")
	}
	state.NextRetryAfter = time.Now().Add(-time.Second)
	candidates := []*Auth{credential}
	request := pluginapi.SchedulerPickRequest{Candidates: schedulerAuthCandidates(candidates)}
	m.presentTransientProbeCandidate(&request, candidates, model)
	if got := request.Candidates[0].Status; got != string(StatusActive) {
		t.Fatalf("armed candidate sent to plugin as %q", got)
	}
	request = pluginapi.SchedulerPickRequest{Candidates: schedulerAuthCandidates(candidates)}
	m.presentTransientProbeCandidate(&request, candidates, "other")
	if got := request.Candidates[0].Status; got != string(StatusError) {
		t.Fatalf("unrelated failed model sent to plugin as %q", got)
	}
}

func TestSingleCodexTransientProbeSurvivesCooldownRestore(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true, SaveCooldownStatus: true, AuthDir: t.TempDir()})
	const model = "gpt-6.2"
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive}
	m.auths[credential.ID] = credential
	scope := m.beginInFlight("")
	defer scope.end()
	ctx := contextWithInFlightScope(context.Background(), scope)
	m.MarkResult(ctx, Result{
		AuthID: credential.ID, Provider: "codex", Model: model, ExecutionSeq: m.NextExecutionSeq(),
		Error: &Error{HTTPStatus: http.StatusBadGateway, Message: "Bad Gateway"},
	})
	state := existingModelState(credential, model)
	// Model an already reserved probe while an unexpired store observation
	// is being reapplied to the same live model state.
	state.transientProbeOwner = scope
	records := m.cooldownStateRecordsForAuthLocked(credential, time.Now())
	if len(records) == 0 {
		t.Fatal("expected a stored cooldown observation")
	}
	m.cooldownStore = &mockCooldownStateStore{records: records}
	if err := m.RestoreCooldownStates(ctx); err != nil {
		t.Fatal(err)
	}
	state = existingModelState(m.auths[credential.ID], model)
	if state.transientProbeDelay != transientProbeInitialDelay || state.transientProbeOwner != scope {
		t.Fatal("restoring cooldowns discarded the live recovery probe")
	}
}

func TestTransientProbeCompactionKeepsParentAdmissionUntilAttemptEnds(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	const model = "gpt-6.2"
	state := &ModelState{transientProbeDelay: transientProbeInitialDelay}
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive, ModelStates: map[string]*ModelState{model: state}}
	m.auths[credential.ID] = credential

	newRequest := func(parent context.Context) context.Context {
		scope := m.beginInFlight("")
		t.Cleanup(scope.end)
		return contextWithInFlightScope(parent, scope)
	}
	parent := newRequest(context.Background())
	child := newRequest(parent)
	contender := newRequest(context.Background())
	claim := func(ctx context.Context) error {
		return m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{})
	}
	if err := claim(parent); err != nil {
		t.Fatalf("parent could not claim probe: %v", err)
	}
	if err := claim(child); err != nil {
		t.Fatalf("nested execution could not use parent admission: %v", err)
	}
	result := Result{AuthID: credential.ID, Provider: "codex", Model: model, RouteModel: model, ExecutionSeq: m.NextExecutionSeq(), Error: &Error{HTTPStatus: http.StatusBadGateway}}
	m.recordAvailabilityNeutralResult(child, result)
	if state.transientProbeOwner != inFlightScopeFromContext(parent) {
		t.Fatal("nested attempt released the parent admission")
	}
	if err := claim(contender); err == nil {
		t.Fatal("unrelated request reused the parent's admission")
	}
	m.recordAvailabilityNeutralResult(parent, result)
	if state.transientProbeOwner != nil || state.transientProbeDelay != transientProbeInitialDelay {
		t.Fatal("availability-neutral failure retained ownership or changed the probe delay")
	}
	if err := claim(parent); err != nil {
		t.Fatalf("parent retry could not reclaim the probe: %v", err)
	}
}

func TestTransientProbeReleasesAttemptAfterCredentialRefresh(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	const model = "gpt-6.2"
	deadline := time.Now().Add(-time.Second)
	previous := &Error{HTTPStatus: http.StatusServiceUnavailable}
	state := &ModelState{NextRetryAfter: deadline, LastError: previous, transientProbeDelay: transientProbeInitialDelay}
	credential := &Auth{ID: "codex", Provider: "codex", Status: StatusActive, CredentialVersion: 1, ModelStates: map[string]*ModelState{model: state}}
	m.auths[credential.ID] = credential

	scope := m.beginInFlight("")
	t.Cleanup(scope.end)
	ctx := contextWithInFlightScope(context.Background(), scope)
	if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("claim probe: %v", err)
	}

	result := Result{
		AuthID: credential.ID, Provider: "codex", Model: model, RouteModel: model,
		CredentialVersion: credential.CredentialVersion, ExecutionSeq: m.NextExecutionSeq(),
		Error: &Error{HTTPStatus: http.StatusBadGateway},
	}
	credential.CredentialVersion++
	m.MarkResult(ctx, result)

	if state.transientProbeOwner != nil {
		t.Fatal("stale result retained probe ownership")
	}
	if state.transientProbeDelay != transientProbeInitialDelay || !state.NextRetryAfter.Equal(deadline) || state.LastError != previous {
		t.Fatal("stale result changed availability state")
	}
	if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("retry could not claim a probe on the refreshed credential: %v", err)
	}
}

func TestTransientProbeSurvivesRegistryReconciliation(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	credential := &Auth{ID: t.Name(), Provider: "codex", Status: StatusError}
	const model = "gpt-6.2"
	state := ensureModelState(credential, model)
	state.Status = StatusError
	state.Unavailable = true
	state.NextRetryAfter = time.Now().Add(-time.Second)
	state.transientProbeDelay = transientProbeInitialDelay
	m.auths[credential.ID] = credential

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(credential.ID) })
	owner := m.beginInFlight("")
	defer owner.end()
	if err := m.claimTransientProbe(contextWithInFlightScope(t.Context(), owner), credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("claim expired probe: %v", err)
	}

	m.ReconcileRegistryModelStates(t.Context(), credential.ID)
	state = existingModelState(credential, model)
	if state == nil || state.transientProbeDelay != transientProbeInitialDelay || state.transientProbeOwner != owner {
		t.Fatal("registry reconciliation lost pending probe ownership or backoff")
	}
	competing := m.beginInFlight("")
	defer competing.end()
	if err := m.claimTransientProbe(contextWithInFlightScope(t.Context(), competing), credential, model, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("registry reconciliation admitted a second probe")
	}
}

func TestTransientProbeReleasedWhenResultPolicyDropsFeedback(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{SingleCodexTransientProbe: true})
	credential := &Auth{ID: t.Name(), Provider: "codex", Status: StatusError}
	const model = "gpt-6.2"
	state := ensureModelState(credential, model)
	deadline := time.Now().Add(-time.Second)
	state.NextRetryAfter = deadline
	state.transientProbeDelay = transientProbeInitialDelay
	m.auths[credential.ID] = credential

	scope := m.beginInFlight("")
	defer scope.end()
	ctx := contextWithInFlightScope(t.Context(), scope)
	if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatal(err)
	}
	m.SetResultPolicy(ResultPolicyFunc(func(_ context.Context, result Result) Result {
		result.AuthID = ""
		return result
	}))
	m.MarkResult(ctx, Result{
		AuthID: credential.ID, Provider: credential.Provider, RouteModel: model, Model: model,
		ExecutionSeq: m.NextExecutionSeq(), Error: &Error{HTTPStatus: http.StatusBadGateway},
	})

	if state.transientProbeOwner != nil || state.transientProbeDelay != transientProbeInitialDelay ||
		!state.NextRetryAfter.Equal(deadline) || credential.Failed != 0 {
		t.Fatal("dropped result retained probe ownership or changed cooldown and counters")
	}
	if err := m.claimTransientProbe(ctx, credential, model, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("same request could not claim another probe: %v", err)
	}
}
