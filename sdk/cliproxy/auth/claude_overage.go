package auth

import (
	"strconv"
	"strings"
	"time"
)

const (
	// maxClaudeOverageWindow is the longest Anthropic subscription window (7 days)
	// plus a small clock-skew allowance. A later reset is the overage billing
	// boundary, not the end of the exhausted window.
	maxClaudeOverageWindow = 7*24*time.Hour + time.Hour
	// claudeOverageRecheckInterval bounds an overage observation whose reset is
	// missing or implausible, so the credential is tried again instead of being
	// passed over indefinitely.
	claudeOverageRecheckInterval = time.Hour
)

// claudeOverageUntil reports when the extra-usage billing observed in q ends.
// Anthropic keeps answering 2xx once a subscription window is exhausted and
// bills the request as extra usage, so the response headers are the only sign.
// It returns the zero time when the last response was not billed that way.
func claudeOverageUntil(q QuotaState) time.Time {
	if !strings.EqualFold(strings.TrimSpace(q.Signals["Anthropic-Ratelimit-Unified-Overage-In-Use"]), "true") {
		return time.Time{}
	}
	if epoch, errParse := strconv.ParseInt(strings.TrimSpace(q.Signals["Anthropic-Ratelimit-Unified-Reset"]), 10, 64); errParse == nil {
		if reset := time.Unix(epoch, 0); reset.After(q.ObservedAt) && !reset.After(q.ObservedAt.Add(maxClaudeOverageWindow)) {
			return reset
		}
	}
	return q.ObservedAt.Add(claudeOverageRecheckInterval)
}

// claudeOverageUntilForModel reports when auth stops drawing extra usage for
// model. Overage is tracked per model because Anthropic scopes some windows to
// a model family: one model can be exhausted while the others are not.
func claudeOverageUntilForModel(auth *Auth, model string) time.Time {
	state := existingModelState(auth, model)
	if state == nil {
		return time.Time{}
	}
	return claudeOverageUntil(state.Quota)
}

// authsWithoutClaudeOverage drops the credentials drawing extra usage for their
// model. Overage is a preference, never an exclusion: when every credential is
// drawing extra usage, auths is returned unchanged.
func authsWithoutClaudeOverage(auths []*Auth, modelForAuth func(*Auth) string, now time.Time) []*Auth {
	preferred := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if !claudeOverageUntilForModel(candidate, modelForAuth(candidate)).After(now) {
			preferred = append(preferred, candidate)
		}
	}
	if len(preferred) == 0 {
		return auths
	}
	return preferred
}
