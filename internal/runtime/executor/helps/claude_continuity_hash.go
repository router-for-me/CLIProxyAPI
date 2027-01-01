package helps

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	openaichatclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/chat-completions"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeContinuityStreamLineLimit    = 52_428_800 // 50 MiB, matching claude_executor_stream scanner buffer
	claudeContinuityStreamPendingLimit = 1 << 20    // 1 MiB cap for withheld terminal SSE events
)

// WriteClaudeContinuityHashField writes a length-prefixed labeled field into h
// so distinct field boundaries can never collide.
func WriteClaudeContinuityHashField(h io.Writer, label, value string) {
	_, _ = fmt.Fprintf(h, "%s:%d:", label, len(value))
	_, _ = h.Write([]byte(value))
	_, _ = h.Write([]byte{0})
}

// HashClaudeContentSemantic hashes the complete semantic JSON structure of a
// value in canonical key order, excluding only cache_control metadata so moving
// cache breakpoints does not alter identity while all semantic fields
// (document.context, document.title, search_result.content, citations,
// thinking, tool_use, tool_result, etc.) remain covered.
func HashClaudeContentSemantic(h io.Writer, value ojson.Result) bool {
	if !value.Exists() {
		return false
	}
	switch {
	case value.Type == ojson.String:
		WriteClaudeContinuityHashField(h, "str", value.String())
		return true
	case value.IsArray():
		_, _ = h.Write([]byte("["))
		value.ForEach(func(_, item ojson.Result) bool {
			HashClaudeContentSemantic(h, item)
			_, _ = h.Write([]byte(","))
			return true
		})
		_, _ = h.Write([]byte("]\x00"))
		return true
	case value.IsObject():
		type kv struct {
			k string
			v ojson.Result
		}
		var fields []kv
		value.ForEach(func(k, v ojson.Result) bool {
			key := k.String()
			if key == "cache_control" {
				return true
			}
			fields = append(fields, kv{k: key, v: v})
			return true
		})
		sort.Slice(fields, func(i, j int) bool {
			return fields[i].k < fields[j].k
		})
		_, _ = h.Write([]byte("{"))
		for _, field := range fields {
			WriteClaudeContinuityHashField(h, "k", field.k)
			HashClaudeContentSemantic(h, field.v)
		}
		_, _ = h.Write([]byte("}\x00"))
		return true
	default:
		WriteClaudeContinuityHashField(h, "lit", value.Raw)
		return true
	}
}

// HashClaudeMessageContentSemantic hashes a message content field while
// treating a single pure text block array (optionally carrying cache_control)
// as semantically equivalent to the corresponding JSON string so clients that
// wrap a turn-1 string message into a text block for prompt caching keep the
// same root and prefix lineage.
func HashClaudeMessageContentSemantic(h io.Writer, value ojson.Result) bool {
	if !value.Exists() {
		return false
	}
	if text, okText := singlePureClaudeTextBlock(value); okText {
		WriteClaudeContinuityHashField(h, "str", text)
		return true
	}
	return HashClaudeContentSemantic(h, value)
}

// HashClaudeAssistantHistoryContentSemantic hashes an assistant message's
// content for request-history lineage and replay matching. It preserves all
// semantic fields (such as citations and tool-use metadata) while ignoring
// thinking/redacted_thinking blocks whenever visible blocks are present so
// clients that strip older thinking blocks keep matching parent hashes.
func HashClaudeAssistantHistoryContentSemantic(h io.Writer, value ojson.Result) bool {
	return HashClaudeAssistantHistoryContentSemanticWithWebSearch(h, value, nil, nil)
}

// IsClaudePauseTurnBoundaryBlockType reports whether blockType can terminate a
// pause_turn assistant message that a client later merges with continuation
// blocks.
func IsClaudePauseTurnBoundaryBlockType(blockType string) bool {
	switch strings.ToLower(strings.TrimSpace(blockType)) {
	case "server_tool_use", "web_search_tool_result":
		return true
	default:
		return false
	}
}

func joinClaudeRawJSONResultsArray(items []ojson.Result) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(item.Raw)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func isClaudeWebSearchResultInSet(block ojson.Result, ids map[string]struct{}) bool {
	if len(ids) == 0 || !block.IsObject() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(block.Get("type").String()), "web_search_tool_result") {
		return false
	}
	toolUseID := strings.TrimSpace(block.Get("tool_use_id").String())
	if toolUseID == "" {
		return false
	}
	_, ok := ids[toolUseID]
	return ok
}

func isSynthesizedClaudeWebSearchResult(block ojson.Result, synthesizedIDs map[string]struct{}) bool {
	return isClaudeWebSearchResultInSet(block, synthesizedIDs)
}

func hashClaudeAssistantHistoryNonTextBlock(h io.Writer, block ojson.Result, synthesizedIDs, cacheBackfilledIDs map[string]struct{}) {
	if isSynthesizedClaudeWebSearchResult(block, synthesizedIDs) {
		WriteClaudeContinuityHashField(h, "synthesized_web_search_result", strings.TrimSpace(block.Get("tool_use_id").String()))
		return
	}
	if isClaudeWebSearchResultInSet(block, cacheBackfilledIDs) {
		// Normalize proxy cache-backfilled results back to their pre-backfill
		// empty content so ephemeral cache population, overwrite, or expiry does
		// not drift request-history lineage hashes across turns.
		doc := ojson.NewDocString(block.Raw)
		_ = doc.SetRaw("content", "[]")
		HashClaudeContentSemantic(h, ojson.ParseBytes(doc.Bytes()))
		return
	}
	HashClaudeContentSemantic(h, block)
}

// MergeClaudeWebSearchIDSets returns a fresh union of two tool_use_id sets.
func MergeClaudeWebSearchIDSets(a, b map[string]struct{}) map[string]struct{} {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	merged := make(map[string]struct{}, len(a)+len(b))
	for id := range a {
		merged[id] = struct{}{}
	}
	for id := range b {
		merged[id] = struct{}{}
	}
	return merged
}

// BuildClaudeContinuityContinuationCandidates incrementally hashes every valid
// pause_turn split boundary inside assistantContent in linear time and returns
// candidates ordered from deepest (most specific) prefix to shallowest. Suffix
// hashes are computed lazily only when a candidate prefix matches an existing
// history node. Any tool_use_id listed in synthesizedWebSearchIDs indicates a
// proxy-synthesized empty web_search_tool_result closing a paused in_progress
// search call rather than a real continuation turn, so split boundaries right
// before or after that synthesized result are skipped.
func BuildClaudeContinuityContinuationCandidates(
	prefixHashState []byte,
	assistantContent ojson.Result,
	preStripAssistantContent ojson.Result,
	clientFormat sdktranslator.Format,
	synthesizedWebSearchIDs map[string]struct{},
	cacheBackfilledWebSearchIDs map[string]struct{},
) []ClaudeContinuityParentCandidate {
	if len(prefixHashState) == 0 || !assistantContent.IsArray() {
		return nil
	}
	blocks := assistantContent.Array()
	if len(blocks) < 2 {
		return nil
	}
	var preStripBlocks []ojson.Result
	if preStripAssistantContent.IsArray() {
		if ps := preStripAssistantContent.Array(); len(ps) == len(blocks) {
			preStripBlocks = ps
		}
	}
	hasBoundary := false
	for i := 0; i < len(blocks)-1; i++ {
		if IsClaudePauseTurnBoundaryBlockType(blocks[i].Get("type").String()) {
			hasBoundary = true
			break
		}
	}
	if !hasBoundary {
		return nil
	}
	prefixHasher := sha256.New()
	unmarshaler, okUnmarshal := prefixHasher.(encoding.BinaryUnmarshaler)
	marshaler, okMarshal := prefixHasher.(encoding.BinaryMarshaler)
	if !okUnmarshal || !okMarshal {
		return nil
	}
	if errUnmarshal := unmarshaler.UnmarshalBinary(prefixHashState); errUnmarshal != nil {
		return nil
	}
	WriteClaudeContinuityHashField(prefixHasher, "role", "assistant")
	_, _ = prefixHasher.Write([]byte("["))

	pureHasher := sha256.New()
	hasPure := false
	flushPure := func() {
		if !hasPure {
			return
		}
		WriteClaudeContinuityHashField(prefixHasher, "pure_text_sha256", hex.EncodeToString(pureHasher.Sum(nil)))
		_, _ = prefixHasher.Write([]byte(","))
		pureHasher.Reset()
		hasPure = false
	}

	var fallbackSkip map[string]struct{}
	if len(cacheBackfilledWebSearchIDs) > 0 && clientFormat == sdktranslator.FormatOpenAIResponse {
		fallbackSkip = MergeClaudeWebSearchIDSets(synthesizedWebSearchIDs, cacheBackfilledWebSearchIDs)
	}

	prefixBlocks := blocks
	if len(preStripBlocks) > 0 {
		prefixBlocks = preStripBlocks
	}
	var candidates []ClaudeContinuityParentCandidate
	for i := 0; i < len(blocks)-1; i++ {
		block := blocks[i]
		prefixBlock := prefixBlocks[i]
		if prefixBlock.IsObject() {
			switch prefixBlock.Get("type").String() {
			case "thinking", "redacted_thinking":
				continue
			}
		}
		if textVal, okText := singlePureClaudeTextBlockItem(prefixBlock); okText {
			if len(textVal) > 0 {
				_, _ = pureHasher.Write([]byte(textVal))
				hasPure = true
			}
			continue
		}
		flushPure()
		if isSynthesizedClaudeWebSearchResult(block, synthesizedWebSearchIDs) {
			// Fold the synthesized marker into prefixHasher identically to
			// HashClaudeAssistantHistoryContentSemanticWithWebSearch so later
			// pause boundaries cannot match a real result-bearing history, and
			// never treat the synthesized block itself as a split boundary.
			WriteClaudeContinuityHashField(prefixHasher, "synthesized_web_search_result", strings.TrimSpace(block.Get("tool_use_id").String()))
			_, _ = prefixHasher.Write([]byte(","))
			continue
		}
		hashClaudeAssistantHistoryNonTextBlock(prefixHasher, prefixBlock, synthesizedWebSearchIDs, cacheBackfilledWebSearchIDs)
		_, _ = prefixHasher.Write([]byte(","))
		blockType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
		if !IsClaudePauseTurnBoundaryBlockType(blockType) {
			continue
		}
		if blockType == "server_tool_use" && i+1 < len(blocks) && isSynthesizedClaudeWebSearchResult(blocks[i+1], synthesizedWebSearchIDs) {
			if strings.TrimSpace(block.Get("id").String()) == strings.TrimSpace(blocks[i+1].Get("tool_use_id").String()) {
				continue
			}
		}
		stateSnap, errSnap := marshaler.MarshalBinary()
		if errSnap != nil {
			continue
		}
		finalHasher := sha256.New()
		if errRestore := finalHasher.(encoding.BinaryUnmarshaler).UnmarshalBinary(stateSnap); errRestore != nil {
			continue
		}
		_, _ = finalHasher.Write([]byte("]\x00"))
		splitIdx := i + 1
		computeWithSkip := func(skip map[string]struct{}) (string, string) {
			suffixContent := ojson.ParseBytes(joinClaudeRawJSONResultsArray(blocks[splitIdx:]))
			suffixHash, suffixDetailHash := ClaudeContinuityAssistantContentHashesForFormatWithExtra(suffixContent, nil, clientFormat, "", skip)
			if len(preStripBlocks) > 0 {
				preStripSuffix := ojson.ParseBytes(joinClaudeRawJSONResultsArray(preStripBlocks[splitIdx:]))
				_, suffixDetailHash = ClaudeContinuityAssistantContentHashesForFormatWithExtra(preStripSuffix, nil, clientFormat, "", skip)
			}
			return suffixHash, suffixDetailHash
		}
		cand := ClaudeContinuityParentCandidate{
			ParentRequestHash: hex.EncodeToString(finalHasher.Sum(nil)),
			ComputeSuffix: func() (string, string) {
				return computeWithSkip(synthesizedWebSearchIDs)
			},
		}
		if len(fallbackSkip) > 0 {
			cand.ComputeFallbackSuffix = func() (string, string) {
				return computeWithSkip(fallbackSkip)
			}
		}
		candidates = append(candidates, cand)
	}
	// Reverse so deepest (most specific) paused prefix is checked first.
	for left, right := 0, len(candidates)-1; left < right; left, right = left+1, right-1 {
		candidates[left], candidates[right] = candidates[right], candidates[left]
	}
	return candidates
}

