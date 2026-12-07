package helps

import (
	"context"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
)

type jsonObjectMember struct {
	keyStr string
	val    ojson.Result
}

func isAntigravityGeminiBypassSentinel(sig string) bool {
	trimmed := strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(sig))
	return trimmed == internalsignature.GeminiSkipThoughtSignatureValidator ||
		trimmed == internalsignature.GeminiContextEngineeringBypass
}

const (
	maxAntigravityNestedPartsDepth  = 8
	maxAntigravityResponseRootDepth = 8
)

func collectAntigravityPartThoughtSignatures(part ojson.Result) (sigs []string, hasAnyKey bool, hasNonCanonicalOrDup bool) {
	sigs, hasAnyKey, hasNonCanonicalOrDup, _ = collectAntigravityPartThoughtSignaturesDepth(part, 0, true)
	return sigs, hasAnyKey, hasNonCanonicalOrDup
}

func collectAntigravityPartThoughtSignaturesWithStatus(part ojson.Result) (sigs []string, hasAnyKey bool, hasNonCanonicalOrDup bool, truncated bool) {
	return collectAntigravityPartThoughtSignaturesDepth(part, 0, true)
}

func collectAntigravityPartDirectThoughtSignatures(part ojson.Result) (sigs []string, hasAnyKey bool, hasNonCanonicalOrDup bool) {
	sigs, hasAnyKey, hasNonCanonicalOrDup, _ = collectAntigravityPartThoughtSignaturesDepth(part, 0, false)
	return sigs, hasAnyKey, hasNonCanonicalOrDup
}

func collectAntigravityPartThoughtSignaturesDepth(part ojson.Result, depth int, includeNestedParts bool) (sigs []string, hasAnyKey bool, hasNonCanonicalOrDup bool, truncated bool) {
	if !part.IsObject() {
		return nil, false, false, false
	}
	if depth > maxAntigravityNestedPartsDepth {
		return nil, false, false, true
	}
	canonicalCount := 0
	var seenParentKeys map[string]int
	part.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "thoughtSignature":
			hasAnyKey = true
			canonicalCount++
			if canonicalCount > 1 || val.Type != ojson.String {
				hasNonCanonicalOrDup = true
			}
			if val.Type == ojson.String {
				if s := strings.TrimSpace(val.Str); s != "" {
					sigs = append(sigs, s)
				}
			}
		case "thought_signature":
			hasAnyKey = true
			hasNonCanonicalOrDup = true
			if val.Type == ojson.String {
				if s := strings.TrimSpace(val.Str); s != "" {
					sigs = append(sigs, s)
				}
			}
		case "functionCall", "function_call", "functionResponse", "function_response",
			"toolCall", "tool_call", "toolResponse", "tool_response":
			if seenParentKeys == nil {
				seenParentKeys = make(map[string]int, 4)
			}
			seenParentKeys[key.Str]++
			if seenParentKeys[key.Str] > 1 {
				hasNonCanonicalOrDup = true
			}
			if !val.IsObject() {
				return true
			}
			isFuncResp := key.Str == "functionResponse" || key.Str == "function_response"
			nestedPartsSeen := 0
			val.ForEach(func(childKey, childVal ojson.Result) bool {
				if childKey.Str == "thoughtSignature" || childKey.Str == "thought_signature" {
					hasAnyKey = true
					hasNonCanonicalOrDup = true
					if childVal.Type == ojson.String {
						if s := strings.TrimSpace(childVal.Str); s != "" {
							sigs = append(sigs, s)
						}
					}
				} else if includeNestedParts && isFuncResp && childKey.Str == "parts" {
					nestedPartsSeen++
					if nestedPartsSeen > 1 {
						hasNonCanonicalOrDup = true
					}
					if childVal.IsArray() {
						childVal.ForEach(func(_, nestedPart ojson.Result) bool {
							nestedSigs, nestedHasAny, nestedHasNonCanonical, nestedTruncated := collectAntigravityPartThoughtSignaturesDepth(nestedPart, depth+1, true)
							if nestedTruncated {
								truncated = true
							}
							if nestedHasAny {
								hasAnyKey = true
								hasNonCanonicalOrDup = true
							} else if nestedHasNonCanonical {
								hasNonCanonicalOrDup = true
							}
							if len(nestedSigs) > 0 {
								sigs = append(sigs, nestedSigs...)
							}
							return true
						})
					}
				}
				return true
			})
		case "extra_content", "extraContent":
			if seenParentKeys == nil {
				seenParentKeys = make(map[string]int, 4)
			}
			seenParentKeys[key.Str]++
			if seenParentKeys[key.Str] > 1 {
				hasNonCanonicalOrDup = true
			}
			if !val.IsObject() {
				return true
			}
			val.ForEach(func(ecKey, ecVal ojson.Result) bool {
				if ecKey.Str != "google" || !ecVal.IsObject() {
					return true
				}
				ecVal.ForEach(func(gKey, gVal ojson.Result) bool {
					if gKey.Str == "thought_signature" || gKey.Str == "thoughtSignature" {
						hasAnyKey = true
						hasNonCanonicalOrDup = true
						if gVal.Type == ojson.String {
							if s := strings.TrimSpace(gVal.Str); s != "" {
								sigs = append(sigs, s)
							}
						}
					}
					return true
				})
				return true
			})
		}
		return true
	})
	return sigs, hasAnyKey, hasNonCanonicalOrDup, truncated
}

// RecordAntigravityResponseThoughtSignaturesForScope records every non-sentinel
// thought signature found in an upstream Antigravity response payload under scope.
func RecordAntigravityResponseThoughtSignaturesForScope(ctx context.Context, scope string, payload []byte) {
	scope = strings.TrimSpace(scope)
	if scope == "" || len(payload) == 0 {
		return
	}
	recordFromCandidates := func(candidates ojson.Result) {
		if !candidates.IsArray() {
			return
		}
		candidates.ForEach(func(_, cand ojson.Result) bool {
			if !cand.IsObject() {
				return true
			}
			cand.ForEach(func(candKey, candVal ojson.Result) bool {
				if candKey.Str != "content" || !candVal.IsObject() {
					return true
				}
				candVal.ForEach(func(contentKey, contentVal ojson.Result) bool {
					if contentKey.Str != "parts" || !contentVal.IsArray() {
						return true
					}
					contentVal.ForEach(func(_, part ojson.Result) bool {
						sigs, _, _ := collectAntigravityPartThoughtSignatures(part)
						for _, sig := range sigs {
							cache.RecordAntigravityCredentialSignatureContext(ctx, scope, sig)
						}
						return true
					})
					return true
				})
				return true
			})
			return true
		})
	}
	var recordFromRoot func(node ojson.Result, depth int)
	recordFromRoot = func(node ojson.Result, depth int) {
		if depth > maxAntigravityResponseRootDepth {
			return
		}
		if node.IsArray() {
			node.ForEach(func(_, elem ojson.Result) bool {
				recordFromRoot(elem, depth+1)
				return true
			})
			return
		}
		if !node.IsObject() {
			return
		}
		node.ForEach(func(key, val ojson.Result) bool {
			switch key.Str {
			case "candidates":
				recordFromCandidates(val)
			case "response":
				if val.IsObject() {
					val.ForEach(func(respKey, respVal ojson.Result) bool {
						if respKey.Str == "candidates" {
							recordFromCandidates(respVal)
						}
						return true
					})
				}
			}
			return true
		})
	}
	recordFromRoot(ojson.ParseBytes(payload), 0)
}

