package helps

import (
	"bytes"
	"context"
	"fmt"
	"hash/maphash"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
	"github.com/tiktoken-go/tokenizer"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

var (
	claudeInputTokenizerOnce  sync.Once
	claudeInputTokenizerCodec tokenizer.Codec
	claudeInputTokenizerErr   error
	claudeInputTokenCounts    = &claudeInputTokenCache{
		seed:    maphash.MakeSeed(),
		entries: make(map[claudeInputTokenCacheKey]int),
	}
)

const (
	claudeInputTokenGroupMinBytes   = 512
	claudeInputTokenCacheMaxEntries = 1 << 17
)

// claudeInputTokenCache memoizes O200kBase counts of segment groups so repeated
// conversation history is tokenized once. It must only be used with O200kBase:
// group boundaries rely on its split pattern.
type claudeInputTokenCache struct {
	seed    maphash.Seed
	mu      sync.Mutex
	entries map[claudeInputTokenCacheKey]int
}

type claudeInputTokenCacheKey struct {
	hash uint64
	size int
}

// ClaudeInputTokenState tracks the one-time input token update for a translated Claude stream.
type ClaudeInputTokenState struct {
	upstreamFormat  sdktranslator.Format
	responseFormat  sdktranslator.Format
	originalRequest []byte
	codec           tokenizer.Codec
	handled         bool
}

// NewClaudeInputTokenState creates request-scoped state for translated Claude input token usage.
func NewClaudeInputTokenState(sourceFormat, upstreamFormat, responseFormat sdktranslator.Format, originalRequest []byte) *ClaudeInputTokenState {
	enabled := sourceFormat == sdktranslator.FormatClaude &&
		upstreamFormat != sdktranslator.FormatClaude &&
		responseFormat == sdktranslator.FormatClaude
	if !enabled {
		originalRequest = nil
	}
	return &ClaudeInputTokenState{
		upstreamFormat:  upstreamFormat,
		responseFormat:  responseFormat,
		originalRequest: originalRequest,
		handled:         !enabled,
	}
}

// TranslateStreamWithClaudeInputTokens translates a stream chunk and estimates Claude message_start input usage once.
func TranslateStreamWithClaudeInputTokens(
	ctx context.Context,
	upstreamFormat, responseFormat sdktranslator.Format,
	model string,
	originalRequestRawJSON, requestRawJSON, rawJSON []byte,
	param *any,
	state *ClaudeInputTokenState,
) [][]byte {
	chunks := sdktranslator.TranslateStream(
		ctx,
		upstreamFormat,
		responseFormat,
		model,
		originalRequestRawJSON,
		requestRawJSON,
		rawJSON,
		param,
	)
	return state.FinalizeTranslatedUsage(ctx, responseFormat, chunks, param)
}

// FinalizeTranslatedUsage adds protocol usage details to native or provider-local translations.
func (state *ClaudeInputTokenState) FinalizeTranslatedUsage(ctx context.Context, responseFormat sdktranslator.Format, chunks [][]byte, param *any) [][]byte {
	if param != nil && ApplyPatchTranslationError(*param) != nil {
		return chunks
	}
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		for i, chunk := range chunks {
			chunks[i] = EnsureResponsesUsageDetails(chunk)
		}
	}
	if state == nil {
		return chunks
	}
	return state.apply(ctx, chunks)
}

func claudeInputTokenizer() (tokenizer.Codec, error) {
	claudeInputTokenizerOnce.Do(func() {
		claudeInputTokenizerCodec, claudeInputTokenizerErr = tokenizer.Get(tokenizer.O200kBase)
	})
	return claudeInputTokenizerCodec, claudeInputTokenizerErr
}

// CountClaudeInputTokens estimates tokens for a Claude request with the O200kBase tokenizer.
func CountClaudeInputTokens(payload []byte) (int64, error) {
	enc, err := claudeInputTokenizer()
	if err != nil {
		return 0, fmt.Errorf("initialize O200kBase tokenizer: %w", err)
	}
	count, err := countClaudeInputTokens(enc, claudeInputTokenCounts, payload)
	if err != nil {
		return 0, fmt.Errorf("count Claude input tokens: %w", err)
	}
	return count, nil
}

