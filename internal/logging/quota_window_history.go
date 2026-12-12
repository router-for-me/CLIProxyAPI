package logging

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// QuotaWindowObservation is an original atomic frame, never synthesized usage.
type QuotaWindowObservation struct {
	Headers            http.Header
	ObservedAt         time.Time
	ResetProofAt       time.Time
	ResetConfirmations []time.Time
	WindowStartedAt    time.Time
	BoundaryObservedAt time.Time
}

// Keep original usage, duration, reset, and the reset preceding retained usage,
// plus their pre-denial basis.
// Reset continuity is folded without changing original headers or usage receipts.
type quotaWindowHistory struct {
	usage, duration, reset, usageReset *QuotaWindowObservation
	denial                             *quotaWindowHistory
}

func (h *responseHeadersHolder) recordQuotaWindows(headers http.Header, at time.Time) {
	prefixes := make(map[string]bool)
	for key := range headers {
		key = http.CanonicalHeaderKey(key)
		if !strings.HasPrefix(key, "X-Codex-") {
			continue
		}
		for _, suffix := range []string{"Used-Percent", "Window-Minutes", "Reset-At", "Reset-After-Seconds"} {
			if !strings.HasSuffix(key, suffix) {
				continue
			}
			prefix := strings.TrimSuffix(key, suffix)
			if len(prefix) <= 256 && (strings.HasSuffix(prefix, "Primary-") || strings.HasSuffix(prefix, "Secondary-")) {
				prefixes[prefix] = true
			}
		}
	}
	for prefix := range prefixes {
		raw := strings.TrimSpace(headers.Get(prefix + "Used-Percent"))
		used, err := strconv.ParseFloat(raw, 64)
		hasUsage := len(raw) <= 512 && err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0
		absolute, errAbsolute := strconv.ParseInt(headers.Get(prefix+"Reset-At"), 10, 64)
		relative, errRelative := strconv.ParseInt(headers.Get(prefix+"Reset-After-Seconds"), 10, 64)
		hasReset := errAbsolute == nil && absolute > 0 || errRelative == nil && relative >= 0 && relative <= 31*24*60*60
		minutes, errMinutes := strconv.ParseInt(headers.Get(prefix+"Window-Minutes"), 10, 64)
		hasDuration := errMinutes == nil && minutes > 0 && minutes <= 365*24*60
		if !hasUsage && !hasReset && !hasDuration {
			continue
		}
		if h.quotaWindows == nil {
			h.quotaWindows = make(map[string]quotaWindowHistory)
		}
		previous, exists := h.quotaWindows[prefix]
		if !exists && len(h.quotaWindows) >= 64 {
			continue
		}
		frame := &QuotaWindowObservation{Headers: make(http.Header), ObservedAt: at}
		for _, suffix := range []string{"Used-Percent", "Window-Minutes", "Reset-At", "Reset-After-Seconds", "Over-Secondary-Limit-Percent"} {
			if value := strings.TrimSpace(headers.Get(prefix + suffix)); value != "" && len(value) <= 512 {
				frame.Headers.Set(prefix+suffix, value)
			}
		}
		pool := strings.TrimSuffix(strings.TrimSuffix(prefix, "Primary-"), "Secondary-")
		if value := h.headers.Get(pool + "Limit-Name"); value != "" && len(value) <= 512 {
			frame.Headers.Set(pool+"Limit-Name", value)
		}
		newer := func(old *QuotaWindowObservation) bool { return old == nil || !at.Before(old.ObservedAt) }
		if hasUsage && newer(previous.usage) {
			previous.usageReset = previous.reset
			previous.usage = frame
		}
		if hasDuration && newer(previous.duration) {
			previous.duration = frame
		}
		if hasReset && newer(previous.reset) {
			foldQuotaResetFrame(frame, previous.reset, previous.usage, prefix, hasUsage)
			previous.reset = frame
			if previous.usage == frame {
				previous.usageReset = frame
			}
		}
		if previous.denial != nil && !hasUsage && (hasReset || hasDuration) {
			basis := *previous.denial
			if hasDuration && newer(basis.duration) {
				basis.duration = frame
			}
			if hasReset && newer(basis.reset) {
				correction := *frame
				foldQuotaResetFrame(&correction, basis.reset, basis.usage, prefix, false)
				basis.reset = &correction
			}
			previous.denial = &basis
		}
		h.quotaWindows[prefix] = previous
	}
	h.recordQuotaStatuses(headers, at)
}