// antigravityDocEffectiveTargetIsClaude determines whether the finalized payload
// targets a Claude model. Explicit model fields on doc ("model" or "request.model")
// take precedence over fallbackModel so post-finalization model overrides are
// respected; fallbackModel is only used when the wire payload omits model
// (for example AICode requests routed by experience).
func antigravityDocEffectiveTargetIsClaude(doc *ojson.Doc, fallbackModel string) bool {
	if doc == nil {
		return IsAntigravityAnthropicModel(fallbackModel)
	}
	hasDocModel := false
	docHasClaude := false
	doc.Get("@this").ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "model":
			if val.Type == ojson.String && strings.TrimSpace(val.Str) != "" {
				hasDocModel = true
				if IsAntigravityAnthropicModel(val.Str) {
					docHasClaude = true
				}
			}
		case "request":
			if val.IsObject() {
				val.ForEach(func(reqKey, reqVal ojson.Result) bool {
					if reqKey.Str == "model" && reqVal.Type == ojson.String && strings.TrimSpace(reqVal.Str) != "" {
						hasDocModel = true
						if IsAntigravityAnthropicModel(reqVal.Str) {
							docHasClaude = true
						}
					}
					return true
				})
			}
		}
		return true
	})
	if hasDocModel {
		return docHasClaude
	}
	return IsAntigravityAnthropicModel(fallbackModel)
}

// AntigravityRequestSignaturesOwned validates the final request without changing it.
// Visit duplicate members as well as canonical fields so no parser can select an unchecked value.
func AntigravityRequestSignaturesOwned(ctx context.Context, doc *ojson.Doc, scope string) bool {
	return AntigravityRequestSignaturesOwnedForModel(ctx, doc, scope, "")
}

// AntigravityRequestSignaturesOwnedForModel validates the final request without changing it.
// Gemini bypass sentinels are only allowed when the effective target model is non-Claude,
// and nested subtrees exceeding the recursion depth cap fail closed.
func AntigravityRequestSignaturesOwnedForModel(ctx context.Context, doc *ojson.Doc, scope, modelName string) bool {
	if doc == nil {
		return true
	}
	isClaude := antigravityDocEffectiveTargetIsClaude(doc, modelName)
	seen := make(map[string]struct{})
	owned := true
	checkContent := func(content ojson.Result) bool {
		if !content.IsObject() {
			return true
		}
		content.ForEach(func(key, parts ojson.Result) bool {
			if key.Str != "parts" || !parts.IsArray() {
				return true
			}
			parts.ForEach(func(_, part ojson.Result) bool {
				sigs, _, _, truncated := collectAntigravityPartThoughtSignaturesWithStatus(part)
				if truncated {
					owned = false
					return false
				}
				for _, sig := range sigs {
					if !isClaude && isAntigravityGeminiBypassSentinel(sig) {
						continue
					}
					if _, ok := seen[sig]; !ok {
						if !cache.HasAntigravityCredentialSignatureContext(ctx, scope, sig) {
							owned = false
							return false
						}
						seen[sig] = struct{}{}
					}
				}
				return true
			})
			return owned
		})
		return owned
	}
	checkField := func(key, value ojson.Result) bool {
		switch key.Str {
		case "contents":
			if value.IsArray() {
				value.ForEach(func(_, content ojson.Result) bool { return checkContent(content) })
			}
		case "systemInstruction", "system_instruction":
			return checkContent(value)
		}
		return owned
	}
	doc.Get("@this").ForEach(func(key, value ojson.Result) bool {
		if key.Str == "request" && value.IsObject() {
			value.ForEach(checkField)
			return owned
		}
		return checkField(key, value)
	})
	return owned && ctx.Err() == nil
}

// ScrubForeignAntigravityThoughtSignaturesDoc removes foreign non-sentinel
// thoughtSignature fields across all aliases, nested paths, and duplicate parent/child
// keys for Gemini-format requests when no current credential ownership scope applies.
func ScrubForeignAntigravityThoughtSignaturesDoc(doc *ojson.Doc) {
	ScrubForeignAntigravityThoughtSignaturesForScopeDoc(context.Background(), doc, "", "", true)
}

