package auth

import (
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

func TestWindowsPowerState_S0DisplayOffWithRemoteSessionAllowsRefresh(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 38, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
	remoteActive := true
	state.setRemoteSessionProbe(func() bool { return remoteActive })

	// RDP-only host: the physical console display is reported off at startup and stays off.
	state.handleDisplayState(windowsDisplayStateOff)
	if err := state.checkReadiness("Claude"); err != nil {
		t.Fatalf("S0 display off with active remote session checkReadiness() = %v, want nil", err)
	}

	// Once the remote session disconnects, display off is standby evidence again.
	remoteActive = false
	if err := state.checkReadiness("Claude"); !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("S0 display off without remote session checkReadiness() = %v, want ErrRefreshDeferred", err)
	}
}

func TestWindowsPowerState_RemoteSessionDoesNotBypassSuspendOrAutomaticWake(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
	state.setRemoteSessionProbe(func() bool { return true })

	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)
	if err := state.checkReadiness("Claude"); !errors.Is(err, ErrRefreshDeferred) || !strings.Contains(err.Error(), "system suspended") {
		t.Fatalf("suspended checkReadiness() = %v, want system suspended deferral", err)
	}

	now = now.Add(time.Hour)
	state.handleSuspendResume(windowsPBTAPMResumeAutomatic)
	if err := state.checkReadiness("Claude"); !errors.Is(err, ErrRefreshDeferred) || !strings.Contains(err.Error(), "automatic wake") {
		t.Fatalf("automatic wake checkReadiness() = %v, want automatic wake deferral", err)
	}
}

func TestWindowsPowerState_RemoteSessionKeepsPostResumeSettleDelay(t *testing.T) {
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	state := newWindowsPowerState(func() time.Time { return now }, 15*time.Second, true)
	state.setRemoteSessionProbe(func() bool { return true })

	state.handleDisplayState(windowsDisplayStateOff)
	state.handleSuspendResume(windowsPBTAPMSuspend)
	now = now.Add(time.Hour)
	state.handleSuspendResume(windowsPBTAPMResumeSuspend)
	if err := state.checkReadiness("Claude"); !errors.Is(err, ErrRefreshDeferred) || !strings.Contains(err.Error(), "network settles") {
		t.Fatalf("post-resume checkReadiness() = %v, want settle deferral", err)
	}

	now = now.Add(15 * time.Second)
	if err := state.checkReadiness("Claude"); err != nil {
		t.Fatalf("post-resume +15s checkReadiness() = %v, want nil", err)
	}
}
