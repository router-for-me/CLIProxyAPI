package auth

import (
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	resetFreshness  = 45 * time.Minute
	weekSeconds     = 7 * 24 * 3600
	maxResetWindows = 128
	maxResetSamples = 512
)

// Windows are immutable after publication. A receipt can contain just a
// counter, just a calendar correction, or an explicit provider decision.
type resetWindow struct {
	plugin, allowed                     bool
	probeStarted                        time.Time // Only for the per-model verification barrier.
	Name                                string    `json:"name"`
	Period                              int64     `json:"period_seconds,omitempty"`
	Reset                               time.Time `json:"reset_at,omitzero"`
	Left                                *float64  `json:"remaining_fraction,omitempty"`
	Pool                                string    `json:"pool,omitempty"`
	Model                               string    `json:"model,omitempty"`
	policy                              int       // -1 denied, +1 explicitly allowed
	usedAt, resetAt, periodAt, policyAt time.Time
}

type resetSample struct {
	model   string // Original route, independent of the current cooling scope.
	at      time.Time
	windows []resetWindow
	success bool
}

type resetBook struct {
	Observed time.Time     `json:"observed_at"`
	Windows  []resetWindow `json:"windows,omitempty"`
	history  []resetSample
	baseline []resetWindow
	through  time.Time // Last receipt folded into the current scope.
	floor    time.Time // Manual reset or change of owner.
	verified map[string]time.Time
}

// A native scope change must not drop the independent plugin snapshot.
func (b *resetBook) pluginBaseline() *resetBook {
	if b == nil {
		return &resetBook{}
	}
	next := &resetBook{verified: b.verified, floor: b.floor}
	for _, w := range b.Windows {
		if w.plugin {
			next.Windows = append(next.Windows, w)
			next.Observed = w.usedAt
		}
	}
	next.baseline = next.Windows
	return next
}

func parseDeadline(s string) time.Time {
	s = strings.TrimSpace(s)
	if v, err := strconv.ParseFloat(s, 64); err == nil && v > 0 && v < 253402300800 {
		sec, frac := math.Modf(v)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC()
	}
	if v, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return v
	}
	t, _ := http.ParseTime(s)
	return t
}

func fraction(v float64) *float64 {
	if v >= 0 && v <= 1 {
		return &v
	}
	return nil
}

func poolName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.Contains(name, "spark") || strings.Contains(name, "bengalfox") {
		return "spark"
	}
	return name
}

