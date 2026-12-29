package signature

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

type ClaudeMessagesSignatureSanitizeOptions struct {
	TargetProvider                SignatureProvider
	TargetModel                   string
	DropEmptyMessages             bool
	DropToolSignatures            bool
	DropEmptyThinkingPlaceholders bool
	// PreserveEmptyThinkingBlocks preserves compatibility-mode thinking blocks
	// together with their original signatures, including opaque signatures.
	PreserveEmptyThinkingBlocks bool
}

// CodexCommentarySignatureMarker is the CLIProxyAPI-internal marker carried in
// the signature field of the Claude thinking block that relays a Codex
// commentary message. It is not a provider signature and must never be
// forwarded to any upstream: consumers either restore the block as assistant
// commentary text (Claude-to-Codex request translation) or rewrite it as a
// plain text block (this sanitizer).
const CodexCommentarySignatureMarker = "cpa:commentary:v1"

// IsCodexCommentarySignatureMarker reports whether rawSignature is exactly the
// internal commentary marker, ignoring surrounding whitespace. The marker is a
// plain, forgeable literal rather than a credential; it only distinguishes
// CPA-relayed commentary from real reasoning history.
func IsCodexCommentarySignatureMarker(rawSignature string) bool {
	return strings.TrimSpace(rawSignature) == CodexCommentarySignatureMarker
}

// RestoreCodexCommentaryMarkers rewrites every assistant thinking block that
// carries the internal commentary marker as a plain assistant text block and
// reports how many blocks were restored. It is deliberately independent of
// provider signature compatibility policy: the marker must never reach any
// upstream, including Claude-compatible endpoints whose model name maps to a
// non-Claude family and therefore skips full signature sanitization. Blocks
// with empty thinking text are dropped because they carry no history. When no
// marker is present the payload is returned unchanged.
func RestoreCodexCommentaryMarkers(payload []byte) ([]byte, int) {
	messages := ojson.GetBytesNoCopy(payload, "messages")
	if !messages.IsArray() {
		return payload, 0
	}
	doc := ojson.NewDoc(payload)
	restored := RestoreCodexCommentaryMarkersDoc(doc)
	if restored == 0 {
		return payload, 0
	}
	return doc.Bytes(), restored
}

// RestoreCodexCommentaryMarkersDoc rewrites every assistant thinking block that
// carries the internal commentary marker on doc in place.
func RestoreCodexCommentaryMarkersDoc(doc *ojson.Doc) int {
	if doc == nil {
		return 0
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return 0
	}
	messageResults := messages.Array()
	restored := 0
	var droppedMessages []int
	for i, message := range messageResults {
		content := message.Get("content")
		if !content.IsArray() {
			continue
		}
		contentResults := content.Array()
		var droppedParts []int
		for j, part := range contentResults {
			if part.Get("type").String() != "thinking" || !IsCodexCommentarySignatureMarker(part.Get("signature").String()) {
				continue
			}
			restored++
			partPath := fmt.Sprintf("messages.%d.content.%d", i, j)
			if text := part.Get("thinking").String(); text != "" {
				_ = doc.Set(partPath+".type", "text")
				_ = doc.Delete(partPath + ".thinking")
				_ = doc.Delete(partPath + ".signature")
				_ = doc.Set(partPath+".text", text)
			} else {
				droppedParts = append(droppedParts, j)
			}
		}
		if len(droppedParts) == 0 {
			continue
		}
		if len(droppedParts) == len(contentResults) {
			droppedMessages = append(droppedMessages, i)
			continue
		}
		for k := len(droppedParts) - 1; k >= 0; k-- {
			_ = doc.Delete(fmt.Sprintf("messages.%d.content.%d", i, droppedParts[k]))
		}
	}
	for k := len(droppedMessages) - 1; k >= 0; k-- {
		_ = doc.Delete(fmt.Sprintf("messages.%d", droppedMessages[k]))
	}
	return restored
}

type SignatureSanitizeReport struct {
	TargetProvider     SignatureProvider
	Preserved          int
	DroppedBlocks      int
	DroppedSignatures  int
	ReplacedSignatures int
	Decisions          []SignatureCompatibilityDecision
}

// SanitizeClaudeMessagesSignaturesForModel removes or preserves Claude
// /v1/messages signed history according to the provider family implied by
// targetModel.
func SanitizeClaudeMessagesSignaturesForModel(payload []byte, targetModel string) ([]byte, SignatureSanitizeReport) {
	return SanitizeClaudeMessagesSignaturesForTarget(payload, ClaudeMessagesSignatureSanitizeOptions{
		TargetProvider:    SignatureProviderFromModelName(targetModel),
		TargetModel:       targetModel,
		DropEmptyMessages: true,
	})
}

