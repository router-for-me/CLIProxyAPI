package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func makeIssue9322JWT(authTime, issuedAt, exp time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(map[string]any{
		"auth_time": authTime.Unix(),
		"iat":       issuedAt.Unix(),
		"exp":       exp.Unix(),
	})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

type cappedCodexRefreshExecutor struct {
	authTime time.Time
	exp      time.Time
	calls    atomic.Int64
}

func (e *cappedCodexRefreshExecutor) Identifier() string { return "codex" }
func (e *cappedCodexRefreshExecutor) PrepareRequest(_ *http.Request, _ *Auth) error {
	return nil
}
func (e *cappedCodexRefreshExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}
func (e *cappedCodexRefreshExecutor) Execute(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *cappedCodexRefreshExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}
func (e *cappedCodexRefreshExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *cappedCodexRefreshExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	n := e.calls.Add(1)
	now := time.Now().UTC()
	updated := a.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["access_token"] = makeIssue9322JWT(e.authTime, now, e.exp)
	updated.Metadata["refresh_token"] = fmt.Sprintf("codex-rt-rotated-%d", n)
	updated.Metadata["expired"] = e.exp.Format(time.RFC3339)
	updated.Metadata["last_refresh"] = now.Format(time.RFC3339)
	return updated, nil
}

func TestIssue9322_CappedCodexSessionBacksOffProportionally(t *testing.T) {
	lead := CodexOuterRefreshLead
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })

	authTime := time.Date(2026, 11, 25, 20, 50, 10, 0, time.UTC)
	cappedExp := authTime.Add(30 * 24 * time.Hour) // 2026-12-25 20:50:10 UTC
	loopStart := cappedExp.Add(-CodexOuterRefreshLead)

	// Before entering the 96h window, the credential was refreshed 6 days earlier.
	priorRefresh := loopStart.Add(-6 * 24 * time.Hour)
	a := &Auth{
		ID:              "codex-capped.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: priorRefresh,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  makeIssue9322JWT(authTime, priorRefresh, cappedExp),
			"refresh_token": "codex-rt-0",
			"last_refresh":  priorRefresh.Format(time.RFC3339),
			"expired":       cappedExp.Format(time.RFC3339),
		},
	}

	mgr := NewManager(nil, nil, nil)

	// Exactly at exp - 96h, proactive refresh must be due.
	if !mgr.shouldRefresh(a, loopStart) {
		t.Fatalf("shouldRefresh at exp-96h = false, want true")
	}
	if _, hasOuter, needOuter := CodexOuterNeedsRefresh(a, loopStart); !hasOuter || !needOuter {
		t.Fatalf("CodexOuterNeedsRefresh at exp-96h = (has=%v, need=%v), want (true, true)", hasOuter, needOuter)
	}

	// Simulate repeated successful refreshes that rotate the grant without extending exp
	// across the entire 96h tail until cappedExp.
	now := loopStart
	refreshes := 0
	for now.Before(cappedExp) {
		if !mgr.shouldRefresh(a, now) {
			t.Fatalf("expected refresh to be due at %s", now.Format(time.RFC3339))
		}
		refreshes++
		if refreshes > 32 {
			t.Fatalf("refresh loop spun %d times before exp (%s -> %s); want proportional backoff", refreshes, loopStart.Format(time.RFC3339), now.Format(time.RFC3339))
		}
		a.LastRefreshedAt = now
		a.NextRefreshAfter = time.Time{}
		a.Metadata["access_token"] = makeIssue9322JWT(authTime, now, cappedExp)
		a.Metadata["refresh_token"] = fmt.Sprintf("codex-rt-%d", refreshes)
		a.Metadata["last_refresh"] = now.Format(time.RFC3339)

		if mgr.shouldRefresh(a, now) {
			t.Fatalf("after capped refresh #%d at %s (remaining=%v): shouldRefresh = true, want false", refreshes, now.Format(time.RFC3339), cappedExp.Sub(now))
		}
		nextAt, scheduled := mgr.nextRefreshCheckAt(now, a, refreshCheckInterval)
		if !scheduled || !nextAt.After(now) || nextAt.After(cappedExp) {
			t.Fatalf("after capped refresh #%d at %s: nextRefreshCheckAt = (%v, %v), want in (%s, %s]", refreshes, now.Format(time.RFC3339), nextAt, scheduled, now.Format(time.RFC3339), cappedExp.Format(time.RFC3339))
		}
		if refreshes == 1 {
			wantFirstNext := loopStart.Add(48 * time.Hour)
			if !nextAt.Equal(wantFirstNext) {
				t.Fatalf("first capped refresh next check = %s, want %s (half remaining 96h)", nextAt.Format(time.RFC3339), wantFirstNext.Format(time.RFC3339))
			}
			dueOuter, hasOuter, needOuter := CodexOuterNeedsRefresh(a, now)
			if !hasOuter || needOuter || !dueOuter.Equal(wantFirstNext) {
				t.Fatalf("CodexOuterNeedsRefresh after first capped refresh = (%s, %v, %v), want (%s, true, false)", dueOuter.Format(time.RFC3339), hasOuter, needOuter, wantFirstNext.Format(time.RFC3339))
			}
		}
		now = nextAt
	}
	if !now.Equal(cappedExp) {
		t.Fatalf("final scheduled check landed at %s, want exact expiry %s", now.Format(time.RFC3339), cappedExp.Format(time.RFC3339))
	}
	if !mgr.shouldRefresh(a, cappedExp) {
		t.Fatal("shouldRefresh at exact expiry = false, want true")
	}
	if refreshes < 5 || refreshes > 25 {
		t.Fatalf("total refreshes over 96h capped window = %d, want bounded logarithmic count in [5, 25]", refreshes)
	}
}

