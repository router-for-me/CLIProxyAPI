package helps

import (
	"bytes"
	"context"
	"iter"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// PayloadFilterTarget describes the finalized request used to match filters.
type PayloadFilterTarget struct {
	Model          string
	RequestedModel string
	Protocol       string
	FromProtocol   string
	Headers        http.Header
}

var payloadConfigEvaluations atomic.Int64

// PayloadConfigEvaluationCount returns the cumulative number of payload rule
// engine evaluations across the process.
func PayloadConfigEvaluationCount() int64 {
	return payloadConfigEvaluations.Load()
}

// ApplyPayloadConfigWithRoot behaves like applyPayloadConfig but treats all parameter
// paths as relative to the provided root path and restricts matches to the given
// protocol when supplied. Defaults are checked
// against the original payload when provided. requestedModel carries the client-visible
// model name before alias resolution so payload rules can target aliases precisely.
// requestPath is the inbound HTTP request path (when available) used for endpoint-scoped gates.
func ApplyPayloadConfigWithRoot(cfg *config.Config, model, protocol, root string, payload, original []byte, requestedModel string, requestPath string) []byte {
	return ApplyPayloadConfigWithRequest(cfg, model, protocol, "", root, payload, original, requestedModel, requestPath, nil)
}

// ApplyPayloadConfigWithRootDoc applies payload config in place on doc with parameter paths relative to root.
func ApplyPayloadConfigWithRootDoc(cfg *config.Config, model, protocol, root string, doc *ojson.Doc, original []byte, requestedModel string, requestPath string) {
	ApplyPayloadConfigWithRequestDoc(cfg, model, protocol, "", root, doc, original, requestedModel, requestPath, nil)
}

// ApplyPayloadConfigWithRequest applies payload config using source protocol and request header gates.
func ApplyPayloadConfigWithRequest(cfg *config.Config, model, protocol, fromProtocol, root string, payload, original []byte, requestedModel string, requestPath string, headers http.Header) []byte {
	out, _ := ApplyPayloadConfigWithRequestTracked(cfg, model, protocol, fromProtocol, root, payload, original, requestedModel, requestPath, headers, "")
	return out
}

// ApplyPayloadConfigWithRequestDoc applies payload config in place on doc using source protocol and request header gates.
// Source model IDs can also be matched alongside the upstream and requested names.
func ApplyPayloadConfigWithRequestDoc(cfg *config.Config, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel string, requestPath string, headers http.Header, sourceModelIDs ...string) {
	applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg, "", model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, nil, sourceModelIDs)
}

// ApplyPayloadConfigWithRequestForExecutor applies payload config with explicit target executor context.
func ApplyPayloadConfigWithRequestForExecutor(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, payload, original []byte, requestedModel string, requestPath string, headers http.Header) []byte {
	out, _ := ApplyPayloadConfigWithTrackedPathsForExecutor(cfg, targetExecutor, model, protocol, fromProtocol, root, payload, original, requestedModel, requestPath, headers)
	return out
}

// ApplyPayloadConfigWithRequestForExecutorDoc applies payload config in place on doc with explicit target executor context.
// Source model IDs can also be matched alongside the upstream and requested names.
func ApplyPayloadConfigWithRequestForExecutorDoc(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel string, requestPath string, headers http.Header, sourceModelIDs ...string) {
	_, _ = applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, nil, sourceModelIDs)
}

func isCodexTargetExecutor(targetExecutor string) bool {
	te := strings.ToLower(strings.TrimSpace(targetExecutor))
	return te == "codex" || te == "codex-websockets" || te == "codex_websockets"
}

func isCopilotModelSensitiveCodexIntNorm(targetExecutor, protocol string) bool {
	if !strings.EqualFold(strings.TrimSpace(targetExecutor), copilot.Provider) {
		return false
	}
	proto := strings.ToLower(strings.TrimSpace(protocol))
	return proto == sdktranslator.FormatOpenAIResponse.String() || proto == sdktranslator.FormatOpenAIDecisions.String()
}

func shouldSkipCodexToolIntegerNormalization(targetExecutor, protocol, model string) bool {
	if isCodexTargetExecutor(targetExecutor) {
		return true
	}
	if !isCopilotModelSensitiveCodexIntNorm(targetExecutor, protocol) {
		return false
	}
	return isCopilotOpenAIModel(model)
}

func payloadReplacePathMayTarget(path, targetPath string) bool {
	if payloadRuleTargetsPath(path, targetPath) {
		return true
	}
	if path == "" || targetPath == "" || strings.Contains(targetPath, ".") {
		return false
	}
	probeDoc := ojson.NewDocString("{}")
	if errSet := probeDoc.Set(targetPath, "probe"); errSet != nil {
		return false
	}
	source := probeDoc.Get("@this")
	source.Index = 0
	matched := false
	visitPayloadReplacePath(source, path, func(val ojson.Result, steps []payloadReplacePathStep) {
		if !matched && val.Type == ojson.String && payloadReplaceSourceChild(source, val) && payloadReplaceWritePath(steps) == targetPath {
			matched = true
		}
	})
	return matched
}

func payloadRulesMayWriteModel(rules config.PayloadConfig, protocol, fromProtocol string, headers http.Header, candidates []string, root, targetPath string) bool {
	if targetPath == "" || len(candidates) == 0 {
		return false
	}
	matches := func(entries []config.PayloadModelRule, paths iter.Seq[string], targetMatch func(path, target string) bool) bool {
		for path := range paths {
			fullPath := buildPayloadPath(root, path)
			if !targetMatch(fullPath, targetPath) {
				continue
			}
			for _, candidate := range candidates {
				for _, entry := range entries {
					if payloadModelSelectorMatches(entry, candidate, protocol, fromProtocol, headers) {
						return true
					}
				}
			}
		}
		return false
	}
	for _, ruleSet := range [][]config.PayloadRule{rules.Default, rules.DefaultRaw, rules.Override, rules.OverrideRaw} {
		for i := range ruleSet {
			if matches(ruleSet[i].Models, maps.Keys(ruleSet[i].Params), payloadRuleTargetsPath) {
				return true
			}
		}
	}
	for i := range rules.Replace {
		if matches(rules.Replace[i].Models, slices.Values(rules.Replace[i].Target.Paths), payloadReplacePathMayTarget) {
			return true
		}
	}
	return false
}

func userTouchedPayloadPath(paths []string, targetPath string) bool {
	for _, p := range paths {
		if payloadRuleTargetsPath(p, targetPath) {
			return true
		}
	}
	return false
}

func isCopilotOpenAIModel(model string) bool {
	normalized := strings.ToLower(strings.TrimSpace(model))
	normalized = strings.TrimPrefix(normalized, copilot.ModelPrefix)
	normalized = strings.TrimSpace(thinking.ParseSuffix(normalized).ModelName)
	if strings.HasPrefix(normalized, "gpt-") || normalized == "codex" || strings.HasPrefix(normalized, "codex-") {
		return true
	}
	if len(normalized) >= 2 && normalized[0] == 'o' && normalized[1] >= '1' && normalized[1] <= '9' {
		return len(normalized) == 2 || normalized[2] == '-' || normalized[2] == '.'
	}
	return false
}

// ApplyPayloadConfigWithTrackedPaths applies payload config and reports which
// tracked paths (or their descendants) were targeted by an applied rule.
func ApplyPayloadConfigWithTrackedPaths(cfg *config.Config, model, protocol, fromProtocol, root string, payload, original []byte, requestedModel string, requestPath string, headers http.Header, trackedPaths ...string) ([]byte, map[string]bool) {
	return ApplyPayloadConfigWithTrackedPathsForExecutor(cfg, "", model, protocol, fromProtocol, root, payload, original, requestedModel, requestPath, headers, trackedPaths...)
}

