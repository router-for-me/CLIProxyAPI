package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestExplicitQuotaExhaustion(t *testing.T) {
	for _, tc := range []struct {
		code, body string
		want       bool
	}{
		{"usage_limit_reached", "", true},
		{"", `{"error":{"code":"insufficient_quota"}}`, true},
		{ErrorCodeCredentialQuota, `{"body":{"error":{"type":"usage_limit_reached"}}}`, true},
		{"", `{"response":{"error":{"code":"credit_balance_exhausted"}}}`, true},
		{"", `{"code":"subscription_sharing_usage_limit_exceeded"}`, true},
		{"", `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`, true},
		{"", `{"error":{"code":"rate_limit_exceeded","message":"quota exhausted"}}`, false},
		{"", `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`, false},
		{"", `{"error":{"type":"usage_limit_reached"}} trailing`, false},
		{ErrorCodeTransientRateLimit, `{"error":{"type":"usage_limit_reached"}}`, false},
		{ErrorCodeCredentialQuota, "usage_limit_reached: quota exhausted", false},
		{"model_cooldown", `{"error":{"reset_seconds":86400}}`, false},
		{"", "", false},
	} {
		if got := explicitQuotaExhaustion(&Error{HTTPStatus: 429, Code: tc.code, Message: tc.body}); got != tc.want {
			t.Errorf("code=%q body=%q: got %t, want %t", tc.code, tc.body, got, tc.want)
		}
	}
}

func TestPoolQuotaExhaustion(t *testing.T) {
	const model = "quota-model"
	now := time.Now()
	quota := &Error{HTTPStatus: 429, Message: `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`}
	transient := &Error{HTTPStatus: 429, Code: "rate_limit_error", Message: "quota temporarily unavailable"}
	for _, tc := range []struct {
		name     string
		failures []*Error
		terminal bool
	}{
		{"single", []*Error{quota}, true},
		{"all", []*Error{quota, {Code: "insufficient_quota"}}, true},
		{"quota last", []*Error{transient, quota}, false},
		{"quota first", []*Error{quota, transient}, false},
		{"missing", []*Error{nil, quota}, false},
		{"transient", []*Error{transient}, false},
		{"ordinary", []*Error{transient, transient}, false},
		{"unknown", []*Error{nil}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var auths []*Auth
			shard := &modelScheduler{entries: map[string]*scheduledAuth{}}
			scheduler := newAuthScheduler(&RoundRobinSelector{})
			var providers []string
			for i, failure := range tc.failures {
				id := []string{"codex", "openai"}[i]
				providers = append(providers, id)
				next := now.Add(15*time.Second + time.Duration(i)*48*time.Hour)
				state := &ModelState{Unavailable: true, NextRetryAfter: next, Quota: QuotaState{Exceeded: true, NextRecoverAt: next}, LastError: failure, UpdatedAt: now.Add(time.Duration(i) * time.Second)}
				// An unrelated model's error on the credential must not fill
				// in missing evidence for the requested model.
				a := &Auth{ID: id, Provider: id, LastError: quota, ModelStates: map[string]*ModelState{model: state}}
				auths = append(auths, a)
				entry := &scheduledAuth{auth: a, state: scheduledStateCooldown, nextRetryAt: next}
				shard.entries[id] = entry
				scheduler.providers[id] = &providerScheduler{modelShards: map[string]*modelScheduler{model: {entries: map[string]*scheduledAuth{id: entry}}}}
			}
			_, direct := getAvailableAuths(auths, "mixed", model, now)
			_, route := (&Manager{}).availableAuthsForRouteModel(auths, "mixed", model, now)
			for path, err := range map[string]error{
				"direct": direct, "route": route,
				"scheduler": shard.unavailableErrorLocked("mixed", model, nil),
				"mixed":     scheduler.mixedUnavailableErrorLocked(providers, model, nil),
			} {
				if err == nil || statusCodeFromError(err) != http.StatusTooManyRequests {
					t.Fatalf("%s: expected 429, got %v", path, err)
				}
				h := SafeResponseHeaders(err)
				body := ojson.Parse(err.Error()).Get("error")
				if body.Get("code").String() != "model_cooldown" || body.Get("reset_seconds").Int() != 15 || body.Get("reset_time").String() != "15s" || body.Get("model").String() != model {
					t.Fatalf("%s: lost cooldown metadata: %v", path, err)
				}
				if tc.terminal {
					if h.Get("X-Should-Retry") != "false" || h.Get("Retry-After") != "" || body.Get("type").String() != "usage_limit_reached" || body.Get("resets_at").Int() != now.Add(15*time.Second).Unix() || body.Get("retryable").Raw != "false" {
						t.Errorf("%s: expected terminal quota: %v %v", path, h, err)
					}
					if path != "direct" && !strings.Contains(body.Get("last_upstream_error").String(), "exhausted") && !strings.Contains(body.Get("last_upstream_error").String(), "insufficient_quota") {
						t.Errorf("%s: lost upstream reason: %v", path, err)
					}
				} else if h.Get("Retry-After") != "15" || h.Get("X-Should-Retry") != "" || body.Get("type").Exists() || body.Get("retryable").Exists() || body.Get("resets_at").Exists() {
					t.Errorf("%s: expected ordinary cooldown: %v %v", path, h, err)
				}
			}
			if tc.name == "quota first" {
				onlyQuota := func(e *scheduledAuth) bool { return e.auth.ID == "codex" }
				err := scheduler.mixedUnavailableErrorLocked(providers, model, onlyQuota)
				if SafeResponseHeaders(err).Get("X-Should-Retry") != "false" {
					t.Fatalf("excluded candidate changed pool classification: %v", err)
				}
			}
		})
	}
}