// ScrubForeignAntigravityThoughtSignaturesForScopeDoc scrubs foreign signatures
// across all alias, nested, and duplicate parent/child JSON keys on doc.
//
// When forceFailover is true (explicit cross-account failover), any signature not
// owned by scope is treated as foreign:
//   - Gemini targets preserve valid bypass sentinels and signatures owned by scope,
//     strip all foreign signatures, and set GeminiSkipThoughtSignatureValidator on
//     the first functionCall of each group when no valid/owned signature remains.
//   - Claude targets drop thought:true blocks whose signature is not owned by scope,
//     strip foreign signature fields from non-thinking parts (dropping empty-text
//     signature carriers and emptied model turns, then merging any resulting adjacent
//     user turns), and never inject Gemini's skip_thought_signature_validator sentinel.
//
// When forceFailover is false (normal requests without explicit failover metadata),
// turns without unowned signatures are left untouched, while any non-sentinel
// signature whose ownership by scope cannot be verified (whether positively foreign
// or unrecorded/expired) is safely scrubbed before payload finalization so resuming
// historical or expired sessions does not fail post-finalize ownership verification.
func ScrubForeignAntigravityThoughtSignaturesForScopeDoc(ctx context.Context, doc *ojson.Doc, scope, modelName string, forceFailover bool) {
	if doc == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	scope = strings.TrimSpace(scope)
	isClaude := IsAntigravityAnthropicModel(modelName)

	var ownedCache map[string]bool
	isOwned := func(sig string) bool {
		if scope == "" || sig == "" || ctx.Err() != nil {
			return false
		}
		if ownedCache == nil {
			ownedCache = make(map[string]bool)
		}
		if owned, ok := ownedCache[sig]; ok {
			return owned
		}
		owned := cache.HasAntigravityCredentialSignatureContext(ctx, scope, sig)
		ownedCache[sig] = owned
		return owned
	}

	root := doc.Get("@this")
	if !root.IsObject() {
		return
	}

	reqMembers := collectObjectMembers(root)
	requestCount := 0
	lastRequestIdx := -1
	for i, m := range reqMembers {
		if m.keyStr == "request" {
			requestCount++
			lastRequestIdx = i
		}
	}

	if requestCount == 1 {
		if reqMembers[lastRequestIdx].val.IsObject() {
			scrubAntigravityContentsContainerDoc(doc, "request", isClaude, forceFailover, isOwned)
		}
	} else if requestCount > 1 {
		anyEarlierNeedsDrop := false
		for i, m := range reqMembers {
			if m.keyStr == "request" && i != lastRequestIdx && m.val.IsObject() {
				if forceFailover || antigravityContainerHasUnownedSignature(m.val, isClaude, isOwned) {
					anyEarlierNeedsDrop = true
					break
				}
			}
		}
		lastReq := reqMembers[lastRequestIdx].val
		if lastReq.IsObject() {
			reqDoc := ojson.NewDocString(lastReq.Raw)
			reqChanged := scrubAntigravityContentsContainerDoc(reqDoc, "", isClaude, forceFailover, isOwned)
			if anyEarlierNeedsDrop || reqChanged {
				deleteAllKeyOccurrencesDoc(doc, "request")
				_ = doc.SetRawBytes("request", reqDoc.Bytes())
			}
		} else if anyEarlierNeedsDrop {
			lastBytes := append([]byte(nil), lastReq.Raw...)
			deleteAllKeyOccurrencesDoc(doc, "request")
			_ = doc.SetRawBytes("request", lastBytes)
		}
	}

	// Always scrub top-level contents as well so mixed payloads carrying both a
	// "request" object (e.g. {"request":{"labels":{}}}) and top-level "contents"
	// cannot leak foreign or unverified signatures.
	scrubAntigravityContentsContainerDoc(doc, "", isClaude, forceFailover, isOwned)
}

func scrubAntigravityContentsContainerDoc(doc *ojson.Doc, containerPath string, isClaude, forceFailover bool, isOwned func(string) bool) bool {
	container := getDocResult(doc, containerPath)
	if !container.IsObject() {
		return false
	}
	members := collectObjectMembers(container)
	changed := false

	contentsCount := 0
	lastContentsIdx := -1
	for i, m := range members {
		if m.keyStr == "contents" {
			contentsCount++
			lastContentsIdx = i
		}
	}
	if contentsCount > 0 {
		contentsPath := joinDocPath(containerPath, "contents")
		lastContents := members[lastContentsIdx].val
		if contentsCount == 1 {
			if lastContents.IsArray() && scrubAntigravityContentsArrayDoc(doc, contentsPath, lastContents, isClaude, forceFailover, isOwned) {
				changed = true
			}
		} else {
			anyEarlierNeedsDrop := false
			for i, m := range members {
				if m.keyStr == "contents" && i != lastContentsIdx {
					if forceFailover || antigravityContentsArrayHasUnownedSignature(m.val, isClaude, isOwned) {
						anyEarlierNeedsDrop = true
						break
					}
				}
			}
			if lastContents.IsArray() {
				arrDoc := ojson.NewDocString(lastContents.Raw)
				arrChanged := scrubAntigravityContentsArrayDoc(arrDoc, "", arrDoc.Get("@this"), isClaude, forceFailover, isOwned)
				if anyEarlierNeedsDrop || arrChanged {
					deleteAllKeyOccurrencesDoc(doc, contentsPath)
					_ = doc.SetRawBytes(contentsPath, arrDoc.Bytes())
					changed = true
				}
			} else if anyEarlierNeedsDrop {
				lastBytes := append([]byte(nil), lastContents.Raw...)
				deleteAllKeyOccurrencesDoc(doc, contentsPath)
				_ = doc.SetRawBytes(contentsPath, lastBytes)
				changed = true
			}
		}
	}

	for _, sysKey := range []string{"systemInstruction", "system_instruction"} {
		if scrubAntigravitySystemInstructionFieldDoc(doc, containerPath, sysKey, members, isClaude, forceFailover, isOwned) {
			changed = true
		}
	}
	return changed
}

func scrubAntigravitySystemInstructionFieldDoc(doc *ojson.Doc, containerPath, fieldKey string, members []jsonObjectMember, isClaude, forceFailover bool, isOwned func(string) bool) bool {
	count := 0
	lastIdx := -1
	for i, m := range members {
		if m.keyStr == fieldKey {
			count++
			lastIdx = i
		}
	}
	if count == 0 {
		return false
	}

	fieldPath := joinDocPath(containerPath, fieldKey)
	lastVal := members[lastIdx].val
	if count == 1 {
		if !lastVal.IsObject() {
			return false
		}
		return scrubAntigravitySystemInstructionContentDoc(doc, fieldPath, lastVal, isClaude, forceFailover, isOwned)
	}

	anyEarlierNeedsDrop := false
	for i, m := range members {
		if m.keyStr == fieldKey && i != lastIdx {
			if forceFailover || antigravityContentObjectHasUnownedSignature(m.val, isClaude, isOwned) {
				anyEarlierNeedsDrop = true
				break
			}
		}
	}
	if lastVal.IsObject() {
		sysDoc := ojson.NewDocString(lastVal.Raw)
		sysChanged := scrubAntigravitySystemInstructionContentDoc(sysDoc, "", sysDoc.Get("@this"), isClaude, forceFailover, isOwned)
		if !anyEarlierNeedsDrop && !sysChanged {
			return false
		}
		deleteAllKeyOccurrencesDoc(doc, fieldPath)
		_ = doc.SetRawBytes(fieldPath, sysDoc.Bytes())
		return true
	}
	if !anyEarlierNeedsDrop {
		return false
	}
	lastBytes := append([]byte(nil), lastVal.Raw...)
	deleteAllKeyOccurrencesDoc(doc, fieldPath)
	_ = doc.SetRawBytes(fieldPath, lastBytes)
	return true
}

