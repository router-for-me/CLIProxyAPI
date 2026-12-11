package auth

import (
	"context"
	"maps"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// RoutingQuotaSnapshot is an immutable provider-neutral quota observation.
// It is runtime data, independent of cooldowns and token expiration.
type RoutingQuotaSnapshot struct {
	ObservedAt     time.Time `json:"observed_at"`
	Denied         bool      `json:"denied,omitempty"`
	deniedAt       time.Time
	denialBasis    *RoutingQuotaSnapshot
	verifiedModels map[string]time.Time
	Windows        []RoutingQuotaWindow `json:"windows,omitempty"`
}

type RoutingQuotaWindow struct {
	Name              string    `json:"name,omitempty"`
	PeriodSeconds     int64     `json:"period_seconds,omitempty"`
	ResetAt           time.Time `json:"reset_at,omitempty"`
	RemainingFraction *float64  `json:"remaining_fraction,omitempty"`
	Models            []string  `json:"models,omitempty"`
	observedAt        time.Time
	deniedAt          time.Time
	exhaustionOnly    bool
	healthyStatus     bool
}

// RoutingQuotaSnapshotFetcher lets any executor supply normalized quota windows.
type RoutingQuotaSnapshotFetcher interface {
	FetchRoutingQuotaSnapshot(context.Context, *Auth) (*RoutingQuotaSnapshot, error)
}

// RoutingQuotaProvider resolves quota plugins without coupling routing to a vendor.
type RoutingQuotaProvider interface {
	RoutingQuotaSnapshotFetcher
}

func (s *RoutingQuotaSnapshot) Clone() *RoutingQuotaSnapshot {
	if s == nil {
		return nil
	}
	out := *s
	out.denialBasis = s.denialBasis.Clone()
	out.verifiedModels = maps.Clone(s.verifiedModels)
	out.Windows = make([]RoutingQuotaWindow, len(s.Windows))
	for i, w := range s.Windows {
		out.Windows[i] = w
		out.Windows[i].Models = append([]string(nil), w.Models...)
		if w.RemainingFraction != nil {
			value := *w.RemainingFraction
			out.Windows[i].RemainingFraction = &value
		}
	}
	return &out
}

func mergeRoutingQuotaSnapshot(current, incoming *RoutingQuotaSnapshot) *RoutingQuotaSnapshot {
	if incoming == nil || incoming.ObservedAt.IsZero() && len(incoming.verifiedModels) == 0 {
		return current
	}
	chosen := current
	if !incoming.ObservedAt.IsZero() && (current == nil || !incoming.ObservedAt.Before(current.ObservedAt)) || current == nil {
		chosen = incoming
	}
	out := chosen.Clone()
	for _, source := range []*RoutingQuotaSnapshot{current, incoming} {
		if source == nil {
			continue
		}
		for model, at := range source.verifiedModels {
			if at.After(out.verifiedModels[model]) {
				if out.verifiedModels == nil {
					out.verifiedModels = make(map[string]time.Time)
				}
				out.verifiedModels[model] = at
			}
		}
	}
	trimQuotaVerificationWatermarks(out.verifiedModels)
	return out
}

func validRoutingFraction(value float64) *float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
		return nil
	}
	return &value
}

func routingWindowPeriod(name string) int64 {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "weekly", "week", "1w", "1 week", "7d", "7days", "7 days", "7-day":
		return 7 * 24 * 60 * 60
	case "daily", "day", "1d", "24 hours":
		return 24 * 60 * 60
	case "monthly", "month":
		return 0 // Calendar months do not have a fixed duration.
	}
	if d, err := time.ParseDuration(strings.ReplaceAll(n, " ", "")); err == nil && d > 0 {
		return int64(d / time.Second)
	}
	if strings.HasSuffix(n, "d") {
		if days, err := strconv.ParseInt(strings.TrimSuffix(n, "d"), 10, 64); err == nil && days > 0 && days <= 365 {
			return days * 24 * 60 * 60
		}
	}
	return 0
}

func recurringRoutingWindow(w RoutingQuotaWindow) bool {
	return w.PeriodSeconds > 0 || strings.EqualFold(w.Name, "monthly") || strings.EqualFold(w.Name, "month")
}