func TestIssue9322_ManagerRefreshAuthCappedCodexDoesNotClampTo30s(t *testing.T) {
	ctx := context.Background()
	lead := CodexOuterRefreshLead
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })

	now := time.Now().UTC().Truncate(time.Second)
	authTime := now.Add(-26 * 24 * time.Hour)
	cappedExp := authTime.Add(30 * 24 * time.Hour) // ~96h remaining
	priorRefresh := now.Add(-6 * 24 * time.Hour)

	exec := &cappedCodexRefreshExecutor{authTime: authTime, exp: cappedExp}
	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	mgr.RegisterExecutor(exec)

	initial := &Auth{
		ID:              "codex-capped-manager.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: priorRefresh,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  makeIssue9322JWT(authTime, priorRefresh, cappedExp),
			"refresh_token": "codex-rt-initial",
			"last_refresh":  priorRefresh.Format(time.RFC3339),
			"expired":       cappedExp.Format(time.RFC3339),
		},
	}
	registered, errReg := mgr.Register(ctx, initial)
	if errReg != nil {
		t.Fatalf("Register error: %v", errReg)
	}

	refreshed, errRefresh := mgr.refreshAuthForRequestAtEpoch(ctx, registered.ID, "", registered.RegistrationEpoch)
	if errRefresh != nil {
		t.Fatalf("refreshAuthForRequestAtEpoch error: %v", errRefresh)
	}
	if exec.calls.Load() != 1 {
		t.Fatalf("Refresh calls = %d, want 1", exec.calls.Load())
	}
	if !refreshed.NextRefreshAfter.IsZero() {
		t.Fatalf("NextRefreshAfter = %v, want zero (not clamped to %v)", refreshed.NextRefreshAfter, refreshIneffectiveBackoff)
	}

	checkNow := refreshed.LastRefreshedAt
	if mgr.shouldRefresh(refreshed, checkNow) {
		t.Fatal("shouldRefresh immediately after capped refresh = true, want false")
	}
	nextAt, scheduled := mgr.nextRefreshCheckAt(checkNow, refreshed, refreshCheckInterval)
	if !scheduled {
		t.Fatal("nextRefreshCheckAt scheduled = false, want true")
	}
	delay := nextAt.Sub(checkNow)
	if delay < 47*time.Hour || delay > 49*time.Hour {
		t.Fatalf("nextRefreshCheckAt delay = %v, want ~48h for ~96h remaining capped token", delay)
	}

	// Simulate process restart: in-memory LastRefreshedAt and NextRefreshAfter are zero,
	// only persisted Metadata["last_refresh"] remains.
	restarted := refreshed.Clone()
	restarted.LastRefreshedAt = time.Time{}
	restarted.NextRefreshAfter = time.Time{}
	if mgr.shouldRefresh(restarted, checkNow.Add(time.Minute)) {
		t.Fatal("shouldRefresh after restart within capped backoff window = true, want false")
	}
	restartNext, restartOK := mgr.nextRefreshCheckAt(checkNow.Add(time.Minute), restarted, refreshCheckInterval)
	if !restartOK || restartNext.Sub(checkNow) < 47*time.Hour {
		t.Fatalf("after restart nextRefreshCheckAt = (%v, %v), want ~48h after last_refresh", restartNext, restartOK)
	}
}

