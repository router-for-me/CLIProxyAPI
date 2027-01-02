package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"

	"github.com/gin-gonic/gin"
)

const (
	claudeTokenCountingBeta          = "token-counting-2024-11-01"
	claudeFastModeBeta               = "fast-mode-2026-02-01"
	claudeOAuthBeta                  = "oauth-2025-04-20"
	claudeCodeBeta                   = "claude-code-20250219"
	claudeContext1MBeta              = "context-1m-2025-08-07"
	claudeMidConvSystemBeta          = "mid-conversation-system-2026-04-07"
	claudePerTurnControlBeta         = "per-turn-control-2026-07-01"
	claudePerTurnTimingBeta          = "timing-2026-09-09"
	claudeMidConvToolChangesBeta     = "mid-conversation-tool-changes-2026-07-01"
	claudeInlineToolsBeta            = "inline-tools-2026-09-15"
	claudeMidConvSystemClearAtBeta   = "mid-conversation-system-clear-at-2026-08-21"
	claudeDangerousToolUseBeta       = "dangerous-tool-use-2026-09-03"
	claudeAdvisorToolBeta            = "advisor-tool-2026-03-01"
	claudeAdvancedToolUseBeta        = "advanced-tool-use-2025-11-20"
	claudeToolProvenanceBeta         = "tool-provenance-2026-10-26"
	claudeEffortBeta                 = "effort-2025-11-24"
	claudeServerSideFallbackBeta     = "server-side-fallback-2026-06-01"
	claudeFallbackCreditBeta         = "fallback-credit-2026-06-01"
	claudeStructuredOutputsBeta      = "structured-outputs-2025-12-15"
	claudeThinkingDisplayUpdatesBeta = "thinking-display-updates-2026-08-18"
	claudeThinkingBindingBeta        = "thinking-binding-controls-2026-08-01"
	claudeThinkingResumptionBeta     = "thinking-resumption-2026-07-17"
	claudeExtendedCacheTTLBeta       = "extended-cache-ttl-2025-04-11"
	claudePromptCachingEvictBeta     = "prompt-caching-evict-2026-05-12"
	claudeCacheDiagnosisBeta         = "cache-diagnosis-2026-04-07"
	claudeRedactThinkingBeta         = "redact-thinking-2026-02-12"
	claudeAFKModeBeta                = "afk-mode-2026-01-31"
	claudeThinkingTokenCountBeta     = "thinking-token-count-2026-05-13"
	claudeMessageThreadsBeta         = "message-threads-2026-08-12"
)

// claudeCodeCLIConstantBetas are the betas Claude Code sends on every
// /v1/messages request from the "cli" entrypoint, in wire order, excluding the
// leading claude-code-20250219.
//
// redact-thinking-2026-02-12 is emitted for cc_entrypoint=cli and omitted for
// cc_entrypoint=sdk-cli. It is also dropped for requests that carry
// thinking.display, see claudeThinkingDisplaySetFromSummary.
var claudeCodeCLIConstantBetas = []string{
	"interleaved-thinking-2025-05-14",
	claudeRedactThinkingBeta,
	"context-management-2025-06-27",
	"prompt-caching-scope-2026-01-05",
}

// claudeCodeTrailingBetas are caller-supplied betas that real Claude Code emits
// after effort-2025-11-24, in that relative order. They are forwarded when the
// caller asks for them and dropped otherwise.
var claudeCodeTrailingBetas = []string{
	claudeServerSideFallbackBeta,
	claudeFallbackCreditBeta,
	claudeStructuredOutputsBeta,
}

// claudeManagedBetaSet holds every beta the proxy itself assembles or gates.
// Caller betas outside this set are unknown to the pinned Claude Code profile —
// newer client releases ship betas past it — and are forwarded verbatim so
// their features keep working (#5738).
var claudeManagedBetaSet = func() map[string]bool {
	managed := []string{
		claudeTokenCountingBeta,
		claudeFastModeBeta,
		claudeOAuthBeta,
		claudeCodeBeta,
		claudeContext1MBeta,
		claudeMidConvSystemBeta,
		claudePerTurnControlBeta,
		claudePerTurnTimingBeta,
		claudeMidConvToolChangesBeta,
		claudeInlineToolsBeta,
		claudeMidConvSystemClearAtBeta,
		claudeDangerousToolUseBeta,
		claudeAdvisorToolBeta,
		claudeAdvancedToolUseBeta,
		claudeToolProvenanceBeta,
		claudeEffortBeta,
		claudeServerSideFallbackBeta,
		claudeFallbackCreditBeta,
		claudeStructuredOutputsBeta,
		claudeThinkingDisplayUpdatesBeta,
		claudeThinkingBindingBeta,
		claudeThinkingResumptionBeta,
		claudeExtendedCacheTTLBeta,
		claudePromptCachingEvictBeta,
		claudeCacheDiagnosisBeta,
		claudeRedactThinkingBeta,
		claudeAFKModeBeta,
		claudeThinkingTokenCountBeta,
		claudeMessageThreadsBeta,
	}
	managed = append(managed, claudeCodeCLIConstantBetas...)
	managed = append(managed, claudeCodeTrailingBetas...)
	set := make(map[string]bool, len(managed))
	for _, beta := range managed {
		set[beta] = true
	}
	return set
}()

func isManagedClaudeBeta(beta string) bool {
	return claudeManagedBetaSet[strings.TrimSpace(beta)]
}

// claudeCodeCLIBetas assembles the Anthropic-Beta baseline the way Claude Code
// 2.1.351 does: the list is per-request, not a fixed string. requested holds the
// betas the caller asked for, which decide the capability flags below.
//
// Verified against api.anthropic.com with native 2.1.258 captures on interactive,
// non-interactive, subagent, and multi-model paths (Sonnet, Opus, Fable, Haiku).
// Claude Code 2.1.351 (measured 2026-11-09 on cli and sdk-cli entrypoints for
// Fable 5.2, Fable 5.1, Opus 5.5, Sonnet 5.5, Haiku 5.5 and the Haiku 4.5 quota
// probe) no longer sends mid-conversation-system even with role=system turns,
// moves thinking-token-count behind advisor-tool, sends effort ahead of
// dangerous-tool-use, and adds message-threads for bodies carrying thread.
// Feature-gated betas are emitted only for the model capability or body shape
// that actually sends them, in the same relative order:
//
//	 1 claude-code-20250219              after prompt-caching-scope on Haiku 5.5; never on quota probes
//	 2 oauth-2025-04-20                  OAuth credentials only
//	 3 context-1m-2025-08-07             [1m] model variants only
//	 4 interleaved-thinking-2025-05-14
//	 5 redact-thinking-2026-02-12        cli entrypoint, no thinking.display
//	 6 context-management-2025-06-27
//	 7 prompt-caching-scope-2026-01-05
//	 8 mid-conversation-system-2026-04-07  requested only, on models accepting a role=system turn
//	 9 per-turn-control-2026-07-01        per-turn-control models, or requested
//	10 timing-2026-09-09                  per-turn timing body, or requested
//	11 mid-conversation-tool-changes-2026-07-01  models accepting a role=system turn, except Sonnet 5
//	12 inline-tools-2026-09-15            inline tool_addition blocks, or requested
//	13 advisor-tool-2026-03-01            requests declaring advisor tools or requesting advisor beta
//	13b tool-provenance-2026-10-26        every non-probe/helper request, or requested
//	14 thinking-token-count-2026-05-13    every request except quota probes
//	15 advanced-tool-use-2025-11-20       requests using tool search or another advanced tool-use feature
//	16 mid-conversation-system-clear-at-2026-08-21  progress-display models, messages with clear_at, or requested
//	17 effort-2025-11-24                  effort-supporting models with active thinking
//	18 dangerous-tool-use-2026-09-03      safeguards body, or requested
//	19 server-side-fallback-2026-06-01    requests with fallbacks or requested
//	20 fallback-credit-2026-06-01         requests with fallback tokens, fallbacks, or requested
//	21 structured-outputs-2025-12-15      structured output requests
//	22 thinking-binding-controls-2026-08-01  thinking.block_binding, adaptive progress-display models, or requested
//	23 thinking-display-updates-2026-08-18 requests with thinking.display=updates
//	24 thinking-resumption-2026-07-17     requested only; the flag defaults off
//	25 fast-mode-2026-02-01               speed:fast requests only
//	26 afk-mode-2026-01-31                auto-mode sessions, forwarded when the caller sends it
//	27 extended-cache-ttl-2025-04-11      OAuth credentials (omitted on subagent & probe)
//	28 prompt-caching-evict-2026-05-12    evict_on_complete, or requested
//	29 cache-diagnosis-2026-04-07         requests with diagnostics only
//	30 message-threads-2026-08-12         requests with a thread object, or requested
//
// An empty body keeps the optimistic role=system default, matching the cloaking
// policy for unknown and future model IDs.
func claudeCodeCLIBetas(body []byte, requested map[string]bool, oauthToken bool) string {
	return claudeCodeCLIBetasForEntrypoint(body, requested, oauthToken, config.ClaudeCloakEntrypointCLI)
}

func claudeCodeCLIBetasForEntrypoint(body []byte, requested map[string]bool, oauthToken bool, entrypoint string) string {
	summary := helps.ParseClaudeRequestBodySummary(body)
	return claudeCodeCLIBetasForEntrypointFromSummary(&summary, requested, oauthToken, entrypoint)
}

func claudeCodeCLIBetasForEntrypointFromSummary(summary *helps.ClaudeRequestBodySummary, requested map[string]bool, oauthToken bool, entrypoint string) string {
	betas := make([]string, 0, len(claudeCodeCLIConstantBetas)+len(claudeCodeTrailingBetas)+12)
	isQuotaProbe := summary.IsQuotaProbe()
	isProbeOrHelper := isQuotaProbe || summary.IsTitleHelper()
	model := summary.Model()
	usesLegacyReminder := util.IsClaudeLegacySystemReminderModel(model)
	claudeCodeAfterScope := isClaudeHaiku55Model(model)
	if !isQuotaProbe && !claudeCodeAfterScope {
		betas = append(betas, claudeCodeBeta)
	}
	if oauthToken {
		betas = append(betas, claudeOAuthBeta)
	}
	if requested[claudeContext1MBeta] {
		betas = append(betas, claudeContext1MBeta)
	}
	redactThinking := !claudeThinkingDisplaySetFromSummary(summary) && !strings.EqualFold(strings.TrimSpace(entrypoint), config.ClaudeCloakEntrypointSDKCLI)
	for _, beta := range claudeCodeCLIConstantBetas {
		if beta == claudeRedactThinkingBeta && !redactThinking {
			continue
		}
		betas = append(betas, beta)
	}
	if !isQuotaProbe && claudeCodeAfterScope {
		betas = append(betas, claudeCodeBeta)
	}
	if !usesLegacyReminder {
		if requested[claudeMidConvSystemBeta] {
			betas = append(betas, claudeMidConvSystemBeta)
		}
		if requested[claudePerTurnControlBeta] || claudeModelHasPerTurnEffort(model) {
			betas = append(betas, claudePerTurnControlBeta)
		}
		if claudeIncludePerTurnTimingFromSummary(summary, requested) {
			betas = append(betas, claudePerTurnTimingBeta)
		}
		if !isClaudeSonnet5Model(model) {
			betas = append(betas, claudeMidConvToolChangesBeta)
		}
		if requested[claudeInlineToolsBeta] || summary.HasInlineToolAddition() {
			betas = append(betas, claudeInlineToolsBeta)
		}
	} else {
		// Legacy models have no mid-conversation slot. A caller that still names
		// these betas keeps them, in the same relative order, ahead of effort.
		if requested[claudePerTurnControlBeta] || claudeModelHasPerTurnEffort(model) {
			betas = append(betas, claudePerTurnControlBeta)
		}
		if claudeIncludePerTurnTimingFromSummary(summary, requested) {
			betas = append(betas, claudePerTurnTimingBeta)
		}
	}
	if requested[claudeAdvisorToolBeta] || summary.HasAdvisorTool() {
		betas = append(betas, claudeAdvisorToolBeta)
	}
	if (!isQuotaProbe && !isProbeOrHelper) || requested[claudeToolProvenanceBeta] {
		betas = append(betas, claudeToolProvenanceBeta)
	}
	if !isQuotaProbe || requested[claudeThinkingTokenCountBeta] {
		betas = append(betas, claudeThinkingTokenCountBeta)
	}
	if requested[claudeAdvancedToolUseBeta] || summary.UsesAdvancedToolUse() {
		betas = append(betas, claudeAdvancedToolUseBeta)
	}
	if !usesLegacyReminder && (requested[claudeMidConvSystemClearAtBeta] || claudeModelUsesProgressDisplay(model) || summary.HasMessageClearAt()) {
		betas = append(betas, claudeMidConvSystemClearAtBeta)
	}
	if claudeRequestSupportsEffortFromSummary(summary) {
		betas = append(betas, claudeEffortBeta)
	}
	if requested[claudeDangerousToolUseBeta] || summary.HasSafeguards() {
		betas = append(betas, claudeDangerousToolUseBeta)
	}
	hasFallbacks := summary.HasFallbacks()
	if !isProbeOrHelper && (requested[claudeServerSideFallbackBeta] || hasFallbacks) {
		betas = append(betas, claudeServerSideFallbackBeta)
	}
	shouldIncludeFallbackCredit := requested[claudeFallbackCreditBeta] ||
		summary.HasFallbackCreditToken() ||
		(oauthToken && hasFallbacks)
	if shouldIncludeFallbackCredit {
		betas = append(betas, claudeFallbackCreditBeta)
	}
	for _, beta := range claudeCodeTrailingBetas {
		if beta == claudeServerSideFallbackBeta || beta == claudeFallbackCreditBeta {
			continue
		}
		if requested[beta] {
			betas = append(betas, beta)
		}
	}
	thinkingType := summary.ThinkingType()
	if requested[claudeThinkingBindingBeta] || summary.HasThinkingBlockBinding() ||
		(!isProbeOrHelper && claudeModelUsesProgressDisplay(model) && thinkingType != "disabled") {
		betas = append(betas, claudeThinkingBindingBeta)
	}
	if !isProbeOrHelper && thinkingType != "disabled" && (requested[claudeThinkingDisplayUpdatesBeta] || claudeThinkingDisplayUpdatesFromSummary(summary)) {
		betas = append(betas, claudeThinkingDisplayUpdatesBeta)
	}
	if requested[claudeThinkingResumptionBeta] {
		betas = append(betas, claudeThinkingResumptionBeta)
	}
	if claudeRequestUsesFastModeFromSummary(summary, requested) {
		betas = append(betas, claudeFastModeBeta)
	}
	if requested[claudeAFKModeBeta] {
		betas = append(betas, claudeAFKModeBeta)
	}
	if !isProbeOrHelper {
		includeExtended := (oauthToken && !summary.IsSubagentBody()) ||
			requested[claudeExtendedCacheTTLBeta] ||
			summary.Has1hTTL()
		if includeExtended {
			betas = append(betas, claudeExtendedCacheTTLBeta)
		}
	}
	if requested[claudePromptCachingEvictBeta] || summary.HasEvictOnComplete() {
		betas = append(betas, claudePromptCachingEvictBeta)
	}
	if summary.HasDiagnosticsObject() {
		betas = append(betas, claudeCacheDiagnosisBeta)
	}
	if requested[claudeMessageThreadsBeta] || summary.HasThreadObject() {
		betas = append(betas, claudeMessageThreadsBeta)
	}
	return strings.Join(betas, ",")
}

// claudePassthroughFirstPartyBaselineFromSummary builds only the subset of
// baseline betas that mergeClaudePassthroughFirstPartyBetas can merge into a
// confirmed native client's incoming Anthropic-Beta header. Every beta in that
// subset is in claudeFirstPartyBetaCanonicalOrder, so unrelated betas (such as
// per-turn timing, inline tools, or prompt-caching-evict) are never read and
// do not need to scan messages or the full body.
func claudePassthroughFirstPartyBaselineFromSummary(summary *helps.ClaudeRequestBodySummary, requested map[string]bool, oauthToken bool) string {
	betas := make([]string, 0, 6)
	isQuotaProbe := summary.IsQuotaProbe()
	isProbeOrHelper := isQuotaProbe || summary.IsTitleHelper()
	model := summary.Model()
	betas = append(betas, "prompt-caching-scope-2026-01-05")
	if (!isQuotaProbe && !isProbeOrHelper) || requested[claudeToolProvenanceBeta] {
		betas = append(betas, claudeToolProvenanceBeta)
	}
	if !util.IsClaudeLegacySystemReminderModel(model) &&
		(requested[claudeMidConvSystemClearAtBeta] || claudeModelUsesProgressDisplay(model) || summary.HasMessageClearAt()) {
		betas = append(betas, claudeMidConvSystemClearAtBeta)
	}
	thinkingType := summary.ThinkingType()
	if requested[claudeThinkingBindingBeta] || summary.HasThinkingBlockBinding() ||
		(!isProbeOrHelper && claudeModelUsesProgressDisplay(model) && thinkingType != "disabled") {
		betas = append(betas, claudeThinkingBindingBeta)
	}
	if !isProbeOrHelper {
		includeExtended := (oauthToken && !summary.IsSubagentBody()) ||
			requested[claudeExtendedCacheTTLBeta] ||
			summary.Has1hTTL()
		if includeExtended {
			betas = append(betas, claudeExtendedCacheTTLBeta)
		}
	}
	if summary.HasDiagnosticsObject() {
		betas = append(betas, claudeCacheDiagnosisBeta)
	}
	return strings.Join(betas, ",")
}

func isClaudeHaikuModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "haiku")
}

func claudeCanonicalModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = model[slash+1:]
	}
	return model
}