func scrubAntigravitySystemInstructionContentDoc(doc *ojson.Doc, contentPath string, content ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool) bool {
	if !content.IsObject() {
		return false
	}
	members := collectObjectMembers(content)
	partsCount := 0
	lastPartsIdx := -1
	for i, m := range members {
		if m.keyStr == "parts" {
			partsCount++
			lastPartsIdx = i
		}
	}
	if partsCount == 0 {
		return false
	}

	dupPartsNeedsCanonical := false
	if partsCount > 1 {
		for i, m := range members {
			if m.keyStr == "parts" && i != lastPartsIdx {
				if forceFailover {
					if antigravityPartsArrayHasAnySignatureKey(m.val) || m.val.IsArray() {
						dupPartsNeedsCanonical = true
						break
					}
				} else if antigravityPartsArrayHasUnownedSignature(m.val, isClaude, isOwned) {
					dupPartsNeedsCanonical = true
					break
				}
			}
		}
	}

	partsPath := joinDocPath(contentPath, "parts")
	lastPartsVal := members[lastPartsIdx].val
	if partsCount == 1 {
		if !lastPartsVal.IsArray() {
			return false
		}
		return scrubAntigravitySystemInstructionPartsDoc(doc, partsPath, lastPartsVal, isClaude, forceFailover, isOwned)
	}
	if lastPartsVal.IsArray() {
		partsDoc := ojson.NewDocString(lastPartsVal.Raw)
		partsChanged := scrubAntigravitySystemInstructionPartsDoc(partsDoc, "", partsDoc.Get("@this"), isClaude, forceFailover, isOwned)
		if !partsChanged && !dupPartsNeedsCanonical {
			return false
		}
		deleteAllKeyOccurrencesDoc(doc, partsPath)
		_ = doc.SetRawBytes(partsPath, partsDoc.Bytes())
		return true
	}
	if !dupPartsNeedsCanonical {
		return false
	}
	lastPartsBytes := append([]byte(nil), lastPartsVal.Raw...)
	deleteAllKeyOccurrencesDoc(doc, partsPath)
	_ = doc.SetRawBytes(partsPath, lastPartsBytes)
	return true
}

func scrubAntigravitySystemInstructionPartsDoc(doc *ojson.Doc, partsPath string, parts ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool) bool {
	if !forceFailover && !antigravityPartsArrayHasUnownedSignature(parts, isClaude, isOwned) {
		return false
	}
	partElems := collectArrayElements(parts)
	changed := false
	for i, part := range partElems {
		if !part.IsObject() {
			continue
		}
		partPath := joinDocPath(partsPath, strconv.Itoa(i))
		sigs, hasAnyKey, hasNonCanonicalOrDup := collectAntigravityPartDirectThoughtSignatures(part)
		ownedSig := ""
		sentinelSig := ""
		hasUnowned := false
		for _, sig := range sigs {
			if !isClaude && isAntigravityGeminiBypassSentinel(sig) {
				if sentinelSig == "" {
					sentinelSig = strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(sig))
				}
				continue
			}
			if isOwned(sig) {
				if ownedSig == "" {
					ownedSig = sig
				}
				continue
			}
			hasUnowned = true
		}
		if hasUnowned || (forceFailover && hasAnyKey && ownedSig == "" && sentinelSig == "") || (forceFailover && hasAnyKey && hasNonCanonicalOrDup) {
			keepSig := ownedSig
			if keepSig == "" && !isClaude {
				keepSig = sentinelSig
			}
			scrubAntigravityPartDoc(doc, partPath, part, keepSig)
			changed = true
			part = doc.Get(partPath)
		}
		if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, isClaude, forceFailover, isOwned, 0) {
			changed = true
		}
	}
	return changed
}

func scrubAntigravityContentsArrayDoc(doc *ojson.Doc, contentsPath string, contents ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool) bool {
	if !contents.IsArray() {
		return false
	}
	elems := collectArrayElements(contents)
	changed := false
	droppedTurn := false
	for i := len(elems) - 1; i >= 0; i-- {
		elemPath := joinDocPath(contentsPath, strconv.Itoa(i))
		elemChanged, dropTurn := scrubAntigravityContentDoc(doc, elemPath, elems[i], isClaude, forceFailover, isOwned)
		if dropTurn {
			_ = doc.Delete(elemPath)
			changed = true
			droppedTurn = true
		} else if elemChanged {
			changed = true
		}
	}
	if isClaude && droppedTurn {
		if mergeAdjacentClaudeUserTurnsDoc(doc, contentsPath) {
			changed = true
		}
	}
	return changed
}

func antigravityContentRoleInfo(content ojson.Result) (role string, roleCount int, roleNeedsCanonical bool) {
	if !content.IsObject() {
		return "", 0, false
	}
	var lastVal ojson.Result
	content.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "role" {
			roleCount++
			lastVal = val
		}
		return true
	})
	if roleCount == 0 {
		return "", 0, true
	}
	if lastVal.Type == ojson.Null {
		return "", roleCount, true
	}
	if lastVal.Type == ojson.String {
		trimmed := strings.ToLower(strings.TrimSpace(lastVal.Str))
		return trimmed, roleCount, roleCount > 1 || lastVal.Str != "user"
	}
	return strings.ToLower(strings.TrimSpace(lastVal.String())), roleCount, true
}

func isAntigravityClaudeUserTurn(content ojson.Result) (isUser bool, roleCount int, roleNeedsCanonical bool) {
	if !content.IsObject() {
		return false, 0, false
	}
	role, count, needsCanonical := antigravityContentRoleInfo(content)
	if role != "user" && role != "" {
		return false, count, false
	}
	return true, count, needsCanonical
}

func antigravityContentLastParts(content ojson.Result) (parts ojson.Result, count int) {
	if !content.IsObject() {
		return ojson.Result{}, 0
	}
	content.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "parts" {
			count++
			parts = val
		}
		return true
	})
	return parts, count
}

type claudeUserTurnMergeRun struct {
	startIndex              int
	endIndex                int
	firstRoleCount          int
	firstRoleNeedsCanonical bool
	firstPartsCount         int
	firstPartsIsArr         bool
	hasPartsToWrite         bool
	mergedPartsBytes        []byte
}