// ApplyPayloadConfigWithTrackedPathsDoc applies payload config in place on doc and reports which
// tracked paths (or their descendants) were targeted by an applied rule.
func ApplyPayloadConfigWithTrackedPathsDoc(cfg *config.Config, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel string, requestPath string, headers http.Header, trackedPaths ...string) map[string]bool {
	return ApplyPayloadConfigWithTrackedPathsForExecutorDoc(cfg, "", model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, trackedPaths...)
}

// ApplyPayloadConfigWithTrackedPathsForExecutor applies payload config with target executor awareness.
// When headers indicate a Codex client, it normalizes tool parameter integer types to satisfy
// client-side integer deserialization (#6237), except for Codex / Codex WebSocket targets (#6244)
// and GitHub Copilot OpenAI Responses/Decisions routes (#8854) where upstream OpenAI models
// strictly validate reserved built-in tool schemas.
func ApplyPayloadConfigWithTrackedPathsForExecutor(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, payload, original []byte, requestedModel string, requestPath string, headers http.Header, trackedPaths ...string) ([]byte, map[string]bool) {
	if len(payload) == 0 {
		return payload, make(map[string]bool)
	}
	doc := ojson.NewDoc(payload)
	touched, mutated := applyPayloadConfigWithTrackedPathsForExecutorDoc(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, trackedPaths...)
	if !mutated {
		return payload, touched
	}
	return doc.Bytes(), touched
}

// ApplyPayloadConfigWithTrackedPathsForExecutorDoc applies payload config in place on doc with target executor awareness.
func ApplyPayloadConfigWithTrackedPathsForExecutorDoc(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel, requestPath string, headers http.Header, trackedPaths ...string) map[string]bool {
	touched, _ := applyPayloadConfigWithTrackedPathsForExecutorDoc(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, trackedPaths...)
	return touched
}

func applyPayloadConfigWithTrackedPathsForExecutorDoc(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel, requestPath string, headers http.Header, trackedPaths ...string) (map[string]bool, bool) {
	return applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, nil, nil, trackedPaths...)
}

type payloadRuleHooks struct {
	onOverride           func(string)
	onFilter             func(string)
	resolveCodexToolName func(string) string
}

type originalToolsState struct {
	known         bool
	hasImageGen   bool
	hadEmptyTools bool
}

func inspectOriginalToolsResult(tools ojson.Result) originalToolsState {
	state := originalToolsState{known: true}
	if !tools.Exists() || !tools.IsArray() {
		return state
	}
	items := tools.Array()
	if len(items) == 0 {
		state.hadEmptyTools = true
		return state
	}
	for _, tool := range items {
		if strings.TrimSpace(tool.Get("type").String()) == "image_generation" {
			state.hasImageGen = true
			break
		}
	}
	return state
}

func inspectOriginalToolsBytes(raw []byte, toolsPath string) originalToolsState {
	if len(raw) == 0 {
		return originalToolsState{}
	}
	return inspectOriginalToolsResult(ojson.GetBytesNoCopy(raw, toolsPath))
}

func inspectOriginalToolsDoc(doc *ojson.Doc, toolsPath string) originalToolsState {
	if doc == nil || doc.Len() == 0 {
		return originalToolsState{}
	}
	return inspectOriginalToolsResult(doc.Get(toolsPath))
}

func payloadModelRuleListMatchesStatic(entries []config.PayloadModelRule, protocol, fromProtocol string, headers http.Header, candidates []string) bool {
	if len(entries) == 0 || len(candidates) == 0 {
		return false
	}
	for _, candidate := range candidates {
		for _, entry := range entries {
			if payloadModelSelectorMatches(entry, candidate, protocol, fromProtocol, headers) {
				return true
			}
		}
	}
	return false
}

func payloadRulesMatchStaticSummary(rules config.PayloadConfig, protocol, fromProtocol string, headers http.Header, candidates []string) (hasMatchingAny bool, hasMatchingDefault bool) {
	if len(candidates) == 0 {
		return false, false
	}
	for i := range rules.Default {
		if payloadModelRuleListMatchesStatic(rules.Default[i].Models, protocol, fromProtocol, headers, candidates) {
			hasMatchingAny = true
			if len(rules.Default[i].Params) > 0 {
				return true, true
			}
		}
	}
	for i := range rules.DefaultRaw {
		if payloadModelRuleListMatchesStatic(rules.DefaultRaw[i].Models, protocol, fromProtocol, headers, candidates) {
			hasMatchingAny = true
			if len(rules.DefaultRaw[i].Params) > 0 {
				return true, true
			}
		}
	}
	if hasMatchingAny {
		return true, false
	}
	for i := range rules.Override {
		if payloadModelRuleListMatchesStatic(rules.Override[i].Models, protocol, fromProtocol, headers, candidates) {
			return true, false
		}
	}
	for i := range rules.OverrideRaw {
		if payloadModelRuleListMatchesStatic(rules.OverrideRaw[i].Models, protocol, fromProtocol, headers, candidates) {
			return true, false
		}
	}
	for i := range rules.Replace {
		if rules.Replace[i].Validate() == nil && payloadModelRuleListMatchesStatic(rules.Replace[i].Models, protocol, fromProtocol, headers, candidates) {
			return true, false
		}
	}
	for i := range rules.Filter {
		if payloadModelRuleListMatchesStatic(rules.Filter[i].Models, protocol, fromProtocol, headers, candidates) {
			return true, false
		}
	}
	return false, false
}

func payloadRuleMatchSummary(cfg *config.Config, model, protocol, fromProtocol, requestedModel string, headers http.Header, sourceModelIDs ...string) (hasMatchingAny bool, hasMatchingDefault bool) {
	if !HasConfiguredPayloadRules(cfg) {
		return false, false
	}
	candidates := payloadModelCandidates(model, requestedModel, sourceModelIDs...)
	return payloadRulesMatchStaticSummary(cfg.Payload, protocol, fromProtocol, headers, candidates)
}

// HasConfiguredPayloadRules reports whether cfg defines any payload rule group.
func HasConfiguredPayloadRules(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	rules := cfg.Payload
	return len(rules.Default) != 0 ||
		len(rules.DefaultRaw) != 0 ||
		len(rules.Override) != 0 ||
		len(rules.OverrideRaw) != 0 ||
		len(rules.Replace) != 0 ||
		len(rules.Filter) != 0
}

// NeedsOriginalPayloadSnapshot reports whether evaluating payload rules for the
// given request context may require a full snapshot of the original translated
// payload (for Default/DefaultRaw existence checks) or only lightweight
// original tools metadata (for Codex automatic image_generation retraction).
func NeedsOriginalPayloadSnapshot(cfg *config.Config, executor, model, protocol string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, sourceModels ...string) (needsFullOriginal bool, needsToolsSnapshot bool) {
	hasMatchingAny, hasMatchingDefault := payloadRuleMatchSummary(cfg, model, protocol, opts.SourceFormat.String(), PayloadRequestedModel(opts, req.Model), opts.Headers, sourceModels...)
	if !hasMatchingAny {
		return false, false
	}
	if hasMatchingDefault {
		return true, false
	}
	needsTools := isCodexTargetExecutor(executor) && ResolveCodexDisableImageGenerationMode(cfg, auth) == config.DisableImageGenerationOff
	return false, needsTools
}