// claudeModelHasPerTurnEffort reports models whose 2.1.351+ catalog capability
// per_turn_effort puts per-turn-control-2026-07-01 on every first-party request.
func isClaudeOpus55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-opus-5-5" || strings.HasPrefix(model, "claude-opus-5-5[")
}

func isClaudeSonnet55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-sonnet-5-5" || strings.HasPrefix(model, "claude-sonnet-5-5-") || strings.HasPrefix(model, "claude-sonnet-5-5[")
}

func isClaudeOpus56Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-opus-5-6" || strings.HasPrefix(model, "claude-opus-5-6-") || strings.HasPrefix(model, "claude-opus-5-6[")
}

func isClaudeSonnet56Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-sonnet-5-6" || strings.HasPrefix(model, "claude-sonnet-5-6-") || strings.HasPrefix(model, "claude-sonnet-5-6[")
}

func isClaudeSonnet5Model(model string) bool {
	model = claudeCanonicalModel(model)
	if isClaudeSonnet55Model(model) || isClaudeSonnet56Model(model) {
		return false
	}
	return model == "claude-sonnet-5" || strings.HasPrefix(model, "claude-sonnet-5-") || strings.HasPrefix(model, "claude-sonnet-5[")
}

func isClaudeHaiku55Model(model string) bool {
	model = claudeCanonicalModel(model)
	return model == "claude-haiku-5-5" || strings.HasPrefix(model, "claude-haiku-5-5-") || strings.HasPrefix(model, "claude-haiku-5-5[") || model == "claude-haiku-5.5" || strings.HasPrefix(model, "claude-haiku-5.5-") || strings.HasPrefix(model, "claude-haiku-5.5[")
}

// isClaudeFable51OnlyModel reports Fable 5.1 specifically, excluding Mythos
// 5.1, which shares the fable family checks elsewhere but does not run the
// preserved-thinking prefix check.
func isClaudeFable51OnlyModel(model string) bool {
	m := claudeCanonicalModel(model)
	for _, target := range []string{"fable-5-1", "fable-5.1"} {
		idx := strings.Index(m, target)
		if idx != -1 {
			nextIdx := idx + len(target)
			if nextIdx >= len(m) || m[nextIdx] < '0' || m[nextIdx] > '9' {
				return true
			}
		}
	}
	return false
}

// isClaudePreservedThinkingModel reports the models whose signed thinking
// blocks Anthropic binds to the creation-time conversation prefix (system,
// tools, and every earlier message). Replaying those blocks under a reshaped
// prefix fails binding validation unless the request opts into dropping them.
// See https://platform.claude.com/docs/en/build-with-claude/preserved-thinking
func isClaudePreservedThinkingModel(model string) bool {
	return isClaudeOpus55Model(model) || isClaudeSonnet55Model(model) || isClaudeOpus56Model(model) || isClaudeSonnet56Model(model) || isClaudeHaiku55Model(model) || isClaudeFable51OnlyModel(model) || isClaudeFable52Model(model)
}

// claudeThinkingTypeAcceptsBlockBinding reports whether the body's thinking
// mode may carry block_binding on this model. Haiku 5.5, Sonnet 5.5, and
// Opus 5.6 and Sonnet 5.6 accept it only with adaptive thinking (disabled,
// between_tools, and enabled return 400); the other preserved-thinking models
// also accept manual enabled thinking.
func claudeThinkingTypeAcceptsBlockBinding(model, thinkingType string) bool {
	switch strings.ToLower(strings.TrimSpace(thinkingType)) {
	case "adaptive":
		return true
	case "enabled":
		return !isClaudeHaiku55Model(model) && !isClaudeSonnet55Model(model) && !isClaudeOpus56Model(model) && !isClaudeSonnet56Model(model)
	default:
		return false
	}
}

// claudeBodyHasSignedThinkingBlock reports whether any assistant message
// carries a replayed thinking block with a signature or a redacted_thinking
// block, i.e. history Anthropic subjects to prefix binding validation.
func claudeBodyHasSignedThinkingBlock(body []byte) bool {
	return claudeMessagesHaveSignedThinkingBlock(ojson.GetBytesNoCopy(body, "messages"))
}

func claudeDocHasSignedThinkingBlock(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	return claudeMessagesHaveSignedThinkingBlock(doc.Get("messages"))
}

func claudeMessagesHaveSignedThinkingBlock(messages ojson.Result) bool {
	found := false
	messages.ForEach(func(_, msg ojson.Result) bool {
		msg.Get("content").ForEach(func(_, block ojson.Result) bool {
			switch strings.TrimSpace(block.Get("type").String()) {
			case "thinking":
				found = strings.TrimSpace(block.Get("signature").String()) != ""
			case "redacted_thinking":
				found = strings.TrimSpace(block.Get("data").String()) != ""
			}
			return !found
		})
		return !found
	})
	return found
}

// applyClaudePreservedThinkingBinding makes relayed or reshaped histories
// survivable on preserved-thinking models: when the request replays signed
// thinking blocks, default thinking.block_binding.prefix_mismatch_behavior to
// drop_block so a prefix mismatch (client reconnect resending history, a
// changed tools list, reconstructed server-tool blocks) drops the bound
// blocks instead of failing the whole request with a 400. On preserved-thinking
// models, an omitted thinking field runs adaptive thinking and is equivalent to
// {"type":"adaptive"}, so synthesize that adaptive thinking object unless
// tool_choice forces tool use. A thinking object without a type and any
// caller-supplied prefix_mismatch_behavior stay untouched. This must run before
// user payload rules, which stay the final semantic barrier and may override or
// filter the injected value.
func applyClaudePreservedThinkingBinding(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !applyClaudePreservedThinkingBindingDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func applyClaudePreservedThinkingBindingDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	model := doc.Get("model").String()
	if !isClaudePreservedThinkingModel(model) || claudeToolChoiceForcesToolUseDoc(doc) {
		return false
	}
	thinking := doc.Get("thinking")
	if thinking.Exists() {
		if !claudeThinkingTypeAcceptsBlockBinding(model, thinking.Get("type").String()) || thinking.Get("block_binding.prefix_mismatch_behavior").Exists() {
			return false
		}
	}
	if !claudeDocHasSignedThinkingBlock(doc) {
		return false
	}
	if !thinking.Exists() {
		_ = doc.Set("thinking.type", "adaptive")
	}
	return doc.Set("thinking.block_binding.prefix_mismatch_behavior", "drop_block") == nil
}

// claudeModelUsesProgressDisplay reports the interactive CLI models that send
// thinking.display=updates unless the caller already chose a display mode.
// Claude Code 2.1.351 added Fable 5.2 and Haiku 5.5; 2.1.354 added Opus 5.6
// and Sonnet 5.6.
func claudeModelUsesProgressDisplay(model string) bool {
	return isClaudeOpus55Model(model) || isClaudeOpus56Model(model) || isClaudeFable51Model(model) || isClaudeFable52Model(model) ||
		isClaudeSonnet5Model(model) || isClaudeSonnet55Model(model) || isClaudeSonnet56Model(model) || isClaudeHaiku55Model(model)
}

func isClaudeFable52Model(model string) bool {
	model = claudeCanonicalModel(model)
	for _, prefix := range []string{"claude-fable-5-2", "claude-fable-5.2"} {
		if model == prefix || strings.HasPrefix(model, prefix+"-") || strings.HasPrefix(model, prefix+"[") {
			return true
		}
	}
	return false
}

// applyClaudeCloakThinkingDisplay fills the latest CLI display only when the
// translated caller did not choose one. An explicit summarized or omitted value
// from Responses, Chat, or Gemini stays untouched.
func applyClaudeCloakThinkingDisplay(body []byte, callerOwned bool) []byte {
	if callerOwned || len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !applyClaudeCloakThinkingDisplayDoc(doc, callerOwned) {
		return body
	}
	return doc.Bytes()
}

func applyClaudeCloakThinkingDisplayDoc(doc *ojson.Doc, callerOwned bool) bool {
	if callerOwned || doc == nil || doc.Len() == 0 || doc.Get("thinking.display").Exists() {
		return false
	}
	if !claudeModelUsesProgressDisplay(doc.Get("model").String()) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(doc.Get("thinking.type").String())) {
	case "adaptive", "enabled":
	default:
		return false
	}
	return doc.Set("thinking.display", "updates") == nil
}

func claudeModelHasPerTurnEffort(model string) bool {
	return isClaudeOpus55Model(model) ||
		isClaudeOpus56Model(model) ||
		strings.HasPrefix(claudeCanonicalModel(model), "claude-fable-5-1") ||
		isClaudeFable52Model(model) ||
		isClaudeSonnet55Model(model) ||
		isClaudeSonnet56Model(model) ||
		isClaudeHaiku55Model(model)
}

// claudeModelHasPerTurnTiming reports models whose catalog lists per_turn_timing.
// Claude Code still withholds timing-2026-09-09 unless CLAUDE_CODE_PER_TURN_TIMING
// is set, so the beta follows the body or an explicit caller request.
func claudeModelHasPerTurnTiming(model string) bool {
	model = claudeCanonicalModel(model)
	if isClaudeHaiku55Model(model) {
		return false
	}
	return claudeModelHasPerTurnEffort(model) ||
		strings.HasPrefix(model, "claude-mythos-5-1") ||
		strings.HasPrefix(model, "claude-mythos-5-2") ||
		strings.HasPrefix(model, "claude-mythos-5.2")
}

func claudeIncludePerTurnTiming(body []byte, requested map[string]bool) bool {
	if requested[claudePerTurnTimingBeta] {
		return true
	}
	summary := helps.ParseClaudeRequestBodySummary(body)
	return claudeIncludePerTurnTimingFromSummary(&summary, requested)
}

func claudeIncludePerTurnTimingFromSummary(summary *helps.ClaudeRequestBodySummary, requested map[string]bool) bool {
	if requested[claudePerTurnTimingBeta] {
		return true
	}
	if !claudeModelHasPerTurnTiming(summary.Model()) {
		return false
	}
	if summary.HasOutputConfigTiming() {
		return true
	}
	return summary.HasMessagePerTurnTiming()
}

func claudeRequestSupportsEffortFromSummary(summary *helps.ClaudeRequestBodySummary) bool {
	if !summary.HasBody() {
		return true
	}
	if summary.IsProbeOrHelper() {
		return false
	}
	model := strings.ToLower(strings.TrimSpace(summary.Model()))
	// Haiku 5.5 is the first Haiku that Claude Code 2.1.351 sends effort for.
	if isClaudeHaikuModel(model) && !isClaudeHaiku55Model(model) {
		return false
	}
	if strings.ToLower(strings.TrimSpace(summary.ThinkingType())) == "disabled" {
		return false
	}
	return true
}

func claudeThinkingDisplayUpdatesFromSummary(summary *helps.ClaudeRequestBodySummary) bool {
	display, ok := summary.ThinkingDisplay()
	return ok && strings.EqualFold(strings.TrimSpace(display), "updates")
}

// claudeBodyHasAdvisorTool reports whether the request body declares an
// advisor server tool.
func claudeBodyHasAdvisorTool(body []byte) bool {
	return claudeBodyHasAdvisorToolResult(ojson.GetBytesNoCopy(body, "tools"))
}

func claudeBodyHasAdvisorToolDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	return claudeBodyHasAdvisorToolResult(doc.Get("tools"))
}

func claudeBodyHasAdvisorToolResult(tools ojson.Result) bool {
	if !tools.IsArray() {
		return false
	}
	found := false
	tools.ForEach(func(_, tool ojson.Result) bool {
		toolType := strings.ToLower(strings.TrimSpace(tool.Get("type").String()))
		if strings.HasPrefix(toolType, "advisor_") {
			found = true
			return false
		}
		return true
	})
	return found
}

// claudeThinkingDisplaySetFromSummary reports whether the request carries a thinking.display
// value. Claude Code 2.1.220 and redact-thinking-2026-02-12 are mutually
// exclusive by construction: the beta is only appended while thinking summaries
// are off, and the request builder removes it again whenever a display value is
// attached. Sending both makes Anthropic honour the redaction and return thinking
// blocks with an empty thinking field, so the caller's summary request would be
// answered with a signature and no text. Verified on api.anthropic.com with
// claude-opus-4-8: display=summarized yields thinking text only when the beta is
// absent, and a native 2.1.220 CLI run with showThinkingSummaries enabled sends
// display=summarized without the beta.
func claudeThinkingDisplaySetFromSummary(summary *helps.ClaudeRequestBodySummary) bool {
	display, ok := summary.ThinkingDisplay()
	return ok && strings.TrimSpace(display) != ""
}

// claudeRequestUsesFastMode reports whether the request selects the fast service
// tier. Anthropic rejects the body's speed field with "Extra inputs are not
// permitted" unless fast-mode-2026-02-01 is declared, so the beta has to follow
// the body. Deriving it here rather than at the call sites is deliberate: the
// streaming and non-streaming paths previously disagreed and streaming silently
// dropped the beta, turning every fast request into a 400.
func claudeRequestUsesFastMode(body []byte, requested map[string]bool) bool {
	if requested[claudeFastModeBeta] {
		return true
	}
	speed := ojson.GetBytesNoCopy(body, "speed")
	return speed.Type == ojson.String && strings.EqualFold(strings.TrimSpace(speed.String()), "fast")
}

func claudeRequestUsesFastModeFromSummary(summary *helps.ClaudeRequestBodySummary, requested map[string]bool) bool {
	if requested[claudeFastModeBeta] {
		return true
	}
	speed, ok := summary.Speed()
	return ok && strings.EqualFold(strings.TrimSpace(speed), "fast")
}

// claudeCountTokensBetas is the fixed profile Claude Code 2.1.220 sends to
// /v1/messages/count_tokens. It is far smaller than the inference baseline:
// redact-thinking, thinking-token-count, prompt-caching-scope, effort and every
// conditional beta are absent. Verified identical across 37 captured calls.
var claudeCountTokensBetas = []string{
	claudeCodeBeta,
	"interleaved-thinking-2025-05-14",
	"context-management-2025-06-27",
	claudeTokenCountingBeta,
}

func claudeCountTokensBetasForCredential(oauthToken bool) string {
	betas := make([]string, 0, len(claudeCountTokensBetas)+1)
	betas = append(betas, claudeCodeBeta)
	if oauthToken {
		betas = append(betas, claudeOAuthBeta)
	}
	betas = append(betas, claudeCountTokensBetas[1:]...)
	return strings.Join(betas, ",")
}