func countClaudeInputTokens(enc tokenizer.Codec, cache *claudeInputTokenCache, payload []byte) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	segments, err := collectClaudeInputTokenSegments(payload)
	if err != nil {
		return 0, err
	}
	if len(segments) == 0 {
		return 0, nil
	}
	if cache == nil {
		count, errCount := enc.Count(strings.Join(segments, "\n"))
		if errCount != nil {
			return 0, errCount
		}
		return int64(count), nil
	}

	// Splitting the joined text at a safe boundary yields the same O200kBase
	// tokens, so the sum of group counts equals the joined count exactly.
	total, start, size := 0, 0, 0
	var group strings.Builder
	for i := range segments {
		size += len(segments[i]) + 1
		last := i == len(segments)-1
		if !last && (size < claudeInputTokenGroupMinBytes || !claudeInputTokenSafeSplit(segments[i+1])) {
			continue
		}
		group.Reset()
		group.Grow(size)
		for _, segment := range segments[start : i+1] {
			group.WriteString(segment)
			group.WriteByte('\n')
		}
		text := group.String()
		if last {
			text = text[:len(text)-1]
		}
		count, errCount := cache.count(enc, text)
		if errCount != nil {
			return 0, errCount
		}
		total += count
		start, size = i+1, 0
	}
	return int64(total), nil
}

// claudeInputTokenSafeSplit reports whether no O200kBase match can span the
// joining newline before next. appendClaudeTokenString trims every segment, so
// only a punctuation run absorbing "\n/" can span it; other uncommon runes are
// rejected conservatively.
func claudeInputTokenSafeSplit(next string) bool {
	r, _ := utf8.DecodeRuneInString(next)
	return r != '/' && (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r))
}

func (cache *claudeInputTokenCache) count(enc tokenizer.Codec, text string) (int, error) {
	key := claudeInputTokenCacheKey{hash: maphash.String(cache.seed, text), size: len(text)}
	cache.mu.Lock()
	count, ok := cache.entries[key]
	cache.mu.Unlock()
	if ok {
		return count, nil
	}
	count, err := enc.Count(text)
	if err != nil {
		return 0, err
	}
	cache.mu.Lock()
	if len(cache.entries) >= claudeInputTokenCacheMaxEntries {
		clear(cache.entries)
	}
	cache.entries[key] = count
	cache.mu.Unlock()
	return count, nil
}

func collectClaudeInputTokenSegments(payload []byte) ([]string, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil, nil
	}
	if !ojson.ValidBytes(payload) {
		return nil, fmt.Errorf("invalid Claude request JSON")
	}

	root := util.ParseGJSONBytesNoCopy(payload)
	segments := make([]string, 0, 32)
	collectClaudeSystemTokenSegments(root.Get("system"), &segments)
	collectClaudeMessageTokenSegments(root.Get("messages"), &segments)
	collectClaudeToolTokenSegments(root.Get("tools"), &segments)
	collectClaudeToolChoiceTokenSegments(root.Get("tool_choice"), &segments)
	collectClaudeOutputConfigTokenSegments(root.Get("output_config"), &segments)
	return segments, nil
}

func collectClaudeSystemTokenSegments(system ojson.Result, segments *[]string) {
	if system.Type == ojson.String {
		appendClaudeTokenString(segments, system.String())
		return
	}
	if !system.IsArray() {
		return
	}
	system.ForEach(func(_, part ojson.Result) bool {
		if part.Type == ojson.String {
			appendClaudeTokenString(segments, part.String())
		} else if part.Get("type").String() == "text" {
			appendClaudeTokenString(segments, part.Get("text").String())
		}
		return true
	})
}

func collectClaudeMessageTokenSegments(messages ojson.Result, segments *[]string) {
	if !messages.IsArray() {
		return
	}
	messages.ForEach(func(_, message ojson.Result) bool {
		appendClaudeTokenString(segments, message.Get("role").String())
		collectClaudeContentTokenSegments(message.Get("content"), segments)
		return true
	})
}

