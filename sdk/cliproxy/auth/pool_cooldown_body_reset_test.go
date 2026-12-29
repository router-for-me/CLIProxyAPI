package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const issue9365CodexModel = "gpt-5.4-codex-issue-9365"

func newIssue9365CodexAuth(id string) *Auth {
	return &Auth{
		ID:         id,
		Provider:   "codex",
		Status:     StatusActive,
		Attributes: map[string]string{"api_key": "key-" + id},
	}
}

func newIssue9365UsageLimit429(resetAt time.Time, resetsIn time.Duration) error {
	hint := resetsIn
	body := fmt.Sprintf(
		`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":%d}}`,
		resetAt.Unix(),
		int64(resetsIn/time.Second),
	)
	return customStatusError{
		code:       http.StatusTooManyRequests,
		msg:        body,
		retryAfter: &hint,
	}
}

func newIssue9365CodexManager(t *testing.T, exec ProviderExecutor, auths ...*Auth) *Manager {
	t.Helper()
	withQuotaCooldownEnabled(t)
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetRetryConfig(2, 30*time.Second, 0)
	manager.RegisterExecutor(exec)
	reg := registry.GetGlobalRegistry()
	for _, a := range auths {
		authID := a.ID
		reg.RegisterClient(authID, a.Provider, []*registry.ModelInfo{{ID: issue9365CodexModel}})
		t.Cleanup(func() {
			reg.UnregisterClient(authID)
		})
		if _, errRegister := manager.Register(context.Background(), a); errRegister != nil {
			t.Fatalf("register auth %s: %v", authID, errRegister)
		}
	}
	return manager
}

func assertCodexEarliestPoolReset(t *testing.T, err error, wantDeadline time.Time, wantResetsIn time.Duration) {
	t.Helper()
	if err == nil {
		t.Fatal("expected terminal 429 error, got nil")
	}
	if got := statusCodeFromError(err); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", got)
	}
	raw := err.Error()
	if !ojson.Valid(raw) {
		t.Fatalf("error body is not valid JSON: %q", raw)
	}
	if gotType := ojson.Get(raw, "error.type").String(); gotType != "usage_limit_reached" {
		t.Fatalf("error.type = %q, want usage_limit_reached; body=%s", gotType, raw)
	}
	if gotPlan := ojson.Get(raw, "error.plan_type").String(); gotPlan != "plus" {
		t.Fatalf("error.plan_type = %q, want plus; body=%s", gotPlan, raw)
	}
	if gotMsg := ojson.Get(raw, "error.message").String(); gotMsg != "The usage limit has been reached" {
		t.Fatalf("error.message = %q, want preserved upstream message; body=%s", gotMsg, raw)
	}

	gotResetsAt := ojson.Get(raw, "error.resets_at").Int()
	wantUnix := wantDeadline.Unix()
	if gotResetsAt < wantUnix-10 || gotResetsAt > wantUnix+10 {
		t.Fatalf("error.resets_at = %d, want near earliest pool reset %d (+/-10s); body=%s", gotResetsAt, wantUnix, raw)
	}

	gotResetsIn := ojson.Get(raw, "error.resets_in_seconds").Int()
	wantSec := int64(wantResetsIn / time.Second)
	if gotResetsIn < wantSec-10 || gotResetsIn > wantSec+10 {
		t.Fatalf("error.resets_in_seconds = %d, want near earliest pool reset %d (+/-10s); body=%s", gotResetsIn, wantSec, raw)
	}

	retryAfterRaw := SafeResponseHeaders(err).Get("Retry-After")
	retryAfterSec, errParse := strconv.ParseInt(retryAfterRaw, 10, 64)
	if errParse != nil || retryAfterSec <= 0 {
		t.Fatalf("SafeResponseHeaders Retry-After = %q, want positive integer seconds", retryAfterRaw)
	}
	if diff := gotResetsIn - retryAfterSec; diff < -1 || diff > 1 {
		t.Fatalf("error.resets_in_seconds (%d) drifted from Retry-After (%d); body=%s", gotResetsIn, retryAfterSec, raw)
	}
}

