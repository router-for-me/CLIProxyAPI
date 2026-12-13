package auth

import (
	"testing"
	"time"
)

func TestModelAvailabilitySummary(t *testing.T) {
	now := time.Unix(200, 0)
	disabled := &ModelState{Status: StatusDisabled}
	early := &ModelState{Unavailable: true, NextRetryAfter: now.Add(time.Minute), Quota: QuotaState{Exceeded: true, NextRecoverAt: now.Add(time.Hour), BackoffLevel: 1}}
	late := &ModelState{Unavailable: true, NextRetryAfter: now.Add(2 * time.Minute), Quota: QuotaState{Exceeded: true, NextRecoverAt: now.Add(time.Minute), BackoffLevel: 3}}
	var all ModelAvailabilitySummary
	all.Observe(nil, now)
	if all.HasState {
		t.Fatal("nil model counted")
	}
	for _, m := range []*ModelState{late, disabled, early} {
		all.Observe(m, now)
	}
	if !all.HasState || !all.Unavailable || all.NextRetryAfter != early.NextRetryAfter || !all.Quota.Exceeded || all.Quota.NextRecoverAt != late.Quota.NextRecoverAt || all.Quota.BackoffLevel != 3 {
		t.Fatalf("unexpected aggregate %+v", all)
	}
	for _, first := range []bool{false, true} {
		expired := &ModelState{Unavailable: true, NextRetryAfter: now}
		var some ModelAvailabilitySummary
		if first {
			some.Observe(expired, now)
		}
		some.Observe(early, now)
		if !first {
			some.Observe(expired, now)
		}
		some.Observe(disabled, now)
		if some.Unavailable || !some.NextRetryAfter.IsZero() || !some.Quota.Exceeded || expired.Unavailable || !expired.NextRetryAfter.IsZero() {
			t.Fatalf("expired state first=%t: %+v", first, some)
		}
	}
}

func TestSchedulingMetadataKeepsOnlyPolicyFields(t *testing.T) {
	a := &Auth{Provider: "codex", Metadata: map[string]any{
		"access_token": "fixture", "refresh_token": "fixture", "id_token": "fixture", "headers": map[string]any{"Authorization": "fixture"},
		"websockets": true, "weight": int64(4), "request-retry": 2,
		"request-scoped-errors": []any{map[string]any{"status": 409}},
	}}
	view := a.SchedulingMetadata()
	for key := range view {
		switch key {
		case AttributeAuthKind, "websockets", "request_retry", "request_scoped_errors", AttributeWeight:
		default:
			t.Fatalf("unexpected scheduler field %q", key)
		}
	}
	if view["websockets"] != true || view["request_retry"] != 2 || view[AttributeWeight] != int64(4) {
		t.Fatal("missing policy field")
	}
	rules, ok := view["request_scoped_errors"].([]any)
	if !ok || len(rules) != 1 {
		t.Fatal("missing request scoped errors")
	}
	rules[0].(map[string]any)["status"] = 400
	if a.Metadata["request-scoped-errors"].([]any)[0].(map[string]any)["status"] != 409 {
		t.Fatal("index shares mutable state with stored credential")
	}
}
