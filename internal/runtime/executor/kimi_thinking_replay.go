package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

type kimiThinkingReplayScope struct {
	modelFamily   string
	sessionKey    string
	snapshot      internalcache.KimiThinkingReplaySnapshot
	cacheReady    bool
	replayApplied bool
}

func (s kimiThinkingReplayScope) valid() bool {
	return strings.TrimSpace(s.modelFamily) != "" && strings.TrimSpace(s.sessionKey) != ""
}

func kimiThinkingReplayModelFamily(model string) string {
	baseModel := thinking.ParseSuffix(strings.TrimSpace(model)).ModelName
	normalized := normalizeKimiUpstreamModel(baseModel)
	switch normalized {
	case "k3", "k3-256k":
		return "k3"
	case "k3.1-pro", "k3.1-pro-highspeed":
		return "k3.1-pro"
	default:
		return normalized
	}
}

func kimiThinkingReplayScopeFromRequest(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) kimiThinkingReplayScope {
	sessionKey := codexReasoningReplaySessionKey(ctx, sdktranslator.FormatClaude, req, opts, req.Payload)
	sessionKey = xaiReasoningReplayIsolateSessionKey(ctx, sessionKey)
	return kimiThinkingReplayScope{
		modelFamily: kimiThinkingReplayModelFamily(req.Model),
		sessionKey:  sessionKey,
	}
}

func prepareKimiThinkingReplayRequest(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Request, kimiThinkingReplayScope) {
	scope := kimiThinkingReplayScopeFromRequest(ctx, req, opts)
	if !scope.valid() {
		return req, scope
	}
	content, snapshot, found, errGet := internalcache.GetKimiThinkingReplayWithSnapshotRequired(ctx, scope.modelFamily, scope.sessionKey)
	scope.snapshot = snapshot
	scope.cacheReady = errGet == nil
	if errGet != nil {
		log.Warnf("kimi thinking replay cache read failed: %v", errGet)
		return req, scope
	}
	if !found {
		return req, scope
	}
	updated, restored := restoreKimiThinkingReplayContent(req.Payload, content)
	if restored {
		req.Payload = updated
		scope.replayApplied = true
	}
	return req, scope
}

func prepareKimiThinkingReplayRequestDoc(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, doc *ojson.Doc) kimiThinkingReplayScope {
	scope := kimiThinkingReplayScopeFromRequest(ctx, req, opts)
	if !scope.valid() || doc == nil {
		return scope
	}
	content, snapshot, found, errGet := internalcache.GetKimiThinkingReplayWithSnapshotRequired(ctx, scope.modelFamily, scope.sessionKey)
	scope.snapshot = snapshot
	scope.cacheReady = errGet == nil
	if errGet != nil {
		log.Warnf("kimi thinking replay cache read failed: %v", errGet)
		return scope
	}
	if !found {
		return scope
	}
	if restoreKimiThinkingReplayContentDoc(doc, content) {
		scope.replayApplied = true
	}
	return scope
}

func cacheKimiThinkingReplayResponse(ctx context.Context, scope kimiThinkingReplayScope, response []byte) {
	if !scope.valid() || !scope.cacheReady {
		return
	}
	content := ojson.GetBytesNoCopy(response, "content")
	if !content.IsArray() {
		return
	}
	cacheKimiThinkingReplayContent(ctx, scope, []byte(content.Raw))
}

func cacheKimiThinkingReplayContent(ctx context.Context, scope kimiThinkingReplayScope, content []byte) {
	if !scope.valid() || !scope.cacheReady {
		return
	}
	if kimiThinkingReplayContentIsReplayable(content) {
		if _, errReplace := internalcache.ReplaceKimiThinkingReplayIfUnchanged(ctx, scope.modelFamily, scope.sessionKey, scope.snapshot, content); errReplace != nil {
			log.Warnf("kimi thinking replay cache replace failed: %v", errReplace)
		}
		return
	}
	clearKimiThinkingReplayContent(ctx, scope)
}

func shouldClearKimiThinkingReplayAfterError(err error) bool {
	if err == nil {
		return false
	}
	var upstreamStatus statusErr
	if !errors.As(err, &upstreamStatus) {
		return false
	}
	statusCode := upstreamStatus.StatusCode()
	return statusCode == 400 || statusCode == 422
}

func clearKimiThinkingReplayContent(ctx context.Context, scope kimiThinkingReplayScope) {
	if !scope.valid() || !scope.cacheReady {
		return
	}
	if _, errDelete := internalcache.DeleteKimiThinkingReplayIfUnchanged(ctx, scope.modelFamily, scope.sessionKey, scope.snapshot); errDelete != nil {
		log.Warnf("kimi thinking replay cache delete failed: %v", errDelete)
	}
}