func applyPayloadConfigWithTrackedPathsForExecutorAndAuthDoc(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel, requestPath string, headers http.Header, auth *cliproxyauth.Auth, sourceModelIDs []string, trackedPaths ...string) (map[string]bool, bool) {
	return applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooks(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, auth, sourceModelIDs, payloadRuleHooks{}, trackedPaths...)
}

func applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooks(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel, requestPath string, headers http.Header, auth *cliproxyauth.Auth, sourceModelIDs []string, hooks payloadRuleHooks, trackedPaths ...string) (map[string]bool, bool) {
	return applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooksAndTools(cfg, targetExecutor, model, protocol, fromProtocol, root, doc, original, originalToolsState{}, requestedModel, requestPath, headers, auth, sourceModelIDs, hooks, trackedPaths...)
}

func applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooksAndTools(cfg *config.Config, targetExecutor, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, originalTools originalToolsState, requestedModel, requestPath string, headers http.Header, auth *cliproxyauth.Auth, sourceModelIDs []string, hooks payloadRuleHooks, trackedPaths ...string) (map[string]bool, bool) {
	payloadConfigEvaluations.Add(1)
	touched := make(map[string]bool)
	if doc == nil || doc.Len() == 0 {
		return touched, false
	}
	mutated := false
	model = strings.TrimSpace(model)
	var rules config.PayloadConfig
	var hasPayloadRules bool
	var candidates []string
	modelPath := buildPayloadPath(root, "model")
	if cfg != nil {
		rules = cfg.Payload
		if HasConfiguredPayloadRules(cfg) {
			candidates = payloadModelCandidates(model, requestedModel, sourceModelIDs...)
			hasPayloadRules, _ = payloadRulesMatchStaticSummary(rules, protocol, fromProtocol, headers, candidates)
		}
	}
	extraCodexUAs := codexExtraUserAgents(cfg)
	deferCodexIntNorm := IsCodexUserAgent(headers, extraCodexUAs...) &&
		isCopilotModelSensitiveCodexIntNorm(targetExecutor, protocol) &&
		root == "" &&
		hasPayloadRules &&
		len(candidates) > 0 &&
		payloadRulesMayWriteModel(rules, protocol, fromProtocol, headers, candidates, root, modelPath)
	if !deferCodexIntNorm && IsCodexUserAgent(headers, extraCodexUAs...) && !shouldSkipCodexToolIntegerNormalization(targetExecutor, protocol, model) {
		if NormalizeCodexToolIntegerTypesDocWithOptions(doc, headers, CodexToolIntegerNormalizationOptions{
			ResolveToolName: hooks.resolveCodexToolName,
			ExtraUserAgents: extraCodexUAs,
		}) {
			mutated = true
		}
	}
	disableImageGenMode := config.DisableImageGenerationOff
	if cfg != nil {
		disableImageGenMode = cfg.DisableImageGeneration
	}
	if isCodexTargetExecutor(targetExecutor) || (auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")) {
		disableImageGenMode = ResolveCodexDisableImageGenerationMode(cfg, auth)
	}

	var strippedToolChoicePath string
	// Apply disable-image-generation filtering before payload rules so config payload
	// overrides can explicitly re-enable image_generation when desired.
	if shouldStripImageGeneration(disableImageGenMode, requestPath) {
		if removeToolTypeFromPayloadWithRootDoc(doc, root, "image_generation") {
			mutated = true
		}
		if removeToolChoiceFromPayloadWithRootDoc(doc, root, "image_generation") {
			mutated = true
			toolChoicePath := buildPayloadPath(root, "tool_choice")
			if !doc.Get(toolChoicePath).Exists() {
				strippedToolChoicePath = toolChoicePath
			}
		}
	}
	if cfg == nil {
		return touched, mutated
	}

	markTouched := func(resolvedPath string) {
		for _, tp := range trackedPaths {
			tp = strings.TrimSpace(tp)
			if tp != "" && payloadRuleTargetsPath(resolvedPath, tp) {
				touched[tp] = true
			}
		}
	}

	if hasPayloadRules {
		if len(candidates) > 0 {
			toolsPath := buildPayloadPath(root, "tools")
			toolChoicePath := buildPayloadPath(root, "tool_choice")
			autoInjectedToolIdx := -1
			toolsState := originalTools
			if isCodexTargetExecutor(targetExecutor) &&
				disableImageGenMode == config.DisableImageGenerationOff {
				if !toolsState.known && len(original) > 0 {
					toolsState = inspectOriginalToolsBytes(original, toolsPath)
				}
				if toolsState.known && !toolsState.hasImageGen {
					autoInjectedToolIdx = findLastImageGenerationToolIndexDoc(doc, toolsPath)
				}
			}
			originalHadEmptyTools := toolsState.known && toolsState.hadEmptyTools
			userWroteToolChoice := false
			var userWrittenPaths []string
			noteRuleWrite := func(resolvedPath string) {
				markTouched(resolvedPath)
				if deferCodexIntNorm && resolvedPath != "" {
					userWrittenPaths = append(userWrittenPaths, resolvedPath)
				}
				if toolChoicePath != "" && payloadRuleTargetsPath(resolvedPath, toolChoicePath) {
					userWroteToolChoice = true
					return
				}
				if autoInjectedToolIdx < 0 || toolsPath == "" || !payloadRuleTargetsPath(resolvedPath, toolsPath) {
					return
				}
				if resolvedPath == toolsPath {
					autoInjectedToolIdx = -1
					return
				}
				rest := strings.TrimPrefix(resolvedPath, toolsPath+".")
				if idx := strings.IndexByte(rest, '.'); idx >= 0 {
					rest = rest[:idx]
				}
				if elemIdx, errIdx := strconv.Atoi(rest); errIdx == nil && elemIdx == autoInjectedToolIdx {
					autoInjectedToolIdx = -1
				}
			}
			var normalizedSlots map[string]string
			reconcileDeferredCodexIntNorm := func() {
				if !deferCodexIntNorm {
					return
				}
				effectiveModel := model
				if modelNode := doc.Get(modelPath); modelNode.Type == ojson.String {
					if trimmed := strings.TrimSpace(modelNode.String()); trimmed != "" {
						effectiveModel = trimmed
					}
				}
				if !shouldSkipCodexToolIntegerNormalization(targetExecutor, protocol, effectiveModel) {
					if NormalizeCodexToolIntegerTypesDocWithOptions(doc, headers, CodexToolIntegerNormalizationOptions{
						ShouldSkip: func(typePath string) bool {
							return userTouchedPayloadPath(userWrittenPaths, typePath)
						},
						ResolveToolName: hooks.resolveCodexToolName,
						ExtraUserAgents: extraCodexUAs,
						OnChange: func(typePath, previousRaw string) {
							if normalizedSlots == nil {
								normalizedSlots = make(map[string]string)
							}
							if _, exists := normalizedSlots[typePath]; !exists {
								normalizedSlots[typePath] = previousRaw
							}
						},
					}) {
						mutated = true
					}
					return
				}
				for slotPath, prevRaw := range normalizedSlots {
					if userTouchedPayloadPath(userWrittenPaths, slotPath) {
						delete(normalizedSlots, slotPath)
						continue
					}
					if doc.Get(slotPath).Exists() {
						if errSet := doc.SetRaw(slotPath, prevRaw); errSet == nil {
							mutated = true
						}
					}
					delete(normalizedSlots, slotPath)
				}
			}
			noteRuleDelete := func(resolvedPath string) {
				if autoInjectedToolIdx < 0 || toolsPath == "" || !payloadRuleTargetsPath(resolvedPath, toolsPath) {
					return
				}
				if resolvedPath == toolsPath {
					autoInjectedToolIdx = -1
					return
				}
				rest := strings.TrimPrefix(resolvedPath, toolsPath+".")
				if strings.Contains(rest, ".") {
					return
				}
				if delIdx, errIdx := strconv.Atoi(rest); errIdx == nil {
					if delIdx == autoInjectedToolIdx {
						autoInjectedToolIdx = -1
					} else if delIdx >= 0 && delIdx < autoInjectedToolIdx {
						autoInjectedToolIdx--
					}
				}
			}
			appliedDefaults := make(map[string]struct{})
			var createdByDefault map[string]struct{}
			var initialArrayLengths map[string]int
			sourcePathExists := func(resolvedPath string) bool {
				if len(original) > 0 {
					return ojson.GetBytesNoCopy(original, resolvedPath).Exists()
				}
				if strippedToolChoicePath != "" && resolvedPath == strippedToolChoicePath {
					return true
				}
				if createdByDefault != nil || initialArrayLengths != nil {
					if _, created := createdByDefault[resolvedPath]; created {
						return false
					}
					for idx := 0; idx < len(resolvedPath); idx++ {
						if resolvedPath[idx] == '.' && (idx == 0 || resolvedPath[idx-1] != '\\') {
							prefix := resolvedPath[:idx]
							if _, created := createdByDefault[prefix]; created {
								return false
							}
							if initLen, ok := initialArrayLengths[prefix]; ok {
								nextEnd := len(resolvedPath)
								for j := idx + 1; j < len(resolvedPath); j++ {
									if resolvedPath[j] == '.' && resolvedPath[j-1] != '\\' {
										nextEnd = j
										break
									}
								}
								if arrIdx, errIdx := strconv.Atoi(resolvedPath[idx+1 : nextEnd]); errIdx == nil && arrIdx >= initLen {
									return false
								}
							}
						}
					}
				}
				return doc.Get(resolvedPath).Exists()
			}
			recordDefaultCreation := func(resolvedPath string) {
				if len(original) > 0 {
					return
				}
				if createdByDefault == nil {
					createdByDefault = make(map[string]struct{})
				}
				for idx := 0; idx < len(resolvedPath); idx++ {
					if resolvedPath[idx] == '.' && (idx == 0 || resolvedPath[idx-1] != '\\') {
						prefix := resolvedPath[:idx]
						prefixNode := doc.Get(prefix)
						if !prefixNode.Exists() {
							createdByDefault[prefix] = struct{}{}
						} else if prefixNode.IsArray() {
							if initialArrayLengths == nil {
								initialArrayLengths = make(map[string]int)
							}
							if _, recorded := initialArrayLengths[prefix]; !recorded {
								initialArrayLengths[prefix] = len(prefixNode.Array())
							}
						}
					}
				}
				if !doc.Get(resolvedPath).Exists() {
					createdByDefault[resolvedPath] = struct{}{}
				}
			}

			// Apply default rules: first write wins per field across all matching rules.
			for i := range rules.Default {
				rule := &rules.Default[i]
				if !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, candidates) {
					continue
				}
				for path, value := range rule.Params {
					fullPath := buildPayloadPath(root, path)
					if fullPath == "" {
						continue
					}
					for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, fullPath) {
						if sourcePathExists(resolvedPath) {
							continue
						}
						if _, ok := appliedDefaults[resolvedPath]; ok {
							continue
						}
						recordDefaultCreation(resolvedPath)
						if errSet := doc.Set(resolvedPath, value); errSet != nil {
							continue
						}
						mutated = true
						appliedDefaults[resolvedPath] = struct{}{}
						noteRuleWrite(resolvedPath)
					}
				}
			}
			// Apply default raw rules: first write wins per field across all matching rules.
			for i := range rules.DefaultRaw {
				rule := &rules.DefaultRaw[i]
				if !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, candidates) {
					continue
				}
				for path, value := range rule.Params {
					fullPath := buildPayloadPath(root, path)
					if fullPath == "" {
						continue
					}
					for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, fullPath) {
						if sourcePathExists(resolvedPath) {
							continue
						}
						if _, ok := appliedDefaults[resolvedPath]; ok {
							continue
						}
						rawValue, ok := payloadRawValue(value)
						if !ok {
							continue
						}
						recordDefaultCreation(resolvedPath)
						if errSet := doc.SetRawBytes(resolvedPath, rawValue); errSet != nil {
							continue
						}
						mutated = true
						appliedDefaults[resolvedPath] = struct{}{}
						noteRuleWrite(resolvedPath)
					}
				}
			}
			// Apply override rules: last write wins per field across all matching rules.
			for i := range rules.Override {
				rule := &rules.Override[i]
				if !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, candidates) {
					continue
				}
				for path, value := range rule.Params {
					fullPath := buildPayloadPath(root, path)
					if fullPath == "" {
						continue
					}
					for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, fullPath) {
						changed, applied := setPayloadValueIfDifferentDocTracked(doc, resolvedPath, value)
						if changed {
							mutated = true
						}
						if applied {
							if hooks.onOverride != nil {
								hooks.onOverride(resolvedPath)
							}
							noteRuleWrite(resolvedPath)
						}
					}
				}
			}
			// Apply override raw rules: last write wins per field across all matching rules.
			for i := range rules.OverrideRaw {
				rule := &rules.OverrideRaw[i]
				if !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, candidates) {
					continue
				}
				for path, value := range rule.Params {
					fullPath := buildPayloadPath(root, path)
					if fullPath == "" {
						continue
					}
					rawValue, ok := payloadRawValue(value)
					if !ok {
						continue
					}
					for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, fullPath) {
						changed, applied := setPayloadRawValueIfDifferentDocTracked(doc, resolvedPath, rawValue)
						if changed {
							mutated = true
						}
						if applied {
							if hooks.onOverride != nil {
								hooks.onOverride(resolvedPath)
							}
							noteRuleWrite(resolvedPath)
						}
					}
				}
			}
			// Reconcile deferred Copilot Codex tool integer normalization against the
			// post-override model before Replace and Filter run so text replacements
			// observe the normalized business payload and user schema edits are preserved.
			reconcileDeferredCodexIntNorm()
			// Replace selected strings after overrides and before final field deletion.
			for i := range rules.Replace {
				rule := &rules.Replace[i]
				if rule.Validate() != nil || !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, candidates) {
					continue
				}
				ruleWroteModel := false
				replaceNoteWrite := func(resolvedPath string) {
					noteRuleWrite(resolvedPath)
					if deferCodexIntNorm && payloadRuleTargetsPath(resolvedPath, modelPath) {
						ruleWroteModel = true
					}
				}
				if replacePayloadTextDoc(doc, protocol, root, rule, i, replaceNoteWrite) {
					mutated = true
					if ruleWroteModel {
						reconcileDeferredCodexIntNorm()
					}
				}
			}
			// Track selected deletions before reconciling the automatic image tool.
			applyPayloadFiltersDoc(doc, rules.Filter, root, candidates, protocol, fromProtocol, headers, hooks.onFilter, func(path string, existed bool) {
				if existed {
					mutated = true
					noteRuleDelete(path)
				}
				markTouched(path)
			})
			// Codex compatibility (#7270/#7384): reconcile only untouched automatic
			// image tools against the configured reasoning and route. Preserve explicit
			// tool edits and selection, and never evaluate payload rules a second time.
			if autoInjectedToolIdx >= 0 && !(userWroteToolChoice && docToolChoiceSelectsImageGeneration(doc, toolChoicePath)) {
				if codexConfiguredPayloadIncompatibleWithAutoImageGenDoc(doc, root, model, auth, headers) {
					if retractAutoInjectedImageGenerationToolAtIndexDoc(doc, toolsPath, autoInjectedToolIdx, originalHadEmptyTools) {
						mutated = true
					}
				}
			}
		}
	}
	return touched, mutated
}

