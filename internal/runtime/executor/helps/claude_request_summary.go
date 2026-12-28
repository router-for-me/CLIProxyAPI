package helps

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// ClaudeRequestBodySummary indexes top-level members of an immutable Claude
// request payload in a single pass and lazily caches derived classifications
// so upstream header construction does not repeatedly re-scan large bodies.
//
// Callers must not mutate body while using the summary or retain string values
// returned by the summary past body's lifetime without cloning them.
type ClaudeRequestBodySummary struct {
	body []byte

	// Top-level JSON members captured with first-key-wins semantics.
	model               ojson.Result
	messages            ojson.Result
	system              ojson.Result
	tools               ojson.Result
	metadata            ojson.Result
	maxTokens           ojson.Result
	thinking            ojson.Result
	outputConfig        ojson.Result
	safeguards          ojson.Result
	fallbacks           ojson.Result
	fallbackCreditToken ojson.Result
	speed               ojson.Result
	diagnostics         ojson.Result
	thread              ojson.Result
	cacheControl        ojson.Result

	// Cached nested lookups on small top-level objects.
	thinkingParsed          bool
	thinkingType            string
	thinkingDisplay         ojson.Result
	hasThinkingBlockBinding bool

	// Cached escape checks.
	messagesEscapeChecked bool
	messagesHasEscape     bool

	// Cached JSON validity (evaluated at most once, only when 1h TTL matches).
	validChecked bool
	validJSON    bool

	// Cached single-pass system scan.
	systemScanned       bool
	firstSystemText     string
	systemIsSubagent    bool
	systemHasSysTitle   bool
	systemHasAnyTitle   bool
	systemHas1hTTL      bool
	systemHasValidCache bool

	// Cached single-pass tools scan.
	toolsScanned       bool
	toolsNonEmpty      bool
	toolsHasAdvisor    bool
	toolsUsesAdvanced  bool
	toolsHas1hTTL      bool
	toolsHasValidCache bool

	// Cached single-pass messages scan (runs at most once if pre-filters do not skip it).
	messagesScanned          bool
	messagesHasPerTurnTiming bool
	messagesHasInlineToolAdd bool
	messagesHasClearAt       bool
	messagesHasSysTitle      bool
	messagesHasAnyTitle      bool
	messagesHas1hTTL         bool
	messagesHasValidCache    bool

	// Cached derived flags.
	quotaProbeChecked bool
	quotaProbe        bool

	titleHelperChecked bool
	titleHelper        bool

	subagentBodyChecked bool
	subagentBody        bool

	has1hTTLChecked bool
	has1hTTL        bool

	hasEvictChecked bool
	hasEvict        bool

	hasMsgTimingChecked bool
	hasMsgTiming        bool

	hasInlineToolsChecked bool
	hasInlineTools        bool

	hasMsgClearAtChecked bool
	hasMsgClearAt        bool

	hasValidCacheChecked bool
	hasValidCache        bool
}

// ParseClaudeRequestBodySummary performs one zero-copy top-level object pass
// over body and records first-key-wins references for fields inspected during
// Claude header assembly.
func ParseClaudeRequestBodySummary(body []byte) ClaudeRequestBodySummary {
	s := ClaudeRequestBodySummary{body: body}
	if len(body) == 0 {
		return s
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return s
	}
	root.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "model":
			if !s.model.Exists() {
				s.model = val
			}
		case "messages":
			if !s.messages.Exists() {
				s.messages = val
			}
		case "system":
			if !s.system.Exists() {
				s.system = val
			}
		case "tools":
			if !s.tools.Exists() {
				s.tools = val
			}
		case "metadata":
			if !s.metadata.Exists() {
				s.metadata = val
			}
		case "max_tokens":
			if !s.maxTokens.Exists() {
				s.maxTokens = val
			}
		case "thinking":
			if !s.thinking.Exists() {
				s.thinking = val
			}
		case "output_config":
			if !s.outputConfig.Exists() {
				s.outputConfig = val
			}
		case "safeguards":
			if !s.safeguards.Exists() {
				s.safeguards = val
			}
		case "fallbacks":
			if !s.fallbacks.Exists() {
				s.fallbacks = val
			}
		case "fallback_credit_token":
			if !s.fallbackCreditToken.Exists() {
				s.fallbackCreditToken = val
			}
		case "speed":
			if !s.speed.Exists() {
				s.speed = val
			}
		case "diagnostics":
			if !s.diagnostics.Exists() {
				s.diagnostics = val
			}
		case "thread":
			if !s.thread.Exists() {
				s.thread = val
			}
		case "cache_control":
			if !s.cacheControl.Exists() {
				s.cacheControl = val
			}
		}
		return true
	})
	return s
}