// RoutingQuotaFromPlugin uses quota buckets, never subscription dates or summary
// metrics. Recurring windows take precedence over auxiliary dated buckets.
func RoutingQuotaFromPlugin(response pluginapi.QuotaFetchResponse, observedAt time.Time) *RoutingQuotaSnapshot {
	snapshot := &RoutingQuotaSnapshot{ObservedAt: observedAt}
	for _, group := range response.Groups {
		for _, bucket := range group.Buckets {
			if len(snapshot.Windows) >= 64 {
				break
			}
			fraction := validRoutingFraction(bucket.RemainingFraction)
			if fraction == nil {
				continue
			}
			reset, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(bucket.ResetTime))
			if !reset.IsZero() && response.ServerTimeOffsetMs != 0 && response.ServerTimeOffsetMs >= -7*24*3600*1000 && response.ServerTimeOffsetMs <= 7*24*3600*1000 {
				// Offset is server time minus local time. Avoid duration overflow.
				reset = time.UnixMilli(reset.UnixMilli() - response.ServerTimeOffsetMs)
			}
			period := routingWindowPeriod(bucket.Window)
			if !recurringRoutingWindow(RoutingQuotaWindow{Name: bucket.Window, PeriodSeconds: period}) && reset.IsZero() {
				continue
			}
			snapshot.Windows = append(snapshot.Windows, RoutingQuotaWindow{Name: bucket.Window, PeriodSeconds: period, ResetAt: reset, RemainingFraction: fraction})
		}
	}
	return snapshot
}

// Select the namespace for the requested model, rather than combining independent
// main-plan and additional-model windows. Unknown side pools remain unknown.
func codexRoutingQuotaPrefix(auth *Auth, models ...string) string {
	model := ""
	if len(models) > 0 {
		model = strings.ToLower(canonicalModelKey(models[0]))
	}
	active := strings.ToLower(quotaSignal(auth, "X-Codex-Active-Limit"))
	wantSpark := strings.Contains(model, "spark") || model == "" && (strings.Contains(active, "spark") || strings.Contains(active, "bengalfox"))
	keys := make([]string, 0, len(auth.Quota.Signals))
	for key := range auth.Quota.Signals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "x-codex-") || !strings.HasSuffix(lower, "-limit-name") {
			continue
		}
		name := strings.ToLower(auth.Quota.Signals[key])
		if model != "" && name == model || wantSpark && strings.Contains(name, "spark") || model == "" && active != "" && name == active {
			return key[:len(key)-len("Limit-Name")]
		}
	}
	if wantSpark {
		for _, key := range keys {
			if strings.HasPrefix(strings.ToLower(key), "x-codex-bengalfox-") {
				return "X-Codex-Bengalfox-"
			}
		}
		return ""
	}
	return "X-Codex-"
}

func passiveRoutingQuota(auth *Auth, models ...string) *RoutingQuotaSnapshot {
	if auth == nil || auth.Quota.ObservedAt.IsZero() {
		return nil
	}
	snapshot := &RoutingQuotaSnapshot{ObservedAt: auth.Quota.ObservedAt}
	switch strings.ToLower(auth.Provider) {
	case "codex":
		pool := codexRoutingQuotaPrefix(auth, models...)
		if pool == "" {
			return nil
		}
		snapshot = codexRoutingSnapshot(auth, pool)
	case "claude":
		for _, window := range claudeRoutingWindows {
			if observation, present, _ := claudeRoutingWindow(auth.Quota, window.name, window.seconds); present {
				snapshot.Windows = append(snapshot.Windows, observation)
			}
		}
	case "devin":
		for _, window := range []struct {
			name    string
			seconds int64
		}{{"daily", 86400}, {"weekly", 604800}} {
			prefix := window.name + "_quota_"
			reset, _ := time.Parse(time.RFC3339Nano, auth.Quota.Signals[prefix+"reset_at"])
			value, err := strconv.ParseFloat(strings.TrimSuffix(auth.Quota.Signals[prefix+"remaining_percent"], "%"), 64)
			var remaining *float64
			if err == nil {
				remaining = validRoutingFraction(value / 100)
			}
			if reset.IsZero() && remaining == nil {
				continue
			}
			snapshot.Windows = append(snapshot.Windows, RoutingQuotaWindow{Name: window.name, PeriodSeconds: window.seconds, ResetAt: reset, RemainingFraction: remaining})
		}
	default:
		return nil
	}
	if len(snapshot.Windows) == 0 && !snapshot.Denied {
		return nil
	}
	return snapshot
}

func freshRoutingSnapshot(s *RoutingQuotaSnapshot, now time.Time) bool {
	return s != nil && !s.ObservedAt.IsZero() && !s.ObservedAt.After(now) && now.Sub(s.ObservedAt) < routingQuotaMaxAge
}

