package logging

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// QuotaWindowObservation is an original atomic frame, never synthesized usage.
type QuotaWindowObservation struct {
	Headers    http.Header
	ObservedAt time.Time
}

// Keep at most three original frames per window: latest usage, duration and
// reset. Replaying them in receipt order delegates merging to the quota owner.
type quotaWindowHistory struct {
	usage, duration, reset *QuotaWindowObservation
}

func (h *responseHeadersHolder) recordQuotaWindows(headers http.Header, at time.Time) {
	for key := range headers {
		key = http.CanonicalHeaderKey(key)
		if !strings.HasPrefix(key, "X-Codex-") || !strings.HasSuffix(key, "Used-Percent") {
			continue
		}
		prefix := strings.TrimSuffix(key, "Used-Percent")
		if len(prefix) > 256 || !(strings.HasSuffix(prefix, "Primary-") || strings.HasSuffix(prefix, "Secondary-")) {
			continue
		}
		raw := strings.TrimSpace(headers.Get(key))
		used, err := strconv.ParseFloat(raw, 64)
		if len(raw) > 512 || err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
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
		if newer(previous.usage) {
			previous.usage = frame
		}
		if frame.Headers.Get(prefix+"Window-Minutes") != "" && newer(previous.duration) {
			previous.duration = frame
		}
		absolute, errAbsolute := strconv.ParseInt(frame.Headers.Get(prefix+"Reset-At"), 10, 64)
		relative, errRelative := strconv.ParseInt(frame.Headers.Get(prefix+"Reset-After-Seconds"), 10, 64)
		if (errAbsolute == nil && absolute > 0 || errRelative == nil && relative >= 0 && relative <= 31*24*60*60) && newer(previous.reset) {
			previous.reset = frame
		}
		h.quotaWindows[prefix] = previous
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
	out := make([]QuotaWindowObservation, 0, len(holder.quotaWindows)*3)
	seen := make(map[*QuotaWindowObservation]bool)
	for _, window := range holder.quotaWindows {
		for _, frame := range []*QuotaWindowObservation{window.duration, window.reset, window.usage} {
			if frame != nil && !seen[frame] {
				seen[frame] = true
				out = append(out, QuotaWindowObservation{Headers: cloneHTTPHeader(frame.Headers), ObservedAt: frame.ObservedAt})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ObservedAt.Before(out[j].ObservedAt) })
	return out
}