func (s *ClaudeRequestBodySummary) HasBody() bool {
	return len(s.body) > 0
}

func (s *ClaudeRequestBodySummary) Model() string {
	return s.model.String()
}

func (s *ClaudeRequestBodySummary) ensureThinkingParsed() {
	if s.thinkingParsed {
		return
	}
	s.thinkingParsed = true
	if !s.thinking.IsObject() {
		return
	}
	var typ, display, blockBinding ojson.Result
	s.thinking.ForEach(func(k, v ojson.Result) bool {
		switch k.Str {
		case "type":
			if !typ.Exists() {
				typ = v
			}
		case "display":
			if !display.Exists() {
				display = v
			}
		case "block_binding":
			if !blockBinding.Exists() {
				blockBinding = v
			}
		}
		return true
	})
	s.thinkingType = typ.String()
	s.thinkingDisplay = display
	s.hasThinkingBlockBinding = blockBinding.Exists()
}

func (s *ClaudeRequestBodySummary) ThinkingType() string {
	s.ensureThinkingParsed()
	return s.thinkingType
}

func (s *ClaudeRequestBodySummary) ThinkingDisplay() (string, bool) {
	s.ensureThinkingParsed()
	if s.thinkingDisplay.Type != ojson.String {
		return "", false
	}
	return s.thinkingDisplay.String(), true
}

func (s *ClaudeRequestBodySummary) HasThinkingBlockBinding() bool {
	s.ensureThinkingParsed()
	return s.hasThinkingBlockBinding
}

func (s *ClaudeRequestBodySummary) HasSafeguards() bool {
	return s.safeguards.Exists()
}

func (s *ClaudeRequestBodySummary) HasFallbacks() bool {
	return s.fallbacks.Exists()
}

func (s *ClaudeRequestBodySummary) HasFallbackCreditToken() bool {
	return s.fallbackCreditToken.Exists()
}

func (s *ClaudeRequestBodySummary) Speed() (string, bool) {
	if s.speed.Type != ojson.String {
		return "", false
	}
	return s.speed.String(), true
}

func (s *ClaudeRequestBodySummary) HasDiagnostics() bool {
	return s.diagnostics.Exists()
}

func (s *ClaudeRequestBodySummary) HasDiagnosticsObject() bool {
	return s.diagnostics.IsObject()
}

func (s *ClaudeRequestBodySummary) HasThreadObject() bool {
	return s.thread.IsObject()
}

func (s *ClaudeRequestBodySummary) ThreadPreviousMessageID() string {
	if !s.thread.IsObject() {
		return ""
	}
	return s.thread.Get("previous_message_id").String()
}

func (s *ClaudeRequestBodySummary) HasOutputConfigTiming() bool {
	if !s.outputConfig.Exists() {
		return false
	}
	return s.outputConfig.Get("timing").Exists()
}

func (s *ClaudeRequestBodySummary) HasEvictOnComplete() bool {
	if !s.hasEvictChecked {
		s.hasEvictChecked = true
		s.hasEvict = bytes.Contains(s.body, []byte(`"evict_on_complete"`))
	}
	return s.hasEvict
}

func (s *ClaudeRequestBodySummary) messagesRawBytes() []byte {
	if !s.messages.IsArray() || len(s.messages.Raw) == 0 {
		return nil
	}
	start := s.messages.Index
	end := start + len(s.messages.Raw)
	if start >= 0 && end <= len(s.body) {
		return s.body[start:end]
	}
	return []byte(s.messages.Raw)
}

