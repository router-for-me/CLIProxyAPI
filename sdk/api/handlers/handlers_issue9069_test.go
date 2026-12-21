package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestIssue9069_Enriched503IncludesMixedBlockingReasonsAndEarliestRetryAfter(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const model = "gpt-6.2-sol-handler-9069"
	now := time.Now()
	overloadBody := `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`
	quotaBody := `{"error":{"type":"usage_limit_reached","code":"usage_limit_reached","message":"The usage limit has been reached"}}`

	makeOverloadAuth := func(id string, updatedAt, retryAt time.Time) *coreauth.Auth {
		errObj := &coreauth.Error{
			Code:       "server_is_overloaded",
			Message:    overloadBody,
			HTTPStatus: http.StatusServiceUnavailable,
			Retryable:  true,
		}
		return &coreauth.Auth{
			ID:            id,
			Provider:      "codex",
			Status:        coreauth.StatusActive,
			UpdatedAt:     updatedAt,
			LastError:     errObj.Clone(),
			StatusMessage: overloadBody,
			ModelStates: map[string]*coreauth.ModelState{
				model: {
					Status:         coreauth.StatusActive,
					Unavailable:    true,
					NextRetryAfter: retryAt,
					UpdatedAt:      updatedAt,
					LastError:      errObj.Clone(),
					StatusMessage:  overloadBody,
				},
			},
		}
	}

	quotaErrObj := &coreauth.Error{
		Code:       "usage_limit_reached",
		Message:    quotaBody,
		HTTPStatus: http.StatusTooManyRequests,
		Retryable:  true,
	}
	quotaAuth := &coreauth.Auth{
		ID:             "codex-private-acct-3",
		Provider:       "codex",
		Status:         coreauth.StatusActive,
		Unavailable:    true,
		NextRetryAfter: now.Add(time.Hour),
		UpdatedAt:      now.Add(-1 * time.Minute),
		LastError:      quotaErrObj.Clone(),
		StatusMessage:  quotaBody,
		Quota: coreauth.QuotaState{
			Exceeded:      true,
			Reason:        "credential_quota",
			NextRecoverAt: now.Add(time.Hour),
		},
		ModelStates: map[string]*coreauth.ModelState{
			model: {
				Status:         coreauth.StatusActive,
				Unavailable:    true,
				NextRetryAfter: now.Add(time.Hour),
				UpdatedAt:      now.Add(-1 * time.Minute),
				LastError:      quotaErrObj.Clone(),
				StatusMessage:  quotaBody,
				Quota: coreauth.QuotaState{
					Exceeded:      true,
					Reason:        "credential_quota",
					NextRecoverAt: now.Add(time.Hour),
				},
			},
		},
	}

	auth1 := makeOverloadAuth("codex-private-acct-1", now.Add(-3*time.Minute), now.Add(325*time.Second))
	auth2 := makeOverloadAuth("codex-private-acct-2", now.Add(-2*time.Minute), now.Add(373*time.Second))

	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&overloadStreamExecutor{})
	reg := registry.GetGlobalRegistry()
	for _, a := range []*coreauth.Auth{auth1, auth2, quotaAuth} {
		if _, errReg := manager.Register(context.Background(), a); errReg != nil {
			t.Fatalf("Register(%s): %v", a.ID, errReg)
		}
		reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
		id := a.ID
		t.Cleanup(func() {
			reg.UnregisterClient(id)
		})
	}

	_, errPick := manager.Execute(context.Background(), []string{"codex"}, coreexecutor.Request{Model: model}, coreexecutor.Options{})
	if errPick == nil {
		t.Fatal("expected Execute() error")
	}

	enriched := enrichAuthSelectionError(errPick, []string{"codex"}, model)
	var authErr *coreauth.Error
	if !errors.As(enriched, &authErr) || authErr == nil {
		t.Fatalf("expected *coreauth.Error, got %T (%v)", enriched, enriched)
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", nil)
	NewBaseAPIHandlers(nil, nil).WriteErrorResponse(ctx, executionErrorMessage(enriched))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("HTTP status = %d, want 503; body=%s", recorder.Code, recorder.Body.String())
	}

	retryAfterSec, errAtoi := strconv.Atoi(recorder.Header().Get("Retry-After"))
	if errAtoi != nil || retryAfterSec < 320 || retryAfterSec > 326 {
		t.Fatalf("Retry-After = %q, want ~325s tied to earliest retry", recorder.Header().Get("Retry-After"))
	}

	body := recorder.Body.String()
	const wantBlocked = "blocked: temporary overload (2), quota cooldown (1)"
	if count := strings.Count(body, wantBlocked); count != 1 {
		t.Fatalf("body contains %q %d times, want 1; body=%s", wantBlocked, count, body)
	}
	if !strings.Contains(body, "providers=codex, model="+model) {
		t.Fatalf("body missing provider/model context: %s", body)
	}
	if !strings.Contains(body, "last upstream error: usage_limit_reached: The usage limit has been reached") {
		t.Fatalf("body missing last upstream error: %s", body)
	}
	for _, secretID := range []string{auth1.ID, auth2.ID, quotaAuth.ID} {
		if strings.Contains(body, secretID) {
			t.Fatalf("response body leaked account identifier %q: %s", secretID, body)
		}
	}

	// Verify wrapped authUnavailableError (fmt.Errorf("%w", err)) preserves the
	// aggregate breakdown and upstream cause without duplicating auth_unavailable.
	wrappedEnriched := enrichAuthSelectionError(fmt.Errorf("selection: %w", errPick), []string{"codex"}, model)
	wrappedMsg := wrappedEnriched.Error()
	if strings.Count(wrappedMsg, wantBlocked) != 1 {
		t.Fatalf("wrapped enriched message contains %q %d times, want 1: %q", wantBlocked, strings.Count(wrappedMsg, wantBlocked), wrappedMsg)
	}
	if strings.Contains(wrappedMsg, "last upstream error: auth_unavailable") {
		t.Fatalf("wrapped enriched message duplicated auth_unavailable as upstream cause: %q", wrappedMsg)
	}
	if !strings.Contains(wrappedMsg, "last upstream error: usage_limit_reached: The usage limit has been reached") {
		t.Fatalf("wrapped enriched message lost real upstream cause: %q", wrappedMsg)
	}
}