// SanitizeClaudeMessagesForClaudeUpstream prepares a Claude /v1/messages body
// for Claude-compatible upstreams. Valid Claude signatures are normalized to
// provider-native E-form, valid Claude CAIS signatures are kept,
// incompatible thinking blocks are dropped, and tool_use blocks keep only their
// tool-call payload.
func SanitizeClaudeMessagesForClaudeUpstream(payload []byte, targetModel string, preserveEmptyThinkingBlocks ...bool) ([]byte, SignatureSanitizeReport) {
	preserveEmpty := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	return SanitizeClaudeMessagesSignaturesForTarget(payload, ClaudeMessagesSignatureSanitizeOptions{
		TargetProvider:                SignatureProviderClaude,
		TargetModel:                   targetModel,
		DropEmptyMessages:             true,
		DropToolSignatures:            true,
		DropEmptyThinkingPlaceholders: !preserveEmpty,
		PreserveEmptyThinkingBlocks:   preserveEmpty,
	})
}

// SanitizeClaudeMessagesSignaturesForTarget applies provider-aware signature
// compatibility rules to Claude /v1/messages history. Compatible thinking
// signatures are preserved. Incompatible thinking blocks are removed so a user
// can continue a conversation after switching between Claude, GPT/Codex,
// and Gemini models.
func SanitizeClaudeMessagesSignaturesForTarget(payload []byte, opts ClaudeMessagesSignatureSanitizeOptions) ([]byte, SignatureSanitizeReport) {
	targetProvider := normalizeSignatureTargetProvider(opts.TargetProvider)
	if targetProvider == SignatureProviderUnknown && opts.TargetModel != "" {
		targetProvider = SignatureProviderFromModelName(opts.TargetModel)
	}
	report := SignatureSanitizeReport{TargetProvider: targetProvider}

	messages, hasDuplicateMessages := ExtractObjectFieldCheckingDuplicate(ojson.GetBytesNoCopy(payload, "@this"), "messages")
	if !messages.IsArray() {
		return payload, report
	}

	messageResults := messages.Array()
	doc := ojson.NewDoc(payload)
	modified := false
	var droppedMessages []int

	for i, message := range messageResults {
		content, hasDuplicateContent := ExtractObjectFieldCheckingDuplicate(message, "content")
		if !content.IsArray() {
			continue
		}
		hasDuplicateAncestors := hasDuplicateMessages || hasDuplicateContent

		contentResults := content.Array()
		var droppedParts []int

		for j, part := range contentResults {
			partType := part.Get("type").String()
			if partType == "tool_use" {
				if opts.DropToolSignatures {
					if StripClaudeToolUseProvenanceFieldsDoc(doc, part, i, j, hasDuplicateAncestors) {
						modified = true
						report.DroppedSignatures++
					}
					continue
				}
				changed, decisions := sanitizeClaudeToolUseSignatureDoc(doc, part, targetProvider, opts.TargetModel, i, j, hasDuplicateAncestors)
				report.Decisions = append(report.Decisions, decisions...)
				if changed {
					modified = true
				}
				for _, decision := range decisions {
					switch decision.Action {
					case SignatureActionPreserve:
						report.Preserved++
					case SignatureActionReplaceWithGeminiBypass:
						report.ReplacedSignatures++
					default:
						report.DroppedSignatures++
					}
				}
				continue
			}

			if partType != "thinking" {
				continue
			}

			rawSignature := part.Get("signature").String()
			if IsCodexCommentarySignatureMarker(rawSignature) {
				// The internal commentary marker is not a provider signature:
				// restore its text as a plain assistant text block so neither
				// the marker nor a fake signature reaches the upstream.
				if text := part.Get("thinking").String(); text != "" {
					partPath := fmt.Sprintf("messages.%d.content.%d", i, j)
					_ = doc.Set(partPath+".type", "text")
					_ = doc.Delete(partPath + ".thinking")
					_ = doc.Delete(partPath + ".signature")
					_ = doc.Set(partPath+".text", text)
					report.DroppedSignatures++
					modified = true
					continue
				}
				report.DroppedBlocks++
				droppedParts = append(droppedParts, j)
				modified = true
				continue
			}
			if opts.PreserveEmptyThinkingBlocks {
				report.Preserved++
				continue
			}
			if targetProvider == SignatureProviderClaude && isEmptyClaudeThinkingPlaceholder(part) && !opts.DropEmptyThinkingPlaceholders {
				continue
			}

			decision := DecideSignatureCompatibilityForModel(targetProvider, opts.TargetModel, rawSignature, SignatureBlockKindClaudeThinking)
			decision.Reason = fmt.Sprintf("messages[%d].content[%d]: %s", i, j, decision.Reason)
			report.Decisions = append(report.Decisions, decision)

			switch decision.Action {
			case SignatureActionPreserve:
				report.Preserved++
				if decision.NormalizedSignature != "" && decision.NormalizedSignature != rawSignature {
					partPath := fmt.Sprintf("messages.%d.content.%d", i, j)
					_ = doc.Set(partPath+".signature", decision.NormalizedSignature)
					modified = true
				}
			case SignatureActionReplaceWithGeminiBypass:
				report.ReplacedSignatures++
				partPath := fmt.Sprintf("messages.%d.content.%d", i, j)
				_ = doc.Set(partPath+".signature", decision.ReplacementSignature)
				modified = true
			case SignatureActionDropSignature:
				report.DroppedSignatures++
				partPath := fmt.Sprintf("messages.%d.content.%d", i, j)
				_ = doc.Delete(partPath + ".signature")
				modified = true
			default:
				report.DroppedBlocks++
				droppedParts = append(droppedParts, j)
				modified = true
			}
		}

		if len(droppedParts) > 0 {
			if len(droppedParts) == len(contentResults) && opts.DropEmptyMessages {
				droppedMessages = append(droppedMessages, i)
				continue
			}
			for k := len(droppedParts) - 1; k >= 0; k-- {
				_ = doc.Delete(fmt.Sprintf("messages.%d.content.%d", i, droppedParts[k]))
			}
		}
	}

	for k := len(droppedMessages) - 1; k >= 0; k-- {
		_ = doc.Delete(fmt.Sprintf("messages.%d", droppedMessages[k]))
	}

	if !modified {
		return payload, report
	}
	return doc.Bytes(), report
}

