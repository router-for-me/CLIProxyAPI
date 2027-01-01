package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// codexUsageLimitTestBody is the refusal of an account whose primary window is the weekly one.
const codexUsageLimitTestBody = `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":1795734131,"eligible_promo":null,"limit_window_minutes":10080,"resets_in_seconds":345600}}`

const codexUsageLimitTestDelay = 96 * time.Hour

func TestCooldownSignalsForResultKeepsCodexUsageLimit(t *testing.T) {
	plus := map[string]string{codexUsageLimitSignal: "plus"}
	noPlan := map[string]string{codexUsageLimitSignal: ""}
	for _, tt := range []struct {
		name    string
		code    string
		message string
		want    map[string]string
	}{
		{name: "error envelope", message: codexUsageLimitTestBody, want: plus},
		{name: "prefixed message", message: "status 429: " + codexUsageLimitTestBody, want: plus},
		{name: "top-level type", message: `{"type":"usage_limit_reached","plan_type":"plus"}`, want: plus},
		{name: "error code", message: `{"error":{"code":"usage_limit_reached","plan_type":"plus"}}`, want: plus},
		{name: "top-level code", message: `{"code":"usage_limit_reached"}`, want: noPlan},
		{name: "body.error envelope", message: `{"body":{"error":{"type":"usage_limit_reached"}}}`, want: noPlan},
		{name: "response.error envelope", message: `{"response":{"error":{"type":"usage_limit_reached"}}}`, want: noPlan},
		{name: "invalid plan type", message: `{"error":{"type":"usage_limit_reached","plan_type":"plus\nx"}}`, want: noPlan},
		{name: "result error code", code: " Usage_Limit_Reached ", message: "quota exceeded", want: noPlan},
		{name: "result error code with an unclassified body", code: "usage_limit_reached", message: `{"error":{"message":"quota exceeded"}}`, want: noPlan},
		{name: "result error code with a classified body", code: "usage_limit_reached", message: codexUsageLimitTestBody, want: plus},
		{name: "other upstream error", code: "server_error", message: `{"error":{"type":"server_error","code":"server_error","message":"usage limit reached on a dependency"}}`},
		{name: "not JSON", message: "usage_limit_reached"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := cooldownSignalsForResult(Result{Provider: "codex", Error: &Error{Code: tt.code, Message: tt.message}}, nil)
			if !maps.Equal(got, tt.want) {
				t.Fatalf("cooldownSignalsForResult() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Handlers write the headers before the body and may keep the error, so every
// rendering must report the reset stored on it instead of one based on the clock.
func TestModelCooldownReportsCodexUsageLimit(t *testing.T) {
	err := newModelCooldownErrorForCandidates("gpt-6.2-sol", "", 2*time.Hour, nil, false, map[string]string{codexUsageLimitSignal: "plus"})
	err.resetAt = time.Unix(1795734131, 0)
	want := `{"error":{"code":"model_cooldown","message":"All credentials for model gpt-6.2-sol are cooling down","model":"gpt-6.2-sol","reset_seconds":7200,"reset_time":"2h0m0s","type":"usage_limit_reached","resets_at":1795734131,"resets_in_seconds":7200,"plan_type":"plus"}}`
	for range 2 {
		if got := err.SafeResponseHeaders().Get("Retry-After"); got != "7200" {
			t.Fatalf("Retry-After = %q, want the 7200 seconds of the body", got)
		}
		if got := err.Error(); got != want {
			t.Fatalf("Error() = %s, want %s", got, want)
		}
	}
}

func TestModelCooldownWithoutCodexUsageLimitUnchanged(t *testing.T) {
	for _, tt := range []struct {
		name    string
		resetIn time.Duration
		signals map[string]string
		want    string
	}{
		{name: "no evidence", resetIn: 2 * time.Hour, want: `"reset_seconds":7200,"reset_time":"2h0m0s"}}`},
		{name: "short cooldown", resetIn: 4 * time.Minute, signals: map[string]string{codexUsageLimitSignal: "plus"}, want: `"reset_seconds":240,"reset_time":"4m0s"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want := `{"error":{"code":"model_cooldown","last_upstream_error":"usage_limit_reached: The usage limit has been reached","message":"All credentials for model gpt-6.2-sol are cooling down via provider codex (last error: usage_limit_reached: The usage limit has been reached)","model":"gpt-6.2-sol","provider":"codex",` + tt.want
			if got := newModelCooldownErrorForCandidates("gpt-6.2-sol", "codex", tt.resetIn, errors.New(codexUsageLimitTestBody), false, tt.signals).Error(); got != want {
				t.Fatalf("Error() = %s, want %s", got, want)
			}
		})
	}
}

type codexUsageLimitTestError struct{}

func (codexUsageLimitTestError) Error() string            { return codexUsageLimitTestBody }
func (codexUsageLimitTestError) StatusCode() int          { return http.StatusTooManyRequests }
func (codexUsageLimitTestError) IsCredentialScoped() bool { return true }
func (codexUsageLimitTestError) RetryAfter() *time.Duration {
	delay := codexUsageLimitTestDelay
	return &delay
}

func newCodexUsageLimitTestManager(t *testing.T, selector Selector, store CooldownStateStore, models []string, authIDs ...string) *Manager {
	t.Helper()
	manager := NewManager(nil, selector, nil)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetCooldownStateStore(store)
	manager.RegisterExecutor(&mockCustomErrorExecutor{identifier: "codex", executeFn: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{}, codexUsageLimitTestError{}
	}})
	infos := make([]*registry.ModelInfo, len(models))
	for i, model := range models {
		infos[i] = &registry.ModelInfo{ID: model}
	}
	for _, authID := range authIDs {
		registry.GetGlobalRegistry().RegisterClient(authID, "codex", infos)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
		if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: "codex", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register() error = %v", errRegister)
		}
	}
	return manager
}

// codexUsageLimitTestFailure is an upstream failure reported by an in-flight request.
type codexUsageLimitTestFailure struct {
	status          int
	message         string
	credentialScope bool
	retryAfter      time.Duration
	withoutModel    bool
}

func (f codexUsageLimitTestFailure) mark(manager *Manager, authID, model string) {
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, http.Header{
		"X-Codex-Plan-Type":                {"plus"},
		"X-Codex-Primary-Used-Percent":     {"100"},
		"X-Codex-Primary-Window-Minutes":   {"10080"},
		"X-Codex-Secondary-Used-Percent":   {"12"},
		"X-Codex-Secondary-Window-Minutes": {"300"},
	})
	result := Result{AuthID: authID, Provider: "codex", Model: model, CredentialScope: f.credentialScope, Error: &Error{Message: f.message, HTTPStatus: f.status}}
	if f.retryAfter > 0 {
		result.RetryAfter = &f.retryAfter
	}
	if f.withoutModel {
		result.Model = ""
	}
	manager.MarkResult(ctx, result)
}

// requireCodexUsageLimitCooldown checks the answer to a request made while model
// cools down. A zero resetAfter means the cooldown is not a usage limit.
func requireCodexUsageLimitCooldown(t *testing.T, manager *Manager, model string, start time.Time, resetAfter time.Duration) {
	t.Helper()
	_, errExecute := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	var cooldown *modelCooldownError
	if !errors.As(errExecute, &cooldown) {
		t.Fatalf("Execute() error = %v, want a model cooldown", errExecute)
	}
	// The exhausted window may be the primary or the secondary one, so no X-Codex-* slot can be claimed.
	for key := range cooldown.Headers() {
		if strings.HasPrefix(key, "X-Codex-") {
			t.Fatalf("cooldown headers = %v, want no Codex window", cooldown.Headers())
		}
	}
	body := ojson.Parse(cooldown.Error()).Get("error")
	if resetAfter == 0 {
		if body.Get("type").Exists() || body.Get("resets_at").Exists() {
			t.Fatalf("cooldown body = %s, want no usage-limit fields", body.Raw)
		}
		return
	}
	earliest, latest := start.Add(resetAfter).Unix(), time.Now().Add(resetAfter).Unix()+1
	if resetsAt := body.Get("resets_at").Int(); body.Get("type").String() != "usage_limit_reached" || body.Get("plan_type").String() != "plus" || resetsAt < earliest || resetsAt > latest {
		t.Fatalf("cooldown body = %s, want a plus usage limit resetting in [%d, %d]", body.Raw, earliest, latest)
	}
}

// After the upstream refusal, the next request for any model of the account is
// answered by the cooldown, which must still be recognisable as a usage limit
// with the reset Codex can resume at.
func TestManagerCooldownAfterCodexUsageLimitReportsUsageLimit(t *testing.T) {
	models, start := []string{"codex-usage-limit-model-" + uuid.NewString(), "codex-usage-limit-model-" + uuid.NewString()}, time.Now()
	manager := newCodexUsageLimitTestManager(t, nil, nil, models, uuid.NewString())
	if _, errFirst := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: models[0]}, cliproxyexecutor.Options{}); errFirst == nil {
		t.Fatal("first Execute() succeeded, want the upstream usage limit")
	}
	for _, model := range models {
		requireCodexUsageLimitCooldown(t, manager, model, start, codexUsageLimitTestDelay)
	}
}

// The usage limit belongs to the deadline it set: later failures replace LastError
// but not that evidence, unless they also extend the cooldown.
func TestCodexUsageLimitFollowsCooldownDeadline(t *testing.T) {
	usageLimit := func(credentialScope bool) codexUsageLimitTestFailure {
		return codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: codexUsageLimitTestBody, credentialScope: credentialScope, retryAfter: codexUsageLimitTestDelay}
	}
	rateLimit := func(credentialScope bool, retryAfter time.Duration) codexUsageLimitTestFailure {
		return codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: `{"error":{"type":"rate_limit_exceeded"}}`, credentialScope: credentialScope, retryAfter: retryAfter}
	}
	late := func(status int) codexUsageLimitTestFailure {
		return codexUsageLimitTestFailure{status: status, message: http.StatusText(status)}
	}
	unavailable := late(http.StatusServiceUnavailable)
	usageLimitWithoutModel := usageLimit(true)
	usageLimitWithoutModel.withoutModel = true
	for _, tt := range []struct {
		name       string
		failures   []codexUsageLimitTestFailure
		resetAfter time.Duration
	}{
		{name: "late 503", failures: []codexUsageLimitTestFailure{usageLimit(true), unavailable}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 503 with model-level cooling", failures: []codexUsageLimitTestFailure{usageLimit(false), unavailable}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 401", failures: []codexUsageLimitTestFailure{usageLimit(true), late(http.StatusUnauthorized)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 401 with model-level cooling", failures: []codexUsageLimitTestFailure{usageLimit(false), late(http.StatusUnauthorized)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 403", failures: []codexUsageLimitTestFailure{usageLimit(true), late(http.StatusForbidden)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 403 with model-level cooling", failures: []codexUsageLimitTestFailure{usageLimit(false), late(http.StatusForbidden)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 404", failures: []codexUsageLimitTestFailure{usageLimit(true), late(http.StatusNotFound)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 404 with model-level cooling", failures: []codexUsageLimitTestFailure{usageLimit(false), late(http.StatusNotFound)}, resetAfter: codexUsageLimitTestDelay},
		{name: "late 503 after a limit without a model", failures: []codexUsageLimitTestFailure{usageLimitWithoutModel, unavailable}, resetAfter: codexUsageLimitTestDelay},
		{name: "late shorter rate limit", failures: []codexUsageLimitTestFailure{usageLimit(true), rateLimit(true, time.Hour)}, resetAfter: codexUsageLimitTestDelay},
		{name: "model limit outlasting an account quota", failures: []codexUsageLimitTestFailure{rateLimit(true, time.Hour), usageLimit(false), unavailable}, resetAfter: codexUsageLimitTestDelay},
		{name: "longer rate limit", failures: []codexUsageLimitTestFailure{usageLimit(true), rateLimit(true, 2*codexUsageLimitTestDelay)}},
		{name: "longer rate limit with model-level cooling", failures: []codexUsageLimitTestFailure{usageLimit(false), rateLimit(false, 2*codexUsageLimitTestDelay)}},
		{name: "model rate limit outlasting the account limit", failures: []codexUsageLimitTestFailure{usageLimit(true), rateLimit(false, 2*codexUsageLimitTestDelay)}},
	} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/affinity=%t", tt.name, affinity), func(t *testing.T) {
				newSelector := func() Selector {
					if affinity {
						return NewSessionAffinitySelector(&RoundRobinSelector{})
					}
					return nil
				}
				model, authID, start := "codex-usage-limit-model-"+uuid.NewString(), uuid.NewString(), time.Now()
				store := NewFileCooldownStateStore(t.TempDir())
				manager := newCodexUsageLimitTestManager(t, newSelector(), store, []string{model}, authID)
				for _, failure := range tt.failures {
					failure.mark(manager, authID, model)
				}
				requireCodexUsageLimitCooldown(t, manager, model, start, tt.resetAfter)

				manager.PersistCooldownStates(context.Background())
				restarted := newCodexUsageLimitTestManager(t, newSelector(), store, []string{model}, authID)
				if errRestore := restarted.RestoreCooldownStates(context.Background()); errRestore != nil {
					t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
				}
				requireCodexUsageLimitCooldown(t, restarted, model, start, tt.resetAfter)
			})
		}
	}
}

// A pool recovers with its earliest credential, so only that one decides whether
// the cooldown is a usage limit.
func TestCodexUsageLimitFollowsEarliestCredential(t *testing.T) {
	for _, tt := range []struct {
		name       string
		otherReset time.Duration
		resetAfter time.Duration
	}{
		{name: "usage limit recovers first", otherReset: 2 * codexUsageLimitTestDelay, resetAfter: codexUsageLimitTestDelay},
		{name: "other cooldown recovers first", otherReset: time.Hour},
	} {
		for _, affinity := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/affinity=%t", tt.name, affinity), func(t *testing.T) {
				var selector Selector
				if affinity {
					selector = NewSessionAffinitySelector(&RoundRobinSelector{})
				}
				model, limited, other, start := "codex-usage-limit-model-"+uuid.NewString(), uuid.NewString(), uuid.NewString(), time.Now()
				manager := newCodexUsageLimitTestManager(t, selector, nil, []string{model}, limited, other)
				codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: codexUsageLimitTestBody, credentialScope: true, retryAfter: codexUsageLimitTestDelay}.mark(manager, limited, model)
				codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: `{"error":{"type":"rate_limit_exceeded"}}`, credentialScope: true, retryAfter: tt.otherReset}.mark(manager, other, model)
				requireCodexUsageLimitCooldown(t, manager, model, start, tt.resetAfter)
			})
		}
	}
}

// Once a credential-wide limit expires, auth.Quota starts mirroring its models'
// cooldowns, and the evidence it still holds must not be read as theirs.
func TestExpiredCodexUsageLimitDoesNotMarkLaterCooldown(t *testing.T) {
	model, authID, start := "codex-usage-limit-model-"+uuid.NewString(), uuid.NewString(), time.Now()
	manager := newCodexUsageLimitTestManager(t, nil, nil, []string{model}, authID)
	codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: codexUsageLimitTestBody, credentialScope: true, retryAfter: codexUsageLimitTestDelay}.mark(manager, authID, model)
	manager.mu.Lock()
	auth, past := manager.auths[authID], start.Add(-time.Minute)
	state := auth.ModelStates[model]
	auth.NextRetryAfter, auth.Quota.NextRecoverAt = past, past
	state.NextRetryAfter, state.Quota.NextRecoverAt = past, past
	manager.mu.Unlock()
	codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: `{"error":{"type":"rate_limit_exceeded"}}`, retryAfter: time.Hour}.mark(manager, authID, model)
	requireCodexUsageLimitCooldown(t, manager, model, start, 0)
}

// A longer block may hide the usage limit for a while. The evidence must survive a
// restart in that time, because the limit governs again once the other block is gone.
func TestMaskedCodexUsageLimitSurvivesRestart(t *testing.T) {
	const resetAfter = 10 * time.Minute
	for _, credentialScope := range []bool{false, true} {
		t.Run(fmt.Sprintf("credentialScope=%t", credentialScope), func(t *testing.T) {
			model, authID, start := "codex-usage-limit-model-"+uuid.NewString(), uuid.NewString(), time.Now()
			store := NewFileCooldownStateStore(t.TempDir())
			manager := newCodexUsageLimitTestManager(t, nil, store, []string{model}, authID)
			codexUsageLimitTestFailure{status: http.StatusTooManyRequests, message: codexUsageLimitTestBody, credentialScope: credentialScope, retryAfter: resetAfter}.mark(manager, authID, model)
			codexUsageLimitTestFailure{status: http.StatusUnauthorized, message: http.StatusText(http.StatusUnauthorized)}.mark(manager, authID, model)
			manager.PersistCooldownStates(context.Background())

			restarted := newCodexUsageLimitTestManager(t, nil, store, []string{model}, authID)
			if errRestore := restarted.RestoreCooldownStates(context.Background()); errRestore != nil {
				t.Fatalf("RestoreCooldownStates() error = %v", errRestore)
			}
			requireCodexUsageLimitCooldown(t, restarted, model, start, 0) // the 401 governs for now

			restarted.refreshAuth(context.Background(), authID)
			requireCodexUsageLimitCooldown(t, restarted, model, start, resetAfter)
		})
	}
}
