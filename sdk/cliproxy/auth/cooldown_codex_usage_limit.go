package auth

import (
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	// codexUsageLimitMinCooldown keeps short cooldowns retryable: a client that
	// waits a few minutes loses less than one that stops and needs a resume.
	codexUsageLimitMinCooldown = 5 * time.Minute

	// codexUsageLimitSignal is the cooldownSignals key of a cooldown recorded from
	// an upstream usage_limit_reached refusal. Its value is the plan type the
	// refusal reported, or empty.
	codexUsageLimitSignal = "usage_limit_reached"
)

// cooldownSignalsForResult returns the evidence to keep with the quota cooldown
// that result records: Claude's rejected headers or Codex's usage limit.
func cooldownSignalsForResult(result Result, headers http.Header) map[string]string {
	if signals := rejectedClaudeSignalsForCooldown(result.Provider, headers); len(signals) > 0 {
		return signals
	}
	if result.Error == nil {
		return nil
	}
	raw := result.Error.Message
	if idx := strings.Index(raw, "{"); idx > 0 {
		raw = raw[idx:]
	}
	if ojson.Valid(raw) {
		parsed := ojson.Parse(raw)
		for _, node := range []ojson.Result{parsed.Get("error"), parsed, parsed.Get("body.error"), parsed.Get("response.error")} {
			if node.IsObject() && (isCodexUsageLimit(node.Get("type").String()) || isCodexUsageLimit(node.Get("code").String())) {
				return codexUsageLimitSignals(map[string]string{codexUsageLimitSignal: node.Get("plan_type").String()})
			}
		}
	}
	if isCodexUsageLimit(result.Error.Code) {
		return map[string]string{codexUsageLimitSignal: ""}
	}
	return nil
}

// isCodexUsageLimit reports whether an error type or code names Codex's usage limit.
func isCodexUsageLimit(classification string) bool {
	return strings.EqualFold(strings.TrimSpace(classification), codexUsageLimitSignal)
}

// codexUsageLimitSignals returns only the bounded usage-limit evidence in signals.
func codexUsageLimitSignals(signals map[string]string) map[string]string {
	planType, limited := signals[codexUsageLimitSignal]
	if !limited {
		return nil
	}
	planType = strings.TrimSpace(planType)
	if !validQuotaSignalValue(planType) {
		planType = ""
	}
	return map[string]string{codexUsageLimitSignal: planType}
}

// persistedCooldownSignals returns the evidence of a live quota that may cross the
// cooldown store. Claude's is kept only while the quota governs the cooldown. Codex's
// is kept even when a longer block masks the quota: readers compare deadlines, and the
// quota governs again once that block is cleared.
func persistedCooldownSignals(signals map[string]string, governs bool) map[string]string {
	if governs {
		if claudeSignals := sanitizePersistedClaudeCooldownSignals(signals); len(claudeSignals) > 0 {
			return claudeSignals
		}
	}
	return codexUsageLimitSignals(signals)
}

// codexUsageLimitSignalsUntil returns the usage-limit evidence of the quota layer
// that keeps auth blocked for model until the given deadline.
func codexUsageLimitSignalsUntil(auth *Auth, model string, until time.Time) map[string]string {
	var layers []QuotaState
	// Unless the whole credential is out of quota, auth.Quota only aggregates its model states.
	if auth.Quota.Reason == "credential_quota" || len(auth.ModelStates) == 0 {
		layers = append(layers, auth.Quota)
	}
	if state := existingModelState(auth, model); state != nil {
		layers = append(layers, state.Quota)
		if state.credentialQuotaShadow != nil {
			layers = append(layers, state.credentialQuotaShadow.Quota)
		}
	}
	for _, quota := range layers {
		if signals := codexUsageLimitSignals(quota.cooldownSignals); signals != nil && quota.NextRecoverAt.Equal(until) {
			return signals
		}
	}
	return nil
}

// setCodexUsageLimitFields adds what the Codex CLI needs to recognise a usage
// limit and report its reset: the body's type and resets_at.
func (e *modelCooldownError) setCodexUsageLimitFields(doc *ojson.Doc) {
	planType, limited := e.claudeSignals[codexUsageLimitSignal]
	if !limited || e.resetIn < codexUsageLimitMinCooldown {
		return
	}
	_ = doc.Set("error.type", "usage_limit_reached")
	_ = doc.Set("error.resets_at", poolCooldownDeadlineUnixSeconds(e.resetAt))
	_ = doc.Set("error.resets_in_seconds", e.resetSeconds())
	if planType != "" {
		_ = doc.Set("error.plan_type", planType)
	}
}