func (s *ClaudeRequestBodySummary) hasMessagesEscape() bool {
	if !s.messagesEscapeChecked {
		s.messagesEscapeChecked = true
		s.messagesHasEscape = hasPrintableASCIIUnicodeEscape(s.messagesRawBytes())
	}
	return s.messagesHasEscape
}

func (s *ClaudeRequestBodySummary) messagesMayContainAny(needles ...string) bool {
	raw := s.messagesRawBytes()
	if len(raw) == 0 {
		return false
	}
	if s.hasMessagesEscape() {
		return true
	}
	for _, needle := range needles {
		if bytes.Contains(raw, []byte(needle)) {
			return true
		}
	}
	return false
}

func (s *ClaudeRequestBodySummary) isValidJSON() bool {
	if !s.validChecked {
		s.validChecked = true
		s.validJSON = ojson.ValidBytes(s.body)
	}
	return s.validJSON
}

func (s *ClaudeRequestBodySummary) ensureSystemScanned() {
	if s.systemScanned {
		return
	}
	s.systemScanned = true
	if !s.system.Exists() {
		return
	}
	if s.system.IsArray() {
		first := true
		s.system.ForEach(func(_, part ojson.Result) bool {
			text := part.Get("text").String()
			if first {
				s.firstSystemText = text
				if strings.Contains(text, "cc_is_subagent=true") {
					s.systemIsSubagent = true
				}
				first = false
			}
			if !s.systemHasSysTitle && matchesClaudeSystemTitleInstruction(text) {
				s.systemHasSysTitle = true
				s.systemHasAnyTitle = true
			} else if !s.systemHasAnyTitle && matchesClaudeTitlePrompt(text) {
				s.systemHasAnyTitle = true
			}
			if !s.systemHas1hTTL || !s.systemHasValidCache {
				cc := part.Get("cache_control")
				if cc.IsObject() {
					if cc.Get("ttl").String() == "1h" {
						s.systemHas1hTTL = true
					}
					if IsValidClaudeCacheControl(cc) {
						s.systemHasValidCache = true
					}
				}
			}
			return true
		})
		return
	}
	if s.system.Type == ojson.String {
		text := s.system.String()
		s.firstSystemText = text
		if strings.Contains(text, "cc_is_subagent=true") {
			s.systemIsSubagent = true
		}
		if matchesClaudeSystemTitleInstruction(text) {
			s.systemHasSysTitle = true
			s.systemHasAnyTitle = true
		} else if matchesClaudeTitlePrompt(text) {
			s.systemHasAnyTitle = true
		}
		return
	}
	// Preserve title helper matching when system is non-array, non-string JSON.
	text := s.system.String()
	if matchesClaudeSystemTitleInstruction(text) {
		s.systemHasSysTitle = true
		s.systemHasAnyTitle = true
	} else if matchesClaudeTitlePrompt(text) {
		s.systemHasAnyTitle = true
	}
}

func (s *ClaudeRequestBodySummary) ensureToolsScanned() {
	if s.toolsScanned {
		return
	}
	s.toolsScanned = true
	if !s.tools.Exists() || s.tools.Type == ojson.Null {
		return
	}
	if !s.tools.IsArray() {
		// Non-null, non-array tools matches len(tools.Array()) > 0.
		s.toolsNonEmpty = true
		return
	}
	s.tools.ForEach(func(_, tool ojson.Result) bool {
		s.toolsNonEmpty = true
		if !tool.IsObject() {
			return true
		}
		var toolType, deferLoading, inputExamples, allowedCallers, cc ojson.Result
		tool.ForEach(func(k, v ojson.Result) bool {
			switch k.Str {
			case "type":
				if !toolType.Exists() {
					toolType = v
				}
			case "defer_loading":
				if !deferLoading.Exists() {
					deferLoading = v
				}
			case "input_examples":
				if !inputExamples.Exists() {
					inputExamples = v
				}
			case "allowed_callers":
				if !allowedCallers.Exists() {
					allowedCallers = v
				}
			case "cache_control":
				if !cc.Exists() {
					cc = v
				}
			}
			return true
		})
		if toolType.Exists() {
			lowerType := strings.ToLower(strings.TrimSpace(toolType.String()))
			if strings.HasPrefix(lowerType, "advisor_") {
				s.toolsHasAdvisor = true
			}
			if strings.HasPrefix(lowerType, "tool_search_tool_") {
				s.toolsUsesAdvanced = true
			}
		}
		if deferLoading.Bool() || inputExamples.Exists() || allowedCallers.Exists() {
			s.toolsUsesAdvanced = true
		}
		if cc.IsObject() {
			if cc.Get("ttl").String() == "1h" {
				s.toolsHas1hTTL = true
			}
			if IsValidClaudeCacheControl(cc) {
				s.toolsHasValidCache = true
			}
		}
		return true
	})
}

