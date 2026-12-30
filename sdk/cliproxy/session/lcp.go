package session

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	canonicalTurnVersion      = "cpa-session-turn-v1"
	largePartThreshold        = 16 * 1024
	sparseFingerprintBytes    = 12 * 1024
	defaultMatcherMaxTurns    = 1024
	defaultMatcherMaxGroups   = 4096
	defaultMatcherMaxPrefixes = 262144
	maxCanonicalTurns         = 4096
	maxCanonicalPartsPerTurn  = 256
	minCompactionOverlapTurns = 2
	maxCompactionProbeWindow  = 32
	maxTailsPerKey            = 16
)

var (
	iso8601Pattern = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	uuidPattern    = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-5][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}\b`)
	thinkPattern   = regexp.MustCompile(`(?is)\s*<(?:think|thinking)>.*?</(?:think|thinking)>\s*`)
)

// CanonicalPart is a normalized logical part of a conversation turn.
// Large values are represented by a bounded sparse sample and retain their original size.
type CanonicalPart struct {
	Kind         string `json:"kind"`
	MIME         string `json:"mime,omitempty"`
	Value        string `json:"value"`
	Digest       string `json:"digest,omitempty"`
	OriginalSize int    `json:"original_size,omitempty"`
	Sampled      bool   `json:"sampled,omitempty"`
}

// CanonicalTurn is a protocol-independent conversation turn.
type CanonicalTurn struct {
	Role  string          `json:"role"`
	Parts []CanonicalPart `json:"parts"`
}

// FastTurnFingerprint returns a deterministic, bounded fingerprint for one turn.
// Values larger than 16 KiB are represented by a 12 KiB head/middle/tail sample and full digest.
func FastTurnFingerprint(turn CanonicalTurn) string {
	turn = normalizeCanonicalTurn(turn)
	hash := sha256.New()
	writeFingerprintField(hash, canonicalTurnVersion)
	writeFingerprintField(hash, turn.Role)
	for _, part := range turn.Parts {
		writeFingerprintField(hash, part.Kind)
		writeFingerprintField(hash, part.MIME)
		writeFingerprintField(hash, strconv.Itoa(part.OriginalSize))
		if turn.Role != "system" || !part.Sampled {
			writeFingerprintField(hash, part.Digest)
		}
		value := part.Value
		if !part.Sampled && (part.OriginalSize > largePartThreshold || len(value) > largePartThreshold) {
			value = sparseSample(value, sparseFingerprintBytes)
		}
		writeFingerprintField(hash, value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func writeFingerprintField(hash interface{ Write([]byte) (int, error) }, value string) {
	_, _ = hash.Write([]byte(strconv.Itoa(len(value))))
	_, _ = hash.Write([]byte(":"))
	_, _ = hash.Write([]byte(value))
	_, _ = hash.Write([]byte("\x00"))
}

// ExtractCanonicalTurns extracts all logical turns from the five supported inbound protocols.
// Invalid or empty payloads return an empty slice.
func ExtractCanonicalTurns(format sdktranslator.Format, payload []byte) []CanonicalTurn {
	if len(payload) == 0 {
		return nil
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.Exists() {
		return nil
	}
	if format == "" {
		format = inferCanonicalFormat(root)
	}

	turns := make([]CanonicalTurn, 0)
	switch {
	case formatEqual(format, sdktranslator.FormatClaude):
		appendMessagesTurns(&turns, root, true)
	case formatEqual(format, sdktranslator.FormatGemini), formatEqual(format, sdktranslator.FormatAntigravity):
		appendGeminiTurns(&turns, root)
	case formatEqual(format, sdktranslator.FormatInteractions):
		appendInteractionTurns(&turns, root)
	case formatEqual(format, sdktranslator.FormatOpenAIResponse), formatEqual(format, sdktranslator.FormatCodex):
		appendResponsesTurns(&turns, root)
	default:
		appendMessagesTurns(&turns, root, false)
	}
	return normalizeCanonicalTurns(turns)
}

func isPresentJSON(value ojson.Result) bool {
	return value.Exists() && value.Type != ojson.Null
}

func inferCanonicalFormat(root ojson.Result) sdktranslator.Format {
	if req := root.Get("request"); req.IsObject() && !isPresentJSON(root.Get("contents")) {
		root = req
	}
	if root.Get("contents").IsArray() || isPresentJSON(root.Get("systemInstruction")) || isPresentJSON(root.Get("system_instruction")) {
		return sdktranslator.FormatGemini
	}
	if isPresentJSON(root.Get("instructions")) {
		return sdktranslator.FormatOpenAIResponse
	}
	if input := root.Get("input"); isPresentJSON(input) {
		if input.Type == ojson.String {
			return sdktranslator.FormatInteractions
		}
		for _, item := range input.Array() {
			typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
			if strings.Contains(typ, "user_input") || strings.Contains(typ, "instruction") {
				return sdktranslator.FormatInteractions
			}
		}
		return sdktranslator.FormatOpenAIResponse
	}
	if isPresentJSON(root.Get("system")) {
		return sdktranslator.FormatClaude
	}
	return sdktranslator.FormatOpenAI
}

func appendMessagesTurns(turns *[]CanonicalTurn, root ojson.Result, includeTopLevelSystem bool) {
	if includeTopLevelSystem {
		if system := root.Get("system"); isPresentJSON(system) {
			appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
		}
	}
	root.Get("messages").ForEach(func(_, message ojson.Result) bool {
		if !hasCanonicalTurnCapacity(turns) {
			return false
		}
		role := canonicalRole(message.Get("role").String())
		if role == "" {
			role = "unknown"
		}
		maskSystem := role == "system"
		content := message.Get("content")
		parts := canonicalPartsFromJSON(content, maskSystem)
		for _, key := range []string{"tool_calls", "tool_call", "function_call", "tool_use"} {
			if value := message.Get(key); isPresentJSON(value) {
				parts = append(parts, canonicalPartsFromJSON(value, maskSystem)...)
			}
		}
		if len(parts) == 0 && !content.Exists() {
			parts = canonicalPartsFromJSON(message, maskSystem)
		}
		appendTurn(turns, role, parts)
		return true
	})
}

func appendResponsesTurns(turns *[]CanonicalTurn, root ojson.Result) {
	if instructions := root.Get("instructions"); isPresentJSON(instructions) {
		appendTurn(turns, "system", canonicalPartsFromJSON(instructions, true))
	}
	if !hasCanonicalTurnCapacity(turns) {
		return
	}
	input := root.Get("input")
	if !isPresentJSON(input) {
		return
	}
	if input.Type == ojson.String {
		appendTurn(turns, "user", canonicalPartsFromJSON(input, false))
		return
	}
	input.ForEach(func(_, item ojson.Result) bool {
		if !hasCanonicalTurnCapacity(turns) {
			return false
		}
		typ := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
		if typ == "reasoning" || typ == "response.output_text" {
			return true
		}
		role := canonicalRole(item.Get("role").String())
		switch {
		case role != "":
		case strings.Contains(typ, "function_call_output") || strings.Contains(typ, "tool_result"):
			role = "tool"
		case strings.Contains(typ, "function_call") || strings.Contains(typ, "tool_call"):
			role = "assistant"
		case strings.Contains(typ, "compaction"):
			role = "system"
		default:
			role = "unknown"
		}
		maskSystem := role == "system"
		content := item.Get("content")
		parts := canonicalPartsFromJSON(content, maskSystem)
		if len(parts) == 0 && !content.Exists() {
			parts = canonicalPartsFromJSON(item, maskSystem)
		}
		appendTurn(turns, role, parts)
		return true
	})
}

func appendGeminiTurns(turns *[]CanonicalTurn, root ojson.Result) {
	if req := root.Get("request"); req.IsObject() && !isPresentJSON(root.Get("contents")) {
		root = req
	}
	cached := root.Get("cachedContent")
	if !isPresentJSON(cached) {
		cached = root.Get("cached_content")
	}
	if isPresentJSON(cached) {
		appendTurn(turns, "system", []CanonicalPart{canonicalResourcePart(cached)})
	}
	if system := root.Get("systemInstruction"); isPresentJSON(system) {
		appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
	} else if system := root.Get("system_instruction"); isPresentJSON(system) {
		appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
	}
	contents := root.Get("contents")
	if !contents.IsArray() {
		return
	}
	contents.ForEach(func(_, content ojson.Result) bool {
		if !hasCanonicalTurnCapacity(turns) {
			return false
		}
		role := canonicalRole(content.Get("role").String())
		if role == "" {
			role = "user"
		}
		maskSystem := role == "system"
		contentParts := content.Get("parts")
		parts := canonicalPartsFromJSON(contentParts, maskSystem)
		if len(parts) == 0 && !contentParts.Exists() {
			parts = canonicalPartsFromJSON(content, maskSystem)
		}
		appendTurn(turns, role, parts)
		return true
	})
}

func appendInteractionTurns(turns *[]CanonicalTurn, root ojson.Result) {
	if system := root.Get("system_instruction"); isPresentJSON(system) {
		appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
	} else if system := root.Get("systemInstruction"); isPresentJSON(system) {
		appendTurn(turns, "system", canonicalPartsFromJSON(system, true))
	}
	appendInteractionValue(turns, root.Get("input"), "")
}

func appendInteractionValue(turns *[]CanonicalTurn, value ojson.Result, inheritedRole string) bool {
	if !isPresentJSON(value) {
		return true
	}
	if !hasCanonicalTurnCapacity(turns) {
		return false
	}
	if value.Type == ojson.JSON && value.IsArray() {
		value.ForEach(func(_, child ojson.Result) bool {
			return appendInteractionValue(turns, child, inheritedRole)
		})
		return hasCanonicalTurnCapacity(turns)
	}
	if value.Type != ojson.JSON {
		role := defaultInteractionRole(inheritedRole)
		appendTurn(turns, role, canonicalPartsFromJSON(value, role == "system"))
		return hasCanonicalTurnCapacity(turns)
	}
	if steps := value.Get("steps"); steps.IsArray() {
		role := canonicalRole(value.Get("role").String())
		if role == "" {
			role = inheritedRole
		}
		steps.ForEach(func(_, child ojson.Result) bool {
			return appendInteractionValue(turns, child, role)
		})
		return hasCanonicalTurnCapacity(turns)
	}
	typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
	role := canonicalRole(value.Get("role").String())
	if role == "" {
		switch {
		case strings.Contains(typ, "system") || strings.Contains(typ, "developer"):
			role = "system"
		case strings.Contains(typ, "user"):
			role = "user"
		case strings.Contains(typ, "model") || strings.Contains(typ, "assistant"):
			role = "assistant"
		case strings.Contains(typ, "tool") || strings.Contains(typ, "function"):
			role = "tool"
		default:
			role = defaultInteractionRole(inheritedRole)
		}
	}
	maskSystem := role == "system"
	content := value.Get("content")
	parts := canonicalPartsFromJSON(content, maskSystem)
	if len(parts) == 0 && !content.Exists() {
		parts = canonicalPartsFromJSON(value, maskSystem)
	}
	appendTurn(turns, role, parts)
	return hasCanonicalTurnCapacity(turns)
}

func defaultInteractionRole(inheritedRole string) string {
	if role := canonicalRole(inheritedRole); role != "" {
		return role
	}
	return "user"
}

func appendTurn(turns *[]CanonicalTurn, role string, parts []CanonicalPart) {
	if !hasCanonicalTurnCapacity(turns) || len(parts) == 0 {
		return
	}
	*turns = append(*turns, CanonicalTurn{Role: strings.Clone(role), Parts: limitCanonicalParts(nil, parts)})
}

func hasCanonicalTurnCapacity(turns *[]CanonicalTurn) bool {
	return turns != nil && len(*turns) < maxCanonicalTurns
}

func canonicalPartsFromJSON(value ojson.Result, maskSystemDynamics bool) []CanonicalPart {
	if !isPresentJSON(value) {
		return nil
	}
	switch value.Type {
	case ojson.String:
		return []CanonicalPart{canonicalTextPart(value, maskSystemDynamics)}
	case ojson.Number, ojson.True, ojson.False:
		return []CanonicalPart{{Kind: "value", Value: strings.Clone(value.Raw), OriginalSize: len(value.Raw)}}
	case ojson.JSON:
		if isReasoningJSONPart(value) {
			return nil
		}
		if value.IsArray() {
			parts := make([]CanonicalPart, 0, maxCanonicalPartsPerTurn+1)
			var droppedCount int
			value.ForEach(func(_, child ojson.Result) bool {
				if !isPresentJSON(child) {
					return true
				}
				if len(parts) >= maxCanonicalPartsPerTurn {
					droppedCount++
					return true
				}
				childParts := canonicalPartsFromJSON(child, maskSystemDynamics)
				parts = limitCanonicalParts(parts, childParts)
				return true
			})
			if droppedCount > 0 {
				parts = limitCanonicalPartsCount(parts, droppedCount)
			}
			return parts
		}
		if kind := geminiToolPartKind(value); kind != "" {
			parts := make([]CanonicalPart, 0, 2)
			if text := value.Get("text"); text.Type == ojson.String {
				if textPart := canonicalTextPart(text, maskSystemDynamics); textPart.Value != "" {
					parts = append(parts, textPart)
				}
			}
			parts = append(parts, canonicalToolJSONPart(kind, value, true))
			return parts
		}
		typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
		if text := value.Get("text"); text.Type == ojson.String {
			textPart := canonicalTextPart(text, maskSystemDynamics)
			if textPart.Value != "" ||
				(!isPresentJSON(value.Get("content")) && !isPresentJSON(value.Get("parts")) && !isToolPartType(typ) && !hasMediaField(value)) {
				return []CanonicalPart{textPart}
			}
		}
		content := value.Get("content")
		if isPresentJSON(content) {
			return canonicalPartsFromJSON(content, maskSystemDynamics)
		}
		parts := value.Get("parts")
		if isPresentJSON(parts) {
			return canonicalPartsFromJSON(parts, maskSystemDynamics)
		}
		if typ == "input_text" || typ == "output_text" || typ == "text" {
			if text := value.Get("text"); isPresentJSON(text) {
				return []CanonicalPart{canonicalTextPart(text, maskSystemDynamics)}
			}
		}
		if isToolPartType(typ) {
			return []CanonicalPart{canonicalToolJSONPart("tool:"+typ, value, false)}
		}
		if hasMediaField(value) {
			return []CanonicalPart{canonicalToolJSONPart("media", value, false)}
		}
		if content.Exists() || parts.Exists() {
			return nil
		}
		return []CanonicalPart{canonicalToolJSONPart("json", value, false)}
	default:
		return []CanonicalPart{canonicalJSONPart("value", value)}
	}
}

func hasMediaField(value ojson.Result) bool {
	return isPresentJSON(value.Get("image_url")) ||
		isPresentJSON(value.Get("inlineData")) ||
		isPresentJSON(value.Get("inline_data")) ||
		isPresentJSON(value.Get("fileData")) ||
		isPresentJSON(value.Get("file_data")) ||
		isPresentJSON(value.Get("source"))
}

func canonicalTextPart(value ojson.Result, maskSystemDynamics bool) CanonicalPart {
	text := normalizeText(value.String(), maskSystemDynamics)
	if len(text) > largePartThreshold {
		return CanonicalPart{
			Kind:         "text",
			Value:        strings.Clone(sparseSample(text, sparseFingerprintBytes)),
			Digest:       computeHexSHA256(text),
			OriginalSize: len(text),
			Sampled:      true,
		}
	}
	return CanonicalPart{Kind: "text", Value: strings.Clone(text), OriginalSize: len(text)}
}

func canonicalResourcePart(value ojson.Result) CanonicalPart {
	part := canonicalTextPart(value, false)
	part.Kind = "resource"
	return part
}

func canonicalJSONPart(kind string, value ojson.Result) CanonicalPart {
	return canonicalJSONPartRaw(kind, value.Raw)
}

func canonicalToolJSONPart(kind string, value ojson.Result, stripText bool) CanonicalPart {
	return canonicalJSONPartRaw(kind, stripVolatileToolFields(value, stripText))
}

func stripVolatileToolFields(value ojson.Result, stripText bool) string {
	if !value.IsObject() {
		return value.Raw
	}
	var pairs []string
	value.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "text":
			if stripText {
				return true
			}
		case "extra_content", "extraContent":
			if val.IsObject() {
				rebuiltExtra, keepExtra := stripVolatileExtraContentObject(val)
				if !keepExtra {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltExtra)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	return "{" + strings.Join(pairs, ",") + "}"
}

func stripVolatileExtraContentObject(extra ojson.Result) (string, bool) {
	var pairs []string
	extra.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		case "google":
			if val.IsObject() {
				rebuiltGoogle, keepGoogle := stripVolatileGoogleObject(val)
				if !keepGoogle {
					return true
				}
				pairs = append(pairs, key.Raw+":"+rebuiltGoogle)
				return true
			}
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func stripVolatileGoogleObject(google ojson.Result) (string, bool) {
	var pairs []string
	google.ForEach(func(key, val ojson.Result) bool {
		if key.Raw == "" || val.Raw == "" {
			return true
		}
		switch key.String() {
		case "thoughtSignature", "thought_signature":
			return true
		}
		pairs = append(pairs, key.Raw+":"+val.Raw)
		return true
	})
	if len(pairs) == 0 {
		return "", false
	}
	return "{" + strings.Join(pairs, ",") + "}", true
}

func canonicalJSONPartRaw(kind, raw string) CanonicalPart {
	clonedKind := strings.Clone(kind)
	if len(raw) > largePartThreshold {
		return CanonicalPart{
			Kind:         clonedKind,
			Value:        strings.Clone(sparseSample(raw, sparseFingerprintBytes)),
			Digest:       computeHexSHA256(raw),
			OriginalSize: len(raw),
			Sampled:      true,
		}
	}
	var decoded any
	if errUnmarshal := json.Unmarshal([]byte(raw), &decoded); errUnmarshal == nil {
		if encoded, errMarshal := json.Marshal(decoded); errMarshal == nil {
			raw = string(encoded)
			return CanonicalPart{Kind: clonedKind, Value: raw, OriginalSize: len(raw)}
		}
	}
	return CanonicalPart{Kind: clonedKind, Value: strings.Clone(raw), OriginalSize: len(raw)}
}

func computeHexSHA256(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// limitCanonicalParts keeps a single turn bounded so a pathological payload with an
// unbounded number of parts cannot blow up the fingerprint input. Dropped parts are
// folded into one deterministic marker part that records their count, so the same
// input still produces the same fingerprint.
func limitCanonicalParts(parts, added []CanonicalPart) []CanonicalPart {
	if len(added) == 0 {
		return parts
	}
	var existingDropped int
	hasAddedMarker := false
	if len(added) > 0 && added[len(added)-1].Kind == "value" && strings.HasPrefix(added[len(added)-1].Value, "<truncated:") {
		hasAddedMarker = true
		existingDropped = added[len(added)-1].OriginalSize
		added = added[:len(added)-1]
	}

	space := maxCanonicalPartsPerTurn - len(parts)
	if space <= 0 {
		return limitCanonicalPartsCount(parts, len(added)+existingDropped)
	}

	if len(added) > space {
		dropped := (len(added) - space) + existingDropped
		parts = append(parts, added[:space]...)
		return limitCanonicalPartsCount(parts, dropped)
	}

	parts = append(parts, added...)
	if hasAddedMarker || existingDropped > 0 {
		return limitCanonicalPartsCount(parts, existingDropped)
	}
	return parts
}

func limitCanonicalPartsCount(parts []CanonicalPart, dropped int) []CanonicalPart {
	if dropped <= 0 {
		return parts
	}
	if len(parts) > 0 && parts[len(parts)-1].Kind == "value" && strings.HasPrefix(parts[len(parts)-1].Value, "<truncated:") {
		marker := &parts[len(parts)-1]
		marker.OriginalSize += dropped
		marker.Value = "<truncated:" + strconv.Itoa(marker.OriginalSize) + " parts>"
		return parts
	}
	parts = append(parts, CanonicalPart{
		Kind:         "value",
		Value:        "<truncated:" + strconv.Itoa(dropped) + " parts>",
		OriginalSize: dropped,
	})
	return parts
}

func isReasoningJSONPart(value ojson.Result) bool {
	if value.Type != ojson.JSON || value.IsArray() {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(value.Get("type").String()))
	if typ == "thinking" || typ == "reasoning" || typ == "thought" || strings.Contains(typ, "reasoning") {
		return true
	}
	return value.Get("thought").Type == ojson.True && value.Get("thought").Bool()
}

func isToolPartType(value string) bool {
	return strings.Contains(value, "tool") || strings.Contains(value, "function_call") || value == "function"
}

func geminiToolPartKind(value ojson.Result) string {
	for _, field := range []string{"functionCall", "function_call"} {
		if isPresentJSON(value.Get(field)) {
			return "tool:function_call"
		}
	}
	for _, field := range []string{"functionResponse", "function_response"} {
		if isPresentJSON(value.Get(field)) {
			return "tool:function_response"
		}
	}
	return ""
}

func canonicalRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return "system"
	case "assistant", "model", "ai":
		return "assistant"
	case "tool", "function":
		return "tool"
	case "user":
		return "user"
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

func normalizeCanonicalTurns(turns []CanonicalTurn) []CanonicalTurn {
	if len(turns) == 0 {
		return nil
	}
	capacity := len(turns)
	if capacity > maxCanonicalTurns {
		capacity = maxCanonicalTurns
	}
	normalized := make([]CanonicalTurn, 0, capacity)
	for _, turn := range turns {
		turn = normalizeCanonicalTurn(turn)
		if turn.Role == "" || len(turn.Parts) == 0 {
			continue
		}
		normalized = append(normalized, turn)
		if len(normalized) >= maxCanonicalTurns {
			break
		}
	}
	return normalized
}

func normalizeCanonicalTurn(turn CanonicalTurn) CanonicalTurn {
	turn.Role = canonicalRole(turn.Role)
	parts := make([]CanonicalPart, 0, len(turn.Parts))
	for _, part := range turn.Parts {
		if part.Value == "" {
			continue
		}
		part.Kind = strings.ToLower(strings.TrimSpace(part.Kind))
		part.MIME = strings.ToLower(strings.TrimSpace(part.MIME))
		if part.OriginalSize <= 0 {
			part.OriginalSize = len(part.Value)
		}
		if part.Kind == "text" {
			if turn.Role == "system" {
				part.Value = normalizeText(part.Value, true)
			} else if !part.Sampled {
				part.Value = normalizeText(part.Value, false)
			}
			if !part.Sampled {
				part.OriginalSize = len(part.Value)
			}
		}
		if part.Value != "" {
			parts = append(parts, part)
		}
	}
	parts = limitCanonicalParts(nil, parts)
	toolIndexes := make([]int, 0)
	toolParts := make([]CanonicalPart, 0)
	for index, part := range parts {
		if strings.HasPrefix(part.Kind, "tool:") || strings.Contains(part.Kind, "function_call") {
			toolIndexes = append(toolIndexes, index)
			toolParts = append(toolParts, part)
		}
	}
	if len(toolParts) > 1 {
		sort.SliceStable(toolParts, func(i, j int) bool {
			if toolParts[i].Value != toolParts[j].Value {
				return toolParts[i].Value < toolParts[j].Value
			}
			return toolParts[i].Digest < toolParts[j].Digest
		})
		for index, partIndex := range toolIndexes {
			parts[partIndex] = toolParts[index]
		}
	}
	turn.Parts = parts
	return turn
}

func normalizeText(value string, maskSystemDynamics bool) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = thinkPattern.ReplaceAllString(value, " ")
	if maskSystemDynamics {
		value = iso8601Pattern.ReplaceAllString(value, "<timestamp>")
		value = uuidPattern.ReplaceAllString(value, "<uuid>")
	}
	return strings.TrimSpace(value)
}

func sparseSample(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	head := limit / 3
	middle := limit / 3
	tail := limit - head - middle
	middleStart := (len(value) - middle) / 2
	return value[:head] + value[middleStart:middleStart+middle] + value[len(value)-tail:]
}

func formatEqual(left, right sdktranslator.Format) bool {
	return strings.EqualFold(strings.TrimSpace(left.String()), strings.TrimSpace(right.String()))
}

// MerklePrefixMatch describes the best known affinity match for a request.
type MerklePrefixMatch struct {
	AuthID          string
	PreviousAuthID  string
	SessionID       string
	BoundSessionID  string
	ParentSessionID string
	PrefixLength    int
	IsFork          bool
	IsCompaction    bool
	CrossAccount    bool
	NodeKind        string
	AccessNumber    uint64
}

// MerklePrefixMatcherConfig controls the bounded in-memory LCP index.
type MerklePrefixMatcherConfig struct {
	TTL       time.Duration
	MaxTurns  int
	MaxGroups int
	// MaxPrefixes bounds group-to-prefix index entries, not just groups.
	MaxPrefixes int
	// NowFunc provides a mockable clock for deterministic TTL/expiration tests.
	NowFunc func() time.Time
}

// MerklePrefixMatcher stores rolling Merkle prefixes and their selected auth bindings.
// It ignores prefixes that contain only system instructions, because a shared system
// prompt is not enough evidence that two requests belong to the same conversation.
// It is safe for concurrent use and has no background goroutine.
type MerklePrefixMatcher struct {
	mu                  sync.RWMutex
	ttl                 time.Duration
	maxTurns            int
	maxGroups           int
	maxPrefixes         int
	nowFunc             func() time.Time
	groups              map[string]*lcpNamespace
	sessionGroups       map[string]map[*lcpGroup]struct{}
	lru                 *list.List
	lruElements         map[*lcpGroup]*list.Element
	groupCount          int
	prefixCount         int
	accessCounter       uint64
	operations          uint64
	releasedSessions    *lcpReleaseTracker
	releasedAuths       *lcpReleaseTracker
	releasedAuthFilters *lcpFilteredReleaseTracker
	releasedHistory     *lcpHistoryTracker
	failedOwners        *lcpHistoryTracker
}

type lcpReleaseEntry struct {
	key string
	gen uint64
}

type lcpFilteredReleaseEntry struct {
	authID       string
	gen          uint64
	shouldRemove func(namespace string) bool
}

type lcpFilteredReleaseTracker struct {
	maxEntries    int
	order         *list.List
	byAuth        map[string][]*list.Element
	evictedMaxGen uint64
}

func newLCPFilteredReleaseTracker(maxEntries int) *lcpFilteredReleaseTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMatcherMaxGroups
	}
	return &lcpFilteredReleaseTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		byAuth:     make(map[string][]*list.Element),
	}
}

func (t *lcpFilteredReleaseTracker) record(authID string, gen uint64, shouldRemove func(namespace string) bool) {
	if t == nil || authID == "" || gen == 0 || shouldRemove == nil {
		return
	}
	elem := t.order.PushBack(lcpFilteredReleaseEntry{
		authID:       authID,
		gen:          gen,
		shouldRemove: shouldRemove,
	})
	t.byAuth[authID] = append(t.byAuth[authID], elem)
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(lcpFilteredReleaseEntry); ok {
			t.removeElementForAuth(entry.authID, oldest)
			if entry.gen > t.evictedMaxGen {
				t.evictedMaxGen = entry.gen
			}
		}
	}
}

func (t *lcpFilteredReleaseTracker) removeElementForAuth(authID string, target *list.Element) {
	elems := t.byAuth[authID]
	for i, elem := range elems {
		if elem == target {
			elems[i] = nil
			elems = append(elems[:i], elems[i+1:]...)
			if len(elems) == 0 {
				delete(t.byAuth, authID)
			} else {
				t.byAuth[authID] = elems
			}
			return
		}
	}
}

func (t *lcpFilteredReleaseTracker) deleteAuth(authID string) {
	if t == nil || authID == "" {
		return
	}
	for _, elem := range t.byAuth[authID] {
		t.order.Remove(elem)
	}
	delete(t.byAuth, authID)
}

func (t *lcpFilteredReleaseTracker) isReleased(authID, namespace string, minGeneration uint64) bool {
	if t == nil || authID == "" || namespace == "" {
		return false
	}
	if t.evictedMaxGen > minGeneration {
		return true
	}
	elems := t.byAuth[authID]
	for i := len(elems) - 1; i >= 0; i-- {
		entry, ok := elems[i].Value.(lcpFilteredReleaseEntry)
		if !ok {
			continue
		}
		if entry.gen <= minGeneration {
			break
		}
		if entry.shouldRemove != nil && entry.shouldRemove(namespace) {
			return true
		}
	}
	return false
}

type lcpReleaseTracker struct {
	maxEntries    int
	order         *list.List
	entries       map[string]*list.Element
	evictedMaxGen uint64
}

func newLCPReleaseTracker(maxEntries int) *lcpReleaseTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMatcherMaxGroups
	}
	return &lcpReleaseTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func (t *lcpReleaseTracker) record(key string, gen uint64) {
	if t == nil || key == "" || gen == 0 {
		return
	}
	if elem, ok := t.entries[key]; ok {
		elem.Value = lcpReleaseEntry{key: key, gen: gen}
		t.order.MoveToBack(elem)
		return
	}
	elem := t.order.PushBack(lcpReleaseEntry{key: key, gen: gen})
	t.entries[key] = elem
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(lcpReleaseEntry); ok {
			delete(t.entries, entry.key)
			if entry.gen > t.evictedMaxGen {
				t.evictedMaxGen = entry.gen
			}
		}
	}
}

func (t *lcpReleaseTracker) generation(key string) uint64 {
	if t == nil || key == "" {
		return 0
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(lcpReleaseEntry); okEntry {
			if entry.gen > t.evictedMaxGen {
				return entry.gen
			}
		}
	}
	return t.evictedMaxGen
}

type lcpHistoryEntry struct {
	key          string
	authID       string
	sessionIDs   []string
	crossAccount bool
	expiresAt    time.Time
}

type lcpHistoryTracker struct {
	maxEntries int
	order      *list.List
	entries    map[string]*list.Element
	bySession  map[string]map[string]struct{}
}

func newLCPHistoryTracker(maxEntries int) *lcpHistoryTracker {
	if maxEntries <= 0 {
		maxEntries = defaultMatcherMaxGroups
	}
	return &lcpHistoryTracker{
		maxEntries: maxEntries,
		order:      list.New(),
		entries:    make(map[string]*list.Element),
	}
}

func dedupeLCPSessionIDs(sessionIDs []string) []string {
	if len(sessionIDs) == 0 {
		return nil
	}
	var out []string
	var seen map[string]struct{}
	for _, raw := range sessionIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			continue
		}
		if len(out) == 0 {
			out = []string{sid}
			continue
		}
		if len(out) == 1 && out[0] == sid {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(sessionIDs))
			seen[out[0]] = struct{}{}
		}
		if _, dup := seen[sid]; dup {
			continue
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	return out
}

func (t *lcpHistoryTracker) indexSessionIDs(key string, sessionIDs []string) {
	if t == nil || key == "" || len(sessionIDs) == 0 {
		return
	}
	if t.bySession == nil {
		t.bySession = make(map[string]map[string]struct{})
	}
	for _, sid := range sessionIDs {
		if sid == "" {
			continue
		}
		keys := t.bySession[sid]
		if keys == nil {
			keys = make(map[string]struct{})
			t.bySession[sid] = keys
		}
		keys[key] = struct{}{}
	}
}

func (t *lcpHistoryTracker) unindexSessionIDs(key string, sessionIDs []string) {
	if t == nil || key == "" || len(sessionIDs) == 0 || len(t.bySession) == 0 {
		return
	}
	for _, sid := range sessionIDs {
		keys := t.bySession[sid]
		if keys == nil {
			continue
		}
		delete(keys, key)
		if len(keys) == 0 {
			delete(t.bySession, sid)
		}
	}
}

func (t *lcpHistoryTracker) record(key, authID string, crossAccount bool) {
	t.recordWithExpiry(key, authID, crossAccount, time.Time{})
}

func (t *lcpHistoryTracker) recordWithExpiry(key, authID string, crossAccount bool, expiresAt time.Time, sessionIDs ...string) {
	if t == nil || key == "" || authID == "" {
		return
	}
	indexed := dedupeLCPSessionIDs(sessionIDs)
	if elem, ok := t.entries[key]; ok {
		if prev, okPrev := elem.Value.(lcpHistoryEntry); okPrev {
			if prev.crossAccount || (prev.authID != "" && prev.authID != authID) {
				crossAccount = true
			}
			t.unindexSessionIDs(key, prev.sessionIDs)
		}
		elem.Value = lcpHistoryEntry{key: key, authID: authID, sessionIDs: indexed, crossAccount: crossAccount, expiresAt: expiresAt}
		t.indexSessionIDs(key, indexed)
		t.order.MoveToBack(elem)
		return
	}
	elem := t.order.PushBack(lcpHistoryEntry{key: key, authID: authID, sessionIDs: indexed, crossAccount: crossAccount, expiresAt: expiresAt})
	t.entries[key] = elem
	t.indexSessionIDs(key, indexed)
	for t.order.Len() > t.maxEntries {
		oldest := t.order.Front()
		if oldest == nil {
			break
		}
		t.order.Remove(oldest)
		if entry, ok := oldest.Value.(lcpHistoryEntry); ok {
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
			delete(t.entries, entry.key)
		}
	}
}

func (t *lcpHistoryTracker) get(key string) (string, bool, bool) {
	return t.getAt(key, time.Time{})
}

func (t *lcpHistoryTracker) getAt(key string, now time.Time) (string, bool, bool) {
	if t == nil || key == "" {
		return "", false, false
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(lcpHistoryEntry); okEntry {
			if !now.IsZero() && !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
				return "", false, false
			}
			return entry.authID, entry.crossAccount, true
		}
	}
	return "", false, false
}

func (t *lcpHistoryTracker) pruneExpired(now time.Time) {
	if t == nil || now.IsZero() {
		return
	}
	for elem := t.order.Front(); elem != nil; {
		next := elem.Next()
		if entry, ok := elem.Value.(lcpHistoryEntry); ok && !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
			t.order.Remove(elem)
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
			delete(t.entries, entry.key)
		}
		elem = next
	}
}

func (t *lcpHistoryTracker) delete(key string) {
	if t == nil || key == "" {
		return
	}
	if elem, ok := t.entries[key]; ok {
		if entry, okEntry := elem.Value.(lcpHistoryEntry); okEntry {
			t.unindexSessionIDs(entry.key, entry.sessionIDs)
		}
		t.order.Remove(elem)
		delete(t.entries, key)
	}
}

func (t *lcpHistoryTracker) deleteBySessionID(sid string) {
	if t == nil || sid == "" || len(t.bySession) == 0 {
		return
	}
	keys := t.bySession[sid]
	if len(keys) == 0 {
		return
	}
	toDelete := make([]string, 0, len(keys))
	for key := range keys {
		toDelete = append(toDelete, key)
	}
	for _, key := range toDelete {
		t.delete(key)
	}
}

type lcpNamespace struct {
	groups   map[string]*lcpGroup
	prefixes map[string]map[string]*lcpGroup
	tails    map[string]map[*lcpGroup]struct{}
}

type lcpGroup struct {
	key                 string
	namespace           string
	authID              string
	lastBoundAuthID     string
	unboundAccessNumber uint64
	sessionID           string
	parentSessionID     string
	minPrefixLength     int
	isFork              bool
	isCompaction        bool
	crossAccount        bool
	nodeKind            string
	environmentDigest   string
	fingerprints        []string
	tailFingerprints    []string
	prefixKeys          []string
	expiresAt           time.Time
	lastAccessNumber    uint64
}

// NewMerklePrefixMatcher creates a bounded matcher with a one-hour default TTL.
func NewMerklePrefixMatcher(ttl time.Duration) *MerklePrefixMatcher {
	return NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: ttl})
}

// NewMerklePrefixMatcherWithConfig creates a matcher with explicit resource bounds.
func NewMerklePrefixMatcherWithConfig(cfg MerklePrefixMatcherConfig) *MerklePrefixMatcher {
	if cfg.TTL <= 0 {
		cfg.TTL = time.Hour
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = defaultMatcherMaxTurns
	}
	if cfg.MaxGroups <= 0 {
		cfg.MaxGroups = defaultMatcherMaxGroups
	}
	if cfg.MaxPrefixes <= 0 {
		cfg.MaxPrefixes = defaultMatcherMaxPrefixes
	}
	if cfg.MaxPrefixes < cfg.MaxTurns {
		cfg.MaxPrefixes = cfg.MaxTurns
	}
	nowFunc := cfg.NowFunc
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &MerklePrefixMatcher{
		ttl:           cfg.TTL,
		maxTurns:      cfg.MaxTurns,
		maxGroups:     cfg.MaxGroups,
		maxPrefixes:   cfg.MaxPrefixes,
		nowFunc:       nowFunc,
		groups:        make(map[string]*lcpNamespace),
		sessionGroups: make(map[string]map[*lcpGroup]struct{}),
		lru:           list.New(),
		lruElements:   make(map[*lcpGroup]*list.Element),
	}
}

func (m *MerklePrefixMatcher) now() time.Time {
	if m != nil && m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

// Prepare returns bounded turn fingerprints and the first eligible prefix boundary.
// The returned fingerprints can be retained in request-scoped metadata.
func (m *MerklePrefixMatcher) Prepare(turns []CanonicalTurn) ([]string, int) {
	if m == nil {
		return nil, 0
	}
	return m.fingerprints(turns), minimumAffinityPrefixLength(turns)
}

// PrepareExt returns bounded turn fingerprints, the first eligible prefix boundary,
// actual trailing turn fingerprints, and the environment digest across all system turns.
func (m *MerklePrefixMatcher) PrepareExt(turns []CanonicalTurn) (fingerprints []string, minPrefixLength int, tailFingerprints []string, envDigest string) {
	if m == nil {
		return nil, 0, nil, ""
	}
	return m.fingerprints(turns), minimumAffinityPrefixLength(turns), m.tailFingerprints(turns), EnvironmentDigest(turns)
}

// EnvironmentDigest computes a deterministic SHA-256 digest across all system and developer turns in a conversation.
func EnvironmentDigest(turns []CanonicalTurn) string {
	hash := sha256.New()
	hasSystem := false
	for _, turn := range turns {
		if canonicalRole(turn.Role) == "system" {
			hasSystem = true
			writeFingerprintField(hash, FastTurnFingerprint(turn))
		}
	}
	if !hasSystem {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func fallbackEnvironmentDigest(fingerprints []string, minPrefixLength int) string {
	if minPrefixLength <= 1 || len(fingerprints) == 0 {
		return ""
	}
	systemTurnsCount := minPrefixLength - 1
	if systemTurnsCount > len(fingerprints) {
		systemTurnsCount = len(fingerprints)
	}
	hash := sha256.New()
	for i := 0; i < systemTurnsCount; i++ {
		writeFingerprintField(hash, fingerprints[i])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (m *MerklePrefixMatcher) tailFingerprints(turns []CanonicalTurn) []string {
	if len(turns) == 0 {
		return nil
	}
	start := 0
	if len(turns) > maxCompactionProbeWindow {
		start = len(turns) - maxCompactionProbeWindow
	}
	tails := turns[start:]
	res := make([]string, len(tails))
	for i, t := range tails {
		res[i] = FastTurnFingerprint(t)
	}
	return res
}

func extractTailFingerprints(fingerprints []string) []string {
	if len(fingerprints) == 0 {
		return nil
	}
	start := 0
	if len(fingerprints) > maxCompactionProbeWindow {
		start = len(fingerprints) - maxCompactionProbeWindow
	}
	return append([]string(nil), fingerprints[start:]...)
}

// Match returns the longest known prefix match for a request namespace.
func (m *MerklePrefixMatcher) Match(namespace string, turns []CanonicalTurn) (MerklePrefixMatch, bool) {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
}

func (m *MerklePrefixMatcher) sanitizeFingerprints(fingerprints []string, minPrefixLength int) ([]string, int, bool) {
	if len(fingerprints) == 0 || minPrefixLength <= 0 || minPrefixLength > len(fingerprints) {
		return nil, 0, false
	}
	maxTurns := m.maxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMatcherMaxTurns
	}
	if len(fingerprints) > maxTurns {
		fingerprints = fingerprints[:maxTurns]
		if minPrefixLength > len(fingerprints) {
			return nil, 0, false
		}
	}
	return fingerprints, minPrefixLength, true
}

// MatchFingerprints returns the longest known prefix match without reparsing turns.
func (m *MerklePrefixMatcher) MatchFingerprints(namespace string, fingerprints []string, minPrefixLength int) (MerklePrefixMatch, bool) {
	return m.MatchFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength)
}

// MatchFingerprintsWithContext returns the longest known prefix match or compaction continuation with explicit tail and environment context.
func (m *MerklePrefixMatcher) MatchFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int) (MerklePrefixMatch, bool) {
	if m == nil || namespace == "" {
		return MerklePrefixMatch{}, false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixMatch{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	match, matchOK := m.matchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, m.now(), true)
	if !matchOK {
		return MerklePrefixMatch{}, false
	}
	return match, true
}

// Peek returns the longest known prefix match without refreshing expiration,
// access generation, or LRU eviction order.
func (m *MerklePrefixMatcher) Peek(namespace string, turns []CanonicalTurn) (MerklePrefixMatch, bool) {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
}

// PeekFingerprints returns the longest known prefix match without mutating TTL,
// access generation, or LRU eviction order.
func (m *MerklePrefixMatcher) PeekFingerprints(namespace string, fingerprints []string, minPrefixLength int) (MerklePrefixMatch, bool) {
	return m.PeekFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength)
}

// PeekFingerprintsWithContext returns the longest known prefix match or compaction
// continuation without refreshing expiration, access generation, or LRU order.
func (m *MerklePrefixMatcher) PeekFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int) (MerklePrefixMatch, bool) {
	if m == nil || namespace == "" {
		return MerklePrefixMatch{}, false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixMatch{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.groups == nil {
		return MerklePrefixMatch{}, false
	}
	match, matchOK := m.matchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, m.now(), false)
	if !matchOK {
		return MerklePrefixMatch{}, false
	}
	return match, true
}

// MarkCrossAccountFingerprints marks the bound group for fingerprints (and any
// peer groups sharing its sessionID in the same namespace) as having crossed
// distinct credentials without refreshing TTL or LRU recency.
func (m *MerklePrefixMatcher) MarkCrossAccountFingerprints(namespace string, fingerprints []string) bool {
	if m == nil || strings.TrimSpace(namespace) == "" || len(fingerprints) == 0 {
		return false
	}
	var ok bool
	if fingerprints, _, ok = m.sanitizeFingerprints(fingerprints, 1); !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ns := m.groups[namespace]
	if ns == nil {
		return false
	}
	group := ns.groups[sequenceKey(fingerprints)]
	if group == nil {
		return false
	}
	group.crossAccount = true
	m.markSessionCrossAccountLocked(namespace, group.sessionID)
	return true
}

// MarkCrossAccountSession marks all live groups in namespace belonging to sessionID
// as having crossed distinct credentials without refreshing TTL or LRU recency.
func (m *MerklePrefixMatcher) MarkCrossAccountSession(namespace, sessionID string) bool {
	if m == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(sessionID) == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.markSessionCrossAccountLocked(namespace, sessionID)
}

func (m *MerklePrefixMatcher) markSessionCrossAccountLocked(namespace, sessionID string) bool {
	marked := false
	for group := range m.sessionGroups[sessionID] {
		if group.namespace == namespace {
			group.crossAccount = true
			marked = true
		}
	}
	return marked
}

// Bind records a request sequence for an auth and returns its stable LCP session identity.
func (m *MerklePrefixMatcher) Bind(namespace string, turns []CanonicalTurn, authID string) string {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.BindFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID).SessionID
}

// BindWithResult records a request sequence for an auth and returns detailed session identities.
func (m *MerklePrefixMatcher) BindWithResult(namespace string, turns []CanonicalTurn, authID string) MerklePrefixBindResult {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.BindFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID)
}

// MerklePrefixBindResult describes the session identities produced by binding an LCP sequence.
type MerklePrefixBindResult struct {
	SessionID       string
	ParentSessionID string
	IsFork          bool
	IsCompaction    bool
	CrossAccount    bool
	NodeKind        string
	AccessNumber    uint64
}

// BindFingerprints records a precomputed request sequence for an auth.
func (m *MerklePrefixMatcher) BindFingerprints(namespace string, fingerprints []string, minPrefixLength int, authID string) string {
	return m.BindFingerprintsWithResult(namespace, fingerprints, minPrefixLength, authID).SessionID
}

// BindFingerprintsWithResult records a precomputed request sequence for an auth and returns detailed session identities.
func (m *MerklePrefixMatcher) BindFingerprintsWithResult(namespace string, fingerprints []string, minPrefixLength int, authID string) MerklePrefixBindResult {
	return m.BindFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength, authID)
}

// BindFingerprintsWithContext records a precomputed request sequence for an auth with explicit tail and environment context.
func (m *MerklePrefixMatcher) BindFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string) MerklePrefixBindResult {
	return m.BindFingerprintsWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, "")
}

// CurrentGeneration returns the matcher's current monotonic access generation.
func (m *MerklePrefixMatcher) CurrentGeneration() uint64 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.accessCounter
}

// BindFingerprintsWithSessionID records a precomputed request sequence for an auth,
// preserving preferredSessionID when non-empty so mirrored namespaces share one business session ID.
func (m *MerklePrefixMatcher) BindFingerprintsWithSessionID(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string) MerklePrefixBindResult {
	res, _ := m.bindFingerprintsWithSessionIDGuarded(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, 0, false)
	return res
}

// BindFingerprintsWithSessionIDIfNotReleased records a precomputed request sequence
// unless authID or the resolved session was invalidated after minGeneration.
func (m *MerklePrefixMatcher) BindFingerprintsWithSessionIDIfNotReleased(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, minGeneration uint64) (MerklePrefixBindResult, bool) {
	return m.bindFingerprintsWithSessionIDGuarded(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, minGeneration, true)
}

// BindFingerprintsWithSessionIDIfUnchanged records a precomputed request sequence into
// primaryNamespace (and optionally secondaryNamespace when mirrorSecondary is true)
// atomically under a single matcher lock. Before writing, it checks primaryNamespace and
// secondaryNamespace (when non-empty) for any live matching binding whose AuthID is
// non-empty and not in replaceableAuthIDs. When an unexpected binding exists in either
// namespace, neither namespace is modified and the matched binding and namespace are
// returned with concurrent=true.
func (m *MerklePrefixMatcher) BindFingerprintsWithSessionIDIfUnchanged(
	primaryNamespace string,
	secondaryNamespace string,
	mirrorSecondary bool,
	fingerprints, tailFingerprints []string,
	envDigest string,
	minPrefixLength int,
	authID, preferredSessionID string,
	minGeneration uint64,
	replaceableAuthIDs map[string]struct{},
) (
	primaryRes MerklePrefixBindResult,
	secondaryRes MerklePrefixBindResult,
	existing MerklePrefixMatch,
	existingNamespace string,
	bound bool,
	secondaryBound bool,
	concurrent bool,
) {
	trimmedPrimary := strings.TrimSpace(primaryNamespace)
	trimmedSecondary := strings.TrimSpace(secondaryNamespace)
	trimmedAuthID := strings.TrimSpace(authID)
	trimmedPreferred := strings.TrimSpace(preferredSessionID)
	if m == nil || trimmedPrimary == "" || trimmedAuthID == "" {
		return MerklePrefixBindResult{}, MerklePrefixBindResult{}, MerklePrefixMatch{}, "", false, false, false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixBindResult{}, MerklePrefixBindResult{}, MerklePrefixMatch{}, "", false, false, false
	}
	isReplaceable := func(id string) bool {
		if id == "" {
			return true
		}
		_, okReplace := replaceableAuthIDs[id]
		return okReplace
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	now := m.now()
	if match, matchOK := m.matchLocked(primaryNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, now, false); matchOK && !isReplaceable(match.AuthID) {
		return MerklePrefixBindResult{}, MerklePrefixBindResult{}, match, primaryNamespace, false, false, true
	}
	if trimmedSecondary != "" && trimmedSecondary != trimmedPrimary {
		if match, matchOK := m.matchLocked(secondaryNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, now, false); matchOK && !isReplaceable(match.AuthID) {
			return MerklePrefixBindResult{}, MerklePrefixBindResult{}, match, secondaryNamespace, false, false, true
		}
	}
	if m.isReleasedAfterLocked(trimmedPrimary, fingerprints, minPrefixLength, trimmedAuthID, trimmedPreferred, minGeneration) {
		return MerklePrefixBindResult{}, MerklePrefixBindResult{}, MerklePrefixMatch{}, "", false, false, false
	}
	primaryRes = m.bindLockedWithSessionID(primaryNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, trimmedAuthID, trimmedPreferred, now)
	bound = true
	if mirrorSecondary && trimmedSecondary != "" && trimmedSecondary != trimmedPrimary && primaryRes.SessionID != "" {
		if !m.isReleasedAfterLocked(trimmedSecondary, fingerprints, minPrefixLength, trimmedAuthID, primaryRes.SessionID, minGeneration) {
			secondaryRes = m.bindLockedWithSessionID(secondaryNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, trimmedAuthID, primaryRes.SessionID, now)
			secondaryBound = true
		}
	}
	return primaryRes, secondaryRes, MerklePrefixMatch{}, "", bound, secondaryBound, false
}

func (m *MerklePrefixMatcher) bindFingerprintsWithSessionIDGuarded(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, minGeneration uint64, checkRelease bool) (MerklePrefixBindResult, bool) {
	trimmedNS := strings.TrimSpace(namespace)
	trimmedAuthID := strings.TrimSpace(authID)
	trimmedPreferred := strings.TrimSpace(preferredSessionID)
	if m == nil || trimmedNS == "" || trimmedAuthID == "" {
		return MerklePrefixBindResult{}, false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return MerklePrefixBindResult{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	if checkRelease && m.isReleasedAfterLocked(trimmedNS, fingerprints, minPrefixLength, trimmedAuthID, trimmedPreferred, minGeneration) {
		return MerklePrefixBindResult{}, false
	}
	return m.bindLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, trimmedAuthID, trimmedPreferred, m.now()), true
}

// Touch refreshes an existing sequence or binds it to authID when it is a new extension.
func (m *MerklePrefixMatcher) Touch(namespace string, turns []CanonicalTurn, authID string) bool {
	fingerprints, minPrefixLength, tailFingerprints, envDigest := m.PrepareExt(turns)
	return m.TouchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID)
}

// TouchFingerprints refreshes or binds a precomputed request sequence.
func (m *MerklePrefixMatcher) TouchFingerprints(namespace string, fingerprints []string, minPrefixLength int, authID string) bool {
	return m.TouchFingerprintsWithContext(namespace, fingerprints, extractTailFingerprints(fingerprints), fallbackEnvironmentDigest(fingerprints, minPrefixLength), minPrefixLength, authID)
}

// TouchFingerprintsWithContext refreshes or binds a precomputed request sequence with explicit tail and environment context.
func (m *MerklePrefixMatcher) TouchFingerprintsWithContext(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string) bool {
	return m.TouchFingerprintsWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, "")
}

// TouchFingerprintsWithSessionID refreshes or binds a precomputed request sequence,
// preserving preferredSessionID when creating a new group so mirrored namespaces stay unified.
func (m *MerklePrefixMatcher) TouchFingerprintsWithSessionID(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string) bool {
	return m.touchFingerprintsWithSessionIDGuarded(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, 0, false)
}

// TouchFingerprintsWithSessionIDIfNotReleased refreshes or binds a precomputed request sequence
// unless authID or the resolved session was invalidated after minGeneration.
func (m *MerklePrefixMatcher) TouchFingerprintsWithSessionIDIfNotReleased(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, minGeneration uint64) bool {
	return m.touchFingerprintsWithSessionIDGuarded(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, minGeneration, true)
}

func (m *MerklePrefixMatcher) touchFingerprintsWithSessionIDGuarded(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, minGeneration uint64, checkRelease bool) bool {
	trimmedNS := strings.TrimSpace(namespace)
	trimmedAuthID := strings.TrimSpace(authID)
	trimmedPreferred := strings.TrimSpace(preferredSessionID)
	if m == nil || trimmedNS == "" || trimmedAuthID == "" {
		return false
	}
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = fallbackEnvironmentDigest(fingerprints, minPrefixLength)
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	if checkRelease && m.isReleasedAfterLocked(trimmedNS, fingerprints, minPrefixLength, trimmedAuthID, trimmedPreferred, minGeneration) {
		return false
	}
	return m.touchLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, trimmedAuthID, trimmedPreferred, m.now())
}

// Remove removes the exact request sequence when it is still bound to authID.
func (m *MerklePrefixMatcher) Remove(namespace string, turns []CanonicalTurn, authID string) bool {
	fingerprints, _ := m.Prepare(turns)
	return m.RemoveFingerprints(namespace, fingerprints, authID)
}

// RemoveFingerprints removes an exact precomputed request sequence.
func (m *MerklePrefixMatcher) RemoveFingerprints(namespace string, fingerprints []string, authID string) bool {
	return m.RemoveFingerprintsBefore(namespace, fingerprints, authID, 0)
}

// RemoveFingerprintsBefore removes an exact precomputed request sequence only if it has not
// been refreshed after maxGeneration. If maxGeneration is 0, it removes the sequence unconditionally.
func (m *MerklePrefixMatcher) RemoveFingerprintsBefore(namespace string, fingerprints []string, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || authID == "" || len(fingerprints) == 0 {
		return false
	}
	maxTurns := m.maxTurns
	if maxTurns <= 0 {
		maxTurns = defaultMatcherMaxTurns
	}
	if len(fingerprints) > maxTurns {
		fingerprints = fingerprints[:maxTurns]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	ns := m.groups[namespace]
	if ns == nil {
		return false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if len(prefixKeys) == 0 {
		return false
	}
	group := ns.groups[prefixKeys[len(prefixKeys)-1]]
	if group == nil || group.authID != authID {
		return false
	}
	if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
		// Entry was refreshed/touched by a newer concurrent request; preserve the active binding.
		return false
	}
	m.recordFailedGroupOwnerLocked(group)
	m.removeGroupLocked(group)
	return true
}

// RemoveSessionBefore removes groups for sessionID bound to authID in namespace
// that have not been refreshed after maxGeneration.
func (m *MerklePrefixMatcher) RemoveSessionBefore(namespace, sessionID, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || sessionID == "" || authID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	removed := false
	for group := range m.sessionGroups[sessionID] {
		if group.namespace != namespace || group.authID != authID {
			continue
		}
		if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
			continue
		}
		m.removeGroupLocked(group)
		removed = true
	}
	return removed
}

// UnbindSessionBefore clears the credential route binding for groups belonging to sessionID
// bound to authID in namespace that have not been refreshed after maxGeneration, while
// preserving the session lineage (prefix tree, sessionID, parentSessionID, compaction state)
// so retries and failovers keep a stable session identity.
func (m *MerklePrefixMatcher) UnbindSessionBefore(namespace, sessionID, authID string, maxGeneration uint64) bool {
	if m == nil || namespace == "" || sessionID == "" || authID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	unbound := false
	var unbindGen uint64
	for group := range m.sessionGroups[sessionID] {
		if group.namespace != namespace || group.authID != authID {
			continue
		}
		if maxGeneration > 0 && group.lastAccessNumber > maxGeneration {
			continue
		}
		if unbindGen == 0 {
			unbindGen = m.nextAccessNumberLocked()
		}
		m.recordFailedGroupOwnerLocked(group)
		m.recordReleasedGroupHistoryLocked(group)
		if group.authID != "" && group.authID != "home-pending" {
			group.lastBoundAuthID = group.authID
		}
		group.authID = ""
		group.unboundAccessNumber = unbindGen
		unbound = true
	}
	return unbound
}

// InvalidateAuth removes every LCP binding owned by authID.
func (m *MerklePrefixMatcher) InvalidateAuth(authID string) {
	_ = m.InvalidateAuthCount(authID)
}

// InvalidateAuthCount removes every LCP binding owned by authID, records a release
// generation so older in-flight selections cannot resurrect it, and returns the removed count.
func (m *MerklePrefixMatcher) InvalidateAuthCount(authID string) int {
	if m == nil || authID == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	removed := 0
	for _, namespace := range m.groups {
		for _, group := range namespace.groups {
			if group.authID == authID {
				m.recordFailedGroupOwnerLocked(group)
				m.recordReleasedGroupHistoryLocked(group)
				m.removeGroupLocked(group)
				removed++
			}
		}
	}
	gen := m.nextAccessNumberLocked()
	m.releasedAuths.record(authID, gen)
	m.releasedAuthFilters.deleteAuth(authID)
	return removed
}

// InvalidateAuthWhere removes LCP bindings owned by authID in namespaces for
// which shouldRemove returns true and records a filtered release generation so
// older in-flight touches cannot recreate removed namespaces while preserving
// protected namespaces. When shouldRemove is nil, it delegates to
// InvalidateAuthCount.
func (m *MerklePrefixMatcher) InvalidateAuthWhere(authID string, shouldRemove func(namespace string) bool) int {
	if m == nil || authID == "" {
		return 0
	}
	if shouldRemove == nil {
		return m.InvalidateAuthCount(authID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	removed := 0
	for ns, namespace := range m.groups {
		if !shouldRemove(ns) {
			continue
		}
		for _, group := range namespace.groups {
			if group.authID == authID {
				m.recordFailedGroupOwnerLocked(group)
				m.recordReleasedGroupHistoryLocked(group)
				m.removeGroupLocked(group)
				removed++
			}
		}
	}
	gen := m.nextAccessNumberLocked()
	m.releasedAuthFilters.record(authID, gen, shouldRemove)
	return removed
}

// InvalidateSession removes every LCP binding owned by sessionID, records a release
// generation so older in-flight touches cannot resurrect it, and returns the removed count.
func (m *MerklePrefixMatcher) InvalidateSession(sessionID string) int {
	if sessionID == "" {
		return 0
	}
	return m.InvalidateSessions([]string{sessionID})
}

// InvalidateSessions removes every LCP binding owned by any session ID in sessionIDs,
// records a release generation for each candidate ID, and returns the removed group count.
func (m *MerklePrefixMatcher) InvalidateSessions(sessionIDs []string) int {
	if m == nil || len(sessionIDs) == 0 {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prepareLocked()
	var gen uint64
	seen := make(map[string]struct{}, len(sessionIDs))
	removed := 0
	for _, rawID := range sessionIDs {
		sid := strings.TrimSpace(rawID)
		if sid == "" {
			continue
		}
		if _, dup := seen[sid]; dup {
			continue
		}
		seen[sid] = struct{}{}
		if gen == 0 {
			gen = m.nextAccessNumberLocked()
		}
		for group := range m.sessionGroups[sid] {
			m.deleteFailedGroupOwnerLocked(group.namespace, group.sessionID, group.prefixKeys, group.minPrefixLength)
			m.recordReleasedGroupHistoryLocked(group)
			m.removeGroupLocked(group)
			removed++
		}
		m.failedOwners.deleteBySessionID(sid)
		m.releasedSessions.record(sid, gen)
	}
	return removed
}

func lcpHistoryKey(namespace, sessionID string) string {
	if namespace == "" || sessionID == "" {
		return ""
	}
	return namespace + "\x00" + sessionID
}

func (m *MerklePrefixMatcher) recordFailedGroupOwnerLocked(group *lcpGroup) {
	if m == nil || group == nil || group.authID == "" || group.authID == "home-pending" || m.failedOwners == nil {
		return
	}
	now := m.now()
	expiresAt := group.expiresAt
	if expiresAt.IsZero() && m.ttl > 0 {
		expiresAt = now.Add(m.ttl)
	}
	if !expiresAt.IsZero() && !now.Before(expiresAt) {
		return
	}
	derivedSessionID := ""
	if len(group.prefixKeys) > 0 {
		targetIndex := 0
		if group.minPrefixLength > 0 && group.minPrefixLength <= len(group.prefixKeys) {
			targetIndex = group.minPrefixLength - 1
		}
		derivedSessionID = newLCPSessionID(group.namespace, group.prefixKeys[targetIndex])
	}
	var sessionIDs []string
	if group.sessionID != "" {
		sessionIDs = append(sessionIDs, group.sessionID)
	}
	if derivedSessionID != "" && derivedSessionID != group.sessionID {
		sessionIDs = append(sessionIDs, derivedSessionID)
	}
	if group.sessionID != "" {
		m.failedOwners.recordWithExpiry(lcpHistoryKey(group.namespace, group.sessionID), group.authID, false, expiresAt, sessionIDs...)
	}
	if derivedSessionID != "" && derivedSessionID != group.sessionID {
		m.failedOwners.recordWithExpiry(lcpHistoryKey(group.namespace, derivedSessionID), group.authID, false, expiresAt, sessionIDs...)
	}
}

func (m *MerklePrefixMatcher) deleteFailedGroupOwnerLocked(namespace, sessionID string, prefixKeys []string, minPrefixLength int) {
	if m == nil || m.failedOwners == nil {
		return
	}
	if sessionID != "" {
		m.failedOwners.delete(lcpHistoryKey(namespace, sessionID))
	}
	if len(prefixKeys) > 0 {
		targetIndex := 0
		if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
			targetIndex = minPrefixLength - 1
		}
		derivedSessionID := newLCPSessionID(namespace, prefixKeys[targetIndex])
		if derivedSessionID != "" && derivedSessionID != sessionID {
			m.failedOwners.delete(lcpHistoryKey(namespace, derivedSessionID))
		}
	}
}

// FailedOwner returns the previously bound authID for a failed, unbound, or invalidated LCP conversation sequence, if recorded. Manual session releases clear this entry.
func (m *MerklePrefixMatcher) FailedOwner(namespace string, fingerprints []string, minPrefixLength int) (string, bool) {
	if m == nil || strings.TrimSpace(namespace) == "" || len(fingerprints) == 0 {
		return "", false
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return "", false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if len(prefixKeys) == 0 {
		return "", false
	}
	targetIndex := 0
	if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
		targetIndex = minPrefixLength - 1
	}
	derivedSessionID := newLCPSessionID(namespace, prefixKeys[targetIndex])
	now := m.now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.failedOwners == nil {
		return "", false
	}
	authID, _, found := m.failedOwners.getAt(lcpHistoryKey(namespace, derivedSessionID), now)
	return authID, found && authID != ""
}

func (m *MerklePrefixMatcher) recordReleasedGroupHistoryLocked(group *lcpGroup) {
	if m == nil || group == nil || group.authID == "" || group.authID == "home-pending" || m.releasedHistory == nil {
		return
	}
	if group.sessionID != "" {
		m.releasedHistory.record(lcpHistoryKey(group.namespace, group.sessionID), group.authID, group.crossAccount)
	}
	if len(group.prefixKeys) > 0 {
		targetIndex := 0
		if group.minPrefixLength > 0 && group.minPrefixLength <= len(group.prefixKeys) {
			targetIndex = group.minPrefixLength - 1
		}
		derivedSessionID := newLCPSessionID(group.namespace, group.prefixKeys[targetIndex])
		if derivedSessionID != "" && derivedSessionID != group.sessionID {
			m.releasedHistory.record(lcpHistoryKey(group.namespace, derivedSessionID), group.authID, group.crossAccount)
		}
	}
}

// ReleasedHistory returns the previously bound authID and cross-account history
// for a manually released LCP conversation sequence, if recorded.
func (m *MerklePrefixMatcher) ReleasedHistory(namespace string, fingerprints []string, minPrefixLength int) (string, bool, bool) {
	if m == nil || strings.TrimSpace(namespace) == "" || len(fingerprints) == 0 {
		return "", false, false
	}
	var ok bool
	if fingerprints, minPrefixLength, ok = m.sanitizeFingerprints(fingerprints, minPrefixLength); !ok {
		return "", false, false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if len(prefixKeys) == 0 {
		return "", false, false
	}
	targetIndex := 0
	if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
		targetIndex = minPrefixLength - 1
	}
	derivedSessionID := newLCPSessionID(namespace, prefixKeys[targetIndex])
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.releasedHistory == nil {
		return "", false, false
	}
	return m.releasedHistory.get(lcpHistoryKey(namespace, derivedSessionID))
}

func (m *MerklePrefixMatcher) isReleasedAfterLocked(namespace string, fingerprints []string, minPrefixLength int, authID, preferredSessionID string, minGeneration uint64) bool {
	if m.releasedAuths != nil && m.releasedAuths.generation(authID) > minGeneration {
		return true
	}
	if m.releasedAuthFilters != nil && m.releasedAuthFilters.isReleased(authID, namespace, minGeneration) {
		return true
	}
	if m.releasedSessions == nil {
		return false
	}
	if preferredSessionID != "" && m.releasedSessions.generation(preferredSessionID) > minGeneration {
		return true
	}
	if ns := m.groups[namespace]; ns != nil {
		if existing := ns.groups[sequenceKey(fingerprints)]; existing != nil && existing.sessionID != "" {
			if m.releasedSessions.generation(existing.sessionID) > minGeneration {
				return true
			}
		}
	}
	if preferredSessionID == "" && len(fingerprints) > 0 {
		prefixKeys := rollingPrefixKeys(fingerprints)
		if len(prefixKeys) > 0 {
			targetIndex := 0
			if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
				targetIndex = minPrefixLength - 1
			}
			derivedSessionID := newLCPSessionID(namespace, prefixKeys[targetIndex])
			if m.releasedSessions.generation(derivedSessionID) > minGeneration {
				return true
			}
		}
	}
	return false
}

// Clear removes all remembered prefix bindings.
func (m *MerklePrefixMatcher) Clear() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.groups = make(map[string]*lcpNamespace)
	m.sessionGroups = make(map[string]map[*lcpGroup]struct{})
	m.lru = list.New()
	m.lruElements = make(map[*lcpGroup]*list.Element)
	m.groupCount = 0
	m.prefixCount = 0
	// Do NOT reset accessCounter to 0. Keeping accessCounter monotonically increasing
	// across Clear() ensures that in-flight requests with pre-clear generations cannot
	// accidentally evict newly created post-clear bindings.
	m.mu.Unlock()
}

// LookupSession observes the bound authIDs for an LCP sessionID without side effects or TTL refresh.
// It skips expired groups and cleans them up, returning all distinct active authIDs.
func (m *MerklePrefixMatcher) LookupSession(sessionID string) (authIDs []string, namespace string, ok bool) {
	if m == nil || sessionID == "" {
		return nil, "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()

	var expired []*lcpGroup
	var active []*lcpGroup

	for _, ns := range m.groups {
		if ns == nil {
			continue
		}
		for _, group := range ns.groups {
			if group == nil || group.sessionID != sessionID {
				continue
			}
			if now.Before(group.expiresAt) {
				active = append(active, group)
			} else {
				expired = append(expired, group)
			}
		}
	}

	for _, exp := range expired {
		m.removeGroupLocked(exp)
	}

	if len(active) == 0 {
		return nil, "", false
	}

	ns := active[0].namespace
	seen := make(map[string]struct{})
	var (
		result              []string
		maxBoundAccess      uint64
		latestUnboundAccess uint64
	)
	for _, grp := range active {
		if grp.authID == "" {
			if grp.unboundAccessNumber > latestUnboundAccess {
				latestUnboundAccess = grp.unboundAccessNumber
			}
			continue
		}
		if grp.lastAccessNumber > maxBoundAccess {
			maxBoundAccess = grp.lastAccessNumber
		}
		if _, exists := seen[grp.authID]; !exists {
			seen[grp.authID] = struct{}{}
			result = append(result, grp.authID)
		}
	}
	if latestUnboundAccess > 0 && maxBoundAccess < latestUnboundAccess {
		return nil, "", false
	}
	sort.Strings(result)
	return result, ns, len(result) > 0
}

// MerkleSessionBinding summarizes the read-only latest real binding for an LCP session.
type MerkleSessionBinding struct {
	AuthID       string
	Namespace    string
	CrossAccount bool
	Ambiguous    bool
}

// PeekSession observes the bound authIDs for an LCP sessionID under a read lock
// without refreshing TTL, mutating LRU order, calling prepareLocked, or deleting expired entries.
// Returned authIDs are ordered by recency (highest lastAccessNumber, then latest expiresAt).
func (m *MerklePrefixMatcher) PeekSession(sessionID string) (authIDs []string, namespace string, ok bool) {
	if m == nil || sessionID == "" {
		return nil, "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.now()

	type authRecency struct {
		authID       string
		namespace    string
		accessNumber uint64
		expiresAt    time.Time
	}
	byAuth := make(map[string]authRecency)
	for group := range m.sessionGroups[sessionID] {
		if !now.Before(group.expiresAt) || group.authID == "" {
			continue
		}
		prev, exists := byAuth[group.authID]
		if !exists || group.lastAccessNumber > prev.accessNumber ||
			(group.lastAccessNumber == prev.accessNumber && group.expiresAt.After(prev.expiresAt)) {
			byAuth[group.authID] = authRecency{
				authID:       group.authID,
				namespace:    group.namespace,
				accessNumber: group.lastAccessNumber,
				expiresAt:    group.expiresAt,
			}
		}
	}
	if len(byAuth) == 0 {
		return nil, "", false
	}

	ranked := make([]authRecency, 0, len(byAuth))
	for _, rec := range byAuth {
		ranked = append(ranked, rec)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].accessNumber != ranked[j].accessNumber {
			return ranked[i].accessNumber > ranked[j].accessNumber
		}
		if !ranked[i].expiresAt.Equal(ranked[j].expiresAt) {
			return ranked[i].expiresAt.After(ranked[j].expiresAt)
		}
		return ranked[i].authID < ranked[j].authID
	})

	result := make([]string, 0, len(ranked))
	for _, rec := range ranked {
		result = append(result, rec.authID)
	}
	return result, ranked[0].namespace, len(result) > 0
}

// PeekLatestSessionBinding observes the uniquely latest live non-pending binding
// for an LCP sessionID under a read lock without refreshing TTL, mutating LRU order,
// or deleting expired entries. If multiple distinct non-pending auth IDs tie on both
// lastAccessNumber and expiresAt, Ambiguous is set and ok is false.
func (m *MerklePrefixMatcher) PeekLatestSessionBinding(sessionID string) (MerkleSessionBinding, bool) {
	return m.peekLatestSessionBinding("", sessionID)
}

// PeekLatestSessionBindingInNamespace returns the most recently accessed non-expired,
// non-pending credential bound to sessionID within the specified namespace without
// mutating state.
func (m *MerklePrefixMatcher) PeekLatestSessionBindingInNamespace(namespace, sessionID string) (MerkleSessionBinding, bool) {
	if strings.TrimSpace(namespace) == "" {
		return MerkleSessionBinding{}, false
	}
	return m.peekLatestSessionBinding(namespace, sessionID)
}

func (m *MerklePrefixMatcher) peekLatestSessionBinding(namespace, sessionID string) (MerkleSessionBinding, bool) {
	if m == nil || sessionID == "" {
		return MerkleSessionBinding{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := m.now()

	type authRecency struct {
		namespace    string
		accessNumber uint64
		expiresAt    time.Time
	}
	byAuth := make(map[string]authRecency)
	crossAccount := false
	var latestUnboundAccess uint64
	for group := range m.sessionGroups[sessionID] {
		if namespace != "" && group.namespace != namespace {
			continue
		}
		if !now.Before(group.expiresAt) {
			continue
		}
		if group.crossAccount {
			crossAccount = true
		}
		authID := strings.TrimSpace(group.authID)
		if authID == "" {
			if group.unboundAccessNumber > latestUnboundAccess {
				latestUnboundAccess = group.unboundAccessNumber
			}
			continue
		}
		if authID == "home-pending" {
			continue
		}
		prev, exists := byAuth[authID]
		if !exists || group.lastAccessNumber > prev.accessNumber ||
			(group.lastAccessNumber == prev.accessNumber && group.expiresAt.After(prev.expiresAt)) {
			byAuth[authID] = authRecency{
				namespace:    group.namespace,
				accessNumber: group.lastAccessNumber,
				expiresAt:    group.expiresAt,
			}
		}
	}
	if len(byAuth) == 0 {
		return MerkleSessionBinding{}, false
	}
	if len(byAuth) > 1 {
		crossAccount = true
	}

	var (
		bestAuthID string
		best       authRecency
		ambiguous  bool
	)
	for authID, rec := range byAuth {
		if bestAuthID == "" {
			bestAuthID = authID
			best = rec
			continue
		}
		if rec.accessNumber > best.accessNumber ||
			(rec.accessNumber == best.accessNumber && rec.expiresAt.After(best.expiresAt)) {
			bestAuthID = authID
			best = rec
			ambiguous = false
		} else if rec.accessNumber == best.accessNumber && rec.expiresAt.Equal(best.expiresAt) {
			ambiguous = true
		}
	}
	if ambiguous {
		return MerkleSessionBinding{CrossAccount: crossAccount, Ambiguous: true}, false
	}
	if latestUnboundAccess > 0 && best.accessNumber < latestUnboundAccess {
		return MerkleSessionBinding{CrossAccount: crossAccount}, false
	}
	return MerkleSessionBinding{
		AuthID:       bestAuthID,
		Namespace:    best.namespace,
		CrossAccount: crossAccount,
	}, true
}

func (m *MerklePrefixMatcher) fingerprints(turns []CanonicalTurn) []string {
	if len(turns) == 0 {
		return nil
	}
	limit := len(turns)
	if limit > maxCanonicalTurns {
		limit = maxCanonicalTurns
	}
	fingerprints := make([]string, 0, limit)
	for _, turn := range turns[:limit] {
		fingerprints = append(fingerprints, FastTurnFingerprint(turn))
	}
	return fingerprints
}

func (m *MerklePrefixMatcher) prepareLocked() {
	if m.groups == nil {
		m.groups = make(map[string]*lcpNamespace)
	}
	if m.sessionGroups == nil {
		m.sessionGroups = make(map[string]map[*lcpGroup]struct{})
	}
	if m.lru == nil {
		m.lru = list.New()
	}
	if m.lruElements == nil {
		m.lruElements = make(map[*lcpGroup]*list.Element)
	}
	if m.releasedSessions == nil {
		m.releasedSessions = newLCPReleaseTracker(m.maxGroups)
	}
	if m.releasedAuths == nil {
		m.releasedAuths = newLCPReleaseTracker(m.maxGroups)
	}
	if m.releasedAuthFilters == nil {
		m.releasedAuthFilters = newLCPFilteredReleaseTracker(m.maxGroups)
	}
	if m.releasedHistory == nil {
		m.releasedHistory = newLCPHistoryTracker(m.maxGroups)
	}
	if m.failedOwners == nil {
		m.failedOwners = newLCPHistoryTracker(m.maxGroups)
	}
	m.operations++
	if m.operations%128 == 0 {
		m.cleanupLocked(m.now())
	}
}

func (m *MerklePrefixMatcher) namespaceLocked(namespace string) *lcpNamespace {
	result := m.groups[namespace]
	if result == nil {
		result = &lcpNamespace{
			groups:   make(map[string]*lcpGroup),
			prefixes: make(map[string]map[string]*lcpGroup),
			tails:    make(map[string]map[*lcpGroup]struct{}),
		}
		m.groups[namespace] = result
	}
	return result
}

func (m *MerklePrefixMatcher) touchLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string, now time.Time) bool {
	return m.touchLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, "", now)
}

func (m *MerklePrefixMatcher) touchLockedWithSessionID(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, now time.Time) bool {
	ns := m.namespaceLocked(namespace)
	key := sequenceKey(fingerprints)
	if existing := ns.groups[key]; existing != nil {
		if !now.Before(existing.expiresAt) {
			// Entry is expired; remove it and re-bind.
			m.removeGroupLocked(existing)
			m.bindLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, now)
			return true
		}
		if existing.authID != authID {
			if existing.authID == "home-pending" || existing.authID == "" {
				if existing.lastBoundAuthID != "" && existing.lastBoundAuthID != "home-pending" &&
					authID != "" && authID != "home-pending" && existing.lastBoundAuthID != authID {
					existing.crossAccount = true
					if existing.sessionID != "" {
						m.markSessionCrossAccountLocked(namespace, existing.sessionID)
					}
				}
				existing.authID = authID
				existing.unboundAccessNumber = 0
				if authID != "" && authID != "home-pending" {
					existing.lastBoundAuthID = authID
					m.deleteFailedGroupOwnerLocked(existing.namespace, existing.sessionID, existing.prefixKeys, existing.minPrefixLength)
				}
			} else {
				// Sequence was already rebound to a different auth (e.g. after failover).
				// Delayed success must not overwrite the active binding.
				return false
			}
		}
		if preferredSessionID != "" && existing.sessionID == "" {
			existing.sessionID = preferredSessionID
			m.indexSessionGroupLocked(existing)
		}
		existing.expiresAt = now.Add(m.ttl)
		existing.lastAccessNumber = m.nextAccessNumberLocked()
		existing.environmentDigest = envDigest
		if len(tailFingerprints) > 0 && !equalStrings(existing.tailFingerprints, tailFingerprints) {
			m.removeGroupLocked(existing)
			existing.tailFingerprints = tailFingerprints
			m.addGroupLocked(existing)
		}
		if element := m.lruElements[existing]; element != nil {
			m.lru.MoveToBack(element)
		}
		return true
	}
	m.bindLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, preferredSessionID, now)
	return true
}

func (m *MerklePrefixMatcher) bindLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID string, now time.Time) MerklePrefixBindResult {
	return m.bindLockedWithSessionID(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, authID, "", now)
}

func (m *MerklePrefixMatcher) bindLockedWithSessionID(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, authID, preferredSessionID string, now time.Time) MerklePrefixBindResult {
	if len(tailFingerprints) == 0 {
		tailFingerprints = extractTailFingerprints(fingerprints)
	}
	if envDigest == "" {
		envDigest = environmentDigest(fingerprints, minPrefixLength)
	}
	ns := m.namespaceLocked(namespace)
	key := sequenceKey(fingerprints)
	if existing := ns.groups[key]; existing != nil {
		if now.Before(existing.expiresAt) {
			sessionID := existing.sessionID
			if preferredSessionID != "" {
				sessionID = preferredSessionID
			}
			parentSessionID := existing.parentSessionID
			isFork := existing.isFork
			isCompaction := existing.isCompaction
			prevAuthID := existing.authID
			if prevAuthID == "" {
				prevAuthID = existing.lastBoundAuthID
			}
			crossAccount := existing.crossAccount || (prevAuthID != "" && prevAuthID != "home-pending" && authID != "" && authID != "home-pending" && prevAuthID != authID)
			lastBoundAuthID := existing.lastBoundAuthID
			if authID != "" && authID != "home-pending" {
				lastBoundAuthID = authID
			}
			nodeKind := existing.nodeKind
			m.removeGroupLocked(existing)
			reboundGroup := &lcpGroup{
				key:               key,
				namespace:         namespace,
				authID:            authID,
				lastBoundAuthID:   lastBoundAuthID,
				sessionID:         sessionID,
				parentSessionID:   parentSessionID,
				minPrefixLength:   minPrefixLength,
				isFork:            isFork,
				isCompaction:      isCompaction,
				crossAccount:      crossAccount,
				nodeKind:          nodeKind,
				environmentDigest: envDigest,
				fingerprints:      append([]string(nil), fingerprints...),
				tailFingerprints:  tailFingerprints,
				prefixKeys:        existing.prefixKeys,
				expiresAt:         now.Add(m.ttl),
				lastAccessNumber:  m.nextAccessNumberLocked(),
			}
			m.addGroupLocked(reboundGroup)
			if crossAccount {
				m.markSessionCrossAccountLocked(namespace, sessionID)
			}
			return MerklePrefixBindResult{
				SessionID:       sessionID,
				ParentSessionID: parentSessionID,
				IsFork:          isFork,
				IsCompaction:    isCompaction,
				CrossAccount:    crossAccount,
				NodeKind:        nodeKind,
				AccessNumber:    reboundGroup.lastAccessNumber,
			}
		}
		m.removeGroupLocked(existing)
	}

	sessionID := ""
	parentSessionID := ""
	isFork := false
	isCompaction := false
	crossAccount := false
	nodeKind := ""
	prevAuthID := ""
	if match, ok := m.matchLocked(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, now, true); ok {
		sessionID = match.SessionID
		parentSessionID = match.ParentSessionID
		isFork = match.IsFork
		isCompaction = match.IsCompaction
		prevAuthID = match.AuthID
		if prevAuthID == "" {
			prevAuthID = match.PreviousAuthID
		}
		crossAccount = match.CrossAccount || (prevAuthID != "" && prevAuthID != "home-pending" && authID != "" && authID != "home-pending" && prevAuthID != authID)
		nodeKind = match.NodeKind
		if isCompaction && match.AuthID != "" && authID == "" {
			authID = match.AuthID
		}
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	if preferredSessionID != "" {
		sessionID = preferredSessionID
	}
	if sessionID == "" {
		firstKey := ""
		if len(prefixKeys) > 0 {
			targetIndex := 0
			if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
				targetIndex = minPrefixLength - 1
			}
			firstKey = prefixKeys[targetIndex]
		}
		sessionID = newLCPSessionID(namespace, firstKey)
	}
	lastBoundAuthID := ""
	if authID != "" && authID != "home-pending" {
		lastBoundAuthID = authID
	} else if prevAuthID != "" && prevAuthID != "home-pending" {
		lastBoundAuthID = prevAuthID
	}
	createdGroup := &lcpGroup{
		key:               key,
		namespace:         namespace,
		authID:            authID,
		lastBoundAuthID:   lastBoundAuthID,
		sessionID:         sessionID,
		parentSessionID:   parentSessionID,
		minPrefixLength:   minPrefixLength,
		isFork:            isFork,
		isCompaction:      isCompaction,
		crossAccount:      crossAccount,
		nodeKind:          nodeKind,
		environmentDigest: envDigest,
		fingerprints:      append([]string(nil), fingerprints...),
		tailFingerprints:  tailFingerprints,
		prefixKeys:        prefixKeys,
		expiresAt:         now.Add(m.ttl),
		lastAccessNumber:  m.nextAccessNumberLocked(),
	}
	m.addGroupLocked(createdGroup)
	if m.releasedHistory != nil {
		m.releasedHistory.delete(lcpHistoryKey(namespace, sessionID))
		if len(prefixKeys) > 0 {
			targetIndex := 0
			if minPrefixLength > 0 && minPrefixLength <= len(prefixKeys) {
				targetIndex = minPrefixLength - 1
			}
			derivedSessionID := newLCPSessionID(namespace, prefixKeys[targetIndex])
			if derivedSessionID != "" && derivedSessionID != sessionID {
				m.releasedHistory.delete(lcpHistoryKey(namespace, derivedSessionID))
			}
		}
	}
	m.deleteFailedGroupOwnerLocked(namespace, sessionID, prefixKeys, minPrefixLength)
	if crossAccount {
		m.markSessionCrossAccountLocked(namespace, sessionID)
	}
	return MerklePrefixBindResult{
		SessionID:       sessionID,
		ParentSessionID: parentSessionID,
		IsFork:          isFork,
		IsCompaction:    isCompaction,
		CrossAccount:    crossAccount,
		NodeKind:        nodeKind,
		AccessNumber:    createdGroup.lastAccessNumber,
	}
}

// indexSessionGroupLocked indexes existing identities without adding aliases or
// changing the namespace of a group.
func (m *MerklePrefixMatcher) indexSessionGroupLocked(group *lcpGroup) {
	if group.sessionID == "" {
		return
	}
	bucket := m.sessionGroups[group.sessionID]
	if bucket == nil {
		bucket = make(map[*lcpGroup]struct{})
		m.sessionGroups[group.sessionID] = bucket
	}
	bucket[group] = struct{}{}
}

func (m *MerklePrefixMatcher) addGroupLocked(group *lcpGroup) {
	ns := m.namespaceLocked(group.namespace)
	if len(group.prefixKeys) == 0 {
		group.prefixKeys = rollingPrefixKeys(group.fingerprints)
	}
	ns.groups[group.key] = group
	m.indexSessionGroupLocked(group)
	for _, prefix := range group.prefixKeys {
		bucket := ns.prefixes[prefix]
		if bucket == nil {
			bucket = make(map[string]*lcpGroup)
			ns.prefixes[prefix] = bucket
		}
		bucket[group.key] = group
	}
	tails := group.tailFingerprints
	if len(tails) == 0 {
		tails = group.fingerprints
	}
	if len(tails) >= minCompactionOverlapTurns {
		tailKey := tails[len(tails)-2] + "\x00" + tails[len(tails)-1]
		if ns.tails == nil {
			ns.tails = make(map[string]map[*lcpGroup]struct{})
		}
		bucket := ns.tails[tailKey]
		if bucket == nil {
			bucket = make(map[*lcpGroup]struct{})
			ns.tails[tailKey] = bucket
		}
		bucket[group] = struct{}{}
	}
	group.lastAccessNumber = m.nextAccessNumberLocked()
	m.lruElements[group] = m.lru.PushBack(group)
	m.groupCount++
	m.prefixCount += len(group.prefixKeys)
	for m.groupCount > m.maxGroups || m.prefixCount > m.maxPrefixes {
		oldest := m.lru.Front()
		if oldest == nil {
			break
		}
		oldGroup, _ := oldest.Value.(*lcpGroup)
		if oldGroup == nil {
			m.lru.Remove(oldest)
			continue
		}
		m.removeGroupLocked(oldGroup)
	}
}

func (m *MerklePrefixMatcher) removeGroupLocked(group *lcpGroup) {
	if group == nil {
		return
	}
	ns := m.groups[group.namespace]
	if ns != nil {
		if current := ns.groups[group.key]; current == group {
			delete(ns.groups, group.key)
		}
		for _, prefix := range group.prefixKeys {
			bucket := ns.prefixes[prefix]
			if bucket == nil {
				continue
			}
			delete(bucket, group.key)
			if len(bucket) == 0 {
				delete(ns.prefixes, prefix)
			}
		}
		tails := group.tailFingerprints
		if len(tails) == 0 {
			tails = group.fingerprints
		}
		if len(tails) >= minCompactionOverlapTurns && ns.tails != nil {
			tailKey := tails[len(tails)-2] + "\x00" + tails[len(tails)-1]
			if bucket := ns.tails[tailKey]; bucket != nil {
				delete(bucket, group)
				if len(bucket) == 0 {
					delete(ns.tails, tailKey)
				}
			}
		}
		if len(ns.groups) == 0 {
			delete(m.groups, group.namespace)
		}
	}
	if bucket := m.sessionGroups[group.sessionID]; bucket != nil {
		delete(bucket, group)
		if len(bucket) == 0 {
			delete(m.sessionGroups, group.sessionID)
		}
	}
	if element := m.lruElements[group]; element != nil {
		m.lru.Remove(element)
		delete(m.lruElements, group)
	}
	if m.groupCount > 0 {
		m.groupCount--
	}
	if m.prefixCount >= len(group.prefixKeys) {
		m.prefixCount -= len(group.prefixKeys)
	} else {
		m.prefixCount = 0
	}
}

func (m *MerklePrefixMatcher) matchLocked(namespace string, fingerprints, tailFingerprints []string, envDigest string, minPrefixLength int, now time.Time, mutate bool) (MerklePrefixMatch, bool) {
	ns := m.groups[namespace]
	if ns == nil || len(fingerprints) == 0 || minPrefixLength <= 0 || minPrefixLength > len(fingerprints) {
		return MerklePrefixMatch{}, false
	}
	prefixKeys := rollingPrefixKeys(fingerprints)
	low, high := minPrefixLength, len(fingerprints)
	var best *lcpGroup
	bestLength := 0
	for low <= high {
		middle := low + (high-low)/2
		prefix := prefixKeys[middle-1]
		candidate := newestMatchingGroup(ns.prefixes[prefix], fingerprints[:middle], now)
		if candidate == nil {
			high = middle - 1
			continue
		}
		best = candidate
		bestLength = middle
		low = middle + 1
	}
	if best != nil {
		if mutate {
			best.expiresAt = now.Add(m.ttl)
			best.lastAccessNumber = m.nextAccessNumberLocked()
			if element := m.lruElements[best]; element != nil {
				m.lru.MoveToBack(element)
			}
		}

		sessionID := best.sessionID
		boundSessionID := best.sessionID
		parentSessionID := best.parentSessionID
		isFork := false
		nodeKind := best.nodeKind

		// Divergence check:
		// A request represents a true fork if the longest matched common prefix is strictly
		// shorter than the matched group's trajectory, and the request extends past that prefix.
		if bestLength < len(best.fingerprints) && len(fingerprints) > bestLength {
			// Before declaring this a divergent fork, check if the candidate request preserves
			// a trailing subsequence of the parent trajectory (in-place compaction milestone).
			if compactionMatch, okCompaction := m.matchCompactionLocked(ns, namespace, fingerprints, tailFingerprints, envDigest, prefixKeys, minPrefixLength, bestLength, now, mutate); okCompaction {
				return compactionMatch, true
			}

			isFork = true
			nodeKind = "fork"
			parentSessionID = newLCPSessionID(namespace, prefixKeys[bestLength-1])
			sessionID = newLCPSessionID(namespace, prefixKeys[bestLength])
		}

		return MerklePrefixMatch{
			AuthID:          best.authID,
			PreviousAuthID:  best.lastBoundAuthID,
			SessionID:       sessionID,
			BoundSessionID:  boundSessionID,
			ParentSessionID: parentSessionID,
			PrefixLength:    bestLength,
			IsFork:          isFork,
			IsCompaction:    best.isCompaction && !isFork,
			CrossAccount:    best.crossAccount,
			NodeKind:        nodeKind,
			AccessNumber:    best.lastAccessNumber,
		}, true
	}

	return m.matchCompactionLocked(ns, namespace, fingerprints, tailFingerprints, envDigest, prefixKeys, minPrefixLength, 0, now, mutate)
}

func (m *MerklePrefixMatcher) matchCompactionLocked(ns *lcpNamespace, namespace string, fingerprints, tailFingerprints []string, envDigest string, prefixKeys []string, minPrefixLength int, bestLength int, now time.Time, mutate bool) (MerklePrefixMatch, bool) {
	candTail := tailFingerprints
	if len(candTail) == 0 {
		candTail = extractTailFingerprints(fingerprints)
	}
	n := len(candTail)
	if n < minCompactionOverlapTurns {
		return MerklePrefixMatch{}, false
	}

	var maxCandidates []*lcpGroup
	bestOverlap := 0
	hasOverflow := false

	minEnd := minCompactionOverlapTurns - 1
	for candEnd := n - 1; candEnd >= minEnd; candEnd-- {
		tailKey := candTail[candEnd-1] + "\x00" + candTail[candEnd]
		candidateGroups := ns.tails[tailKey]
		if len(candidateGroups) == 0 {
			continue
		}
		// Count live active groups; only lazy-prune when mutation is allowed.
		activeCount := 0
		for group := range candidateGroups {
			if group == nil || !now.Before(group.expiresAt) {
				if mutate {
					delete(candidateGroups, group)
				}
				continue
			}
			activeCount++
		}
		if activeCount == 0 {
			if mutate && len(candidateGroups) == 0 {
				delete(ns.tails, tailKey)
			}
			continue
		}
		if activeCount > maxTailsPerKey {
			hasOverflow = true
			continue
		}
		for group := range candidateGroups {
			if group == nil || !now.Before(group.expiresAt) {
				continue
			}
			if group.environmentDigest != envDigest {
				continue
			}
			tails := group.tailFingerprints
			if len(tails) == 0 {
				tails = group.fingerprints
			}
			tLen := len(tails)
			if tLen < minCompactionOverlapTurns {
				continue
			}
			overlap := calculateOverlap(candTail, tails, candEnd, tLen-1)
			if overlap >= minCompactionOverlapTurns && isCompactionOverlap(len(fingerprints), len(candTail), candEnd, len(group.fingerprints), tLen, tLen-1, overlap, minPrefixLength, bestLength) {
				if overlap > bestOverlap {
					bestOverlap = overlap
					maxCandidates = []*lcpGroup{group}
				} else if overlap == bestOverlap {
					alreadyIn := false
					for _, existing := range maxCandidates {
						if existing.sessionID == group.sessionID {
							alreadyIn = true
							break
						}
					}
					if !alreadyIn {
						maxCandidates = append(maxCandidates, group)
					}
				}
			}
		}
	}

	if hasOverflow || len(maxCandidates) == 0 {
		return MerklePrefixMatch{}, false
	}

	// Filter out any candidate that is an ancestor of another candidate in maxCandidates
	var leaves []*lcpGroup
	for _, c1 := range maxCandidates {
		isAncestor := false
		for _, c2 := range maxCandidates {
			if c1.sessionID != c2.sessionID && isAncestorSession(ns, c1.sessionID, c2.sessionID) {
				isAncestor = true
				break
			}
		}
		if !isAncestor {
			leaves = append(leaves, c1)
		}
	}

	if len(leaves) != 1 {
		// Ambiguous: multiple distinct lineage leaves share the exact same tail overlap
		return MerklePrefixMatch{}, false
	}

	best := leaves[0]

	if mutate {
		best.expiresAt = now.Add(m.ttl)
		best.lastAccessNumber = m.nextAccessNumberLocked()
		if element := m.lruElements[best]; element != nil {
			m.lru.MoveToBack(element)
		}
	}

	parentSessionID := best.sessionID
	anchorIdx := minPrefixLength - 1
	if bestLength >= minPrefixLength && bestLength < len(prefixKeys) {
		anchorIdx = bestLength
	}
	anchorKey := sequenceKey(fingerprints)
	if anchorIdx >= 0 && anchorIdx < len(prefixKeys) {
		anchorKey = prefixKeys[anchorIdx]
	}
	sessionID := newLCPCompactionSessionID(namespace, parentSessionID, anchorKey)

	return MerklePrefixMatch{
		AuthID:          best.authID,
		PreviousAuthID:  best.lastBoundAuthID,
		SessionID:       sessionID,
		BoundSessionID:  best.sessionID,
		ParentSessionID: parentSessionID,
		PrefixLength:    bestOverlap,
		IsFork:          false,
		IsCompaction:    true,
		CrossAccount:    best.crossAccount,
		NodeKind:        "compaction",
		AccessNumber:    best.lastAccessNumber,
	}, true
}

func environmentDigest(fingerprints []string, minPrefixLength int) string {
	if minPrefixLength <= 1 || len(fingerprints) == 0 {
		return ""
	}
	systemTurnsCount := minPrefixLength - 1
	if systemTurnsCount > len(fingerprints) {
		systemTurnsCount = len(fingerprints)
	}
	hash := sha256.New()
	for i := 0; i < systemTurnsCount; i++ {
		_, _ = hash.Write([]byte(strconv.Itoa(len(fingerprints[i]))))
		_, _ = hash.Write([]byte(":"))
		_, _ = hash.Write([]byte(fingerprints[i]))
		_, _ = hash.Write([]byte("\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func isAncestorSession(ns *lcpNamespace, ancestorID, descendantID string) bool {
	if ns == nil || ancestorID == "" || descendantID == "" || ancestorID == descendantID {
		return false
	}
	currID := descendantID
	for depth := 0; depth < 32; depth++ {
		parentID := ""
		for _, g := range ns.groups {
			if g != nil && g.sessionID == currID && g.parentSessionID != "" {
				parentID = g.parentSessionID
				break
			}
		}
		if parentID == "" {
			break
		}
		if parentID == ancestorID {
			return true
		}
		currID = parentID
	}
	return false
}

func isCompactionOverlap(fullCandLen, candTailLen, candEnd int, fullParentLen, parentTailLen, parentEnd int, overlap int, minPrefixLength int, bestLength int) bool {
	candStartInTail := candEnd - overlap + 1
	parentStart := fullParentLen - 1 - (parentTailLen - 1 - parentEnd) - overlap + 1

	allowedStart := minPrefixLength
	if bestLength+1 > allowedStart {
		allowedStart = bestLength + 1
	}

	if candStartInTail > 0 {
		candStartInFull := fullCandLen - 1 - (candTailLen - 1 - candEnd) - overlap + 1
		if candStartInFull > allowedStart {
			return false
		}
	}

	// Must exhibit history reduction:
	// either early candidate turns were collapsed into a summary,
	// or early parent turns were truncated away (parentStart > 0).
	return (candEnd-overlap+1 > 0) || parentStart > 0
}

func newLCPCompactionSessionID(namespace, parentSessionID, seqKey string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:lcp-compaction-session:v1\x00" + namespace + "\x00" + parentSessionID + "\x00" + seqKey))
	return "lcp:v1:" + hex.EncodeToString(sum[:])
}

func calculateOverlap(cand, parent []string, candEnd, parentEnd int) int {
	overlap := 0
	for overlap < maxCompactionProbeWindow &&
		candEnd-overlap >= 0 &&
		parentEnd-overlap >= 0 &&
		cand[candEnd-overlap] == parent[parentEnd-overlap] {
		overlap++
	}
	return overlap
}

func newestMatchingGroup(bucket map[string]*lcpGroup, fingerprints []string, now time.Time) *lcpGroup {
	var best *lcpGroup
	for _, group := range bucket {
		if group == nil || !now.Before(group.expiresAt) || group.minPrefixLength > len(fingerprints) || len(group.fingerprints) < len(fingerprints) || !equalStrings(group.fingerprints[:len(fingerprints)], fingerprints) {
			continue
		}
		// Prefer the longest known trajectory so an exact prefix match on an earlier turn
		// does not mask a deeper divergent fork. Break ties by recency of access.
		if best == nil || len(group.fingerprints) > len(best.fingerprints) ||
			(len(group.fingerprints) == len(best.fingerprints) &&
				(group.lastAccessNumber > best.lastAccessNumber ||
					(group.lastAccessNumber == best.lastAccessNumber && group.expiresAt.After(best.expiresAt)))) {
			best = group
		}
	}
	return best
}

func (m *MerklePrefixMatcher) nextAccessNumberLocked() uint64 {
	m.accessCounter++
	return m.accessCounter
}

func (m *MerklePrefixMatcher) cleanupLocked(now time.Time) {
	for _, namespace := range m.groups {
		for _, group := range namespace.groups {
			if !now.Before(group.expiresAt) {
				m.removeGroupLocked(group)
			}
		}
	}
	m.failedOwners.pruneExpired(now)
}

func minimumAffinityPrefixLength(turns []CanonicalTurn) int {
	for index, turn := range turns {
		if canonicalRole(turn.Role) != "system" {
			return index + 1
		}
	}
	return 0
}

func rollingPrefixKeys(fingerprints []string) []string {
	keys := make([]string, 0, len(fingerprints))
	var previous [32]byte
	for index, fingerprint := range fingerprints {
		hash := sha256.New()
		_, _ = hash.Write(previous[:])
		_, _ = hash.Write([]byte("\x00"))
		_, _ = hash.Write([]byte(fingerprint))
		sum := hash.Sum(nil)
		for offset, value := range sum {
			previous[offset] = value
		}
		keys = append(keys, strconv.Itoa(index+1)+":"+hex.EncodeToString(previous[:]))
	}
	return keys
}

func sequenceKey(fingerprints []string) string {
	keys := rollingPrefixKeys(fingerprints)
	if len(keys) == 0 {
		return ""
	}
	return keys[len(keys)-1]
}

func newLCPSessionID(namespace, firstPrefix string) string {
	sum := sha256.Sum256([]byte("cli-proxy-api:lcp-session:v1\x00" + namespace + "\x00" + firstPrefix))
	return "lcp:v1:" + hex.EncodeToString(sum[:])
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
