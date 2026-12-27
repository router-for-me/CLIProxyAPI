package auth

import (
	"testing"
	"time"
)

type pluginRenewalForID string

func (id pluginRenewalForID) CanRefreshAuth(a *Auth) bool { return a.ID == string(id) }

func TestPluginRenewalOnlyExemptsMatchedCredentialsFromNativeGrant(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	caps := RefreshCapabilities{PluginRenewal: pluginRenewalForID("owned")}
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			for _, background := range []bool{true, false} {
				a := &Auth{ID: "owned", Provider: provider, Metadata: map[string]any{
					"access_token": "access", "session_cookie": "grant", "refresh_interval_seconds": 60,
				}}
				check := func() CredentialRefreshCheck {
					return (RefreshPolicy{}).CredentialCheck(a, now, time.Minute, background, caps)
				}
				if got := check(); !got.Next.Equal(now) || got.EvaluateRuntime {
					t.Fatalf("plugin renewal not due: %+v", got)
				}
				a.NextRefreshAfter = now.Add(time.Minute)
				if got := check(); !got.Next.Equal(a.NextRefreshAfter) {
					t.Fatalf("plugin bypassed backoff: %+v", got)
				}
				a.ID = "unmatched"
				if got := check(); !got.Next.IsZero() {
					t.Fatalf("unmatched credential scheduled: %+v", got)
				}
			}
		})
	}
}

func TestResolveAntigravityAICodeMode(t *testing.T) {
	for _, tc := range []struct{ env, configured, want string }{
		{" yes ", "v1internal", "v1alpha"}, {"ON", "auto", "v1alpha"},
		{"no", "v1alpha", "v1internal"}, {"oFF", "auto", "v1internal"},
		{"TRUE", "auto", "v1alpha"}, {"0", "v1alpha", "v1internal"},
		{"unknown", "auto", "auto"}, {"", "unknown", "v1internal"},
	} {
		t.Run(tc.env+"_"+tc.configured, func(t *testing.T) {
			t.Setenv("USE_AICODE", tc.env)
			if got := ResolveAntigravityAICodeMode(tc.configured); got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravitySchedulingAndDispatchProjects(t *testing.T) {
	for _, tc := range []struct{ name, attr, primary, project, alias, want string }{
		{"attribute wins", "projects/admin", "stored", "catalog", "legacy", "admin"},
		{"metadata", "bad\n", "projects/stored", "catalog", "legacy", "stored"},
		{"catalog", "", "projects/projects/invalid", "catalog", "legacy", "catalog"},
		{"legacy", "", "", "bad\n", "projects/legacy", "legacy"},
		{"invalid", "\rfoo", "bad\n", "bad\n", "projects/projects/invalid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := &Auth{Provider: "antigravity", Attributes: map[string]string{"quota_project": tc.attr},
				Metadata: map[string]any{"quota_project": tc.primary, "project_id": tc.project, "quotaProject": tc.alias,
					"aicode_scope_granted": false, "user_agent": " fixture ", "authMode": "mode",
					"access_token": "access", "refresh_token": "refresh", "token": map[string]any{"accessToken": "nested"}}}
			index := &Auth{Provider: full.Provider, Metadata: full.SchedulingMetadata()}
			if index.Metadata["project_id"] != tc.project || index.Metadata["aicode_scope_granted"] != false ||
				index.Metadata["user_agent"] != "fixture" || index.Metadata["authMode"] != "mode" {
				t.Fatal("missing scheduling fields")
			}
			for _, key := range []string{"access_token", "refresh_token", "token"} {
				if _, leaked := index.Metadata[key]; leaked {
					t.Fatalf("unexpected scheduler field %q", key)
				}
			}
			wire := full.Clone()
			SanitizeAntigravityProjects(wire)
			for path, view := range map[string]*Auth{"full": full, "index": index, "wire": wire} {
				if got := ResolveAntigravityAICodeQuotaProject(view); got != tc.want {
					t.Fatalf("%s quota project = %q, want %q", path, got, tc.want)
				}
			}
			if full.Attributes["quota_project"] != tc.attr || full.Metadata["quota_project"] != tc.primary {
				t.Fatal("dispatch projection mutated original grant")
			}
		})
	}
}

func TestProjectAntigravityTokens(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{"camel case", map[string]any{"token": map[string]any{"accessToken": " first ", "refreshToken": "grant"}}, "first"},
		{"legacy", map[string]any{"Token": map[string]string{"access_token": "second", "refresh_token": "grant"}}, "second"},
		{"top level wins", map[string]any{"access_token": "third", "token": map[string]any{"access_token": "other", "refresh_token": []byte("grant")}}, "third"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &Auth{Provider: "antigravity", Metadata: tc.metadata}
			ProjectAntigravityTokens(view)
			if view.Metadata["access_token"] != tc.want || view.Metadata["refresh_token"] != "grant" {
				t.Fatal("missing or incorrectly prioritized token")
			}
			if _, changed := tc.metadata["refresh_token"]; changed {
				t.Fatal("projection mutated original metadata")
			}
		})
	}
}

func TestDevinSessionToken(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth *Auth
		want string
	}{
		{"missing", nil, ""},
		{"attribute override", &Auth{Attributes: map[string]string{"api_key": " key ", "session_token": "other"}, Metadata: map[string]any{"session_token": "ignored"}}, "key"},
		{"token alias", &Auth{Attributes: map[string]string{"token": " alias "}, Metadata: map[string]any{"session_token": "ignored"}}, "alias"},
		{"stored session", &Auth{Metadata: map[string]any{"api_key": " ", "session_token": "session", "access_token": "other"}}, "session"},
		{"legacy access", &Auth{Metadata: map[string]any{"accessToken": " legacy "}}, "legacy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if DevinSessionToken(tc.auth) != tc.want {
				t.Fatal("unexpected Devin session token precedence")
			}
		})
	}
}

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
		case AttributeAuthKind, "websockets", "request_retry", "request_scoped_errors", AttributeWeight, codexRenewalHintKey:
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