// ApplyKeyPayloadFiltersDoc applies only the selected key's filters to a direct request.
func ApplyKeyPayloadFiltersDoc(doc *ojson.Doc, credential *cliproxyauth.Auth, target PayloadFilterTarget) {
	filters := config.PayloadFiltersFor(credential.ConfiguredKeyPayloadSource())
	if len(filters) == 0 {
		return
	}
	models := payloadModelCandidates(target.Model, target.RequestedModel)
	applyPayloadFiltersDoc(doc, filters, "", models, target.Protocol, target.FromProtocol, target.Headers, nil, nil)
}

// applyPayloadFiltersDoc reports matching paths before deletion and tracks successful deletions.
func applyPayloadFiltersDoc(doc *ojson.Doc, filters []config.PayloadFilterRule, root string, models []string, protocol, fromProtocol string, headers http.Header, onFilter func(string), track func(string, bool)) {
	for _, rule := range filters {
		if !payloadModelRulesMatchDoc(rule.Models, protocol, fromProtocol, headers, doc, root, models) {
			continue
		}
		for _, path := range rule.Params {
			fullPath := buildPayloadPath(root, path)
			if fullPath == "" {
				continue
			}
			resolvedPaths := resolvePayloadRulePathsDoc(doc, fullPath)
			for idx := len(resolvedPaths) - 1; idx >= 0; idx-- {
				resolvedPath := resolvedPaths[idx]
				if onFilter != nil {
					onFilter(resolvedPath)
				}
				existed := doc.Get(resolvedPath).Exists()
				if errDel := doc.Delete(resolvedPath); errDel == nil && track != nil {
					track(resolvedPath, existed)
				}
			}
		}
	}
}