func (s *ClaudeRequestBodySummary) ensureMessagesScanned() {
	if s.messagesScanned {
		return
	}
	s.messagesScanned = true
	if !s.messages.IsArray() {
		return
	}
	s.messages.ForEach(func(_, msg ojson.Result) bool {
		if !msg.IsObject() {
			return true
		}
		var role, content, outputConfig, clearAt ojson.Result
		msg.ForEach(func(k, v ojson.Result) bool {
			switch k.Str {
			case "role":
				if !role.Exists() {
					role = v
				}
			case "content":
				if !content.Exists() {
					content = v
				}
			case "output_config":
				if !outputConfig.Exists() {
					outputConfig = v
				}
			case "clear_at":
				if !clearAt.Exists() {
					clearAt = v
				}
			}
			return true
		})
		if !s.messagesHasPerTurnTiming && outputConfig.Exists() && outputConfig.Get("timing").Exists() {
			s.messagesHasPerTurnTiming = true
		}
		if clearAt.Exists() {
			s.messagesHasClearAt = true
		}
		isSystemRole := role.String() == "system"
		if content.IsArray() {
			content.ForEach(func(_, block ojson.Result) bool {
				if !block.IsObject() {
					return true
				}
				var blockType, blockTool, blockCC, blockText ojson.Result
				block.ForEach(func(bk, bv ojson.Result) bool {
					switch bk.Str {
					case "type":
						if !blockType.Exists() {
							blockType = bv
						}
					case "tool":
						if !blockTool.Exists() {
							blockTool = bv
						}
					case "cache_control":
						if !blockCC.Exists() {
							blockCC = bv
						}
					case "text":
						if !blockText.Exists() {
							blockText = bv
						}
					}
					return true
				})
				if !s.messagesHasInlineToolAdd &&
					strings.EqualFold(strings.TrimSpace(blockType.String()), "tool_addition") &&
					blockTool.Exists() && blockTool.Get("definition").Exists() {
					s.messagesHasInlineToolAdd = true
				}
				if blockCC.IsObject() {
					if !s.messagesHas1hTTL && blockCC.Get("ttl").String() == "1h" {
						s.messagesHas1hTTL = true
					}
					if !s.messagesHasValidCache && IsValidClaudeCacheControl(blockCC) {
						s.messagesHasValidCache = true
					}
				}
				if blockText.Exists() && (!s.messagesHasAnyTitle || (isSystemRole && !s.messagesHasSysTitle)) {
					text := blockText.String()
					if isSystemRole && !s.messagesHasSysTitle && matchesClaudeSystemTitleInstruction(text) {
						s.messagesHasSysTitle = true
						s.messagesHasAnyTitle = true
					} else if !s.messagesHasAnyTitle && matchesClaudeTitlePrompt(text) {
						s.messagesHasAnyTitle = true
					}
				}
				return true
			})
		} else if content.Exists() && (!s.messagesHasAnyTitle || (isSystemRole && !s.messagesHasSysTitle)) {
			text := content.String()
			if isSystemRole && !s.messagesHasSysTitle && matchesClaudeSystemTitleInstruction(text) {
				s.messagesHasSysTitle = true
				s.messagesHasAnyTitle = true
			} else if !s.messagesHasAnyTitle && matchesClaudeTitlePrompt(text) {
				s.messagesHasAnyTitle = true
			}
		}
		return true
	})
}