func TestExecuteCodexLastActiveCredential429RewritesPoolEarliestReset(t *testing.T) {
	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute

	t.Run("existing_cooldown_execute", func(t *testing.T) {
		first := newIssue9365CodexAuth("9365-exec-a")
		second := newIssue9365CodexAuth("9365-exec-b")
		longDeadline := time.Now().Add(longReset)

		exec := &customStreamMockExecutor{
			identifier: "codex",
			mockCustomErrorExecutor: mockCustomErrorExecutor{
				identifier: "codex",
				executeFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					return cliproxyexecutor.Response{}, newIssue9365UsageLimit429(longDeadline, longReset)
				},
			},
		}
		manager := newIssue9365CodexManager(t, exec, first, second)
		shortDeadline := time.Now().Add(shortReset)
		manager.MarkResult(context.Background(), Result{
			AuthID:          first.ID,
			Provider:        "codex",
			Model:           issue9365CodexModel,
			Success:         false,
			RetryAfter:      &shortReset,
			CredentialScope: true,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "first account already cooling"},
		})

		_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{})
		assertCodexEarliestPoolReset(t, errExec, shortDeadline, shortReset)

		// Verify the last active credential kept its own 4h45m cooldown internally.
		storedSecond, okSecond := manager.GetByID(second.ID)
		if !okSecond || storedSecond == nil {
			t.Fatalf("expected credential %s to remain registered", second.ID)
		}
		secondRemaining := time.Until(storedSecond.Quota.NextRecoverAt)
		if secondRemaining < longReset-time.Minute {
			t.Fatalf("second credential cooldown = %v, want ~%v preserved", secondRemaining, longReset)
		}
	})

	t.Run("existing_cooldown_execute_count", func(t *testing.T) {
		first := newIssue9365CodexAuth("9365-count-a")
		second := newIssue9365CodexAuth("9365-count-b")
		longDeadline := time.Now().Add(longReset)

		exec := &customStreamMockExecutor{
			identifier: "codex",
			mockCustomErrorExecutor: mockCustomErrorExecutor{
				identifier: "codex",
				countFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					return cliproxyexecutor.Response{}, newIssue9365UsageLimit429(longDeadline, longReset)
				},
			},
		}
		manager := newIssue9365CodexManager(t, exec, first, second)
		shortDeadline := time.Now().Add(shortReset)
		manager.MarkResult(context.Background(), Result{
			AuthID:          first.ID,
			Provider:        "codex",
			Model:           issue9365CodexModel,
			Success:         false,
			RetryAfter:      &shortReset,
			CredentialScope: true,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "first account already cooling"},
		})

		_, errCount := manager.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{})
		assertCodexEarliestPoolReset(t, errCount, shortDeadline, shortReset)
	})

	t.Run("existing_cooldown_execute_stream_direct", func(t *testing.T) {
		first := newIssue9365CodexAuth("9365-stream-direct-a")
		second := newIssue9365CodexAuth("9365-stream-direct-b")
		longDeadline := time.Now().Add(longReset)

		exec := &customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				return nil, newIssue9365UsageLimit429(longDeadline, longReset)
			},
		}
		manager := newIssue9365CodexManager(t, exec, first, second)
		shortDeadline := time.Now().Add(shortReset)
		manager.MarkResult(context.Background(), Result{
			AuthID:          first.ID,
			Provider:        "codex",
			Model:           issue9365CodexModel,
			Success:         false,
			RetryAfter:      &shortReset,
			CredentialScope: true,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "first account already cooling"},
		})

		_, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{Stream: true})
		assertCodexEarliestPoolReset(t, errStream, shortDeadline, shortReset)
	})

	t.Run("existing_cooldown_execute_stream_bootstrap", func(t *testing.T) {
		first := newIssue9365CodexAuth("9365-stream-boot-a")
		second := newIssue9365CodexAuth("9365-stream-boot-b")
		longDeadline := time.Now().Add(longReset)

		exec := &customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				chunks := make(chan cliproxyexecutor.StreamChunk, 1)
				chunks <- cliproxyexecutor.StreamChunk{Err: newIssue9365UsageLimit429(longDeadline, longReset)}
				close(chunks)
				return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
			},
		}
		manager := newIssue9365CodexManager(t, exec, first, second)
		shortDeadline := time.Now().Add(shortReset)
		manager.MarkResult(context.Background(), Result{
			AuthID:          first.ID,
			Provider:        "codex",
			Model:           issue9365CodexModel,
			Success:         false,
			RetryAfter:      &shortReset,
			CredentialScope: true,
			Error:           &Error{HTTPStatus: http.StatusTooManyRequests, Message: "first account already cooling"},
		})

		streamRes, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("expected bootstrap error chunk, got direct error: %v", errStream)
		}
		chunk, ok := <-streamRes.Chunks
		if !ok {
			t.Fatal("expected bootstrap error chunk")
		}
		assertCodexEarliestPoolReset(t, chunk.Err, shortDeadline, shortReset)
	})

	t.Run("same_round_exhaustion_execute", func(t *testing.T) {
		first := newIssue9365CodexAuth("9365-round-a")
		second := newIssue9365CodexAuth("9365-round-b")
		shortDeadline := time.Now().Add(shortReset)
		longDeadline := time.Now().Add(longReset)

		exec := &customStreamMockExecutor{
			identifier: "codex",
			mockCustomErrorExecutor: mockCustomErrorExecutor{
				identifier: "codex",
				executeFn: func(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					cliproxyexecutor.MarkUpstreamAttempt(ctx)
					if auth.ID == first.ID {
						return cliproxyexecutor.Response{}, newIssue9365UsageLimit429(shortDeadline, shortReset)
					}
					return cliproxyexecutor.Response{}, newIssue9365UsageLimit429(longDeadline, longReset)
				},
			},
		}
		manager := newIssue9365CodexManager(t, exec, first, second)

		_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{})
		assertCodexEarliestPoolReset(t, errExec, shortDeadline, shortReset)
	})
}