func nativeWindows(provider string, signals map[string]string, at time.Time) []resetWindow {
	var out []resetWindow
	add := func(w resetWindow) {
		if w.Left != nil || w.allowed || !w.Reset.IsZero() || w.policy != 0 || w.Period > 0 && provider == "codex" {
			out = append(out, w)
		}
	}
	switch provider {
	case "codex":
		prefixes := map[string]bool{}
		for k := range signals {
			for _, suffix := range []string{"-Primary-", "-Secondary-", "-Allowed", "-Limit-Reached"} {
				if prefix, _, ok := strings.Cut(k, suffix); ok && strings.HasPrefix(prefix, "X-Codex") {
					prefixes[prefix+"-"] = true
				}
			}
		}
		for prefix := range prefixes {
			pool := signals[prefix+"Limit-Name"]
			if prefix == "X-Codex-" {
				pool = "" // The main namespace can omit its display name on partial updates.
			} else if pool == "" {
				pool = strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(prefix, "X-Codex-"), "-"), "Additional-")
			}
			pool = poolName(pool)
			allowed, reached := strings.ToLower(signals[prefix+"Allowed"]), strings.ToLower(signals[prefix+"Limit-Reached"])
			policy := 0
			if allowed == "false" || reached == "true" {
				policy = -1
			} else if allowed == "true" || reached == "false" {
				policy = 1
			}
			for _, name := range []string{"Primary", "Secondary"} {
				p := prefix + name + "-"
				w := resetWindow{Name: name, Pool: pool, Reset: parseDeadline(signals[p+"Reset-At"])}
				if n, err := strconv.ParseInt(signals[p+"Window-Minutes"], 10, 32); err == nil && n > 0 {
					w.Period = n * 60
				}
				if n, err := strconv.ParseInt(signals[p+"Reset-After-Seconds"], 10, 32); w.Reset.IsZero() && err == nil && n >= 0 && n <= 31*86400 {
					w.Reset = at.Add(time.Duration(n) * time.Second)
				}
				if n, err := strconv.ParseFloat(signals[p+"Used-Percent"], 64); err == nil && n >= 0 && !math.IsInf(n, 0) {
					w.Left = fraction(max(0, 1-n/100))
				}
				add(w)
			}
			if policy != 0 {
				add(resetWindow{Name: "policy", Pool: pool, policy: policy})
			}
		}
	case "claude":
		for name, period := range map[string]int64{"5h": 18000, "7d": weekSeconds} {
			p := "Anthropic-Ratelimit-Unified-" + name + "-"
			w := resetWindow{Name: name, Period: period, Reset: parseDeadline(signals[p+"Reset"])}
			if n, err := strconv.ParseFloat(signals[p+"Utilization"], 64); err == nil && n >= 0 && !math.IsInf(n, 0) {
				w.Left = fraction(max(0, 1-n))
			}
			switch strings.ToLower(signals[p+"Status"]) {
			case "rejected":
				w.Left = fraction(0)
			case "allowed", "allowed_warning":
				w.allowed = true // An explicit grant applies only to this window, even at 100% usage.
			}
			add(w)
		}
	case "devin":
		for name, period := range map[string]int64{"daily": 86400, "weekly": weekSeconds} {
			p := name + "_quota_"
			w := resetWindow{Name: name, Period: period, Reset: parseDeadline(signals[p+"reset_at"])}
			if n, err := strconv.ParseFloat(strings.TrimSuffix(signals[p+"remaining_percent"], "%"), 64); err == nil {
				w.Left = fraction(n / 100)
			}
			add(w)
		}
	}
	return out
}

func pluginWindows(q pluginapi.QuotaFetchResponse) []resetWindow {
	var recurring, other []resetWindow
	for _, g := range q.Groups {
		for _, b := range g.Buckets {
			w := resetWindow{plugin: true, Name: b.Window, Left: fraction(b.RemainingFraction), Reset: parseDeadline(b.ResetTime)}
			if w.Left == nil {
				continue
			}
			if ms := q.ServerTimeOffsetMs; !w.Reset.IsZero() && ms >= -604800000 && ms <= 604800000 {
				w.Reset = w.Reset.Add(-time.Duration(ms) * time.Millisecond)
			}
			name := strings.ToLower(strings.TrimSpace(b.Window))
			switch name {
			case "week", "weekly", "1w", "7 days", "7days", "7-day", "1 week":
				w.Period = weekSeconds
			case "daily", "day", "24 hours":
				w.Period = 86400
			default:
				if n, err := strconv.Atoi(strings.TrimSuffix(name, "d")); strings.HasSuffix(name, "d") && err == nil && n > 0 && n <= 365 {
					w.Period = int64(n) * 86400
				} else if d, err := time.ParseDuration(strings.ReplaceAll(name, " ", "")); err == nil && d > 0 {
					w.Period = int64(d / time.Second)
				}
			}
			if w.Period > 0 || name == "month" || name == "monthly" {
				recurring = append(recurring, w)
			} else if !w.Reset.IsZero() {
				other = append(other, w)
			}
		}
	}
	if len(recurring) > 0 {
		return recurring
	}
	return other
}