func withClaudeCountTokensOAuthBeta(betas string) string {
	parts := make([]string, 0, len(claudeCountTokensBetas)+1)
	seen := make(map[string]bool)
	for _, beta := range strings.Split(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if seen[claudeOAuthBeta] {
		return strings.Join(parts, ",")
	}
	insertAt := 0
	if len(parts) > 0 && parts[0] == claudeCodeBeta {
		insertAt = 1
	}
	parts = append(parts, "")
	copy(parts[insertAt+1:], parts[insertAt:])
	parts[insertAt] = claudeOAuthBeta
	return strings.Join(parts, ",")
}

// withClaudeOAuthCredentialBetas restores the credential-scoped betas that
// describe the selected upstream OAuth account rather than caller capability.
//
// A confirmed native client authenticates to CPA with whatever key the user
// configured and cannot know that CPA will select an OAuth credential upstream,
// so its header never carries the OAuth betas. Passing it through verbatim ships
// a Bearer request that declares neither oauth-2025-04-20 nor
// extended-cache-ttl-2025-04-11, which no real OAuth client ever does. Passthrough
// governs what the caller expressed; the credential is CPA's own choice and has to
// be described accurately.
//
// Betas already present are left exactly where the caller put them.
func withClaudeOAuthCredentialBetas(betas string, includeExtendedCacheTTL bool) string {
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for _, beta := range strings.Split(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if !seen[claudeOAuthBeta] {
		// Captured position 2, directly after claude-code-20250219.
		insertAt := 0
		if len(parts) > 0 && parts[0] == claudeCodeBeta {
			insertAt = 1
		}
		parts = append(parts, "")
		copy(parts[insertAt+1:], parts[insertAt:])
		parts[insertAt] = claudeOAuthBeta
	}
	if includeExtendedCacheTTL && !seen[claudeExtendedCacheTTLBeta] {
		parts = append(parts, claudeExtendedCacheTTLBeta)
	}
	return strings.Join(parts, ",")
}

// claudePassthroughFirstPartyBetas lists the first-party betas that genuine
// Claude Code drops when ANTHROPIC_BASE_URL points somewhere other than
// api.anthropic.com. When CPA proxies confirmed Claude Code upstream to
// api.anthropic.com, any of these present in the measured baseline are merged
// back into the incoming beta header in first-party wire order.
var claudePassthroughFirstPartyBetas = map[string]bool{
	"prompt-caching-scope-2026-01-05": true,
	claudeToolProvenanceBeta:          true,
	claudeMidConvSystemClearAtBeta:    true,
	claudeThinkingBindingBeta:         true,
	claudeCacheDiagnosisBeta:          true,
}

func claudePassthroughEntrypoint(body []byte, incomingHeaders http.Header) string {
	summary := helps.ParseClaudeRequestBodySummary(body)
	if ep := extractClaudeBillingTagValue(summary.BillingSystemText(), "cc_entrypoint"); ep != "" {
		return ep
	}
	if ua := strings.TrimSpace(helps.HeaderValueCaseInsensitive(incomingHeaders, "User-Agent")); ua != "" {
		if _, comment, ok := strings.Cut(ua, "("); ok {
			if inner, _, okClose := strings.Cut(comment, ")"); okClose {
				fields := strings.Split(inner, ",")
				if len(fields) >= 2 && strings.EqualFold(strings.TrimSpace(fields[0]), "external") {
					if ep := strings.TrimSpace(fields[1]); ep != "" {
						return ep
					}
				}
			}
		}
	}
	return config.ClaudeCloakEntrypointCLI
}

// claudeFirstPartyBetaCanonicalOrder defines the relative wire order of known
// Claude Code betas so passthrough anchor placement remains accurate even when
// a caller declares thread capabilities (such as effort or thinking-display-updates)
// that are omitted from the current turn's baseline (e.g. thinking.type=disabled).
var claudeFirstPartyBetaCanonicalOrder = []string{
	claudeCodeBeta,
	claudeOAuthBeta,
	claudeContext1MBeta,
	"interleaved-thinking-2025-05-14",
	claudeRedactThinkingBeta,
	"context-management-2025-06-27",
	"prompt-caching-scope-2026-01-05",
	claudeMidConvSystemBeta,
	claudePerTurnControlBeta,
	claudePerTurnTimingBeta,
	claudeMidConvToolChangesBeta,
	claudeInlineToolsBeta,
	claudeAdvisorToolBeta,
	claudeToolProvenanceBeta,
	claudeThinkingTokenCountBeta,
	claudeAdvancedToolUseBeta,
	claudeMidConvSystemClearAtBeta,
	claudeEffortBeta,
	claudeDangerousToolUseBeta,
	claudeServerSideFallbackBeta,
	claudeFallbackCreditBeta,
	claudeStructuredOutputsBeta,
	claudeThinkingBindingBeta,
	claudeThinkingDisplayUpdatesBeta,
	claudeThinkingResumptionBeta,
	claudeFastModeBeta,
	claudeAFKModeBeta,
	claudeExtendedCacheTTLBeta,
	claudePromptCachingEvictBeta,
	claudeCacheDiagnosisBeta,
	claudeMessageThreadsBeta,
}

func mergeClaudePassthroughFirstPartyBetas(incomingBetas, baselineBetas string, includeExtendedCacheTTL bool) string {
	parts := make([]string, 0, 20)
	seen := make(map[string]bool, 20)
	for _, beta := range strings.Split(incomingBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	baseline := make([]string, 0, 20)
	for _, beta := range strings.Split(baselineBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" {
			baseline = append(baseline, beta)
		}
	}
	indexInParts := func(target string) int {
		for idx, existing := range parts {
			if existing == target {
				return idx
			}
		}
		return -1
	}
	canonicalIndex := func(target string) int {
		for idx, known := range claudeFirstPartyBetaCanonicalOrder {
			if known == target {
				return idx
			}
		}
		return -1
	}
	for i, beta := range baseline {
		allowed := claudePassthroughFirstPartyBetas[beta] || (includeExtendedCacheTTL && beta == claudeExtendedCacheTTLBeta)
		if !allowed || seen[beta] {
			continue
		}
		order := claudeFirstPartyBetaCanonicalOrder
		anchorIdx := canonicalIndex(beta)
		if anchorIdx < 0 {
			order = baseline
			anchorIdx = i
		}
		insertAt := len(parts)
		placed := false
		for j := anchorIdx - 1; j >= 0; j-- {
			if pos := indexInParts(order[j]); pos >= 0 {
				insertAt = pos + 1
				placed = true
				break
			}
		}
		if !placed {
			for j := anchorIdx + 1; j < len(order); j++ {
				if pos := indexInParts(order[j]); pos >= 0 {
					insertAt = pos
					break
				}
			}
		}
		parts = slices.Insert(parts, insertAt, beta)
		seen[beta] = true
	}
	return strings.Join(parts, ",")
}

// withClaudeBetaInCanonicalOrder inserts beta at its canonical first-party
// position when known, or appends it at the end for unknown caller betas.
func withClaudeBetaInCanonicalOrder(existingBetas, beta string) string {
	beta = strings.TrimSpace(beta)
	if beta == "" {
		return existingBetas
	}
	parts := make([]string, 0, 20)
	for _, part := range strings.Split(existingBetas, ",") {
		if part = strings.TrimSpace(part); part != "" {
			if part == beta {
				return existingBetas
			}
			parts = append(parts, part)
		}
	}
	canonicalIdx := -1
	for idx, known := range claudeFirstPartyBetaCanonicalOrder {
		if known == beta {
			canonicalIdx = idx
			break
		}
	}
	if canonicalIdx < 0 {
		parts = append(parts, beta)
		return strings.Join(parts, ",")
	}
	indexInParts := func(target string) int {
		for idx, existing := range parts {
			if existing == target {
				return idx
			}
		}
		return -1
	}
	insertAt := len(parts)
	placed := false
	for j := canonicalIdx - 1; j >= 0; j-- {
		if pos := indexInParts(claudeFirstPartyBetaCanonicalOrder[j]); pos >= 0 {
			insertAt = pos + 1
			placed = true
			break
		}
	}
	if !placed {
		for j := canonicalIdx + 1; j < len(claudeFirstPartyBetaCanonicalOrder); j++ {
			if pos := indexInParts(claudeFirstPartyBetaCanonicalOrder[j]); pos >= 0 {
				insertAt = pos
				break
			}
		}
	}
	parts = slices.Insert(parts, insertAt, beta)
	return strings.Join(parts, ",")
}

func withoutClaudeBeta(betas, removeBeta string) string {
	parts := strings.Split(betas, ",")
	res := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && p != removeBeta {
			res = append(res, p)
		}
	}
	return strings.Join(res, ",")
}

// withClaudeBetaAppended appends beta at the end unless it is already present.
func withClaudeBetaAppended(betas, beta string) string {
	beta = strings.TrimSpace(beta)
	if beta == "" {
		return betas
	}
	for _, existing := range strings.Split(betas, ",") {
		if strings.TrimSpace(existing) == beta {
			return betas
		}
	}
	if strings.TrimSpace(betas) == "" {
		return beta
	}
	return betas + "," + beta
}

// claudeBetasAlreadyHasCanonical reports whether betas is already a trimmed,
// deduplicated comma-separated list containing target, in which case
// withClaudeExtendedCacheTTLBeta(betas) returns betas unchanged.
func claudeBetasAlreadyHasCanonical(betas, target string) bool {
	if betas == "" || target == "" || !strings.Contains(betas, target) {
		return false
	}
	parts := strings.Split(betas, ",")
	seen := make(map[string]struct{}, len(parts))
	found := false
	for _, part := range parts {
		if part == "" || strings.TrimSpace(part) != part {
			return false
		}
		if _, dup := seen[part]; dup {
			return false
		}
		seen[part] = struct{}{}
		if part == target {
			found = true
		}
	}
	return found
}

func withClaudeExtendedCacheTTLBeta(betas string) string {
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for _, beta := range strings.Split(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	if !seen[claudeExtendedCacheTTLBeta] {
		parts = append(parts, claudeExtendedCacheTTLBeta)
	}
	return strings.Join(parts, ",")
}

// withClaudeAdvisorToolBeta ensures advisor-tool-2026-03-01 is present when
// the body declares an advisor server tool, placed at the observed wire position
// before advanced-tool-use-2025-11-20 or effort-2025-11-24. Every beta that
// follows advisor on the wire, afk-mode-2026-01-31 included, is an insertion
// boundary so a caller-supplied trailer never ends up ahead of it.
func withClaudeAdvisorToolBeta(betas string) string {
	if strings.TrimSpace(betas) == "" {
		return claudeAdvisorToolBeta
	}
	parts := make([]string, 0, 16)
	seen := make(map[string]bool)
	for _, beta := range strings.Split(betas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" && beta != claudeAdvisorToolBeta && !seen[beta] {
			parts = append(parts, beta)
			seen[beta] = true
		}
	}
	insertAt := len(parts)
	for index, beta := range parts {
		if beta == claudeAdvancedToolUseBeta ||
			beta == claudeEffortBeta ||
			beta == claudeServerSideFallbackBeta ||
			beta == claudeFallbackCreditBeta ||
			beta == claudeStructuredOutputsBeta ||
			beta == claudeFastModeBeta ||
			beta == claudeAFKModeBeta ||
			beta == claudeExtendedCacheTTLBeta ||
			beta == claudeCacheDiagnosisBeta {
			insertAt = index
			break
		}
	}
	parts = append(parts, "")
	copy(parts[insertAt+1:], parts[insertAt:])
	parts[insertAt] = claudeAdvisorToolBeta
	return strings.Join(parts, ",")
}

// claudeEntitlementError marks an upstream refusal that is a property of the
// request shape combined with the account's entitlements, not of the credential's
// health. The auth manager must neither rotate nor cool down on these.
type claudeEntitlementError struct {
	statusErr
}

func (claudeEntitlementError) IsRequestScoped() bool {
	return true
}

func (claudeEntitlementError) IsCredentialScoped() bool {
	return false
}

// claudeModelRouteError marks a 401 whose body reports an unknown model ID rather
// than a rejected credential. Anthropic-compatible upstreams such as Kimi keep
// error.type "authentication_error" for it, so the generic pipeline would read the
// response as an invalid key. The auth manager must neither rotate nor cool down on it.
type claudeModelRouteError struct {
	statusErr
}

func (claudeModelRouteError) IsRequestScoped() bool {
	return true
}

type claudeRateLimitError struct {
	statusErr
	credentialScoped bool
	headers          http.Header
}

// Headers returns a copy of the upstream anthropic-ratelimit-* response headers
// so header passthrough can forward them on a 429. Other upstream headers are
// omitted; Retry-After remains governed by the trusted-deadline pipeline.
func (e *claudeRateLimitError) Headers() http.Header {
	if e == nil || len(e.headers) == 0 {
		return nil
	}
	return e.headers.Clone()
}

func (e *claudeRateLimitError) IsCredentialScoped() bool {
	if e == nil {
		return false
	}
	return e.credentialScoped
}

func (e *claudeRateLimitError) IsRequestScoped() bool {
	return false
}

// extractClaudeRateLimitHeaders copies only headers whose name starts
// case-insensitively with "anthropic-ratelimit-" and carry at least one value.
// It returns nil when no matching headers are present.
func extractClaudeRateLimitHeaders(headers http.Header) http.Header {
	var out http.Header
	for name, values := range headers {
		trimmed := strings.TrimSpace(name)
		if len(values) == 0 || !strings.HasPrefix(strings.ToLower(trimmed), "anthropic-ratelimit-") {
			continue
		}
		if out == nil {
			out = make(http.Header)
		}
		canonical := http.CanonicalHeaderKey(trimmed)
		for _, value := range values {
			out.Add(canonical, value)
		}
	}
	return out
}

// classifyClaudeUpstreamError promotes upstream refusals that no other credential
// can satisfy into request-scoped errors.
//
// Anthropic answers a fast-mode request from an account without the matching
// usage credits with 429 rate_limit_error "Usage credits are required for fast
// mode". The generic pipeline reads 429 as quota exhaustion: it marks the
// credential Quota.Exceeded, applies an exponential cooldown and rotates to the
// next one, which returns the same 429. A single speed:"fast" request would walk
// the whole Claude pool and cool down every credential, all of which remain
// perfectly healthy for ordinary traffic. The refusal belongs to the request.
func classifyClaudeUpstreamError(statusCode int, headers http.Header, body []byte) error {
	return classifyClaudeUpstreamErrorWithCooling(statusCode, headers, body, false)
}

func classifyClaudeUpstreamErrorWithCooling(statusCode int, headers http.Header, body []byte, modelLevelCooling bool) error {
	var retryAfter *time.Duration
	if statusCode == http.StatusTooManyRequests || (statusCode >= 400 && statusCode < 600) {
		retryAfter = helps.ParseClaudeRateLimitResetForError(headers, body, time.Now())
	}
	err := statusErr{code: statusCode, msg: string(body), retryAfter: retryAfter}
	if statusCode == http.StatusUnauthorized && claudeBodyIndicatesModelRouteError(body) {
		return claudeModelRouteError{err}
	}
	if statusCode == http.StatusTooManyRequests {
		if !modelLevelCooling && helps.ClaudeHeadersIndicateUnifiedRateLimitRejection(headers) {
			return &claudeRateLimitError{
				statusErr:        err,
				credentialScoped: true,
				headers:          extractClaudeRateLimitHeaders(headers),
			}
		}
		if claudeBodyIndicatesFastModeCredits(body) {
			return claudeEntitlementError{err}
		}
		// Ordinary model-level Claude 429 (not a unified 5h/7d rejection)
		return &claudeRateLimitError{
			statusErr:        err,
			credentialScoped: false,
			headers:          extractClaudeRateLimitHeaders(headers),
		}
	}
	return err
}

// claudeBodyIndicatesFastModeCredits matches Anthropic's fast-mode entitlement
// refusal without matching a genuine rate limit, which never mentions fast mode.
func claudeBodyIndicatesFastModeCredits(body []byte) bool {
	message := strings.ToLower(ojson.GetBytesNoCopy(body, "error.message").String())
	if message == "" {
		message = strings.ToLower(string(body))
	}
	return strings.Contains(message, "fast request rejected") ||
		(strings.Contains(message, "fast") &&
			(strings.Contains(message, "usage credits") || strings.Contains(message, "credits are required")))
}

// claudeBodyIndicatesModelRouteError matches the 401 Kimi's Anthropic-compatible
// endpoint returns for an unknown model ID. Its error.type is "authentication_error",
// the same as for a rejected key, so only the message can tell the two apart. The
// parsed error object and all three routing phrases are required: an empty, malformed
// or partial body may still be a genuine credential failure.
func claudeBodyIndicatesModelRouteError(body []byte) bool {
	if !ojson.ValidBytes(body) {
		return false
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if root.Get("type").String() != "error" || !root.Get("error").IsObject() {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(root.Get("error.message").String()))
	return strings.Contains(message, "model id does not exist") &&
		strings.Contains(message, "recognized as") &&
		strings.Contains(message, "set model id as")
}

// claudeRequestedBetas collects every beta the caller asked for, from the
// Anthropic-Beta header and from betas lifted out of the request body.
func claudeRequestedBetas(incomingBetas string, extraBetas []string) map[string]bool {
	requested := make(map[string]bool)
	for _, beta := range strings.Split(incomingBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" {
			requested[beta] = true
		}
	}
	for _, beta := range extraBetas {
		if beta = strings.TrimSpace(beta); beta != "" {
			requested[beta] = true
		}
	}
	return requested
}

// isAnthropicUpstreamURL reports whether a resolved request targets Anthropic's
// first-party API.
//
// Every rule that reconstructs Claude Code's identity must key on this rather
// than on the cloaked flag. Kimi rewrites base_url to api.kimi.com and custom
// gateways set their own host, yet both delegate to ClaudeExecutor and are
// therefore cloaked; a cloak-keyed rule silently rewrites their traffic too.
func isAnthropicUpstreamURL(u *url.URL) bool {
	return helps.IsAnthropicUpstreamURL(u)
}

// isAnthropicUpstreamBase reports whether a configured base URL targets Anthropic's
// first-party API. Used before the outgoing request exists.
func isAnthropicUpstreamBase(baseURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	return isAnthropicUpstreamURL(parsed)
}

// extractAndRemoveBetas extracts the "betas" array from the body and removes it.
// Returns the extracted betas as a string slice and the modified body.
func extractAndRemoveBetas(body []byte) ([]string, []byte) {
	doc := ojson.NewDoc(body)
	betas, removed := extractAndRemoveBetasDoc(doc)
	if !removed {
		return betas, body
	}
	return betas, doc.Bytes()
}

func extractAndRemoveBetasDoc(doc *ojson.Doc) ([]string, bool) {
	if doc == nil {
		return nil, false
	}
	betasResult := doc.Get("betas")
	if !betasResult.Exists() {
		return nil, false
	}
	var betas []string
	if betasResult.IsArray() {
		for _, item := range betasResult.Array() {
			if s := strings.TrimSpace(item.String()); s != "" {
				betas = append(betas, strings.Clone(s))
			}
		}
	} else if s := strings.TrimSpace(betasResult.String()); s != "" {
		betas = append(betas, strings.Clone(s))
	}
	return betas, doc.Delete("betas") == nil
}

func claudeToolChoiceForcesToolUse(body []byte) bool {
	toolChoiceType := ojson.GetBytesNoCopy(body, "tool_choice.type").String()
	return toolChoiceType == "any" || toolChoiceType == "tool"
}

func claudeToolChoiceForcesToolUseDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	toolChoiceType := doc.Get("tool_choice.type").String()
	return toolChoiceType == "any" || toolChoiceType == "tool"
}

// disableThinkingIfToolChoiceForced checks if tool_choice forces tool use and disables thinking.
// Anthropic API does not allow thinking when tool_choice is set to "any" or a specific tool.
// See: https://docs.anthropic.com/en/docs/build-with-claude/extended-thinking#important-considerations
func disableThinkingIfToolChoiceForced(body []byte) []byte {
	doc := ojson.NewDoc(body)
	if !disableThinkingIfToolChoiceForcedDoc(doc) {
		return body
	}
	return doc.Bytes()
}

func disableThinkingIfToolChoiceForcedDoc(doc *ojson.Doc) bool {
	// "auto" is allowed with thinking, but "any" or "tool" (specific tool) are not
	if claudeToolChoiceForcesToolUseDoc(doc) {
		changed := false
		// Remove thinking configuration entirely to avoid API error
		if doc.Delete("thinking") == nil {
			changed = true
		}
		// Adaptive thinking may also set output_config.effort; remove it to avoid
		// leaking thinking controls when tool_choice forces tool use.
		if doc.Delete("output_config.effort") == nil {
			changed = true
		}
		if oc := doc.Get("output_config"); oc.Exists() && oc.IsObject() && len(oc.Map()) == 0 {
			if doc.Delete("output_config") == nil {
				changed = true
			}
		}
		return changed
	}
	return false
}