func (s *ClaudeRequestBodySummary) BillingSystemText() string {
	s.ensureSystemScanned()
	return s.firstSystemText
}

func (s *ClaudeRequestBodySummary) ExtractBillingTags() (prevReq, promptID string) {
	return extractClaudeBillingTagsFromText(s.BillingSystemText())
}

func (s *ClaudeRequestBodySummary) IsQuotaProbe() bool {
	if !s.quotaProbeChecked {
		s.quotaProbeChecked = true
		s.quotaProbe = isClaudeProbeRequestFromFields(s.maxTokens, s.tools, s.messages)
	}
	return s.quotaProbe
}

func (s *ClaudeRequestBodySummary) IsTitleHelper() bool {
	if s.titleHelperChecked {
		return s.titleHelper
	}
	s.titleHelperChecked = true
	if len(s.body) == 0 {
		return false
	}
	if s.outputConfig.Exists() {
		props := s.outputConfig.Get("format.schema.properties")
		if props.Exists() {
			if !props.Get("title").Exists() || len(props.Map()) != 1 {
				return false
			}
			s.ensureSystemScanned()
			if s.systemHasAnyTitle {
				s.titleHelper = true
				return true
			}
			if !s.messages.IsArray() {
				return false
			}
			if !s.messagesScanned {
				if !s.messagesMayContainAny(" short title", " coding session", " predominant language", "<session>") {
					return false
				}
				s.ensureMessagesScanned()
			}
			s.titleHelper = s.messagesHasAnyTitle
			return s.titleHelper
		}
	}
	s.ensureSystemScanned()
	if s.systemHasSysTitle {
		s.titleHelper = true
		return true
	}
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		// Without a title output_config schema, messages only match when a message
		// has role == "system"; checking the quoted "system" token skips scanning
		// for title phrases across ordinary user/assistant conversations.
		if !s.messagesMayContainAny(`"system"`) {
			return false
		}
		if !s.messagesMayContainAny(" coding session", " short title", " predominant language") {
			return false
		}
		s.ensureMessagesScanned()
	}
	s.titleHelper = s.messagesHasSysTitle
	return s.titleHelper
}

func (s *ClaudeRequestBodySummary) IsProbeOrHelper() bool {
	return s.IsQuotaProbe() || s.IsTitleHelper()
}

func (s *ClaudeRequestBodySummary) IsSubagentBody() bool {
	if s.subagentBodyChecked {
		return s.subagentBody
	}
	s.subagentBodyChecked = true
	if s.metadata.Exists() {
		userID := s.metadata.Get("user_id")
		if userID.Get("parent_session_id").Exists() {
			s.subagentBody = true
			return true
		}
		if userIDStr := userID.String(); userIDStr != "" && strings.Contains(userIDStr, `"parent_session_id"`) {
			s.subagentBody = true
			return true
		}
	}
	s.ensureSystemScanned()
	s.subagentBody = s.systemIsSubagent
	return s.subagentBody
}

func (s *ClaudeRequestBodySummary) IsSubagent(headers http.Header) bool {
	if HeaderValueCaseInsensitive(headers, "X-Claude-Code-Agent-Id") != "" {
		return true
	}
	if HeaderValueCaseInsensitive(headers, "X-Claude-Code-Parent-Agent-Id") != "" {
		return true
	}
	return s.IsSubagentBody()
}

