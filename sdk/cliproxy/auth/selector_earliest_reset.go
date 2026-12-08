package auth

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// EarliestResetSelector spends the earliest known weekly Codex quota first.
// Explicit priority tiers, transport preferences and session affinity still apply.
// Equal or unknown reset times use round-robin rather than starving a credential.
type EarliestResetSelector struct {
	roundRobin RoundRobinSelector
}

// Keep observations across two failed probes without expiring them between polls.
const routingQuotaMaxAge = 3 * routingQuotaRefreshInterval

func usesEarliestReset(selector Selector) bool {
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		selector = affinity.fallback
	}
	_, ok := selector.(*EarliestResetSelector)
	return ok
}

func (s *EarliestResetSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	quotaModel := model
	if ctx != nil {
		if routeModel, ok := ctx.Value(routingQuotaModelKey{}).(string); ok {
			quotaModel = routeModel
		}
	}
	available, err := getSelectorAvailableAuths(ctx, filterRoutingQuotaAuths(auths, now, quotaModel), provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	var earliest time.Time
	for _, candidate := range available {
		if reset := weeklyRoutingReset(candidate, now, quotaModel); !reset.IsZero() && (earliest.IsZero() || reset.Before(earliest)) {
			earliest = reset
		}
	}
	if !earliest.IsZero() {
		matched := make([]*Auth, 0, len(available))
		for _, candidate := range available {
			if weeklyRoutingReset(candidate, now, quotaModel).Equal(earliest) {
				matched = append(matched, candidate)
			}
		}
		available = matched
	}
	return s.roundRobin.Pick(ctx, provider, model, opts, available)
}

func hasFreshRoutingQuota(auth *Auth, now time.Time) bool {
	return auth != nil && strings.EqualFold(auth.Provider, "codex") && !auth.Quota.ObservedAt.IsZero() &&
		!auth.Quota.ObservedAt.After(now) && now.Sub(auth.Quota.ObservedAt) < routingQuotaMaxAge
}

func quotaSignal(auth *Auth, key string) string {
	return auth.Quota.Signals[http.CanonicalHeaderKey(key)]
}

func codexWindowReset(auth *Auth, prefix string) time.Time {
	if seconds, err := strconv.ParseInt(quotaSignal(auth, prefix+"Reset-At"), 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0)
	}
	if seconds, err := strconv.ParseInt(quotaSignal(auth, prefix+"Reset-After-Seconds"), 10, 64); err == nil && seconds >= 0 && seconds <= 31*24*60*60 {
		return auth.Quota.ObservedAt.Add(time.Duration(seconds) * time.Second)
	}
	return time.Time{}
}

func weeklyRoutingReset(auth *Auth, now time.Time, model ...string) time.Time {
	auth = routingQuotaAuthForModel(auth, model...)
	if !hasFreshRoutingQuota(auth, now) {
		return time.Time{}
	}
	var earliest time.Time
	for _, window := range []string{"Primary", "Secondary"} {
		prefix := "X-Codex-" + window + "-"
		minutes, err := strconv.ParseInt(quotaSignal(auth, prefix+"Window-Minutes"), 10, 64)
		if err != nil || minutes != 7*24*60 {
			continue
		}
		reset := codexWindowReset(auth, prefix)
		if reset.After(now) && (earliest.IsZero() || reset.Before(earliest)) {
			earliest = reset
		}
	}
	return earliest
}

// routingQuotaExhausted is strategy-local. Passive observations never change
// cooldown state, and an expired window must not keep an account excluded.
func routingQuotaExhausted(auth *Auth, now time.Time, model ...string) bool {
	auth = routingQuotaAuthForModel(auth, model...)
	if !hasFreshRoutingQuota(auth, now) {
		return false
	}
	hasExpiredWindow := false
	for _, window := range []string{"Primary", "Secondary"} {
		prefix := "X-Codex-" + window + "-"
		used, err := strconv.ParseFloat(quotaSignal(auth, prefix+"Used-Percent"), 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 100 {
			continue
		}
		reset := codexWindowReset(auth, prefix)
		if reset.IsZero() || reset.After(now) {
			return true
		}
		hasExpiredWindow = true
	}
	return !hasExpiredWindow && (strings.EqualFold(quotaSignal(auth, "X-Codex-Allowed"), "false") || strings.EqualFold(quotaSignal(auth, "X-Codex-Limit-Reached"), "true"))
}

func filterRoutingQuotaAuths(auths []*Auth, now time.Time, model ...string) []*Auth {
	filtered := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if !routingQuotaExhausted(candidate, now, model...) {
			filtered = append(filtered, candidate)
		}
	}
	return filtered
}

func routingQuotaPredicate(predicate func(*scheduledAuth) bool, strategy schedulerStrategy, now time.Time, model string) func(*scheduledAuth) bool {
	if strategy != schedulerStrategyEarliestReset {
		return predicate
	}
	return func(entry *scheduledAuth) bool {
		return predicate(entry) && !routingQuotaExhausted(entry.auth, now, model)
	}
}

func (v *readyView) pickEarliestReset(predicate func(*scheduledAuth) bool, now time.Time, model string) *scheduledAuth {
	var earliest time.Time
	for _, entry := range v.flat {
		if !predicate(entry) {
			continue
		}
		if reset := weeklyRoutingReset(entry.auth, now, model); !reset.IsZero() && (earliest.IsZero() || reset.Before(earliest)) {
			earliest = reset
		}
	}
	if earliest.IsZero() {
		return v.pickRoundRobin(predicate)
	}
	return v.pickRoundRobin(func(entry *scheduledAuth) bool {
		return predicate(entry) && weeklyRoutingReset(entry.auth, now, model).Equal(earliest)
	})
}

// routingQuotaModelKey retains the route when built-in selectors receive an empty
// availability model after the manager has already resolved aliases/cooldowns.
type routingQuotaModelKey struct{}

func routingQuotaAuthForModel(auth *Auth, models ...string) *Auth {
	if auth == nil || auth.Quota.observationModel == "" {
		return auth
	}
	model := ""
	if len(models) > 0 {
		model = canonicalModelKey(models[0])
	}
	if model == "" {
		return nil
	}
	if sameCanonicalModelKey(model, auth.Quota.observationModel) || (auth.Quota.observationRouteModel != "" && sameCanonicalModelKey(model, auth.Quota.observationRouteModel)) {
		return auth
	}
	// A sibling may have its own observation from a different active-limit pool.
	for name, state := range auth.ModelStates {
		if state != nil && sameCanonicalModelKey(name, model) {
			copyAuth := *auth
			copyAuth.Quota = state.Quota
			return &copyAuth
		}
	}
	return nil
}