func TestPoolCooldownTerminalErrorBodyRewriteEnvelopes(t *testing.T) {
	deadline := time.Now().Add(8 * time.Minute).Truncate(time.Second)
	wantUnix := deadline.Unix()

	t.Run("error_envelope_with_both_fields", func(t *testing.T) {
		raw := `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":1999999999,"resets_in_seconds":17100}}`
		wrapped := &poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: raw},
			deadline: deadline,
		}
		got := wrapped.Error()
		if gotAt := ojson.Get(got, "error.resets_at").Int(); gotAt != wantUnix {
			t.Fatalf("error.resets_at = %d, want %d; body=%s", gotAt, wantUnix, got)
		}
		gotIn := ojson.Get(got, "error.resets_in_seconds").Int()
		if gotIn < 475 || gotIn > 480 {
			t.Fatalf("error.resets_in_seconds = %d, want ~480; body=%s", gotIn, got)
		}
		if gotPlan := ojson.Get(got, "error.plan_type").String(); gotPlan != "plus" {
			t.Fatalf("error.plan_type = %q, want plus", gotPlan)
		}
	})

	t.Run("does_not_add_missing_fields", func(t *testing.T) {
		onlyAt := `{"error":{"type":"usage_limit_reached","resets_at":1999999999}}`
		gotAtOnly := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: onlyAt},
			deadline: deadline,
		}).Error()
		if ojson.Get(gotAtOnly, "error.resets_at").Int() != wantUnix {
			t.Fatalf("error.resets_at = %d, want %d; body=%s", ojson.Get(gotAtOnly, "error.resets_at").Int(), wantUnix, gotAtOnly)
		}
		if ojson.Get(gotAtOnly, "error.resets_in_seconds").Exists() {
			t.Fatalf("unexpectedly added error.resets_in_seconds: %s", gotAtOnly)
		}

		onlyIn := `{"error":{"type":"usage_limit_reached","resets_in_seconds":17100}}`
		gotInOnly := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: onlyIn},
			deadline: deadline,
		}).Error()
		if ojson.Get(gotInOnly, "error.resets_at").Exists() {
			t.Fatalf("unexpectedly added error.resets_at: %s", gotInOnly)
		}
		if gotIn := ojson.Get(gotInOnly, "error.resets_in_seconds").Int(); gotIn < 475 || gotIn > 480 {
			t.Fatalf("error.resets_in_seconds = %d, want ~480; body=%s", gotIn, gotInOnly)
		}
	})

	t.Run("websocket_body_error_and_error_envelopes", func(t *testing.T) {
		raw := `{"type":"error","status":429,"body":{"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}},"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}}`
		got := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: raw},
			deadline: deadline,
		}).Error()
		if ojson.Get(got, "error.resets_at").Int() != wantUnix {
			t.Fatalf("error.resets_at = %d, want %d; body=%s", ojson.Get(got, "error.resets_at").Int(), wantUnix, got)
		}
		if ojson.Get(got, "body.error.resets_at").Int() != wantUnix {
			t.Fatalf("body.error.resets_at = %d, want %d; body=%s", ojson.Get(got, "body.error.resets_at").Int(), wantUnix, got)
		}
		if gotIn := ojson.Get(got, "body.error.resets_in_seconds").Int(); gotIn < 475 || gotIn > 480 {
			t.Fatalf("body.error.resets_in_seconds = %d, want ~480; body=%s", gotIn, got)
		}
	})

	t.Run("response_error_envelope", func(t *testing.T) {
		raw := `{"type":"response.failed","response":{"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}}}`
		got := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: raw},
			deadline: deadline,
		}).Error()
		if ojson.Get(got, "response.error.resets_at").Int() != wantUnix {
			t.Fatalf("response.error.resets_at = %d, want %d; body=%s", ojson.Get(got, "response.error.resets_at").Int(), wantUnix, got)
		}
	})

	t.Run("flat_root_error_type_usage_limit", func(t *testing.T) {
		raw := `{"type":"error","status":429,"error_type":"usage_limit_reached","message":"limit reached","resets_at":1999999999,"resets_in_seconds":17100}`
		got := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: raw},
			deadline: deadline,
		}).Error()
		if ojson.Get(got, "resets_at").Int() != wantUnix {
			t.Fatalf("resets_at = %d, want %d; body=%s", ojson.Get(got, "resets_at").Int(), wantUnix, got)
		}
		if gotIn := ojson.Get(got, "resets_in_seconds").Int(); gotIn < 475 || gotIn > 480 {
			t.Fatalf("resets_in_seconds = %d, want ~480; body=%s", gotIn, got)
		}
	})

	t.Run("top_level_codex_usage_limit", func(t *testing.T) {
		raw := `{"type":"usage_limit_reached","message":"limit reached","resets_at":1999999999,"resets_in_seconds":17100}`
		got := (&poolCooldownTerminalError{
			cause:    customStatusError{code: http.StatusTooManyRequests, msg: raw},
			deadline: deadline,
		}).Error()
		if ojson.Get(got, "resets_at").Int() != wantUnix {
			t.Fatalf("resets_at = %d, want %d; body=%s", ojson.Get(got, "resets_at").Int(), wantUnix, got)
		}
		if gotIn := ojson.Get(got, "resets_in_seconds").Int(); gotIn < 475 || gotIn > 480 {
			t.Fatalf("resets_in_seconds = %d, want ~480; body=%s", gotIn, got)
		}
	})

	t.Run("unchanged_cases", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			deadline time.Time
		}{
			{
				name:     "without_reset_fields",
				raw:      `{"error":{"type":"rate_limit_error","message":"Please try again later."}}`,
				deadline: deadline,
			},
			{
				name:     "plain_text",
				raw:      "rate limited",
				deadline: deadline,
			},
			{
				name:     "unrelated_top_level_reset",
				raw:      `{"resets_at":1999999999,"error":{"message":"other error"}}`,
				deadline: deadline,
			},
			{
				name:     "non_numeric_reset_fields",
				raw:      `{"error":{"type":"usage_limit_reached","resets_at":"2026-12-27T05:00:00Z","resets_in_seconds":null}}`,
				deadline: deadline,
			},
			{
				name:     "zero_deadline",
				raw:      `{"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}}`,
				deadline: time.Time{},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := (&poolCooldownTerminalError{
					cause:    customStatusError{code: http.StatusTooManyRequests, msg: tc.raw},
					deadline: tc.deadline,
				}).Error()
				if got != tc.raw {
					t.Fatalf("Error() = %q, want unchanged %q", got, tc.raw)
				}
			})
		}
	})
}

