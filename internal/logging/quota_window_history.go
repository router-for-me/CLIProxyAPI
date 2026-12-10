package logging

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// QuotaWindowObservation preserves complete usage or explicit exhaustion from a frame.
// A later partial error frame must not erase the first usage observation.
type QuotaWindowObservation struct {
	Headers    http.Header
	ObservedAt time.Time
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
		minutes, errMinutes := strconv.ParseInt(headers.Get(prefix+"Window-Minutes"), 10, 64)
		used, errUsed := strconv.ParseFloat(headers.Get(key), 64)
		if errUsed != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 ||
			(used < 100 && (errMinutes != nil || minutes <= 0 || minutes > 365*24*60)) {
			continue
		}
		if h.quotaWindows == nil {
			h.quotaWindows = make(map[string]QuotaWindowObservation)
		}
		if _, ok := h.quotaWindows[prefix]; !ok && len(h.quotaWindows) >= 64 {
			continue
		}
		frame := make(http.Header)
		for _, suffix := range []string{"Used-Percent", "Window-Minutes", "Reset-At", "Reset-After-Seconds", "Over-Secondary-Limit-Percent"} {
			if value := strings.TrimSpace(headers.Get(prefix + suffix)); value != "" && len(value) <= 512 {
				frame.Set(prefix+suffix, value)
			}
		}
		pool := strings.TrimSuffix(strings.TrimSuffix(prefix, "Primary-"), "Secondary-")
		if value := h.headers.Get(pool + "Limit-Name"); value != "" && len(value) <= 512 {
			frame.Set(pool+"Limit-Name", value)
		}
		h.quotaWindows[prefix] = QuotaWindowObservation{Headers: frame, ObservedAt: at}
	}
}

// GetQuotaWindowObservations returns copies of the latest complete Codex windows
// in this upstream attempt, independently of the final raw response headers.
func GetQuotaWindowObservations(ctx context.Context) []QuotaWindowObservation {
	if ctx == nil {
		return nil
	}
	holder, ok := ctx.Value(responseHeadersKey{}).(*responseHeadersHolder)
	if !ok || holder == nil {
		return nil
	}
	holder.mu.RLock()
	defer holder.mu.RUnlock()
	out := make([]QuotaWindowObservation, 0, len(holder.quotaWindows))
	for _, frame := range holder.quotaWindows {
		out = append(out, QuotaWindowObservation{Headers: cloneHTTPHeader(frame.Headers), ObservedAt: frame.ObservedAt})
	}
	return out
}
