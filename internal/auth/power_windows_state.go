package auth

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	defaultWindowsResumeSettleDelay     = 15 * time.Second
	defaultWindowsStandbyActivityWindow = 5 * time.Minute

	// Win32 WM_POWERBROADCAST / PowerRegisterSuspendResumeNotification event constants.
	windowsPBTAPMSuspend         uint32 = 0x0004
	windowsPBTAPMResumeSuspend   uint32 = 0x0007
	windowsPBTAPMResumeAutomatic uint32 = 0x0012
	windowsPBTPowerSettingChange uint32 = 0x8013

	// Win32 GUID_CONSOLE_DISPLAY_STATE values (MONITOR_DISPLAY_STATE).
	windowsDisplayStateOff    uint32 = 0
	windowsDisplayStateOn     uint32 = 1
	windowsDisplayStateDimmed uint32 = 2
)

// windowsPowerState tracks Windows suspend/resume and console display transitions
// to defer single-use OAuth token refreshes during Modern Standby maintenance wakes
// and briefly after resume while networking settles.
type windowsStandbyActivity struct {
	startedAt   time.Time
	completedAt time.Time
}

func normalizeWindowsActivityProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "anthropic":
		return "claude"
	case "codex", "siwc":
		return "codex"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

type windowsPowerState struct {
	mu                    sync.Mutex
	nowFunc               func() time.Time
	settleDelay           time.Duration
	activityWindow        time.Duration
	aoAc                  bool
	suspended             bool
	suspendedAt           time.Time
	automaticWake         bool
	automaticWakeAt       time.Time
	hasDisplayState       bool
	displayOn             bool
	displayOffAt          time.Time
	displayOnSinceSuspend bool
	lastResumeAt          time.Time
	lastActivities        map[string]windowsStandbyActivity
	// remoteSessionActive reports whether an interactive remote session (for example
	// RDP) is active. Windows does not enter Modern Standby while a remote session is
	// active, so console display off is not standby evidence on remote-only hosts.
	remoteSessionActive func() bool
}

func newWindowsPowerState(nowFunc func() time.Time, settleDelay time.Duration, aoAc bool) *windowsPowerState {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &windowsPowerState{
		nowFunc:        nowFunc,
		settleDelay:    settleDelay,
		activityWindow: defaultWindowsStandbyActivityWindow,
		aoAc:           aoAc,
	}
}

func (s *windowsPowerState) setAoAc(aoAc bool) {
	s.mu.Lock()
	s.aoAc = aoAc
	s.mu.Unlock()
}

func (s *windowsPowerState) setRemoteSessionProbe(probe func() bool) {
	s.mu.Lock()
	s.remoteSessionActive = probe
	s.mu.Unlock()
}

// isDisplayOffOnlyWithRemoteSessionLocked reports whether the only standby evidence
// is the console display being off while an interactive remote session is active.
// Suspend and unattended automatic wake evidence still defer refreshes.
func (s *windowsPowerState) isDisplayOffOnlyWithRemoteSessionLocked() bool {
	if s.suspended || s.automaticWake || s.remoteSessionActive == nil {
		return false
	}
	return s.remoteSessionActive()
}

func (s *windowsPowerState) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *windowsPowerState) handleSuspendResume(eventType uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	switch eventType {
	case windowsPBTAPMSuspend:
		if !s.suspended {
			s.suspendedAt = now
		}
		s.suspended = true
		s.automaticWake = false
		s.automaticWakeAt = time.Time{}
		s.displayOnSinceSuspend = false
	case windowsPBTAPMResumeAutomatic:
		s.suspended = false
		s.suspendedAt = time.Time{}
		s.lastResumeAt = now
		// On Modern Standby (AoAc / S0 low-power idle) systems, keep refreshes deferred
		// across unattended maintenance wakes until interactive wake evidence arrives
		// (PBT_APMRESUMESUSPEND or a post-suspend active console display event).
		// On non-S0 hosts (desktops/servers/classic S3), apply only the bounded settle
		// delay so unattended timer/WOL wakes do not starve refreshes indefinitely.
		if s.aoAc && !s.displayOnSinceSuspend {
			s.automaticWake = true
			s.automaticWakeAt = now
		}
	case windowsPBTAPMResumeSuspend:
		s.suspended = false
		s.suspendedAt = time.Time{}
		s.automaticWake = false
		s.automaticWakeAt = time.Time{}
		s.lastResumeAt = now
		if !s.isS0StandbyActiveLocked() {
			s.lastActivities = nil
		}
	}
}

func (s *windowsPowerState) handleDisplayState(state uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	wasDisplayOff := s.hasDisplayState && !s.displayOn
	s.hasDisplayState = true
	displayOn := state != windowsDisplayStateOff
	s.displayOn = displayOn

	if displayOn {
		s.displayOffAt = time.Time{}
		s.displayOnSinceSuspend = true
		// Clear suspend/maintenance-wake deferral and start the post-resume settle delay
		// when waking from sleep or exiting S0 Modern Standby (display Off -> active).
		// Display-only unblank on an awake non-S0 desktop or server does not delay refreshes.
		if s.suspended || s.automaticWake || (s.aoAc && wasDisplayOff) {
			s.suspended = false
			s.suspendedAt = time.Time{}
			s.automaticWake = false
			s.automaticWakeAt = time.Time{}
			s.lastResumeAt = now
		}
		s.lastActivities = nil
	} else if !wasDisplayOff {
		s.displayOffAt = now
	}
}