func TestExecuteCodexOrdinary429WithAvailableSiblingLeavesResetUnchanged(t *testing.T) {
	first := newIssue9365CodexAuth("9365-avail-a")
	second := newIssue9365CodexAuth("9365-avail-b")
	longReset := 4*time.Hour + 45*time.Minute
	longDeadline := time.Now().Add(longReset).Truncate(time.Second)

	exec := &customStreamMockExecutor{
		identifier: "codex",
		mockCustomErrorExecutor: mockCustomErrorExecutor{
			identifier: "codex",
			executeFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				return cliproxyexecutor.Response{}, newIssue9365UsageLimit429(longDeadline, longReset)
			},
		},
	}
	manager := newIssue9365CodexManager(t, exec, first, second)
	manager.SetRetryConfig(0, 0, 1)

	_, errExec := manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: issue9365CodexModel}, cliproxyexecutor.Options{})
	if errExec == nil {
		t.Fatal("expected 429 error")
	}
	var marker interface{ IsModelCooldown() bool }
	if errors.As(errExec, &marker) && marker != nil && marker.IsModelCooldown() {
		t.Fatalf("ordinary 429 must not wrap as pool cooldown when a sibling credential is unblocked: %T", errExec)
	}
	if got := ojson.Get(errExec.Error(), "error.resets_at").Int(); got != longDeadline.Unix() {
		t.Fatalf("error.resets_at = %d, want original %d", got, longDeadline.Unix())
	}
	if got := ojson.Get(errExec.Error(), "error.resets_in_seconds").Int(); got != int64(longReset/time.Second) {
		t.Fatalf("error.resets_in_seconds = %d, want original %d", got, int64(longReset/time.Second))
	}
}