// ExtractObjectFieldCheckingDuplicate returns the first matching field of a
// JSON object along with whether the same key appears more than once.
func ExtractObjectFieldCheckingDuplicate(obj ojson.Result, keyName string) (ojson.Result, bool) {
	var (
		first        ojson.Result
		found        bool
		hasDuplicate bool
	)
	if !obj.IsObject() {
		return first, false
	}
	obj.ForEach(func(key, value ojson.Result) bool {
		if key.String() == keyName {
			if !found {
				found = true
				first = value
			} else {
				hasDuplicate = true
				return false
			}
		}
		return true
	})
	return first, hasDuplicate
}

type claudeToolUseProvenancePresence struct {
	signature        bool
	thoughtSignature bool
	thoughtSigSnake  bool
	model            bool
	extraContent     bool
}

func inspectClaudeToolUseProvenance(part ojson.Result) claudeToolUseProvenancePresence {
	var presence claudeToolUseProvenancePresence
	part.ForEach(func(key, _ ojson.Result) bool {
		switch key.String() {
		case "signature":
			presence.signature = true
		case "thoughtSignature":
			presence.thoughtSignature = true
		case "thought_signature":
			presence.thoughtSigSnake = true
		case "model":
			presence.model = true
		case "extra_content":
			presence.extraContent = true
		}
		return true
	})
	return presence
}

func inspectClaudeToolUseExtraContent(part ojson.Result) (hasThoughtSig, checkGoogleEmpty, checkExtraEmpty bool) {
	if part.Get("extra_content.google.thought_signature").Exists() {
		return true, true, true
	}
	if isEmptyJSONObject(part.Get("extra_content.google")) {
		return false, true, true
	}
	if isEmptyJSONObject(part.Get("extra_content")) {
		return false, false, true
	}
	return false, false, false
}

func stripClaudeToolUseProvenanceFieldsRootDoc(doc *ojson.Doc, partPath string) bool {
	changed := false
	for _, relPath := range []string{"signature", "thoughtSignature", "thought_signature", "extra_content.google.thought_signature", "model"} {
		sigPath := partPath + "." + relPath
		if !doc.Get(sigPath).Exists() {
			continue
		}
		if doc.Delete(sigPath) == nil {
			changed = true
		}
	}
	if deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content.google") {
		changed = true
	}
	if deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content") {
		changed = true
	}
	return changed
}