// Replay only when a response arrives out of order. An ordinary update
// folds into the published view without replaying previous requests.
func (a *Auth) recordReset(s resetSample) {
	if len(s.windows) == 0 || !s.at.After(a.QuotaResetAt) {
		return
	}
	var next resetBook
	if a.resets != nil {
		next = *a.resets
	}
	if !s.at.After(next.floor) || s.at.Before(next.Observed.Add(-2*resetFreshness)) {
		return
	}
	next.Observed = laterTime(next.Observed, s.at)
	if len(next.history) >= maxResetSamples {
		next.history = compactResetHistory(next.history)
		if len(next.history) == maxResetSamples {
			// A full buffer of distinct updates still needs a starting
			// state for replay. Fold only the receipt being evicted.
			oldest := next.history[0]
			base := resetBook{Windows: slices.Clone(next.baseline), verified: next.verified}
			base.apply(oldest)
			next.baseline, next.through = base.Windows, oldest.at
			next.history = next.history[1:]
		}
	}
	if s.at.Before(next.through) {
		return
	}
	// Tied timestamps retain publication order, including during replay.
	i := sort.Search(len(next.history), func(i int) bool { return next.history[i].at.After(s.at) })
	if i == len(next.history) {
		// The backing array can be shared by reader snapshots, never their visible elements.
		next.history = append(next.history, s)
		next.Windows = slices.Clone(next.Windows)
		next.apply(s)
	} else {
		next.history = slices.Insert(slices.Clone(next.history), i, s)
		next.Windows = slices.Clone(next.baseline)
		for _, frame := range next.history {
			next.apply(frame)
		}
	}
	a.resets = &next
}

// Keep the edges of repeated updates. Dropping whole receipts based on
// surviving windows can undo a recovery or an expiry in another window.
func compactResetHistory(history []resetSample) []resetSample {
	same := func(a, b resetSample) bool {
		return a.model == b.model && a.success == b.success && slices.EqualFunc(a.windows, b.windows, func(x, y resetWindow) bool {
			if x.Left != nil && y.Left != nil && (*x.Left == 0) == (*y.Left == 0) {
				x.Left, y.Left = nil, nil
			}
			return x == y
		})
	}
	out := make([]resetSample, 0, maxResetSamples)
	for i, frame := range history {
		if i > 0 && i+1 < len(history) {
			prev, next := out[len(out)-1], history[i+1]
			if next.at.Sub(prev.at) < resetFreshness && same(prev, frame) && same(frame, next) {
				continue
			}
		}
		out = append(out, frame)
	}
	if len(out) == len(history) {
		return history
	}
	return out
}

func (b *resetBook) apply(s resetSample) {
	at := s.at
	// Plugin polls replace the whole plugin snapshot. Bucket positions and
	// display names are not stable identifiers across polls.
	replacePlugin := len(s.windows) > 0 && s.windows[0].plugin
	b.Windows = slices.DeleteFunc(b.Windows, func(w resetWindow) bool {
		return replacePlugin && w.plugin || !w.Reset.IsZero() && !w.Reset.After(at) || at.Sub(latestWindowTime(w)) > resetFreshness
	})
	if replacePlugin {
		for _, w := range s.windows[:min(len(s.windows), maxResetWindows-len(b.Windows))] {
			w.usedAt = at
			b.Windows = append(b.Windows, w)
		}
		return
	}
	for _, w := range s.windows {
		if w.Model != "" && !at.After(b.verified[w.Model]) {
			continue
		}
		if w.policy != 0 {
			b.applyPolicy(w, at)
			continue
		}
		i := slices.IndexFunc(b.Windows, func(x resetWindow) bool {
			return x.policy == 0 && x.Name == w.Name && x.sameScope(w)
		})
		if i < 0 {
			if len(b.Windows) >= maxResetWindows {
				continue
			}
			b.Windows = append(b.Windows, w)
			i = len(b.Windows) - 1
		}
		dst := &b.Windows[i]
		// An older poll can fill a missing deadline, never rewind the window.
		if dst.newerThanProbe(w, dst.usedAt) {
			if dst.Reset.IsZero() && w.Reset.After(dst.usedAt) {
				dst.Reset, dst.resetAt = w.Reset, at
			}
			continue
		}
		if w.Period > 0 && dst.Period > 0 && w.Period != dst.Period {
			*dst = w
		}
		if at.Sub(dst.resetAt) >= resetFreshness && at.Sub(dst.usedAt) >= resetFreshness {
			dst.Reset = time.Time{}
		}
		if at.Sub(dst.periodAt) >= resetFreshness && at.Sub(dst.usedAt) >= resetFreshness {
			dst.Period = 0
		}
		if w.Period > 0 {
			dst.Period = w.Period
			dst.periodAt = at
		}
		if !w.Reset.IsZero() && (w.probeStarted.IsZero() || !dst.resetAt.After(w.probeStarted)) {
			dst.Reset = w.Reset
			dst.resetAt = at
			if w.Left == nil && !w.allowed {
				// A correction predating the last counter cannot release it.
				if !w.Reset.After(dst.usedAt) {
					dst.Reset = time.Time{}
				}
				for j, x := range b.Windows {
					if x.policy != 0 && x.sameScope(w) && x.Name == w.Name && w.Reset.After(x.policyAt) {
						b.Windows[j].Reset = w.Reset
					}
				}
			}
		}
		if w.Left != nil || w.allowed {
			dst.Left, dst.allowed = w.Left, w.allowed
			dst.usedAt, dst.probeStarted = at, w.probeStarted
		}
	}
	if s.success {
		b.Windows = slices.DeleteFunc(b.Windows, func(w resetWindow) bool {
			return w.policy < 0 && at.After(w.policyAt) && b.recovered(w, at)
		})
	}
}