func collectClaudeContentTokenSegments(content ojson.Result, segments *[]string) {
	if !content.Exists() {
		return
	}
	if content.Type == ojson.String {
		appendClaudeTokenString(segments, content.String())
		return
	}
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			collectClaudeContentTokenSegments(part, segments)
			return true
		})
		return
	}
	if !content.IsObject() {
		return
	}

	switch content.Get("type").String() {
	case "text":
		appendClaudeTokenString(segments, content.Get("text").String())
	case "thinking":
		appendClaudeTokenString(segments, content.Get("thinking").String())
	case "document":
		collectClaudeDocumentTokenSegments(content, segments)
	case "tool_use", "server_tool_use", "mcp_tool_use":
		appendClaudeTokenString(segments, content.Get("id").String())
		appendClaudeTokenString(segments, content.Get("name").String())
		appendClaudeTokenJSON(segments, content.Get("input"))
	case "tool_result", "mcp_tool_result", "web_search_tool_result", "web_fetch_tool_result", "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result":
		appendClaudeTokenString(segments, content.Get("tool_use_id").String())
		appendClaudeTokenString(segments, content.Get("tool_call_id").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_search_result", "search_result":
		if source := content.Get("source"); source.Type == ojson.String {
			appendClaudeTokenString(segments, source.String())
		}
		appendClaudeTokenString(segments, content.Get("title").String())
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("page_age").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "web_fetch_result":
		appendClaudeTokenString(segments, content.Get("url").String())
		appendClaudeTokenString(segments, content.Get("retrieved_at").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
	case "code_execution_result", "bash_code_execution_result", "text_editor_code_execution_result":
		appendClaudeTokenString(segments, content.Get("stdout").String())
		appendClaudeTokenString(segments, content.Get("stderr").String())
		appendClaudeTokenString(segments, content.Get("return_code").String())
		collectClaudeContentTokenSegments(content.Get("content"), segments)
		collectClaudeContentTokenSegments(content.Get("output"), segments)
	case "tool_reference":
		appendClaudeTokenString(segments, content.Get("tool_name").String())
	case "image", "input_audio", "audio", "video", "redacted_thinking":
		return
	case "":
		appendClaudeTokenJSON(segments, content)
	default:
		appendClaudeTokenString(segments, content.Get("text").String())
	}
}

func collectClaudeDocumentTokenSegments(document ojson.Result, segments *[]string) {
	source := document.Get("source")
	if source.Get("type").String() != "text" {
		return
	}
	appendClaudeTokenString(segments, document.Get("title").String())
	appendClaudeTokenString(segments, document.Get("context").String())
	appendClaudeTokenString(segments, source.Get("data").String())
	appendClaudeTokenString(segments, source.Get("content").String())
}

func collectClaudeToolTokenSegments(tools ojson.Result, segments *[]string) {
	if !tools.IsArray() {
		return
	}
	tools.ForEach(func(_, tool ojson.Result) bool {
		appendClaudeTokenString(segments, tool.Get("type").String())
		appendClaudeTokenString(segments, tool.Get("name").String())
		appendClaudeTokenString(segments, tool.Get("description").String())
		appendClaudeTokenJSON(segments, tool.Get("input_schema"))
		return true
	})
}

func collectClaudeToolChoiceTokenSegments(toolChoice ojson.Result, segments *[]string) {
	if !toolChoice.Exists() {
		return
	}
	if toolChoice.Type == ojson.String {
		appendClaudeTokenString(segments, toolChoice.String())
		return
	}
	appendClaudeTokenString(segments, toolChoice.Get("type").String())
	appendClaudeTokenString(segments, toolChoice.Get("name").String())
}

func collectClaudeOutputConfigTokenSegments(outputConfig ojson.Result, segments *[]string) {
	if !outputConfig.IsObject() {
		return
	}
	format := outputConfig.Get("format")
	if !format.IsObject() {
		return
	}
	appendClaudeTokenString(segments, format.Get("type").String())
	appendClaudeTokenJSON(segments, format.Get("schema"))
}

func appendClaudeTokenString(segments *[]string, value string) {
	if segments == nil {
		return
	}
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		*segments = append(*segments, trimmed)
	}
}