func TestRewritePoolCooldownResetBodyRounding(t *testing.T) {
	baseNow := time.Unix(1798370000, 0).UTC()
	raw := `{"error":{"type":"usage_limit_reached","resets_at":1999999999,"resets_in_seconds":17100}}`

	cases := []struct {
		name      string
		now       time.Time
		deadline  time.Time
		wantAt    int64
		wantInSec int64
		unchanged bool
	}{
		{
			name:      "exact_integer_seconds",
			now:       baseNow,
			deadline:  baseNow.Add(300 * time.Second),
			wantAt:    baseNow.Unix() + 300,
			wantInSec: 300,
		},
		{
			name:      "fractional_deadline_rounds_up",
			now:       baseNow,
			deadline:  baseNow.Add(300*time.Second + 400*time.Millisecond),
			wantAt:    baseNow.Unix() + 301,
			wantInSec: 301,
		},
		{
			name:      "sub_second_remaining_rounds_up_to_one",
			now:       baseNow,
			deadline:  baseNow.Add(150 * time.Millisecond),
			wantAt:    baseNow.Unix() + 1,
			wantInSec: 1,
		},
		{
			name:      "fractional_now_with_integer_deadline",
			now:       baseNow.Add(600 * time.Millisecond),
			deadline:  baseNow.Add(300 * time.Second),
			wantAt:    baseNow.Unix() + 300,
			wantInSec: 300,
		},
		{
			name:      "equal_deadline_keeps_pool_timestamp_and_zeros_remaining",
			now:       baseNow,
			deadline:  baseNow,
			wantAt:    baseNow.Unix(),
			wantInSec: 0,
		},
		{
			name:      "past_deadline_keeps_pool_timestamp_and_zeros_remaining",
			now:       baseNow,
			deadline:  baseNow.Add(-2 * time.Second),
			wantAt:    baseNow.Unix() - 2,
			wantInSec: 0,
		},
		{
			name:      "zero_deadline_unchanged",
			now:       baseNow,
			deadline:  time.Time{},
			unchanged: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := rewritePoolCooldownResetBody(raw, tc.deadline, tc.now)
			if tc.unchanged {
				if got != raw {
					t.Fatalf("got = %q, want unchanged %q", got, raw)
				}
				return
			}
			if gotAt := ojson.Get(got, "error.resets_at").Int(); gotAt != tc.wantAt {
				t.Fatalf("error.resets_at = %d, want %d; body=%s", gotAt, tc.wantAt, got)
			}
			if gotIn := ojson.Get(got, "error.resets_in_seconds").Int(); gotIn != tc.wantInSec {
				t.Fatalf("error.resets_in_seconds = %d, want %d; body=%s", gotIn, tc.wantInSec, got)
			}
		})
	}
}

func TestHomeModelCooldownRoundExhaustedRewritesBodyResetFields(t *testing.T) {
	shortReset := 8 * time.Minute
	longReset := 4*time.Hour + 45*time.Minute
	longDeadline := time.Now().Add(longReset).Truncate(time.Second)

	tests := []struct {
		name    string
		execute func(*Manager, *int) error
	}{
		{
			name: "nonstream",
			execute: func(manager *Manager, retryLimit *int) error {
				_, errExecute := manager.executeHomeOnce(
					context.Background(),
					[]string{"home-retry-contract"},
					cliproxyexecutor.Request{Model: "gpt"},
					cliproxyexecutor.Options{},
					false,
					2,
					retryLimit,
				)
				return errExecute
			},
		},
		{
			name: "stream",
			execute: func(manager *Manager, retryLimit *int) error {
				_, errExecute := manager.executeStreamMixedOnce(
					context.Background(),
					[]string{"home-retry-contract"},
					cliproxyexecutor.Request{Model: "gpt"},
					cliproxyexecutor.Options{Stream: true},
					2,
					retryLimit,
					0,
					0,
				)
				return errExecute
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shortDeadline := time.Now().Add(shortReset).Truncate(time.Second)
			dispatcher := &retryContractHomeDispatcher{
				authIDs:          []string{"home-retry-a"},
				exhaustedPayload: []byte(fmt.Sprintf(`{"error":{"type":"model_cooldown","message":"remaining Home credentials are cooling down","retryable":true,"retry_after_ms":%d}}`, shortReset.Milliseconds())),
			}
			executor := &retryContractHomeExecutor{
				failAll: true,
				failure: newIssue9365UsageLimit429(longDeadline, longReset),
			}
			manager := NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			manager.SetRetryConfig(1, time.Second, 2)
			manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
			manager.RegisterExecutor(executor)

			retryLimit := -1
			errExecute := tc.execute(manager, &retryLimit)
			if !isHomeRetryRoundExhausted(errExecute) {
				t.Fatalf("execution error = %v, want exhausted Home retry round", errExecute)
			}
			assertCodexEarliestPoolReset(t, errExecute, shortDeadline, shortReset)
		})
	}

	t.Run("expired_deadline_clears_retry_after_header_and_zeros_body_seconds", func(t *testing.T) {
		pastDeadline := time.Now().Add(-2 * time.Second).Truncate(time.Second)
		errExpired := &homeRetryRoundExhaustedError{
			cause:            newIssue9365UsageLimit429(longDeadline, longReset),
			retryAfter:       5 * time.Second,
			hasRetryAfter:    true,
			modelCooldown:    true,
			cooldownDeadline: pastDeadline,
		}
		if gotHeader := SafeResponseHeaders(errExpired).Get("Retry-After"); gotHeader != "" {
			t.Fatalf("SafeResponseHeaders(expired Home model_cooldown) Retry-After = %q, want empty", gotHeader)
		}
		body := errExpired.Error()
		if gotAt := ojson.Get(body, "error.resets_at").Int(); gotAt != poolCooldownDeadlineUnixSeconds(pastDeadline) {
			t.Fatalf("error.resets_at = %d, want %d; body=%s", gotAt, poolCooldownDeadlineUnixSeconds(pastDeadline), body)
		}
		if gotIn := ojson.Get(body, "error.resets_in_seconds").Int(); gotIn != 0 {
			t.Fatalf("error.resets_in_seconds = %d, want 0; body=%s", gotIn, body)
		}
	})
}

