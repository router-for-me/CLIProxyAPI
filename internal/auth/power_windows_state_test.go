package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWindowsPowerState_DefaultAwakeAllowsRefresh(t *testing.T) {
	now := time.Date(2026, 11, 24, 5, 55, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, defaultWindowsResumeSettleDelay, true)

	if err := state.checkReadiness("Claude"); err != nil {
		t.Fatalf("checkReadiness() = %v, want nil when system is awake", err)
	}
}

func TestWindowsPowerState_NonS0DisplayOffWithoutSuspendAllowsRefresh(t *testing.T) {
	now := time.Date(2026, 11, 24, 5, 55, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, defaultWindowsResumeSettleDelay, false)

	state.handleDisplayState(windowsDisplayStateOff)
	if err := state.checkReadiness("Claude"); err != nil {
		t.Fatalf("checkReadiness() = %v, want nil when non-S0 display blanks without suspend", err)
	}

	// Turning the display back on without a prior suspend must not trigger a resume settle delay.
	state.handleDisplayState(windowsDisplayStateOn)
	if err := state.checkReadiness("Claude"); err != nil {
		t.Fatalf("checkReadiness() = %v, want nil after display-only unblank on non-S0 host", err)
	}
}

func TestWindowsPowerState_S0StartupWithDisplayAlreadyOffDefersThenSettlesOnWake(t *testing.T) {
	now := time.Date(2026, 11, 24, 5, 55, 34, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	// Proxy starts or restarts during a Modern Standby maintenance window:
	// PowerSettingRegisterNotification delivers initial Off with no historical PBT_APMSUSPEND.
	state.handleDisplayState(windowsDisplayStateOff)
	if errDark := state.checkReadiness("Claude"); !errors.Is(errDark, ErrRefreshDeferred) {
		t.Fatalf("S0 startup with display off checkReadiness() = %v, want ErrRefreshDeferred", errDark)
	}

	// Lid opens later: display turns On, starting the post-resume settle delay.
	now = now.Add(2 * time.Hour)
	state.handleDisplayState(windowsDisplayStateOn)
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("S0 wake from display-off checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(14 * time.Second)
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("S0 wake +14s checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(1 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("S0 wake +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_DefersDuringSuspendAndMaintenanceWakeThenSettles(t *testing.T) {
	now := time.Date(2026, 11, 24, 0, 59, 42, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	// Lid closed: display turns off and system enters Modern Standby / suspend.
	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)

	errSuspended := state.checkReadiness("Claude")
	if !errors.Is(errSuspended, ErrRefreshDeferred) {
		t.Fatalf("suspended checkReadiness() = %v, want ErrRefreshDeferred", errSuspended)
	}

	// Maintenance wake (Incident 1): automatic resume while display remains off.
	now = time.Date(2026, 11, 24, 5, 55, 34, 0, time.UTC)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)

	errMaint := state.checkReadiness("Claude")
	if !errors.Is(errMaint, ErrRefreshDeferred) {
		t.Fatalf("maintenance wake checkReadiness() = %v, want ErrRefreshDeferred", errMaint)
	}
	if !strings.Contains(errMaint.Error(), "Claude") {
		t.Fatalf("maintenance wake error %q missing provider label", errMaint.Error())
	}

	// Even after the settle window passes, an S0 unattended wake with display still off stays deferred.
	now = now.Add(30 * time.Second)
	if errStillDark := state.checkReadiness("Claude"); !errors.Is(errStillDark, ErrRefreshDeferred) {
		t.Fatalf("unattended wake after 30s checkReadiness() = %v, want ErrRefreshDeferred", errStillDark)
	}

	// Interactive wake (Incident 2): lid opens, display turns on and PBT_APMRESUMESUSPEND fires.
	now = time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	state.handleSuspendResume(windowsPBTAPMResumeSuspend)
	state.handleDisplayState(windowsDisplayStateOn)

	// Immediately after wake and during network settle window, refresh must defer.
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("immediate post-wake checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}
	now = now.Add(14 * time.Second)
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("post-wake +14s checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	// Once the settle window elapses, refresh is allowed.
	now = now.Add(1 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("post-wake +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_StaleDisplayOnBeforeSuspendDoesNotBypassMaintenanceWake(t *testing.T) {
	now := time.Date(2026, 11, 24, 0, 59, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	// Sequence: On -> Suspend -> ResumeAutomatic (before Off arrives) -> Off.
	// Pre-suspend On must not be treated as interactive wake evidence for the new cycle.
	state.handleDisplayState(windowsDisplayStateOn)
	state.handleSuspendResume(windowsPBTAPMSuspend)

	now = now.Add(5 * time.Hour)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)

	// Even before Off arrives and after settleDelay elapses, refresh stays deferred.
	now = now.Add(30 * time.Second)
	if errMaint := state.checkReadiness("Claude"); !errors.Is(errMaint, ErrRefreshDeferred) {
		t.Fatalf("automatic wake with stale pre-suspend On checkReadiness() = %v, want ErrRefreshDeferred", errMaint)
	}

	state.handleDisplayState(windowsDisplayStateOff)
	if errOff := state.checkReadiness("Claude"); !errors.Is(errOff, ErrRefreshDeferred) {
		t.Fatalf("after Off checkReadiness() = %v, want ErrRefreshDeferred", errOff)
	}

	// Real post-suspend On clears automaticWake and starts the settle window.
	now = now.Add(1 * time.Hour)
	state.handleDisplayState(windowsDisplayStateOn)
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("post-suspend On checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(15 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("post-suspend On +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_DisplayOnBeforeAutomaticResumeDoesNotStickDeferred(t *testing.T) {
	now := time.Date(2026, 11, 22, 19, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)

	// Some Modern Standby systems turn the console display on after suspend before delivering
	// PBT_APMRESUMEAUTOMATIC and may omit PBT_APMRESUMESUSPEND.
	now = now.Add(6 * time.Minute)
	state.handleDisplayState(windowsDisplayStateOn)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)

	if errSettling := state.checkReadiness("Codex"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("post-wake checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(15 * time.Second)
	if errReady := state.checkReadiness("Codex"); errReady != nil {
		t.Fatalf("post-wake +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_NonS0UnattendedResumeSettlesBoundedWithoutStarving(t *testing.T) {
	now := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, false)

	// Non-S0 host (desktop/server/S3) wakes via timer or WOL with display remaining off.
	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)

	if errSuspended := state.checkReadiness("Claude"); !errors.Is(errSuspended, ErrRefreshDeferred) {
		t.Fatalf("non-S0 suspended checkReadiness() = %v, want ErrRefreshDeferred", errSuspended)
	}

	now = now.Add(2 * time.Hour)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)

	// Bounded settle window protects network recovery.
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("non-S0 automatic resume checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	// Once settle window completes, non-S0 unattended host resumes refreshing instead of starving forever.
	now = now.Add(15 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("non-S0 automatic resume +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_BackwardClockJumpDoesNotDeferForever(t *testing.T) {
	now := time.Date(2026, 11, 22, 19, 6, 59, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, false)

	state.handleSuspendResume(windowsPBTAPMSuspend)
	state.handleSuspendResume(windowsPBTAPMResumeSuspend)

	now = now.Add(-5 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("backward clock jump checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_DimmedDisplayClearsMaintenanceWake(t *testing.T) {
	now := time.Date(2026, 11, 24, 6, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)

	if errMaint := state.checkReadiness(""); !errors.Is(errMaint, ErrRefreshDeferred) {
		t.Fatalf("maintenance wake checkReadiness() = %v, want ErrRefreshDeferred", errMaint)
	}

	now = now.Add(1 * time.Minute)
	state.handleDisplayState(windowsDisplayStateDimmed)
	if errSettling := state.checkReadiness(""); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("post-dimmed-wake checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(15 * time.Second)
	if errReady := state.checkReadiness(""); errReady != nil {
		t.Fatalf("post-dimmed-wake +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_S0DisplayOffActiveTrafficAllowsRefresh(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 8, 8, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	// Display turns off and Windows enters S0 Modern Standby (Issue #9108).
	state.handleDisplayState(windowsDisplayStateOff)
	if errDark := state.checkReadiness("Claude"); !errors.Is(errDark, ErrRefreshDeferred) {
		t.Fatalf("S0 display off without activity checkReadiness() = %v, want ErrRefreshDeferred", errDark)
	}

	// A missing start time must never bypass standby deferral.
	now = now.Add(20 * time.Second)
	state.recordUpstreamSuccess("claude", time.Time{}, now)
	if errZeroStart := state.checkReadiness("Claude"); !errors.Is(errZeroStart, ErrRefreshDeferred) {
		t.Fatalf("zero startedAt checkReadiness() = %v, want ErrRefreshDeferred", errZeroStart)
	}

	// A request started before display-off but completing after display-off must not bypass deferral.
	preOffStart := time.Date(2026, 12, 14, 3, 8, 6, 0, time.UTC)
	state.recordUpstreamSuccess("claude", preOffStart, now)
	if errPre := state.checkReadiness("Claude"); !errors.Is(errPre, ErrRefreshDeferred) {
		t.Fatalf("pre-standby request completing after display off checkReadiness() = %v, want ErrRefreshDeferred", errPre)
	}

	// A request started within the initial 15s grace window after display-off must not bypass deferral.
	graceStart := time.Date(2026, 12, 14, 3, 8, 15, 0, time.UTC)
	state.recordUpstreamSuccess("claude", graceStart, now)
	if errGrace := state.checkReadiness("Claude"); !errors.Is(errGrace, ErrRefreshDeferred) {
		t.Fatalf("request started inside display-off grace window checkReadiness() = %v, want ErrRefreshDeferred", errGrace)
	}

	// Workload continues serving traffic while display stays off (04:17-04:18 -> due at 04:18:57).
	activeStart := time.Date(2026, 12, 14, 4, 17, 0, 0, time.UTC)
	activeComplete := time.Date(2026, 12, 14, 4, 18, 0, 0, time.UTC)
	now = activeComplete
	state.recordUpstreamSuccess("claude", activeStart, activeComplete)

	now = time.Date(2026, 12, 14, 4, 18, 57, 0, time.UTC)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("S0 display off with recent upstream success checkReadiness() = %v, want nil", errReady)
	}

	// Once the activity window expires, deferral protection resumes automatically.
	now = activeComplete.Add(defaultWindowsStandbyActivityWindow + time.Second)
	if errExpired := state.checkReadiness("Claude"); !errors.Is(errExpired, ErrRefreshDeferred) {
		t.Fatalf("S0 display off after activity window expiry checkReadiness() = %v, want ErrRefreshDeferred", errExpired)
	}
}

func TestWindowsPowerState_S0SuspendAndAutomaticWakeActiveTrafficGuards(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 8, 8, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)

	// Activity started within settleDelay of suspend must stay deferred (protects S3/S0 lid-close transition).
	now = now.Add(10 * time.Second)
	state.recordUpstreamSuccess("claude", now.Add(-2*time.Second), now)
	if errEarly := state.checkReadiness("Claude"); !errors.Is(errEarly, ErrRefreshDeferred) {
		t.Fatalf("suspend +10s checkReadiness() = %v, want ErrRefreshDeferred", errEarly)
	}

	// Connected Standby process still running and completing remote requests well after suspend -> ready.
	now = time.Date(2026, 12, 14, 4, 17, 30, 0, time.UTC)
	state.recordUpstreamSuccess("claude", now.Add(-5*time.Second), now)
	now = now.Add(30 * time.Second)
	if errActive := state.checkReadiness("Claude"); errActive != nil {
		t.Fatalf("connected standby active traffic after suspend checkReadiness() = %v, want nil", errActive)
	}

	// A new automatic maintenance wake resets the standby gate so earlier activity cannot bypass it.
	now = now.Add(1 * time.Minute)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)
	if errAuto := state.checkReadiness("Claude"); !errors.Is(errAuto, ErrRefreshDeferred) {
		t.Fatalf("new automatic wake checkReadiness() = %v, want ErrRefreshDeferred", errAuto)
	}

	// Only activity started after automaticWakeAt + settleDelay proves sustained active traffic.
	now = now.Add(20 * time.Second)
	state.recordUpstreamSuccess("claude", now.Add(-2*time.Second), now)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("sustained activity after automatic wake settle checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_OutOfOrderEligibleCompletionsKeepLatestCompletion(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 8, 8, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	preStandbyStart := now.Add(-30 * time.Second)
	state.handleDisplayState(windowsDisplayStateOff)

	// Two eligible post-standby requests overlap: A starts at 04:00 and completes at 04:10;
	// B starts at 04:01 and completes earlier at 04:02.
	reqAStart := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
	reqBStart := time.Date(2026, 12, 14, 4, 1, 0, 0, time.UTC)
	reqBComplete := time.Date(2026, 12, 14, 4, 2, 0, 0, time.UTC)
	reqAComplete := time.Date(2026, 12, 14, 4, 10, 0, 0, time.UTC)

	now = reqBComplete
	state.recordUpstreamSuccess("claude", reqBStart, reqBComplete)

	// A finishes at 04:10 and must extend the activity window even though reqAStart < reqBStart.
	now = reqAComplete
	state.recordUpstreamSuccess("claude", reqAStart, reqAComplete)

	// An ineligible pre-standby slow request finishing at 04:10:05 must be ignored without overwriting A.
	now = reqAComplete.Add(5 * time.Second)
	state.recordUpstreamSuccess("claude", preStandbyStart, now)

	// At 04:10:30 (8.5m after B, but only 30s after A), refresh must still be allowed.
	now = reqAComplete.Add(30 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("checkReadiness() after out-of-order eligible completion = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_NonS0SuspendedDoesNotBypassWithActivity(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, false)

	state.handleSuspendResume(windowsPBTAPMSuspend)
	now = now.Add(2 * time.Minute)
	state.recordUpstreamSuccess("claude", now.Add(-5*time.Second), now)

	if errSusp := state.checkReadiness("Claude"); !errors.Is(errSusp, ErrRefreshDeferred) {
		t.Fatalf("non-S0 suspended checkReadiness() = %v, want ErrRefreshDeferred", errSusp)
	}
}

func TestWindowsPowerState_ProviderScopedActivityIsolation(t *testing.T) {
	now := time.Date(2026, 12, 14, 3, 8, 8, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	now = now.Add(1 * time.Hour)

	// Unrelated provider traffic must not unblock Claude or Codex refreshes.
	state.recordUpstreamSuccess("gemini", now.Add(-5*time.Second), now)
	if errClaude := state.checkReadiness("Claude"); !errors.Is(errClaude, ErrRefreshDeferred) {
		t.Fatalf("Claude checkReadiness() after gemini traffic = %v, want ErrRefreshDeferred", errClaude)
	}
	if errCodex := state.checkReadiness("Codex"); !errors.Is(errCodex, ErrRefreshDeferred) {
		t.Fatalf("Codex checkReadiness() after gemini traffic = %v, want ErrRefreshDeferred", errCodex)
	}

	// Claude traffic unblocks Claude only, leaving Codex/SIWC deferred.
	state.recordUpstreamSuccess("claude", now.Add(-4*time.Second), now)
	if errClaude := state.checkReadiness("Claude"); errClaude != nil {
		t.Fatalf("Claude checkReadiness() after claude traffic = %v, want nil", errClaude)
	}
	if errCodex := state.checkReadiness("Codex"); !errors.Is(errCodex, ErrRefreshDeferred) {
		t.Fatalf("Codex checkReadiness() after claude-only traffic = %v, want ErrRefreshDeferred", errCodex)
	}
	if errSIWC := state.checkReadiness("SIWC"); !errors.Is(errSIWC, ErrRefreshDeferred) {
		t.Fatalf("SIWC checkReadiness() after claude-only traffic = %v, want ErrRefreshDeferred", errSIWC)
	}

	// Codex traffic unblocks both Codex and SIWC partitions.
	state.recordUpstreamSuccess("codex", now.Add(-3*time.Second), now)
	if errCodex := state.checkReadiness("Codex"); errCodex != nil {
		t.Fatalf("Codex checkReadiness() after codex traffic = %v, want nil", errCodex)
	}
	if errSIWC := state.checkReadiness("SIWC"); errSIWC != nil {
		t.Fatalf("SIWC checkReadiness() after codex traffic = %v, want nil", errSIWC)
	}
}

func TestWindowsPowerState_InteractiveWakeSettleDelayStillAppliesAfterActivity(t *testing.T) {
	now := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	now = now.Add(2 * time.Minute)
	state.recordUpstreamSuccess("claude", now.Add(-5*time.Second), now)

	// Interactive wake must still honor the 15s network settle window.
	now = now.Add(10 * time.Second)
	state.handleDisplayState(windowsDisplayStateOn)
	if errSettling := state.checkReadiness("Claude"); !errors.Is(errSettling, ErrRefreshDeferred) {
		t.Fatalf("interactive wake checkReadiness() = %v, want ErrRefreshDeferred during settle window", errSettling)
	}

	now = now.Add(15 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("interactive wake +15s checkReadiness() = %v, want nil", errReady)
	}
}

func TestWindowsPowerState_S0DisplayOffRequestRefreshAllowed_Issue9274(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	state.handleDisplayState(windowsDisplayStateOff)
	if errDark := state.checkReadiness("Claude"); !errors.Is(errDark, ErrRefreshDeferred) {
		t.Fatalf("S0 display off without activity checkReadiness() = %v, want ErrRefreshDeferred", errDark)
	}

	// An inbound client request is evidence the host is awake even after the
	// access token expired and no successful upstream round trip can be recorded.
	if errRequest := state.checkRequestReadiness("Claude"); errRequest != nil {
		t.Fatalf("S0 display off request refresh checkRequestReadiness() = %v, want nil", errRequest)
	}

	now = now.Add(1 * time.Minute)
	state.handleSuspendResume(windowsPBTAPMSuspend)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)
	if errMaint := state.checkReadiness("Claude"); !errors.Is(errMaint, ErrRefreshDeferred) {
		t.Fatalf("maintenance wake checkReadiness() = %v, want ErrRefreshDeferred", errMaint)
	}
	if errSettle := state.checkRequestReadiness("Claude"); !errors.Is(errSettle, ErrRefreshDeferred) {
		t.Fatalf("maintenance wake request refresh during settle checkRequestReadiness() = %v, want ErrRefreshDeferred", errSettle)
	}

	now = now.Add(15 * time.Second)
	if errReady := state.checkRequestReadiness("Claude"); errReady != nil {
		t.Fatalf("maintenance wake +15s request refresh checkRequestReadiness() = %v, want nil", errReady)
	}
	if errBackground := state.checkReadiness("Claude"); !errors.Is(errBackground, ErrRefreshDeferred) {
		t.Fatalf("maintenance wake background checkReadiness() = %v, want ErrRefreshDeferred", errBackground)
	}
}

func TestWindowsPowerState_RequestRefreshStandbyGuards_Issue9274(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)

	s3 := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, false)
	s3.handleDisplayState(windowsDisplayStateOff)
	s3.handleSuspendResume(windowsPBTAPMSuspend)
	if errS3 := s3.checkRequestReadiness("Claude"); !errors.Is(errS3, ErrRefreshDeferred) {
		t.Fatalf("classic S3 suspend request refresh = %v, want ErrRefreshDeferred", errS3)
	}

	s0 := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
	s0.handleDisplayState(windowsDisplayStateOff)
	s0.handleSuspendResume(windowsPBTAPMSuspend)
	if errSettle := s0.checkRequestReadiness("Claude"); !errors.Is(errSettle, ErrRefreshDeferred) {
		t.Fatalf("S0 suspend request refresh during settle = %v, want ErrRefreshDeferred", errSettle)
	}
	now = now.Add(15 * time.Second)
	if errReady := s0.checkRequestReadiness("Claude"); errReady != nil {
		t.Fatalf("S0 suspend request refresh after settle = %v, want nil", errReady)
	}
	if errBackground := s0.checkReadiness("Claude"); !errors.Is(errBackground, ErrRefreshDeferred) {
		t.Fatalf("S0 suspend background refresh = %v, want ErrRefreshDeferred", errBackground)
	}
}

func TestRequestRefreshReadinessContext(t *testing.T) {
	if HasRequestRefreshReadiness(nil) {
		t.Fatal("HasRequestRefreshReadiness(nil) = true, want false")
	}
	if HasRequestRefreshReadiness(context.Background()) {
		t.Fatal("HasRequestRefreshReadiness(Background) = true, want false")
	}
	if !HasRequestRefreshReadiness(WithRequestRefreshReadiness(nil)) {
		t.Fatal("HasRequestRefreshReadiness(WithRequestRefreshReadiness(nil)) = false, want true")
	}
	if !HasRequestRefreshReadiness(WithRequestRefreshReadiness(context.Background())) {
		t.Fatal("HasRequestRefreshReadiness(WithRequestRefreshReadiness(Background)) = false, want true")
	}
}

func TestSkipRefreshReadinessContext(t *testing.T) {
	if ShouldSkipRefreshReadiness(nil) {
		t.Fatal("ShouldSkipRefreshReadiness(nil) = true, want false")
	}
	if ShouldSkipRefreshReadiness(context.Background()) {
		t.Fatal("ShouldSkipRefreshReadiness(Background) = true, want false")
	}
	if !ShouldSkipRefreshReadiness(WithSkipRefreshReadiness(nil)) {
		t.Fatal("ShouldSkipRefreshReadiness(WithSkipRefreshReadiness(nil)) = false, want true")
	}
	if !ShouldSkipRefreshReadiness(WithSkipRefreshReadiness(context.Background())) {
		t.Fatal("ShouldSkipRefreshReadiness(WithSkipRefreshReadiness(Background)) = false, want true")
	}
}

func TestHasActiveRemoteWindowsSession(t *testing.T) {
	const (
		stateDisconnected uint32 = 4
		stateListen       uint32 = 6
		protocolRDP       uint16 = 2
	)

	cases := []struct {
		name                     string
		sessions                 []windowsSessionSnapshot
		enumerated               bool
		queryProtocol            func(uint32) (uint16, bool)
		queryCurrentConnectState func() (uint32, bool)
		currentProcessRemote     func() bool
		want                     bool
	}{
		{
			name:       "console_and_services_and_rdp_listener_only",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 0, stationName: "Services", state: windowsWTSStateActive},
				{sessionID: 1, stationName: "Console", state: windowsWTSStateActive},
				{sessionID: 65536, stationName: "RDP-Tcp", state: stateListen},
			},
			queryProtocol: func(id uint32) (uint16, bool) {
				if id == 1 {
					return windowsWTSProtocolTypeConsole, true
				}
				return 0, false
			},
			currentProcessRemote: func() bool { return false },
			want:                 false,
		},
		{
			name:       "disconnected_rdp_session_not_overridden_by_process_remote_metric",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 1, stationName: "RDP-Tcp#0", state: stateDisconnected},
			},
			queryProtocol:            func(uint32) (uint16, bool) { return protocolRDP, true },
			queryCurrentConnectState: func() (uint32, bool) { return windowsWTSStateActive, true },
			currentProcessRemote:     func() bool { return true },
			want:                     false,
		},
		{
			name:       "active_rdp_session_by_protocol",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 0, stationName: "Services", state: stateDisconnected},
				{sessionID: 2, stationName: "RDP-Tcp#0", state: windowsWTSStateActive},
			},
			queryProtocol: func(id uint32) (uint16, bool) {
				if id == 2 {
					return protocolRDP, true
				}
				return windowsWTSProtocolTypeConsole, true
			},
			currentProcessRemote: func() bool { return false },
			want:                 true,
		},
		{
			name:       "authoritative_console_protocol_does_not_fallback_to_name",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 1, stationName: "RDP-Tcp#0", state: windowsWTSStateActive},
			},
			queryProtocol:        func(uint32) (uint16, bool) { return windowsWTSProtocolTypeConsole, true },
			currentProcessRemote: func() bool { return true },
			want:                 false,
		},
		{
			name:       "protocol_query_unavailable_falls_back_to_rdp_station_name",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 1, stationName: "Console", state: windowsWTSStateActive},
				{sessionID: 2, stationName: "RDP-Tcp#0", state: windowsWTSStateActive},
			},
			queryProtocol:        func(uint32) (uint16, bool) { return 0, false },
			currentProcessRemote: func() bool { return false },
			want:                 true,
		},
		{
			name:       "protocol_query_unavailable_rejects_console_and_services",
			enumerated: true,
			sessions: []windowsSessionSnapshot{
				{sessionID: 0, stationName: "RDP-Tcp#0", state: windowsWTSStateActive},
				{sessionID: 1, stationName: "Console", state: windowsWTSStateActive},
			},
			queryProtocol:        func(uint32) (uint16, bool) { return 0, false },
			currentProcessRemote: func() bool { return true },
			want:                 false,
		},
		{
			name:                     "enumeration_failed_rejects_disconnected_current_session_even_when_remote_metric_true",
			enumerated:               false,
			sessions:                 nil,
			queryProtocol:            func(uint32) (uint16, bool) { return protocolRDP, true },
			queryCurrentConnectState: func() (uint32, bool) { return stateDisconnected, true },
			currentProcessRemote:     func() bool { return true },
			want:                     false,
		},
		{
			name:                     "enumeration_failed_rejects_unknown_current_connect_state",
			enumerated:               false,
			sessions:                 nil,
			queryProtocol:            func(uint32) (uint16, bool) { return protocolRDP, true },
			queryCurrentConnectState: func() (uint32, bool) { return 0, false },
			currentProcessRemote:     func() bool { return true },
			want:                     false,
		},
		{
			name:                     "enumeration_failed_rejects_active_console_current_session",
			enumerated:               false,
			sessions:                 nil,
			queryProtocol:            func(uint32) (uint16, bool) { return windowsWTSProtocolTypeConsole, true },
			queryCurrentConnectState: func() (uint32, bool) { return windowsWTSStateActive, true },
			currentProcessRemote:     func() bool { return true },
			want:                     false,
		},
		{
			name:                     "enumeration_failed_accepts_active_rdp_current_session_by_protocol",
			enumerated:               false,
			sessions:                 nil,
			queryProtocol:            func(id uint32) (uint16, bool) { return protocolRDP, id == windowsWTSCurrentSession },
			queryCurrentConnectState: func() (uint32, bool) { return windowsWTSStateActive, true },
			currentProcessRemote:     func() bool { return false },
			want:                     true,
		},
		{
			name:                     "enumeration_failed_accepts_active_current_session_via_remote_metric_when_protocol_unavailable",
			enumerated:               false,
			sessions:                 nil,
			queryProtocol:            func(uint32) (uint16, bool) { return 0, false },
			queryCurrentConnectState: func() (uint32, bool) { return windowsWTSStateActive, true },
			currentProcessRemote:     func() bool { return true },
			want:                     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasActiveRemoteWindowsSession(tc.sessions, tc.enumerated, tc.queryProtocol, tc.queryCurrentConnectState, tc.currentProcessRemote); got != tc.want {
				t.Fatalf("hasActiveRemoteWindowsSession() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWindowsPowerState_S0DisplayOffActiveRemoteSessionAllowsRefresh(t *testing.T) {
	now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	remoteActive := false
	probes := 0
	state.setRemoteSessionChecker(func() bool {
		probes++
		return remoteActive
	})

	// S0 RDP-only host: physical console display is permanently off.
	state.handleDisplayState(windowsDisplayStateOff)
	if errDark := state.checkReadiness("Claude"); !errors.Is(errDark, ErrRefreshDeferred) {
		t.Fatalf("S0 display off without remote session checkReadiness() = %v, want ErrRefreshDeferred", errDark)
	}
	if probes != 1 {
		t.Fatalf("remote session probes = %d, want 1", probes)
	}

	// Active RDP session unblocks renewal for both Claude and Codex without requiring prior traffic.
	remoteActive = true
	if errClaude := state.checkReadiness("Claude"); errClaude != nil {
		t.Fatalf("S0 display off with active RDP checkReadiness(Claude) = %v, want nil", errClaude)
	}
	if errCodex := state.checkReadiness("Codex"); errCodex != nil {
		t.Fatalf("S0 display off with active RDP checkReadiness(Codex) = %v, want nil", errCodex)
	}

	// Disconnecting RDP immediately restores Modern Standby deferral protection.
	remoteActive = false
	if errDisconnected := state.checkReadiness("Claude"); !errors.Is(errDisconnected, ErrRefreshDeferred) {
		t.Fatalf("S0 display off after RDP disconnect checkReadiness() = %v, want ErrRefreshDeferred", errDisconnected)
	}

	// Reconnecting RDP unblocks renewal again (including credentials that expired while disconnected).
	remoteActive = true
	if errReconnected := state.checkReadiness("Claude"); errReconnected != nil {
		t.Fatalf("S0 display off after RDP reconnect checkReadiness() = %v, want nil", errReconnected)
	}
}

func TestWindowsPowerState_RemoteSessionHonorsSuspendAndResumeSettle(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)

	remoteActive := true
	state.setRemoteSessionChecker(func() bool { return remoteActive })

	// System actively suspending must stay deferred even if RDP has not yet timed out to Disconnected.
	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)
	if errSusp := state.checkReadiness("Claude"); !errors.Is(errSusp, ErrRefreshDeferred) || !strings.Contains(errSusp.Error(), "system suspended") {
		t.Fatalf("suspended with active RDP checkReadiness() = %v, want system suspended ErrRefreshDeferred", errSusp)
	}

	// Remote wake delivers PBT_APMRESUMEAUTOMATIC with console display still off:
	// honor the post-resume network settle window, then allow renewal while RDP is active.
	now = now.Add(5 * time.Hour)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)
	if errSettle := state.checkReadiness("Claude"); !errors.Is(errSettle, ErrRefreshDeferred) || !strings.Contains(errSettle.Error(), "network settles") {
		t.Fatalf("automatic wake +0s with active RDP checkReadiness() = %v, want settle ErrRefreshDeferred", errSettle)
	}
	now = now.Add(14 * time.Second)
	if errSettle := state.checkReadiness("Claude"); !errors.Is(errSettle, ErrRefreshDeferred) || !strings.Contains(errSettle.Error(), "network settles") {
		t.Fatalf("automatic wake +14s with active RDP checkReadiness() = %v, want settle ErrRefreshDeferred", errSettle)
	}
	now = now.Add(1 * time.Second)
	if errReady := state.checkReadiness("Claude"); errReady != nil {
		t.Fatalf("automatic wake +15s with active RDP checkReadiness() = %v, want nil", errReady)
	}

	// Once RDP disconnects, automaticWake/display-off protection resumes.
	remoteActive = false
	if errDeferred := state.checkReadiness("Claude"); !errors.Is(errDeferred, ErrRefreshDeferred) {
		t.Fatalf("after RDP disconnect checkReadiness() = %v, want ErrRefreshDeferred", errDeferred)
	}
}

func TestWindowsPowerState_RemoteSessionProbeRevalidatesAfterConcurrentPowerChange(t *testing.T) {
	t.Run("concurrent_suspend_during_probe_stays_deferred", func(t *testing.T) {
		now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
		state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
		state.handleDisplayState(windowsDisplayStateOff)
		// Invoking handleSuspendResume inside the probe also verifies the probe runs without holding state.mu.
		state.setRemoteSessionChecker(func() bool {
			state.handleSuspendResume(windowsPBTAPMSuspend)
			return true
		})

		if errSusp := state.checkReadiness("Claude"); !errors.Is(errSusp, ErrRefreshDeferred) || !strings.Contains(errSusp.Error(), "system suspended") {
			t.Fatalf("checkReadiness() after concurrent suspend = %v, want system suspended ErrRefreshDeferred", errSusp)
		}
	})

	t.Run("concurrent_suspend_and_automatic_resume_invalidates_stale_probe", func(t *testing.T) {
		now := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
		state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
		state.handleDisplayState(windowsDisplayStateOff)
		state.setRemoteSessionChecker(func() bool {
			state.handleSuspendResume(windowsPBTAPMSuspend)
			now = now.Add(1 * time.Hour)
			state.handleSuspendResume(windowsPBTAPMResumeAutomatic)
			return true
		})

		if errStale := state.checkReadiness("Claude"); !errors.Is(errStale, ErrRefreshDeferred) {
			t.Fatalf("checkReadiness() after concurrent power cycle = %v, want ErrRefreshDeferred", errStale)
		}
	})
}
