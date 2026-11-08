package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestBuildErrorEventPayloadIncludesConfiguredAccountID(t *testing.T) {
	authWithAccount := &Auth{
		ID:       "claude:apikey:abc123",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAPIKey:              "sk-ant-secret",
			AttributeSource:              "config:claude[abc123]",
			AttributeConfiguredAccountID: "  acct-err-1  ",
		},
	}
	payload, ok := buildErrorEventPayload(Result{
		AuthID:   authWithAccount.ID,
		Provider: "claude",
		Model:    "claude-sonnet-4",
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"},
	}, authWithAccount)
	if !ok {
		t.Fatal("buildErrorEventPayload() returned ok=false")
	}
	var decoded map[string]any
	if errUnmarshal := json.Unmarshal(payload, &decoded); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}
	if got, _ := decoded["account_id"].(string); got != "acct-err-1" {
		t.Fatalf("error event account_id = %q, want %q", got, "acct-err-1")
	}

	authWithoutAccount := &Auth{
		ID:       "claude:apikey:def456",
		Provider: "claude",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAPIKey: "sk-ant-secret-2",
			AttributeSource: "config:claude[def456]",
		},
	}
	payloadEmpty, okEmpty := buildErrorEventPayload(Result{
		AuthID:   authWithoutAccount.ID,
		Provider: "claude",
		Model:    "claude-sonnet-4",
		Success:  false,
		Error:    &Error{HTTPStatus: http.StatusInternalServerError, Message: "boom"},
	}, authWithoutAccount)
	if !okEmpty {
		t.Fatal("buildErrorEventPayload(empty) returned ok=false")
	}
	var decodedEmpty map[string]any
	if errUnmarshal := json.Unmarshal(payloadEmpty, &decodedEmpty); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(empty) error = %v", errUnmarshal)
	}
	if _, exists := decodedEmpty["account_id"]; exists {
		t.Fatalf("expected account_id to be omitted when unset, got %#v", decodedEmpty["account_id"])
	}
}

type blockingFailureExecutor struct {
	provider    string
	startedOnce sync.Once
	started     chan struct{}
	release     chan struct{}
}

func (e *blockingFailureExecutor) Identifier() string { return e.provider }

func (e *blockingFailureExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.startedOnce.Do(func() { close(e.started) })
	select {
	case <-e.release:
	case <-ctx.Done():
		return cliproxyexecutor.Response{}, ctx.Err()
	}
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}
}

func (e *blockingFailureExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.startedOnce.Do(func() { close(e.started) })
	select {
	case <-e.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}
}

func (e *blockingFailureExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *blockingFailureExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusNotImplemented, Message: "CountTokens not implemented"}
}

func (e *blockingFailureExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "HttpRequest not implemented"}
}

func TestErrorEventUsesAttemptStartAccountIDAcrossHotReload(t *testing.T) {
	prevEnabled := redisqueue.Enabled()
	redisqueue.SetEnabled(true)
	t.Cleanup(func() {
		redisqueue.SetEnabled(prevEnabled)
	})

	cases := []struct {
		name           string
		initialAccount string
		reloaded       string
		wantAccount    string
		wantPresent    bool
	}{
		{
			name:           "A_to_B",
			initialAccount: "acct-a",
			reloaded:       "acct-b",
			wantAccount:    "acct-a",
			wantPresent:    true,
		},
		{
			name:           "A_to_empty",
			initialAccount: "acct-a",
			reloaded:       "",
			wantAccount:    "acct-a",
			wantPresent:    true,
		},
		{
			name:           "empty_to_B",
			initialAccount: "",
			reloaded:       "acct-b",
			wantAccount:    "",
			wantPresent:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errCh, unsubscribe := redisqueue.SubscribeErrors()
			defer unsubscribe()

			exec := &blockingFailureExecutor{
				provider: "claude",
				started:  make(chan struct{}),
				release:  make(chan struct{}),
			}
			manager := NewManager(nil, nil, nil)
			manager.RegisterExecutor(exec)

			const model = "claude-hotreload-account-id-test"
			authID := "claude:apikey:hotreload-" + tc.name
			registry.GetGlobalRegistry().RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(authID)
			})
			initialAttrs := map[string]string{
				AttributeAPIKey: "sk-ant-hotreload",
				AttributeSource: "config:claude[" + tc.name + "]",
			}
			if tc.initialAccount != "" {
				initialAttrs[AttributeConfiguredAccountID] = tc.initialAccount
			}
			initialAuth := &Auth{
				ID:         authID,
				Provider:   "claude",
				Status:     StatusActive,
				Attributes: initialAttrs,
			}
			if _, errReg := manager.Register(context.Background(), initialAuth); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			execDone := make(chan error, 1)
			go func() {
				_, errExec := manager.Execute(
					context.Background(),
					[]string{"claude"},
					cliproxyexecutor.Request{Model: model},
					cliproxyexecutor.Options{},
				)
				execDone <- errExec
			}()

			select {
			case <-exec.started:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for attempt to start")
			}

			reloadedAttrs := map[string]string{
				AttributeAPIKey: "sk-ant-hotreload",
				AttributeSource: "config:claude[" + tc.name + "]",
			}
			if tc.reloaded != "" {
				reloadedAttrs[AttributeConfiguredAccountID] = tc.reloaded
			}
			reloadedAuth := initialAuth.Clone()
			reloadedAuth.Attributes = reloadedAttrs
			if _, errUpdate := manager.Update(context.Background(), reloadedAuth); errUpdate != nil {
				close(exec.release)
				t.Fatalf("Update() error = %v", errUpdate)
			}

			close(exec.release)
			select {
			case errExec := <-execDone:
				if errExec == nil {
					t.Fatal("Execute() succeeded unexpectedly, want error")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Execute() to finish")
			}

			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case payload := <-errCh:
					var decoded map[string]any
					if errUnmarshal := json.Unmarshal(payload, &decoded); errUnmarshal != nil {
						t.Fatalf("json.Unmarshal(errorEvent) error = %v", errUnmarshal)
					}
					if id, _ := decoded["auth_id"].(string); id != authID {
						continue
					}
					got, present := decoded["account_id"]
					if present != tc.wantPresent {
						t.Fatalf("error event account_id present = %v (val=%#v), want present=%v", present, got, tc.wantPresent)
					}
					if tc.wantPresent {
						if gotStr, _ := got.(string); gotStr != tc.wantAccount {
							t.Fatalf("error event account_id = %q, want %q", gotStr, tc.wantAccount)
						}
					}
					return
				case <-deadline.C:
					t.Fatalf("timed out waiting for Redis error event for auth_id=%s", authID)
				}
			}
		})
	}
}