func (s *ClaudeRequestBodySummary) Has1hTTL() bool {
	if s.has1hTTLChecked {
		return s.has1hTTL
	}
	s.has1hTTLChecked = true
	if len(s.body) == 0 {
		return false
	}
	if s.cacheControl.IsObject() && s.cacheControl.Get("ttl").String() == "1h" {
		s.has1hTTL = s.isValidJSON()
		return s.has1hTTL
	}
	s.ensureToolsScanned()
	if s.toolsHas1hTTL {
		s.has1hTTL = s.isValidJSON()
		return s.has1hTTL
	}
	s.ensureSystemScanned()
	if s.systemHas1hTTL {
		s.has1hTTL = s.isValidJSON()
		return s.has1hTTL
	}
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		if !s.messagesMayContainAny(`"1h"`) {
			return false
		}
		s.ensureMessagesScanned()
	}
	if s.messagesHas1hTTL {
		s.has1hTTL = s.isValidJSON()
	}
	return s.has1hTTL
}

func (s *ClaudeRequestBodySummary) SubagentRequests1h(headers http.Header) bool {
	betas := strings.Join(HeaderValuesCaseInsensitive(headers, "Anthropic-Beta"), ",")
	if strings.Contains(betas, "extended-cache-ttl-2025-04-11") {
		return true
	}
	return s.Has1hTTL()
}

func (s *ClaudeRequestBodySummary) HasAdvisorTool() bool {
	s.ensureToolsScanned()
	return s.toolsHasAdvisor
}

// UsesAdvancedToolUse reports whether the request needs
// advanced-tool-use-2025-11-20 (tool_search_tool_* server tools, defer_loading,
// input_examples, or allowed_callers).
func (s *ClaudeRequestBodySummary) UsesAdvancedToolUse() bool {
	s.ensureToolsScanned()
	return s.toolsUsesAdvanced
}

func (s *ClaudeRequestBodySummary) HasMessagePerTurnTiming() bool {
	if s.hasMsgTimingChecked {
		return s.hasMsgTiming
	}
	s.hasMsgTimingChecked = true
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		raw := s.messagesRawBytes()
		if len(raw) == 0 {
			return false
		}
		if !s.hasMessagesEscape() && (!bytes.Contains(raw, []byte(`"output_config"`)) || !bytes.Contains(raw, []byte(`"timing"`))) {
			return false
		}
		s.ensureMessagesScanned()
	}
	s.hasMsgTiming = s.messagesHasPerTurnTiming
	return s.hasMsgTiming
}

func (s *ClaudeRequestBodySummary) HasInlineToolAddition() bool {
	if s.hasInlineToolsChecked {
		return s.hasInlineTools
	}
	s.hasInlineToolsChecked = true
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		raw := s.messagesRawBytes()
		if len(raw) == 0 {
			return false
		}
		if !s.hasMessagesEscape() && (!bytesContainsASCIIFold(raw, "tool_addition") || !bytes.Contains(raw, []byte(`"definition"`))) {
			return false
		}
		s.ensureMessagesScanned()
	}
	s.hasInlineTools = s.messagesHasInlineToolAdd
	return s.hasInlineTools
}

func (s *ClaudeRequestBodySummary) HasMessageClearAt() bool {
	if s.hasMsgClearAtChecked {
		return s.hasMsgClearAt
	}
	s.hasMsgClearAtChecked = true
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		if !s.messagesMayContainAny(`"clear_at"`) {
			return false
		}
		s.ensureMessagesScanned()
	}
	s.hasMsgClearAt = s.messagesHasClearAt
	return s.hasMsgClearAt
}

func (s *ClaudeRequestBodySummary) HasValidCacheControl() bool {
	if s.hasValidCacheChecked {
		return s.hasValidCache
	}
	s.hasValidCacheChecked = true
	if IsValidClaudeCacheControl(s.cacheControl) {
		s.hasValidCache = true
		return true
	}
	s.ensureSystemScanned()
	if s.systemHasValidCache {
		s.hasValidCache = true
		return true
	}
	s.ensureToolsScanned()
	if s.toolsHasValidCache {
		s.hasValidCache = true
		return true
	}
	if !s.messages.IsArray() {
		return false
	}
	if !s.messagesScanned {
		if !s.messagesMayContainAny(`"cache_control"`) {
			return false
		}
		s.ensureMessagesScanned()
	}
	s.hasValidCache = s.messagesHasValidCache
	return s.hasValidCache
}