func findLastImageGenerationToolIndexDoc(doc *ojson.Doc, toolsPath string) int {
	if doc == nil {
		return -1
	}
	tools := doc.Get(toolsPath)
	if !tools.Exists() || !tools.IsArray() {
		return -1
	}
	items := tools.Array()
	for idx := len(items) - 1; idx >= 0; idx-- {
		if strings.TrimSpace(items[idx].Get("type").String()) == "image_generation" {
			return idx
		}
	}
	return -1
}

func docToolChoiceSelectsImageGeneration(doc *ojson.Doc, toolChoicePath string) bool {
	if doc == nil || toolChoicePath == "" {
		return false
	}
	choice := doc.Get(toolChoicePath)
	if !choice.Exists() {
		return false
	}
	if choice.Type == ojson.String {
		return strings.EqualFold(strings.TrimSpace(choice.String()), "image_generation")
	}
	if !choice.IsObject() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(choice.Get("type").String())) {
	case "image_generation":
		return true
	case "tool":
		return strings.EqualFold(strings.TrimSpace(choice.Get("name").String()), "image_generation")
	case "allowed_tools":
		allowed := choice.Get("tools")
		if !allowed.IsArray() {
			return false
		}
		for _, tool := range allowed.Array() {
			if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "image_generation") {
				return true
			}
		}
	}
	return false
}

func codexConfiguredPayloadIncompatibleWithAutoImageGenDoc(doc *ojson.Doc, root, fallbackModel string, auth *cliproxyauth.Auth, headers http.Header) bool {
	if doc == nil {
		return false
	}
	configuredModel := strings.TrimSpace(doc.Get(buildPayloadPath(root, "model")).String())
	if configuredModel == "" {
		configuredModel = strings.TrimSpace(fallbackModel)
	}
	modelName := strings.TrimSpace(thinking.ParseSuffix(configuredModel).ModelName)
	if CodexModelSkipsAutoImageGeneration(modelName) {
		return true
	}
	if CodexResponsesLiteRequestForAuthDoc(doc, modelName, auth, headers) {
		return true
	}
	return CodexModelUsesResponsesLite(modelName) && CodexRequestHasReasoningForHostedImageDoc(doc, configuredModel)
}

func retractAutoInjectedImageGenerationToolAtIndexDoc(doc *ojson.Doc, toolsPath string, targetIdx int, originalHadEmptyTools bool) bool {
	tools := doc.Get(toolsPath)
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	toolItems := tools.Array()
	if targetIdx < 0 || targetIdx >= len(toolItems) {
		return false
	}
	if strings.TrimSpace(toolItems[targetIdx].Get("type").String()) != "image_generation" {
		return false
	}
	if len(toolItems) == 1 && !originalHadEmptyTools {
		return doc.Delete(toolsPath) == nil
	}
	return doc.Delete(toolsPath+"."+strconv.Itoa(targetIdx)) == nil
}

// ApplyPayloadConfigWithRequestTracked applies payload config and reports whether
// an applied rule targeted trackedPath or one of its descendants.
func ApplyPayloadConfigWithRequestTracked(cfg *config.Config, model, protocol, fromProtocol, root string, payload, original []byte, requestedModel string, requestPath string, headers http.Header, trackedPath string) ([]byte, bool) {
	out, touched := ApplyPayloadConfigWithTrackedPaths(cfg, model, protocol, fromProtocol, root, payload, original, requestedModel, requestPath, headers, trackedPath)
	return out, touched[trackedPath]
}

// ApplyPayloadConfigWithRequestTrackedDoc applies payload config in place on doc and reports whether
// an applied rule targeted trackedPath or one of its descendants.
func ApplyPayloadConfigWithRequestTrackedDoc(cfg *config.Config, model, protocol, fromProtocol, root string, doc *ojson.Doc, original []byte, requestedModel string, requestPath string, headers http.Header, trackedPath string) bool {
	touched := ApplyPayloadConfigWithTrackedPathsDoc(cfg, model, protocol, fromProtocol, root, doc, original, requestedModel, requestPath, headers, trackedPath)
	return touched[trackedPath]
}

func isImagesEndpointRequestPath(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	if path == "/v1/images/generations" || path == "/v1/images/edits" {
		return true
	}
	// Be tolerant of prefix routers that may report a longer matched route.
	if strings.HasSuffix(path, "/v1/images/generations") || strings.HasSuffix(path, "/v1/images/edits") {
		return true
	}
	if strings.HasSuffix(path, "/images/generations") || strings.HasSuffix(path, "/images/edits") {
		return true
	}
	return false
}

// shouldStripImageGeneration reports whether the built-in image_generation tool must be
// removed from the outbound payload for the given mode and request path.
//   - All: strip on every endpoint.
//   - Chat: strip only on non-images endpoints; keep it on /v1/images/* endpoints.
//   - Off / Passthrough: never strip. Off injects the tool elsewhere; Passthrough forwards
//     the client payload untouched.
func shouldStripImageGeneration(mode config.DisableImageGenerationMode, requestPath string) bool {
	switch mode {
	case config.DisableImageGenerationAll:
		return true
	case config.DisableImageGenerationChat:
		return !isImagesEndpointRequestPath(requestPath)
	default:
		return false
	}
}

func payloadModelRulesMatchDoc(rules []config.PayloadModelRule, protocol string, fromProtocol string, headers http.Header, doc *ojson.Doc, root string, models []string) bool {
	if len(rules) == 0 || len(models) == 0 || doc == nil {
		return false
	}
	for _, model := range models {
		for _, entry := range rules {
			if !payloadModelSelectorMatches(entry, model, protocol, fromProtocol, headers) {
				continue
			}
			if payloadModelRuleConditionsMatchDoc(doc, root, entry) {
				return true
			}
		}
	}
	return false
}

