package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type homeResultCapture func(coreusage.Record)

func (capture homeResultCapture) HandleUsage(_ context.Context, record coreusage.Record) {
	capture(record)
}

func TestHomeStateOnlyFailurePublishesCredentialClassification(t *testing.T) {
	auth := &Auth{ID: t.Name(), Index: "late-result", Provider: "antigravity", Metadata: map[string]any{"access_token": "test-token"}}
	resultErr := &Error{Code: "tos_violation", HTTPStatus: http.StatusForbidden, Message: "account suspended"}
	enableHomeFeedbackQueue(t)
	subscriber, unsubscribe := redisqueue.SubscribeUsage()
	defer unsubscribe()
	<-subscriber // initial support_refresh handshake
	barrier := t.Name() + "-barrier"
	delivered := make(chan bool, 2)
	coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(record coreusage.Record) {
		if record.Provider == barrier || record.AuthID == auth.ID {
			delivered <- record.Provider == barrier
		}
	}))
	t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(coreusage.Record) {})) })

	manager := NewManager(nil, nil, nil)
	manager.reportHomeResult(t.Context(), Result{
		AuthID: auth.ID, Provider: auth.Provider, Model: "model-a",
		Error: resultErr, CredentialScope: true, stateOnly: true,
	}, auth)
	coreusage.PublishRecord(t.Context(), coreusage.Record{Provider: barrier})
	select {
	case isBarrier := <-delivered:
		if !isBarrier {
			t.Fatal("late feedback reached a usage plugin")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("usage worker did not process the following record")
	}
	select {
	case <-subscriber:
		t.Fatal("late feedback went to a usage subscriber")
	default:
	}
	record := readHomeFeedback(t)
	fail := record.Fail
	if fail.StatusCode != http.StatusForbidden || fail.Body != resultErr.Message || fail.Code != resultErr.Code || !fail.CredentialScope || !fail.StateOnly {
		t.Fatalf("incorrect state-only credential report: %+v", fail)
	}
}

func enableHomeFeedbackQueue(t *testing.T) {
	t.Helper()
	enabled, stats := redisqueue.Enabled(), redisqueue.UsageStatisticsEnabled()
	redisqueue.SetEnabled(true)
	redisqueue.SetUsageStatisticsEnabled(false)
	t.Cleanup(func() {
		redisqueue.SetEnabled(enabled)
		redisqueue.SetUsageStatisticsEnabled(stats)
	})
}

type queuedHomeFeedback struct {
	AuthID       string            `json:"auth_id"`
	ExecutorType string            `json:"executor_type"`
	Generate     *bool             `json:"generate"`
	Failed       bool              `json:"failed"`
	Fail         coreusage.Failure `json:"fail"`
}

func readHomeFeedback(t *testing.T) queuedHomeFeedback {
	t.Helper()
	items := redisqueue.PopOldest(2)
	if len(items) != 1 {
		t.Fatalf("queued %d feedback records, want one", len(items))
	}
	var record queuedHomeFeedback
	if err := json.Unmarshal(items[0], &record); err != nil {
		t.Fatal(err)
	}
	return record
}

type classifiedPreparationTestError struct {
	credentialScopedStatusError
	classification string
}

func (e classifiedPreparationTestError) ErrorCode() string { return e.classification }

func TestHomePreparationReportsClassifiedNonQuotaFailures(t *testing.T) {
	a := &Auth{ID: t.Name(), Index: "home", Provider: "antigravity", Metadata: map[string]any{"access_token": "test-token"}}
	ctx := context.WithValue(t.Context(), homeAuthPreparationModelKey{}, "model")
	reports := make(chan coreusage.Failure, 2)
	coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(record coreusage.Record) {
		if record.AuthID == a.ID {
			reports <- record.Fail
		}
	}))
	t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(coreusage.Record) {})) })
	for _, want := range []coreusage.Failure{
		{StatusCode: http.StatusForbidden, Code: "tos_violation", CredentialScope: true},
		{StatusCode: http.StatusServiceUnavailable, CredentialScope: true},
	} {
		want.Body = "upstream refusal"
		err := classifiedPreparationTestError{credentialScopedStatusError{code: want.StatusCode, msg: want.Body}, want.Code}
		ReportHomeAuthPreparationError(ctx, a, err, nil)
		select {
		case got := <-reports:
			if got != want {
				t.Fatalf("prepared failure = %+v, want %+v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing preparation report")
		}
	}
}

func TestHomeAuthPreparationReportsCoalescedFailureOnce(t *testing.T) {
	ctx := t.Context()
	manager := NewManager(nil, nil, nil)
	snapshot := &Auth{ID: t.Name(), Index: "home-credential", Provider: "antigravity", Metadata: map[string]any{"access_token": "test-token"}}
	const model = "gemini-2.5-pro"
	const body = `{"error":{"message":"rate limited"}}`
	prepareErr := errors.New("project discovery failed")
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	executor := &issue7727Executor{
		provider: snapshot.Provider,
		prepareFn: func(ctx context.Context, auth *Auth) (*Auth, error) {
			close(started)
			<-release
			ReportHomeAuthPreparationError(ctx, auth, credentialScopedStatusError{code: http.StatusTooManyRequests, msg: body}, nil)
			return nil, prepareErr
		},
	}
	selection := &HomeDispatchSelection{Auth: snapshot, Executor: executor, Provider: snapshot.Provider}
	barrier := t.Name()
	var records []coreusage.Record
	arrived := make(chan struct{})
	coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(record coreusage.Record) {
		if record.Provider == barrier {
			close(arrived)
		} else if record.AuthID == snapshot.ID {
			records = append(records, record)
		}
	}))
	t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), homeResultCapture(func(coreusage.Record) {})) })

	errs := make(chan error, 2)
	go func() {
		_, errPrepare := manager.prepareHomeRequestAuth(ctx, selection, model+"(high)")
		errs <- errPrepare
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("preparation did not start")
	}
	go func() {
		_, errPrepare := manager.prepareHomeRequestAuth(ctx, selection, model+"(high)")
		errs <- errPrepare
	}()
	waitForHomePrepareFlightWaiters(t, manager, homeAuthPrepareKey(ctx, snapshot), 2)
	unblock()
	for range 2 {
		if errPrepare := <-errs; !errors.Is(errPrepare, prepareErr) {
			t.Fatalf("preparation error = %v, want %v", errPrepare, prepareErr)
		}
	}
	if calls := executor.prepareCalls.Load(); calls != 1 {
		t.Fatalf("preparation calls = %d, want 1", calls)
	}

	ReportHomeAuthPreparationFailure(ctx, snapshot, http.StatusTooManyRequests, []byte(body))
	coreusage.PublishRecord(ctx, coreusage.Record{Provider: barrier})
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("usage queue did not reach the barrier")
	}
	if len(records) != 1 {
		t.Fatalf("usage records = %d, want 1 from the shared Home preparation and none outside it", len(records))
	}
	if record := records[0]; !record.Failed || record.Model != model || record.Fail.StatusCode != http.StatusTooManyRequests || record.Fail.Body != body || !record.Fail.CredentialScope {
		t.Errorf("incorrect Home preparation failure record: %+v", record)
	}
}