// normalizeClaudeSamplingForUpstream keeps Anthropic message requests valid.
//
// Translated and cloaked callers keep the conservative normalization: their
// sampling knobs come from a protocol that was not written for Anthropic, and
// Anthropic rejects several combinations outright, so neither temperature nor
// top_p is worth forwarding.
//
// A confirmed native Claude Code client owns its own wire, exactly like
// cache_control placement. The measured structured Haiku helper sends
// "temperature":1 and claudeCodeHelperShapeStructured keys on it, so stripping
// it would emit a shape no native client ever produces. Keep what the caller
// sent and drop only what Anthropic actually rejects (verified live):
//   - thinking active: temperature must be 1, top_p must be >= 0.95, top_k unset
//   - otherwise: temperature and top_p cannot both be specified
func normalizeClaudeSamplingForUpstream(body []byte, nativeOwned bool) []byte {
	doc := ojson.NewDoc(body)
	if !normalizeClaudeSamplingForUpstreamDoc(doc, nativeOwned) {
		return body
	}
	return doc.Bytes()
}

func normalizeClaudeSamplingForUpstreamDoc(doc *ojson.Doc, nativeOwned bool) bool {
	if doc == nil {
		return false
	}
	thinkingActive := false
	switch strings.ToLower(strings.TrimSpace(doc.Get("thinking.type").String())) {
	case "enabled", "adaptive", "auto":
		thinkingActive = true
	}

	changed := false
	if !nativeOwned {
		if doc.Delete("temperature") == nil {
			changed = true
		}
		if doc.Delete("top_p") == nil {
			changed = true
		}
		if thinkingActive {
			if doc.Delete("top_k") == nil {
				changed = true
			}
		}
		return changed
	}

	if thinkingActive {
		if temperature := doc.Get("temperature"); temperature.Exists() && temperature.Num != 1 {
			if doc.Delete("temperature") == nil {
				changed = true
			}
		}
		if topP := doc.Get("top_p"); topP.Exists() && topP.Num < 0.95 {
			if doc.Delete("top_p") == nil {
				changed = true
			}
		}
		if doc.Delete("top_k") == nil {
			changed = true
		}
		return changed
	}
	// Anthropic accepts either one but not both; temperature is the knob native
	// Claude Code actually sends, so top_p is the one that gives way.
	if doc.Get("temperature").Exists() && doc.Get("top_p").Exists() {
		if doc.Delete("top_p") == nil {
			changed = true
		}
	}
	return changed
}

func claudeResponseContentEncoding(header http.Header) string {
	return strings.Join(header.Values("Content-Encoding"), ",")
}

func decodeResponseBody(body io.ReadCloser, contentEncoding string) (io.ReadCloser, error) {
	return helps.DecodeResponseBody(body, http.Header{"Content-Encoding": {contentEncoding}})
}

// claudeCredentialUsesOAuth classifies the selected upstream credential. It is the
// single authority for every decision that has to agree with the OAuth beta
// profile, including the extended-cache-ttl beta and the matching body cache ttl.
func claudeCredentialUsesOAuth(auth *cliproxyauth.Auth, apiKey string) bool {
	if isClaudeOAuthToken(apiKey) {
		return true
	}
	if auth != nil && auth.AuthKind() == cliproxyauth.AuthKindAPIKey {
		return false
	}
	hasAPIKeyAttr := auth != nil && auth.Attributes != nil && strings.TrimSpace(auth.Attributes["api_key"]) != ""
	return !hasAPIKeyAttr
}