func payloadModelSelectorMatches(entry config.PayloadModelRule, model, protocol, fromProtocol string, headers http.Header) bool {
	name, ep := strings.TrimSpace(entry.Name), strings.TrimSpace(entry.Protocol)
	return name != "" && (ep == "" || protocol == "" || strings.EqualFold(ep, protocol)) && payloadFromProtocolMatches(entry.FromProtocol, fromProtocol) && payloadHeadersMatch(headers, entry.Headers) && matchModelPattern(name, model)
}

func payloadModelRuleConditionsMatchDoc(doc *ojson.Doc, root string, rule config.PayloadModelRule) bool {
	if !payloadMatchConditionsMatchDoc(doc, root, rule.Match) {
		return false
	}
	if !payloadNotMatchConditionsMatchDoc(doc, root, rule.NotMatch) {
		return false
	}
	if !payloadExistConditionsMatchDoc(doc, root, rule.Exist) {
		return false
	}
	if !payloadNotExistConditionsMatchDoc(doc, root, rule.NotExist) {
		return false
	}
	return true
}

func payloadMatchConditionsMatchDoc(doc *ojson.Doc, root string, conditions []map[string]any) bool {
	for _, condition := range conditions {
		for path, value := range condition {
			if strings.TrimSpace(path) == "" {
				continue
			}
			if !payloadPathMatchesValueDoc(doc, buildPayloadPath(root, path), value) {
				return false
			}
		}
	}
	return true
}

func payloadNotMatchConditionsMatchDoc(doc *ojson.Doc, root string, conditions []map[string]any) bool {
	for _, condition := range conditions {
		for path, value := range condition {
			if strings.TrimSpace(path) == "" {
				continue
			}
			if payloadPathMatchesValueDoc(doc, buildPayloadPath(root, path), value) {
				return false
			}
		}
	}
	return true
}

func payloadExistConditionsMatchDoc(doc *ojson.Doc, root string, paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if !payloadPathExistsDoc(doc, buildPayloadPath(root, path)) {
			return false
		}
	}
	return true
}

func payloadNotExistConditionsMatchDoc(doc *ojson.Doc, root string, paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if payloadPathExistsDoc(doc, buildPayloadPath(root, path)) {
			return false
		}
	}
	return true
}

func payloadPathMatchesValueDoc(doc *ojson.Doc, path string, value any) bool {
	for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, path) {
		result := payloadGetPathDoc(doc, resolvedPath)
		if !result.Exists() {
			continue
		}
		if payloadResultEquals(result, value) {
			return true
		}
	}
	return false
}

func payloadPathExistsDoc(doc *ojson.Doc, path string) bool {
	for _, resolvedPath := range resolvePayloadRulePathsDoc(doc, path) {
		result := payloadGetPathDoc(doc, resolvedPath)
		if result.Exists() && result.Type != ojson.Null {
			return true
		}
	}
	return false
}

func payloadPathMatchesValue(payload []byte, path string, value any) bool {
	for _, resolvedPath := range resolvePayloadRulePaths(payload, path) {
		result := payloadGetPathBytes(payload, resolvedPath)
		if !result.Exists() {
			continue
		}
		if payloadResultEquals(result, value) {
			return true
		}
	}
	return false
}

func payloadPathExists(payload []byte, path string) bool {
	for _, resolvedPath := range resolvePayloadRulePaths(payload, path) {
		result := payloadGetPathBytes(payload, resolvedPath)
		if result.Exists() && result.Type != ojson.Null {
			return true
		}
	}
	return false
}

func payloadResultEquals(result ojson.Result, value any) bool {
	if eq, handled := payloadResultEqualsFast(result, value); handled {
		return eq
	}
	actual, ok := normalizedPayloadResult(result)
	if !ok {
		return false
	}
	expected, ok := normalizedPayloadValue(value)
	if !ok {
		return false
	}
	return reflect.DeepEqual(actual, expected)
}

func normalizedPayloadResult(result ojson.Result) (any, bool) {
	if !result.Exists() {
		return nil, false
	}
	raw := strings.TrimSpace(result.Raw)
	if raw == "" {
		encoded, errMarshal := json.Marshal(result.Value())
		if errMarshal != nil {
			return nil, false
		}
		raw = string(encoded)
	}
	return normalizedPayloadJSON([]byte(raw))
}

func normalizedPayloadValue(value any) (any, bool) {
	encoded, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return nil, false
	}
	return normalizedPayloadJSON(encoded)
}

func normalizedPayloadJSON(data []byte) (any, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, false
	}
	var out any
	if errUnmarshal := json.Unmarshal(data, &out); errUnmarshal != nil {
		return nil, false
	}
	return out, true
}

func payloadFromProtocolMatches(pattern, fromProtocol string) bool {
	pattern = normalizePayloadFromProtocol(pattern)
	if pattern == "" {
		return true
	}
	fromProtocol = normalizePayloadFromProtocol(fromProtocol)
	if fromProtocol == "" {
		return false
	}
	return strings.EqualFold(pattern, fromProtocol)
}

func normalizePayloadFromProtocol(protocol string) string {
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	switch protocol {
	case "openai-response", "openai-responses", "response":
		return "responses"
	default:
		return protocol
	}
}

func payloadHeadersMatch(headers http.Header, rules map[string]string) bool {
	if len(rules) == 0 {
		return true
	}
	for key, pattern := range rules {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		values := payloadHeaderValues(headers, key)
		if len(values) == 0 {
			return false
		}
		matched := false
		for _, value := range values {
			if matchModelPattern(pattern, value) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func payloadHeaderValues(headers http.Header, key string) []string {
	if headers == nil {
		return nil
	}
	var values []string
	for headerKey, headerValues := range headers {
		if strings.EqualFold(headerKey, key) {
			values = append(values, headerValues...)
		}
	}
	return values
}

func payloadModelCandidates(model, requestedModel string, sourceModelIDs ...string) []string {
	model = strings.TrimSpace(model)
	requestedModel = strings.TrimSpace(requestedModel)
	if model == "" && requestedModel == "" && len(sourceModelIDs) == 0 {
		return nil
	}
	candidates := make([]string, 0, 3+len(sourceModelIDs))
	seen := make(map[string]struct{}, 3)
	addCandidate := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, value)
	}
	if model != "" {
		addCandidate(model)
	}
	if requestedModel != "" {
		parsed := thinking.ParseSuffix(requestedModel)
		base := strings.TrimSpace(parsed.ModelName)
		if base != "" {
			addCandidate(base)
		}
		if parsed.HasSuffix {
			addCandidate(requestedModel)
		}
	}
	// Selectors are case-sensitive, so keep the canonical source spelling even if the request differs only by case.
	for _, id := range sourceModelIDs {
		if id := strings.TrimSpace(id); id != "" && !slices.Contains(candidates, id) {
			candidates = append(candidates, id)
		}
	}
	return candidates
}

// buildPayloadPath combines an optional root path with a relative parameter path.
// When root is empty, the parameter path is used as-is. When root is non-empty,
// the parameter path is treated as relative to root.
func buildPayloadPath(root, path string) string {
	r := strings.TrimSpace(root)
	p := strings.TrimSpace(path)
	if r == "" {
		return p
	}
	if p == "" {
		return r
	}
	if strings.HasPrefix(p, ".") {
		p = p[1:]
	}
	return r + "." + p
}

func payloadRuleTargetsPath(path, trackedPath string) bool {
	if trackedPath == "" || path == "" {
		return false
	}
	return path == trackedPath || strings.HasPrefix(path, trackedPath+".") || strings.HasPrefix(trackedPath, path+".")
}

func resolvePayloadRulePathsDoc(doc *ojson.Doc, path string) []string {
	if doc == nil {
		return nil
	}
	return resolvePayloadRulePathsFromGetter(doc.Get, path)
}

func resolvePayloadRulePaths(payload []byte, path string) []string {
	return resolvePayloadRulePathsFromGetter(func(p string) ojson.Result {
		return payloadValueAtPath(payload, p)
	}, path)
}

func resolvePayloadRulePathsFromGetter(get func(string) ojson.Result, path string) []string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if !strings.Contains(path, "#(") {
		return []string{path}
	}
	parts := splitPayloadRulePath(path)
	if len(parts) == 0 {
		return nil
	}
	paths := []string{""}
	for _, part := range parts {
		query, allMatches, ok := parsePayloadQueryPathPart(part)
		if !ok {
			for i := range paths {
				paths[i] = appendPayloadPathPart(paths[i], part)
			}
			continue
		}
		nextPaths := make([]string, 0, len(paths))
		for _, basePath := range paths {
			array := get(basePath)
			if !array.Exists() || !array.IsArray() {
				continue
			}
			for index, item := range array.Array() {
				if !payloadQueryMatches(item, query) {
					continue
				}
				nextPaths = append(nextPaths, appendPayloadPathPart(basePath, strconv.Itoa(index)))
				if !allMatches {
					break
				}
			}
		}
		paths = nextPaths
		if len(paths) == 0 {
			return nil
		}
	}
	return paths
}