func (s *windowsPowerState) isS0StandbyActiveLocked() bool {
	return s.aoAc && (s.suspended || s.automaticWake || (s.hasDisplayState && !s.displayOn))
}

func (s *windowsPowerState) minStandbyActivityStartLocked(gateSince time.Time) time.Time {
	if gateSince.IsZero() {
		return time.Time{}
	}
	if s.settleDelay > 0 {
		return gateSince.Add(s.settleDelay)
	}
	return gateSince
}

// recordUpstreamSuccess records a completed provider-scoped remote upstream round
// trip during S0 Modern Standby so continuously serving proxy workloads prove both
// process liveness and provider upstream reachability.
func (s *windowsPowerState) recordUpstreamSuccess(provider string, startedAt, completedAt time.Time) {
	if s == nil || startedAt.IsZero() {
		return
	}
	key := normalizeWindowsActivityProvider(provider)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.isS0StandbyActiveLocked() {
		return
	}
	now := s.now()
	if completedAt.IsZero() {
		completedAt = now
	}
	if startedAt.After(completedAt) {
		return
	}
	gateSince := s.activeStandbyGateLocked(now)
	minStart := s.minStandbyActivityStartLocked(gateSince)
	if !minStart.IsZero() && startedAt.Before(minStart) {
		return
	}
	if s.lastActivities == nil {
		s.lastActivities = make(map[string]windowsStandbyActivity)
	}
	prev, exists := s.lastActivities[key]
	// Discard stale future timestamps after a backward wall-clock jump or entries
	// that no longer satisfy the current standby gate.
	if exists && (prev.completedAt.After(now) || prev.startedAt.After(now) || (!minStart.IsZero() && prev.startedAt.Before(minStart))) {
		exists = false
	}
	// Among requests that satisfy the current standby gate, keep the most recent
	// completion so an older eligible long-running request finishing after a shorter
	// one still refreshes the activity window.
	if !exists ||
		completedAt.After(prev.completedAt) ||
		(completedAt.Equal(prev.completedAt) && startedAt.After(prev.startedAt)) {
		s.lastActivities[key] = windowsStandbyActivity{
			startedAt:   startedAt,
			completedAt: completedAt,
		}
	}
}

func (s *windowsPowerState) activeStandbyGateLocked(now time.Time) time.Time {
	var gate time.Time
	if s.suspended {
		if s.suspendedAt.After(now) {
			s.suspendedAt = now
		}
		if s.suspendedAt.After(gate) {
			gate = s.suspendedAt
		}
	}
	if s.automaticWake {
		if s.automaticWakeAt.After(now) {
			s.automaticWakeAt = now
		}
		if s.automaticWakeAt.After(gate) {
			gate = s.automaticWakeAt
		}
	}
	if s.aoAc && s.hasDisplayState && !s.displayOn {
		if s.displayOffAt.After(now) {
			s.displayOffAt = now
		}
		if s.displayOffAt.After(gate) {
			gate = s.displayOffAt
		}
	}
	return gate
}

func (s *windowsPowerState) hasRecentStandbyActivityLocked(label string, now, gateSince time.Time) bool {
	if s.activityWindow <= 0 {
		return false
	}
	key := normalizeWindowsActivityProvider(label)
	if key == "" {
		return false
	}
	activity, ok := s.lastActivities[key]
	if !ok || activity.completedAt.IsZero() || activity.startedAt.IsZero() {
		return false
	}
	elapsed := now.Sub(activity.completedAt)
	if elapsed < 0 || elapsed > s.activityWindow {
		return false
	}
	minStart := s.minStandbyActivityStartLocked(gateSince)
	if !minStart.IsZero() && activity.startedAt.Before(minStart) {
		return false
	}
	return true
}

func (s *windowsPowerState) checkReadiness(label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if label == "" {
		label = "OAuth"
	}
	now := s.now()
	if s.isS0StandbyActiveLocked() {
		gateSince := s.activeStandbyGateLocked(now)
		if !s.hasRecentStandbyActivityLocked(label, now, gateSince) && !s.isDisplayOffOnlyWithRemoteSessionLocked() {
			if s.suspended {
				return fmt.Errorf("%s renewal deferred until interactive Windows wake: system suspended: %w", label, ErrRefreshDeferred)
			}
			if s.automaticWake {
				return fmt.Errorf("%s renewal deferred until interactive Windows wake: automatic wake with display off: %w", label, ErrRefreshDeferred)
			}
			return fmt.Errorf("%s renewal deferred until interactive Windows wake: Modern Standby display off: %w", label, ErrRefreshDeferred)
		}
	} else if s.suspended {
		return fmt.Errorf("%s renewal deferred until interactive Windows wake: system suspended: %w", label, ErrRefreshDeferred)
	} else if s.automaticWake {
		return fmt.Errorf("%s renewal deferred until interactive Windows wake: automatic wake with display off: %w", label, ErrRefreshDeferred)
	}
	if s.settleDelay > 0 && !s.lastResumeAt.IsZero() {
		elapsed := now.Sub(s.lastResumeAt)
		if elapsed >= 0 && elapsed < s.settleDelay {
			remaining := (s.settleDelay - elapsed).Round(time.Second)
			return fmt.Errorf("%s renewal deferred while Windows network settles after resume (%s remaining): %w", label, remaining, ErrRefreshDeferred)
		}
		s.lastResumeAt = time.Time{}
	}
	return nil
}