func singlePureClaudeTextBlock(value ojson.Result) (string, bool) {
	if !value.IsArray() {
		return "", false
	}
	items := value.Array()
	if len(items) != 1 {
		return "", false
	}
	return singlePureClaudeTextBlockItem(items[0])
}

func singlePureClaudeTextBlockItem(item ojson.Result) (string, bool) {
	if !item.IsObject() {
		return "", false
	}
	hasTypeText := false
	hasText := false
	hasOtherKey := false
	textValue := ""
	item.ForEach(func(k, v ojson.Result) bool {
		switch k.String() {
		case "type":
			if v.Type == ojson.String && v.String() == "text" {
				hasTypeText = true
			} else {
				hasOtherKey = true
				return false
			}
		case "text":
			if v.Type == ojson.String {
				hasText = true
				textValue = v.String()
			} else {
				hasOtherKey = true
				return false
			}
		case "cache_control":
			// Ignore prompt-cache breakpoint metadata.
		case "citations":
			// Empty or null citations carry no semantic metadata and must not prevent
			// adjacent uncited text blocks from coalescing in assistant history hashes.
			if v.Type != ojson.Null && (!v.IsArray() || len(v.Array()) != 0) {
				hasOtherKey = true
				return false
			}
		default:
			hasOtherKey = true
			return false
		}
		return true
	})
	if !hasTypeText || !hasText || hasOtherKey {
		return "", false
	}
	return textValue, true
}

// ClaudeContinuityMatchesAssistantDetail reports whether headerless lineage
// matching for clientFormat should require non-canonical assistant block
// metadata (such as citations and extra tool_use fields) to match in addition
// to the canonical semantic content hash. Native Claude Messages preserves
// those fields on client echoes, whereas translated API formats drop or reshape
// them.
func ClaudeContinuityMatchesAssistantDetail(clientFormat sdktranslator.Format) bool {
	return clientFormat == "" || clientFormat == sdktranslator.FormatClaude
}

type claudeChatToolBlock struct {
	blockType string
	id        string
	name      string
	input     ojson.Result
}

// ClaudeContinuityResponseLineageHashes captures format-independent canonical
// content and detail projections of one upstream Claude Messages response so
// identical parent retries deduplicate regardless of ResponseFormat while
// requests in any supported client format match their exact projection.
type ClaudeContinuityResponseLineageHashes struct {
	ContentHash         string
	OpenAIHash          string
	ResponsesHash       string
	DetailHash          string
	ResponsesDetailHash string
}

type claudeAssistantCanonicalHasher struct {
	format              sdktranslator.Format
	forRequest          bool
	visibleHash         hash.Hash
	textHash            hash.Hash
	responsesHash       hash.Hash
	responsesTextHash   hash.Hash
	chatTextHash        hash.Hash
	chatExtraHash       hash.Hash
	fallbackHash        hash.Hash
	detailHash          hash.Hash
	responsesDetailHash hash.Hash
	chatTools           []claudeChatToolBlock
	hasVisible          bool
	inTextRun           bool
	hasResponsesVisible bool
	responsesInTextRun  bool
	chatTextHasNonSpace bool
	hasChatExtra        bool
	hasFallback         bool
	hasDetail           bool
	hasResponsesDetail  bool
	// visibleIdx tracks the canonical visible segment index (one segment per
	// contiguous text run and one per non-text block) so detail hashes remain
	// stable across irrelevant uncited text block splits while preserving block
	// boundaries across tool calls. responsesVisibleIdx mirrors visibleIdx on
	// the OpenAI Responses projection (excluding skipped empty search results).
	visibleIdx              int
	responsesVisibleIdx     int
	textOffset              int
	seenWebSearchIDs        map[string]struct{}
	synthesizedWebSearchIDs map[string]struct{}
	toolNameReverseMap      map[string]string
}

func newClaudeAssistantCanonicalHasher(toolNameReverseMap map[string]string) *claudeAssistantCanonicalHasher {
	return newClaudeAssistantCanonicalHasherForFormat(toolNameReverseMap, "", false)
}

func newClaudeAssistantCanonicalHasherForFormat(toolNameReverseMap map[string]string, clientFormat sdktranslator.Format, forRequest bool) *claudeAssistantCanonicalHasher {
	h := &claudeAssistantCanonicalHasher{
		format:             clientFormat,
		forRequest:         forRequest,
		visibleHash:        sha256.New(),
		textHash:           sha256.New(),
		fallbackHash:       sha256.New(),
		detailHash:         sha256.New(),
		toolNameReverseMap: toolNameReverseMap,
	}
	if !forRequest || clientFormat == sdktranslator.FormatOpenAIResponse {
		h.responsesHash = sha256.New()
		h.responsesTextHash = sha256.New()
		h.responsesDetailHash = sha256.New()
	}
	if clientFormat == sdktranslator.FormatOpenAI || !forRequest {
		h.chatTextHash = sha256.New()
	}
	if clientFormat == sdktranslator.FormatOpenAI && forRequest {
		h.chatExtraHash = sha256.New()
	}
	return h
}

func isClaudeStandardBlockKey(blockType, key string) bool {
	if key == "type" || key == "cache_control" {
		return true
	}
	switch blockType {
	case "text":
		return key == "text" || key == "citations"
	case "tool_use", "server_tool_use", "mcp_tool_use":
		return key == "id" || key == "name" || key == "input"
	default:
		return true
	}
}

