package helps

import (
	"bufio"
	"bytes"
	"crypto/sha256"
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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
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
	if !value.Exists() {
		return false
	}
	if !value.IsArray() {
		return HashClaudeMessageContentSemantic(h, value)
	}
	items := value.Array()
	nonThinking := make([]ojson.Result, 0, len(items))
	for _, item := range items {
		if item.IsObject() {
			switch item.Get("type").String() {
			case "thinking", "redacted_thinking":
				continue
			}
		}
		nonThinking = append(nonThinking, item)
	}
	if len(nonThinking) == 0 {
		return HashClaudeContentSemantic(h, value)
	}
	if len(nonThinking) == 1 {
		if text, okText := singlePureClaudeTextBlockItem(nonThinking[0]); okText {
			WriteClaudeContinuityHashField(h, "str", text)
			return true
		}
	}
	_, _ = h.Write([]byte("["))
	for _, item := range nonThinking {
		HashClaudeContentSemantic(h, item)
		_, _ = h.Write([]byte(","))
	}
	_, _ = h.Write([]byte("]\x00"))
	return true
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

type claudeAssistantCanonicalHasher struct {
	visibleHash        hash.Hash
	textHash           hash.Hash
	fallbackHash       hash.Hash
	detailHash         hash.Hash
	hasVisible         bool
	inTextRun          bool
	hasFallback        bool
	hasDetail          bool
	visibleIdx         int
	textOffset         int
	toolNameReverseMap map[string]string
}

func newClaudeAssistantCanonicalHasher(toolNameReverseMap map[string]string) *claudeAssistantCanonicalHasher {
	return &claudeAssistantCanonicalHasher{
		visibleHash:        sha256.New(),
		textHash:           sha256.New(),
		fallbackHash:       sha256.New(),
		detailHash:         sha256.New(),
		toolNameReverseMap: toolNameReverseMap,
	}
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

func (h *claudeAssistantCanonicalHasher) writeText(text string) {
	if text == "" {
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
}

func (h *claudeAssistantCanonicalHasher) writeFallback(text string) {
	if text == "" {
		return
	}
	_, _ = h.fallbackHash.Write([]byte(text))
	h.hasFallback = true
}

func (h *claudeAssistantCanonicalHasher) writeToolBlock(blockType, id, name string, input ojson.Result) {
	h.flushTextRun()
	if len(h.toolNameReverseMap) > 0 {
		if orig, okOrig := h.toolNameReverseMap[name]; okOrig && orig != "" {
			name = orig
		}
	}
	WriteClaudeContinuityHashField(h.visibleHash, "tool_type", blockType)
	WriteClaudeContinuityHashField(h.visibleHash, "tool_id", id)
	WriteClaudeContinuityHashField(h.visibleHash, "tool_name", name)
	if !input.Exists() || input.Type == ojson.Null {
		input = ojson.Parse("{}")
	}
	HashClaudeContentSemantic(h.visibleHash, input)
	h.hasVisible = true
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
		h.flushTextRun()
		if HashClaudeContentSemantic(h.visibleHash, content) {
			h.hasVisible = true
		}
		return
	}
	content.ForEach(func(_, block ojson.Result) bool {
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
			h.visibleIdx++
		case "tool_use", "server_tool_use", "mcp_tool_use":
			h.writeToolBlock(blockType, block.Get("id").String(), block.Get("name").String(), block.Get("input"))
			h.writeBlockDetails(blockType, "", nil, block)
			h.visibleIdx++
		case "thinking":
			h.writeFallback(block.Get("thinking").String())
		case "redacted_thinking":
			h.writeFallback(block.Get("data").String())
		default:
			h.flushTextRun()
			if HashClaudeContentSemantic(h.visibleHash, block) {
				h.hasVisible = true
			}
			h.visibleIdx++
		}
		return true
	})
}

func (h *claudeAssistantCanonicalHasher) sum() string {
	h.flushTextRun()
	if h.hasVisible {
		return hex.EncodeToString(h.visibleHash.Sum(nil))
	}
	if h.hasFallback {
		return "thinking:" + hex.EncodeToString(h.fallbackHash.Sum(nil))
	}
	return ""
}

func (h *claudeAssistantCanonicalHasher) detailSum() string {
	if !h.hasDetail {
		return ""
	}
	return hex.EncodeToString(h.detailHash.Sum(nil))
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
	toolNameReverseMap map[string]string
	blocks             map[int]*claudeContinuityStreamBlock
	directContentRaw   []byte
	bytesUsed          int
	abandoned          bool
	finalized          bool
	cachedSum          string
	cachedDetailSum    string
}

// NewClaudeAssistantStreamObserver creates an index-aware, memory-bounded
// streaming assistant content observer. toolNameReverseMap optionally maps
// upstream OAuth MCP tool aliases back to client-facing tool names.
func NewClaudeAssistantStreamObserver(toolNameReverseMap map[string]string) *ClaudeAssistantStreamObserver {
	return &ClaudeAssistantStreamObserver{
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
		return o.cachedSum
	}
	o.finalized = true
	if o.abandoned {
		return ""
	}
	hasher := newClaudeAssistantCanonicalHasher(o.toolNameReverseMap)
	if len(o.directContentRaw) > 0 {
		hasher.writeContentResult(util.ParseGJSONBytesNoCopy(o.directContentRaw))
	}
	if len(o.blocks) > 0 {
		indexes := make([]int, 0, len(o.blocks))
		for idx := range o.blocks {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		for _, idx := range indexes {
			blk := o.blocks[idx]
			if !blk.finished {
				o.abandon()
				return ""
			}
			switch blk.blockType {
			case "text":
				textVal := blk.text.String()
				hasher.writeText(textVal)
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
				hasher.writeBlockDetails(blk.blockType, textVal, citations, extraObj)
				hasher.textOffset += len(textVal)
				hasher.visibleIdx++
			case "tool_use", "server_tool_use", "mcp_tool_use":
				inputRaw := strings.TrimSpace(blk.partialJSON.String())
				if inputRaw == "" {
					inputRaw = strings.TrimSpace(blk.initialInputRaw)
				}
				if inputRaw == "" {
					inputRaw = "{}"
				}
				if !ojson.Valid(inputRaw) {
					o.abandon()
					return ""
				}
				hasher.writeToolBlock(blk.blockType, blk.id, blk.name, ojson.Parse(inputRaw))
				var extraObj ojson.Result
				if len(blk.extraBlockRaw) > 0 {
					extraObj = util.ParseGJSONBytesNoCopy(blk.extraBlockRaw)
				}
				hasher.writeBlockDetails(blk.blockType, "", nil, extraObj)
				hasher.visibleIdx++
			case "thinking", "redacted_thinking":
				hasher.writeFallback(blk.thinking.String())
			default:
				hasher.flushTextRun()
				if HashClaudeContentSemantic(hasher.visibleHash, util.ParseGJSONBytesNoCopy(blk.raw)) {
					hasher.hasVisible = true
				}
				hasher.visibleIdx++
			}
		}
	}
	o.cachedSum = hasher.sum()
	o.cachedDetailSum = hasher.detailSum()
	o.blocks = nil
	o.directContentRaw = nil
	o.bytesUsed = 0
	return o.cachedSum
}

// DetailSum returns a hash of non-canonical visible response metadata
// (such as text citations and extra tool-use fields) so retries with
// distinct citations or metadata are not deduplicated together.
func (o *ClaudeAssistantStreamObserver) DetailSum() string {
	if o == nil {
		return ""
	}
	if !o.finalized {
		_ = o.Sum()
	}
	if o.abandoned {
		return ""
	}
	return o.cachedDetailSum
}

// ClaudeContinuityAssistantContentHash computes the canonical semantic hash of
// a Claude assistant message content field (string or block array) so it can
// be matched against upstream JSON or SSE responses regardless of text-block
// splitting, cache_control markers, thinking stripping, or JSON key ordering.
func ClaudeContinuityAssistantContentHash(content ojson.Result, toolNameReverseMap map[string]string) string {
	if !content.Exists() {
		return ""
	}
	hasher := newClaudeAssistantCanonicalHasher(toolNameReverseMap)
	hasher.writeContentResult(content)
	return hasher.sum()
}

// ClaudeContinuityResponseHashesFromJSON extracts both the canonical assistant
// content hash and the optional non-canonical metadata detail hash from a
// non-streaming Claude Messages JSON response body.
func ClaudeContinuityResponseHashesFromJSON(data []byte, toolNameReverseMap map[string]string) (contentHash, detailHash string) {
	if len(data) == 0 {
		return "", ""
	}
	content := ojson.GetBytesNoCopy(data, "content")
	if !content.Exists() {
		return "", ""
	}
	hasher := newClaudeAssistantCanonicalHasher(toolNameReverseMap)
	hasher.writeContentResult(content)
	return hasher.sum(), hasher.detailSum()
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
	if len(data) == 0 {
		return "", ""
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
	return obs.Sum(), obs.DetailSum()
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
