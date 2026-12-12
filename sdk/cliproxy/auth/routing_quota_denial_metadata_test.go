package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

func TestRoutingQuotaDenialBasisAcceptsResetSupplement(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	m.applyRoutingQuota(a, http.Header{"X-Codex-Allowed": {"false"}, "X-Codex-Primary-Used-Percent": {"100"}}, now.Add(-time.Second))
	m.applyRoutingQuota(a, http.Header{"X-Codex-Primary-Reset-At": {fmt.Sprint(reset.Unix())}}, now)
	current, _ := m.GetByID(a.ID)
	if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
	if routingQuotaExhausted(current, reset, "model") {
		t.Fatal("denial basis ignored reset supplement")
	}
}

func TestRoutingQuotaResetOnlySiblingPreventsDenialRecovery(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(time.Hour)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	m.applyRoutingQuota(a, http.Header{"X-Codex-Allowed": {"false"}, "X-Codex-Secondary-Reset-At": {fmt.Sprint(reset.Unix())}}, now.Add(-time.Second))
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, now.Add(30*time.Second)), now)
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Success: true})
	current, _ := m.GetByID(a.ID)
	if !routingQuotaExhausted(current, now, "model") {
		t.Fatal("healthy primary retired unknown secondary denial")
	}
	if got := routingQuotaRetryAt(context.Background(), current, now, "model"); !got.Equal(now.Add(-time.Second).Add(routingQuotaMaxAge)) {
		t.Fatalf("retry=%v", got)
	}
}

func TestRoutingQuotaWebsocketHistoryPreservesDenialBasis(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	reset := now.Add(30 * time.Second)
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(context.Background(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeadersAt(ctx, poolTestHeaders("X-Codex-", 20, reset), now.Add(-2*time.Second))
	internallogging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Allowed": {"false"}})
	internallogging.MergeResponseHeaders(ctx, poolTestHeaders("X-Codex-", 30, now.Add(time.Hour)))
	retry := time.Second
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "model", Error: &Error{HTTPStatus: 429, Message: "terminal error"}, RetryAfter: &retry})
	current, _ := m.GetByID(a.ID)
	if got := routingQuotaRetryAt(context.Background(), current, now.Add(2*time.Second), "model"); !got.Equal(reset) {
		t.Fatalf("retry=%v want=%v", got, reset)
	}
	if routingQuotaExhausted(current, reset, "model") {
		t.Fatal("pre-denial original window was lost")
	}
}