func TestReconcilePoolCooldownTerminalErrorHandlesUnrecordedFailedAuth(t *testing.T) {
	now := time.Now()
	shortReset := 8 * time.Minute
	shortDeadline := now.Add(shortReset).Truncate(time.Second)
	longReset := 4*time.Hour + 45*time.Minute
	longDeadline := now.Add(longReset).Truncate(time.Second)

	t.Run("unrecorded_failed_auth_uses_shorter_sibling_cooldown", func(t *testing.T) {
		coolingAuth := newIssue9365CodexAuth("9365-race-cooling")
		coolingAuth.ModelStates = map[string]*ModelState{
			issue9365CodexModel: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: shortDeadline,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: shortDeadline,
				},
			},
		}
		// Failed auth is still marked available in manager state to simulate an
		// upstream disconnect callback racing ahead of recordExecutionResult.
		failedAuth := newIssue9365CodexAuth("9365-race-failed")

		exec := &customStreamMockExecutor{identifier: "codex"}
		manager := newIssue9365CodexManager(t, exec, coolingAuth, failedAuth)

		rawErr := newIssue9365UsageLimit429(longDeadline, longReset)
		reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
			context.Background(),
			[]string{"codex"},
			issue9365CodexModel,
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: failedAuth.ID}},
			failedAuth.ID,
			rawErr,
			now,
		)
		assertCodexEarliestPoolReset(t, reconciled, shortDeadline, shortReset)
	})

	t.Run("unrecorded_failed_auth_preserves_own_shorter_reset", func(t *testing.T) {
		veryLongDeadline := now.Add(10 * time.Hour).Truncate(time.Second)
		coolingAuth := newIssue9365CodexAuth("9365-race-long-sibling")
		coolingAuth.ModelStates = map[string]*ModelState{
			issue9365CodexModel: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: veryLongDeadline,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: veryLongDeadline,
				},
			},
		}
		failedAuth := newIssue9365CodexAuth("9365-race-short-failed")

		exec := &customStreamMockExecutor{identifier: "codex"}
		manager := newIssue9365CodexManager(t, exec, coolingAuth, failedAuth)

		rawErr := newIssue9365UsageLimit429(shortDeadline, shortReset)
		reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
			context.Background(),
			[]string{"codex"},
			issue9365CodexModel,
			cliproxyexecutor.Options{},
			failedAuth.ID,
			rawErr,
			now,
		)
		assertCodexEarliestPoolReset(t, reconciled, shortDeadline, shortReset)
	})

	t.Run("unblocked_sibling_leaves_429_unwrapped", func(t *testing.T) {
		healthySibling := newIssue9365CodexAuth("9365-race-healthy")
		failedAuth := newIssue9365CodexAuth("9365-race-failed-with-healthy")

		exec := &customStreamMockExecutor{identifier: "codex"}
		manager := newIssue9365CodexManager(t, exec, healthySibling, failedAuth)

		rawErr := newIssue9365UsageLimit429(longDeadline, longReset)
		reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
			context.Background(),
			[]string{"codex"},
			issue9365CodexModel,
			cliproxyexecutor.Options{},
			failedAuth.ID,
			rawErr,
			now,
		)
		if got := ojson.Get(reconciled.Error(), "error.resets_at").Int(); got != longDeadline.Unix() {
			t.Fatalf("error.resets_at = %d, want original %d", got, longDeadline.Unix())
		}
	})
}