func TestSchedulerSafeAttributesExcludesConfiguredAccountID(t *testing.T) {
	attrs := map[string]string{
		AttributeAPIKey:              "sk-ant-secret",
		AttributeConfiguredAccountID: "acct-private-sched",
		"base_url":                   "https://api.anthropic.com",
		"region":                     "us-east-1",
	}

	safe := SchedulerSafeAttributes(attrs)
	if _, leaked := safe[AttributeConfiguredAccountID]; leaked {
		t.Fatalf("SchedulerSafeAttributes() leaked %s: %#v", AttributeConfiguredAccountID, safe)
	}
	if _, leaked := safe[AttributeAPIKey]; leaked {
		t.Fatalf("SchedulerSafeAttributes() leaked %s: %#v", AttributeAPIKey, safe)
	}
	if safe["base_url"] != "https://api.anthropic.com" || safe["region"] != "us-east-1" {
		t.Fatalf("SchedulerSafeAttributes() dropped non-sensitive attributes: %#v", safe)
	}

	candidates := schedulerAuthCandidates([]*Auth{
		{
			ID:         "claude:apikey:sched-1",
			Provider:   "claude",
			Status:     StatusActive,
			Attributes: attrs,
		},
	}, false)
	if len(candidates) != 1 {
		t.Fatalf("schedulerAuthCandidates() len = %d, want 1", len(candidates))
	}
	if _, leaked := candidates[0].Attributes[AttributeConfiguredAccountID]; leaked {
		t.Fatalf("schedulerAuthCandidates() leaked %s: %#v", AttributeConfiguredAccountID, candidates[0].Attributes)
	}
	if candidates[0].Attributes["base_url"] != "https://api.anthropic.com" {
		t.Fatalf("schedulerAuthCandidates() lost base_url: %#v", candidates[0].Attributes)
	}
}

type captureAccountIDUsagePlugin struct {
	authID string
	ch     chan coreusage.Record
}

func (c *captureAccountIDUsagePlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	if c.ch == nil || record.AuthID != c.authID {
		return
	}
	select {
	case c.ch <- record:
	default:
	}
}

func TestPublishHomeCredentialFailurePropagatesConfiguredAccountID(t *testing.T) {
	const pluginName = "test-issue-9212-home-failure-account-id"
	const authID = "claude:apikey:home123"
	plugin := &captureAccountIDUsagePlugin{authID: authID, ch: make(chan coreusage.Record, 4)}
	coreusage.DefaultManager().RegisterNamed(pluginName, plugin)
	t.Cleanup(func() {
		coreusage.DefaultManager().RegisterNamed(pluginName, &captureAccountIDUsagePlugin{})
	})

	auth := &Auth{
		ID:       authID,
		Provider: "claude",
		Attributes: map[string]string{
			AttributeAPIKey:              "sk-ant-home-secret",
			AttributeSource:              "config:claude[home123]",
			AttributeConfiguredAccountID: "acct-home-1",
		},
	}
	publishHomeCredentialFailure(context.Background(), auth, "claude", "claude-sonnet-4", "hash-1", coreusage.Failure{
		StatusCode: http.StatusUnauthorized,
		Body:       "unauthorized",
	})
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	var got coreusage.Record
	select {
	case got = <-plugin.ch:
	case <-timer.C:
		t.Fatal("timed out waiting for usage record from publishHomeCredentialFailure")
	}
	if got.AccountID != "acct-home-1" {
		t.Fatalf("home failure usage record AccountID = %q, want %q", got.AccountID, "acct-home-1")
	}
}