func TestIssue9322_DualSIWCAndHomePlanRespectCappedOuterBackoff(t *testing.T) {
	lead := CodexOuterRefreshLead
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })

	authTime := time.Date(2026, 11, 25, 20, 50, 10, 0, time.UTC)
	cappedExp := authTime.Add(30 * 24 * time.Hour)
	outerRefreshedAt := cappedExp.Add(-80 * time.Hour) // 80h remaining -> outer due in 40h
	siwcDueAt := outerRefreshedAt.Add(55 * time.Minute)
	siwcExp := siwcDueAt.Add(CodexSIWCRefreshLead)

	dual := &Auth{
		ID:              "codex-dual-capped.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: outerRefreshedAt,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  makeIssue9322JWT(authTime, outerRefreshedAt, cappedExp),
			"refresh_token": "codex-outer-rt",
			"last_refresh":  outerRefreshedAt.Format(time.RFC3339),
			"expired":       cappedExp.Format(time.RFC3339),
			"use_siwc":      true,
			"siwc": map[string]any{
				"access_token":  "siwc-access",
				"refresh_token": "siwc-rt",
				"client_id":     "oaiapp_123",
				"last_refresh":  outerRefreshedAt.Format(time.RFC3339),
				"expires_at":    siwcExp.Format(time.RFC3339),
			},
		},
	}

	// Next check must be SIWC due time (55m), NOT delayed by outer's 40h backoff.
	nextAt, ok := nextRefreshCheckAt(outerRefreshedAt, dual, refreshCheckInterval)
	if !ok || !nextAt.Equal(siwcDueAt) {
		t.Fatalf("dual nextRefreshCheckAt = (%v, %v), want (%v, true)", nextAt, ok, siwcDueAt)
	}

	// When SIWC comes due 55m later, CodexGrantRefreshPlan must refresh only SIWC, not outer.
	planAtSIWC := CodexGrantRefreshPlan(dual, siwcDueAt, CodexGrantRefreshOptions{})
	if planAtSIWC.Outer || !planAtSIWC.SIWC {
		t.Fatalf("CodexGrantRefreshPlan at SIWC due = %+v, want Outer=false SIWC=true", planAtSIWC)
	}

	// Home-managed execution node without local refresh_token must also respect outer backoff.
	homeNode := dual.Clone()
	delete(homeNode.Metadata, "refresh_token")
	delete(homeNode.Metadata, "siwc")
	delete(homeNode.Metadata, "use_siwc")
	homePlan := CodexGrantRefreshPlan(homeNode, outerRefreshedAt.Add(time.Hour), CodexGrantRefreshOptions{ManagedByHome: true})
	if homePlan.Outer {
		t.Fatalf("Home-managed CodexGrantRefreshPlan during outer backoff = %+v, want Outer=false", homePlan)
	}
	homePlanDue := CodexGrantRefreshPlan(homeNode, outerRefreshedAt.Add(40*time.Hour), CodexGrantRefreshOptions{ManagedByHome: true})
	if !homePlanDue.Outer {
		t.Fatalf("Home-managed CodexGrantRefreshPlan at outer due = %+v, want Outer=true", homePlanDue)
	}
}