// Native partial updates carry independent window/status freshness. Normalized
// plugin snapshots continue to use their common ObservedAt timestamp.
func freshRoutingSnapshotWindows(s *RoutingQuotaSnapshot, now time.Time, models ...string) *RoutingQuotaSnapshot {
	if s == nil {
		return nil
	}
	// Empty snapshots are intentional tombstones (for example after a reset).
	if len(s.Windows) == 0 && !s.Denied {
		if freshRoutingSnapshot(s, now) {
			return s
		}
		return nil
	}
	out := *s
	out.Windows = nil
	out.ObservedAt = time.Time{}
	deniedAt := s.deniedAt
	if deniedAt.IsZero() {
		deniedAt = s.ObservedAt
	}
	fresh := func(at time.Time) bool { return !at.IsZero() && !at.After(now) && now.Sub(at) < routingQuotaMaxAge }
	for _, w := range s.Windows {
		// A reset preceding a new denial cannot explain or resolve that denial.
		// Omit historical windows from both its basis and downstream blockers.
		if s.Denied && !w.ResetAt.IsZero() && !w.ResetAt.After(deniedAt) {
			continue
		}
		at := w.observedAt
		if at.IsZero() {
			at = s.ObservedAt
		}
		if fresh(at) {
			if !w.deniedAt.IsZero() && !fresh(w.deniedAt) {
				w.deniedAt = time.Time{}
			}
			out.Windows = append(out.Windows, w)
			if at.After(out.ObservedAt) {
				out.ObservedAt = at
			}
		}
	}
	if s.Denied {
		at := deniedAt
		out.Denied = fresh(at)
		// Resolve the denial against its original blocking windows before pruning.
		// Expiry must not turn a healthy surviving sibling into a blanket blocker.
		basis := *s
		basis.Windows = routingDenialBasisWindows(s, models...)
		if s.denialBasis != nil && s.denialBasis.ObservedAt.Equal(at) {
			basis.Windows = s.denialBasis.Windows
		}
		if blockers := routingBlockingWindows(&basis, models...); out.Denied && len(blockers) > 0 {
			out.Denied = false
			for _, w := range blockers {
				observed := w.observedAt
				if observed.IsZero() {
					observed = s.ObservedAt
				}
				if fresh(observed) && (w.ResetAt.IsZero() || w.ResetAt.After(now)) {
					if s.denialBasis != nil {
						// Carry native denial independently of current usage.
						out.Windows = append(out.Windows, RoutingQuotaWindow{Name: "denial", ResetAt: w.ResetAt, observedAt: observed, deniedAt: at, Models: w.Models})
						if at.After(out.ObservedAt) {
							out.ObservedAt = at
						}
					} else {
						out.Denied = true
					}
				}
			}
		}
		if out.Denied && s.denialBasis != nil {
			// A denial without a known original window keeps its own TTL even
			// if a later independent exhausted window has a shorter deadline.
			out.Windows = append(out.Windows, RoutingQuotaWindow{Name: "denial", observedAt: at, deniedAt: at})
			out.Denied = false
			if at.After(out.ObservedAt) {
				out.ObservedAt = at
			}
		}
		if out.Denied && at.After(out.ObservedAt) {
			out.ObservedAt = at
		}
	}
	out.denialBasis = nil
	if len(out.Windows) == 0 && !out.Denied {
		return nil
	}
	return &out
}

func routingSnapshotForAuth(auth *Auth, now time.Time, model ...string) *RoutingQuotaSnapshot {
	if auth == nil {
		return nil
	}
	var snapshot *RoutingQuotaSnapshot
	if normalized := verifiedNormalizedRoutingSnapshot(auth.Quota.Routing, now, model...); normalized != nil {
		snapshot = normalized
	}
	if passive := freshRoutingSnapshotWindows(passiveRoutingQuota(routingQuotaAuthForModel(auth, model...), model...), now, model...); freshRoutingSnapshot(passive, now) {
		snapshot = reconcileRoutingSources(snapshot, passive, model...)
	}
	return snapshot
}

func applicableRoutingWindows(s *RoutingQuotaSnapshot, models ...string) []RoutingQuotaWindow {
	if s == nil {
		return nil
	}
	model := ""
	if len(models) > 0 {
		model = canonicalModelKey(models[0])
	}
	windows := make([]RoutingQuotaWindow, 0, len(s.Windows))
	hasRecurring := false
	for _, w := range s.Windows {
		if len(w.Models) > 0 {
			matches := false
			for _, allowed := range w.Models {
				if model != "" && sameCanonicalModelKey(allowed, model) {
					matches = true
					break
				}
			}
			if !matches {
				continue
			}
		}
		windows = append(windows, w)
		hasRecurring = hasRecurring || recurringRoutingWindow(w)
	}
	if hasRecurring {
		filtered := windows[:0]
		for _, w := range windows {
			if recurringRoutingWindow(w) || !w.deniedAt.IsZero() || w.exhaustionOnly {
				filtered = append(filtered, w)
			}
		}
		windows = filtered
	}
	return windows
}