func TestReconcilePoolCooldownTerminalErrorRespectsSessionAffinityRebindNever(t *testing.T) {
	now := time.Now()
	shortReset := 8 * time.Minute
	shortDeadline := now.Add(shortReset).Truncate(time.Second)
	longReset := 4*time.Hour + 45*time.Minute
	longDeadline := now.Add(longReset).Truncate(time.Second)

	siblingAuth := newIssue9365CodexAuth("9365-never-sibling")
	siblingAuth.ModelStates = map[string]*ModelState{
		issue9365CodexModel: {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: shortDeadline,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "quota",
				NextRecoverAt: shortDeadline,
			},
		},
	}
	boundAuth := newIssue9365CodexAuth("9365-never-bound")

	affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{},
		TTL:      time.Hour,
		RebindOn: SessionAffinityRebindOnNever,
	})
	defer affinity.Stop()

	exec := &customStreamMockExecutor{identifier: "codex"}
	manager := NewManager(nil, affinity, nil)
	manager.RegisterExecutor(exec)
	for _, cred := range []*Auth{siblingAuth, boundAuth} {
		if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
			t.Fatalf("register %s: %v", cred.ID, errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(cred.ID, "codex", []*registry.ModelInfo{{ID: issue9365CodexModel}})
		credID := cred.ID
		t.Cleanup(func() {
			registry.GetGlobalRegistry().UnregisterClient(credID)
		})
	}

	sessionOpts := cliproxyexecutor.Options{
		Headers: http.Header{"Session_id": []string{"sess-issue-9365-never"}},
	}
	picked, errPick := affinity.Pick(context.Background(), "codex", issue9365CodexModel, sessionOpts, []*Auth{boundAuth})
	if errPick != nil || picked == nil || picked.ID != boundAuth.ID {
		t.Fatalf("initial Pick = (%v, %v), want %q", picked, errPick, boundAuth.ID)
	}

	// Now boundAuth also exhausts with a 4h45m cooldown while siblingAuth recovers in 8m.
	boundAuth.ModelStates = map[string]*ModelState{
		issue9365CodexModel: {
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: longDeadline,
			Quota: QuotaState{
				Exceeded:      true,
				Reason:        "quota",
				NextRecoverAt: longDeadline,
			},
		},
	}
	if _, errUpdate := manager.Update(context.Background(), boundAuth); errUpdate != nil {
		t.Fatalf("update boundAuth: %v", errUpdate)
	}

	boundErr := &poolCooldownTerminalError{
		cause:    newIssue9365UsageLimit429(longDeadline, longReset),
		deadline: longDeadline,
	}
	sessionOpts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: boundAuth.ID}
	reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
		context.Background(),
		[]string{"codex"},
		issue9365CodexModel,
		sessionOpts,
		boundAuth.ID,
		boundErr,
		now,
	)
	if gotAt := ojson.Get(reconciled.Error(), "error.resets_at").Int(); gotAt != longDeadline.Unix() {
		t.Fatalf("rebind-on:never error.resets_at = %d, want bound credential's %d (must not shorten to unreachable sibling)", gotAt, longDeadline.Unix())
	}
	if gotHeader := SafeResponseHeaders(reconciled).Get("Retry-After"); gotHeader == "" {
		t.Fatalf("rebind-on:never SafeResponseHeaders Retry-After = empty, want ~%d", int64(longReset/time.Second))
	} else if sec, errParse := strconv.ParseInt(gotHeader, 10, 64); errParse != nil || sec < int64(longReset/time.Second)-10 {
		t.Fatalf("rebind-on:never Retry-After = %q, want near %d", gotHeader, int64(longReset/time.Second))
	}
}

