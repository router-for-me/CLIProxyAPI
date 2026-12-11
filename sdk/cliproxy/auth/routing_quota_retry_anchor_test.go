package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRoutingQuotaHistoryAcrossWindowReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		m := NewManager(nil, &EarliestResetSelector{}, nil)
		a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := internallogging.WithResponseHeadersHolder(context.Background())
		internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second)), now)
		time.Sleep(20 * time.Second)
		internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Primary-Window-Minutes": {"300"}})
		time.Sleep(20 * time.Second)
		internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(now.Add(time.Hour).Unix())}})
		retry := time.Second
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 429, Message: "terminal error"}, RetryAfter: &retry})
		current, _ := m.GetByID(a.ID)
		if routingQuotaExhausted(current, time.Now(), "model") {
			t.Fatal("next-period metadata revived pre-reset exhaustion")
		}
	})
}

type quotaOwnerRetryExecutor struct {
	schedulerTestExecutor
	attempt   func(context.Context, *Auth) error
	bootstrap bool
}

func (e *quotaOwnerRetryExecutor) Execute(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	err := e.attempt(ctx, a)
	return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed","output":[]}`)}, err
}
func (e *quotaOwnerRetryExecutor) CountTokens(ctx context.Context, a *Auth, r cliproxyexecutor.Request, o cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, a, r, o)
}
func (e *quotaOwnerRetryExecutor) ExecuteStream(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	err := e.attempt(ctx, a)
	if err != nil && !e.bootstrap {
		return nil, err
	}
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	if err != nil {
		chunks <- cliproxyexecutor.StreamChunk{Err: err}
	} else {
		chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n")}
	}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func TestRoutingQuotaRefreshedRetryCapturesReplacementOwner(t *testing.T) {
	for _, mode := range []string{"execute", "count", "stream", "bootstrap"} {
		for _, exhausted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/exhausted=%v", mode, exhausted), func(t *testing.T) {
				m := NewManager(nil, &EarliestResetSelector{}, nil)
				a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "old-token", "refresh_token": "grant", "account_id": "old-owner"}})
				if err != nil {
					t.Fatal(err)
				}
				registry.GetGlobalRegistry().RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "model"}})
				defer registry.GetGlobalRegistry().UnregisterClient(a.ID)
				calls := 0
				e := &quotaOwnerRetryExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}, bootstrap: mode == "bootstrap"}
				e.attempt = func(ctx context.Context, current *Auth) error {
					calls++
					if calls == 1 {
						next := current.Clone()
						next.Metadata["account_id"] = "replacement-owner"
						next.Metadata["access_token"] = "new-token"
						if _, err := m.Update(context.Background(), next); err != nil {
							t.Fatal(err)
						}
						return &Error{HTTPStatus: 401, Message: "expired token"}
					}
					if current.Metadata["account_id"] != "replacement-owner" {
						t.Fatal("retry did not use replacement")
					}
					used := 20
					if exhausted {
						used = 100
					}
					internallogging.SetResponseHeaders(ctx, poolTestHeaders("X-Codex-", used, time.Now().Add(time.Hour)))
					if exhausted {
						return &Error{HTTPStatus: 429, Message: "quota exhausted"}
					}
					return nil
				}
				m.RegisterExecutor(e)
				req := cliproxyexecutor.Request{Model: "model"}
				switch mode {
				case "execute":
					_, _ = m.Execute(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
				case "count":
					_, _ = m.ExecuteCount(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
				default:
					stream, _ := m.ExecuteStream(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
					if stream != nil {
						for range stream.Chunks {
						}
					}
				}
				if calls != 2 {
					t.Fatalf("attempts=%d", calls)
				}
				current, _ := m.GetByID(a.ID)
				if exhausted && current.Failed != 1 || !exhausted && current.Success != 1 {
					t.Fatalf("replacement result counters success=%d failed=%d", current.Success, current.Failed)
				}
				if mode == "count" {
					// Count-tokens results deliberately skip quota observation, but their
					// replacement-owner result and cooldown must still be recorded.
					if exhausted {
						if blocked, _, _ := isAuthBlockedForModel(current, "model", time.Now()); !blocked {
							t.Fatal("count retry lost cooldown")
						}
					}
					return
				}
				snapshot := routingSnapshotForAuth(current, time.Now(), "model")
				if snapshot == nil || len(snapshot.Windows) == 0 {
					t.Fatal("replacement owner's retry result was discarded")
				}
				if got := routingQuotaExhausted(current, time.Now(), "model"); got != exhausted {
					t.Fatalf("exhausted=%v want=%v", got, exhausted)
				}
			})
		}
	}
}