type routingResetChoice struct {
	at   time.Time
	rank int
}

func (c routingResetChoice) betterThan(other routingResetChoice) bool {
	return !c.at.IsZero() && (other.at.IsZero() || c.rank < other.rank || c.rank == other.rank && c.at.Before(other.at))
}
func (c routingResetChoice) equal(other routingResetChoice) bool {
	return c.rank == other.rank && c.at.Equal(other.at)
}

func routingResetForAuth(auth *Auth, now time.Time, model ...string) routingResetChoice {
	var choice routingResetChoice
	for _, w := range applicableRoutingWindows(routingSnapshotForAuth(auth, now, model...), model...) {
		if !w.ResetAt.After(now) {
			continue
		}
		rank := 2
		if w.PeriodSeconds == 604800 {
			rank = 1
		}
		candidate := routingResetChoice{at: w.ResetAt, rank: rank}
		if candidate.betterThan(choice) {
			choice = candidate
		}
	}
	return choice
}

// routingAbsoluteResetHeaders adds each derived header's source receipt to the
// caller's receipt snapshot as well, keeping the normalized fields co-temporal.
func routingAbsoluteResetHeaders(headers http.Header, received map[string]time.Time) http.Header {
	out := headers.Clone()
	for key := range headers {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "x-codex-") || !strings.HasSuffix(lower, "-reset-after-seconds") {
			continue
		}
		at := received[http.CanonicalHeaderKey(key)]
		if at.IsZero() {
			continue
		}
		seconds, err := strconv.ParseInt(headers.Get(key), 10, 64)
		if err != nil || seconds < 0 || seconds > 31*24*3600 {
			continue
		}
		absoluteKey := key[:len(key)-len("Reset-After-Seconds")] + "Reset-At"
		if absolute, err := strconv.ParseInt(headers.Get(absoluteKey), 10, 64); err == nil && absolute > 0 && !received[http.CanonicalHeaderKey(absoluteKey)].Before(at) {
			continue
		}
		reset := at.Add(time.Duration(seconds) * time.Second)
		epoch := reset.Unix()
		if reset.Nanosecond() > 0 {
			epoch++
		}
		out.Set(absoluteKey, strconv.FormatInt(epoch, 10))
		received[http.CanonicalHeaderKey(absoluteKey)] = at
	}
	return out
}

// Compare evidence against the competing observation, not wall-clock merge time.
// Completeness cannot give expired usage precedence over a fresh partial frame.
func routingEvidenceWithinAge(at, competing time.Time) bool {
	return !at.IsZero() && (at.After(competing) || competing.Sub(at) < routingQuotaMaxAge)
}

// A previously reset window cannot supersede a later partial observation, even
// while its receipt is still within the freshness lifetime.
func routingEvidenceWithinWindow(at, reset, competing time.Time) bool {
	if !routingEvidenceWithinAge(at, competing) {
		return false
	}
	if at.After(competing) {
		competing = at
	}
	return reset.IsZero() || reset.After(competing)
}

func codexRoutingSnapshot(auth *Auth, pool string) *RoutingQuotaSnapshot {
	snapshot := &RoutingQuotaSnapshot{ObservedAt: auth.Quota.ObservedAt}
	snapshot.Denied = strings.EqualFold(quotaSignal(auth, pool+"Allowed"), "false") || strings.EqualFold(quotaSignal(auth, pool+"Limit-Reached"), "true")
	snapshot.deniedAt = codexQuotaComponentAt(auth.Quota, pool)
	snapshot.denialBasis = auth.Quota.codexDenialBasis
	if auth.Quota.poolObservedAt[pool+"Denial-Recovered"].After(snapshot.deniedAt) {
		snapshot.Denied = false
	}
	for _, name := range []string{"Primary", "Secondary"} {
		prefix := pool + name + "-"
		minutes, errMinutes := strconv.ParseInt(quotaSignal(auth, prefix+"Window-Minutes"), 10, 64)
		period := int64(0)
		if errMinutes == nil && minutes > 0 && minutes <= 365*24*60 {
			period = minutes * 60
		}
		used, knownUsed := codexRoutingUsedPercent(auth.Quota, prefix)
		var remaining *float64
		if knownUsed {
			remaining = validRoutingFraction(1 - math.Min(used, 100)/100)
		}
		reset := codexWindowReset(auth, prefix)
		if period == 0 && remaining == nil && reset.IsZero() {
			continue
		}
		snapshot.Windows = append(snapshot.Windows, RoutingQuotaWindow{Name: name, PeriodSeconds: period, ResetAt: reset, RemainingFraction: remaining, observedAt: codexQuotaWindowAt(auth.Quota, prefix), exhaustionOnly: period == 0})
	}
	return snapshot
}