func TestReconcilePoolCooldownTerminalErrorSkipsRequestScoped429(t *testing.T) {
	now := time.Now()
	shortReset := 8 * time.Minute
	shortDeadline := now.Add(shortReset).Truncate(time.Second)
	longReset := 4*time.Hour + 45*time.Minute
	longDeadline := now.Add(longReset).Truncate(time.Second)

	newCoolingSibling := func(id string) *Auth {
		a := newIssue9365CodexAuth(id)
		a.ModelStates = map[string]*ModelState{
			issue9365CodexModel: {
				Status:         StatusActive,
				Unavailable:    true,
				NextRetryAfter: shortDeadline,
				Quota: QuotaState{
					Exceeded:      true,
					Reason:        "quota",
					NextRecoverAt: shortDeadline,
				},
			},
		}
		return a
	}

	for _, action := range []string{RequestScopedActionStop, RequestScopedActionContinue} {
		t.Run("direct_reconcile_skips_"+action, func(t *testing.T) {
			coolingAuth := newCoolingSibling("9365-reqscoped-cooling-" + action)
			activeAuth := newIssue9365CodexAuth("9365-reqscoped-active-" + action)
			activeAuth.Metadata = map[string]any{
				"request_scoped_errors": []internalconfig.RequestScopedErrorRule{
					{
						Status: http.StatusTooManyRequests,
						Match:  []string{"usage_limit_reached"},
						Action: action,
					},
				},
			}

			exec := &customStreamMockExecutor{identifier: "codex"}
			manager := newIssue9365CodexManager(t, exec, coolingAuth, activeAuth)

			rawErr := newIssue9365UsageLimit429(longDeadline, longReset)
			reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
				context.Background(),
				[]string{"codex"},
				issue9365CodexModel,
				cliproxyexecutor.Options{},
				activeAuth.ID,
				rawErr,
				now,
			)
			var marker interface{ IsModelCooldown() bool }
			if errors.As(reconciled, &marker) && marker != nil && marker.IsModelCooldown() {
				t.Fatalf("request-scoped %s 429 must not be wrapped as pool cooldown: %T", action, reconciled)
			}
			if got := SafeResponseHeaders(reconciled).Get("Retry-After"); got != "" {
				t.Fatalf("request-scoped %s 429 SafeResponseHeaders Retry-After = %q, want empty", action, got)
			}
			if gotAt := ojson.Get(reconciled.Error(), "error.resets_at").Int(); gotAt != longDeadline.Unix() {
				t.Fatalf("error.resets_at = %d, want original %d", gotAt, longDeadline.Unix())
			}
		})
	}

	t.Run("mid_stream_stop_rule_skips_pool_cooldown_and_keeps_auth_available", func(t *testing.T) {
		coolingAuth := newCoolingSibling("9365-reqscoped-stream-cooling")
		activeAuth := newIssue9365CodexAuth("9365-reqscoped-stream-active")
		activeAuth.Metadata = map[string]any{
			"request_scoped_errors": []internalconfig.RequestScopedErrorRule{
				{
					Status: http.StatusTooManyRequests,
					Match:  []string{"usage_limit_reached"},
					Action: RequestScopedActionStop,
				},
			},
		}

		exec := &customStreamMockExecutor{
			identifier: "codex",
			streamFn: func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				ch := make(chan cliproxyexecutor.StreamChunk, 2)
				ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"resp-reqscoped"}}`)}
				ch <- cliproxyexecutor.StreamChunk{Err: newIssue9365UsageLimit429(longDeadline, longReset)}
				close(ch)
				return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
			},
		}
		manager := newIssue9365CodexManager(t, exec, coolingAuth, activeAuth)

		streamRes, errStream := manager.ExecuteStream(
			context.Background(),
			[]string{"codex"},
			cliproxyexecutor.Request{Model: issue9365CodexModel},
			cliproxyexecutor.Options{Stream: true},
		)
		if errStream != nil || streamRes == nil {
			t.Fatalf("ExecuteStream bootstrap failed: res=%v err=%v", streamRes, errStream)
		}

		var midErr error
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				midErr = chunk.Err
			}
		}
		if midErr == nil {
			t.Fatal("expected mid-stream 429 error chunk")
		}
		var marker interface{ IsModelCooldown() bool }
		if errors.As(midErr, &marker) && marker != nil && marker.IsModelCooldown() {
			t.Fatalf("mid-stream request-scoped stop 429 must not report IsModelCooldown(): %T (%v)", midErr, midErr)
		}
		if got := SafeResponseHeaders(midErr).Get("Retry-After"); got != "" {
			t.Fatalf("mid-stream request-scoped stop 429 Retry-After = %q, want empty", got)
		}
		if gotAt := ojson.Get(midErr.Error(), "error.resets_at").Int(); gotAt != longDeadline.Unix() {
			t.Fatalf("mid-stream request-scoped stop error.resets_at = %d, want original %d", gotAt, longDeadline.Unix())
		}
		updatedActive, okAuth := manager.GetByID(activeAuth.ID)
		if !okAuth || updatedActive == nil {
			t.Fatalf("active auth %q not found", activeAuth.ID)
		}
		if state := updatedActive.ModelStates[issue9365CodexModel]; state != nil && state.Unavailable {
			t.Fatalf("request-scoped stop 429 must not cool active auth: %+v", state)
		}
	})

	t.Run("stop_and_cooldown_still_reconciles_pool_cooldown", func(t *testing.T) {
		coolingAuth := newCoolingSibling("9365-reqscoped-stopcool-sibling")
		activeAuth := newIssue9365CodexAuth("9365-reqscoped-stopcool-active")
		activeAuth.Metadata = map[string]any{
			"request_scoped_errors": []internalconfig.RequestScopedErrorRule{
				{
					Status: http.StatusTooManyRequests,
					Match:  []string{"usage_limit_reached"},
					Action: RequestScopedActionStopAndCooldown,
				},
			},
		}

		exec := &customStreamMockExecutor{identifier: "codex"}
		manager := newIssue9365CodexManager(t, exec, coolingAuth, activeAuth)

		rawErr := newIssue9365UsageLimit429(longDeadline, longReset)
		reconciled := manager.reconcilePoolCooldownTerminalErrorAt(
			context.Background(),
			[]string{"codex"},
			issue9365CodexModel,
			cliproxyexecutor.Options{},
			activeAuth.ID,
			rawErr,
			now,
		)
		assertCodexEarliestPoolReset(t, reconciled, shortDeadline, shortReset)
	})
}