func copyClaudeCallerFingerprintHeaders(dst, src http.Header, confirmedClaudeCode, uncloak bool) {
	if dst == nil || src == nil {
		return
	}
	for name, values := range src {
		lowerName := strings.ToLower(strings.TrimSpace(name))
		if lowerName != "accept" && lowerName != "accept-encoding" && lowerName != "user-agent" &&
			lowerName != "x-app" && lowerName != "x-client-request-id" &&
			!strings.HasPrefix(lowerName, "anthropic-") &&
			!strings.HasPrefix(lowerName, "x-stainless-") &&
			lowerName != "x-claude-1p-request-class" &&
			!strings.HasPrefix(lowerName, "x-claude-code-") &&
			!strings.HasPrefix(lowerName, "x-claude-remote-") &&
			lowerName != "x-client-app" &&
			lowerName != "x-anthropic-additional-protection" {
			continue
		}
		if !confirmedClaudeCode && (lowerName == "x-claude-1p-request-class" || strings.HasPrefix(lowerName, "x-claude-code-") || strings.HasPrefix(lowerName, "x-claude-remote-")) {
			continue
		}
		if uncloak {
			if lowerName == "x-app" ||
				lowerName == "x-client-request-id" ||
				lowerName == "x-client-app" ||
				lowerName == "x-anthropic-additional-protection" ||
				lowerName == "anthropic-dangerous-direct-browser-access" ||
				strings.HasPrefix(lowerName, "x-stainless-") ||
				lowerName == "x-claude-1p-request-class" ||
				strings.HasPrefix(lowerName, "x-claude-code-") ||
				strings.HasPrefix(lowerName, "x-claude-remote-") {
				continue
			}
			if lowerName == "user-agent" && len(values) > 0 && helps.IsClaudeCodeUserAgent(values[0]) {
				continue
			}
		}
		dst.Del(name)
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func applyClaudeHeaders(r *http.Request, auth *cliproxyauth.Auth, apiKey string, stream bool, extraBetas []string, body []byte, cfg *config.Config, incomingHeaders http.Header, confirmedClaudeCode bool, sessionIDs ...string) error {
	return applyClaudeHeadersWithNativeProfile(
		r,
		auth,
		apiKey,
		stream,
		extraBetas,
		body,
		cfg,
		incomingHeaders,
		confirmedClaudeCode,
		false,
		sessionIDs...,
	)
}

func applyClaudeHeadersWithNativeProfile(
	r *http.Request,
	auth *cliproxyauth.Auth,
	apiKey string,
	stream bool,
	extraBetas []string,
	body []byte,
	cfg *config.Config,
	incomingHeaders http.Header,
	confirmedClaudeCode bool,
	helperProfile bool,
	sessionIDs ...string,
) error {
	return applyClaudeHeadersWithDeviceProfile(
		r,
		auth,
		apiKey,
		stream,
		extraBetas,
		body,
		cfg,
		incomingHeaders,
		confirmedClaudeCode,
		helperProfile,
		nil,
		sessionIDs...,
	)
}

func applyClaudeHeadersWithDeviceProfile(
	r *http.Request,
	auth *cliproxyauth.Auth,
	apiKey string,
	stream bool,
	extraBetas []string,
	body []byte,
	cfg *config.Config,
	incomingHeaders http.Header,
	confirmedClaudeCode bool,
	helperProfile bool,
	resolvedProfile *helps.ClaudeDeviceProfile,
	sessionIDs ...string,
) error {
	if r == nil {
		return nil
	}
	hdrDefault := func(cfgVal, fallback string) string {
		if cfgVal != "" {
			return cfgVal
		}
		return fallback
	}

	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}

	// Authentication and wire fingerprint are separate authorities. File-backed
	// delegated providers still use Bearer auth, but only real Claude OAuth and
	// explicit fingerprint-profile opt-ins receive the CLI wire profile.
	credentialUsesBearer := claudeCredentialUsesOAuth(auth, apiKey)
	useAPIKey := !credentialUsesBearer
	fp := resolveClaudeFingerprintPolicy(cfg, auth, apiKey)
	wirePolicy, cloakSettings := resolveClaudeWirePolicy(cfg, auth, apiKey, confirmedClaudeCode)
	if wirePolicy.Uncloak {
		confirmedClaudeCode = false
		helperProfile = false
		sessionIDs = nil
	}
	applyCLIFingerprint := fp.ProfileClaudeCodeCLI || wirePolicy.Cloak
	preserveCallerFingerprint := !applyCLIFingerprint && !confirmedClaudeCode
	useOAuthBetas := fp.UseOAuthBetas
	isAnthropicBase := isAnthropicUpstreamURL(r.URL)
	if strings.TrimSpace(apiKey) != "" {
		if isAnthropicBase && useAPIKey {
			r.Header.Del("Authorization")
			r.Header.Set("x-api-key", apiKey)
		} else {
			r.Header.Del("x-api-key")
			r.Header.Set("Authorization", "Bearer "+apiKey)
		}
	} else {
		r.Header.Del("Authorization")
		r.Header.Del("x-api-key")
	}
	r.Header.Set("Content-Type", "application/json")

	if incomingHeaders == nil {
		if ginCtx, ok := r.Context().Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			incomingHeaders = ginCtx.Request.Header
		}
	}
	stabilizeDeviceProfile := helps.ClaudeDeviceProfileStabilizationEnabled(cfg)
	var deviceProfile helps.ClaudeDeviceProfile

	incomingBetas := strings.TrimSpace(strings.Join(helps.HeaderValuesCaseInsensitive(incomingHeaders, "Anthropic-Beta"), ","))
	countTokens := r.URL != nil && strings.HasSuffix(r.URL.Path, "/count_tokens")
	summary := helps.ParseClaudeRequestBodySummary(body)
	preserveThreadCapabilities := !countTokens && (incomingBetas != "" || len(extraBetas) > 0) && summary.HasThreadObject()
	if !confirmedClaudeCode && !wirePolicy.Cloak && wirePolicy.ExplicitNever && !wirePolicy.Uncloak {
		det := helps.DetectClaudeCodeRequest(incomingHeaders, body, countTokens, cfg)
		if det.ConfirmedShape {
			confirmedClaudeCode = true
			helperProfile = helperProfile || (!det.BetasPresent && !countTokens)
		}
	}
	requestedMap := claudeRequestedBetas(incomingBetas, extraBetas)
	advisorNeeded := requestedMap[claudeAdvisorToolBeta] || summary.HasAdvisorTool()

	baseBetas := incomingBetas
	if !preserveCallerFingerprint && !(confirmedClaudeCode && incomingBetas != "") {
		if countTokens {
			baseBetas = claudeCountTokensBetasForCredential(useOAuthBetas)
			if advisorNeeded {
				baseBetas = withClaudeAdvisorToolBeta(baseBetas)
			}
		} else {
			cloakEntrypoint := config.ClaudeCloakEntrypointCLI
			if wirePolicy.Cloak && !confirmedClaudeCode && cloakSettings.entrypoint != "" {
				cloakEntrypoint = cloakSettings.entrypoint
			}
			baseBetas = claudeCodeCLIBetasForEntrypointFromSummary(&summary, requestedMap, useOAuthBetas, cloakEntrypoint)
		}
	}
	passthroughMergedFirstParty := false
	if confirmedClaudeCode && incomingBetas != "" {
		baseBetas = incomingBetas
		if advisorNeeded {
			baseBetas = withClaudeAdvisorToolBeta(baseBetas)
		}
		willMergePassthroughFirstParty := isAnthropicBase && !countTokens && !helperProfile && !wirePolicy.Uncloak && !wirePolicy.ExplicitNever && !summary.IsProbeOrHelper() && (applyCLIFingerprint || useOAuthBetas)
		// Measured Haiku helper requests already carry their own cache-ttl beta
		// choice (omitting extended-cache-ttl on 2.1.220/2.1.280/2.1.351 probes/title
		// helpers), while helpers arriving via ANTHROPIC_BASE_URL still need
		// oauth-2025-04-20 when CPA authenticates upstream with OAuth.
		// Native Claude Code subagents and probes also omit extended-cache-ttl.
		includeExtendedCacheTTL := false
		if useOAuthBetas {
			if countTokens {
				baseBetas = withClaudeCountTokensOAuthBeta(baseBetas)
			} else {
				isSubagent := summary.IsSubagent(incomingHeaders)
				isProbe := summary.IsProbeOrHelper()
				subagent1h := isSubagent && summary.SubagentRequests1h(incomingHeaders)
				includeExtendedCacheTTL = !helperProfile && (!isSubagent || subagent1h) && !isProbe
				// When merging first-party betas below, let anchor-based merging place
				// extended-cache-ttl before cache-diagnosis and message-threads instead
				// of blindly appending it at the end of incomingBetas.
				baseBetas = withClaudeOAuthCredentialBetas(baseBetas, includeExtendedCacheTTL && !willMergePassthroughFirstParty)
			}
		}
		if willMergePassthroughFirstParty {
			passthroughBaseline := claudePassthroughFirstPartyBaselineFromSummary(&summary, requestedMap, useOAuthBetas)
			baseBetas = mergeClaudePassthroughFirstPartyBetas(baseBetas, passthroughBaseline, includeExtendedCacheTTL)
			passthroughMergedFirstParty = true
		}
	} else if preserveCallerFingerprint && useOAuthBetas {
		if countTokens {
			baseBetas = withClaudeCountTokensOAuthBeta(baseBetas)
		} else {
			baseBetas = withClaudeOAuthCredentialBetas(baseBetas, false)
		}
	}
	if preserveCallerFingerprint && advisorNeeded {
		baseBetas = withClaudeAdvisorToolBeta(baseBetas)
	}
	supportsEffort := claudeRequestSupportsEffortFromSummary(&summary)
	if !supportsEffort && !preserveThreadCapabilities {
		baseBetas = withoutClaudeBeta(baseBetas, claudeEffortBeta)
	}
	existingSet := make(map[string]bool)
	for _, beta := range strings.Split(baseBetas, ",") {
		if beta = strings.TrimSpace(beta); beta != "" {
			existingSet[beta] = true
		}
	}
	appendBeta := func(beta string) {
		beta = strings.TrimSpace(beta)
		if beta == "" || existingSet[beta] {
			return
		}
		if strings.TrimSpace(baseBetas) == "" {
			baseBetas = beta
		} else {
			baseBetas += "," + beta
		}
		existingSet[beta] = true
	}
	if preserveCallerFingerprint {
		// Caller-owned mode preserves both header and body-lifted betas verbatim.
		// The explicit speed=fast request still needs its protocol beta.
		if speed, okSpeed := summary.Speed(); okSpeed && strings.EqualFold(strings.TrimSpace(speed), "fast") {
			appendBeta(claudeFastModeBeta)
		}
		for _, beta := range extraBetas {
			appendBeta(beta)
		}
	} else {
		// On direct Anthropic an unconfirmed CLI-profile caller's managed betas
		// are dropped: appending them to the measured baseline produces a shape
		// real Claude Code never sends. Caller betas the proxy does not manage
		// are newer-client features the pinned profile predates; dropping them
		// fails those requests outright, so they are forwarded (#5738).
		// per-turn-control-2026-07-01 is assembled for models that send it.
		// Custom
		// gateways keep all caller extensions.
		if !confirmedClaudeCode && incomingBetas != "" {
			for _, beta := range strings.Split(incomingBetas, ",") {
				beta = strings.TrimSpace(beta)
				if beta == "" {
					continue
				}
				if isManagedClaudeBeta(beta) && isAnthropicBase {
					continue
				}
				appendBeta(beta)
			}
		}
		if !isAnthropicBase {
			for _, beta := range extraBetas {
				appendBeta(beta)
			}
		}
	}
	omitProxyExtendedCacheTTL := wirePolicy.Cloak && !confirmedClaudeCode &&
		(cloakSettings.cacheTTL == config.ClaudeCloakCacheTTL5m ||
			isExplicitPromptCacheModeContext(r.Context()) ||
			isClaudeBodyCacheFinalizedContext(r.Context()) ||
			summary.HasValidCacheControl()) &&
		!summary.Has1hTTL()
	isNewThread := strings.TrimSpace(summary.ThreadPreviousMessageID()) == ""
	omitNewThreadProxyExtendedCacheTTL := preserveThreadCapabilities && isNewThread && omitProxyExtendedCacheTTL && !requestedMap[claudeExtendedCacheTTLBeta]
	// A Thread declares capabilities for all turns, not just its first body.
	// Preserve them before binding the final emitted profile to its response ID.
	if preserveThreadCapabilities {
		var threadCapabilities string
		if passthroughMergedFirstParty {
			// baseBetas already preserves incomingBetas with OAuth and restored
			// first-party betas inserted in first-party wire order. Place any
			// known body-declared betas at their canonical slots too so JSON
			// betas declarations (e.g. effort / thinking-display-updates) stay
			// ahead of cache betas and message-threads.
			threadCapabilities = baseBetas
			for _, beta := range extraBetas {
				threadCapabilities = withClaudeBetaInCanonicalOrder(threadCapabilities, beta)
			}
			if advisorNeeded {
				threadCapabilities = withClaudeAdvisorToolBeta(threadCapabilities)
			}
		} else {
			threadCapabilities = incomingBetas
			if useOAuthBetas {
				threadCapabilities = withClaudeOAuthCredentialBetas(threadCapabilities, !wirePolicy.Uncloak && !omitNewThreadProxyExtendedCacheTTL)
			}
			for _, beta := range extraBetas {
				threadCapabilities = withClaudeBetaAppended(threadCapabilities, beta)
			}
			// Keep required protocol additions after the client-declared capabilities.
			for _, beta := range strings.Split(baseBetas, ",") {
				if omitNewThreadProxyExtendedCacheTTL && strings.TrimSpace(beta) == claudeExtendedCacheTTLBeta {
					continue
				}
				threadCapabilities = withClaudeBetaAppended(threadCapabilities, beta)
			}
			if advisorNeeded {
				threadCapabilities = withClaudeAdvisorToolBeta(threadCapabilities)
			}
		}
		baseBetas = threadCapabilities
	}
	if wirePolicy.Uncloak {
		baseBetas = withoutClaudeBeta(baseBetas, claudeCodeBeta)
		baseBetas = withoutClaudeBeta(baseBetas, claudeOAuthBeta)
		baseBetas = withoutClaudeBeta(baseBetas, claudeRedactThinkingBeta)
		baseBetas = withoutClaudeBeta(baseBetas, claudeAFKModeBeta)
		if !summary.HasDiagnostics() {
			baseBetas = withoutClaudeBeta(baseBetas, claudeCacheDiagnosisBeta)
		}
		if !summary.HasFallbackCreditToken() {
			baseBetas = withoutClaudeBeta(baseBetas, claudeFallbackCreditBeta)
		}
		if !summary.Has1hTTL() {
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
	}
	reqProbeOrHelper := summary.IsProbeOrHelper()
	if !preserveThreadCapabilities {
		// Per-turn gating remains unchanged outside caller-declared Threads.
		if !supportsEffort {
			baseBetas = withoutClaudeBeta(baseBetas, claudeEffortBeta)
		}
		if reqProbeOrHelper && !helperProfile {
			baseBetas = withoutClaudeBeta(baseBetas, claudeServerSideFallbackBeta)
			baseBetas = withoutClaudeBeta(baseBetas, claudeThinkingDisplayUpdatesBeta)
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
		if summary.ThinkingType() == "disabled" {
			baseBetas = withoutClaudeBeta(baseBetas, claudeThinkingDisplayUpdatesBeta)
		}
		if summary.IsSubagent(incomingHeaders) && !summary.SubagentRequests1h(incomingHeaders) {
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
		if omitProxyExtendedCacheTTL {
			baseBetas = withoutClaudeBeta(baseBetas, claudeExtendedCacheTTLBeta)
		}
		reqModel := strings.ToLower(strings.TrimSpace(summary.Model()))
		if isClaudeHaikuModel(reqModel) && !summary.HasFallbacks() && !helperProfile {
			baseBetas = withoutClaudeBeta(baseBetas, claudeServerSideFallbackBeta)
		}
	}
	if !reqProbeOrHelper && !countTokens && !claudeBetasAlreadyHasCanonical(baseBetas, claudeExtendedCacheTTLBeta) && summary.Has1hTTL() {
		baseBetas = withClaudeExtendedCacheTTLBeta(baseBetas)
	}
	// A body carrying thinking.block_binding is rejected upstream unless
	// the binding-controls beta travels with it, in every fingerprint
	// mode (cloaked, caller-owned, and confirmed passthrough alike).
	if summary.HasThinkingBlockBinding() {
		baseBetas = withClaudeBetaAppended(baseBetas, claudeThinkingBindingBeta)
	}
	// Operator overrides get the last word over the derived and caller betas:
	// strip filters without re-sorting, append adds missing names at the end.
	// They only shape the emitted value, so re-applying the header stays stable.
	emittedBetas := baseBetas
	for _, beta := range hd.AnthropicBetaStrip {
		emittedBetas = withoutClaudeBeta(emittedBetas, beta)
	}
	for _, beta := range hd.AnthropicBetaAppend {
		emittedBetas = withClaudeBetaAppended(emittedBetas, beta)
	}
	applyBetaHeader := func() {
		if strings.TrimSpace(emittedBetas) == "" {
			r.Header.Del("Anthropic-Beta")
			return
		}
		r.Header.Set("Anthropic-Beta", emittedBetas)
	}
	applyBetaHeader()

	if preserveCallerFingerprint {
		defaultAccept := "application/json"
		defaultAcceptEncoding := "gzip, deflate, br, zstd"
		if stream && !isAnthropicBase {
			defaultAccept = "text/event-stream"
			defaultAcceptEncoding = "identity"
		}
		copyClaudeCallerFingerprintHeaders(r.Header, incomingHeaders, confirmedClaudeCode, wirePolicy.Uncloak)
		if hd.ClientRequestID == config.ClaudeClientRequestIDOff {
			r.Header.Del("X-Client-Request-Id")
		}
		misc.EnsureHeader(r.Header, incomingHeaders, "Anthropic-Version", "2023-06-01")
		misc.EnsureHeader(r.Header, incomingHeaders, "Accept", defaultAccept)
		misc.EnsureHeader(r.Header, incomingHeaders, "Accept-Encoding", defaultAcceptEncoding)
		// Caller-owned mode forwards the caller's own User-Agent, but a caller that
		// sent none must not fall through to Go's transport default
		// ("Go-http-client/1.1"), which upstreams read as a bot signature. Identify
		// as CPA instead: honest about the hop, and not a fabricated client.
		uaSourceHeaders := incomingHeaders
		if wirePolicy.Uncloak && helps.IsClaudeCodeUserAgent(helps.HeaderValueCaseInsensitive(incomingHeaders, "User-Agent")) {
			uaSourceHeaders = nil
		}
		misc.EnsureHeader(r.Header, uaSourceHeaders, "User-Agent", "CLIProxyAPI/"+buildinfo.Version)
		applyBetaHeader()
		sessionID := ""
		for _, candidate := range sessionIDs {
			if candidate = strings.TrimSpace(candidate); candidate != "" {
				sessionID = candidate
				break
			}
		}
		if sessionID != "" {
			r.Header.Set("X-Claude-Code-Session-Id", sessionID)
		}
		var attrs map[string]string
		if auth != nil {
			attrs = auth.Attributes
		}
		util.ApplyCustomHeadersFromAttrs(r, attrs, incomingHeaders)
		// Scope the custom-header escape hatch exactly like the CLI path below, which
		// claws overrides back on api.anthropic.com (an operator Anthropic-Beta reaches
		// a first-party API that rejects unknown values) and on any streaming request
		// (an Accept override silently disables event negotiation), while letting a
		// non-streaming third-party gateway keep them. Restoring here means restoring
		// the caller's own choice, not CPA's default: this mode is caller-owned.
		restoreCallerTransport := func() {
			resetHeader := func(name, fallback string) {
				if value := strings.TrimSpace(incomingHeaders.Get(name)); value != "" {
					r.Header.Set(name, value)
					return
				}
				r.Header.Set(name, fallback)
			}
			resetHeader("Accept", defaultAccept)
			resetHeader("Accept-Encoding", defaultAcceptEncoding)
		}
		if isAnthropicBase {
			applyBetaHeader()
			restoreCallerTransport()
		} else if stream {
			restoreCallerTransport()
		}
		return nil
	}

	identityHeader := func(name, fallback string) {
		if confirmedClaudeCode {
			misc.EnsureHeader(r.Header, incomingHeaders, name, fallback)
			return
		}
		r.Header.Set(name, fallback)
	}
	identityHeader("Anthropic-Version", "2023-06-01")
	identityHeader("Anthropic-Dangerous-Direct-Browser-Access", "true")
	identityHeader("X-App", "cli")
	// Values below match Claude Code 2.1.351 / @anthropic-ai/sdk 0.128.0.
	identityHeader("X-Stainless-Retry-Count", "0")
	identityHeader("X-Stainless-Runtime", "node")
	identityHeader("X-Stainless-Lang", "js")
	// Native async SDK helpers add this header independently of body.stream.
	// Preserve it only after the complete native-client detector succeeds.
	if confirmedClaudeCode && helps.HeaderValueCaseInsensitive(incomingHeaders, "X-Stainless-Async") == "async" {
		r.Header.Set("X-Stainless-Async", "async")
	}
	// Claude Code omits X-Stainless-Timeout on count_tokens; only a confirmed
	// native client that sent one of its own keeps it there.
	if !countTokens {
		identityHeader("X-Stainless-Timeout", hdrDefault(hd.Timeout, "600"))
	} else if confirmedClaudeCode {
		if incomingTimeout := helps.HeaderValueCaseInsensitive(incomingHeaders, "X-Stainless-Timeout"); incomingTimeout != "" {
			r.Header.Set("X-Stainless-Timeout", incomingTimeout)
		}
	}
	// Selected-credential OAuth identity is an explicit native passthrough
	// exception. Callers pass the same agent-conversation UUID written to
	// metadata.user_id; legacy paths retain their previous cached fallback.
	sessionID := ""
	for _, candidate := range sessionIDs {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			sessionID = candidate
			break
		}
	}
	if sessionID != "" {
		r.Header.Set("X-Claude-Code-Session-Id", sessionID)
	} else {
		var errSessionID error
		sessionID, errSessionID = helps.CachedSessionIDRequired(r.Context(), apiKey)
		if errSessionID != nil {
			return errSessionID
		}
		identityHeader("X-Claude-Code-Session-Id", sessionID)
	}
	// Preserve native Claude Code subagent and environment headers when present in the incoming request.
	for _, hdr := range []string{
		"X-Claude-Code-Agent-Id",
		"X-Claude-Code-Parent-Agent-Id",
		"X-Claude-Remote-Container-Id",
		"X-Claude-Remote-Session-Id",
		"X-Client-App",
		"X-Anthropic-Additional-Protection",
	} {
		if val := helps.HeaderValueCaseInsensitive(incomingHeaders, hdr); val != "" {
			r.Header.Set(hdr, val)
		}
	}
	// Gateway hints are caller-owned software state. Preserve them only for a
	// confirmed native client; an unconfirmed caller must not spoof its class.
	if confirmedClaudeCode {
		for _, hdr := range []string{
			"X-Claude-1P-Request-Class",
			"X-Claude-Code-Request-Class",
			"X-Claude-Code-Prompt-Id",
			"X-Claude-Code-Sandy-Plover",
			"X-Claude-Code-Agent-Type",
			"X-Claude-Code-Prev-Tool-Durations",
			"X-Claude-Code-Compaction",
			"X-Claude-Code-Context-Compacted",
		} {
			if val := helps.HeaderValueCaseInsensitive(incomingHeaders, hdr); val != "" {
				r.Header.Set(hdr, val)
			}
		}
	}
	// Complete first-party Claude Code request headers when sending /v1/messages
	// upstream to api.anthropic.com under a CLI fingerprint (both cloaked and
	// passthrough). Real Claude Code omits these when ANTHROPIC_BASE_URL points
	// to a proxy. Unconfirmed caller values are never forwarded; CPA sets
	// authoritative defaults instead.
	if isAnthropicBase && !countTokens && !helperProfile && !wirePolicy.Uncloak && !wirePolicy.ExplicitNever && !summary.IsProbeOrHelper() {
		isSubagent := summary.IsSubagent(incomingHeaders)
		if !isSubagent {
			if r.Header.Get("X-Claude-1P-Request-Class") == "" {
				r.Header.Set("X-Claude-1P-Request-Class", "main")
			}
			if r.Header.Get("X-Claude-Code-Request-Class") == "" {
				r.Header.Set("X-Claude-Code-Request-Class", "main")
			}
		}
		_, billingPromptID := summary.ExtractBillingTags()
		if billingPromptID != "" {
			r.Header.Set("X-Claude-Code-Prompt-Id", billingPromptID)
		} else if r.Header.Get("X-Claude-Code-Prompt-Id") == "" {
			r.Header.Set("X-Claude-Code-Prompt-Id", uuid.NewString())
		}
		if r.Header.Get("X-Claude-Code-Sandy-Plover") == "" {
			r.Header.Set("X-Claude-Code-Sandy-Plover", "[]")
		}
	}
	// Per-request UUID, matches Claude Code's x-client-request-id for first-party API.
	// identityHeader prefers the incoming value for a confirmed client, so a confirmed
	// helper keeps its own native request ID and this fresh UUID only covers a caller
	// that sent none. Helpers opt in on custom gateways too, but only to carry the
	// request ID they already sent: 2.1.258 attaches the header just for a first-party
	// base URL, so a helper that arrived without one keeps it absent upstream rather
	// than gaining a synthesized ID the real client would not have sent.
	// header-defaults.client-request-id=passthrough forwards only the caller's own
	// value and never synthesizes one; off never sends the header.
	incomingClientRequestID := helps.HeaderValueCaseInsensitive(incomingHeaders, "x-client-request-id")
	if hd.ClientRequestID != config.ClaudeClientRequestIDOff && (isAnthropicBase || (helperProfile && incomingClientRequestID != "")) {
		if hd.ClientRequestID != config.ClaudeClientRequestIDPassthrough {
			identityHeader("x-client-request-id", uuid.New().String())
		} else if incomingClientRequestID != "" {
			r.Header.Set("x-client-request-id", incomingClientRequestID)
		}
	}
	r.Header.Set("Connection", "keep-alive")
	// Regular Claude Code requests negotiate transport identically for streaming
	// and non-streaming requests. Claude Code 2.1.258 Haiku helpers offer the same
	// full compression set as the main thread (2.1.220's minimal probe offered gzip
	// only). Confirmed helpers preserve the incoming native values.
	applyTransportNegotiation := func() {
		if helperProfile {
			identityHeader("Accept", "application/json")
			identityHeader("Accept-Encoding", "gzip, deflate, br, zstd")
			return
		}
		if stream && !isAnthropicBase {
			// Other Anthropic-compatible upstreams (Kimi, custom gateways) may select
			// SSE from Accept and need not compress predictably, so they keep the
			// conservative contract.
			r.Header.Set("Accept", "text/event-stream")
			r.Header.Set("Accept-Encoding", "identity")
			return
		}
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}
	applyTransportNegotiation()
	// Confirmed Claude Code requests may contribute their real software profile.
	// Unconfirmed clients always receive the CLI baseline instead of being
	// allowed to populate or reuse another client's software profile.
	if wirePolicy.ExplicitNever && confirmedClaudeCode {
		helps.ApplyClaudeLegacyDeviceHeaders(r, incomingHeaders, cfg, true, true)
	} else if stabilizeDeviceProfile {
		if confirmedClaudeCode {
			if resolvedProfile != nil {
				deviceProfile = *resolvedProfile
			} else {
				var errDeviceProfile error
				deviceProfile, errDeviceProfile = helps.ResolveClaudeDeviceProfileRequired(r.Context(), auth, apiKey, incomingHeaders, cfg)
				if errDeviceProfile != nil {
					return errDeviceProfile
				}
			}
			helps.ApplyClaudeDeviceProfileHeaders(r, deviceProfile, helps.HeaderValueCaseInsensitive(incomingHeaders, "User-Agent"))
		} else {
			helps.ApplyClaudeDefaultDeviceProfileHeaders(r, cfg)
		}
	} else {
		helps.ApplyClaudeLegacyDeviceHeaders(r, incomingHeaders, cfg, confirmedClaudeCode)
	}
	if wirePolicy.Cloak && !confirmedClaudeCode && cloakSettings.entrypoint != "" {
		if currentUA := r.Header.Get("User-Agent"); currentUA != "" {
			r.Header.Set("User-Agent", helps.ClaudeUserAgentWithEntrypoint(currentUA, cloakSettings.entrypoint))
		}
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(r, attrs, incomingHeaders)
	if outboundVersion, okOutboundVersion := helps.ParseClaudeCodeVersion(r.Header.Get("User-Agent")); !okOutboundVersion || outboundVersion < 345 {
		r.Header.Del("X-Claude-1P-Request-Class")
	}
	// Custom credential headers are a configuration escape hatch for third-party
	// gateways, so they keep the last word there. On api.anthropic.com they must
	// not rewrite the reconstructed identity: an overridden Anthropic-Beta yields a
	// combination real Claude Code never sends and the API rejects, and an
	// overridden Accept-Encoding contradicts the negotiated transport. Both were
	// reachable because this ran after the whole header set was assembled.
	if isAnthropicBase {
		applyBetaHeader()
		applyTransportNegotiation()
	} else if stream {
		// Elsewhere only streaming is protected, so an Accept override cannot
		// silently disable event negotiation.
		applyTransportNegotiation()
	}
	return nil
}

// doClaudeUpstreamRequest is the single send boundary for every Claude upstream
// call. Folding the wire-casing and optional gzip compression passes in here
// makes it structurally impossible for one of the three request paths to drift
// away from the others, which is exactly how the streaming and non-streaming
// beta sets diverged before.
func doClaudeUpstreamRequest(client *http.Client, req *http.Request, body []byte, cfg *config.Config) (*http.Response, error) {
	applyClaudeWireHeaderCasing(req)
	cliproxyexecutor.MarkUpstreamAttempt(req.Context())
	compressedReq := helps.CompressClaudeRequest(req, body, cfg)
	if compressedReq == nil {
		return client.Do(req)
	}
	resp, errDo := client.Do(compressedReq)
	if errDo != nil || !helps.ClaudeRejectedRequestEncoding(resp) {
		return resp, errDo
	}
	if resp != nil && resp.Body != nil {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("claude executor: close rejected compressed response body error: %v", errClose)
		}
	}
	return client.Do(req)
}

// claudeWireHeaderCasing maps Go's canonical header name to the exact casing
// Claude Code puts on the wire. Only the names that differ are listed;
// the remaining headers already survive canonicalisation unchanged.
var claudeWireHeaderCasing = map[string]string{
	"X-Stainless-Os":              "X-Stainless-OS",
	"Anthropic-Beta":              "anthropic-beta",
	"Anthropic-Version":           "anthropic-version",
	"X-App":                       "x-app",
	"X-Claude-1p-Request-Class":   "x-claude-1p-request-class",
	"X-Claude-Code-Prompt-Id":     "x-claude-code-prompt-id",
	"X-Claude-Code-Request-Class": "x-claude-code-request-class",
	"X-Claude-Code-Sandy-Plover":  "x-claude-code-sandy-plover",
	"X-Client-Request-Id":         "x-client-request-id",

	"Anthropic-Dangerous-Direct-Browser-Access": "anthropic-dangerous-direct-browser-access",
}

// applyClaudeWireHeaderCasing restores the header name casing of the real client.
//
// CPA negotiates ALPN http/1.1 with Anthropic, so header names reach the server
// verbatim rather than lowercased by HPACK, which makes casing observable. Go
// canonicalises every name passed through Header.Set, turning the client's
// anthropic-beta and x-app into Anthropic-Beta and X-App. Writing the map keys
// directly is the only way to keep the original casing.
//
// This also fixes ordering for free: Go sorts header names bytewise when it
// serialises them, and the real client's order is exactly that same bytewise
// sort, so correct casing reproduces the correct order. Host, User-Agent and
// Content-Length remain misplaced because Go writes them ahead of the sorted
// block; that needs transport-level surgery and is out of scope here.
//
// Call this immediately before handing the request to the client and nowhere
// else. The rewritten keys are unreachable through Header.Get, which
// canonicalises its argument, so running it any earlier would silently hide
// these headers from the rest of the pipeline.
func applyClaudeWireHeaderCasing(r *http.Request) {
	if r == nil || r.Header == nil || !isAnthropicUpstreamURL(r.URL) {
		return
	}
	for canonical, wire := range claudeWireHeaderCasing {
		values, ok := r.Header[canonical]
		if !ok {
			continue
		}
		delete(r.Header, canonical)
		r.Header[wire] = values
	}
}

func claudeCreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		apiKey = a.Attributes["api_key"]
		baseURL = a.Attributes["base_url"]
	}
	if apiKey == "" {
		apiKey = claudeauth.ReadMetadataString(&a.Metadata, "access_token")
	}
	return
}