type failingRefreshQuotaExecutor struct{}

func (failingRefreshQuotaExecutor) Identifier() string { return "codex" }
func (failingRefreshQuotaExecutor) Execute(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("unused")
}
func (failingRefreshQuotaExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("unused")
}
func (failingRefreshQuotaExecutor) Refresh(context.Context, *Auth) (*Auth, error) {
	return nil, errors.New("dial tcp: connection refused")
}
func (failingRefreshQuotaExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("unused")
}
func (failingRefreshQuotaExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}

func TestQuotaExhaustionProvenanceSurvivesLaterFailures(t *testing.T) {
	const modelA, modelB = "quota-prov-a", "quota-prov-b"
	longWindow := 48 * time.Hour
	shortWindow := time.Hour
	quotaErr := &Error{HTTPStatus: 429, Message: `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`}
	plain429 := &Error{HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}}`}
	err503 := &Error{HTTPStatus: 503, Message: `{"error":{"type":"server_error","message":"overloaded"}}`}

	newManager := func(t *testing.T, id string) *Manager {
		t.Helper()
		m := NewManager(nil, &FillFirstSelector{}, nil)
		m.SetRetryConfig(0, 0, 0)
		m.RegisterExecutor(failingRefreshQuotaExecutor{})
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: modelA}, {ID: modelB}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := m.Register(t.Context(), &Auth{
			ID:       id,
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{"refresh_token": "rt", "access_token": "at"},
		}); err != nil {
			t.Fatal(err)
		}
		return m
	}

	assertTerminal := func(t *testing.T, m *Manager, model string, wantTerminal bool) {
		t.Helper()
		_, _, _, err := m.pickNextMixed(t.Context(), []string{"codex"}, model, cliproxyexecutor.Options{}, nil)
		if err == nil {
			t.Fatalf("model %s: expected cooldown error", model)
		}
		gotTerminal := SafeResponseHeaders(err).Get("X-Should-Retry") == "false"
		if gotTerminal != wantTerminal {
			t.Fatalf("model %s: terminal=%t, want %t (headers=%v err=%v)", model, gotTerminal, wantTerminal, SafeResponseHeaders(err), err)
		}
		if wantTerminal && SafeResponseHeaders(err).Get("Retry-After") != "" {
			t.Fatalf("model %s: unexpected Retry-After on terminal quota: %v", model, SafeResponseHeaders(err))
		}
		if !wantTerminal && SafeResponseHeaders(err).Get("Retry-After") == "" {
			t.Fatalf("model %s: missing Retry-After on non-terminal cooldown: %v", model, SafeResponseHeaders(err))
		}
	}

	t.Run("same model 503 after credential quota", func(t *testing.T) {
		m := newManager(t, "prov-same-503")
		m.MarkResult(t.Context(), Result{AuthID: "prov-same-503", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		m.MarkResult(t.Context(), Result{AuthID: "prov-same-503", Provider: "codex", Model: modelA, Error: err503})
		assertTerminal(t, m, modelA, true)
		assertTerminal(t, m, modelB, true)
	})

	t.Run("same model generic 429 after credential quota", func(t *testing.T) {
		m := newManager(t, "prov-same-429")
		m.MarkResult(t.Context(), Result{AuthID: "prov-same-429", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		m.MarkResult(t.Context(), Result{AuthID: "prov-same-429", Provider: "codex", Model: modelA, RetryAfter: &shortWindow, CredentialScope: true, Error: plain429})
		assertTerminal(t, m, modelA, true)
		assertTerminal(t, m, modelB, true)
	})

	t.Run("sibling model 503 after credential quota", func(t *testing.T) {
		m := newManager(t, "prov-sib-503")
		m.MarkResult(t.Context(), Result{AuthID: "prov-sib-503", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		m.MarkResult(t.Context(), Result{AuthID: "prov-sib-503", Provider: "codex", Model: modelB, Error: err503})
		assertTerminal(t, m, modelA, true)
		assertTerminal(t, m, modelB, true)
	})

	t.Run("failed token refresh after credential quota", func(t *testing.T) {
		m := newManager(t, "prov-refresh")
		m.MarkResult(t.Context(), Result{AuthID: "prov-refresh", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		m.refreshAuth(t.Context(), "prov-refresh")
		authEntry, ok := m.GetByID("prov-refresh")
		if !ok || authEntry.LastError == nil || explicitQuotaExhaustion(authEntry.LastError) {
			t.Fatalf("expected failed refresh to overwrite LastError, got %+v", authEntry)
		}
		assertTerminal(t, m, modelA, true)
		assertTerminal(t, m, modelB, true)
	})

	t.Run("model-scoped quota survives later 503 and persistence restore", func(t *testing.T) {
		m := newManager(t, "prov-model-persist")
		m.MarkResult(t.Context(), Result{AuthID: "prov-model-persist", Provider: "codex", Model: modelA, RetryAfter: &longWindow, Error: quotaErr})
		m.MarkResult(t.Context(), Result{AuthID: "prov-model-persist", Provider: "codex", Model: modelA, Error: err503})
		assertTerminal(t, m, modelA, true)

		authEntry, ok := m.GetByID("prov-model-persist")
		if !ok {
			t.Fatal("missing auth")
		}
		now := time.Now()
		rec, ok := modelCooldownStateRecord(authEntry, modelA, authEntry.ModelStates[modelA], now)
		if !ok {
			t.Fatal("expected persisted model cooldown record")
		}
		raw, errMarshal := json.Marshal(rec)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		var decoded CooldownStateRecord
		if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
			t.Fatal(errUnmarshal)
		}
		restored := &Auth{ID: "prov-model-persist", Provider: "codex", Status: StatusActive}
		if !restoreCredentialCooldown(restored, decoded, now, false, false, false) {
			t.Fatal("expected cooldown restore to succeed")
		}
		if !candidateQuotaExhausted(restored, modelA, restored.ModelStates[modelA].NextRetryAfter, now) {
			t.Fatalf("restored model state lost explicit quota exhaustion provenance: %+v", restored.ModelStates[modelA])
		}
	})

	t.Run("plain credential 429 not upgraded by shorter model quota", func(t *testing.T) {
		m := newManager(t, "prov-no-upgrade")
		m.MarkResult(t.Context(), Result{AuthID: "prov-no-upgrade", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: plain429})
		m.MarkResult(t.Context(), Result{AuthID: "prov-no-upgrade", Provider: "codex", Model: modelB, RetryAfter: &shortWindow, Error: quotaErr})
		assertTerminal(t, m, modelA, false)
		assertTerminal(t, m, modelB, false)
	})

	t.Run("legacy pre-upgrade cooldown restore backfills outer and independent state", func(t *testing.T) {
		now := time.Now().Truncate(time.Second)
		deadline := now.Add(48 * time.Hour)
		matchingErr := &Error{
			HTTPStatus: 429,
			Message:    `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":` + strconv.FormatInt(deadline.Unix(), 10) + `}}`,
		}
		// Legacy outer record with matching numeric resets_at backfills terminal classification.
		legacyOuter := CooldownStateRecord{
			Provider:       "codex",
			AuthID:         "legacy-outer",
			Model:          modelA,
			Status:         "cooling",
			NextRetryAfter: deadline,
			Reason:         "quota",
			Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline},
			LastError:      matchingErr.Clone(),
			UpdatedAt:      now,
		}
		restoredOuter := &Auth{ID: "legacy-outer", Provider: "codex", Status: StatusActive}
		if !restoreCredentialCooldown(restoredOuter, legacyOuter, now, false, false, false) {
			t.Fatal("expected legacy outer restore to succeed")
		}
		if !candidateQuotaExhausted(restoredOuter, modelA, deadline, now) {
			t.Fatalf("legacy outer restore lost terminal classification: %+v", restoredOuter.ModelStates[modelA])
		}

		// Legacy records with mismatched resets_in_seconds, mismatched RFC3339 resets_at,
		// or absent reset metadata are ambiguous and must stay retryable.
		for _, tc := range []struct {
			name string
			msg  string
		}{
			{"mismatched_resets_in_seconds", `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_in_seconds":3600}}`},
			{"mismatched_rfc3339_resets_at", `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":"` + now.Add(time.Hour).UTC().Format(time.RFC3339) + `"}}`},
			{"absent_reset_metadata", `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`},
		} {
			ambig := legacyOuter
			ambig.AuthID = "legacy-" + tc.name
			ambig.LastError = &Error{HTTPStatus: 429, Message: tc.msg}
			restoredAmbig := &Auth{ID: ambig.AuthID, Provider: "codex", Status: StatusActive}
			if !restoreCredentialCooldown(restoredAmbig, ambig, now, false, false, false) {
				t.Fatalf("%s: expected restore to succeed", tc.name)
			}
			if candidateQuotaExhausted(restoredAmbig, modelA, deadline, now) {
				t.Fatalf("%s: ambiguous legacy record should stay retryable: %+v", tc.name, restoredAmbig.ModelStates[modelA])
			}
		}

		// New-format record explicitly marked non-exhausted must not be upgraded even if LastError holds matchingErr.
		evaluatedFalse := legacyOuter
		evaluatedFalse.AuthID = "eval-false"
		evaluatedFalse.ExplicitExhaustionEvaluated = true
		restoredFalse := &Auth{ID: "eval-false", Provider: "codex", Status: StatusActive}
		if !restoreCredentialCooldown(restoredFalse, evaluatedFalse, now, false, false, false) {
			t.Fatal("expected evaluated-false restore to succeed")
		}
		if candidateQuotaExhausted(restoredFalse, modelA, deadline, now) {
			t.Fatalf("evaluated-false record must not be backfilled from LastError: %+v", restoredFalse.ModelStates[modelA])
		}

		// Legacy wrapped record with IndependentState carrying longer explicit model quota matching deadline.
		credDeadline := now.Add(2 * time.Hour)
		modelDeadline := now.Add(3 * time.Hour)
		indepMatchingErr := &Error{
			HTTPStatus: 429,
			Message:    `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":"` + modelDeadline.UTC().Format(time.RFC3339) + `"}}`,
		}
		legacyWrapped := CooldownStateRecord{
			Provider:                  "codex",
			AuthID:                    "legacy-indep",
			Model:                     modelA,
			Status:                    "cooling",
			NextRetryAfter:            modelDeadline,
			Reason:                    "credential_quota",
			CredentialQuotaPropagated: true,
			Quota:                     QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: credDeadline},
			LastError:                 plain429.Clone(),
			UpdatedAt:                 now,
			IndependentState: &ModelState{
				Unavailable:    true,
				Status:         StatusError,
				NextRetryAfter: modelDeadline,
				Quota:          QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: modelDeadline},
				LastError:      indepMatchingErr,
				UpdatedAt:      now,
			},
		}
		restoredWrapped := &Auth{
			ID:             "legacy-indep",
			Provider:       "codex",
			Status:         StatusActive,
			Unavailable:    true,
			NextRetryAfter: credDeadline,
			Quota:          QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: credDeadline, cooldownEvaluated: true},
		}
		if !restoreCredentialCooldown(restoredWrapped, legacyWrapped, now, false, false, false) {
			t.Fatal("expected legacy wrapped restore to succeed")
		}
		shadow := restoredWrapped.ModelStates[modelA].credentialQuotaShadow
		if shadow == nil || !shadow.Quota.ExplicitExhaustion {
			t.Fatalf("legacy IndependentState restore lost ExplicitExhaustion: %+v", shadow)
		}
		if !candidateQuotaExhausted(restoredWrapped, modelA, modelDeadline, now) {
			t.Fatalf("legacy IndependentState longer explicit quota should classify as terminal")
		}

		// Legacy restore with 1h forced ordinary 429 + 48h explicit 429 must NOT copy 48h explicit flag to 1h forced window.
		forceDeadline := now.Add(time.Hour)
		legacyForced := CooldownStateRecord{
			Provider:                "codex",
			AuthID:                  "legacy-short-force",
			Model:                   modelA,
			Status:                  "cooling",
			NextRetryAfter:          deadline,
			Reason:                  "quota",
			Quota:                   QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline},
			LastError:               matchingErr.Clone(),
			UpdatedAt:               now,
			ForceCooldownUntil:      forceDeadline,
			QuotaForceCooldownUntil: forceDeadline,
			ForceCooldownEvaluated:  true,
		}
		restoredShortForce := &Auth{ID: "legacy-short-force", Provider: "codex", Status: StatusActive}
		if !restoreCredentialCooldown(restoredShortForce, legacyForced, now, false, false, false) {
			t.Fatal("expected legacy short-force restore to succeed")
		}
		ClearDisabledCredentialCooldowns(restoredShortForce, now)
		if candidateQuotaExhausted(restoredShortForce, modelA, forceDeadline, now) {
			t.Fatalf("shorter forced window inherited longer quota's explicit flag after legacy restore + disable-cooling: %+v", restoredShortForce.ModelStates[modelA])
		}
	})

	t.Run("shared credential feedback preserves forced model quota explicit provenance", func(t *testing.T) {
		now := time.Now().Truncate(time.Second)
		forceUntil := now.Add(time.Hour)
		shared := &Auth{
			ID:       "fb-auth",
			Provider: "codex",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				modelA: {
					Status:                  StatusError,
					Unavailable:             true,
					NextRetryAfter:          forceUntil,
					UpdatedAt:               now.Add(-time.Minute),
					forceCooldownUntil:      forceUntil,
					quotaForceCooldownUntil: forceUntil,
					quotaForceExplicit:      true,
					forceCooldownSeeded:     true,
					Quota: QuotaState{
						Exceeded:           true,
						Reason:             "quota",
						NextRecoverAt:      forceUntil,
						ExplicitExhaustion: true,
						cooldownEvaluated:  true,
					},
				},
			},
		}
		local := &Auth{
			ID:       "fb-auth",
			Provider: "codex",
			Status:   StatusActive,
			ModelStates: map[string]*ModelState{
				modelA: {
					Status:         StatusError,
					Unavailable:    true,
					NextRetryAfter: now.Add(2 * time.Hour),
					UpdatedAt:      now,
					LastError:      err503.Clone(),
				},
			},
		}
		if !MergeCredentialModelFeedback(shared, local, now, false, false) {
			t.Fatal("expected MergeCredentialModelFeedback to merge newer local 503")
		}
		ClearDisabledCredentialCooldowns(shared, now)
		if !candidateQuotaExhausted(shared, modelA, forceUntil, now) {
			t.Fatalf("MergeCredentialModelFeedback lost quotaForceExplicit after disable-cooling: %+v", shared.ModelStates[modelA])
		}
	})

	t.Run("legacy restore does not promote ordinary credential cooldown via sibling model LastError", func(t *testing.T) {
		m := newManager(t, "prov-legacy-ambig")
		m.MarkResult(t.Context(), Result{AuthID: "prov-legacy-ambig", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: plain429})
		m.MarkResult(t.Context(), Result{AuthID: "prov-legacy-ambig", Provider: "codex", Model: modelB, RetryAfter: &shortWindow, Error: quotaErr})
		snap, ok := m.GetByID("prov-legacy-ambig")
		if !ok || snap == nil {
			t.Fatal("missing auth")
		}
		now := time.Now()
		authRec, okAuth := authCooldownStateRecord(snap, now)
		recA, okA := modelCooldownStateRecord(snap, modelA, snap.ModelStates[modelA], now)
		recB, okB := modelCooldownStateRecord(snap, modelB, snap.ModelStates[modelB], now)
		if !okAuth || !okA || !okB {
			t.Fatalf("expected all cooldown records: auth=%v a=%v b=%v", okAuth, okA, okB)
		}
		stripLegacy := func(rec *CooldownStateRecord) {
			rec.ExplicitExhaustionEvaluated = false
			rec.Quota.ExplicitExhaustion = false
			if rec.IndependentState != nil {
				rec.IndependentState.Quota.ExplicitExhaustion = false
			}
		}
		stripLegacy(&authRec)
		stripLegacy(&recA)
		stripLegacy(&recB)

		m2 := newManager(t, "prov-legacy-ambig-2")
		authRec.AuthID = "prov-legacy-ambig-2"
		recA.AuthID = "prov-legacy-ambig-2"
		recB.AuthID = "prov-legacy-ambig-2"
		// Restore in the same order as RestoreCooldownStates: model rows first, then auth row.
		m2.mu.Lock()
		m2.restoreCooldownRecordLocked(recA, now)
		m2.restoreCooldownRecordLocked(recB, now)
		m2.restoreCooldownRecordLocked(authRec, now)
		restoredSnap := m2.auths["prov-legacy-ambig-2"].Clone()
		m2.mu.Unlock()
		m2.scheduler.upsertAuth(restoredSnap)

		assertTerminal(t, m2, modelA, false)
		assertTerminal(t, m2, modelB, false)
	})

	t.Run("longer forced non-quota cooldown does not inherit shorter explicit quota", func(t *testing.T) {
		force503 := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 503, Message: `{"error":{"type":"server_error","message":"forced overload"}}`}
		m := newManager(t, "prov-force-503")
		m.MarkResult(t.Context(), Result{AuthID: "prov-force-503", Provider: "codex", Model: modelA, RetryAfter: &shortWindow, CredentialScope: true, Error: quotaErr})
		m.MarkResult(t.Context(), Result{AuthID: "prov-force-503", Provider: "codex", RetryAfter: &longWindow, CredentialScope: true, Error: force503})
		assertTerminal(t, m, modelA, false)
		assertTerminal(t, m, modelB, false)
	})

	t.Run("disable-cooling restores forced window exhaustion provenance in both directions", func(t *testing.T) {
		forceExplicit := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429, Message: `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`}
		forcePlain := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","message":"slow down"}}`}

		// 1h forced ordinary 429 + 48h explicit 429 -> after disable-cooling removes 48h window, surviving 1h window must be retryable.
		m1 := newManager(t, "prov-disable-plain")
		m1.MarkResult(t.Context(), Result{AuthID: "prov-disable-plain", Provider: "codex", Model: modelA, RetryAfter: &shortWindow, CredentialScope: true, Error: forcePlain})
		m1.MarkResult(t.Context(), Result{AuthID: "prov-disable-plain", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		assertTerminal(t, m1, modelA, true)
		m1.clearDisabledCooldownStates(&internalconfig.Config{DisableCooling: true})
		assertTerminal(t, m1, modelA, false)
		assertTerminal(t, m1, modelB, false)

		// 1h forced explicit 429 + 48h ordinary 429 -> after disable-cooling removes 48h window, surviving 1h window must be terminal.
		m2 := newManager(t, "prov-disable-explicit")
		m2.MarkResult(t.Context(), Result{AuthID: "prov-disable-explicit", Provider: "codex", Model: modelA, RetryAfter: &shortWindow, CredentialScope: true, Error: forceExplicit})
		m2.MarkResult(t.Context(), Result{AuthID: "prov-disable-explicit", Provider: "codex", Model: modelA, RetryAfter: &longWindow, CredentialScope: true, Error: plain429})
		assertTerminal(t, m2, modelA, false)
		m2.clearDisabledCooldownStates(&internalconfig.Config{DisableCooling: true})
		assertTerminal(t, m2, modelA, true)
		assertTerminal(t, m2, modelB, true)
	})

	t.Run("antigravity ErrorInfo exhaustion variants classify as explicit while capacity stays retryable", func(t *testing.T) {
		for _, reason := range []string{"QUOTA_EXHAUSTED", "QUOTA_ENDPOINT_EXHAUSTED", "QUOTA_PRODUCT_EXHAUSTED", "QUOTA_RECIPE_EXHAUSTED"} {
			err := &Error{
				HTTPStatus: 429,
				Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}`,
			}
			if !explicitQuotaExhaustion(err) {
				t.Fatalf("expected %s to classify as explicit quota exhaustion", reason)
			}
		}
		capErr := &Error{
			HTTPStatus: 429,
			Message:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`,
		}
		if explicitQuotaExhaustion(capErr) {
			t.Fatal("MODEL_CAPACITY_EXHAUSTED must remain retryable")
		}
	})

	t.Run("diagnostic direct-response wrapper preserves JSON ResponseBody for classification", func(t *testing.T) {
		fastErr := &stubDiagnosticDirectErr{
			status: 429,
			msg:    "claude Fast upstream request failed with status 429",
			body:   []byte(`{"type":"error","error":{"type":"quota_exhausted","message":"fast quota exhausted"}}`),
		}
		rerr := ResultErrorFromError(fastErr)
		if !explicitQuotaExhaustion(rerr) {
			t.Fatalf("expected ResultErrorFromError to preserve structured JSON ResponseBody, got %+v", rerr)
		}
	})

	t.Run("force cooldown restore pairs winning deadline with its explicit flag", func(t *testing.T) {
		forceExplicit := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429, Message: `{"error":{"type":"usage_limit_reached","message":"plan exhausted"}}`}
		forcePlain := &Error{Code: ErrorCodeForceCooldown, HTTPStatus: 429, Message: `{"error":{"type":"rate_limit_error","message":"slow down"}}`}

		// Explicit 1h force cooldown followed by plain 48h 429 -> must NOT stay terminal for 48h.
		m1 := newManager(t, "prov-force-plain")
		m1.MarkResult(t.Context(), Result{AuthID: "prov-force-plain", Provider: "codex", RetryAfter: &shortWindow, CredentialScope: true, Error: forceExplicit})
		m1.MarkResult(t.Context(), Result{AuthID: "prov-force-plain", Provider: "codex", RetryAfter: &longWindow, CredentialScope: true, Error: plain429})
		assertTerminal(t, m1, modelA, false)

		// Plain 1h force cooldown followed by explicit 48h 429 -> MUST become terminal for 48h.
		m2 := newManager(t, "prov-force-explicit")
		m2.MarkResult(t.Context(), Result{AuthID: "prov-force-explicit", Provider: "codex", RetryAfter: &shortWindow, CredentialScope: true, Error: forcePlain})
		m2.MarkResult(t.Context(), Result{AuthID: "prov-force-explicit", Provider: "codex", RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		assertTerminal(t, m2, modelA, true)
	})

	t.Run("cloudflare challenge inside longer quota window preserves terminal classification", func(t *testing.T) {
		cfErr := &Error{HTTPStatus: 403, Message: "just a moment... cloudflare challenge"}

		// Model-scoped 48h explicit quota followed by shorter Cloudflare challenge.
		mModel := newManager(t, "prov-cf-model")
		mModel.MarkResult(t.Context(), Result{AuthID: "prov-cf-model", Provider: "codex", Model: modelA, RetryAfter: &longWindow, Error: quotaErr})
		mModel.MarkResult(t.Context(), Result{AuthID: "prov-cf-model", Provider: "codex", Model: modelA, Error: cfErr})
		assertTerminal(t, mModel, modelA, true)
		entry, ok := mModel.GetByID("prov-cf-model")
		if !ok || entry.ModelStates[modelA] == nil || entry.ModelStates[modelA].NonQuota == nil || entry.ModelStates[modelA].NonQuota.Challenge.Reason != "cloudflare challenge" {
			t.Fatalf("expected NonQuota.Challenge to record cloudflare challenge beneath quota: %+v", entry.ModelStates[modelA])
		}

		// Auth-level 48h explicit quota followed by shorter Cloudflare challenge.
		mAuth := newManager(t, "prov-cf-auth")
		mAuth.MarkResult(t.Context(), Result{AuthID: "prov-cf-auth", Provider: "codex", RetryAfter: &longWindow, CredentialScope: true, Error: quotaErr})
		mAuth.MarkResult(t.Context(), Result{AuthID: "prov-cf-auth", Provider: "codex", Error: cfErr})
		assertTerminal(t, mAuth, modelA, true)
	})

	t.Run("longer explicit model quota remains terminal alongside shorter credential quota", func(t *testing.T) {
		twoHours := 2 * time.Hour
		threeHours := 3 * time.Hour

		// Order A: 3h explicit model quota then 2h explicit credential quota.
		mA := newManager(t, "prov-longer-model-first")
		mA.MarkResult(t.Context(), Result{AuthID: "prov-longer-model-first", Provider: "codex", Model: modelA, RetryAfter: &threeHours, Error: quotaErr})
		mA.MarkResult(t.Context(), Result{AuthID: "prov-longer-model-first", Provider: "codex", Model: modelB, RetryAfter: &twoHours, CredentialScope: true, Error: quotaErr})
		assertTerminal(t, mA, modelA, true)
		assertTerminal(t, mA, modelB, true)

		// Order B: 2h explicit credential quota then 3h explicit model quota.
		mB := newManager(t, "prov-longer-cred-first")
		mB.MarkResult(t.Context(), Result{AuthID: "prov-longer-cred-first", Provider: "codex", Model: modelB, RetryAfter: &twoHours, CredentialScope: true, Error: quotaErr})
		mB.MarkResult(t.Context(), Result{AuthID: "prov-longer-cred-first", Provider: "codex", Model: modelA, RetryAfter: &threeHours, Error: quotaErr})
		assertTerminal(t, mB, modelA, true)
		assertTerminal(t, mB, modelB, true)

		// Negative: 2h explicit credential quota then 3h plain rate-limit 429 on modelA -> modelA stays retryable.
		mNeg := newManager(t, "prov-longer-plain-model")
		mNeg.MarkResult(t.Context(), Result{AuthID: "prov-longer-plain-model", Provider: "codex", Model: modelB, RetryAfter: &twoHours, CredentialScope: true, Error: quotaErr})
		mNeg.MarkResult(t.Context(), Result{AuthID: "prov-longer-plain-model", Provider: "codex", Model: modelA, RetryAfter: &threeHours, Error: plain429})
		assertTerminal(t, mNeg, modelA, false)
		assertTerminal(t, mNeg, modelB, true)
	})

	t.Run("google streaming array envelope classifies as explicit quota exhaustion", func(t *testing.T) {
		googleArray := `[{"error":{"code":429,"message":"quota reached","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}]`
		if !explicitQuotaExhaustion(&Error{HTTPStatus: 429, Message: googleArray}) {
			t.Fatal("expected Google array ErrorInfo QUOTA_EXHAUSTED to classify as explicit quota exhaustion")
		}
		now := time.Now()
		deadline := now.Add(2 * time.Hour)
		normalized := quotaExhaustionResponse(googleArray, deadline, now)
		errObj := ojson.Parse(normalized).Get("error")
		if errObj.Get("type").String() != "usage_limit_reached" || errObj.Get("retryable").Raw != "false" || errObj.Get("resets_at").Int() != deadline.Unix() || errObj.Get("message").String() != "quota reached" {
			t.Fatalf("unexpected normalized Google array response: %s", normalized)
		}
	})

	t.Run("normalized terminal response takes precedence for DirectResponse and ResponseBody", func(t *testing.T) {
		now := time.Now()
		poolDeadline := now.Add(2 * time.Hour)
		rawBody := `{"error":{"type":"usage_limit_reached","message":"plan exhausted","resets_at":9999999999,"resets_in_seconds":10800}}`
		directCause := &stubDirectResponseErr{status: 429, body: []byte(rawBody), direct: true}
		wrapped := &poolCooldownTerminalError{
			quotaExhausted: true,
			response:       quotaExhaustionResponse(rawBody, poolDeadline, now),
			cause:          directCause,
			deadline:       poolDeadline,
		}
		type directProvider interface {
			DirectResponse() bool
			ResponseBody() []byte
		}
		var direct directProvider
		if !errors.As(wrapped, &direct) || !direct.DirectResponse() {
			t.Fatal("expected poolCooldownTerminalError to match DirectResponse provider")
		}
		got := ojson.Parse(string(direct.ResponseBody())).Get("error")
		if got.Get("retryable").Raw != "false" || got.Get("resets_at").Int() != poolDeadline.Unix() || got.Get("resets_in_seconds").Int() > 7205 {
			t.Fatalf("DirectResponse bypassed normalized body: %s", string(direct.ResponseBody()))
		}

		// poolCooldownTerminalError wrapping modelCooldownError over a DirectResponse cause
		// (as returned for an overlapping 503) must also serve the normalized cooldown body.
		cooldown := newPoolCooldownError(modelA, "codex", poolDeadline, now, directCause, false, nil, true)
		wrappedCooldown := &poolCooldownTerminalError{
			quotaExhausted: true,
			response:       cooldown.Error(),
			cause:          cooldown,
			deadline:       poolDeadline,
		}
		var directCooldown directProvider
		if !errors.As(wrappedCooldown, &directCooldown) {
			t.Fatal("expected wrappedCooldown to match DirectResponse provider")
		}
		cooldownBody := ojson.Parse(string(directCooldown.ResponseBody())).Get("error")
		if cooldownBody.Get("type").String() != "usage_limit_reached" || cooldownBody.Get("retryable").Raw != "false" || cooldownBody.Get("resets_at").Int() != poolDeadline.Unix() {
			t.Fatalf("unexpected wrappedCooldown ResponseBody: %s", string(directCooldown.ResponseBody()))
		}
	})

	t.Run("active auth update preserves explicit exhaustion provenance", func(t *testing.T) {
		m := newManager(t, "prov-reload")
		m.MarkResult(t.Context(), Result{
			AuthID:          "prov-reload",
			Provider:        "codex",
			Model:           modelA,
			RetryAfter:      &longWindow,
			CredentialScope: true,
			Error:           quotaErr,
		})
		reloaded := &Auth{
			ID:       "prov-reload",
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{"refresh_token": "rt", "access_token": "at-2"},
		}
		if _, err := m.Update(t.Context(), reloaded); err != nil {
			t.Fatalf("Update() error = %v", err)
		}
		got, ok := m.GetByID("prov-reload")
		if !ok || got == nil {
			t.Fatal("expected updated auth prov-reload")
		}
		if !got.Quota.Exceeded || !got.Quota.ExplicitExhaustion {
			t.Fatalf("expected active auth update to preserve ExplicitExhaustion, got %+v", got.Quota)
		}
		assertTerminal(t, m, modelA, true)
		assertTerminal(t, m, modelB, true)
	})

	t.Run("longer credential-scoped 503 overrides shorter explicit credential quota", func(t *testing.T) {
		oneHour := time.Hour
		twoHours := 2 * time.Hour
		fiveMin := 5 * time.Minute
		err503 := &Error{Code: "service_unavailable", Message: "upstream overloaded", HTTPStatus: http.StatusServiceUnavailable}

		// Auth-level (no ModelStates, as used by Muse relay): 1h explicit credential quota
		// followed by a 2h credential-scoped 503 must stay a retryable 503.
		mAuth := newManager(t, "prov-cred-503-longer")
		mAuth.MarkResult(t.Context(), Result{
			AuthID:          "prov-cred-503-longer",
			Provider:        "codex",
			RetryAfter:      &oneHour,
			CredentialScope: true,
			Error:           quotaErr,
		})
		mAuth.MarkResult(t.Context(), Result{
			AuthID:          "prov-cred-503-longer",
			Provider:        "codex",
			RetryAfter:      &twoHours,
			CredentialScope: true,
			Error:           err503,
		})
		annotated := mAuth.AnnotatePoolCooldownTerminalError(t.Context(), []string{"codex"}, modelA, cliproxyexecutor.Options{}, err503)
		if SafeResponseHeaders(annotated).Get("X-Should-Retry") == "false" || statusCodeFromError(annotated) != http.StatusServiceUnavailable {
			t.Fatalf("longer 503 converted into terminal quota: status=%d headers=%v err=%v", statusCodeFromError(annotated), SafeResponseHeaders(annotated), annotated)
		}
		assertTerminal(t, mAuth, modelA, false)

		// Shorter 5m credential-scoped 503 after 2h explicit credential quota stays terminal.
		mShort := newManager(t, "prov-cred-503-shorter")
		mShort.MarkResult(t.Context(), Result{
			AuthID:          "prov-cred-503-shorter",
			Provider:        "codex",
			RetryAfter:      &twoHours,
			CredentialScope: true,
			Error:           quotaErr,
		})
		mShort.MarkResult(t.Context(), Result{
			AuthID:          "prov-cred-503-shorter",
			Provider:        "codex",
			RetryAfter:      &fiveMin,
			CredentialScope: true,
			Error:           err503,
		})
		annotatedShort := mShort.AnnotatePoolCooldownTerminalError(t.Context(), []string{"codex"}, modelA, cliproxyexecutor.Options{}, err503)
		if SafeResponseHeaders(annotatedShort).Get("X-Should-Retry") != "false" || statusCodeFromError(annotatedShort) != http.StatusTooManyRequests {
			t.Fatalf("shorter 503 masked longer explicit quota: status=%d headers=%v err=%v", statusCodeFromError(annotatedShort), SafeResponseHeaders(annotatedShort), annotatedShort)
		}
		assertTerminal(t, mShort, modelA, true)
	})
}

type stubDirectResponseErr struct {
	status int
	body   []byte
	direct bool
}

func (e *stubDirectResponseErr) Error() string        { return string(e.body) }
func (e *stubDirectResponseErr) StatusCode() int      { return e.status }
func (e *stubDirectResponseErr) DirectResponse() bool { return e.direct }
func (e *stubDirectResponseErr) ResponseBody() []byte { return e.body }

type stubDiagnosticDirectErr struct {
	status int
	msg    string
	body   []byte
}

func (e *stubDiagnosticDirectErr) Error() string        { return e.msg }
func (e *stubDiagnosticDirectErr) StatusCode() int      { return e.status }
func (e *stubDiagnosticDirectErr) DirectResponse() bool { return true }
func (e *stubDiagnosticDirectErr) ResponseBody() []byte { return e.body }