func splitPayloadRulePath(path string) []string {
	var parts []string
	start := 0
	depth := 0
	var quote byte
	escaped := false
	for i := 0; i < len(path); i++ {
		ch := path[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '(' {
			depth++
			continue
		}
		if ch == ')' {
			if depth > 0 {
				depth--
			}
			continue
		}
		if ch == '.' && depth == 0 {
			parts = append(parts, path[start:i])
			start = i + 1
		}
	}
	parts = append(parts, path[start:])
	return parts
}

func parsePayloadQueryPathPart(part string) (string, bool, bool) {
	if !strings.HasPrefix(part, "#(") {
		return "", false, false
	}
	closeIndex := findPayloadQueryClose(part)
	if closeIndex < 0 {
		return "", false, false
	}
	suffix := part[closeIndex+1:]
	if suffix != "" && suffix != "#" {
		return "", false, false
	}
	return strings.TrimSpace(part[2:closeIndex]), suffix == "#", true
}

func findPayloadQueryClose(part string) int {
	var quote byte
	escaped := false
	depth := 1
	for i := 2; i < len(part); i++ {
		ch := part[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '(' {
			depth++
			continue
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func appendPayloadPathPart(path, part string) string {
	if path == "" {
		return part
	}
	if part == "" {
		return path
	}
	return path + "." + part
}

func payloadValueAtPath(payload []byte, path string) ojson.Result {
	if path == "" {
		return util.ParseGJSONBytesNoCopy(payload)
	}
	return ojson.GetBytesNoCopy(payload, path)
}

func payloadQueryMatches(item ojson.Result, query string) bool {
	for _, orPart := range splitPayloadLogical(query, "||") {
		if payloadQueryAndMatches(item, orPart) {
			return true
		}
	}
	return false
}

func payloadQueryAndMatches(item ojson.Result, query string) bool {
	parts := splitPayloadLogical(query, "&&")
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		if !payloadQueryTermMatches(item, part) {
			return false
		}
	}
	return true
}

func splitPayloadLogical(query, operator string) []string {
	var parts []string
	start := 0
	var quote byte
	escaped := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if strings.HasPrefix(query[i:], operator) {
			parts = append(parts, strings.TrimSpace(query[start:i]))
			i += len(operator) - 1
			start = i + 1
		}
	}
	parts = append(parts, strings.TrimSpace(query[start:]))
	return parts
}

func removeToolTypeFromPayloadWithRootDoc(doc *ojson.Doc, root string, toolType string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	toolType = strings.TrimSpace(toolType)
	if toolType == "" {
		return false
	}
	mutated := removeToolTypeFromToolsArrayDoc(doc, buildPayloadPath(root, "tools"), toolType)
	if removeToolTypeFromAdditionalToolsInputDoc(doc, buildPayloadPath(root, "input"), toolType) {
		mutated = true
	}
	return mutated
}

func removeToolTypeFromAdditionalToolsInputDoc(doc *ojson.Doc, inputPath string, toolType string) bool {
	input := doc.Get(inputPath)
	if !input.Exists() || !input.IsArray() {
		return false
	}
	items := input.Array()
	mutated := false
	var emptyAdditionalIndices map[int]struct{}
	for idx, item := range items {
		if strings.TrimSpace(item.Get("type").String()) != "additional_tools" {
			continue
		}
		toolsPath := inputPath + "." + strconv.Itoa(idx) + ".tools"
		if !removeToolTypeFromToolsArrayDoc(doc, toolsPath, toolType) {
			continue
		}
		mutated = true
		if remaining := doc.Get(toolsPath); remaining.IsArray() && len(remaining.Array()) == 0 {
			if emptyAdditionalIndices == nil {
				emptyAdditionalIndices = make(map[int]struct{})
			}
			emptyAdditionalIndices[idx] = struct{}{}
		}
	}
	if len(emptyAdditionalIndices) > 0 {
		updatedItems := doc.Get(inputPath).Array()
		filteredInput := make([][]byte, 0, len(updatedItems)-len(emptyAdditionalIndices))
		for idx, item := range updatedItems {
			if _, drop := emptyAdditionalIndices[idx]; drop {
				continue
			}
			filteredInput = append(filteredInput, []byte(item.Raw))
		}
		_ = doc.SetRawBytes(inputPath, JoinRawJSONArray(filteredInput))
	}
	return mutated
}

func removeToolChoiceFromPayloadWithRootDoc(doc *ojson.Doc, root string, toolType string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	toolType = strings.TrimSpace(toolType)
	if toolType == "" {
		return false
	}
	toolChoicePath := buildPayloadPath(root, "tool_choice")
	return removeToolChoiceFromPayloadDoc(doc, toolChoicePath, toolType)
}

func removeToolChoiceFromPayloadDoc(doc *ojson.Doc, toolChoicePath string, toolType string) bool {
	choice := doc.Get(toolChoicePath)
	if !choice.Exists() {
		return false
	}
	if choice.Type == ojson.String {
		if strings.EqualFold(strings.TrimSpace(choice.String()), toolType) {
			return doc.Delete(toolChoicePath) == nil
		}
		return false
	}
	if choice.Type != ojson.JSON {
		return false
	}
	choiceType := strings.TrimSpace(choice.Get("type").String())
	if strings.EqualFold(choiceType, toolType) {
		return doc.Delete(toolChoicePath) == nil
	}
	if strings.EqualFold(choiceType, "tool") {
		name := strings.TrimSpace(choice.Get("name").String())
		if strings.EqualFold(name, toolType) {
			return doc.Delete(toolChoicePath) == nil
		}
	}
	if strings.EqualFold(choiceType, "allowed_tools") {
		allowedToolsPath := toolChoicePath + ".tools"
		allowed := doc.Get(allowedToolsPath)
		if !allowed.Exists() || !allowed.IsArray() {
			return false
		}
		items := allowed.Array()
		filtered := make([][]byte, 0, len(items))
		removed := false
		for _, item := range items {
			if strings.EqualFold(strings.TrimSpace(item.Get("type").String()), toolType) {
				removed = true
				continue
			}
			filtered = append(filtered, []byte(item.Raw))
		}
		if !removed {
			return false
		}
		if len(filtered) == 0 {
			return doc.Delete(toolChoicePath) == nil
		}
		return doc.SetRawBytes(allowedToolsPath, JoinRawJSONArray(filtered)) == nil
	}
	return false
}

func removeToolTypeFromToolsArrayDoc(doc *ojson.Doc, toolsPath string, toolType string) bool {
	tools := doc.Get(toolsPath)
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	toolItems := tools.Array()
	removed := false
	for _, tool := range toolItems {
		if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), toolType) {
			removed = true
			break
		}
	}
	if !removed {
		return false
	}
	filtered := make([][]byte, 0, len(toolItems))
	for _, tool := range toolItems {
		if !strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), toolType) {
			filtered = append(filtered, []byte(tool.Raw))
		}
	}
	return doc.SetRawBytes(toolsPath, JoinRawJSONArray(filtered)) == nil
}