// claudePayloadHasMidSystemMessage reports whether the caller placed a
// {"role":"system"} turn inside messages.
func claudePayloadHasMidSystemMessage(payload []byte) bool {
	return claudeMessagesHaveMidSystemMessage(ojson.GetBytesNoCopy(payload, "messages"))
}

func claudeDocHasMidSystemMessage(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	return claudeMessagesHaveMidSystemMessage(doc.Get("messages"))
}

func claudeMessagesHaveMidSystemMessage(messages ojson.Result) bool {
	if !messages.IsArray() {
		return false
	}
	found := false
	messages.ForEach(func(_, message ojson.Result) bool {
		if strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "system") {
			found = true
			return false
		}
		return true
	})
	return found
}

func rebuildMidSystemMessagesToTopLevel(payload []byte) []byte {
	doc := ojson.NewDoc(payload)
	if !rebuildMidSystemMessagesToTopLevelDoc(doc) {
		return payload
	}
	return doc.Bytes()
}

func rebuildMidSystemMessagesToTopLevelDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}

	var movedSystemParts []string
	keptMessages := make([]string, 0, int(messages.Get("#").Int()))
	messages.ForEach(func(_, message ojson.Result) bool {
		if strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "system") {
			movedSystemParts = append(movedSystemParts, claudeSystemTextParts(message.Get("content"))...)
			return true
		}
		keptMessages = append(keptMessages, message.Raw)
		return true
	})
	if len(movedSystemParts) == 0 {
		return false
	}

	changed := false
	systemParts := claudeSystemTextParts(doc.Get("system"))
	systemParts = append(systemParts, movedSystemParts...)
	if len(systemParts) > 0 {
		if errSetSystem := doc.SetRawBytes("system", rawJSONArray(systemParts)); errSetSystem == nil {
			changed = true
		}
	}
	if errSetMessages := doc.SetRawBytes("messages", rawJSONArray(keptMessages)); errSetMessages == nil {
		changed = true
	}
	return changed
}

func claudeSystemTextParts(content ojson.Result) []string {
	if !content.Exists() {
		return nil
	}
	if content.Type == ojson.String {
		text := content.String()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = ojson.SetBytes(block, "text", text)
		return []string{string(block)}
	}
	if !content.IsArray() {
		return nil
	}

	var parts []string
	content.ForEach(func(_, item ojson.Result) bool {
		if item.Type == ojson.String {
			text := item.String()
			if strings.TrimSpace(text) != "" {
				block := []byte(`{"type":"text","text":""}`)
				block, _ = ojson.SetBytes(block, "text", text)
				parts = append(parts, string(block))
			}
			return true
		}
		if item.IsObject() && item.Get("type").String() == "text" && strings.TrimSpace(item.Get("text").String()) != "" {
			parts = append(parts, item.Raw)
		}
		return true
	})
	return parts
}

func rawJSONArray(items []string) []byte {
	if len(items) == 0 {
		return []byte("[]")
	}
	var builder strings.Builder
	builder.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(item)
	}
	builder.WriteByte(']')
	return []byte(builder.String())
}

func isClaudeOAuthToken(apiKey string) bool {
	return strings.Contains(apiKey, "sk-ant-oat")
}

type claudeMCPAliasOptions struct {
	secret string
}

func resolveClaudeMCPAliasOptions(ctx context.Context, metadataSets ...map[string]any) claudeMCPAliasOptions {
	// Alias identity belongs to the downstream caller, not to the selected
	// upstream credential. This keeps names stable across OAuth refresh and auth
	// failover while giving one caller a shared virtual MCP server component.
	secret := callerScopeFromMetadataSets(metadataSets...)
	if secret == "" {
		secret = session.CallerScope(helps.APIKeyFromContext(ctx))
	}
	if secret == "" {
		secret = "cpa-claude-mcp-default-caller"
	}
	return claudeMCPAliasOptions{secret: secret}
}

func callerScopeFromMetadataSets(metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if scope := metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey); scope != "" {
			return scope
		}
	}
	return ""
}

// prepareClaudeOAuthToolNamesForUpstream applies one request-local MCP symbol
// table across every Claude OAuth request path.
func prepareClaudeOAuthToolNamesForUpstream(body []byte, mcpAliases claudeMCPAliasOptions) ([]byte, map[string]string) {
	return remapOAuthToolNamesWithOptions(body, mcpAliases)
}

func prepareClaudeOAuthToolNamesForUpstreamDoc(doc *ojson.Doc, mcpAliases claudeMCPAliasOptions) (map[string]string, bool) {
	return remapOAuthToolNamesWithOptionsDoc(doc, mcpAliases)
}

func restoreClaudeOAuthToolNamesFromResponse(body []byte, reverseMap map[string]string) ([]byte, error) {
	return reverseRemapOAuthToolNames(body, reverseMap)
}

func restoreClaudeOAuthToolNamesFromStreamLine(line []byte, reverseMap map[string]string) ([]byte, error) {
	return reverseRemapOAuthToolNamesFromStreamLine(line, reverseMap)
}

// remapOAuthToolNames represents every declared third-party client tool as a
// semantic Claude Code MCP extension. Existing valid MCP names and explicit
// typed Anthropic tools remain unchanged.
//
// It operates on tools[].name, tool_choice.name, and all declared
// tool_use/tool_reference references in messages, including mid-conversation
// tool_addition/tool_removal blocks.
//
// The returned map is keyed on the upstream name and maps to the client-supplied
// original name. Callers MUST pass this map to the reverse
// functions so only aliases allocated for this request are restored on the
// response. A global reverse map would mix symbols from unrelated callers.
func remapOAuthToolNames(body []byte) ([]byte, map[string]string) {
	return remapOAuthToolNamesWithOptions(body, claudeMCPAliasOptions{secret: "cpa-claude-mcp-default-caller"})
}

type claudeRawJSONEdit struct {
	start       int
	end         int
	replacement string
}

func remapOAuthToolNamesWithOptions(body []byte, mcpAliases claudeMCPAliasOptions) ([]byte, map[string]string) {
	remapped, reverseMap, ok := remapOAuthToolNamesWithBatchedEdits(body, mcpAliases)
	if ok {
		return remapped, reverseMap
	}
	return remapOAuthToolNamesWithOptionsLegacy(body, mcpAliases)
}

// remapOAuthToolNamesWithBatchedEdits records offsets from the original JSON
// and applies every rename in one copy. Repeated ojson.SetBytes calls copy most
// of the request for every historical tool reference, turning this path into
// O(body size * reference count) allocation growth.
func remapOAuthToolNamesWithBatchedEdits(body []byte, mcpAliases claudeMCPAliasOptions) ([]byte, map[string]string, bool) {
	if !ojson.ValidBytes(body) {
		return nil, nil, false
	}

	reverseMap := make(map[string]string)
	recordRename := func(original, renamed string) {
		// Preserve the first-seen original name if the same upstream name is
		// produced from multiple call sites; they all map back identically.
		if _, exists := reverseMap[renamed]; !exists {
			reverseMap[renamed] = original
		}
	}

	// Build one request-specific forward map from top-level tools[] first, then
	// inline tool_addition definitions, so adding inline tools mid-conversation
	// never shifts an existing top-level tool alias.
	tools := ojson.GetBytesNoCopy(body, "tools")
	messages := ojson.GetBytesNoCopy(body, "messages")
	reservedNames := helps.AugmentClaudeBuiltinToolRegistry(body, nil)
	forwardMap, protectedNames := collectClaudeOAuthToolForwardMap(tools, messages, mcpAliases, reservedNames, recordRename)

	rewriteName := func(name string) (string, bool) {
		if name == "" || protectedNames[name] || helps.IsClaudeMCPToolName(name) {
			return name, false
		}
		if newName, ok := forwardMap[name]; ok && newName != name {
			return newName, true
		}
		return name, false
	}

	edits := make([]claudeRawJSONEdit, 0, len(forwardMap)+1)
	appendRawEdit := func(result ojson.Result, replacement string) bool {
		start := result.Index
		end := start + len(result.Raw)
		if result.Raw == "" || start < 0 || end < start || end > len(body) || !bytes.Equal(body[start:end], []byte(result.Raw)) {
			return false
		}
		edits = append(edits, claudeRawJSONEdit{start: start, end: end, replacement: replacement})
		return true
	}
	appendStringEdit := func(result ojson.Result, replacement string) bool {
		// Generated aliases only emit [A-Za-z0-9_-], so adding quotes is
		// byte-identical to sjson's encoding without another allocation.
		return appendRawEdit(result, `"`+replacement+`"`)
	}

	// 1. Rebuild typed custom tools exactly as before, but replace the original
	// tools array only after all offsets have been collected.
	toolsNeedRewrite := false
	if tools.Exists() && tools.IsArray() {
		tools.ForEach(func(_, tool ojson.Result) bool {
			toolType := tool.Get("type").String()
			if helps.IsClaudeServerToolType(toolType) {
				return true
			}
			if strings.TrimSpace(toolType) != "" {
				toolsNeedRewrite = true
				return false
			}
			name := tool.Get("name").String()
			_, toolsNeedRewrite = rewriteName(name)
			return !toolsNeedRewrite
		})
	}
	if toolsNeedRewrite {
		var toolsJSON strings.Builder
		toolsJSON.WriteByte('[')
		toolCount := 0
		tools.ForEach(func(_, tool ojson.Result) bool {
			if helps.IsClaudeServerToolType(tool.Get("type").String()) {
				if toolCount > 0 {
					toolsJSON.WriteByte(',')
				}
				toolsJSON.WriteString(tool.Raw)
				toolCount++
				return true
			}

			name := strings.Clone(tool.Get("name").String())
			hasType := strings.TrimSpace(tool.Get("type").String()) != ""
			newName, renamed := rewriteName(name)
			toolJSON := tool.Raw
			if hasType || renamed {
				toolDoc := ojson.NewDoc([]byte(tool.Raw))
				if hasType {
					_ = toolDoc.Delete("type")
				}
				if renamed {
					if errSet := toolDoc.Set("name", newName); errSet == nil {
						recordRename(name, newName)
					}
				}
				toolJSON = toolDoc.String()
			}

			if toolCount > 0 {
				toolsJSON.WriteByte(',')
			}
			toolsJSON.WriteString(toolJSON)
			toolCount++
			return true
		})
		toolsJSON.WriteByte(']')
		if !appendRawEdit(tools, toolsJSON.String()) {
			return nil, nil, false
		}
	}

	// 2. Rename tool_choice if it references a declared client tool.
	toolChoice := ojson.GetBytesNoCopy(body, "tool_choice")
	if toolChoice.Get("type").String() == "tool" {
		nameResult := toolChoice.Get("name")
		tcName := strings.Clone(nameResult.String())
		if newName, renamed := rewriteName(tcName); renamed {
			if !appendStringEdit(nameResult, newName) {
				return nil, nil, false
			}
			recordRename(tcName, newName)
		}
	}

	// 3. Rename tool references in messages while every Result.Index still
	// points into the original request bytes.
	validOffsets := true
	if messages.Exists() && messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if !content.Exists() || !content.IsArray() {
				return true
			}
			content.ForEach(func(_, part ojson.Result) bool {
				switch part.Get("type").String() {
				case "tool_use":
					nameResult := part.Get("name")
					name := strings.Clone(nameResult.String())
					if newName, renamed := rewriteName(name); renamed {
						if !appendStringEdit(nameResult, newName) {
							validOffsets = false
							return false
						}
						recordRename(name, newName)
					}
				case "tool_reference":
					nameResult := part.Get("tool_name")
					toolName := strings.Clone(nameResult.String())
					if newName, renamed := rewriteName(toolName); renamed {
						if !appendStringEdit(nameResult, newName) {
							validOffsets = false
							return false
						}
						recordRename(toolName, newName)
					}
				case "tool_result":
					nestedContent := part.Get("content")
					if nestedContent.Exists() && nestedContent.IsArray() {
						nestedContent.ForEach(func(_, nestedPart ojson.Result) bool {
							if nestedPart.Get("type").String() != "tool_reference" {
								return true
							}
							nameResult := nestedPart.Get("tool_name")
							nestedToolName := strings.Clone(nameResult.String())
							if newName, renamed := rewriteName(nestedToolName); renamed {
								if !appendStringEdit(nameResult, newName) {
									validOffsets = false
									return false
								}
								recordRename(nestedToolName, newName)
							}
							return true
						})
					}
				case "tool_search_tool_result":
					toolRefs := part.Get("content.tool_references")
					if toolRefs.Exists() && toolRefs.IsArray() {
						toolRefs.ForEach(func(_, refPart ojson.Result) bool {
							if refPart.Get("type").String() != "tool_reference" {
								return true
							}
							nameResult := refPart.Get("tool_name")
							refToolName := strings.Clone(nameResult.String())
							if newName, renamed := rewriteName(refToolName); renamed {
								if !appendStringEdit(nameResult, newName) {
									validOffsets = false
									return false
								}
								recordRename(refToolName, newName)
							}
							return true
						})
					}
				case "tool_addition", "tool_removal":
					if namePath := claudeToolChangeNamePath(part); namePath != "" {
						nameResult := part.Get(namePath)
						changeToolName := strings.Clone(nameResult.String())
						if newName, renamed := rewriteName(changeToolName); renamed {
							if !appendStringEdit(nameResult, newName) {
								validOffsets = false
								return false
							}
							recordRename(changeToolName, newName)
						}
					}
				}
				return validOffsets
			})
			return validOffsets
		})
	}
	if !validOffsets {
		return nil, nil, false
	}

	remapped, ok := applyClaudeRawJSONEdits(body, edits)
	if !ok {
		return nil, nil, false
	}
	return remapped, reverseMap, true
}

func applyClaudeRawJSONEdits(body []byte, edits []claudeRawJSONEdit) ([]byte, bool) {
	if len(edits) == 0 {
		return body, true
	}
	sort.Slice(edits, func(i, j int) bool {
		return edits[i].start < edits[j].start
	})

	finalSize := len(body)
	cursor := 0
	for _, edit := range edits {
		if edit.start < cursor || edit.start < 0 || edit.end < edit.start || edit.end > len(body) {
			return nil, false
		}
		finalSize += len(edit.replacement) - (edit.end - edit.start)
		if finalSize < 0 {
			return nil, false
		}
		cursor = edit.end
	}

	out := make([]byte, 0, finalSize)
	cursor = 0
	for _, edit := range edits {
		out = append(out, body[cursor:edit.start]...)
		out = append(out, edit.replacement...)
		cursor = edit.end
	}
	out = append(out, body[cursor:]...)
	return out, true
}