func kimiThinkingReplayContentIsReplayable(content []byte) bool {
	root := util.ParseGJSONBytesNoCopy(content)
	if !root.IsArray() {
		return false
	}
	hasSignedThinking := false
	hasToolUse := false
	for _, part := range root.Array() {
		switch strings.TrimSpace(part.Get("type").String()) {
		case "thinking":
			if strings.TrimSpace(part.Get("signature").String()) != "" {
				hasSignedThinking = true
			}
		case "tool_use":
			if strings.TrimSpace(part.Get("id").String()) != "" {
				hasToolUse = true
			}
		}
	}
	return hasSignedThinking && hasToolUse
}

func restoreKimiThinkingReplayContent(body, cachedContent []byte) ([]byte, bool) {
	doc := ojson.NewDoc(body)
	if !restoreKimiThinkingReplayContentDoc(doc, cachedContent) {
		return body, false
	}
	return doc.Bytes(), true
}

func restoreKimiThinkingReplayContentDoc(doc *ojson.Doc, cachedContent []byte) bool {
	if doc == nil {
		return false
	}
	cachedParts, cachedOK := kimiNonThinkingContentParts(util.ParseGJSONBytesNoCopy(cachedContent))
	if !cachedOK {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	messageItems := messages.Array()
	for index := len(messageItems) - 1; index >= 0; index-- {
		message := messageItems[index]
		if !strings.EqualFold(strings.TrimSpace(message.Get("role").String()), "assistant") {
			continue
		}
		currentContent := message.Get("content")
		if kimiJSONEqual([]byte(currentContent.Raw), cachedContent) {
			return false
		}
		if kimiContentHasThinking(currentContent) {
			continue
		}
		currentParts, currentOK := kimiNonThinkingContentParts(currentContent)
		if !currentOK || !kimiCanonicalPartsEqual(currentParts, cachedParts) {
			continue
		}
		return doc.SetRawBytes(fmt.Sprintf("messages.%d.content", index), cachedContent) == nil
	}
	return false
}

func kimiContentHasThinking(content ojson.Result) bool {
	if !content.IsArray() {
		return false
	}
	for _, part := range content.Array() {
		switch strings.TrimSpace(part.Get("type").String()) {
		case "thinking", "redacted_thinking":
			return true
		}
	}
	return false
}

func kimiNonThinkingContentParts(content ojson.Result) ([][]byte, bool) {
	if !content.IsArray() {
		return nil, false
	}
	parts := make([][]byte, 0, len(content.Array()))
	hasToolUse := false
	for _, part := range content.Array() {
		switch strings.TrimSpace(part.Get("type").String()) {
		case "thinking", "redacted_thinking":
			continue
		case "tool_use":
			if strings.TrimSpace(part.Get("id").String()) == "" {
				return nil, false
			}
			hasToolUse = true
		}
		canonical, ok := kimiCanonicalJSON([]byte(part.Raw))
		if !ok {
			return nil, false
		}
		parts = append(parts, canonical)
	}
	return parts, hasToolUse
}

func kimiCanonicalPartsEqual(left, right [][]byte) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !bytes.Equal(left[i], right[i]) {
			return false
		}
	}
	return true
}

func kimiJSONEqual(left, right []byte) bool {
	canonicalLeft, leftOK := kimiCanonicalJSON(left)
	canonicalRight, rightOK := kimiCanonicalJSON(right)
	return leftOK && rightOK && bytes.Equal(canonicalLeft, canonicalRight)
}

func kimiCanonicalJSON(raw []byte) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if errDecode := decoder.Decode(&value); errDecode != nil {
		return nil, false
	}
	canonical, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return nil, false
	}
	return canonical, true
}

type thinkingReplayContentCacheFunc func(context.Context, kimiThinkingReplayScope, []byte)
type thinkingReplayContentClearFunc func(context.Context, kimiThinkingReplayScope)

func wrapThinkingReplayStream(ctx context.Context, result *cliproxyexecutor.StreamResult, scope kimiThinkingReplayScope, cacheContent thinkingReplayContentCacheFunc, clearContent thinkingReplayContentClearFunc) *cliproxyexecutor.StreamResult {
	if result == nil || !scope.valid() {
		return result
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		var accumulator helps.ClaudeContentStream
		hasError := false
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				hasError = true
			} else {
				accumulator.ObserveSSE(chunk.Payload)
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
		}
		if hasError {
			return
		}
		if content, completed := accumulator.Content(); completed {
			cacheContent(ctx, scope, content)
			return
		}
		if accumulator.UpstreamError && scope.replayApplied {
			clearContent(ctx, scope)
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: result.Headers.Clone(), Chunks: out}
}

func wrapKimiThinkingReplayStream(ctx context.Context, result *cliproxyexecutor.StreamResult, scope kimiThinkingReplayScope) *cliproxyexecutor.StreamResult {
	return wrapThinkingReplayStream(ctx, result, scope, cacheKimiThinkingReplayContent, clearKimiThinkingReplayContent)
}