func hasClaudeExtraBlockKeys(blockType string, obj ojson.Result) bool {
	if !obj.IsObject() {
		return false
	}
	found := false
	obj.ForEach(func(k, _ ojson.Result) bool {
		if !isClaudeStandardBlockKey(blockType, k.String()) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (h *claudeAssistantCanonicalHasher) writeBlockDetails(blockType, blockText string, citations []ojson.Result, extraObj ojson.Result) {
	var extraKeys []string
	var extraVals map[string]ojson.Result
	if extraObj.IsObject() {
		extraObj.ForEach(func(k, v ojson.Result) bool {
			key := k.String()
			if isClaudeStandardBlockKey(blockType, key) {
				return true
			}
			if extraVals == nil {
				extraVals = make(map[string]ojson.Result)
			}
			extraKeys = append(extraKeys, key)
			extraVals[key] = v
			return true
		})
	}
	if len(citations) == 0 && len(extraKeys) == 0 {
		return
	}
	h.hasDetail = true
	WriteClaudeContinuityHashField(h.detailHash, "idx", strconv.Itoa(h.visibleIdx))
	WriteClaudeContinuityHashField(h.detailHash, "type", blockType)
	if blockType == "text" {
		WriteClaudeContinuityHashField(h.detailHash, "offset", strconv.Itoa(h.textOffset))
		WriteClaudeContinuityHashField(h.detailHash, "span", blockText)
	}
	if len(citations) > 0 {
		WriteClaudeContinuityHashField(h.detailHash, "citations", strconv.Itoa(len(citations)))
		for _, c := range citations {
			HashClaudeContentSemantic(h.detailHash, c)
			_, _ = h.detailHash.Write([]byte(","))
			if blockType == "text" && h.responsesDetailHash != nil && strings.TrimSpace(c.Get("encrypted_index").String()) != "" {
				// OpenAI Responses merges adjacent text blocks into one output_text
				// item and only replays annotations carrying encrypted_index; key by
				// responsesVisibleIdx + canonical citation without per-block offset/span.
				h.hasResponsesDetail = true
				WriteClaudeContinuityHashField(h.responsesDetailHash, "idx", strconv.Itoa(h.responsesVisibleIdx))
				HashClaudeContentSemantic(h.responsesDetailHash, c)
				_, _ = h.responsesDetailHash.Write([]byte(","))
			}
		}
	}
	if len(extraKeys) > 0 {
		sort.Strings(extraKeys)
		for _, key := range extraKeys {
			WriteClaudeContinuityHashField(h.detailHash, "extra", key)
			HashClaudeContentSemantic(h.detailHash, extraVals[key])
		}
	}
}

func writeClaudeToolBlockTo(dst hash.Hash, blockType, id, name string, input ojson.Result) {
	WriteClaudeContinuityHashField(dst, "tool_type", blockType)
	WriteClaudeContinuityHashField(dst, "tool_id", id)
	WriteClaudeContinuityHashField(dst, "tool_name", name)
	if !input.Exists() || input.Type == ojson.Null {
		input = ojson.Parse("{}")
	}
	HashClaudeContentSemantic(dst, input)
}

func normalizeClaudeWebSearchInputForResponses(input ojson.Result) ojson.Result {
	if !input.Exists() || !input.IsObject() {
		return ojson.Parse("{}")
	}
	query := strings.TrimSpace(input.Get("query").String())
	if query == "" {
		return ojson.Parse("{}")
	}
	doc := ojson.NewDocString(`{"query":""}`)
	_ = doc.Set("query", query)
	return ojson.ParseBytes(doc.Bytes())
}

func (h *claudeAssistantCanonicalHasher) writeText(text string) {
	if text == "" {
		return
	}
	if h.chatTextHash != nil {
		_, _ = h.chatTextHash.Write([]byte(text))
		if !h.chatTextHasNonSpace && strings.TrimSpace(text) != "" {
			h.chatTextHasNonSpace = true
		}
	}
	if h.responsesTextHash != nil {
		_, _ = h.responsesTextHash.Write([]byte(text))
		h.responsesInTextRun = true
	}
	if h.format == sdktranslator.FormatOpenAI {
		return
	}
	_, _ = h.textHash.Write([]byte(text))
	h.inTextRun = true
}

func (h *claudeAssistantCanonicalHasher) flushTextRun() {
	if !h.inTextRun {
		return
	}
	WriteClaudeContinuityHashField(h.visibleHash, "text", hex.EncodeToString(h.textHash.Sum(nil)))
	h.textHash.Reset()
	h.inTextRun = false
	h.hasVisible = true
	h.visibleIdx++
	h.textOffset = 0
}

func (h *claudeAssistantCanonicalHasher) flushResponsesTextRun() {
	if !h.responsesInTextRun || h.responsesHash == nil {
		return
	}
	WriteClaudeContinuityHashField(h.responsesHash, "text", hex.EncodeToString(h.responsesTextHash.Sum(nil)))
	h.responsesTextHash.Reset()
	h.responsesInTextRun = false
	h.hasResponsesVisible = true
	h.responsesVisibleIdx++
}

func (h *claudeAssistantCanonicalHasher) writeFallback(text string) {
	if text == "" {
		return
	}
	_, _ = h.fallbackHash.Write([]byte(text))
	h.hasFallback = true
}

func (h *claudeAssistantCanonicalHasher) writeToolBlock(blockType, id, name string, input ojson.Result) {
	if len(h.toolNameReverseMap) > 0 {
		if orig, okOrig := h.toolNameReverseMap[name]; okOrig && orig != "" {
			name = orig
		}
	}
	if h.format == sdktranslator.FormatOpenAI {
		// OpenAI Chat responses emit only regular tool_use blocks and collect all
		// text into a single message.content before message.tool_calls. On the
		// request side, unexpected non-tool_use blocks are retained in chatExtraHash
		// so altered assistant histories cannot falsely match an earlier reply.
		if blockType != "tool_use" {
			if h.forRequest {
				writeClaudeToolBlockTo(h.chatExtraHash, blockType, id, name, input)
				h.hasChatExtra = true
			}
			return
		}
		h.chatTools = append(h.chatTools, claudeChatToolBlock{
			blockType: blockType,
			id:        id,
			name:      name,
			input:     input,
		})
		return
	}
	if !h.forRequest && blockType == "tool_use" {
		h.chatTools = append(h.chatTools, claudeChatToolBlock{
			blockType: blockType,
			id:        id,
			name:      name,
			input:     input,
		})
	}
	h.flushTextRun()
	writeClaudeToolBlockTo(h.visibleHash, blockType, id, name, input)
	h.hasVisible = true
	if h.responsesHash != nil {
		h.flushResponsesTextRun()
		respInput := input
		if blockType == "server_tool_use" && name == "web_search" {
			if id != "" {
				if h.seenWebSearchIDs == nil {
					h.seenWebSearchIDs = make(map[string]struct{})
				}
				h.seenWebSearchIDs[id] = struct{}{}
			}
			respInput = normalizeClaudeWebSearchInputForResponses(input)
		}
		writeClaudeToolBlockTo(h.responsesHash, blockType, id, name, respInput)
		h.hasResponsesVisible = true
	}
}

func (h *claudeAssistantCanonicalHasher) shouldSkipEmptyWebSearchResult(block ojson.Result) bool {
	if block.Get("type").String() != "web_search_tool_result" {
		return false
	}
	toolUseID := block.Get("tool_use_id").String()
	if toolUseID == "" {
		return false
	}
	if _, okSeen := h.seenWebSearchIDs[toolUseID]; !okSeen {
		return false
	}
	if _, okSynth := h.synthesizedWebSearchIDs[toolUseID]; okSynth {
		return true
	}
	content := block.Get("content")
	if !content.Exists() || content.Type == ojson.Null {
		return true
	}
	return content.IsArray() && len(content.Array()) == 0
}

func (h *claudeAssistantCanonicalHasher) writeOtherBlock(block ojson.Result) {
	if h.format == sdktranslator.FormatOpenAI {
		// Response translation drops non-text/non-tool blocks, but OpenAI Chat
		// request translation can still produce image/document blocks inside an
		// assistant content array; preserve them on request hashing so they cannot
		// match an earlier plain-text response.
		if h.forRequest && HashClaudeContentSemantic(h.chatExtraHash, block) {
			h.hasChatExtra = true
		}
		return
	}
	h.flushTextRun()
	if HashClaudeContentSemantic(h.visibleHash, block) {
		h.hasVisible = true
	}
	h.visibleIdx++
	if h.responsesHash != nil && !h.shouldSkipEmptyWebSearchResult(block) {
		h.flushResponsesTextRun()
		if HashClaudeContentSemantic(h.responsesHash, block) {
			h.hasResponsesVisible = true
		}
		h.responsesVisibleIdx++
	}
}

// reorderClaudeResultsForResponses folds non-adjacent web_search_tool_result
// blocks immediately after their matching server_tool_use block to mirror how
// Claude -> OpenAI Responses merges each (server_tool_use, result) pair into
// one web_search_call item and Responses -> Claude expands it back on echo.
// Returns (nil, false) when no reordering is needed.
func reorderClaudeResultsForResponses(blocks []ojson.Result) ([]ojson.Result, bool) {
	if len(blocks) < 3 {
		return nil, false
	}
	useIdxByID := make(map[string]int)
	nextAdjByUse := make(map[int]int)
	resultAfterUse := make(map[int][]int)
	var moved map[int]bool
	for i, block := range blocks {
		if !block.IsObject() {
			continue
		}
		switch block.Get("type").String() {
		case "server_tool_use":
			if id := strings.TrimSpace(block.Get("id").String()); id != "" {
				useIdxByID[id] = i
				nextAdjByUse[i] = i + 1
			}
		case "web_search_tool_result":
			id := strings.TrimSpace(block.Get("tool_use_id").String())
			if useIdx, ok := useIdxByID[id]; ok {
				if i == nextAdjByUse[useIdx] {
					nextAdjByUse[useIdx] = i + 1
					continue
				}
				if moved == nil {
					moved = make(map[int]bool)
				}
				moved[i] = true
				resultAfterUse[useIdx] = append(resultAfterUse[useIdx], i)
			}
		}
	}
	if len(moved) == 0 {
		return nil, false
	}
	reordered := make([]ojson.Result, 0, len(blocks))
	for i, block := range blocks {
		if moved[i] {
			continue
		}
		reordered = append(reordered, block)
		if attached := resultAfterUse[i]; len(attached) > 0 {
			for _, resIdx := range attached {
				reordered = append(reordered, blocks[resIdx])
			}
		}
	}
	return reordered, true
}

func (h *claudeAssistantCanonicalHasher) writeContentBlocks(blocks []ojson.Result) {
	for _, block := range blocks {
		blockType := block.Get("type").String()
		switch blockType {
		case "text":
			textVal := block.Get("text").String()
			h.writeText(textVal)
			var citations []ojson.Result
			if c := block.Get("citations"); c.IsArray() {
				citations = c.Array()
			}
			h.writeBlockDetails(blockType, textVal, citations, block)
			h.textOffset += len(textVal)
		case "tool_use", "server_tool_use", "mcp_tool_use":
			h.writeToolBlock(blockType, block.Get("id").String(), block.Get("name").String(), block.Get("input"))
			h.writeBlockDetails(blockType, "", nil, block)
			h.visibleIdx++
			if h.responsesHash != nil {
				h.responsesVisibleIdx++
			}
		case "thinking":
			h.writeFallback(block.Get("thinking").String())
		case "redacted_thinking":
			h.writeFallback(block.Get("data").String())
		default:
			h.writeOtherBlock(block)
		}
	}
}

func (h *claudeAssistantCanonicalHasher) copyResponsesProjectionFrom(src *claudeAssistantCanonicalHasher) {
	h.responsesHash = src.responsesHash
	h.responsesTextHash = src.responsesTextHash
	h.responsesDetailHash = src.responsesDetailHash
	h.hasResponsesVisible = src.hasResponsesVisible
	h.responsesInTextRun = src.responsesInTextRun
	h.hasResponsesDetail = src.hasResponsesDetail
	h.responsesVisibleIdx = src.responsesVisibleIdx
}

func (h *claudeAssistantCanonicalHasher) writeContentResult(content ojson.Result) {
	if !content.Exists() {
		return
	}
	if content.Type == ojson.String {
		h.writeText(content.String())
		return
	}
	if !content.IsArray() {
		h.writeOtherBlock(content)
		return
	}
	blocks := content.Array()
	if h.responsesHash != nil {
		if reordered, okReorder := reorderClaudeResultsForResponses(blocks); okReorder {
			h.writeContentBlocks(blocks)
			respHasher := newClaudeAssistantCanonicalHasherForFormat(h.toolNameReverseMap, sdktranslator.FormatOpenAIResponse, h.forRequest)
			respHasher.synthesizedWebSearchIDs = h.synthesizedWebSearchIDs
			respHasher.writeContentBlocks(reordered)
			h.copyResponsesProjectionFrom(respHasher)
			return
		}
	}
	h.writeContentBlocks(blocks)
}

func (h *claudeAssistantCanonicalHasher) sum() string {
	if h.format == sdktranslator.FormatOpenAI {
		if h.chatTextHasNonSpace || len(h.chatTools) > 0 || h.hasChatExtra {
			out := sha256.New()
			if h.chatTextHasNonSpace {
				WriteClaudeContinuityHashField(out, "text", hex.EncodeToString(h.chatTextHash.Sum(nil)))
			}
			// Emit tool_use entries directly in canonical wire order so plain
			// [text, tool_use...] and [tool_use...] match the native Claude hash.
			for _, tool := range h.chatTools {
				writeClaudeToolBlockTo(out, tool.blockType, tool.id, tool.name, tool.input)
			}
			if h.hasChatExtra {
				WriteClaudeContinuityHashField(out, "extra", hex.EncodeToString(h.chatExtraHash.Sum(nil)))
			}
			return hex.EncodeToString(out.Sum(nil))
		}
		if h.hasFallback {
			return "thinking:" + hex.EncodeToString(h.fallbackHash.Sum(nil))
		}
		return ""
	}
	if h.forRequest && h.format == sdktranslator.FormatOpenAIResponse {
		return h.responsesRawSum()
	}
	h.flushTextRun()
	if h.hasVisible {
		return hex.EncodeToString(h.visibleHash.Sum(nil))
	}
	if h.hasFallback {
		return "thinking:" + hex.EncodeToString(h.fallbackHash.Sum(nil))
	}
	return ""
}

func (h *claudeAssistantCanonicalHasher) responsesRawSum() string {
	if h.responsesHash == nil {
		return ""
	}
	h.flushResponsesTextRun()
	if h.hasResponsesVisible {
		return hex.EncodeToString(h.responsesHash.Sum(nil))
	}
	if h.hasFallback {
		return "thinking:" + hex.EncodeToString(h.fallbackHash.Sum(nil))
	}
	return ""
}

func (h *claudeAssistantCanonicalHasher) openAISum() string {
	if h.forRequest {
		return ""
	}
	var projected string
	if h.chatTextHasNonSpace || len(h.chatTools) > 0 {
		out := sha256.New()
		if h.chatTextHasNonSpace {
			WriteClaudeContinuityHashField(out, "text", hex.EncodeToString(h.chatTextHash.Sum(nil)))
		}
		for _, tool := range h.chatTools {
			writeClaudeToolBlockTo(out, tool.blockType, tool.id, tool.name, tool.input)
		}
		projected = hex.EncodeToString(out.Sum(nil))
	} else if h.hasFallback {
		projected = "thinking:" + hex.EncodeToString(h.fallbackHash.Sum(nil))
	}
	if projected == "" || projected == h.sum() {
		return ""
	}
	return projected
}

func (h *claudeAssistantCanonicalHasher) responsesSum() string {
	if h.forRequest {
		return ""
	}
	projected := h.responsesRawSum()
	if projected == "" || projected == h.sum() {
		return ""
	}
	return projected
}

func (h *claudeAssistantCanonicalHasher) detailSum() string {
	if h.forRequest && h.format == sdktranslator.FormatOpenAIResponse {
		return h.responsesDetailSum()
	}
	if !h.hasDetail {
		return ""
	}
	return hex.EncodeToString(h.detailHash.Sum(nil))
}

func (h *claudeAssistantCanonicalHasher) responsesDetailSum() string {
	if !h.hasResponsesDetail || h.responsesDetailHash == nil {
		return ""
	}
	return hex.EncodeToString(h.responsesDetailHash.Sum(nil))
}

func (h *claudeAssistantCanonicalHasher) lineageHashes() ClaudeContinuityResponseLineageHashes {
	return ClaudeContinuityResponseLineageHashes{
		ContentHash:         h.sum(),
		OpenAIHash:          h.openAISum(),
		ResponsesHash:       h.responsesSum(),
		DetailHash:          h.detailSum(),
		ResponsesDetailHash: h.responsesDetailSum(),
	}
}

type claudeContinuityStreamBlock struct {
	blockType       string
	text            strings.Builder
	thinking        strings.Builder
	id              string
	name            string
	initialInputRaw string
	partialJSON     strings.Builder
	hasInputDelta   bool
	citations       [][]byte
	extraBlockRaw   []byte
	raw             []byte
	finished        bool
}

// ClaudeAssistantStreamObserver reconstructs indexed content blocks from
// Claude Messages SSE events within a strict memory budget (matching
// ClaudeContentStream) and computes a canonical semantic hash in logical
// index order that matches ClaudeContinuityAssistantContentHash. If an
// unsupported/malformed event sequence or memory overflow occurs, the
// observer abandons matching and releases buffered memory.
type ClaudeAssistantStreamObserver struct {
	clientFormat       sdktranslator.Format
	toolNameReverseMap map[string]string
	blocks             map[int]*claudeContinuityStreamBlock
	directContentRaw   []byte
	bytesUsed          int
	abandoned          bool
	finalized          bool
	cachedHashes       ClaudeContinuityResponseLineageHashes
}

// NewClaudeAssistantStreamObserver creates an index-aware, memory-bounded
// streaming assistant content observer. toolNameReverseMap optionally maps
// upstream OAuth MCP tool aliases back to client-facing tool names.
func NewClaudeAssistantStreamObserver(toolNameReverseMap map[string]string) *ClaudeAssistantStreamObserver {
	return NewClaudeAssistantStreamObserverForFormat(toolNameReverseMap, "")
}

// NewClaudeAssistantStreamObserverForFormat creates a streaming assistant
// content observer whose canonical hash projects assistant content into the
// clientFormat round-trip semantics.
func NewClaudeAssistantStreamObserverForFormat(toolNameReverseMap map[string]string, clientFormat sdktranslator.Format) *ClaudeAssistantStreamObserver {
	return &ClaudeAssistantStreamObserver{
		clientFormat:       clientFormat,
		toolNameReverseMap: toolNameReverseMap,
	}
}

// Abandoned reports whether the observer abandoned content hashing due to
// budget overflow, malformed/unsupported events, or incomplete blocks.
func (o *ClaudeAssistantStreamObserver) Abandoned() bool {
	if o == nil {
		return false
	}
	return o.abandoned
}

func (o *ClaudeAssistantStreamObserver) abandon() {
	o.abandoned = true
	o.blocks = nil
	o.directContentRaw = nil
	o.bytesUsed = 0
}

func (o *ClaudeAssistantStreamObserver) reserveBytes(count int) bool {
	if count < 0 || o.bytesUsed > maxClaudeStreamBytes-count {
		o.abandon()
		return false
	}
	o.bytesUsed += count
	return true
}

func parseClaudeStreamBlockIndex(root ojson.Result) (int, bool) {
	res := root.Get("index")
	if !res.Exists() || res.Type != ojson.Number {
		return 0, false
	}
	raw := strings.TrimSpace(res.Raw)
	if raw == "" {
		return 0, false
	}
	idx, errParse := strconv.Atoi(raw)
	if errParse != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}

func (o *ClaudeAssistantStreamObserver) observeBlockStart(root ojson.Result) {
	index, okIdx := parseClaudeStreamBlockIndex(root)
	cb := root.Get("content_block")
	if !okIdx || !cb.IsObject() || len(o.blocks) >= maxClaudeStreamBlocks {
		o.abandon()
		return
	}
	if _, exists := o.blocks[index]; exists {
		o.abandon()
		return
	}
	blockType := strings.Clone(cb.Get("type").String())
	if blockType == "" {
		o.abandon()
		return
	}
	blk := &claudeContinuityStreamBlock{blockType: blockType}
	switch blockType {
	case "text":
		initText := cb.Get("text").String()
		if !o.reserveBytes(len(initText)) {
			return
		}
		blk.text.WriteString(initText)
		if initCitations := cb.Get("citations"); initCitations.IsArray() {
			for _, c := range initCitations.Array() {
				if !o.reserveBytes(len(c.Raw)) {
					return
				}
				blk.citations = append(blk.citations, bytes.Clone([]byte(c.Raw)))
			}
		}
		if hasClaudeExtraBlockKeys(blockType, cb) {
			if !o.reserveBytes(len(cb.Raw)) {
				return
			}
			blk.extraBlockRaw = bytes.Clone([]byte(cb.Raw))
		}
	case "tool_use", "server_tool_use", "mcp_tool_use":
		blk.id = strings.Clone(cb.Get("id").String())
		blk.name = strings.Clone(cb.Get("name").String())
		initRaw := cb.Get("input").Raw
		if !o.reserveBytes(len(blk.id) + len(blk.name) + len(initRaw)) {
			return
		}
		blk.initialInputRaw = strings.Clone(initRaw)
		if hasClaudeExtraBlockKeys(blockType, cb) {
			if !o.reserveBytes(len(cb.Raw)) {
				return
			}
			blk.extraBlockRaw = bytes.Clone([]byte(cb.Raw))
		}
	case "thinking":
		initThink := cb.Get("thinking").String()
		if !o.reserveBytes(len(initThink)) {
			return
		}
		blk.thinking.WriteString(initThink)
	case "redacted_thinking":
		initData := cb.Get("data").String()
		if !o.reserveBytes(len(initData)) {
			return
		}
		blk.thinking.WriteString(initData)
	default:
		if !o.reserveBytes(len(cb.Raw)) {
			return
		}
		blk.raw = bytes.Clone([]byte(cb.Raw))
	}
	if o.blocks == nil {
		o.blocks = make(map[int]*claudeContinuityStreamBlock)
	}
	o.blocks[index] = blk
}

func (o *ClaudeAssistantStreamObserver) observeBlockDelta(root ojson.Result) {
	index, okIdx := parseClaudeStreamBlockIndex(root)
	blk, okBlk := o.blocks[index]
	if !okIdx || !okBlk || blk.finished {
		o.abandon()
		return
	}
	delta := root.Get("delta")
	switch delta.Get("type").String() {
	case "text_delta":
		if blk.blockType != "text" {
			o.abandon()
			return
		}
		s := delta.Get("text").String()
		if !o.reserveBytes(len(s)) {
			return
		}
		blk.text.WriteString(s)
	case "input_json_delta":
		if blk.blockType != "tool_use" && blk.blockType != "server_tool_use" && blk.blockType != "mcp_tool_use" {
			o.abandon()
			return
		}
		s := delta.Get("partial_json").String()
		if !o.reserveBytes(len(s)) {
			return
		}
		blk.partialJSON.WriteString(s)
		blk.hasInputDelta = true
	case "thinking_delta":
		if blk.blockType != "thinking" {
			o.abandon()
			return
		}
		s := delta.Get("thinking").String()
		if !o.reserveBytes(len(s)) {
			return
		}
		blk.thinking.WriteString(s)
	case "signature_delta":
		if blk.blockType != "thinking" {
			o.abandon()
			return
		}
	case "citations_delta":
		if blk.blockType != "text" {
			o.abandon()
			return
		}
		if cit := delta.Get("citation"); cit.Exists() && cit.Type != ojson.Null {
			if !o.reserveBytes(len(cit.Raw)) {
				return
			}
			blk.citations = append(blk.citations, bytes.Clone([]byte(cit.Raw)))
		}
	default:
		o.abandon()
	}
}

func (o *ClaudeAssistantStreamObserver) observeBlockStop(root ojson.Result) {
	index, okIdx := parseClaudeStreamBlockIndex(root)
	blk, okBlk := o.blocks[index]
	if !okIdx || !okBlk || blk.finished {
		o.abandon()
		return
	}
	blk.finished = true
}

func (o *ClaudeAssistantStreamObserver) observeJSONPayload(payload []byte, hasDataPrefix bool) {
	if o.abandoned {
		return
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	switch root.Get("type").String() {
	case "message_start":
		if content := root.Get("message.content"); content.IsArray() && len(content.Array()) > 0 {
			if !o.reserveBytes(len(content.Raw)) {
				return
			}
			o.directContentRaw = bytes.Clone([]byte(content.Raw))
		}
	case "message":
		if !hasDataPrefix {
			content := root.Get("content")
			if content.Exists() {
				if !o.reserveBytes(len(content.Raw)) {
					return
				}
				o.directContentRaw = bytes.Clone([]byte(content.Raw))
			}
		}
	case "content_block_start":
		o.observeBlockStart(root)
	case "content_block_delta":
		o.observeBlockDelta(root)
	case "content_block_stop":
		o.observeBlockStop(root)
	case "error":
		o.abandon()
	}
}

// ObserveSSEEvent parses one raw SSE event (or fallback raw JSON payload) and
// folds any assistant content blocks into the observer.
func (o *ClaudeAssistantStreamObserver) ObserveSSEEvent(rawEvent []byte) {
	if o == nil || o.finalized || o.abandoned || len(rawEvent) == 0 {
		return
	}
	var dataLines [][]byte
	for _, line := range bytes.Split(rawEvent, []byte("\n")) {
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
		if bytes.HasPrefix(trimmed, []byte("{")) {
			if !ojson.ValidBytes(trimmed) {
				o.abandon()
				return
			}
			o.observeJSONPayload(trimmed, false)
		}
		return
	}
	joined := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
	if !ojson.ValidBytes(joined) {
		o.abandon()
		return
	}
	o.observeJSONPayload(joined, true)
}

// Sum finalizes the indexed blocks in logical index order and returns the
// canonical assistant content hash, or "" when abandoned or empty.
func (o *ClaudeAssistantStreamObserver) Sum() string {
	if o == nil {
		return ""
	}
	if o.finalized {
		if o.abandoned {
			return ""
		}
		switch o.clientFormat {
		case sdktranslator.FormatOpenAI:
			if o.cachedHashes.OpenAIHash != "" {
				return o.cachedHashes.OpenAIHash
			}
		case sdktranslator.FormatOpenAIResponse:
			if o.cachedHashes.ResponsesHash != "" {
				return o.cachedHashes.ResponsesHash
			}
		}
		return o.cachedHashes.ContentHash
	}
	o.finalized = true
	if o.abandoned {
		return ""
	}
	hasher := newClaudeAssistantCanonicalHasherForFormat(o.toolNameReverseMap, "", false)
	if len(o.directContentRaw) > 0 {
		hasher.writeContentResult(util.ParseGJSONBytesNoCopy(o.directContentRaw))
	}
	if len(o.blocks) > 0 {
		indexes := make([]int, 0, len(o.blocks))
		for idx := range o.blocks {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		feedStreamBlocks := func(target *claudeAssistantCanonicalHasher, order []int) bool {
			for _, idx := range order {
				blk := o.blocks[idx]
				if !blk.finished {
					return false
				}
				switch blk.blockType {
				case "text":
					textVal := blk.text.String()
					target.writeText(textVal)
					var citations []ojson.Result
					if len(blk.citations) > 0 {
						citations = make([]ojson.Result, 0, len(blk.citations))
						for _, rawCit := range blk.citations {
							citations = append(citations, util.ParseGJSONBytesNoCopy(rawCit))
						}
					}
					var extraObj ojson.Result
					if len(blk.extraBlockRaw) > 0 {
						extraObj = util.ParseGJSONBytesNoCopy(blk.extraBlockRaw)
					}
					target.writeBlockDetails(blk.blockType, textVal, citations, extraObj)
					target.textOffset += len(textVal)
				case "tool_use", "server_tool_use", "mcp_tool_use":
					inputRaw := strings.TrimSpace(blk.partialJSON.String())
					if inputRaw == "" {
						inputRaw = strings.TrimSpace(blk.initialInputRaw)
					}
					if inputRaw == "" {
						inputRaw = "{}"
					}
					if !ojson.Valid(inputRaw) {
						return false
					}
					target.writeToolBlock(blk.blockType, blk.id, blk.name, ojson.Parse(inputRaw))
					var extraObj ojson.Result
					if len(blk.extraBlockRaw) > 0 {
						extraObj = util.ParseGJSONBytesNoCopy(blk.extraBlockRaw)
					}
					target.writeBlockDetails(blk.blockType, "", nil, extraObj)
					target.visibleIdx++
					if target.responsesHash != nil {
						target.responsesVisibleIdx++
					}
				case "thinking", "redacted_thinking":
					target.writeFallback(blk.thinking.String())
				default:
					target.writeOtherBlock(util.ParseGJSONBytesNoCopy(blk.raw))
				}
			}
			return true
		}
		if !feedStreamBlocks(hasher, indexes) {
			o.abandon()
			return ""
		}
		// Reorder non-adjacent web_search_tool_result blocks right after their
		// matching server_tool_use for the Responses projection.
		if len(indexes) >= 3 && hasher.responsesHash != nil {
			usePosByID := make(map[string]int)
			nextAdjByPos := make(map[int]int)
			attachAfterPos := make(map[int][]int)
			var movedPos map[int]bool
			for pos, idx := range indexes {
				blk := o.blocks[idx]
				switch blk.blockType {
				case "server_tool_use":
					if id := strings.TrimSpace(blk.id); id != "" {
						usePosByID[id] = pos
						nextAdjByPos[pos] = pos + 1
					}
				case "web_search_tool_result":
					id := strings.TrimSpace(ojson.GetBytesNoCopy(blk.raw, "tool_use_id").String())
					if usePos, ok := usePosByID[id]; ok {
						if pos == nextAdjByPos[usePos] {
							nextAdjByPos[usePos] = pos + 1
							continue
						}
						if movedPos == nil {
							movedPos = make(map[int]bool)
						}
						movedPos[pos] = true
						attachAfterPos[usePos] = append(attachAfterPos[usePos], idx)
					}
				}
			}
			if len(movedPos) > 0 {
				reorderedIdx := make([]int, 0, len(indexes))
				for pos, idx := range indexes {
					if movedPos[pos] {
						continue
					}
					reorderedIdx = append(reorderedIdx, idx)
					if attached := attachAfterPos[pos]; len(attached) > 0 {
						reorderedIdx = append(reorderedIdx, attached...)
					}
				}
				respHasher := newClaudeAssistantCanonicalHasherForFormat(o.toolNameReverseMap, sdktranslator.FormatOpenAIResponse, false)
				if len(o.directContentRaw) > 0 {
					respHasher.writeContentResult(util.ParseGJSONBytesNoCopy(o.directContentRaw))
				}
				if feedStreamBlocks(respHasher, reorderedIdx) {
					hasher.copyResponsesProjectionFrom(respHasher)
				}
			}
		}
	}
	o.cachedHashes = hasher.lineageHashes()
	o.blocks = nil
	o.directContentRaw = nil
	o.bytesUsed = 0
	return o.Sum()
}

// LineageHashes returns all format-independent response content and detail
// hashes observed for the completed Claude response stream.
func (o *ClaudeAssistantStreamObserver) LineageHashes() ClaudeContinuityResponseLineageHashes {
	if o == nil {
		return ClaudeContinuityResponseLineageHashes{}
	}
	if !o.finalized {
		_ = o.Sum()
	}
	if o.abandoned {
		return ClaudeContinuityResponseLineageHashes{}
	}
	return o.cachedHashes
}

// DetailSum returns a hash of non-canonical visible response metadata
// (such as text citations and extra tool-use fields) so retries with
// distinct citations or metadata are not deduplicated together.
func (o *ClaudeAssistantStreamObserver) DetailSum() string {
	return o.LineageHashes().DetailHash
}

// ClaudeContinuityAssistantContentHash computes the canonical semantic hash of
// a Claude assistant message content field (string or block array) so it can
// be matched against upstream JSON or SSE responses regardless of text-block
// splitting, cache_control markers, thinking stripping, or JSON key ordering.
func ClaudeContinuityAssistantContentHash(content ojson.Result, toolNameReverseMap map[string]string) string {
	contentHash, _ := ClaudeContinuityAssistantContentHashesForFormat(content, toolNameReverseMap, "")
	return contentHash
}

// ClaudeContinuityAssistantContentHashes computes both the canonical semantic
// content hash and the optional non-canonical metadata detail hash of a Claude
// assistant message content field.
func ClaudeContinuityAssistantContentHashes(content ojson.Result, toolNameReverseMap map[string]string) (contentHash, detailHash string) {
	return ClaudeContinuityAssistantContentHashesForFormat(content, toolNameReverseMap, "")
}

// ClaudeContinuityAssistantContentHashesForFormat computes both the canonical
// semantic content hash (projected into clientFormat round-trip semantics) and
// the optional non-canonical metadata detail hash of a Claude assistant message
// content field.
func ClaudeContinuityAssistantContentHashesForFormat(content ojson.Result, toolNameReverseMap map[string]string, clientFormat sdktranslator.Format) (contentHash, detailHash string) {
	return ClaudeContinuityAssistantContentHashesForFormatWithExtra(content, toolNameReverseMap, clientFormat, "", nil)
}

// ClaudeContinuityAssistantContentHashesForFormatWithExtra computes both the
// canonical semantic content hash and optional detail hash of a request's last
// assistant message, folding droppedChatExtraHash (when non-empty for OpenAI
// Chat) into the request-side extra hash and skipping proxy-synthesized
// web_search_tool_result blocks (even if cache-backfilled) on the Responses
// projection so branches off paused in_progress calls still match the paused turn.
func ClaudeContinuityAssistantContentHashesForFormatWithExtra(
	content ojson.Result,
	toolNameReverseMap map[string]string,
	clientFormat sdktranslator.Format,
	droppedChatExtraHash string,
	synthesizedWebSearchIDs map[string]struct{},
) (contentHash, detailHash string) {
	if !content.Exists() {
		return "", ""
	}
	hasher := newClaudeAssistantCanonicalHasherForFormat(toolNameReverseMap, clientFormat, true)
	hasher.synthesizedWebSearchIDs = synthesizedWebSearchIDs
	hasher.writeContentResult(content)
	if clientFormat == sdktranslator.FormatOpenAI && droppedChatExtraHash != "" && hasher.chatExtraHash != nil {
		WriteClaudeContinuityHashField(hasher.chatExtraHash, "dropped_extra", droppedChatExtraHash)
		hasher.hasChatExtra = true
	}
	return hasher.sum(), hasher.detailSum()
}

// HashClaudeOpenAIChatDroppedAssistantExtras computes a deterministic semantic
// digest over assistant-turn extras recorded directly during OpenAI Chat ->
// Claude request translation.
func HashClaudeOpenAIChatDroppedAssistantExtras(extras []openaichatclaude.DroppedAssistantExtra) string {
	if len(extras) == 0 {
		return ""
	}
	h := sha256.New()
	hasAny := false
	for _, extra := range extras {
		WriteClaudeContinuityHashField(h, "pre_part_offset", strconv.Itoa(extra.PrePartOffset))
		WriteClaudeContinuityHashField(h, "pre_text_offset", strconv.Itoa(extra.PreTextOffset))
		WriteClaudeContinuityHashField(h, "part_offset", strconv.Itoa(extra.PartOffset))
		WriteClaudeContinuityHashField(h, "text_offset", strconv.Itoa(extra.TextOffset))
		if extra.EmittedHere {
			WriteClaudeContinuityHashField(h, "emitted_here", "1")
		} else {
			WriteClaudeContinuityHashField(h, "emitted_here", "0")
		}
		if extra.RefusalRaw != "" {
			WriteClaudeContinuityHashField(h, "msg_refusal", "")
			HashClaudeContentSemantic(h, ojson.Parse(extra.RefusalRaw))
			hasAny = true
		}
		if extra.AudioRaw != "" {
			WriteClaudeContinuityHashField(h, "msg_audio", "")
			HashClaudeContentSemantic(h, ojson.Parse(extra.AudioRaw))
			hasAny = true
		}
		for _, dp := range extra.DroppedParts {
			part := ojson.Parse(dp.Raw)
			WriteClaudeContinuityHashField(h, "dropped_part_offset", strconv.Itoa(dp.BlockOffset))
			WriteClaudeContinuityHashField(h, "dropped_part_text_offset", strconv.Itoa(dp.TextOffset))
			WriteClaudeContinuityHashField(h, "dropped_part", part.Get("type").String())
			HashClaudeContentSemantic(h, part)
			hasAny = true
		}
		for _, dtc := range extra.DroppedToolCalls {
			WriteClaudeContinuityHashField(h, "dropped_tc_offset", strconv.Itoa(dtc.BlockOffset))
			WriteClaudeContinuityHashField(h, "dropped_tc_text_offset", strconv.Itoa(dtc.TextOffset))
			WriteClaudeContinuityHashField(h, "dropped_tool_call", "")
			HashClaudeContentSemantic(h, ojson.Parse(dtc.Raw))
			hasAny = true
		}
	}
	if !hasAny {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SpliceClaudeDeferredWebSearchBlocks reconstructs an earlier assistant
// message's content array by reinserting relocated server_tool_use blocks at
// their recorded SourceBlockOffset positions.
func SpliceClaudeDeferredWebSearchBlocks(content ojson.Result, moves []responsesclaude.DeferredWebSearchMove) ojson.Result {
	if len(moves) == 0 {
		return content
	}
	var origRaw [][]byte
	if content.IsArray() {
		for _, item := range content.Array() {
			origRaw = append(origRaw, []byte(item.Raw))
		}
	} else if content.Type == ojson.String {
		td := ojson.NewDocString(`{"type":"text","text":""}`)
		_ = td.Set("text", content.String())
		origRaw = append(origRaw, td.Bytes())
	}
	byOffset := make(map[int][]responsesclaude.DeferredWebSearchMove)
	var trailing []responsesclaude.DeferredWebSearchMove
	for _, mv := range moves {
		if len(mv.ServerToolUseRaw) == 0 {
			continue
		}
		if mv.SourceBlockOffset < len(origRaw) {
			off := mv.SourceBlockOffset
			if off < 0 {
				off = 0
			}
			byOffset[off] = append(byOffset[off], mv)
		} else {
			trailing = append(trailing, mv)
		}
	}
	sortMoves := func(slice []responsesclaude.DeferredWebSearchMove) {
		sort.SliceStable(slice, func(i, j int) bool {
			if slice[i].SourceBlockOffset != slice[j].SourceBlockOffset {
				return slice[i].SourceBlockOffset < slice[j].SourceBlockOffset
			}
			return slice[i].SourceOrder < slice[j].SourceOrder
		})
	}
	combined := make([][]byte, 0, len(origRaw)+len(moves))
	for j := 0; j < len(origRaw); j++ {
		if bucket := byOffset[j]; len(bucket) > 0 {
			sortMoves(bucket)
			for _, mv := range bucket {
				combined = append(combined, mv.ServerToolUseRaw)
			}
		}
		combined = append(combined, origRaw[j])
	}
	if len(trailing) > 0 {
		sortMoves(trailing)
		for _, mv := range trailing {
			combined = append(combined, mv.ServerToolUseRaw)
		}
	}
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, raw := range combined {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(raw)
	}
	buf.WriteByte(']')
	return ojson.ParseBytes(buf.Bytes())
}

// BuildClaudeSameMessageDeferredCandidates incrementally hashes every valid
// split boundary in [maxSourceOffset..minTargetOffset] for same-message
// reordered deferred searches in O(N) time and returns candidates ordered from
// deepest split (minTargetOffset) down to maxSourceOffset.
func BuildClaudeSameMessageDeferredCandidates(
	baseState []byte,
	blocks []ojson.Result,
	psBlocks []ojson.Result,
	splicedItems []ojson.Result,
	moveCount int,
	sameMsgQueries map[string]string,
	maxSourceOffset int,
	minTargetOffset int,
	clientFormat sdktranslator.Format,
	synthesizedWebSearchIDs map[string]struct{},
	cacheBackfilledWebSearchIDs map[string]struct{},
) []ClaudeContinuityParentCandidate {
	if len(baseState) == 0 || moveCount <= 0 || minTargetOffset < 0 || minTargetOffset >= len(blocks) || maxSourceOffset > minTargetOffset {
		return nil
	}
	prefixHasher := sha256.New()
	unmarshaler, okUnm := prefixHasher.(encoding.BinaryUnmarshaler)
	marshaler, okMar := prefixHasher.(encoding.BinaryMarshaler)
	if !okUnm || !okMar || unmarshaler.UnmarshalBinary(baseState) != nil {
		return nil
	}
	WriteClaudeContinuityHashField(prefixHasher, "role", "assistant")
	_, _ = prefixHasher.Write([]byte("["))
	pureHasher := sha256.New()
	hasPure := false
	flushPureTo := func(dst hash.Hash) {
		if !hasPure {
			return
		}
		// Sum does not mutate pureHasher and runs in O(1) time regardless of run length.
		WriteClaudeContinuityHashField(dst, "pure_text_sha256", hex.EncodeToString(pureHasher.Sum(nil)))
		_, _ = dst.Write([]byte(","))
	}
	var fallbackSkip map[string]struct{}
	if len(cacheBackfilledWebSearchIDs) > 0 && clientFormat == sdktranslator.FormatOpenAIResponse {
		fallbackSkip = MergeClaudeWebSearchIDSets(synthesizedWebSearchIDs, cacheBackfilledWebSearchIDs)
	}
	maxEnd := minTargetOffset + moveCount
	if maxEnd > len(splicedItems) {
		maxEnd = len(splicedItems)
	}
	minEnd := maxSourceOffset + moveCount
	var candidates []ClaudeContinuityParentCandidate
	for k := 0; k < maxEnd; k++ {
		item := splicedItems[k]
		ignore := false
		if item.IsObject() {
			switch item.Get("type").String() {
			case "thinking", "redacted_thinking":
				ignore = true
			}
		}
		if !ignore {
			if textVal, okText := singlePureClaudeTextBlockItem(item); okText {
				if len(textVal) > 0 {
					_, _ = pureHasher.Write([]byte(textVal))
					hasPure = true
				}
			} else {
				if hasPure {
					flushPureTo(prefixHasher)
					pureHasher.Reset()
					hasPure = false
				}
				hashClaudeAssistantHistoryNonTextBlock(prefixHasher, item, synthesizedWebSearchIDs, cacheBackfilledWebSearchIDs)
				_, _ = prefixHasher.Write([]byte(","))
			}
		}
		prefixEnd := k + 1
		if prefixEnd < minEnd {
			continue
		}
		stateSnap, errSnap := marshaler.MarshalBinary()
		if errSnap != nil {
			continue
		}
		finalHasher := sha256.New()
		if finalHasher.(encoding.BinaryUnmarshaler).UnmarshalBinary(stateSnap) != nil {
			continue
		}
		if hasPure {
			flushPureTo(finalHasher)
		}
		_, _ = finalHasher.Write([]byte("]\x00"))
		curSplit := prefixEnd - moveCount
		computeWithSkip := func(skip map[string]struct{}) (string, string) {
			stripped, okStrip := StripClaudeRelocatedServerToolUse(SliceClaudeJSONArray(blocks, curSplit, len(blocks)), sameMsgQueries)
			if !okStrip {
				return "", ""
			}
			sh, sdh := ClaudeContinuityAssistantContentHashesForFormatWithExtra(stripped, nil, clientFormat, "", skip)
			if len(psBlocks) > 0 {
				if sps, okPS := StripClaudeRelocatedServerToolUse(SliceClaudeJSONArray(psBlocks, curSplit, len(psBlocks)), sameMsgQueries); okPS {
					_, sdh = ClaudeContinuityAssistantContentHashesForFormatWithExtra(sps, nil, clientFormat, "", skip)
				}
			}
			return sh, sdh
		}
		cand := ClaudeContinuityParentCandidate{
			ParentRequestHash: hex.EncodeToString(finalHasher.Sum(nil)),
			ComputeSuffix: func() (string, string) {
				return computeWithSkip(synthesizedWebSearchIDs)
			},
		}
		if len(fallbackSkip) > 0 {
			cand.ComputeFallbackSuffix = func() (string, string) {
				return computeWithSkip(fallbackSkip)
			}
		}
		candidates = append(candidates, cand)
	}
	for left, right := 0, len(candidates)-1; left < right; left, right = left+1, right-1 {
		candidates[left], candidates[right] = candidates[right], candidates[left]
	}
	return candidates
}

// SliceClaudeJSONArray returns a parsed JSON array containing items[start:end].
func SliceClaudeJSONArray(items []ojson.Result, start, end int) ojson.Result {
	if start < 0 {
		start = 0
	}
	if end > len(items) {
		end = len(items)
	}
	if start >= end {
		return ojson.Parse("[]")
	}
	return ojson.ParseBytes(joinClaudeRawJSONResultsArray(items[start:end]))
}

// StripClaudeRelocatedServerToolUse removes server_tool_use blocks whose id is
// in relocatedExpectedQueries from an assistant content array, verifying that
// each relocated block's normalized query matches the expected source query.
// Returns (stripped, false) when any expected relocated block is missing or has
// a conflicting query.
func StripClaudeRelocatedServerToolUse(content ojson.Result, relocatedExpectedQueries map[string]string) (ojson.Result, bool) {
	if len(relocatedExpectedQueries) == 0 {
		return content, true
	}
	if !content.IsArray() {
		return content, false
	}
	matched := 0
	var kept []ojson.Result
	for _, item := range content.Array() {
		if item.IsObject() && strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "server_tool_use") {
			id := strings.TrimSpace(item.Get("id").String())
			if wantQuery, okReloc := relocatedExpectedQueries[id]; okReloc {
				gotQuery := strings.TrimSpace(item.Get("input.query").String())
				if gotQuery != wantQuery {
					return ojson.Result{}, false
				}
				matched++
				continue
			}
		}
		kept = append(kept, item)
	}
	if matched != len(relocatedExpectedQueries) {
		return ojson.Result{}, false
	}
	return ojson.ParseBytes(joinClaudeRawJSONResultsArray(kept)), true
}

// HashClaudeAssistantHistoryContentSemanticWithSynthesized hashes an assistant
// history message like HashClaudeAssistantHistoryContentSemantic, replacing any
// proxy-synthesized web_search_tool_result block (whether empty or cache-filled)
// with a stable marker keyed by tool_use_id so branches from paused in_progress
// searches stay cache-independent and never collide with real continuation turns.
func HashClaudeAssistantHistoryContentSemanticWithSynthesized(h io.Writer, value ojson.Result, synthesizedIDs map[string]struct{}) bool {
	return HashClaudeAssistantHistoryContentSemanticWithWebSearch(h, value, synthesizedIDs, nil)
}

// HashClaudeAssistantHistoryContentSemanticWithWebSearch hashes an assistant
// history message while normalizing proxy-synthesized web_search_tool_result
// blocks to a dedicated marker and cache-backfilled web_search_tool_result
// blocks back to their pre-backfill empty content.
func HashClaudeAssistantHistoryContentSemanticWithWebSearch(h io.Writer, value ojson.Result, synthesizedIDs, cacheBackfilledIDs map[string]struct{}) bool {
	if !value.Exists() {
		return false
	}
	if !value.IsArray() {
		return HashClaudeMessageContentSemantic(h, value)
	}
	items := value.Array()
	sawVisible := false
	allPureText := true
	for _, item := range items {
		if item.IsObject() {
			switch item.Get("type").String() {
			case "thinking", "redacted_thinking":
				continue
			}
		}
		sawVisible = true
		if _, okText := singlePureClaudeTextBlockItem(item); !okText {
			allPureText = false
			break
		}
	}
	if !sawVisible {
		return HashClaudeContentSemantic(h, value)
	}
	if allPureText {
		var pureBuf strings.Builder
		for _, item := range items {
			if textVal, okText := singlePureClaudeTextBlockItem(item); okText {
				pureBuf.WriteString(textVal)
			}
		}
		WriteClaudeContinuityHashField(h, "str", pureBuf.String())
		return true
	}
	pureHasher := sha256.New()
	hasPure := false
	flushPure := func() {
		if !hasPure {
			return
		}
		WriteClaudeContinuityHashField(h, "pure_text_sha256", hex.EncodeToString(pureHasher.Sum(nil)))
		_, _ = h.Write([]byte(","))
		pureHasher.Reset()
		hasPure = false
	}
	_, _ = h.Write([]byte("["))
	for _, item := range items {
		if item.IsObject() {
			switch item.Get("type").String() {
			case "thinking", "redacted_thinking":
				continue
			}
		}
		if textVal, okText := singlePureClaudeTextBlockItem(item); okText {
			if len(textVal) > 0 {
				_, _ = pureHasher.Write([]byte(textVal))
				hasPure = true
			}
			continue
		}
		flushPure()
		hashClaudeAssistantHistoryNonTextBlock(h, item, synthesizedIDs, cacheBackfilledIDs)
		_, _ = h.Write([]byte(","))
	}
	flushPure()
	_, _ = h.Write([]byte("]\x00"))
	return true
}

// ClaudeContinuityResponseHashesFromJSON extracts both the canonical assistant
// content hash and the optional non-canonical metadata detail hash from a
// non-streaming Claude Messages JSON response body.
func ClaudeContinuityResponseHashesFromJSON(data []byte, toolNameReverseMap map[string]string) (contentHash, detailHash string) {
	return ClaudeContinuityResponseHashesFromJSONForFormat(data, toolNameReverseMap, "")
}

// ClaudeContinuityResponseHashesFromJSONForFormat extracts both the canonical
// assistant content hash (projected into clientFormat round-trip semantics) and
// the optional non-canonical metadata detail hash from a non-streaming Claude
// Messages JSON response body.
func ClaudeContinuityResponseHashesFromJSONForFormat(data []byte, toolNameReverseMap map[string]string, clientFormat sdktranslator.Format) (contentHash, detailHash string) {
	hashes := ClaudeContinuityResponseLineageHashesFromJSON(data, toolNameReverseMap)
	switch clientFormat {
	case sdktranslator.FormatOpenAI:
		if hashes.OpenAIHash != "" {
			return hashes.OpenAIHash, hashes.DetailHash
		}
	case sdktranslator.FormatOpenAIResponse:
		if hashes.ResponsesHash != "" {
			return hashes.ResponsesHash, hashes.ResponsesDetailHash
		}
		return hashes.ContentHash, hashes.ResponsesDetailHash
	}
	return hashes.ContentHash, hashes.DetailHash
}

// ClaudeContinuityResponseLineageHashesFromJSON extracts all format-independent
// canonical content and detail projections from a JSON Claude Messages response.
func ClaudeContinuityResponseLineageHashesFromJSON(data []byte, toolNameReverseMap map[string]string) ClaudeContinuityResponseLineageHashes {
	if len(data) == 0 {
		return ClaudeContinuityResponseLineageHashes{}
	}
	content := ojson.GetBytesNoCopy(data, "content")
	if !content.Exists() {
		return ClaudeContinuityResponseLineageHashes{}
	}
	hasher := newClaudeAssistantCanonicalHasherForFormat(toolNameReverseMap, "", false)
	hasher.writeContentResult(content)
	return hasher.lineageHashes()
}

// ClaudeContinuityResponseContentHashFromJSON extracts the canonical assistant
// content hash from a non-streaming Claude Messages JSON response body.
func ClaudeContinuityResponseContentHashFromJSON(data []byte, toolNameReverseMap map[string]string) string {
	contentHash, _ := ClaudeContinuityResponseHashesFromJSON(data, toolNameReverseMap)
	return contentHash
}

// ClaudeContinuityResponseHashesFromSSE extracts both the canonical assistant
// content hash and the optional non-canonical metadata detail hash from a
// buffered Claude Messages SSE response stream.
func ClaudeContinuityResponseHashesFromSSE(data []byte, toolNameReverseMap map[string]string) (contentHash, detailHash string) {
	return ClaudeContinuityResponseHashesFromSSEForFormat(data, toolNameReverseMap, "")
}

// ClaudeContinuityResponseHashesFromSSEForFormat extracts both the canonical
// assistant content hash (projected into clientFormat round-trip semantics) and
// the optional non-canonical metadata detail hash from a buffered Claude
// Messages SSE response stream.
func ClaudeContinuityResponseHashesFromSSEForFormat(data []byte, toolNameReverseMap map[string]string, clientFormat sdktranslator.Format) (contentHash, detailHash string) {
	hashes := ClaudeContinuityResponseLineageHashesFromSSE(data, toolNameReverseMap)
	switch clientFormat {
	case sdktranslator.FormatOpenAI:
		if hashes.OpenAIHash != "" {
			return hashes.OpenAIHash, hashes.DetailHash
		}
	case sdktranslator.FormatOpenAIResponse:
		if hashes.ResponsesHash != "" {
			return hashes.ResponsesHash, hashes.ResponsesDetailHash
		}
		return hashes.ContentHash, hashes.ResponsesDetailHash
	}
	return hashes.ContentHash, hashes.DetailHash
}

// ClaudeContinuityResponseLineageHashesFromSSE extracts all format-independent
// canonical content and detail projections from a buffered Claude Messages SSE
// response stream.
func ClaudeContinuityResponseLineageHashesFromSSE(data []byte, toolNameReverseMap map[string]string) ClaudeContinuityResponseLineageHashes {
	if len(data) == 0 {
		return ClaudeContinuityResponseLineageHashes{}
	}
	obs := NewClaudeAssistantStreamObserver(toolNameReverseMap)
	var eventBuf bytes.Buffer
	for _, line := range bytes.Split(data, []byte("\n")) {
		eventBuf.Write(line)
		eventBuf.WriteByte('\n')
		if len(bytes.TrimSpace(line)) == 0 {
			obs.ObserveSSEEvent(eventBuf.Bytes())
			eventBuf.Reset()
		}
	}
	if eventBuf.Len() > 0 {
		obs.ObserveSSEEvent(eventBuf.Bytes())
	}
	return obs.LineageHashes()
}

// ClaudeContinuityResponseContentHashFromSSE extracts the canonical assistant
// content hash from a buffered Claude Messages SSE response stream.
func ClaudeContinuityResponseContentHashFromSSE(data []byte, toolNameReverseMap map[string]string) string {
	contentHash, _ := ClaudeContinuityResponseHashesFromSSE(data, toolNameReverseMap)
	return contentHash
}

// WrapClaudeContinuityStream wraps a Claude Messages SSE body so that
// non-terminal events stream downstream immediately while terminal completion
// events (message_delta with stop_reason and message_stop) are withheld until
// message_stop confirms upstream success and onComplete has atomically
// committed continuity state with the canonical assistant content hash.
func WrapClaudeContinuityStream(body io.Reader, toolNameReverseMap map[string]string, onComplete func(messageID, responseContentHash string)) io.Reader {
	if body == nil || onComplete == nil {
		return body
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, claudeContinuityStreamLineLimit)
	return &claudeContinuityStreamReader{
		scanner:    scanner,
		observer:   NewClaudeAssistantStreamObserver(toolNameReverseMap),
		onComplete: onComplete,
	}
}

type claudeContinuityStreamReader struct {
	scanner    *bufio.Scanner
	observer   *ClaudeAssistantStreamObserver
	onComplete func(messageID, responseContentHash string)
	ready      bytes.Buffer
	pending    bytes.Buffer
	messageID  string
	failed     bool
	committed  bool
	finished   bool
}

func (r *claudeContinuityStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.ready.Len() == 0 {
		if r.finished {
			return 0, io.EOF
		}
		var event bytes.Buffer
		for r.scanner.Scan() {
			line := r.scanner.Bytes()
			event.Write(line)
			event.WriteByte('\n')
			if len(bytes.TrimSpace(line)) == 0 {
				break
			}
		}
		if errScan := r.scanner.Err(); errScan != nil {
			// Never release unconfirmed terminal events or message_stop when a
			// transport/scanner read error occurred on the same read.
			r.pending.Reset()
			r.finished = true
			return 0, errScan
		}
		if event.Len() == 0 {
			// Never release an unconfirmed stop_reason on a truncated stream.
			r.pending.Reset()
			r.finished = true
			return 0, io.EOF
		}
		rawEvent := event.Bytes()
		r.observer.ObserveSSEEvent(rawEvent)
		payload, hasDataPrefix := extractClaudeContinuityEventPayload(rawEvent)
		if len(payload) == 0 {
			if errAppend := r.appendOutputEvent(rawEvent, false); errAppend != nil {
				return 0, errAppend
			}
			continue
		}
		root := util.ParseGJSONBytesNoCopy(payload)
		if _, blocked := clienterror.ClaudePolicyRefusalMessage(payload); blocked {
			r.failed = true
			r.pending.Reset()
		}
		typ := root.Get("type").String()
		switch typ {
		case "message_start":
			if id := strings.TrimSpace(root.Get("message.id").String()); id != "" {
				r.messageID = strings.Clone(id)
			}
			if errAppend := r.appendOutputEvent(rawEvent, false); errAppend != nil {
				return 0, errAppend
			}
		case "message_delta":
			terminal := strings.TrimSpace(root.Get("delta.stop_reason").String()) != ""
			if errAppend := r.appendOutputEvent(rawEvent, terminal && !r.failed); errAppend != nil {
				return 0, errAppend
			}
		case "message_stop":
			if !r.failed && !r.committed && r.messageID != "" {
				r.committed = true
				r.onComplete(r.messageID, r.observer.Sum())
			}
			r.flushPendingAndWrite(rawEvent)
		case "message":
			if !hasDataPrefix && strings.TrimSpace(root.Get("stop_reason").String()) != "" {
				if id := strings.TrimSpace(root.Get("id").String()); id != "" {
					r.messageID = strings.Clone(id)
				}
				if !r.failed && !r.committed && r.messageID != "" {
					r.committed = true
					r.onComplete(r.messageID, r.observer.Sum())
				}
				r.flushPendingAndWrite(rawEvent)
			} else if errAppend := r.appendOutputEvent(rawEvent, false); errAppend != nil {
				return 0, errAppend
			}
		case "error":
			r.failed = true
			// Drop any speculative completion and forward only the error event.
			r.pending.Reset()
			_, _ = r.ready.Write(rawEvent)
		default:
			if errAppend := r.appendOutputEvent(rawEvent, false); errAppend != nil {
				return 0, errAppend
			}
		}
	}
	return r.ready.Read(p)
}

func (r *claudeContinuityStreamReader) appendOutputEvent(rawEvent []byte, holdPending bool) error {
	if holdPending || r.pending.Len() > 0 {
		if r.pending.Len()+len(rawEvent) > claudeContinuityStreamPendingLimit {
			// Never leak unconfirmed terminal completion events if upstream emits
			// oversized payloads between stop_reason and message_stop.
			r.pending.Reset()
			r.finished = true
			return errors.New("Claude continuity stream completion exceeds buffer limit")
		}
		_, _ = r.pending.Write(rawEvent)
		return nil
	}
	_, _ = r.ready.Write(rawEvent)
	return nil
}

func (r *claudeContinuityStreamReader) flushPendingAndWrite(rawEvent []byte) {
	if r.pending.Len() > 0 {
		_, _ = r.ready.Write(r.pending.Bytes())
		r.pending.Reset()
	}
	_, _ = r.ready.Write(rawEvent)
}

func extractClaudeContinuityEventPayload(rawEvent []byte) ([]byte, bool) {
	var dataLines [][]byte
	for _, line := range bytes.Split(rawEvent, []byte("\n")) {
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
		if bytes.HasPrefix(trimmed, []byte("{")) && ojson.ValidBytes(trimmed) {
			return trimmed, false
		}
		return nil, false
	}
	joined := bytes.TrimSpace(bytes.Join(dataLines, []byte("\n")))
	if !ojson.ValidBytes(joined) {
		return nil, true
	}
	return joined, true
}