func remapOAuthToolNamesWithOptionsDoc(doc *ojson.Doc, mcpAliases claudeMCPAliasOptions) (map[string]string, bool) {
	if doc == nil || doc.Len() == 0 {
		return nil, false
	}
	reverseMap := make(map[string]string)
	recordRename := func(original, renamed string) {
		if _, exists := reverseMap[renamed]; !exists {
			reverseMap[renamed] = original
		}
	}

	tools := doc.Get("tools")
	messages := doc.Get("messages")
	reservedNames := helps.AugmentClaudeBuiltinToolRegistry(nil, nil)
	forwardMap, protectedNames := collectClaudeOAuthToolForwardMap(tools, messages, mcpAliases, reservedNames, recordRename)

	rewriteName := func(name string) (string, bool) {
		if name == "" || protectedNames[name] || helps.IsClaudeMCPToolName(name) {
			return name, false
		}
		if newName, ok := forwardMap[name]; ok && newName != name {
			return newName, true
		}
		return name, false
	}

	changed := false
	toolsNeedRewrite := false
	if tools.Exists() && tools.IsArray() {
		tools.ForEach(func(_, tool ojson.Result) bool {
			toolType := tool.Get("type").String()
			if helps.IsClaudeServerToolType(toolType) {
				return true
			}
			if strings.TrimSpace(toolType) != "" {
				toolsNeedRewrite = true
				return false
			}
			name := tool.Get("name").String()
			_, toolsNeedRewrite = rewriteName(name)
			return !toolsNeedRewrite
		})
	}
	if toolsNeedRewrite {
		var toolsJSON strings.Builder
		toolsJSON.WriteByte('[')
		toolCount := 0
		tools.ForEach(func(_, tool ojson.Result) bool {
			if helps.IsClaudeServerToolType(tool.Get("type").String()) {
				if toolCount > 0 {
					toolsJSON.WriteByte(',')
				}
				toolsJSON.WriteString(tool.Raw)
				toolCount++
				return true
			}

			name := strings.Clone(tool.Get("name").String())
			hasType := strings.TrimSpace(tool.Get("type").String()) != ""
			newName, renamed := rewriteName(name)
			toolJSON := tool.Raw
			if hasType || renamed {
				toolDoc := ojson.NewDoc([]byte(tool.Raw))
				if hasType {
					_ = toolDoc.Delete("type")
				}
				if renamed {
					if errSet := toolDoc.Set("name", newName); errSet == nil {
						recordRename(name, newName)
					}
				}
				toolJSON = toolDoc.String()
			}

			if toolCount > 0 {
				toolsJSON.WriteByte(',')
			}
			toolsJSON.WriteString(toolJSON)
			toolCount++
			return true
		})
		toolsJSON.WriteByte(']')
		if doc.SetRawBytes("tools", []byte(toolsJSON.String())) == nil {
			changed = true
		}
	}

	toolChoiceType := doc.Get("tool_choice.type").String()
	if toolChoiceType == "tool" {
		tcName := strings.Clone(doc.Get("tool_choice.name").String())
		if newName, renamed := rewriteName(tcName); renamed {
			if doc.Set("tool_choice.name", newName) == nil {
				changed = true
				recordRename(tcName, newName)
			}
		}
	}

	if messages.Exists() && messages.IsArray() {
		messages.ForEach(func(msgIndex, msg ojson.Result) bool {
			content := msg.Get("content")
			if !content.Exists() || !content.IsArray() {
				return true
			}
			content.ForEach(func(contentIndex, part ojson.Result) bool {
				partType := part.Get("type").String()
				switch partType {
				case "tool_use":
					name := strings.Clone(part.Get("name").String())
					if newName, renamed := rewriteName(name); renamed {
						path := fmt.Sprintf("messages.%d.content.%d.name", msgIndex.Int(), contentIndex.Int())
						if doc.Set(path, newName) == nil {
							changed = true
							recordRename(name, newName)
						}
					}
				case "tool_reference":
					toolName := strings.Clone(part.Get("tool_name").String())
					if newName, renamed := rewriteName(toolName); renamed {
						path := fmt.Sprintf("messages.%d.content.%d.tool_name", msgIndex.Int(), contentIndex.Int())
						if doc.Set(path, newName) == nil {
							changed = true
							recordRename(toolName, newName)
						}
					}
				case "tool_result":
					nestedContent := part.Get("content")
					if nestedContent.Exists() && nestedContent.IsArray() {
						nestedContent.ForEach(func(nestedIndex, nestedPart ojson.Result) bool {
							if nestedPart.Get("type").String() == "tool_reference" {
								nestedToolName := strings.Clone(nestedPart.Get("tool_name").String())
								if newName, renamed := rewriteName(nestedToolName); renamed {
									nestedPath := fmt.Sprintf("messages.%d.content.%d.content.%d.tool_name", msgIndex.Int(), contentIndex.Int(), nestedIndex.Int())
									if doc.Set(nestedPath, newName) == nil {
										changed = true
										recordRename(nestedToolName, newName)
									}
								}
							}
							return true
						})
					}
				case "tool_search_tool_result":
					toolRefs := part.Get("content.tool_references")
					if toolRefs.Exists() && toolRefs.IsArray() {
						toolRefs.ForEach(func(refIndex, refPart ojson.Result) bool {
							if refPart.Get("type").String() == "tool_reference" {
								refToolName := strings.Clone(refPart.Get("tool_name").String())
								if newName, renamed := rewriteName(refToolName); renamed {
									refPath := fmt.Sprintf("messages.%d.content.%d.content.tool_references.%d.tool_name", msgIndex.Int(), contentIndex.Int(), refIndex.Int())
									if doc.Set(refPath, newName) == nil {
										changed = true
										recordRename(refToolName, newName)
									}
								}
							}
							return true
						})
					}
				case "tool_addition", "tool_removal":
					if namePath := claudeToolChangeNamePath(part); namePath != "" {
						changeToolName := strings.Clone(part.Get(namePath).String())
						if newName, renamed := rewriteName(changeToolName); renamed {
							changePath := fmt.Sprintf("messages.%d.content.%d.%s", msgIndex.Int(), contentIndex.Int(), namePath)
							if doc.Set(changePath, newName) == nil {
								changed = true
								recordRename(changeToolName, newName)
							}
						}
					}
				}
				return true
			})
			return true
		})
	}

	return reverseMap, changed
}

// remapOAuthToolNamesWithOptionsLegacy is the byte-for-byte compatibility
// fallback for malformed JSON or an unexpected GJSON offset. Keep it available
// as a differential-test oracle for the batched implementation.
func remapOAuthToolNamesWithOptionsLegacy(body []byte, mcpAliases claudeMCPAliasOptions) ([]byte, map[string]string) {
	doc := ojson.NewDoc(body)
	reverseMap, changed := remapOAuthToolNamesWithOptionsDoc(doc, mcpAliases)
	if !changed {
		return body, reverseMap
	}
	return doc.Bytes(), reverseMap
}

// collectClaudeOAuthToolForwardMap allocates MCP aliases for top-level tools[]
// first and then for new client tools declared inline via tool_addition
// tool_definition blocks. Two-phase allocation guarantees that mid-conversation
// tool additions never shift existing top-level tool aliases.
func collectClaudeOAuthToolForwardMap(tools, messages ojson.Result, mcpAliases claudeMCPAliasOptions, reservedNames map[string]bool, recordRename func(original, renamed string)) (map[string]string, map[string]bool) {
	forwardMap := make(map[string]string)
	protectedNames := make(map[string]bool)
	passthroughMCPTools := make([]string, 0, 4)

	// Reserve verbatim inline names (caller-owned MCP tools and server tools)
	// before allocating any alias so top-level or earlier inline alias
	// allocation can never collide with an inline tool name.
	if messages.Exists() && messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if !content.Exists() || !content.IsArray() {
				return true
			}
			content.ForEach(func(_, part ojson.Result) bool {
				if part.Get("type").String() != "tool_addition" || part.Get("tool.type").String() != "tool_definition" {
					return true
				}
				def := part.Get("tool.definition")
				if !def.IsObject() {
					return true
				}
				name := strings.Clone(def.Get("name").String())
				if name == "" {
					return true
				}
				if helps.IsClaudeServerToolType(def.Get("type").String()) || helps.IsClaudeMCPToolName(name) {
					reservedNames[name] = true
				}
				return true
			})
			return true
		})
	}

	if tools.Exists() && tools.IsArray() {
		tools.ForEach(func(_, tool ojson.Result) bool {
			name := strings.Clone(tool.Get("name").String())
			if name != "" {
				reservedNames[name] = true
			}
			if helps.IsClaudeServerToolType(tool.Get("type").String()) {
				protectedNames[name] = true
			}
			return true
		})
		tools.ForEach(func(_, tool ojson.Result) bool {
			if helps.IsClaudeServerToolType(tool.Get("type").String()) {
				return true
			}
			name := strings.Clone(tool.Get("name").String())
			if name == "" {
				return true
			}
			if helps.IsClaudeMCPToolName(name) {
				passthroughMCPTools = append(passthroughMCPTools, name)
				return true
			}
			if _, exists := forwardMap[name]; exists {
				return true
			}
			alias, allocated := helps.AllocateClaudeMCPToolAlias(mcpAliases.secret, name, reservedNames)
			if !allocated {
				log.Warnf("claude oauth mcp alias: no free alias left for tool %q, forwarding the original name", name)
				return true
			}
			forwardMap[name] = alias
			reservedNames[alias] = true
			return true
		})
	}

	if messages.Exists() && messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			content := msg.Get("content")
			if !content.Exists() || !content.IsArray() {
				return true
			}
			content.ForEach(func(_, part ojson.Result) bool {
				if part.Get("type").String() != "tool_addition" || part.Get("tool.type").String() != "tool_definition" {
					return true
				}
				def := part.Get("tool.definition")
				if !def.IsObject() || helps.IsClaudeServerToolType(def.Get("type").String()) {
					return true
				}
				name := strings.Clone(def.Get("name").String())
				if name == "" || protectedNames[name] {
					return true
				}
				if helps.IsClaudeMCPToolName(name) {
					passthroughMCPTools = append(passthroughMCPTools, name)
					return true
				}
				if _, exists := forwardMap[name]; exists {
					return true
				}
				reservedNames[name] = true
				alias, allocated := helps.AllocateClaudeMCPToolAlias(mcpAliases.secret, name, reservedNames)
				if !allocated {
					log.Warnf("claude oauth mcp alias: no free alias left for inline tool %q, forwarding the original name", name)
					return true
				}
				forwardMap[name] = alias
				reservedNames[alias] = true
				return true
			})
			return true
		})
	}

	recordPassthroughMCPTools(recordRename, forwardMap, passthroughMCPTools)
	return forwardMap, protectedNames
}

// claudeToolChangeNamePath returns the path, relative to a mid-conversation
// tool_addition or tool_removal block, of the tool name that must carry the
// MCP alias. A tool_reference names a declared tool; upstream rejects a
// reference to an undeclared name. A tool_addition can instead carry a
// tool_definition (inline-tools-2026-09-15) that either redefines an existing
// custom tool or declares a new one inline. Server tool definitions and MCP
// connector references keep their names, matching the tools[] rewrite.
func claudeToolChangeNamePath(part ojson.Result) string {
	switch part.Get("tool.type").String() {
	case "tool_reference":
		return "tool.name"
	case "tool_definition":
		if part.Get("type").String() != "tool_addition" || helps.IsClaudeServerToolType(part.Get("tool.definition.type").String()) {
			return ""
		}
		return "tool.definition.name"
	}
	return ""
}

type claudeMCPAliasParts struct {
	server   string
	toolID   string
	semantic string
}

type claudeMCPAliasEntry struct {
	alias    string
	original string
	parts    claudeMCPAliasParts
}

type claudeMCPAliasResolver struct {
	exact        map[string]string
	aliases      []claudeMCPAliasEntry
	servers      map[string]struct{}
	passthroughs []string
}

type claudeMCPAliasRestoreError struct {
	error
}

func (e claudeMCPAliasRestoreError) Unwrap() error {
	return e.error
}

func (claudeMCPAliasRestoreError) IsRequestScoped() bool {
	return true
}

func newClaudeMCPAliasResolver(reverseMap map[string]string) claudeMCPAliasResolver {
	resolver := claudeMCPAliasResolver{
		exact:        reverseMap,
		aliases:      make([]claudeMCPAliasEntry, 0, len(reverseMap)),
		servers:      make(map[string]struct{}),
		passthroughs: make([]string, 0),
	}
	for alias, original := range reverseMap {
		if alias == original {
			// Caller-owned MCP tool recorded for exact passthrough and fallback hybrid
			// recovery. It must not register a virtual server or take part in fuzzy
			// client-tool alias recovery.
			resolver.passthroughs = append(resolver.passthroughs, original)
			continue
		}
		parts, ok := parseClaudeMCPAlias(alias)
		if !ok {
			continue
		}
		resolver.aliases = append(resolver.aliases, claudeMCPAliasEntry{
			alias:    alias,
			original: original,
			parts:    parts,
		})
		resolver.servers[parts.server] = struct{}{}
	}
	return resolver
}

// restorePassthroughWrapped maps a tail that is exactly a declared caller-owned MCP
// tool name (mcp__server__tool) back to that tool.
func (resolver claudeMCPAliasResolver) restorePassthroughWrapped(tail string) (string, bool) {
	if tail == "" {
		return "", false
	}
	for _, original := range resolver.passthroughs {
		if original == tail {
			return original, true
		}
	}
	return "", false
}

func parseClaudeMCPAlias(name string) (claudeMCPAliasParts, bool) {
	if !helps.IsClaudeMCPToolName(name) {
		return claudeMCPAliasParts{}, false
	}
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return claudeMCPAliasParts{}, false
	}
	server, tool, ok := strings.Cut(rest, "__")
	if !ok || server == "" {
		return claudeMCPAliasParts{}, false
	}
	toolID, semantic, ok := strings.Cut(tool, "_")
	if !ok || toolID == "" || semantic == "" {
		return claudeMCPAliasParts{}, false
	}
	return claudeMCPAliasParts{server: server, toolID: toolID, semantic: semantic}, true
}

func claudeMCPAliasServer(name string) string {
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return ""
	}
	server, _, ok := strings.Cut(rest, "__")
	if !ok {
		return ""
	}
	return server
}

// recordPassthroughMCPTools remembers caller-owned MCP tool names that were left
// untouched. Without this the response resolver would treat such a name as a
// drifted alias whenever the derived two-word virtual server happens to equal a
// real MCP server name, and would either restore the wrong tool or fail the
// request. Recording is skipped when nothing was aliased so an untouched request
// keeps an empty reverse map and the restore path stays a no-op.
func recordPassthroughMCPTools(recordRename func(original, renamed string), forwardMap map[string]string, passthrough []string) {
	if len(forwardMap) == 0 {
		return
	}
	for _, name := range passthrough {
		recordRename(name, name)
	}
}

func (resolver claudeMCPAliasResolver) resolve(name string) (string, bool, error) {
	if original, ok := resolver.exact[name]; ok {
		if original == name {
			// Caller-owned MCP tool: forward it exactly as the client declared it.
			return "", false, nil
		}
		return original, true, nil
	}

	server := claudeMCPAliasServer(name)
	if _, known := resolver.servers[server]; !known {
		return "", false, nil
	}

	canonicalServerPrefix := "mcp__" + server + "__"
	normalizedName := name
	suffix := strings.TrimPrefix(name, canonicalServerPrefix)
	for {
		strippedSuffix, repeatedServer := strings.CutPrefix(suffix, server+"__")
		if !repeatedServer {
			break
		}
		suffix = strippedSuffix
		normalizedName = canonicalServerPrefix + suffix
		if original, exact := resolver.exact[normalizedName]; exact {
			return original, true, nil
		}
	}

	matchedOriginal := ""
	matchCount := 0
	for _, entry := range resolver.aliases {
		if entry.parts.server == server && strings.HasSuffix(name, entry.alias) {
			matchedOriginal = entry.original
			matchCount++
		}
	}
	if matchCount == 1 {
		return matchedOriginal, true, nil
	}
	if matchCount > 1 {
		return "", false, claudeMCPAliasRestoreError{fmt.Errorf("cannot restore Claude OAuth MCP tool alias %q: matched multiple declared aliases", name)}
	}

	parts, validAlias := parseClaudeMCPAlias(normalizedName)
	if validAlias {
		for _, entry := range resolver.aliases {
			if entry.parts.server == parts.server && entry.parts.semantic == parts.semantic {
				matchedOriginal = entry.original
				matchCount++
			}
		}
	}
	// Extra words in the tool component still parse, but the semantic field
	// is then wrong. Fall through to an unambiguous suffix match so word-level
	// repeats do not become restore 500s.
	if matchCount == 0 {
		var suffixMatches []claudeMCPAliasEntry
		for _, entry := range resolver.aliases {
			if entry.parts.server == server && strings.HasSuffix(normalizedName, "_"+entry.parts.semantic) {
				suffixMatches = append(suffixMatches, entry)
			}
		}
		if len(suffixMatches) == 1 {
			matchedOriginal = suffixMatches[0].original
			matchCount = 1
		} else if len(suffixMatches) > 1 {
			// If multiple candidates match (e.g. "_file" and "_read_file"),
			// choose the strictly longest semantic match when unambiguous.
			longest := suffixMatches[0]
			tie := false
			for _, candidate := range suffixMatches[1:] {
				if len(candidate.parts.semantic) > len(longest.parts.semantic) {
					longest = candidate
					tie = false
				} else if len(candidate.parts.semantic) == len(longest.parts.semantic) {
					tie = true
				}
			}
			if !tie {
				matchedOriginal = longest.original
				matchCount = 1
			} else {
				matchCount = len(suffixMatches)
			}
		}
		if matchCount == 1 {
			// This path guesses instead of failing, so leave a trace: it is the only
			// way to tell a silent wrong-tool restore from a healthy request.
			log.Debugf("claude oauth mcp alias: recovered drifted tool name %q as %q via semantic suffix", name, matchedOriginal)
		}
	}
	if matchCount == 1 {
		return matchedOriginal, true, nil
	}
	if matchCount > 1 {
		return "", false, claudeMCPAliasRestoreError{fmt.Errorf("cannot restore Claude OAuth MCP tool alias %q: semantic suffix matches multiple declared tools", name)}
	}

	if len(resolver.passthroughs) > 0 {
		// Recovery 0: The model kept the caller's full tool name, mcp__ prefix included,
		// under the virtual server (e.g. "mcp__<virtual>__mcp__<server>__<tool>").
		// Recoveries 1 and 2 below only cover the <server>__<tool> and <tool> tails.
		if original, ok := resolver.restorePassthroughWrapped(suffix); ok {
			log.Debugf("claude oauth mcp alias: recovered %q as caller-owned tool %q", name, original)
			return original, true, nil
		}

		// Recovery 1: The model prepended the virtual server to the full caller MCP tool name
		// (e.g. "mcp__<virtual>__<real_server>__<tool>"). After stripping the virtual server prefix,
		// re-prefixing suffix with "mcp__" produces the original caller tool name.
		reprefixed := "mcp__" + suffix
		if original, exact := resolver.exact[reprefixed]; exact && original == reprefixed {
			log.Debugf("claude oauth mcp alias: recovered hybrid passthrough tool name %q as %q via exact prefix", name, original)
			return original, true, nil
		}

		// Recovery 2: The model replaced the caller's server with the virtual server
		// (e.g. "mcp__<virtual>__<tool>"). Match suffix against the tool component of
		// declared passthrough tools. This runs strictly after client-tool alias recovery
		// so that a client tool (e.g. "Bash") is never eclipsed by a passthrough tool
		// with the same suffix (e.g. "mcp__shell__Bash").
		matchedPassthrough := ""
		passthroughMatches := 0
		for _, pt := range resolver.passthroughs {
			toolPart := pt
			if rest, ok := strings.CutPrefix(pt, "mcp__"); ok {
				if _, tool, ok := strings.Cut(rest, "__"); ok {
					toolPart = tool
				}
			}
			if toolPart == suffix {
				matchedPassthrough = pt
				passthroughMatches++
			}
		}
		if passthroughMatches == 1 {
			log.Debugf("claude oauth mcp alias: recovered hybrid passthrough tool name %q as %q via unique tool suffix", name, matchedPassthrough)
			return matchedPassthrough, true, nil
		}
		if passthroughMatches > 1 {
			return "", false, claudeMCPAliasRestoreError{fmt.Errorf("cannot restore Claude OAuth MCP tool alias %q: passthrough tool suffix matches multiple declared tools", name)}
		}
	}

	log.Warnf("claude oauth mcp alias: cannot restore tool name %q: no unique request-local match; forwarding it unchanged", name)
	return "", false, nil
}