func (w resetWindow) newerThanProbe(probe resetWindow, at time.Time) bool {
	return !probe.probeStarted.IsZero() && w.probeStarted.IsZero() && at.After(probe.probeStarted)
}

func (w resetWindow) sameScope(x resetWindow) bool {
	return x.plugin == w.plugin && x.Model == w.Model && x.Pool == w.Pool
}

// Only a successful observation with current, positive counters across
// the pool can retire an explicit denial early.
func (b *resetBook) recovered(w resetWindow, at time.Time) bool {
	updated := false
	for _, x := range b.Windows {
		if x.policy != 0 || !x.sameScope(w) {
			continue
		}
		if x.Left == nil || *x.Left == 0 || at.Sub(x.usedAt) >= resetFreshness {
			return false
		}
		updated = updated || x.usedAt.Equal(at)
	}
	return updated
}

// Bind the decision once to the windows that explain it. Later counters
// have independent lifetimes. Only calendar corrections move these anchors.
func (b *resetBook) applyPolicy(w resetWindow, at time.Time) {
	if !w.probeStarted.IsZero() && slices.ContainsFunc(b.Windows, func(x resetWindow) bool {
		return x.policy != 0 && x.sameScope(w) && x.newerThanProbe(w, x.policyAt)
	}) {
		return
	}
	b.Windows = slices.DeleteFunc(b.Windows, func(x resetWindow) bool { return x.policy != 0 && x.sameScope(w) })
	w.policyAt = at
	start, best := len(b.Windows), 3
	for _, x := range b.Windows {
		if !x.sameScope(w) || x.Name != "Primary" && x.Name != "Secondary" {
			continue
		}
		tier := 2
		if x.Left == nil || at.Sub(x.usedAt) >= resetFreshness {
			tier = 1
		} else if *x.Left == 0 {
			tier = 0
		}
		if tier < best {
			b.Windows = b.Windows[:start]
			best = tier
		}
		if tier == best && len(b.Windows) < maxResetWindows {
			w.Name, w.Reset = x.Name, x.Reset
			b.Windows = append(b.Windows, w)
		}
	}
	if len(b.Windows) == start && start < maxResetWindows {
		b.Windows = append(b.Windows, w)
	}
}

func latestWindowTime(w resetWindow) time.Time {
	return laterTime(laterTime(w.usedAt, w.policyAt), laterTime(w.resetAt, w.periodAt))
}

type resetChoice struct {
	deadline, blockedUntil time.Time
	weekly                 bool
}

func (c resetChoice) compare(o resetChoice) int {
	switch {
	case c.weekly != o.weekly:
		if c.weekly {
			return -1
		}
		return 1
	case c.deadline.IsZero() != o.deadline.IsZero():
		if c.deadline.IsZero() {
			return 1
		}
		return -1
	default:
		return c.deadline.Compare(o.deadline)
	}
}