func removeToolTypeFromToolsArray(payload []byte, toolsPath string, toolType string) []byte {
	if len(payload) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !removeToolTypeFromToolsArrayDoc(doc, toolsPath, toolType) {
		return payload
	}
	return doc.Bytes()
}

func setPayloadValueIfDifferent(payload []byte, path string, value any) []byte {
	updated, _ := setPayloadValueIfDifferentTracked(payload, path, value)
	return updated
}

func setPayloadValueIfDifferentTracked(payload []byte, path string, value any) ([]byte, bool) {
	current := ojson.GetBytesNoCopy(payload, path)
	switch typed := value.(type) {
	case string:
		if current.Type == ojson.String && current.String() == typed {
			return payload, true
		}
	case bool:
		if (typed && current.Type == ojson.True) || (!typed && current.Type == ojson.False) {
			return payload, true
		}
	case nil:
		if current.Raw == "null" {
			return payload, true
		}
	default:
		expectedJSON, errSet := ojson.SetBytes([]byte(`{}`), "value", value)
		if errSet != nil {
			return payload, false
		}
		expected := ojson.GetBytesNoCopy(expectedJSON, "value")
		if expected.Raw == "" {
			return payload, false
		}
		if len(current.Indexes) == 0 && current.Raw == expected.Raw {
			return payload, true
		}
		updated, errSet := ojson.SetRawBytes(payload, path, []byte(expected.Raw))
		if errSet != nil {
			return payload, false
		}
		return updated, true
	}
	updated, errSet := ojson.SetBytes(payload, path, value)
	if errSet != nil {
		return payload, false
	}
	return updated, true
}

func setPayloadValueIfDifferentDocTracked(doc *ojson.Doc, path string, value any) (bool, bool) {
	if doc == nil {
		return false, false
	}
	current := doc.Get(path)
	switch typed := value.(type) {
	case string:
		if len(current.Indexes) == 0 && current.Type == ojson.String && current.String() == typed {
			return false, true
		}
	case bool:
		if len(current.Indexes) == 0 && ((typed && current.Type == ojson.True) || (!typed && current.Type == ojson.False)) {
			return false, true
		}
	case nil:
		if len(current.Indexes) == 0 && current.Raw == "null" {
			return false, true
		}
	default:
		expectedJSON, errSet := ojson.SetBytes([]byte(`{}`), "value", value)
		if errSet != nil {
			return false, false
		}
		expected := ojson.GetBytesNoCopy(expectedJSON, "value")
		if expected.Raw == "" {
			return false, false
		}
		if len(current.Indexes) == 0 && current.Raw == expected.Raw {
			return false, true
		}
		if errSet := doc.SetRaw(path, expected.Raw); errSet != nil {
			return false, false
		}
		return true, true
	}
	if errSet := doc.Set(path, value); errSet != nil {
		return false, false
	}
	return true, true
}

func setPayloadRawValueIfDifferentDocTracked(doc *ojson.Doc, path string, value []byte) (bool, bool) {
	if doc == nil {
		return false, false
	}
	current := doc.Get(path)
	if current.Exists() && len(current.Indexes) == 0 && current.Raw == string(value) {
		return false, true
	}
	if errSet := doc.SetRawBytes(path, value); errSet != nil {
		return false, false
	}
	return true, true
}

func payloadRawValue(value any) ([]byte, bool) {
	if value == nil {
		return nil, false
	}
	switch typed := value.(type) {
	case string:
		return []byte(typed), true
	case []byte:
		return typed, true
	default:
		raw, errMarshal := json.Marshal(typed)
		if errMarshal != nil {
			return nil, false
		}
		return raw, true
	}
}

func PayloadRequestedModel(opts cliproxyexecutor.Options, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if len(opts.Metadata) == 0 {
		return fallback
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey]
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return fallback
		}
		return strings.TrimSpace(v)
	case []byte:
		if len(v) == 0 {
			return fallback
		}
		trimmed := strings.TrimSpace(string(v))
		if trimmed == "" {
			return fallback
		}
		return trimmed
	default:
		return fallback
	}
}

type payloadRequestPathContextKey struct{}

// WithPayloadRequestPath attaches the inbound request path to ctx so pre-translation
// guards (such as disable-image-generation) can distinguish /v1/images/* from chat/responses.
func WithPayloadRequestPath(ctx context.Context, requestPath string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	requestPath = strings.TrimSpace(requestPath)
	if requestPath == "" {
		return ctx
	}
	return context.WithValue(ctx, payloadRequestPathContextKey{}, requestPath)
}

// PayloadRequestPathFromContext returns the inbound request path previously stored via WithPayloadRequestPath.
func PayloadRequestPathFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if raw, ok := ctx.Value(payloadRequestPathContextKey{}).(string); ok {
		return strings.TrimSpace(raw)
	}
	return ""
}

// StripDisabledResponsesImageGenerationPayload removes image_generation tools and
// image_generation tool_choice from OpenAI Responses payloads before translation to
// Gemini-family targets when multimedia.disable-image-generation disables image generation
// for the inbound requestPath. Explicit payload.override rules still run afterward.
func StripDisabledResponsesImageGenerationPayload(cfg *config.Config, requestPath string, from, to sdktranslator.Format, payload []byte) []byte {
	if cfg == nil || len(payload) == 0 || from != sdktranslator.FormatOpenAIResponse {
		return payload
	}
	switch to {
	case sdktranslator.FormatGemini, sdktranslator.FormatAntigravity:
	default:
		return payload
	}
	if !shouldStripImageGeneration(cfg.DisableImageGeneration, requestPath) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	mutated := removeToolTypeFromPayloadWithRootDoc(doc, "", "image_generation")
	if removeToolChoiceFromPayloadWithRootDoc(doc, "", "image_generation") {
		mutated = true
	}
	if !mutated {
		return payload
	}
	return doc.Bytes()
}

func PayloadRequestPath(opts cliproxyexecutor.Options) string {
	if len(opts.Metadata) == 0 {
		return ""
	}
	raw, ok := opts.Metadata[cliproxyexecutor.RequestPathMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

// matchModelPattern performs simple wildcard matching where '*' matches zero or more characters.
// Examples:
//
//	"*-5" matches "gpt-5"
//	"gpt-*" matches "gpt-5" and "gpt-4"
//	"gemini-*-pro" matches "gemini-2.5-pro" and "gemini-3-pro".
func matchModelPattern(pattern, model string) bool {
	pattern = strings.TrimSpace(pattern)
	model = strings.TrimSpace(model)
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	// Iterative glob-style matcher supporting only '*' wildcard.
	pi, si := 0, 0
	starIdx := -1
	matchIdx := 0
	for si < len(model) {
		if pi < len(pattern) && (pattern[pi] == model[si]) {
			pi++
			si++
			continue
		}
		if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
			continue
		}
		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
			continue
		}
		return false
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}