// StripClaudeToolUseProvenanceFieldsDoc removes foreign signature and model
// provenance fields from a tool_use block in doc, pruning any extra_content
// wrapper objects that are or become empty. When hasDuplicateAncestors is false,
// it inspects part locally first so clean tool_use blocks avoid root-relative
// doc lookups; when duplicate ancestor keys exist ("messages" or "content"), it
// falls back to root-relative lookups to preserve exact legacy semantics.
func StripClaudeToolUseProvenanceFieldsDoc(doc *ojson.Doc, part ojson.Result, messageIdx, partIdx int, hasDuplicateAncestors bool) bool {
	if doc == nil {
		return false
	}
	if hasDuplicateAncestors {
		return stripClaudeToolUseProvenanceFieldsRootDoc(doc, fmt.Sprintf("messages.%d.content.%d", messageIdx, partIdx))
	}
	presence := inspectClaudeToolUseProvenance(part)
	var (
		deleteExtraSig   bool
		checkGoogleEmpty bool
		checkExtraEmpty  bool
	)
	if presence.extraContent {
		deleteExtraSig, checkGoogleEmpty, checkExtraEmpty = inspectClaudeToolUseExtraContent(part)
	}
	if !presence.signature && !presence.thoughtSignature && !presence.thoughtSigSnake && !deleteExtraSig && !presence.model && !checkGoogleEmpty && !checkExtraEmpty {
		return false
	}

	partPath := fmt.Sprintf("messages.%d.content.%d", messageIdx, partIdx)
	changed := false
	deleteIfExists := func(relPath string) {
		sigPath := partPath + "." + relPath
		if !doc.Get(sigPath).Exists() {
			return
		}
		if doc.Delete(sigPath) == nil {
			changed = true
		}
	}

	if presence.signature {
		deleteIfExists("signature")
	}
	if presence.thoughtSignature {
		deleteIfExists("thoughtSignature")
	}
	if presence.thoughtSigSnake {
		deleteIfExists("thought_signature")
	}
	if deleteExtraSig {
		deleteIfExists("extra_content.google.thought_signature")
	}
	if presence.model {
		deleteIfExists("model")
	}
	if checkGoogleEmpty && deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content.google") {
		changed = true
	}
	if checkExtraEmpty && deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content") {
		changed = true
	}
	return changed
}

func sanitizeClaudeToolUseSignatureDoc(doc *ojson.Doc, part ojson.Result, targetProvider SignatureProvider, targetModel string, messageIdx, partIdx int, hasDuplicateAncestors bool) (bool, []SignatureCompatibilityDecision) {
	presence := inspectClaudeToolUseProvenance(part)
	var (
		hasExtraSig      bool
		checkGoogleEmpty bool
		checkExtraEmpty  bool
	)
	if presence.extraContent {
		hasExtraSig, checkGoogleEmpty, checkExtraEmpty = inspectClaudeToolUseExtraContent(part)
	}
	if hasDuplicateAncestors {
		checkGoogleEmpty = true
		checkExtraEmpty = true
	}
	if !presence.signature && !presence.thoughtSignature && !presence.thoughtSigSnake && !hasExtraSig && !checkGoogleEmpty && !checkExtraEmpty {
		return false, nil
	}

	partPath := fmt.Sprintf("messages.%d.content.%d", messageIdx, partIdx)
	changed := false
	var decisions []SignatureCompatibilityDecision

	checkPath := func(relPath string, present bool) {
		if !present {
			return
		}
		sigResult := part.Get(relPath)
		if !sigResult.Exists() {
			return
		}
		sigPath := partPath + "." + relPath

		blockKind := SignatureBlockKindGeminiFunctionCall
		if targetProvider == SignatureProviderClaude {
			blockKind = SignatureBlockKindClaudeThinking
		} else if targetProvider == SignatureProviderGPT {
			blockKind = SignatureBlockKindGPTReasoning
		}
		decision := DecideSignatureCompatibilityForModel(targetProvider, targetModel, sigResult.String(), blockKind)
		decision.Reason = fmt.Sprintf("messages[%d].content[%d].%s: %s", messageIdx, partIdx, relPath, decision.Reason)
		decisions = append(decisions, decision)

		switch decision.Action {
		case SignatureActionPreserve:
			if decision.NormalizedSignature != "" && decision.NormalizedSignature != sigResult.String() {
				if doc.Set(sigPath, decision.NormalizedSignature) == nil {
					changed = true
				}
			}
		case SignatureActionReplaceWithGeminiBypass:
			if doc.Set(sigPath, decision.ReplacementSignature) == nil {
				changed = true
			}
		default:
			if doc.Delete(sigPath) == nil {
				changed = true
			}
		}
	}

	checkPath("signature", presence.signature)
	checkPath("thoughtSignature", presence.thoughtSignature)
	checkPath("thought_signature", presence.thoughtSigSnake)
	checkPath("extra_content.google.thought_signature", hasExtraSig)

	if checkGoogleEmpty && deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content.google") {
		changed = true
	}
	if checkExtraEmpty && deleteEmptyJSONObjectPathDoc(doc, partPath+".extra_content") {
		changed = true
	}

	return changed, decisions
}

func isEmptyJSONObject(result ojson.Result) bool {
	if !result.Exists() || !result.IsObject() {
		return false
	}
	empty := true
	result.ForEach(func(_, _ ojson.Result) bool {
		empty = false
		return false
	})
	return empty
}

func deleteEmptyJSONObjectPathDoc(doc *ojson.Doc, path string) bool {
	if !isEmptyJSONObject(doc.Get(path)) {
		return false
	}
	return doc.Delete(path) == nil
}