// mergeAdjacentClaudeUserTurnsDoc merges consecutive effective user turns in
// contentsPath (including ProtoJSON turns where role is omitted/empty) so
// dropping an emptied Claude model turn never leaves [user, user] turns that
// Anthropic rejects with HTTP 400. A single forward pass collects consecutive
// user runs in original order and writes back once per run.
func mergeAdjacentClaudeUserTurnsDoc(doc *ojson.Doc, contentsPath string) bool {
	if doc == nil {
		return false
	}
	contents := getDocResult(doc, contentsPath)
	if !contents.IsArray() {
		return false
	}
	elems := collectArrayElements(contents)
	if len(elems) < 2 {
		return false
	}

	var runs []claudeUserTurnMergeRun
	for i := 0; i < len(elems); {
		isUser, firstRoleCount, firstRoleNeedsCanonical := isAntigravityClaudeUserTurn(elems[i])
		if !isUser {
			i++
			continue
		}
		j := i + 1
		for j < len(elems) {
			nextIsUser, _, _ := isAntigravityClaudeUserTurn(elems[j])
			if !nextIsUser {
				break
			}
			j++
		}
		if j-i < 2 {
			i = j
			continue
		}

		firstParts, firstPartsCount := antigravityContentLastParts(elems[i])
		firstPartsIsArr := firstParts.IsArray()
		partsDoc := ojson.NewDocString("[]")
		partCount := 0
		appendTurnParts := func(turnParts ojson.Result) {
			if !turnParts.IsArray() {
				return
			}
			for _, part := range collectArrayElements(turnParts) {
				if raw := strings.TrimSpace(part.Raw); raw != "" {
					_ = partsDoc.SetRaw("-1", raw)
					partCount++
				}
			}
		}
		appendTurnParts(firstParts)
		for k := i + 1; k < j; k++ {
			turnParts, _ := antigravityContentLastParts(elems[k])
			appendTurnParts(turnParts)
		}

		run := claudeUserTurnMergeRun{
			startIndex:              i,
			endIndex:                j,
			firstRoleCount:          firstRoleCount,
			firstRoleNeedsCanonical: firstRoleNeedsCanonical,
			firstPartsCount:         firstPartsCount,
			firstPartsIsArr:         firstPartsIsArr,
			hasPartsToWrite:         firstPartsIsArr || partCount > 0,
		}
		if run.hasPartsToWrite {
			run.mergedPartsBytes = partsDoc.Bytes()
		}
		runs = append(runs, run)
		i = j
	}
	if len(runs) == 0 {
		return false
	}

	// Write each merged run back once from highest index downward so deletions
	// never shift earlier run indices.
	for r := len(runs) - 1; r >= 0; r-- {
		run := runs[r]
		startPath := joinDocPath(contentsPath, strconv.Itoa(run.startIndex))
		if run.firstRoleNeedsCanonical {
			firstRolePath := joinDocPath(startPath, "role")
			if run.firstRoleCount > 1 {
				deleteAllKeyOccurrencesDoc(doc, firstRolePath)
			}
			_ = doc.Set(firstRolePath, "user")
		}
		if run.hasPartsToWrite {
			firstPartsPath := joinDocPath(startPath, "parts")
			if run.firstPartsCount > 1 || !run.firstPartsIsArr {
				deleteAllKeyOccurrencesDoc(doc, firstPartsPath)
			}
			_ = doc.SetRawBytes(firstPartsPath, run.mergedPartsBytes)
		}
		for k := run.endIndex - 1; k > run.startIndex; k-- {
			_ = doc.Delete(joinDocPath(contentsPath, strconv.Itoa(k)))
		}
	}
	return true
}

func antigravityContainerHasUnownedSignature(container ojson.Result, isClaude bool, isOwned func(string) bool) bool {
	if !container.IsObject() {
		return false
	}
	found := false
	container.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "contents":
			if antigravityContentsArrayHasUnownedSignature(val, isClaude, isOwned) {
				found = true
				return false
			}
		case "systemInstruction", "system_instruction":
			if antigravityContentObjectHasUnownedSignature(val, isClaude, isOwned) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func antigravityContentObjectHasUnownedSignature(content ojson.Result, isClaude bool, isOwned func(string) bool) bool {
	if !content.IsObject() {
		return false
	}
	found := false
	content.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "parts" && antigravityPartsArrayHasUnownedSignature(val, isClaude, isOwned) {
			found = true
			return false
		}
		return true
	})
	return found
}

