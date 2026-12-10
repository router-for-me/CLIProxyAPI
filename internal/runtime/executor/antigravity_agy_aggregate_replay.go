package executor

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const antigravityAGYAggregateCall = internalcache.AntigravityAGYAggregateCallItem

type antigravityAGYAggregateReplayKey struct{}

// applyAntigravityAGYAggregateReplay restores the opaque marker and its native
// call/result correlation. The original item stays raw, and normal request construction wraps the verified
// caller call before sending it. Do not use permissive replay fallbacks for
// these entries: missing, changed and ambiguous pairs are not replayable.
func applyAntigravityAGYAggregateReplay(ctx context.Context, doc *ojson.Doc, envelope []byte, items [][]byte) ([]byte, [][]byte) {
	server, enabled := ctx.Value(antigravityAGYAggregateReplayKey{}).(string)
	owner, scoped := internalcache.SignatureCacheScope(ctx)
	if !enabled || !scoped || owner == "" {
		return envelope, nil
	}
	for _, key := range []string{"requestType", "request_type"} {
		v := doc.Get(key)
		if v.Exists() && (v.Type != ojson.String || (strings.TrimSpace(v.String()) != "" && !isAntigravityAgentRequestType(v.String()))) {
			return envelope, nil
		}
	}
	var index *antigravityReplayRequestIndex
	var out *ojson.Doc
	var retained [][]byte
	for _, raw := range items {
		item := ojson.ParseBytes(raw)
		if item.Get("type").String() != antigravityAGYAggregateCall || item.Get("args.ServerName").String() != server || !item.Get("args.Arguments").IsObject() {
			continue
		}
		callBytes, ok := antigravityNativeFunctionCallJSON(item, "")
		if !ok {
			continue
		}
		name, args, projected := helps.AntigravityAGYProjectedToolCall(ojson.ParseBytes(callBytes))
		id := item.Get("call_id").String()
		sig := item.Get("thoughtSignature").String()
		if !projected || id == "" || !antigravityHasNativeThoughtSignature(sig) || item.Get("contextHash").String() == "" {
			continue
		}
		declared := false
		for _, tool := range helps.AntigravityAGYExtractToolsDoc(doc) {
			if tool.Name == name {
				declared = true
				break
			}
		}
		if !declared {
			continue
		}
		if index == nil {
			index = newAntigravityReplayRequestIndex(envelope)
		}
		stable := util.GeminiClaudeToolUseID(id, name, args)
		key := id
		if stable != "" && stable != id && index.functionCallCountsByID[stable] > 0 {
			if index.functionCallCountsByID[id] != 0 || len(index.functionResponsePartsByID[id]) != 0 {
				continue
			}
			key = stable
		}
		loc, found := index.functionCallPartLocation(key)
		responses := index.functionResponsePartsByID[key]
		if !found || index.functionCallCountsByID[key] != 1 || len(responses) != 1 || responses[0].contentIndex <= loc.contentIndex ||
			loc.contentIndex != int(item.Get("contentIndex").Int()) || loc.partIndex != int(item.Get("partIndex").Int()) ||
			!index.contextMatches(item, loc.contentIndex) || loc.functionCall.Get("name").String() != name ||
			!bytes.Equal(antigravityCanonicalReplayJSON([]byte(loc.functionCall.Get("args").Raw)), antigravityCanonicalReplayJSON([]byte(args))) {
			continue
		}
		if key == id && stable != id && len(index.functionResponsePartsByID[stable]) != 0 {
			continue
		}
		resultKey := responses[0]
		result := index.contents[resultKey.contentIndex].parts[resultKey.partIndex].Get("functionResponse")
		if result.Get("name").String() != name || !result.Get("response").IsObject() {
			continue
		}
		if out == nil {
			out = ojson.NewDoc(envelope)
		}
		path := fmt.Sprintf("request.contents.%d.parts.%d", loc.contentIndex, loc.partIndex)
		part := out.Get(path)
		if existing := antigravityNativePartThoughtSignature(part); antigravityHasNativeThoughtSignature(existing) && existing != sig {
			continue
		}
		// The existing caller ID is a local provenance ID. If it survives
		// replay, the upstream guard correctly degrades it and removes the
		// signature. Restore the verified raw ID on both sides atomically;
		// leave the caller-visible call and the supplied result bytes alone.
		staged := ojson.NewDoc(out.Bytes())
		responsePath := fmt.Sprintf("request.contents.%d.parts.%d.functionResponse.id", resultKey.contentIndex, resultKey.partIndex)
		if staged.Set(path+".thoughtSignature", sig) != nil ||
			(key != id && (staged.Set(path+".functionCall.id", id) != nil || staged.Set(responsePath, id) != nil)) {
			continue
		}
		out = staged
		retained = append(retained, raw)
	}
	if out == nil {
		return envelope, nil
	}
	return out.Bytes(), retained
}