// Denial metadata follows the same reset timeline without replacing its usage.
func foldQuotaResetFrame(frame, old, usage *QuotaWindowObservation, prefix string, hasUsage bool) {
	at := frame.ObservedAt
	frame.ResetProofAt = at
	frame.ResetConfirmations = nil
	if !hasUsage {
		frame.ResetConfirmations = []time.Time{at}
	}
	frame.WindowStartedAt, frame.BoundaryObservedAt = time.Time{}, time.Time{}
	if old != nil {
		frame.WindowStartedAt, frame.BoundaryObservedAt = old.WindowStartedAt, old.BoundaryObservedAt
		oldReset, nextReset := quotaFrameResetAt(old, prefix), quotaFrameResetAt(frame, prefix)
		if !hasUsage && (oldReset.Equal(nextReset) || oldReset.After(at)) {
			frame.ResetConfirmations = util.MergeQuotaConfirmationTimes(at, 45*time.Minute, old.ResetConfirmations, frame.ResetConfirmations)
		}
		if oldReset.After(at) && !hasUsage && (oldReset.Equal(nextReset) || usage == nil || !old.ResetProofAt.Before(usage.ObservedAt)) {
			frame.ResetProofAt = old.ResetProofAt
			if frame.ResetProofAt.IsZero() {
				frame.ResetProofAt = old.ObservedAt
			}
		}
		if !oldReset.IsZero() && !oldReset.After(at) && nextReset.After(oldReset) && oldReset.After(frame.WindowStartedAt) {
			frame.WindowStartedAt, frame.BoundaryObservedAt = oldReset, old.ObservedAt
		}
		if frame.ResetProofAt.Before(frame.WindowStartedAt) && at.After(frame.BoundaryObservedAt) {
			frame.WindowStartedAt, frame.BoundaryObservedAt = time.Time{}, time.Time{}
		}
	}
}

func quotaFrameResetAt(frame *QuotaWindowObservation, prefix string) time.Time {
	if frame == nil {
		return time.Time{}
	}
	if seconds, err := strconv.ParseInt(frame.Headers.Get(prefix+"Reset-At"), 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0)
	}
	if seconds, err := strconv.ParseInt(frame.Headers.Get(prefix+"Reset-After-Seconds"), 10, 64); err == nil && seconds >= 0 && seconds <= 31*24*60*60 {
		return frame.ObservedAt.Add(time.Duration(seconds) * time.Second)
	}
	return time.Time{}
}

// Status frames preserve the refusal receipt even after later full windows
// replace all latest-frame slots. Each pool retains only its newest status.
func (h *responseHeadersHolder) recordQuotaStatuses(headers http.Header, at time.Time) {
	for key := range headers {
		key = http.CanonicalHeaderKey(key)
		if !strings.HasPrefix(key, "X-Codex-") {
			continue
		}
		pool := ""
		for _, suffix := range []string{"Allowed", "Limit-Reached"} {
			if strings.HasSuffix(key, suffix) {
				pool = strings.TrimSuffix(key, suffix)
				break
			}
		}
		if pool == "" || len(pool) > 256 {
			continue
		}
		if previous := h.quotaStatuses[pool]; previous != nil && at.Before(previous.ObservedAt) {
			continue
		}
		if h.quotaStatuses[pool] == nil && len(h.quotaStatuses) >= 64 {
			continue
		}
		frame := &QuotaWindowObservation{Headers: make(http.Header), ObservedAt: at}
		denied := false
		for _, suffix := range []string{"Allowed", "Limit-Reached"} {
			value := strings.TrimSpace(headers.Get(pool + suffix))
			if !strings.EqualFold(value, "true") && !strings.EqualFold(value, "false") {
				continue
			}
			frame.Headers.Set(pool+suffix, value)
			denied = denied || suffix == "Allowed" && strings.EqualFold(value, "false") || suffix == "Limit-Reached" && strings.EqualFold(value, "true")
		}
		if len(frame.Headers) == 0 {
			continue
		}
		if name := h.headers.Get(pool + "Limit-Name"); name != "" && len(name) <= 512 {
			frame.Headers.Set(pool+"Limit-Name", name)
		}
		if h.quotaStatuses == nil {
			h.quotaStatuses = make(map[string]*QuotaWindowObservation)
		}
		h.quotaStatuses[pool] = frame
		for prefix, window := range h.quotaWindows {
			if strings.TrimSuffix(strings.TrimSuffix(prefix, "Primary-"), "Secondary-") != pool {
				continue
			}
			window.denial = nil
			if denied {
				basis := window
				window.denial = &basis
			}
			h.quotaWindows[prefix] = window
		}
	}
}

// GetQuotaWindowObservations returns independent original frames in receipt order.
func GetQuotaWindowObservations(ctx context.Context) []QuotaWindowObservation {
	if ctx == nil {
		return nil
	}
	holder, _ := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if holder == nil {
		return nil
	}
	holder.mu.RLock()
	defer holder.mu.RUnlock()
	out := make([]QuotaWindowObservation, 0, len(holder.quotaWindows)*8+len(holder.quotaStatuses))
	seen := make(map[*QuotaWindowObservation]bool)
	appendFrame := func(frame *QuotaWindowObservation) {
		if frame != nil && !seen[frame] {
			seen[frame] = true
			copy := *frame
			copy.Headers = cloneHTTPHeader(frame.Headers)
			copy.ResetConfirmations = append([]time.Time(nil), frame.ResetConfirmations...)
			out = append(out, copy)
		}
	}
	for _, window := range holder.quotaWindows {
		for _, history := range []*quotaWindowHistory{&window, window.denial} {
			if history != nil {
				for _, frame := range []*QuotaWindowObservation{history.usageReset, history.usage, history.duration, history.reset} {
					appendFrame(frame)
				}
			}
		}
	}
	for _, frame := range holder.quotaStatuses {
		appendFrame(frame)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ObservedAt.Before(out[j].ObservedAt) })
	return out
}