func TestIssue9322_GuardrailsForRejectedAndPreferredAndMissingLastRefresh(t *testing.T) {
	lead := CodexOuterRefreshLead
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })

	authTime := time.Date(2026, 11, 25, 20, 50, 10, 0, time.UTC)
	cappedExp := authTime.Add(30 * 24 * time.Hour)
	now := cappedExp.Add(-80 * time.Hour)
	token := makeIssue9322JWT(authTime, now, cappedExp)

	// 1. Rejected unexpired capped access token must still trigger immediate refresh.
	rejected := &Auth{
		ID:                  "codex-capped-rejected.json",
		Provider:            "codex",
		Status:              StatusActive,
		LastRefreshedAt:     now,
		RejectedAccessToken: token,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  token,
			"refresh_token": "codex-rt",
			"last_refresh":  now.Format(time.RFC3339),
			"expired":       cappedExp.Format(time.RFC3339),
		},
	}
	mgr := NewManager(nil, nil, nil)
	if !mgr.shouldRefresh(rejected, now) {
		t.Fatal("shouldRefresh for rejected capped access token = false, want true")
	}
	if _, _, needOuter := CodexOuterNeedsRefresh(rejected, now); !needOuter {
		t.Fatal("CodexOuterNeedsRefresh for rejected capped access token = false, want true")
	}

	// 2. Credential inside 96h window with missing last_refresh must still refresh immediately.
	missingLast := &Auth{
		ID:       "codex-capped-missing-last.json",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  token,
			"refresh_token": "codex-rt",
			"expired":       cappedExp.Format(time.RFC3339),
		},
	}
	if !mgr.shouldRefresh(missingLast, now) {
		t.Fatal("shouldRefresh with missing last_refresh = false, want true")
	}

	// 3. Preferred interval larger than remaining capped lifetime must also back off proportionally.
	preferred := 24 * time.Hour
	shortExp := now.Add(20 * time.Hour)
	nextPref, okPref := NextTokenRefresh(now, now, shortExp, preferred, nil)
	wantPref := now.Add(10 * time.Hour)
	if !okPref || !nextPref.Equal(wantPref) {
		t.Fatalf("NextTokenRefresh(preferred=24h, rem=20h) = (%v, %v), want (%v, true)", nextPref, okPref, wantPref)
	}

	// 4. Shared LastRefreshedAt from an SIWC refresh must not delay an outer partition without outer last_refresh.
	siwcSharedLast := &Auth{
		ID:              "codex-siwc-shared-last.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: now,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  token,
			"refresh_token": "codex-outer-rt",
			"expired":       cappedExp.Format(time.RFC3339),
			"use_siwc":      true,
			"siwc": map[string]any{
				"access_token":  "siwc-access",
				"refresh_token": "siwc-rt",
				"client_id":     "oaiapp_123",
				"expires_at":    now.Add(time.Hour).Format(time.RFC3339),
			},
		},
	}
	if _, _, needOuter := CodexOuterNeedsRefresh(siwcSharedLast, now); !needOuter {
		t.Fatal("CodexOuterNeedsRefresh must remain true when only shared LastRefreshedAt is set on a dual SIWC credential")
	}

	// 5. Non-SIWC Codex with a refresh_token but missing access_token must acquire immediately
	// even if last_refresh and expired fall inside the 96h lead window.
	missingAccess := &Auth{
		ID:              "codex-missing-access.json",
		Provider:        "codex",
		Status:          StatusActive,
		LastRefreshedAt: now,
		Metadata: map[string]any{
			"type":          "codex",
			"refresh_token": "codex-rt",
			"last_refresh":  now.Format(time.RFC3339),
			"expired":       cappedExp.Format(time.RFC3339),
		},
	}
	if !mgr.shouldRefresh(missingAccess, now) {
		t.Fatal("shouldRefresh for Codex missing access_token = false, want true")
	}
	missingNext, missingOK := mgr.nextRefreshCheckAt(now, missingAccess, refreshCheckInterval)
	if !missingOK || !missingNext.Equal(now) {
		t.Fatalf("nextRefreshCheckAt for Codex missing access_token = (%v, %v), want (%v, true)", missingNext, missingOK, now)
	}
	if _, _, needOuter := CodexOuterNeedsRefresh(missingAccess, now); !needOuter {
		t.Fatal("CodexOuterNeedsRefresh for Codex missing access_token = false, want true")
	}

	// 6. Near-expiry capped lifetime floors at refreshIneffectiveBackoff (or lead if smaller)
	// but is clamped to expiry so an expired token (last < expiry <= now) is never delayed.
	lead96h := CodexOuterRefreshLead
	midNearExp := now.Add(45 * time.Second)
	nextMidNear, okMidNear := NextTokenRefresh(now, now, midNearExp, 0, &lead96h)
	if !okMidNear || !nextMidNear.Equal(now.Add(refreshIneffectiveBackoff)) {
		t.Fatalf("NextTokenRefresh(rem=45s, lead=96h) = (%v, %v), want (%v, true)", nextMidNear, okMidNear, now.Add(refreshIneffectiveBackoff))
	}
	nearExp := now.Add(20 * time.Second)
	nextNear, okNear := NextTokenRefresh(now, now, nearExp, 0, &lead96h)
	if !okNear || !nextNear.Equal(nearExp) {
		t.Fatalf("NextTokenRefresh(rem=20s, lead=96h) = (%v, %v), want expiry (%v, true)", nextNear, okNear, nearExp)
	}
	// Crossing actual expiry after restart (last < expiry < now) must trigger immediately.
	afterNearExp := nearExp.Add(time.Second)
	nearRestarted := &Auth{
		ID:       "codex-near-exp-restarted.json",
		Provider: "codex",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  makeIssue9322JWT(authTime, now, nearExp),
			"refresh_token": "codex-rt",
			"last_refresh":  now.Format(time.RFC3339),
			"expired":       nearExp.Format(time.RFC3339),
		},
	}
	if !mgr.shouldRefresh(nearRestarted, afterNearExp) {
		t.Fatal("shouldRefresh after crossing expiry on restart (last < expiry < now) = false, want true")
	}
	nearRestartNext, nearRestartOK := mgr.nextRefreshCheckAt(afterNearExp, nearRestarted, refreshCheckInterval)
	if !nearRestartOK || !nearRestartNext.Equal(afterNearExp) {
		t.Fatalf("nextRefreshCheckAt after crossing expiry = (%v, %v), want (%v, true)", nearRestartNext, nearRestartOK, afterNearExp)
	}
	if _, _, needOuterAfterExp := CodexOuterNeedsRefresh(nearRestarted, afterNearExp); !needOuterAfterExp {
		t.Fatal("CodexOuterNeedsRefresh after crossing expiry (last < expiry < now) = false, want true")
	}
	shortLead := 10 * time.Second
	shortNearExp := now.Add(4 * time.Second)
	nextShortLead, okShortLead := NextTokenRefresh(now, now, shortNearExp, 0, &shortLead)
	if !okShortLead || !nextShortLead.Equal(shortNearExp) {
		t.Fatalf("NextTokenRefresh(rem=4s, lead=10s) = (%v, %v), want expiry (%v, true)", nextShortLead, okShortLead, shortNearExp)
	}
	nextExpired, okExpired := NextTokenRefresh(now, now, now.Add(-time.Minute), 0, &lead96h)
	if !okExpired || !nextExpired.Equal(now) {
		t.Fatalf("NextTokenRefresh(expired) = (%v, %v), want (%v, true)", nextExpired, okExpired, now)
	}
}