// reverseRemapOAuthToolNames reverses the tool name mapping for non-stream responses
// using the per-request map produced by remapOAuthToolNames. Names outside the
// request-local generated MCP server are passed through unchanged.
func reverseRemapOAuthToolNames(body []byte, reverseMap map[string]string) ([]byte, error) {
	updated, _, err := reverseRemapOAuthToolNamesAtPath(body, "content", reverseMap)
	return updated, err
}

func reverseRemapOAuthToolNamesAtPath(body []byte, contentPath string, reverseMap map[string]string) ([]byte, bool, error) {
	if len(reverseMap) == 0 || contentPath == "" {
		return body, false, nil
	}
	content := ojson.GetBytesNoCopy(body, contentPath)
	if !content.Exists() || !content.IsArray() {
		return body, false, nil
	}
	resolver := newClaudeMCPAliasResolver(reverseMap)
	var doc *ojson.Doc
	var resolveErr error
	changed := false
	setField := func(path, val string) {
		if doc == nil {
			doc = ojson.NewDoc(body)
		}
		if doc.Set(path, val) == nil {
			changed = true
		}
	}
	content.ForEach(func(index, part ojson.Result) bool {
		partType := part.Get("type").String()
		switch partType {
		case "tool_use":
			name := part.Get("name").String()
			origName, matched, errResolve := resolver.resolve(name)
			if errResolve != nil {
				resolveErr = errResolve
				return false
			}
			if matched {
				path := fmt.Sprintf("%s.%d.name", contentPath, index.Int())
				setField(path, origName)
			}
		case "tool_reference":
			toolName := part.Get("tool_name").String()
			origName, matched, errResolve := resolver.resolve(toolName)
			if errResolve != nil {
				resolveErr = errResolve
				return false
			}
			if matched {
				path := fmt.Sprintf("%s.%d.tool_name", contentPath, index.Int())
				setField(path, origName)
			}
		case "tool_result":
			nestedContent := part.Get("content")
			if nestedContent.Exists() && nestedContent.IsArray() {
				nestedContent.ForEach(func(nestedIndex, nestedPart ojson.Result) bool {
					if nestedPart.Get("type").String() != "tool_reference" {
						return true
					}
					toolName := nestedPart.Get("tool_name").String()
					origName, matched, errResolve := resolver.resolve(toolName)
					if errResolve != nil {
						resolveErr = errResolve
						return false
					}
					if matched {
						path := fmt.Sprintf("%s.%d.content.%d.tool_name", contentPath, index.Int(), nestedIndex.Int())
						setField(path, origName)
					}
					return true
				})
			}
		case "tool_search_tool_result":
			toolRefs := part.Get("content.tool_references")
			if toolRefs.Exists() && toolRefs.IsArray() {
				toolRefs.ForEach(func(refIndex, refPart ojson.Result) bool {
					if refPart.Get("type").String() != "tool_reference" {
						return true
					}
					toolName := refPart.Get("tool_name").String()
					origName, matched, errResolve := resolver.resolve(toolName)
					if errResolve != nil {
						resolveErr = errResolve
						return false
					}
					if matched {
						path := fmt.Sprintf("%s.%d.content.tool_references.%d.tool_name", contentPath, index.Int(), refIndex.Int())
						setField(path, origName)
					}
					return true
				})
			}
		}
		return resolveErr == nil
	})
	if resolveErr != nil {
		return body, false, resolveErr
	}
	if !changed || doc == nil {
		return body, false, nil
	}
	return doc.Bytes(), true, nil
}

// reverseRemapOAuthToolNamesFromStreamLine reverses the tool name mapping for SSE
// stream lines, using the per-request reverseMap produced by remapOAuthToolNames.
func reverseRemapOAuthToolNamesFromStreamLine(line []byte, reverseMap map[string]string) ([]byte, error) {
	if len(reverseMap) == 0 {
		return line, nil
	}
	payload := helps.JSONPayload(line)
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return line, nil
	}

	trimmedLine := bytes.TrimSpace(line)
	hasDataPrefix := bytes.HasPrefix(trimmedLine, []byte("data:"))
	contentBlock := ojson.GetBytesNoCopy(payload, "content_block")
	if !contentBlock.Exists() {
		var contentPath string
		switch ojson.GetBytesNoCopy(payload, "type").String() {
		case "message_start":
			contentPath = "message.content"
		case "message":
			if hasDataPrefix {
				return line, nil
			}
			contentPath = "content"
		default:
			return line, nil
		}
		updatedPayload, changed, errAtPath := reverseRemapOAuthToolNamesAtPath(payload, contentPath, reverseMap)
		if errAtPath != nil {
			return line, errAtPath
		}
		if !changed {
			return line, nil
		}
		if hasDataPrefix {
			return append([]byte("data: "), updatedPayload...), nil
		}
		return updatedPayload, nil
	}

	resolver := newClaudeMCPAliasResolver(reverseMap)
	blockType := contentBlock.Get("type").String()
	var updated []byte
	var err error

	switch blockType {
	case "tool_use":
		name := contentBlock.Get("name").String()
		origName, matched, errResolve := resolver.resolve(name)
		if errResolve != nil {
			return line, errResolve
		}
		if !matched {
			return line, nil
		}
		updated, err = ojson.SetBytes(payload, "content_block.name", origName)
	case "tool_reference":
		toolName := contentBlock.Get("tool_name").String()
		origName, matched, errResolve := resolver.resolve(toolName)
		if errResolve != nil {
			return line, errResolve
		}
		if !matched {
			return line, nil
		}
		updated, err = ojson.SetBytes(payload, "content_block.tool_name", origName)
	case "tool_search_tool_result":
		toolRefs := contentBlock.Get("content.tool_references")
		if !toolRefs.Exists() || !toolRefs.IsArray() {
			return line, nil
		}
		var doc *ojson.Doc
		var resolveErr error
		hasChange := false
		toolRefs.ForEach(func(refIndex, refPart ojson.Result) bool {
			if refPart.Get("type").String() != "tool_reference" {
				return true
			}
			toolName := refPart.Get("tool_name").String()
			origName, matched, errResolve := resolver.resolve(toolName)
			if errResolve != nil {
				resolveErr = errResolve
				return false
			}
			if matched {
				if doc == nil {
					doc = ojson.NewDoc(payload)
				}
				path := fmt.Sprintf("content_block.content.tool_references.%d.tool_name", refIndex.Int())
				err = doc.Set(path, origName)
				if err != nil {
					return false
				}
				hasChange = true
			}
			return true
		})
		if resolveErr != nil {
			return line, resolveErr
		}
		if err != nil {
			return line, fmt.Errorf("rewrite Claude OAuth MCP tool alias: %w", err)
		}
		if !hasChange || doc == nil {
			return line, nil
		}
		updated = doc.Bytes()
	default:
		return line, nil
	}
	if err != nil {
		return line, fmt.Errorf("rewrite Claude OAuth MCP tool alias: %w", err)
	}

	trimmed := bytes.TrimSpace(line)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		return append([]byte("data: "), updated...), nil
	}
	return updated, nil
}

// restoreClaudeOAuthToolNamesFromSSEEvent restores OAuth MCP tool aliases once
// per complete SSE event (single-line or multi-line data:) or raw JSON message
// (single-line or multi-line). Callers must invoke this instead of running
// line-by-line restoration beforehand to avoid double-unmapping or corrupting
// interior lines of multi-line tool_use inputs.
func restoreClaudeOAuthToolNamesFromSSEEvent(rawEvent []byte, reverseMap map[string]string) ([]byte, error) {
	if len(reverseMap) == 0 || len(rawEvent) == 0 {
		return rawEvent, nil
	}
	lines := bytes.Split(rawEvent, []byte("\n"))
	var dataLines [][]byte
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[len("data:"):])
		if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
			dataLines = append(dataLines, payload)
		}
	}
	if len(dataLines) == 0 {
		trimmed := bytes.TrimSpace(rawEvent)
		if !bytes.HasPrefix(trimmed, []byte("{")) || !ojson.ValidBytes(trimmed) {
			return rawEvent, nil
		}
		restored, errRestore := reverseRemapOAuthToolNamesFromStreamLine(trimmed, reverseMap)
		if errRestore != nil {
			return rawEvent, errRestore
		}
		if bytes.Equal(restored, trimmed) {
			return rawEvent, nil
		}
		return append(restored, '\n'), nil
	}
	joined := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
	if len(joined) == 0 || !ojson.ValidBytes(joined) {
		return rawEvent, nil
	}
	prefixed := append([]byte("data: "), joined...)
	restoredPrefixed, errRestore := reverseRemapOAuthToolNamesFromStreamLine(prefixed, reverseMap)
	if errRestore != nil {
		return rawEvent, errRestore
	}
	if bytes.Equal(restoredPrefixed, prefixed) {
		return rawEvent, nil
	}
	restored := bytes.TrimSpace(bytes.TrimPrefix(restoredPrefixed, []byte("data:")))
	var rebuilt bytes.Buffer
	wroteData := false
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			if !wroteData {
				for _, rLine := range bytes.Split(restored, []byte("\n")) {
					rebuilt.WriteString("data: ")
					rebuilt.Write(bytes.TrimRight(rLine, "\r"))
					rebuilt.WriteByte('\n')
				}
				wroteData = true
			}
			continue
		}
		cleanLine := bytes.TrimRight(line, "\r")
		if len(cleanLine) == 0 {
			continue
		}
		rebuilt.Write(cleanLine)
		rebuilt.WriteByte('\n')
	}
	rebuilt.WriteByte('\n')
	return rebuilt.Bytes(), nil
}

func applyClaudeToolPrefix(body []byte, prefix string) []byte {
	if prefix == "" {
		return body
	}
	doc := ojson.NewDoc(body)
	if !applyClaudeToolPrefixDoc(doc, prefix) {
		return body
	}
	return doc.Bytes()
}

func applyClaudeToolPrefixDoc(doc *ojson.Doc, prefix string) bool {
	if prefix == "" || doc == nil || doc.Len() == 0 {
		return false
	}
	changed := false

	// Collect built-in tool names from the authoritative fallback seed list and
	// augment it with any typed built-ins present in the current request body.
	builtinTools := helps.AugmentClaudeBuiltinToolRegistry(nil, nil)

	if tools := doc.Get("tools"); tools.Exists() && tools.IsArray() {
		tools.ForEach(func(index, tool ojson.Result) bool {
			// Skip built-in tools (web_search, code_execution, etc.) which have
			// a "type" field and require their name to remain unchanged.
			if tool.Get("type").Exists() && tool.Get("type").String() != "" {
				if n := strings.Clone(tool.Get("name").String()); n != "" {
					builtinTools[n] = true
				}
				return true
			}
			name := tool.Get("name").String()
			if name == "" || strings.HasPrefix(name, prefix) || helps.IsClaudeMCPToolName(name) {
				return true
			}
			path := fmt.Sprintf("tools.%d.name", index.Int())
			if doc.Set(path, prefix+name) == nil {
				changed = true
			}
			return true
		})
	}

	if doc.Get("tool_choice.type").String() == "tool" {
		name := doc.Get("tool_choice.name").String()
		if name != "" && !strings.HasPrefix(name, prefix) && !builtinTools[name] && !helps.IsClaudeMCPToolName(name) {
			if doc.Set("tool_choice.name", prefix+name) == nil {
				changed = true
			}
		}
	}

	if messages := doc.Get("messages"); messages.Exists() && messages.IsArray() {
		messages.ForEach(func(msgIndex, msg ojson.Result) bool {
			content := msg.Get("content")
			if !content.Exists() || !content.IsArray() {
				return true
			}
			content.ForEach(func(contentIndex, part ojson.Result) bool {
				partType := part.Get("type").String()
				switch partType {
				case "tool_use":
					name := part.Get("name").String()
					if name == "" || strings.HasPrefix(name, prefix) || builtinTools[name] || helps.IsClaudeMCPToolName(name) {
						return true
					}
					path := fmt.Sprintf("messages.%d.content.%d.name", msgIndex.Int(), contentIndex.Int())
					if doc.Set(path, prefix+name) == nil {
						changed = true
					}
				case "tool_reference":
					toolName := part.Get("tool_name").String()
					if toolName == "" || strings.HasPrefix(toolName, prefix) || builtinTools[toolName] || helps.IsClaudeMCPToolName(toolName) {
						return true
					}
					path := fmt.Sprintf("messages.%d.content.%d.tool_name", msgIndex.Int(), contentIndex.Int())
					if doc.Set(path, prefix+toolName) == nil {
						changed = true
					}
				case "tool_result":
					// Handle nested tool_reference blocks inside tool_result.content[]
					nestedContent := part.Get("content")
					if nestedContent.Exists() && nestedContent.IsArray() {
						nestedContent.ForEach(func(nestedIndex, nestedPart ojson.Result) bool {
							if nestedPart.Get("type").String() == "tool_reference" {
								nestedToolName := nestedPart.Get("tool_name").String()
								if nestedToolName != "" && !strings.HasPrefix(nestedToolName, prefix) && !builtinTools[nestedToolName] && !helps.IsClaudeMCPToolName(nestedToolName) {
									nestedPath := fmt.Sprintf("messages.%d.content.%d.content.%d.tool_name", msgIndex.Int(), contentIndex.Int(), nestedIndex.Int())
									if doc.Set(nestedPath, prefix+nestedToolName) == nil {
										changed = true
									}
								}
							}
							return true
						})
					}
				}
				return true
			})
			return true
		})
	}

	return changed
}

func stripClaudeToolPrefixFromResponse(body []byte, prefix string) []byte {
	if prefix == "" {
		return body
	}
	content := ojson.GetBytesNoCopy(body, "content")
	if !content.Exists() || !content.IsArray() {
		return body
	}
	var doc *ojson.Doc
	changed := false
	setField := func(path, val string) {
		if doc == nil {
			doc = ojson.NewDoc(body)
		}
		if doc.Set(path, val) == nil {
			changed = true
		}
	}
	content.ForEach(func(index, part ojson.Result) bool {
		partType := part.Get("type").String()
		switch partType {
		case "tool_use":
			name := part.Get("name").String()
			if !strings.HasPrefix(name, prefix) {
				return true
			}
			path := fmt.Sprintf("content.%d.name", index.Int())
			setField(path, strings.TrimPrefix(name, prefix))
		case "tool_reference":
			toolName := part.Get("tool_name").String()
			if !strings.HasPrefix(toolName, prefix) {
				return true
			}
			path := fmt.Sprintf("content.%d.tool_name", index.Int())
			setField(path, strings.TrimPrefix(toolName, prefix))
		case "tool_result":
			// Handle nested tool_reference blocks inside tool_result.content[]
			nestedContent := part.Get("content")
			if nestedContent.Exists() && nestedContent.IsArray() {
				nestedContent.ForEach(func(nestedIndex, nestedPart ojson.Result) bool {
					if nestedPart.Get("type").String() == "tool_reference" {
						nestedToolName := nestedPart.Get("tool_name").String()
						if strings.HasPrefix(nestedToolName, prefix) {
							nestedPath := fmt.Sprintf("content.%d.content.%d.tool_name", index.Int(), nestedIndex.Int())
							setField(nestedPath, strings.TrimPrefix(nestedToolName, prefix))
						}
					}
					return true
				})
			}
		}
		return true
	})
	if !changed || doc == nil {
		return body
	}
	return doc.Bytes()
}

func stripClaudeToolPrefixFromStreamLine(line []byte, prefix string) []byte {
	if prefix == "" {
		return line
	}
	payload := helps.JSONPayload(line)
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return line
	}
	contentBlock := ojson.GetBytesNoCopy(payload, "content_block")
	if !contentBlock.Exists() {
		return line
	}

	blockType := contentBlock.Get("type").String()
	var updated []byte
	var err error

	switch blockType {
	case "tool_use":
		name := contentBlock.Get("name").String()
		if !strings.HasPrefix(name, prefix) {
			return line
		}
		updated, err = ojson.SetBytes(payload, "content_block.name", strings.TrimPrefix(name, prefix))
		if err != nil {
			return line
		}
	case "tool_reference":
		toolName := contentBlock.Get("tool_name").String()
		if !strings.HasPrefix(toolName, prefix) {
			return line
		}
		updated, err = ojson.SetBytes(payload, "content_block.tool_name", strings.TrimPrefix(toolName, prefix))
		if err != nil {
			return line
		}
	default:
		return line
	}

	trimmed := bytes.TrimSpace(line)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		return append([]byte("data: "), updated...)
	}
	return updated
}
