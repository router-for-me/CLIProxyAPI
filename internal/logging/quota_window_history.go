package logging

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// QuotaWindowObservation preserves window metadata and a separate receipt for
// later reset and usage updates. Relative resets keep their original receipts.
type QuotaWindowObservation struct {
	Headers       http.Header
	ObservedAt    time.Time
	ExhaustedAt   time.Time
	UpdateHeaders http.Header
	UpdatedAt     time.Time
	UsageHeaders  http.Header
	UsageAt       time.Time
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
		rawUsed := strings.TrimSpace(headers.Get(key))
		if len(rawUsed) > 512 {
			continue
		}
		used, errUsed := strconv.ParseFloat(rawUsed, 64)
		if errUsed != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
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
		if previous, exists := h.quotaWindows[prefix]; exists {
			previousUsed, err := strconv.ParseFloat(previous.Headers.Get(prefix+"Used-Percent"), 64)
			previousReset := quotaWindowHistoryReset(previous.Headers, previous.ObservedAt, prefix)
			if reset := quotaWindowHistoryReset(previous.UpdateHeaders, previous.UpdatedAt, prefix); !reset.IsZero() {
				previousReset = reset
			}

			incomingHasReset := frame.Get(prefix+"Reset-At") != "" || frame.Get(prefix+"Reset-After-Seconds") != ""
			if frame.Get(prefix+"Window-Minutes") == "" && !at.Before(previous.ObservedAt) &&
				(used < 100 || incomingHasReset || previousReset.After(at) || !previous.UpdatedAt.IsZero()) {
				if minutes, err := strconv.ParseInt(previous.Headers.Get(prefix+"Window-Minutes"), 10, 64); err == nil && minutes > 0 && minutes <= 365*24*60 {
					// Publish the original metadata and the fresh sparse update
					// separately, so reset barriers can discard the older frame.
					if incomingHasReset {
						previous.UpdateHeaders, previous.UpdatedAt = frame, at
					}
					previous.UsageHeaders = make(http.Header)
					previous.UsageHeaders.Set(prefix+"Used-Percent", frame.Get(key))
					if name := frame.Get(pool + "Limit-Name"); name != "" {
						previous.UsageHeaders.Set(pool+"Limit-Name", name)
					}
					previous.UsageAt = at
					previous.ExhaustedAt = time.Time{}
					if used >= 100 {
						previous.ExhaustedAt = at
					}
					h.quotaWindows[prefix] = previous
					continue
				}
			}

			if err == nil && used >= 100 && previousUsed >= 0 && !math.IsNaN(previousUsed) && !math.IsInf(previousUsed, 0) && previousReset.After(at) && !incomingHasReset {
				// Keep the reset anchor while retaining independent proof of
				// fresh exhaustion from this incomplete frame.
				if at.After(previous.ExhaustedAt) {
					previous.ExhaustedAt = at
				}
				h.quotaWindows[prefix] = previous
				continue
			}
		}
		h.quotaWindows[prefix] = QuotaWindowObservation{Headers: frame, ObservedAt: at}
	}
}

// GetQuotaWindowObservations returns copies of the latest Codex windows and
// exhaustion receipts, independently of the final raw response headers.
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
		out = append(out, QuotaWindowObservation{Headers: cloneHTTPHeader(frame.Headers), ObservedAt: frame.ObservedAt, ExhaustedAt: frame.ExhaustedAt, UpdateHeaders: cloneHTTPHeader(frame.UpdateHeaders), UpdatedAt: frame.UpdatedAt, UsageHeaders: cloneHTTPHeader(frame.UsageHeaders), UsageAt: frame.UsageAt})
	}
	return out
}

func quotaWindowHistoryReset(headers http.Header, at time.Time, prefix string) time.Time {
	if seconds, err := strconv.ParseInt(headers.Get(prefix+"Reset-At"), 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0)
	}
	if seconds, err := strconv.ParseInt(headers.Get(prefix+"Reset-After-Seconds"), 10, 64); err == nil && seconds >= 0 && seconds <= 365*24*60*60 {
		return at.Add(time.Duration(seconds) * time.Second)
	}
	return time.Time{}
}