func antigravityContentsArrayHasUnownedSignature(contents ojson.Result, isClaude bool, isOwned func(string) bool) bool {
	if !contents.IsArray() {
		return false
	}
	found := false
	contents.ForEach(func(_, content ojson.Result) bool {
		if !content.IsObject() {
			return true
		}
		content.ForEach(func(key, val ojson.Result) bool {
			if key.Str == "parts" && antigravityPartsArrayHasUnownedSignature(val, isClaude, isOwned) {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

func antigravityPartsArrayHasUnownedSignature(parts ojson.Result, isClaude bool, isOwned func(string) bool) bool {
	if !parts.IsArray() {
		return false
	}
	found := false
	parts.ForEach(func(_, part ojson.Result) bool {
		sigs, _, _ := collectAntigravityPartThoughtSignatures(part)
		for _, sig := range sigs {
			if !isClaude && isAntigravityGeminiBypassSentinel(sig) {
				continue
			}
			if !isOwned(sig) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func antigravityPartsArrayHasAnySignatureKey(parts ojson.Result) bool {
	if !parts.IsArray() {
		return false
	}
	found := false
	parts.ForEach(func(_, part ojson.Result) bool {
		_, hasAnyKey, _ := collectAntigravityPartThoughtSignatures(part)
		if hasAnyKey {
			found = true
			return false
		}
		return true
	})
	return found
}

func scrubAntigravityContentDoc(doc *ojson.Doc, contentPath string, content ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool) (changed bool, dropTurn bool) {
	if !content.IsObject() {
		return false, false
	}
	members := collectObjectMembers(content)
	partsCount := 0
	lastPartsIdx := -1
	roleCount := 0
	lastRoleIdx := -1
	for i, m := range members {
		switch m.keyStr {
		case "parts":
			partsCount++
			lastPartsIdx = i
		case "role":
			roleCount++
			lastRoleIdx = i
		}
	}
	if partsCount == 0 {
		return false, false
	}

	isModelTurn := false
	if lastRoleIdx >= 0 {
		isModelTurn = strings.EqualFold(strings.TrimSpace(members[lastRoleIdx].val.String()), "model")
	}

	dupPartsNeedsCanonical := false
	if partsCount > 1 {
		for i, m := range members {
			if m.keyStr == "parts" && i != lastPartsIdx {
				if forceFailover {
					if antigravityPartsArrayHasAnySignatureKey(m.val) || m.val.IsArray() {
						dupPartsNeedsCanonical = true
						break
					}
				} else if antigravityPartsArrayHasUnownedSignature(m.val, isClaude, isOwned) {
					dupPartsNeedsCanonical = true
					break
				}
			}
		}
	}

	partsPath := joinDocPath(contentPath, "parts")
	lastPartsVal := members[lastPartsIdx].val

	canonicalizeRole := func() {
		if roleCount <= 1 || lastRoleIdx < 0 {
			return
		}
		lastRoleBytes := append([]byte(nil), members[lastRoleIdx].val.Raw...)
		rolePath := joinDocPath(contentPath, "role")
		deleteAllKeyOccurrencesDoc(doc, rolePath)
		_ = doc.SetRawBytes(rolePath, lastRoleBytes)
	}

	if partsCount == 1 {
		if !lastPartsVal.IsArray() {
			return false, false
		}
		var partsChanged bool
		var remainingCount int
		if isClaude {
			partsChanged, remainingCount = scrubAntigravityClaudePartsDoc(doc, partsPath, lastPartsVal, forceFailover, isOwned)
		} else {
			partsChanged = scrubAntigravityGeminiPartsDoc(doc, partsPath, lastPartsVal, isModelTurn, forceFailover, isOwned)
			remainingCount = 1
		}
		if !partsChanged {
			return false, false
		}
		if isClaude && isModelTurn && remainingCount == 0 {
			return true, true
		}
		canonicalizeRole()
		return true, false
	}

	if lastPartsVal.IsArray() {
		partsDoc := ojson.NewDocString(lastPartsVal.Raw)
		var partsChanged bool
		var remainingCount int
		if isClaude {
			partsChanged, remainingCount = scrubAntigravityClaudePartsDoc(partsDoc, "", partsDoc.Get("@this"), forceFailover, isOwned)
		} else {
			partsChanged = scrubAntigravityGeminiPartsDoc(partsDoc, "", partsDoc.Get("@this"), isModelTurn, forceFailover, isOwned)
			remainingCount = 1
		}
		if !partsChanged && !dupPartsNeedsCanonical {
			return false, false
		}
		if isClaude && isModelTurn && remainingCount == 0 {
			return true, true
		}
		deleteAllKeyOccurrencesDoc(doc, partsPath)
		_ = doc.SetRawBytes(partsPath, partsDoc.Bytes())
		canonicalizeRole()
		return true, false
	}

	if !dupPartsNeedsCanonical {
		return false, false
	}
	lastPartsBytes := append([]byte(nil), lastPartsVal.Raw...)
	deleteAllKeyOccurrencesDoc(doc, partsPath)
	_ = doc.SetRawBytes(partsPath, lastPartsBytes)
	canonicalizeRole()
	return true, false
}

func scrubAntigravityGeminiPartsDoc(doc *ojson.Doc, partsPath string, parts ojson.Result, isModelTurn, forceFailover bool, isOwned func(string) bool) bool {
	turnHasUnowned := false
	if !forceFailover {
		turnHasUnowned = antigravityPartsArrayHasUnownedSignature(parts, false, isOwned)
		if !turnHasUnowned {
			return false
		}
	}

	partElems := collectArrayElements(parts)
	changed := false
	firstFunctionCallSeen := false

	for i, part := range partElems {
		if !part.IsObject() {
			continue
		}
		sigs, hasAnyKey, hasNonCanonicalOrDup := collectAntigravityPartDirectThoughtSignatures(part)
		partPath := joinDocPath(partsPath, strconv.Itoa(i))

		if !isModelTurn {
			needsStrip := forceFailover && hasAnyKey
			if !needsStrip && !forceFailover {
				for _, sig := range sigs {
					if !isAntigravityGeminiBypassSentinel(sig) && !isOwned(sig) {
						needsStrip = true
						break
					}
				}
			}
			if needsStrip {
				scrubAntigravityPartDoc(doc, partPath, part, "")
				changed = true
				part = doc.Get(partPath)
			}
			if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, false, forceFailover, isOwned, 0) {
				changed = true
			}
			continue
		}

		hasFunctionCall := partHasFunctionCall(part)
		isThought := partIsThought(part)
		isFirstFunctionCall := hasFunctionCall && !firstFunctionCallSeen
		if hasFunctionCall || !isThought {
			firstFunctionCallSeen = hasFunctionCall
		}

		ownedSig := ""
		sentinelSig := ""
		hasUnowned := false
		for _, sig := range sigs {
			if isAntigravityGeminiBypassSentinel(sig) {
				if sentinelSig == "" {
					sentinelSig = strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(sig))
				}
				continue
			}
			if isOwned(sig) {
				if ownedSig == "" {
					ownedSig = sig
				}
				continue
			}
			hasUnowned = true
		}

		keepSig := ownedSig
		directScrubbed := false

		switch {
		case hasUnowned || (forceFailover && hasAnyKey && keepSig == "" && sentinelSig == ""):
			replaceSig := keepSig
			if replaceSig == "" && isFirstFunctionCall {
				if sentinelSig != "" {
					replaceSig = sentinelSig
				} else {
					replaceSig = internalsignature.GeminiSkipThoughtSignatureValidator
				}
			}
			scrubAntigravityPartDoc(doc, partPath, part, replaceSig)
			directScrubbed = true
		case isFirstFunctionCall && keepSig == "" && sentinelSig == "" && (forceFailover || turnHasUnowned):
			scrubAntigravityPartDoc(doc, partPath, part, internalsignature.GeminiSkipThoughtSignatureValidator)
			directScrubbed = true
		case hasNonCanonicalOrDup && forceFailover:
			replaceSig := keepSig
			if replaceSig == "" {
				replaceSig = sentinelSig
			}
			scrubAntigravityPartDoc(doc, partPath, part, replaceSig)
			directScrubbed = true
		}

		if directScrubbed {
			changed = true
			part = doc.Get(partPath)
		}
		if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, false, forceFailover, isOwned, 0) {
			changed = true
		}
	}

	return changed
}

func scrubAntigravityClaudePartsDoc(doc *ojson.Doc, partsPath string, parts ojson.Result, forceFailover bool, isOwned func(string) bool) (changed bool, remaining int) {
	partElems := collectArrayElements(parts)
	if !forceFailover && !antigravityPartsArrayHasUnownedSignature(parts, true, isOwned) {
		return false, len(partElems)
	}

	remaining = len(partElems)
	for i := len(partElems) - 1; i >= 0; i-- {
		part := partElems[i]
		if !part.IsObject() {
			continue
		}
		sigs, hasAnyKey, hasNonCanonicalOrDup := collectAntigravityPartDirectThoughtSignatures(part)

		ownedSig := ""
		hasUnowned := false
		for _, sig := range sigs {
			if isOwned(sig) {
				if ownedSig == "" {
					ownedSig = sig
				}
				continue
			}
			hasUnowned = true
		}

		keepSig := ownedSig

		partPath := joinDocPath(partsPath, strconv.Itoa(i))

		if partIsThought(part) {
			if forceFailover {
				if ownedSig == "" {
					_ = doc.Delete(partPath)
					changed = true
					remaining--
					continue
				}
				if hasUnowned || hasNonCanonicalOrDup {
					scrubAntigravityPartDoc(doc, partPath, part, ownedSig)
					changed = true
					part = doc.Get(partPath)
				}
				if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, true, forceFailover, isOwned, 0) {
					changed = true
				}
				continue
			}
			if hasUnowned {
				if keepSig == "" {
					_ = doc.Delete(partPath)
					changed = true
					remaining--
					continue
				}
				scrubAntigravityPartDoc(doc, partPath, part, keepSig)
				changed = true
				part = doc.Get(partPath)
			}
			if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, true, forceFailover, isOwned, 0) {
				changed = true
			}
			continue
		}

		if hasUnowned || (forceFailover && hasAnyKey && keepSig == "") || (forceFailover && keepSig != "" && hasNonCanonicalOrDup) {
			scrubAntigravityPartDoc(doc, partPath, part, keepSig)
			changed = true
			part = doc.Get(partPath)
			if keepSig == "" && antigravityPartIsEmptyTextCarrier(part) {
				_ = doc.Delete(partPath)
				remaining--
				continue
			}
		}
		if scrubAntigravityNestedFunctionResponsePartsDoc(doc, partPath, part, true, forceFailover, isOwned, 0) {
			changed = true
		}
	}

	return changed, remaining
}

func antigravityPartsArrayHasSignatureNeedAtDepth(parts ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool, depth int) bool {
	if !parts.IsArray() || depth > maxAntigravityNestedPartsDepth {
		return false
	}
	found := false
	parts.ForEach(func(_, part ojson.Result) bool {
		sigs, hasAnyKey, _, _ := collectAntigravityPartThoughtSignaturesDepth(part, depth, true)
		if forceFailover && hasAnyKey {
			found = true
			return false
		}
		for _, sig := range sigs {
			if !isClaude && isAntigravityGeminiBypassSentinel(sig) {
				continue
			}
			if !isOwned(sig) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func antigravityFunctionResponseObjectHasSignatureNeed(obj ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool, depth int) bool {
	if !obj.IsObject() || depth >= maxAntigravityNestedPartsDepth {
		return false
	}
	found := false
	obj.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "parts" && antigravityPartsArrayHasSignatureNeedAtDepth(val, isClaude, forceFailover, isOwned, depth+1) {
			found = true
			return false
		}
		return true
	})
	return found
}

// scrubAntigravityNestedFunctionResponsePartsDoc scrubs nested functionResponse.parts
// and function_response.parts elements independently per child part so owned child
// signatures remain on their own child part while unowned child signatures are stripped
// without hoisting any signature onto the enclosing parent part.
func scrubAntigravityNestedFunctionResponsePartsDoc(doc *ojson.Doc, partPath string, part ojson.Result, isClaude, forceFailover bool, isOwned func(string) bool, depth int) bool {
	if !part.IsObject() || depth >= maxAntigravityNestedPartsDepth {
		return false
	}
	members := collectObjectMembers(part)
	changed := false

	for _, fnKey := range []string{"functionResponse", "function_response"} {
		count := 0
		lastIdx := -1
		for i, m := range members {
			if m.keyStr == fnKey {
				count++
				lastIdx = i
			}
		}
		if count == 0 {
			continue
		}
		fieldPath := joinDocPath(partPath, fnKey)
		if count > 1 {
			dupParentNeedsCanonical := false
			for _, m := range members {
				if m.keyStr == fnKey {
					if forceFailover || antigravityFunctionResponseObjectHasSignatureNeed(m.val, isClaude, forceFailover, isOwned, depth) {
						dupParentNeedsCanonical = true
						break
					}
				}
			}
			if dupParentNeedsCanonical {
				lastBytes := append([]byte(nil), members[lastIdx].val.Raw...)
				deleteAllKeyOccurrencesDoc(doc, fieldPath)
				_ = doc.SetRawBytes(fieldPath, lastBytes)
				changed = true
			}
		}
		lastVal := members[lastIdx].val
		if !lastVal.IsObject() {
			continue
		}
		fnMembers := collectObjectMembers(lastVal)
		partsCount := 0
		lastPartsIdx := -1
		for i, m := range fnMembers {
			if m.keyStr == "parts" {
				partsCount++
				lastPartsIdx = i
			}
		}
		if partsCount == 0 {
			continue
		}
		nestedPartsPath := joinDocPath(fieldPath, "parts")
		if partsCount > 1 {
			dupPartsNeedsCanonical := false
			for _, m := range fnMembers {
				if m.keyStr == "parts" {
					if forceFailover || antigravityPartsArrayHasSignatureNeedAtDepth(m.val, isClaude, forceFailover, isOwned, depth+1) {
						dupPartsNeedsCanonical = true
						break
					}
				}
			}
			if dupPartsNeedsCanonical {
				lastPartsBytes := append([]byte(nil), fnMembers[lastPartsIdx].val.Raw...)
				deleteAllKeyOccurrencesDoc(doc, nestedPartsPath)
				_ = doc.SetRawBytes(nestedPartsPath, lastPartsBytes)
				changed = true
			}
		}
		lastNestedParts := fnMembers[lastPartsIdx].val
		if !lastNestedParts.IsArray() {
			continue
		}
		nestedElems := collectArrayElements(lastNestedParts)
		for idx, nestedPart := range nestedElems {
			if !nestedPart.IsObject() {
				continue
			}
			nestedPartPath := joinDocPath(nestedPartsPath, strconv.Itoa(idx))
			directSigs, hasAnyKey, hasNonCanonicalOrDup := collectAntigravityPartDirectThoughtSignatures(nestedPart)
			ownedSig := ""
			sentinelSig := ""
			hasUnowned := false
			for _, sig := range directSigs {
				if !isClaude && isAntigravityGeminiBypassSentinel(sig) {
					if sentinelSig == "" {
						sentinelSig = strings.TrimSpace(internalsignature.SignaturePayloadWithoutProviderPrefix(sig))
					}
					continue
				}
				if isOwned(sig) {
					if ownedSig == "" {
						ownedSig = sig
					}
					continue
				}
				hasUnowned = true
			}
			if hasUnowned || (forceFailover && hasAnyKey && ownedSig == "" && sentinelSig == "") || (forceFailover && hasAnyKey && hasNonCanonicalOrDup) {
				keepSig := ownedSig
				if keepSig == "" && !isClaude {
					keepSig = sentinelSig
				}
				scrubAntigravityPartDoc(doc, nestedPartPath, nestedPart, keepSig)
				changed = true
				nestedPart = doc.Get(nestedPartPath)
			}
			if scrubAntigravityNestedFunctionResponsePartsDoc(doc, nestedPartPath, nestedPart, isClaude, forceFailover, isOwned, depth+1) {
				changed = true
			}
		}
	}
	return changed
}

func scrubAntigravityPartDoc(doc *ojson.Doc, partPath string, part ojson.Result, replaceSig string) {
	members := collectObjectMembers(part)

	deleteAllKeyOccurrencesDoc(doc, joinDocPath(partPath, "thoughtSignature"))
	deleteAllKeyOccurrencesDoc(doc, joinDocPath(partPath, "thought_signature"))

	type keySummary struct {
		count   int
		lastVal ojson.Result
	}
	summaries := make(map[string]keySummary, 10)
	for _, m := range members {
		switch m.keyStr {
		case "functionCall", "function_call", "functionResponse", "function_response",
			"toolCall", "tool_call", "toolResponse", "tool_response",
			"extra_content", "extraContent", "thought":
			s := summaries[m.keyStr]
			s.count++
			s.lastVal = m.val
			summaries[m.keyStr] = s
		}
	}

	for _, fnKey := range []string{
		"functionCall", "function_call", "functionResponse", "function_response",
		"toolCall", "tool_call", "toolResponse", "tool_response",
	} {
		summary, exists := summaries[fnKey]
		if !exists {
			continue
		}
		fieldPath := joinDocPath(partPath, fnKey)
		if summary.count > 1 {
			lastBytes := append([]byte(nil), summary.lastVal.Raw...)
			deleteAllKeyOccurrencesDoc(doc, fieldPath)
			_ = doc.SetRawBytes(fieldPath, lastBytes)
		}
		if summary.lastVal.IsObject() {
			deleteAllKeyOccurrencesDoc(doc, joinDocPath(fieldPath, "thoughtSignature"))
			deleteAllKeyOccurrencesDoc(doc, joinDocPath(fieldPath, "thought_signature"))
		}
	}

	for _, extraKey := range []string{"extra_content", "extraContent"} {
		extraSummary, hasExtra := summaries[extraKey]
		if !hasExtra {
			continue
		}
		extraPath := joinDocPath(partPath, extraKey)
		if extraSummary.count > 1 {
			lastBytes := append([]byte(nil), extraSummary.lastVal.Raw...)
			deleteAllKeyOccurrencesDoc(doc, extraPath)
			_ = doc.SetRawBytes(extraPath, lastBytes)
		}
		if extraSummary.lastVal.IsObject() {
			googleCount := 0
			var lastGoogleVal ojson.Result
			extraSummary.lastVal.ForEach(func(key, val ojson.Result) bool {
				if key.Str == "google" {
					googleCount++
					lastGoogleVal = val
				}
				return true
			})
			if googleCount > 0 {
				googlePath := joinDocPath(extraPath, "google")
				if googleCount > 1 {
					lastGoogleBytes := append([]byte(nil), lastGoogleVal.Raw...)
					deleteAllKeyOccurrencesDoc(doc, googlePath)
					_ = doc.SetRawBytes(googlePath, lastGoogleBytes)
				}
				if lastGoogleVal.IsObject() {
					deleteAllKeyOccurrencesDoc(doc, joinDocPath(googlePath, "thought_signature"))
					deleteAllKeyOccurrencesDoc(doc, joinDocPath(googlePath, "thoughtSignature"))
					if objectFieldCount(doc.Get(googlePath)) == 0 {
						deleteAllKeyOccurrencesDoc(doc, googlePath)
					}
				}
			}
			if objectFieldCount(doc.Get(extraPath)) == 0 {
				deleteAllKeyOccurrencesDoc(doc, extraPath)
			}
		}
	}

	if thoughtSummary, hasThought := summaries["thought"]; hasThought && thoughtSummary.count > 1 {
		lastBytes := append([]byte(nil), thoughtSummary.lastVal.Raw...)
		thoughtPath := joinDocPath(partPath, "thought")
		deleteAllKeyOccurrencesDoc(doc, thoughtPath)
		_ = doc.SetRawBytes(thoughtPath, lastBytes)
	}

	if replaceSig != "" {
		_ = doc.Set(joinDocPath(partPath, "thoughtSignature"), replaceSig)
	}
}

func deleteAllKeyOccurrencesDoc(doc *ojson.Doc, path string) {
	if doc == nil || path == "" {
		return
	}
	for doc.Get(path).Exists() {
		beforeLen := doc.Len()
		if errDel := doc.Delete(path); errDel != nil || doc.Len() >= beforeLen {
			break
		}
	}
}

func getDocResult(doc *ojson.Doc, path string) ojson.Result {
	if path == "" {
		return doc.Get("@this")
	}
	return doc.Get(path)
}

func joinDocPath(base, segment string) string {
	if base == "" {
		return segment
	}
	return base + "." + segment
}

func objectFieldCount(obj ojson.Result) int {
	if !obj.IsObject() {
		return 0
	}
	count := 0
	obj.ForEach(func(_, _ ojson.Result) bool {
		count++
		return true
	})
	return count
}

func collectObjectMembers(obj ojson.Result) []jsonObjectMember {
	var members []jsonObjectMember
	obj.ForEach(func(key, val ojson.Result) bool {
		members = append(members, jsonObjectMember{
			keyStr: key.Str,
			val:    val,
		})
		return true
	})
	return members
}

func collectArrayElements(arr ojson.Result) []ojson.Result {
	var elems []ojson.Result
	arr.ForEach(func(_, elem ojson.Result) bool {
		elems = append(elems, elem)
		return true
	})
	return elems
}

func partHasFunctionCall(part ojson.Result) bool {
	hasFC := false
	hasSnakeFC := false
	part.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "functionCall":
			hasFC = val.Exists() && val.Type != ojson.Null
		case "function_call":
			hasSnakeFC = val.Exists() && val.Type != ojson.Null
		}
		return true
	})
	return hasFC || hasSnakeFC
}

func partIsThought(part ojson.Result) bool {
	thought := false
	part.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "thought" {
			thought = val.Bool()
		}
		return true
	})
	return thought
}

func antigravityPartIsEmptyTextCarrier(part ojson.Result) bool {
	if !part.IsObject() {
		return false
	}
	fieldCount := 0
	onlyEmptyText := true
	part.ForEach(func(key, val ojson.Result) bool {
		fieldCount++
		if key.Str != "text" || val.Type != ojson.String || val.String() != "" {
			onlyEmptyText = false
			return false
		}
		return true
	})
	return fieldCount == 0 || onlyEmptyText
}