func appendClaudeTokenJSON(segments *[]string, value ojson.Result) {
	if !value.Exists() {
		return
	}
	if value.Type == ojson.String {
		appendClaudeTokenString(segments, value.String())
		return
	}
	raw := strings.TrimSpace(value.Raw)
	if raw == "" {
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err == nil {
		appendClaudeTokenString(segments, compact.String())
		return
	}
	appendClaudeTokenString(segments, raw)
}

func (state *ClaudeInputTokenState) apply(ctx context.Context, chunks [][]byte) [][]byte {
	if state == nil || state.handled {
		return chunks
	}
	for i := range chunks {
		updated, found := state.applyChunk(ctx, chunks[i])
		if !found {
			continue
		}
		state.handled = true
		state.originalRequest = nil
		chunks[i] = updated
		break
	}
	return chunks
}

func (state *ClaudeInputTokenState) applyChunk(ctx context.Context, chunk []byte) ([]byte, bool) {
	for lineStart := 0; lineStart < len(chunk); {
		lineEnd := bytes.IndexByte(chunk[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(chunk)
		} else {
			lineEnd += lineStart
		}

		contentEnd := lineEnd
		if contentEnd > lineStart && chunk[contentEnd-1] == '\r' {
			contentEnd--
		}
		line := chunk[lineStart:contentEnd]
		trimmedLeft := bytes.TrimLeft(line, " \t")
		if bytes.HasPrefix(trimmedLeft, []byte("data:")) {
			payloadOffset := len(line) - len(trimmedLeft) + len("data:")
			for payloadOffset < len(line) && (line[payloadOffset] == ' ' || line[payloadOffset] == '\t') {
				payloadOffset++
			}
			payloadEnd := len(line)
			for payloadEnd > payloadOffset && (line[payloadEnd-1] == ' ' || line[payloadEnd-1] == '\t') {
				payloadEnd--
			}
			payload := line[payloadOffset:payloadEnd]
			if ojson.GetBytesNoCopy(payload, "type").String() == "message_start" {
				inputTokens := ojson.GetBytesNoCopy(payload, "message.usage.input_tokens")
				if inputTokens.Exists() && inputTokens.Int() != 0 {
					return chunk, true
				}
				count, err := state.estimate()
				if err != nil {
					state.logEstimateError(ctx, err)
					return chunk, true
				}
				if count == 0 {
					return chunk, true
				}
				updatedPayload, errSet := ojson.SetBytes(payload, "message.usage.input_tokens", count)
				if errSet != nil {
					state.logEstimateError(ctx, fmt.Errorf("set message_start usage: %w", errSet))
					return chunk, true
				}
				payloadStart := lineStart + payloadOffset
				payloadStop := lineStart + payloadEnd
				updated := make([]byte, 0, len(chunk)+len(updatedPayload)-len(payload))
				updated = append(updated, chunk[:payloadStart]...)
				updated = append(updated, updatedPayload...)
				updated = append(updated, chunk[payloadStop:]...)
				return updated, true
			}
		}

		if lineEnd == len(chunk) {
			break
		}
		lineStart = lineEnd + 1
	}
	return chunk, false
}

func (state *ClaudeInputTokenState) estimate() (int64, error) {
	enc := state.codec
	var cache *claudeInputTokenCache
	if enc == nil {
		var err error
		enc, err = claudeInputTokenizer()
		if err != nil {
			return 0, fmt.Errorf("initialize O200kBase tokenizer: %w", err)
		}
		cache = claudeInputTokenCounts
	}
	count, err := countClaudeInputTokens(enc, cache, state.originalRequest)
	if err != nil {
		return 0, fmt.Errorf("count Claude input tokens: %w", err)
	}
	return count, nil
}

func (state *ClaudeInputTokenState) logEstimateError(ctx context.Context, err error) {
	LogWithRequestID(ctx).WithFields(log.Fields{
		"upstream_format": state.upstreamFormat.String(),
		"response_format": state.responseFormat.String(),
	}).WithError(err).Warn("failed to estimate Claude input tokens")
}
