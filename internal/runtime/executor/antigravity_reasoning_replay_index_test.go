package executor

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// antigravityReplayItemContextHashForTest stamps an item with the production
// context fingerprint for contentIndex, going through the request index exactly
// as production does.
func antigravityReplayItemContextHashForTest(item, payload []byte, contentIndex int) []byte {
	return antigravitySetReplayItemContextHashValue(item, newAntigravityReplayRequestIndex(payload).contextFingerprint(contentIndex))
}

func legacyAntigravityReasoningReplayItemsFromRequest(payload []byte) [][]byte {
	contents := ojson.GetBytes(payload, "request.contents")
	if !contents.IsArray() {
		return nil
	}
	items := make([][]byte, 0)
	contents.ForEach(func(contentKey, content ojson.Result) bool {
		if !strings.EqualFold(strings.TrimSpace(content.Get("role").String()), "model") {
			return true
		}
		contentIndex := int(contentKey.Int())
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		partArray := parts.Array()
		functionCallOccurrences := make(map[string]int)
		for partIndex, part := range partArray {
			signature := antigravityNativePartThoughtSignature(part)
			if !antigravityHasNativeThoughtSignature(signature) {
				signature = ""
			}
			if functionCall := part.Get("functionCall"); functionCall.Exists() {
				key := antigravityFunctionCallKey(functionCall.Get("name").String(), functionCall.Get("args").Raw, "")
				occurrence := functionCallOccurrences[key]
				if key != "" {
					functionCallOccurrences[key] = occurrence + 1
				}
				if item := buildAntigravityFunctionCallPartItem(contentIndex, partIndex, occurrence, functionCall, signature); len(item) > 0 {
					items = append(items, legacyAntigravitySetReplayItemContextHash(item, payload, contentIndex))
				}
				continue
			}
			if signature == "" {
				continue
			}
			targetPart := part
			targetPartIndex := partIndex
			kind, fingerprint := antigravityReplayPartFingerprint(targetPart)
			if fingerprint == "" && partIndex > 0 {
				targetPartIndex = partIndex - 1
				targetPart = partArray[targetPartIndex]
				kind, fingerprint = antigravityReplayPartFingerprint(targetPart)
			}
			if fingerprint == "" {
				continue
			}
			item := buildAntigravityThoughtSignatureItem(contentIndex, targetPartIndex, signature, kind, fingerprint)
			item, _ = ojson.SetBytes(item, "targetOccurrence", antigravityReplayPartOccurrence(partArray, targetPartIndex, kind, fingerprint))
			items = append(items, legacyAntigravitySetReplayItemContextHash(item, payload, contentIndex))
		}
		return true
	})
	return items
}

func legacyFilterAntigravityReasoningReplayItemsForRequestWithSchemas(payload []byte, items [][]byte, toolSchemas antigravityReplayToolSchemas) [][]byte {
	filtered := make([][]byte, 0, len(items))
	for _, item := range items {
		itemResult := ojson.ParseBytes(item)
		switch strings.TrimSpace(itemResult.Get("type").String()) {
		case "function_call_part":
			signature := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
			if contentIndex, partIndex, foundCall := legacyAntigravityFunctionCallPartLocationForReplayWithSchemas(payload, itemResult, toolSchemas); foundCall {
				part := ojson.GetBytes(payload, fmt.Sprintf("request.contents.%d.parts.%d", contentIndex, partIndex))
				currentID := strings.TrimSpace(part.Get("functionCall.id").String())
				nativeID := strings.TrimSpace(itemResult.Get("call_id").String())
				needsNativeRestore := currentID != nativeID || !bytes.Equal(
					antigravityCanonicalReplayJSON([]byte(part.Get("functionCall.args").Raw)),
					antigravityCanonicalReplayJSON([]byte(itemResult.Get("args").Raw)),
				)
				if !needsNativeRestore && (signature == "" || antigravityHasNativeThoughtSignature(part.Get("thoughtSignature").String())) {
					continue
				}
				break
			}
			if _, _, foundProvenance := legacyAntigravityFunctionCallProvenanceLocation(payload, itemResult, toolSchemas); foundProvenance {
				break
			}
			callID := strings.TrimSpace(itemResult.Get("call_id").String())
			if callID == "" {
				continue
			}
			responseIndex, _, foundResponse := legacyAntigravityFunctionResponseContentIndexForReplay(payload, itemResult)
			if !foundResponse {
				continue
			}
			contextMatches := legacyAntigravityReplayItemContextMatches(payload, itemResult, responseIndex)
			if !contextMatches && responseIndex > 0 {
				previousRole := ojson.GetBytes(payload, fmt.Sprintf("request.contents.%d.role", responseIndex-1)).String()
				contextMatches = strings.EqualFold(strings.TrimSpace(previousRole), "model") && legacyAntigravityReplayItemContextMatches(payload, itemResult, responseIndex-1)
			}
			if !contextMatches {
				continue
			}
		case "thought_signature":
			if legacyAntigravityRequestHasThoughtSignatureAt(payload, itemResult) {
				continue
			}
		default:
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func legacyApplyAntigravityReasoningReplayItems(payload []byte, items [][]byte, toolSchemas antigravityReplayToolSchemas) ([]byte, bool) {
	updated := payload
	changed := false
	for _, item := range items {
		eligible := legacyFilterAntigravityReasoningReplayItemsForRequestWithSchemas(updated, [][]byte{item}, toolSchemas)
		if len(eligible) != 1 {
			continue
		}
		next, applied := legacyInsertAntigravityReasoningReplayItemsWithSchemas(updated, eligible, toolSchemas)
		if !applied {
			continue
		}
		updated = next
		changed = true
	}
	return updated, changed
}

func TestAntigravityReplayContextFingerprintsMatchLegacy(t *testing.T) {
	tests := []struct {
		name    string
		payload []byte
	}{
		{name: "empty", payload: []byte(`{}`)},
		{name: "system without contents", payload: []byte(`{"request":{"systemInstruction":{"parts":[{"text":"system"}]}}}`)},
		{name: "malformed contents", payload: []byte(`{"request":{"systemInstruction":{},"contents":`)},
		{name: "empty contents", payload: []byte(`{"request":{"contents":[]}}`)},
		{
			name: "system tools and signatures",
			payload: []byte(`{
				"request": {
					"systemInstruction": {"parts":[{"text":"system"}]},
					"tools": [{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object"}}]}],
					"toolConfig": {"functionCallingConfig":{"mode":"AUTO"}},
					"contents": [
						{"role":"user","parts":[{"text":"hello"}]},
						{"role":"model","parts":[{"thought":true,"text":"think","thoughtSignature":"sig-a"},{"functionCall":{"id":"call-1","name":"lookup","args":{"z":1,"a":2}},"extra_content":{"google":{"thought_signature":"sig-b"}}}]},
						{"role":"model"},
						{"role":"user","parts":null}
					]
				}
			}`),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			index := newAntigravityReplayRequestIndex(test.payload)
			for beforeContentIndex := -1; beforeContentIndex <= len(index.contents)+1; beforeContentIndex++ {
				want := legacyAntigravityReplayContextFingerprint(test.payload, beforeContentIndex)
				if got := index.contextFingerprint(beforeContentIndex); got != want {
					t.Fatalf("contextFingerprint(%d) = %q, want %q", beforeContentIndex, got, want)
				}
			}
		})
	}
}

func TestAntigravityReasoningReplayItemsFromIndexMatchLegacy(t *testing.T) {
	payload := []byte(`{
		"request": {
			"systemInstruction":{"parts":[{"text":"system"}]},
			"contents":[
				{"role":"user","parts":[{"text":"hello"}]},
				{"role":"model","parts":[
					{"thought":true,"text":"same","thoughtSignature":"sig-thought"},
					{"text":"same","thoughtSignature":"sig-text"},
					{"functionCall":{"id":"call-1","name":"lookup","args":{"value":1}},"thoughtSignature":"sig-call"},
					{"functionCall":{"id":"call-2","name":"lookup","args":{"value":1}}}
				]},
				{"role":"model","parts":[{"text":"same","thoughtSignature":"sig-text-2"}]}
			]
		}
	}`)

	want := legacyAntigravityReasoningReplayItemsFromRequest(payload)
	got := antigravityReasoningReplayItemsFromRequest(payload)
	if len(got) != len(want) {
		t.Fatalf("items = %d, want %d", len(got), len(want))
	}
	for itemIndex := range want {
		if !bytes.Equal(got[itemIndex], want[itemIndex]) {
			t.Fatalf("item %d differs\n got: %s\nwant: %s", itemIndex, got[itemIndex], want[itemIndex])
		}
	}
}

func TestAntigravityReasoningReplayItemsNilnessMatchesLegacy(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{name: "missing contents", payload: []byte(`{}`)},
		{name: "malformed contents", payload: []byte(`{"request":{"contents":`)},
		{name: "contents not an array", payload: []byte(`{"request":{"contents":{"role":"model"}}}`)},
		{name: "empty contents", payload: []byte(`{"request":{"contents":[]}}`)},
		{name: "no model turn", payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := legacyAntigravityReasoningReplayItemsFromRequest(test.payload)
			got := antigravityReasoningReplayItemsFromRequest(test.payload)
			if (want == nil) != (got == nil) {
				t.Fatalf("nil-ness differs: legacy nil=%t, indexed nil=%t", want == nil, got == nil)
			}
			if len(got) != len(want) {
				t.Fatalf("items = %d, want %d", len(got), len(want))
			}
		})
	}
}

func TestFilterAntigravityReasoningReplayItemsWithIndexMatchesLegacy(t *testing.T) {
	payload := []byte(`{
		"request":{"contents":[
			{"role":"user","parts":[{"text":"hello"}]},
			{"role":"model","parts":[
				{"text":"answer","thoughtSignature":"sig-text"},
				{"functionCall":{"id":"call-1","name":"lookup","args":{"value":1}},"thoughtSignature":"sig-call"}
			]},
			{"role":"model","parts":[{"functionResponse":{"id":"call-1","name":"lookup","response":{"result":"ok"}}}]}
		]}
	}`)
	items := legacyAntigravityReasoningReplayItemsFromRequest(payload)
	withoutSignaturesDoc := ojson.NewDoc(payload)
	if errDelete := withoutSignaturesDoc.Delete("request.contents.1.parts.0.thoughtSignature"); errDelete != nil {
		t.Fatal(errDelete)
	}
	if errDelete := withoutSignaturesDoc.Delete("request.contents.1.parts.1.thoughtSignature"); errDelete != nil {
		t.Fatal(errDelete)
	}
	withoutSignatures := withoutSignaturesDoc.Bytes()

	for _, test := range []struct {
		name    string
		payload []byte
	}{
		{name: "already present", payload: payload},
		{name: "missing signatures", payload: withoutSignatures},
		{name: "missing call", payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := legacyFilterAntigravityReasoningReplayItemsForRequestWithSchemas(test.payload, items, nil)
			got := filterAntigravityReasoningReplayItemsForRequestWithSchemas(test.payload, items, nil)
			if len(got) != len(want) {
				t.Fatalf("filtered items = %d, want %d", len(got), len(want))
			}
			for itemIndex := range want {
				if !bytes.Equal(got[itemIndex], want[itemIndex]) {
					t.Fatalf("item %d differs\n got: %s\nwant: %s", itemIndex, got[itemIndex], want[itemIndex])
				}
			}
		})
	}
}

func TestAntigravityReplayRequestIndexRandomizedDifferential(t *testing.T) {
	const randomSeed = 20260810
	randomSource := rand.New(rand.NewSource(randomSeed))
	basePayload := syntheticAntigravityReplayBenchmarkPayload(256, 8)
	items := legacyAntigravityReasoningReplayItemsFromRequest(basePayload)
	if len(items) != 8 {
		t.Fatalf("items = %d, want 8", len(items))
	}

	for caseIndex := range 100 {
		payload := bytes.Clone(basePayload)
		mutationCount := 1 + randomSource.Intn(4)
		for range mutationCount {
			turn := randomSource.Intn(8)
			callContentIndex := 1 + turn*2
			responseContentIndex := callContentIndex + 1
			var errSet error
			switch randomSource.Intn(7) {
			case 0:
				payload, errSet = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.thoughtSignature", callContentIndex))
			case 1:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", callContentIndex), fmt.Sprintf("changed-%d", turn))
			case 2:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.functionCall.args.turn", callContentIndex), turn+100)
			case 3:
				payload, errSet = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", callContentIndex))
			case 4:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.functionResponse.id", responseContentIndex), fmt.Sprintf("changed-%d", turn))
			case 5:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.role", responseContentIndex), "user")
			case 6:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", callContentIndex), "call-0")
			}
			if errSet != nil {
				t.Fatalf("case %d mutation failed: %v", caseIndex, errSet)
			}
		}

		wantFiltered := legacyFilterAntigravityReasoningReplayItemsForRequestWithSchemas(payload, items, nil)
		gotFiltered := filterAntigravityReasoningReplayItemsForRequestWithSchemas(payload, items, nil)
		if len(gotFiltered) != len(wantFiltered) {
			t.Fatalf("seed=%d case=%d filtered=%d want=%d", randomSeed, caseIndex, len(gotFiltered), len(wantFiltered))
		}
		for itemIndex := range wantFiltered {
			if !bytes.Equal(gotFiltered[itemIndex], wantFiltered[itemIndex]) {
				t.Fatalf("seed=%d case=%d filtered item %d differs", randomSeed, caseIndex, itemIndex)
			}
		}

		wantPayload, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
		gotPayload, gotChanged := applyAntigravityReasoningReplayItems(payload, items, nil)
		if gotChanged != wantChanged || !bytes.Equal(gotPayload, wantPayload) {
			t.Fatalf("seed=%d case=%d apply differs: changed=%t want=%t", randomSeed, caseIndex, gotChanged, wantChanged)
		}
	}
}

func TestAntigravityReasoningReplayAccumulatorUsesIndexedContextHash(t *testing.T) {
	payload := []byte(`{
		"request": {
			"systemInstruction":{"parts":[{"text":"system"}]},
			"contents":[{"role":"user","parts":[{"text":"hello"}]}]
		}
	}`)
	scope := antigravityReasoningReplayScope{modelName: "gemini-test", sessionKey: "session:test"}
	accumulator := newAntigravityReasoningReplayAccumulator(scope, payload)
	if accumulator == nil {
		t.Fatal("accumulator is nil")
	}
	wantContextHash := legacyAntigravityReplayContextFingerprint(payload, 1)
	if accumulator.responseContextHash != wantContextHash {
		t.Fatalf("response context hash = %q, want %q", accumulator.responseContextHash, wantContextHash)
	}
	accumulator.observeResponsePayload([]byte(`{
		"response":{"candidates":[{
			"content":{"parts":[{"functionCall":{"id":"call-1","name":"lookup","args":{"value":1}},"thoughtSignature":"sig-call"}]},
			"finishReason":"STOP"
		}]}
	}`))
	if len(accumulator.items) != 1 {
		t.Fatalf("items = %d, want 1", len(accumulator.items))
	}
	if got := ojson.GetBytes(accumulator.items[0], "contextHash").String(); got != wantContextHash {
		t.Fatalf("item context hash = %q, want %q", got, wantContextHash)
	}
}

func TestApplyAntigravityReasoningReplayItemsRebuildsIndexAfterMutation(t *testing.T) {
	items := [][]byte{
		[]byte(`{"type":"function_call_part","contentIndex":1,"partIndex":0,"name":"Read","call_id":"id1","args":{"file_path":"/a"},"thoughtSignature":"sig-first"}`),
		[]byte(`{"type":"function_call_part","contentIndex":3,"partIndex":0,"name":"Write","call_id":"id2","args":{"file_path":"/b"},"thoughtSignature":"sig-second"}`),
	}
	payload := []byte(`{
		"request":{"contents":[
			{"role":"user","parts":[{"text":"hi"}]},
			{"role":"model","parts":[{"functionResponse":{"id":"id1","name":"Read","response":{"result":"ok"}}}]},
			{"role":"user","parts":[{"text":"next"}]},
			{"role":"model","parts":[{"functionResponse":{"id":"id2","name":"Write","response":{"result":"ok"}}}]}
		]}
	}`)

	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	got, gotChanged := applyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged {
		t.Fatalf("changed = %t, want %t", gotChanged, wantChanged)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("payload differs\n got: %s\nwant: %s", got, want)
	}
}

func TestApplyAntigravityReasoningReplayItemsBatchesSignatureOnlyMutations(t *testing.T) {
	const turns = 4
	base := syntheticAntigravityReplayBenchmarkPayload(1<<10, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	payload := syntheticAntigravityReplayBenchmarkPayloadWithoutSignatures(1<<10, turns)

	got, gotChanged, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload),
		payload,
		items,
		nil,
	)
	if !handled {
		t.Fatal("signature-only replay did not use the batch path")
	}
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged {
		t.Fatalf("changed = %t, want %t", gotChanged, wantChanged)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("payload differs\n got: %s\nwant: %s", got, want)
	}
}

func TestApplyAntigravityReasoningReplayItemsBatchPreservesSignatureMoveOrder(t *testing.T) {
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"ask"}]},{"role":"model","parts":[{"text":"first"},{"text":"second"}]}]}}`)
	const signature = "shared-native-signature-123456789"
	items := make([][]byte, 0, 2)
	for partIndex, text := range []string{"first", "second"} {
		kind, fingerprint := antigravityReplayPartFingerprint(ojson.Parse(`{"text":"` + text + `"}`))
		item := buildAntigravityThoughtSignatureItem(1, partIndex, signature, kind, fingerprint)
		items = append(items, antigravityReplayItemContextHashForTest(item, payload, 1))
	}

	got, gotChanged, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload),
		payload,
		items,
		nil,
	)
	if !handled {
		t.Fatal("signature move did not use the batch path")
	}
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged || !bytes.Equal(got, want) {
		t.Fatalf("batch differs from sequential replay\n got: %s\nwant: %s", got, want)
	}
	if first := ojson.GetBytes(got, "request.contents.1.parts.0.thoughtSignature"); first.Exists() {
		t.Fatalf("signature remained on the first part: %s", got)
	}
	if second := ojson.GetBytes(got, "request.contents.1.parts.1.thoughtSignature").String(); second != signature {
		t.Fatalf("second signature = %q, want %q", second, signature)
	}
}

func TestApplyAntigravityReasoningReplayItemsBatchPreservesStickyChangedResult(t *testing.T) {
	const signature = "shared-native-signature-123456789"
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"ask"}]},{"role":"model","parts":[{"text":"first","thoughtSignature":"` + signature + `"},{"text":"second"}]}]}}`)
	items := make([][]byte, 0, 2)
	for _, target := range []struct {
		partIndex int
		text      string
	}{{partIndex: 1, text: "second"}, {partIndex: 0, text: "first"}} {
		kind, fingerprint := antigravityReplayPartFingerprint(ojson.Parse(`{"text":"` + target.text + `"}`))
		item := buildAntigravityThoughtSignatureItem(1, target.partIndex, signature, kind, fingerprint)
		items = append(items, antigravityReplayItemContextHashForTest(item, payload, 1))
	}

	got, gotChanged, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload),
		payload,
		items,
		nil,
	)
	if !handled {
		t.Fatal("signature round trip did not use the batch path")
	}
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if !gotChanged || gotChanged != wantChanged {
		t.Fatalf("changed = %t, want sticky %t", gotChanged, wantChanged)
	}
	if !bytes.Equal(got, want) || !bytes.Equal(got, payload) {
		t.Fatalf("signature round trip did not restore the original payload\n got: %s\nwant: %s", got, want)
	}
}

func TestApplyAntigravityReasoningReplayItemsBatchesStableProvenanceIDs(t *testing.T) {
	const turns = 4
	base := syntheticAntigravityReplayBenchmarkPayload(1<<10, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	payload := syntheticAntigravityReplayBenchmarkPayloadWithProvenanceIDs(1<<10, turns)

	got, gotChanged, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload),
		payload,
		items,
		nil,
	)
	if !handled {
		t.Fatal("stable provenance replay did not use the batch path")
	}
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged || !bytes.Equal(got, want) {
		t.Fatalf("batch differs from sequential stable-ID replay\n got: %s\nwant: %s", got, want)
	}
	for turn := range turns {
		callContentIndex := 1 + turn*2
		responseContentIndex := callContentIndex + 1
		wantID := fmt.Sprintf("call-%d", turn)
		if gotID := ojson.GetBytes(got, fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", callContentIndex)).String(); gotID != wantID {
			t.Fatalf("call %d ID = %q, want %q", turn, gotID, wantID)
		}
		if gotID := ojson.GetBytes(got, fmt.Sprintf("request.contents.%d.parts.0.functionResponse.id", responseContentIndex)).String(); gotID != wantID {
			t.Fatalf("response %d ID = %q, want %q", turn, gotID, wantID)
		}
	}
}

func TestApplyAntigravityReasoningReplayItemsSegmentsDuplicateStableProvenanceIDs(t *testing.T) {
	const (
		nativeID = "reused-native-call"
		name     = "lookup"
		argsRaw  = `{"turn":0}`
	)
	stableID := util.GeminiClaudeToolUseID(nativeID, name, argsRaw)
	base := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"start"}]},{"role":"model","parts":[{"functionCall":{"id":"` + nativeID + `","name":"` + name + `","args":` + argsRaw + `},"thoughtSignature":"sig-a"}]},{"role":"user","parts":[{"functionResponse":{"id":"` + nativeID + `","name":"` + name + `","response":{"result":"a"}}}]},{"role":"model","parts":[{"functionCall":{"id":"` + nativeID + `","name":"` + name + `","args":` + argsRaw + `},"thoughtSignature":"sig-b"}]},{"role":"user","parts":[{"functionResponse":{"id":"` + nativeID + `","name":"` + name + `","response":{"result":"b"}}}]}]}}`)
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"start"}]},{"role":"model","parts":[{"functionCall":{"id":"` + stableID + `","name":"` + name + `","args":` + argsRaw + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"` + stableID + `","name":"` + name + `","response":{"result":"a"}}}]},{"role":"model","parts":[{"functionCall":{"id":"` + stableID + `","name":"` + name + `","args":` + argsRaw + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"` + stableID + `","name":"` + name + `","response":{"result":"b"}}}]}]}}`)
	items := antigravityReasoningReplayItemsFromRequest(base)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if _, _, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload), payload, items, nil,
	); handled {
		t.Fatal("single batch accepted a non-unique stable provenance ID")
	}

	got, gotChanged := applyAntigravityReasoningReplayItems(payload, items, nil)
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged || !bytes.Equal(got, want) {
		t.Fatalf("duplicate-ID segmentation differs from sequential replay\n got: %s\nwant: %s", got, want)
	}
	for _, contentIndex := range []int{1, 3} {
		path := fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", contentIndex)
		if gotID := ojson.GetBytes(got, path).String(); gotID != nativeID {
			t.Fatalf("call at contents[%d] ID = %q, want %q", contentIndex, gotID, nativeID)
		}
	}
}

func TestApplyAntigravityReasoningReplayItemsFallsBackAfterIdentityChangesContext(t *testing.T) {
	const (
		nativeID  = "call-0"
		name      = "lookup"
		argsRaw   = `{"turn":0}`
		signature = "native-call-signature"
	)
	base := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"start"}]},{"role":"model","parts":[{"functionCall":{"id":"` + nativeID + `","name":"` + name + `","args":` + argsRaw + `},"thoughtSignature":"` + signature + `"}]},{"role":"user","parts":[{"functionResponse":{"id":"` + nativeID + `","name":"` + name + `","response":{"result":"ok"}}}]},{"role":"model","parts":[{"text":"later"}]}]}}`)
	callItems := antigravityReasoningReplayItemsFromRequest(base)
	if len(callItems) != 1 {
		t.Fatalf("call items = %d, want 1", len(callItems))
	}
	stableID := util.GeminiClaudeToolUseID(nativeID, name, argsRaw)
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"start"}]},{"role":"model","parts":[{"functionCall":{"id":"` + stableID + `","name":"` + name + `","args":` + argsRaw + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"` + stableID + `","name":"` + name + `","response":{"result":"ok"}}}]},{"role":"model","parts":[{"text":"later"}]}]}}`)
	legacyThoughtItem := buildAntigravityThoughtSignatureItem(3, 0, "later-signature", "", "")
	legacyThoughtItem = antigravityReplayItemContextHashForTest(legacyThoughtItem, payload, 3)
	items := append(callItems, legacyThoughtItem)

	if _, _, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload), payload, items, nil,
	); handled {
		t.Fatal("batch path reused a context fingerprint after restoring a stable ID")
	}
	got, gotChanged := applyAntigravityReasoningReplayItems(payload, items, nil)
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
	if gotChanged != wantChanged || !bytes.Equal(got, want) {
		t.Fatalf("fallback differs from sequential replay\n got: %s\nwant: %s", got, want)
	}
	if signature := ojson.GetBytes(got, "request.contents.3.parts.0.thoughtSignature"); signature.Exists() {
		t.Fatalf("stale-context signature was applied: %s", got)
	}
}

func TestApplyAntigravityReasoningReplayItemsSegmentsLateStructuralFallback(t *testing.T) {
	const turns = 16
	base := syntheticAntigravityReplayBenchmarkPayload(1<<10, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	payload := syntheticAntigravityReplayBenchmarkPayloadWithoutSignatures(1<<10, turns)
	lastCallPath := fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", 1+(turns-1)*2)
	var errSet error
	payload, errSet = ojson.SetBytes(payload, lastCallPath, "lookup-legacy-client-id")
	if errSet != nil {
		t.Fatalf("set legacy call ID: %v", errSet)
	}
	toolSchemas := antigravityReplayToolSchemas{"lookup": {clientName: "lookup", schema: map[string]any{"type": "object"}}}

	if _, _, handled := applyAntigravityReplayItemsBatch(
		newAntigravityReplayRequestIndex(payload), payload, items, toolSchemas,
	); handled {
		t.Fatal("all-or-nothing batch unexpectedly handled a legacy identity restore")
	}
	got, gotChanged := applyAntigravityReasoningReplayItems(payload, items, toolSchemas)
	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, toolSchemas)
	if gotChanged != wantChanged || !bytes.Equal(got, want) {
		t.Fatalf("segmented fallback differs from sequential replay\n got: %s\nwant: %s", got, want)
	}
	wantLastID := fmt.Sprintf("call-%d", turns-1)
	if gotLastID := ojson.GetBytes(got, lastCallPath).String(); gotLastID != wantLastID {
		t.Fatalf("last call ID = %q, want %q", gotLastID, wantLastID)
	}
}

func TestApplyAntigravityReasoningReplayItemsBatchRejectsUnknownPartOffset(t *testing.T) {
	base := syntheticAntigravityReplayBenchmarkPayload(1<<10, 1)
	items := antigravityReasoningReplayItemsFromRequest(base)
	payload := syntheticAntigravityReplayBenchmarkPayloadWithoutSignatures(1<<10, 1)
	index := newAntigravityReplayRequestIndex(payload)
	index.contents[1].parts[0].Index = 0

	if _, _, handled := applyAntigravityReplayItemsBatch(index, payload, items, nil); handled {
		t.Fatal("batch path accepted an unknown zero part offset")
	}
}

var antigravityReplayBenchmarkItems [][]byte

func BenchmarkAntigravityReasoningReplayItemsFromRequest(b *testing.B) {
	payload := syntheticAntigravityReplayBenchmarkPayload(1<<20, 32)

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			antigravityReplayBenchmarkItems = legacyAntigravityReasoningReplayItemsFromRequest(payload)
		}
	})
	b.Run("indexed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			antigravityReplayBenchmarkItems = antigravityReasoningReplayItemsFromRequest(payload)
		}
	})
}

func BenchmarkFilterAntigravityReasoningReplayItems(b *testing.B) {
	payload := syntheticAntigravityReplayBenchmarkPayload(1<<20, 32)
	items := antigravityReasoningReplayItemsFromRequest(payload)
	if len(items) == 0 {
		b.Fatal("benchmark generated no replay items")
	}

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			antigravityReplayBenchmarkItems = legacyFilterAntigravityReasoningReplayItemsForRequestWithSchemas(payload, items, nil)
		}
	})
	b.Run("indexed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			antigravityReplayBenchmarkItems = filterAntigravityReasoningReplayItemsForRequestWithSchemas(payload, items, nil)
		}
	})
}

func syntheticAntigravityReplayBenchmarkPayload(inlineBytes, turns int) []byte {
	var payload strings.Builder
	payload.Grow(inlineBytes + turns*256)
	payload.WriteString(`{"request":{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"`)
	payload.WriteString(strings.Repeat("a", inlineBytes))
	payload.WriteString(`"}}]}`)
	for turn := range turns {
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionCall":{"id":"call-%d","name":"lookup","args":{"turn":%d}},"thoughtSignature":"sig-%d"}]}`,
			turn,
			turn,
			turn,
		)
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionResponse":{"id":"call-%d","name":"lookup","response":{"result":"ok"}}}]}`,
			turn,
		)
	}
	payload.WriteString(`]}}`)
	return []byte(payload.String())
}

func syntheticAntigravityReplayBenchmarkPayloadWithoutSignatures(inlineBytes, turns int) []byte {
	var payload strings.Builder
	payload.Grow(inlineBytes + turns*256)
	payload.WriteString(`{"request":{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"`)
	payload.WriteString(strings.Repeat("a", inlineBytes))
	payload.WriteString(`"}}]}`)
	for turn := range turns {
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionCall":{"id":"call-%d","name":"lookup","args":{"turn":%d}}}]}`,
			turn,
			turn,
		)
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionResponse":{"id":"call-%d","name":"lookup","response":{"result":"ok"}}}]}`,
			turn,
		)
	}
	payload.WriteString(`]}}`)
	return []byte(payload.String())
}

func syntheticAntigravityReplayBenchmarkPayloadWithProvenanceIDs(inlineBytes, turns int) []byte {
	var payload strings.Builder
	payload.Grow(inlineBytes + turns*320)
	payload.WriteString(`{"request":{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"`)
	payload.WriteString(strings.Repeat("a", inlineBytes))
	payload.WriteString(`"}}]}`)
	for turn := range turns {
		nativeID := fmt.Sprintf("call-%d", turn)
		argsRaw := fmt.Sprintf(`{"turn":%d}`, turn)
		stableID := util.GeminiClaudeToolUseID(nativeID, "lookup", argsRaw)
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionCall":{"id":%q,"name":"lookup","args":%s}}]}`,
			stableID,
			argsRaw,
		)
		fmt.Fprintf(
			&payload,
			`,{"role":"model","parts":[{"functionResponse":{"id":%q,"name":"lookup","response":{"result":"ok"}}}]}`,
			stableID,
		)
	}
	payload.WriteString(`]}}`)
	return []byte(payload.String())
}

// syntheticAntigravityReplayMixedPayload builds a history whose model turns mix
// thought parts, text parts and function calls, so the extracted ledger contains
// both thought_signature and function_call_part items.
func syntheticAntigravityReplayMixedPayload(turns int) []byte {
	var payload strings.Builder
	payload.WriteString(`{"request":{"systemInstruction":{"parts":[{"text":"sys"}]},"contents":[`)
	payload.WriteString(`{"role":"user","parts":[{"text":"start"}]}`)
	for turn := range turns {
		fmt.Fprintf(&payload,
			`,{"role":"model","parts":[`+
				`{"thought":true,"text":"reason-%d","thoughtSignature":"tsig-%d"},`+
				`{"text":"say-%d","thoughtSignature":"xsig-%d"},`+
				`{"functionCall":{"id":"call-%d","name":"lookup","args":{"turn":%d}},"thoughtSignature":"csig-%d"}`+
				`]}`,
			turn, turn, turn, turn, turn, turn, turn)
		fmt.Fprintf(&payload,
			`,{"role":"user","parts":[{"functionResponse":{"id":"call-%d","name":"lookup","response":{"result":"ok-%d"}}}]}`,
			turn, turn)
	}
	payload.WriteString(`]}}`)
	return []byte(payload.String())
}

func TestAntigravityReplayMergeRandomizedDifferential(t *testing.T) {
	const randomSeed = 20260811
	const turns = 6
	randomSource := rand.New(rand.NewSource(randomSeed))
	basePayload := syntheticAntigravityReplayMixedPayload(turns)

	items := legacyAntigravityReasoningReplayItemsFromRequest(basePayload)
	thoughtItems, callItems := 0, 0
	for _, item := range items {
		switch ojson.GetBytes(item, "type").String() {
		case "thought_signature":
			thoughtItems++
		case "function_call_part":
			callItems++
		}
	}
	if thoughtItems == 0 || callItems == 0 {
		t.Fatalf("ledger must mix item kinds: thought=%d call=%d", thoughtItems, callItems)
	}

	applied := 0
	for caseIndex := range 300 {
		payload := bytes.Clone(basePayload)
		for range 1 + randomSource.Intn(5) {
			turn := randomSource.Intn(turns)
			modelIndex := 1 + turn*2
			responseIndex := modelIndex + 1
			part := randomSource.Intn(3)
			var errSet error
			switch randomSource.Intn(9) {
			case 0:
				payload, errSet = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.%d.thoughtSignature", modelIndex, part))
			case 1:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.2.functionCall.args.turn", modelIndex), turn+50)
			case 2:
				payload, errSet = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.2.functionCall.id", modelIndex))
			case 3:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.1.text", modelIndex), "drifted")
			case 4:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.role", responseIndex), "model")
			case 5:
				payload, errSet = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.%d", modelIndex, part))
			case 6:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.thought", modelIndex), false)
			case 7:
				payload, errSet = ojson.SetBytes(payload, fmt.Sprintf("request.contents.%d.parts.2.functionCall.id", modelIndex), "call-0")
			case 8:
				payload, errSet = ojson.SetBytes(payload, "request.toolConfig.functionCallingConfig.mode", "ANY")
			}
			if errSet != nil {
				t.Fatalf("case %d mutation failed: %v", caseIndex, errSet)
			}
		}

		wantPayload, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
		gotPayload, gotChanged := applyAntigravityReasoningReplayItems(payload, items, nil)
		if gotChanged != wantChanged {
			t.Fatalf("seed=%d case=%d changed=%t want=%t", randomSeed, caseIndex, gotChanged, wantChanged)
		}
		if !bytes.Equal(gotPayload, wantPayload) {
			t.Fatalf("seed=%d case=%d payload differs\n got: %s\nwant: %s", randomSeed, caseIndex, gotPayload, wantPayload)
		}
		if wantChanged {
			applied++
		}
	}
	if applied == 0 {
		t.Fatal("no case applied a replay item; the differential proved nothing")
	}
	t.Logf("cases=300 casesThatApplied=%d ledgerItems=%d (thought=%d call=%d)", applied, len(items), thoughtItems, callItems)
}

// TestAntigravityReplayNonArrayPartsFailsClosed pins an INTENTIONAL behavior
// change made when the merge path moved onto the request index.
//
// gjson's Result.Array() returns a one-element slice for a value that exists but
// is neither null nor an array, so the pre-index fallback scans could "locate" a
// functionCall inside a parts OBJECT. The index only walks parts when IsArray(),
// which is what the primary ID lookup always did, so malformed parts now fail
// closed consistently instead of depending on which branch ran.
func TestAntigravityReplayNonArrayPartsFailsClosed(t *testing.T) {
	payload := []byte(`{"request":{"contents":[` +
		`{"role":"user","parts":[{"text":"hi"}]},` +
		`{"role":"model","parts":{"functionCall":{"name":"lookup","args":{"value":1}}}}` +
		`]}}`)
	items := [][]byte{
		[]byte(`{"type":"function_call_part","contentIndex":1,"partIndex":0,"name":"lookup","call_id":"call-1","args":{"value":1},"thoughtSignature":"sig-x"}`),
	}

	if kept := filterAntigravityReasoningReplayItemsForRequestWithSchemas(payload, items, nil); len(kept) != 0 {
		t.Fatalf("malformed parts must not yield an eligible item, kept=%d", len(kept))
	}
	got, changed := applyAntigravityReasoningReplayItems(payload, items, nil)
	if changed || !bytes.Equal(got, payload) {
		t.Fatalf("malformed parts must not be mutated: changed=%t body=%s", changed, got)
	}
	// The legacy oracle accepted the item at the filter layer but could not write
	// it either, so the observable end state was already identical.
	if _, legacyChanged := legacyApplyAntigravityReasoningReplayItems(payload, items, nil); legacyChanged {
		t.Fatal("legacy oracle unexpectedly mutated malformed parts")
	}
}

// TestAntigravityReplayLegacyItemWithoutTargetHash covers the positional
// fallback used by pre-targetHash cache entries. Such an item carries no proof
// of which part owns the signature, so it must attach to the LAST semantic part
// of the model content (the streamed chunks collapse into one part on replay),
// and only when the context fingerprint still matches.
func TestAntigravityReplayLegacyItemWithoutTargetHash(t *testing.T) {
	payload := []byte(`{"request":{"contents":[` +
		`{"role":"user","parts":[{"text":"ask"}]},` +
		`{"role":"model","parts":[{"text":"chunk-a"},{"text":"chunk-b"},{"text":"chunk-c"}]}` +
		`]}}`)
	const signature = "legacy-positional-signature-12345"
	// partIndex 7 is out of range on purpose: legacy entries pointed at a
	// streamed signature-only part that no longer exists.
	item := buildAntigravityThoughtSignatureItem(1, 7, signature, "", "")
	item = antigravityReplayItemContextHashForTest(item, payload, 1)
	if ojson.GetBytes(item, "targetHash").Exists() {
		t.Fatal("this test must exercise the no-targetHash path")
	}

	got, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
	if !changed {
		t.Fatalf("legacy positional item was not applied: %s", got)
	}
	if sig := ojson.GetBytes(got, "request.contents.1.parts.2.thoughtSignature").String(); sig != signature {
		t.Fatalf("signature must attach to the LAST semantic part, got parts.2=%q body=%s", sig, got)
	}
	for _, path := range []string{"request.contents.1.parts.0.thoughtSignature", "request.contents.1.parts.1.thoughtSignature"} {
		if ojson.GetBytes(got, path).Exists() {
			t.Fatalf("signature leaked to %s: %s", path, got)
		}
	}

	want, wantChanged := legacyApplyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
	if wantChanged != changed || !bytes.Equal(want, got) {
		t.Fatalf("legacy oracle disagrees\n got: %s\nwant: %s", got, want)
	}

	// Context drift must reject the positional guess entirely.
	drifted, errSet := ojson.SetBytes(payload, "request.contents.0.parts.0.text", "different question")
	if errSet != nil {
		t.Fatal(errSet)
	}
	driftedOut, driftedChanged := applyAntigravityReasoningReplayItems(drifted, [][]byte{item}, nil)
	if driftedChanged || !bytes.Equal(driftedOut, drifted) {
		t.Fatalf("context drift must reject a positional legacy item: changed=%t body=%s", driftedChanged, driftedOut)
	}
}

// BenchmarkApplyAntigravityReasoningReplayItems measures the WRITE path, where
// every ledger item actually mutates the payload. This is the worst case for the
// request index because it is rebuilt after each mutation.
func BenchmarkApplyAntigravityReasoningReplayItems(b *testing.B) {
	const turns = 32
	base := syntheticAntigravityReplayBenchmarkPayload(1<<20, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	if len(items) != turns {
		b.Fatalf("items = %d, want %d", len(items), turns)
	}
	payload := base
	for turn := range turns {
		var err error
		payload, err = ojson.DeleteBytes(payload, fmt.Sprintf("request.contents.%d.parts.0.thoughtSignature", 1+turn*2))
		if err != nil {
			b.Fatal(err)
		}
	}
	if _, changed := applyAntigravityReasoningReplayItems(payload, items, nil); !changed {
		b.Fatal("benchmark payload applies nothing")
	}

	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = legacyApplyAntigravityReasoningReplayItems(payload, items, nil)
		}
	})
	b.Run("indexed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = applyAntigravityReasoningReplayItems(payload, items, nil)
		}
	})
}

func BenchmarkApplyAntigravityReasoningReplayItemsLargeBatch(b *testing.B) {
	const (
		inlineBytes = 10 << 20
		turns       = 161
	)
	base := syntheticAntigravityReplayBenchmarkPayload(inlineBytes, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	if len(items) != turns {
		b.Fatalf("items = %d, want %d", len(items), turns)
	}
	payload := syntheticAntigravityReplayBenchmarkPayloadWithProvenanceIDs(inlineBytes, turns)
	if _, changed := applyAntigravityReasoningReplayItems(payload, items, nil); !changed {
		b.Fatal("benchmark payload applies nothing")
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for b.Loop() {
		_, _ = applyAntigravityReasoningReplayItems(payload, items, nil)
	}
}

func BenchmarkApplyAntigravityReasoningReplayItemsLargeSegmentedFallback(b *testing.B) {
	const (
		inlineBytes = 10 << 20
		turns       = 161
	)
	base := syntheticAntigravityReplayBenchmarkPayload(inlineBytes, turns)
	items := antigravityReasoningReplayItemsFromRequest(base)
	payload := syntheticAntigravityReplayBenchmarkPayloadWithoutSignatures(inlineBytes, turns)
	lastCallPath := fmt.Sprintf("request.contents.%d.parts.0.functionCall.id", 1+(turns-1)*2)
	var errSet error
	payload, errSet = ojson.SetBytes(payload, lastCallPath, "lookup-legacy-client-id")
	if errSet != nil {
		b.Fatalf("set legacy call ID: %v", errSet)
	}
	toolSchemas := antigravityReplayToolSchemas{"lookup": {clientName: "lookup", schema: map[string]any{"type": "object"}}}
	if _, changed := applyAntigravityReasoningReplayItems(payload, items, toolSchemas); !changed {
		b.Fatal("benchmark payload applies nothing")
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for b.Loop() {
		_, _ = applyAntigravityReasoningReplayItems(payload, items, toolSchemas)
	}
}

func TestApplyAntigravityReasoningReplayItems_PreservesContextHashRejectionLoggingAcrossRebuilds(t *testing.T) {
	hook := newSignatureDebugHook(t)

	nativeID2 := "native-call-2"
	name2 := "search"
	args2 := `{"q":"go"}`
	opaqueID2 := util.GeminiClaudeToolUseID(nativeID2, name2, args2)

	payload := []byte(fmt.Sprintf(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"exec","args":{"cmd":"ls"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"exec","response":{"result":"ok"}}}]},
		{"role":"model","parts":[{"functionCall":{"id":%q,"name":%q,"args":%s}}]},
		{"role":"user","parts":[{"functionResponse":{"id":%q,"name":%q,"response":{"result":"done"}}}]}
	]}}`, opaqueID2, name2, args2, opaqueID2, name2))

	item1 := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)
	item2 := []byte(fmt.Sprintf(`{"type":"function_call_part","call_id":%q,"name":%q,"args":%s,"thoughtSignature":"sig-2"}`, nativeID2, name2, args2))
	item3 := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-3","contextHash":"wrong-hash-2"}`)

	toolSchemas := antigravityReplayToolSchemas{"search": {clientName: "search", schema: map[string]any{"type": "object"}}}
	updated, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item1, item2, item3}, toolSchemas)
	if !changed {
		t.Fatal("expected item2 to apply and change payload")
	}
	if !strings.Contains(string(updated), nativeID2) {
		t.Fatalf("expected payload to have restored %q, got: %s", nativeID2, string(updated))
	}

	detailCount := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if strings.HasPrefix(entry.Message, "antigravity replay: suppressed repeated context-hash rejections") {
			t.Fatalf("standalone suppressed summary log should no longer be emitted: %q", entry.Message)
		}
		if strings.Contains(entry.Message, "context hash rejected") {
			detailCount++
			expected := `antigravity replay: context hash rejected 1 part (first="exec" at contents[1].parts[0], opaque_id=false, batch=3, seq=2)`
			if entry.Message != expected {
				t.Fatalf("expected log %q, got %q", expected, entry.Message)
			}
		}
	}

	if detailCount != 1 {
		t.Fatalf("expected exactly 1 merged rejection log, got %d", detailCount)
	}
}

func TestApplyAntigravityReasoningReplayItems_MultiPartContextHashRejectionLogging(t *testing.T) {
	hook := newSignatureDebugHook(t)

	payload := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"exec","args":{"cmd":"ls"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"exec","response":{"result":"ok"}}}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-2","name":"read","args":{"path":"a.txt"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"read","response":{"result":"content"}}}]}
	]}}`)

	item1 := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)
	item2 := []byte(`{"type":"function_call_part","call_id":"call-2","name":"read","args":{"path":"a.txt"},"thoughtSignature":"sig-2","contextHash":"wrong-hash-2"}`)

	toolSchemas := antigravityReplayToolSchemas{
		"exec": {clientName: "exec", schema: map[string]any{"type": "object"}},
		"read": {clientName: "read", schema: map[string]any{"type": "object"}},
	}
	_, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item1, item2}, toolSchemas)
	if changed {
		t.Fatal("expected payload not to change")
	}

	execCount := 0
	readCount := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if strings.Contains(entry.Message, `first="exec"`) {
			execCount++
			expected := `antigravity replay: context hash rejected 1 part (first="exec" at contents[1].parts[0], opaque_id=false, batch=1, seq=1)`
			if entry.Message != expected {
				t.Fatalf("expected exec log %q, got %q", expected, entry.Message)
			}
		}
		if strings.Contains(entry.Message, `first="read"`) {
			readCount++
			expected := `antigravity replay: context hash rejected 1 part (first="read" at contents[3].parts[0], opaque_id=false, batch=1, seq=1)`
			if entry.Message != expected {
				t.Fatalf("expected read log %q, got %q", expected, entry.Message)
			}
		}
	}

	if execCount != 1 || readCount != 1 {
		t.Fatalf("expected 1 exec log and 1 read log for different tools, got exec=%d read=%d", execCount, readCount)
	}
}

func TestApplyAntigravityReasoningReplayItems_SameToolMultiPartContextHashRejectionAggregates(t *testing.T) {
	hook := newSignatureDebugHook(t)

	payload := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"exec","args":{"cmd":"ls"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"exec","response":{"result":"ok"}}}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-2","name":"exec","args":{"cmd":"pwd"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"exec","response":{"result":"/app"}}}]}
	]}}`)

	item1 := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)
	item2 := []byte(`{"type":"function_call_part","call_id":"call-2","name":"exec","args":{"cmd":"pwd"},"thoughtSignature":"sig-2","contextHash":"wrong-hash-2"}`)

	toolSchemas := antigravityReplayToolSchemas{"exec": {clientName: "exec", schema: map[string]any{"type": "object"}}}
	_, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item1, item2}, toolSchemas)
	if changed {
		t.Fatal("expected payload not to change")
	}

	detailCount := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if strings.Contains(entry.Message, "context hash rejected") {
			detailCount++
			expected := `antigravity replay: context hash rejected 2 parts (first="exec" at contents[1].parts[0], opaque_id=false, batch=2, seq=2)`
			if entry.Message != expected {
				t.Fatalf("expected log %q, got %q", expected, entry.Message)
			}
		}
	}

	if detailCount != 1 {
		t.Fatalf("expected exactly 1 aggregated log for same tool across multiple parts, got %d", detailCount)
	}
}

func TestApplyAntigravityReasoningReplayItems_SameToolDifferentOpaqueIDTypesRemainSeparate(t *testing.T) {
	hook := newSignatureDebugHook(t)

	nativeID := "call-2"
	name := "exec"
	args := `{"cmd":"pwd"}`
	opaqueID := util.GeminiClaudeToolUseID(nativeID, name, args)
	payload := []byte(fmt.Sprintf(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":%q,"args":{"cmd":"ls"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":%q,"response":{"result":"ok"}}}]},
		{"role":"model","parts":[{"functionCall":{"id":%q,"name":%q,"args":%s}}]},
		{"role":"user","parts":[{"functionResponse":{"id":%q,"name":%q,"response":{"result":"/app"}}}]}
	]}}`, name, name, opaqueID, name, args, opaqueID, name))

	item1 := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)
	item2 := []byte(fmt.Sprintf(`{"type":"function_call_part","call_id":%q,"name":%q,"args":%s,"thoughtSignature":"sig-2","contextHash":"wrong-hash-2"}`, nativeID, name, args))

	_, _ = applyAntigravityReasoningReplayItems(payload, [][]byte{item1, item2}, antigravityReplayToolSchemas{
		"exec": {clientName: "exec", schema: map[string]any{"type": "object"}},
	})

	entries := make([]string, 0, 2)
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.DebugLevel && strings.Contains(entry.Message, "context hash rejected") {
			entries = append(entries, entry.Message)
		}
	}
	expected := []string{
		`antigravity replay: context hash rejected 1 part (first="exec" at contents[1].parts[0], opaque_id=false, batch=1, seq=1)`,
		`antigravity replay: context hash rejected 1 part (first="exec" at contents[3].parts[0], opaque_id=true, batch=1, seq=0)`,
	}
	if len(entries) != len(expected) {
		t.Fatalf("expected %d separate logs, got %d: %v", len(expected), len(entries), entries)
	}
	for index, got := range entries {
		if got != expected[index] {
			t.Fatalf("log[%d] = %q, want %q", index, got, expected[index])
		}
	}
}

func TestApplyAntigravityReasoningReplayItems_SingleContextHashRejectionLogs(t *testing.T) {
	hook := newSignatureDebugHook(t)

	payload := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"exec","args":{"cmd":"ls"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"exec","response":{"result":"ok"}}}]}
	]}}`)

	item := []byte(`{"type":"function_call_part","call_id":"call-1","name":"exec","args":{"cmd":"ls"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)

	toolSchemas := antigravityReplayToolSchemas{"exec": {clientName: "exec", schema: map[string]any{"type": "object"}}}
	_, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, toolSchemas)
	if changed {
		t.Fatal("expected payload to remain unchanged on rejection")
	}

	detailCount := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel {
			continue
		}
		if strings.Contains(entry.Message, "context hash rejected") {
			detailCount++
			expected := `antigravity replay: context hash rejected 1 part (first="exec" at contents[1].parts[0], opaque_id=false, batch=1, seq=1)`
			if entry.Message != expected {
				t.Fatalf("expected log %q, got %q", expected, entry.Message)
			}
		}
	}

	if detailCount != 1 {
		t.Fatalf("expected exactly 1 detailed rejection log, got %d", detailCount)
	}
}

func TestApplyAntigravityReasoningReplayItems_ContextHashRejectionSkipsBatchRetry(t *testing.T) {
	hook := newSignatureDebugHook(t)

	payload := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"first prompt"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-ok","name":"exec","args":{"cmd":"pwd"}},"thoughtSignature":"sig-ok"}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-ok","name":"exec","response":{"result":"/app"}}}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"tool_call","args":{"id":"web_search"}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"tool_call","response":{"result":"ok"}}}]}
	]}}`)

	applied := []byte(`{"type":"function_call_part","call_id":"call-ok","name":"exec","args":{"cmd":"pwd"},"thoughtSignature":"sig-ok"}`)
	rejected := []byte(`{"type":"function_call_part","call_id":"call-1","name":"tool_call","args":{"id":"web_search"},"thoughtSignature":"sig-1","contextHash":"wrong-hash-1"}`)
	toolSchemas := antigravityReplayToolSchemas{
		"exec":      {clientName: "exec", schema: map[string]any{"type": "object"}},
		"tool_call": {clientName: "tool_call", schema: map[string]any{"type": "object"}},
	}
	_, _ = applyAntigravityReasoningReplayItems(payload, [][]byte{applied, rejected}, toolSchemas)

	detailCount := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != log.DebugLevel || !strings.Contains(entry.Message, "context hash rejected") {
			continue
		}
		detailCount++
		expected := `antigravity replay: context hash rejected 1 part (first="tool_call" at contents[3].parts[0], opaque_id=false, batch=1, seq=1)`
		if entry.Message != expected {
			t.Fatalf("expected log %q, got %q", expected, entry.Message)
		}
	}
	if detailCount != 1 {
		t.Fatalf("expected exactly 1 rejection log, got %d", detailCount)
	}
}

func TestAntigravityReplayRequestIndexPendingModelContentIndex(t *testing.T) {
	tests := []struct {
		name              string
		payload           string
		wantContentIndex  int
		wantBasePartIndex int
	}{
		{
			name: "trailing model part with null functionResponse appends to last model turn",
			payload: `{"request":{"contents":[
				{"role":"user","parts":[{"text":"hi"}]},
				{"role":"model","parts":[{"text":"partial","functionResponse":null}]}
			]}}`,
			wantContentIndex:  1,
			wantBasePartIndex: 1,
		},
		{
			name: "trailing model part with null snake_case function_response appends to last model turn",
			payload: `{"request":{"contents":[
				{"role":"user","parts":[{"text":"hi"}]},
				{"role":"model","parts":[{"text":"partial","function_response":null}]}
			]}}`,
			wantContentIndex:  1,
			wantBasePartIndex: 1,
		},
		{
			name: "trailing model part with non-object functionResponse appends to last model turn",
			payload: `{"request":{"contents":[
				{"role":"user","parts":[{"text":"hi"}]},
				{"role":"model","parts":[{"text":"partial","functionResponse":"invalid"}]}
			]}}`,
			wantContentIndex:  1,
			wantBasePartIndex: 1,
		},
		{
			name: "trailing model turn with camelCase functionResponse starts new model turn",
			payload: `{"request":{"contents":[
				{"role":"user","parts":[{"text":"hi"}]},
				{"role":"model","parts":[{"functionResponse":{"id":"call-1","name":"lookup","response":{"result":"ok"}}}]}
			]}}`,
			wantContentIndex:  2,
			wantBasePartIndex: 0,
		},
		{
			name: "trailing model turn with snake_case function_response starts new model turn",
			payload: `{"request":{"contents":[
				{"role":"user","parts":[{"text":"hi"}]},
				{"role":"model","parts":[{"function_response":{"id":"call-1","name":"lookup","response":{"result":"ok"}}}]}
			]}}`,
			wantContentIndex:  2,
			wantBasePartIndex: 0,
		},
	}

	scope := antigravityReasoningReplayScope{modelName: "gemini-test", sessionKey: "session:pending-index"}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.payload)
			index := newAntigravityReplayRequestIndex(raw)
			gotContentIndex, gotBasePartIndex := index.pendingModelContentIndex()
			if gotContentIndex != tc.wantContentIndex || gotBasePartIndex != tc.wantBasePartIndex {
				t.Fatalf("pendingModelContentIndex() = (%d, %d), want (%d, %d)", gotContentIndex, gotBasePartIndex, tc.wantContentIndex, tc.wantBasePartIndex)
			}

			acc := newAntigravityReasoningReplayAccumulator(scope, raw)
			if acc == nil {
				t.Fatal("accumulator is nil")
			}
			if acc.contentIndex != tc.wantContentIndex || acc.nextPartIndex != tc.wantBasePartIndex {
				t.Fatalf("accumulator (contentIndex, nextPartIndex) = (%d, %d), want (%d, %d)", acc.contentIndex, acc.nextPartIndex, tc.wantContentIndex, tc.wantBasePartIndex)
			}
			if wantHash := index.contextFingerprint(tc.wantContentIndex); acc.responseContextHash != wantHash {
				t.Fatalf("accumulator responseContextHash = %q, want %q", acc.responseContextHash, wantHash)
			}
		})
	}
}

func TestAntigravityHasThoughtSignatureAt_RecognizesSnakeCase(t *testing.T) {
	kind, hash := antigravityReplayPartFingerprint(ojson.Parse(`{"text":"answer"}`))
	item := []byte(fmt.Sprintf(
		`{"type":"thought_signature","contentIndex":1,"partIndex":0,"targetKind":%q,"targetHash":%q,"targetOccurrence":0,"thoughtSignature":"sig-replay"}`,
		kind,
		hash,
	))

	t.Run("native_snake_case_skips_filter_batch_and_sequential", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"answer","thought_signature":"sig-existing"}]}]}}`)
		index := newAntigravityReplayRequestIndex(payload)
		itemResult := ojson.ParseBytes(item)

		if !index.hasThoughtSignatureAt(itemResult) {
			t.Fatal("expected hasThoughtSignatureAt to recognize snake_case thought_signature")
		}
		if filtered := filterAntigravityReasoningReplayItemsForRequestWithIndex(index, [][]byte{item}, nil); len(filtered) != 0 {
			t.Fatalf("expected item to be filtered out, got %d items", len(filtered))
		}

		gotBatch, changedBatch := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
		if changedBatch {
			t.Fatalf("expected batch replay to leave snake_case thought_signature untouched, got %s", gotBatch)
		}
		if ojson.GetBytes(gotBatch, "request.contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("unexpected duplicate camelCase thoughtSignature injected by batch replay: %s", gotBatch)
		}

		gotSeq, changedSeq := insertAntigravityReasoningReplayItemsWithSchemas(index, payload, [][]byte{item}, nil)
		if changedSeq {
			t.Fatalf("expected sequential replay to leave snake_case thought_signature untouched, got %s", gotSeq)
		}
		if ojson.GetBytes(gotSeq, "request.contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("unexpected duplicate camelCase thoughtSignature injected by sequential replay: %s", gotSeq)
		}
	})

	t.Run("bypass_sentinel_in_snake_case_is_not_native", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"answer","thought_signature":"skip_thought_signature_validator"}]}]}}`)
		index := newAntigravityReplayRequestIndex(payload)
		if index.hasThoughtSignatureAt(ojson.ParseBytes(item)) {
			t.Fatal("expected skip_thought_signature_validator in thought_signature not to count as native signature")
		}

		gotBatch, changedBatch := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
		if !changedBatch {
			t.Fatal("expected batch replay to replace snake_case bypass sentinel")
		}
		pBatch := ojson.GetBytes(gotBatch, "request.contents.1.parts.0")
		if pBatch.Get("thoughtSignature").String() != "sig-replay" || pBatch.Get("thought_signature").Exists() {
			t.Fatalf("expected canonical thoughtSignature without stale thought_signature in batch replay, got %s", pBatch.Raw)
		}

		gotSeq, changedSeq := insertAntigravityReasoningReplayItemsWithSchemas(index, payload, [][]byte{item}, nil)
		if !changedSeq {
			t.Fatal("expected sequential replay to replace snake_case bypass sentinel")
		}
		pSeq := ojson.GetBytes(gotSeq, "request.contents.1.parts.0")
		if pSeq.Get("thoughtSignature").String() != "sig-replay" || pSeq.Get("thought_signature").Exists() {
			t.Fatalf("expected canonical thoughtSignature without stale thought_signature in sequential replay, got %s", pSeq.Raw)
		}
	})
}

func TestAntigravityReplayPartFingerprint_NullAndSnakeCaseToolKeys(t *testing.T) {
	wantTextKind, wantTextHash := antigravityReplayPartFingerprint(ojson.Parse(`{"text":"hello"}`))
	if wantTextKind != "text" || wantTextHash == "" {
		t.Fatalf("expected baseline text fingerprint, got (%q, %q)", wantTextKind, wantTextHash)
	}
	wantThoughtKind, wantThoughtHash := antigravityReplayPartFingerprint(ojson.Parse(`{"thought":true,"text":"plan"}`))
	if wantThoughtKind != "thought" || wantThoughtHash == "" {
		t.Fatalf("expected baseline thought fingerprint, got (%q, %q)", wantThoughtKind, wantThoughtHash)
	}

	nullCases := []struct {
		name     string
		raw      string
		wantKind string
		wantHash string
	}{
		{name: "text_with_null_functionCall", raw: `{"text":"hello","functionCall":null}`, wantKind: wantTextKind, wantHash: wantTextHash},
		{name: "text_with_null_function_call", raw: `{"text":"hello","function_call":null}`, wantKind: wantTextKind, wantHash: wantTextHash},
		{name: "text_with_null_functionResponse", raw: `{"text":"hello","functionResponse":null}`, wantKind: wantTextKind, wantHash: wantTextHash},
		{name: "text_with_null_function_response", raw: `{"text":"hello","function_response":null}`, wantKind: wantTextKind, wantHash: wantTextHash},
		{name: "thought_with_null_tool_keys", raw: `{"thought":true,"text":"plan","functionCall":null,"functionResponse":null}`, wantKind: wantThoughtKind, wantHash: wantThoughtHash},
	}
	for _, tc := range nullCases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotHash := antigravityReplayPartFingerprint(ojson.Parse(tc.raw))
			if gotKind != tc.wantKind || gotHash != tc.wantHash {
				t.Fatalf("antigravityReplayPartFingerprint(%s) = (%q, %q), want (%q, %q)", tc.raw, gotKind, gotHash, tc.wantKind, tc.wantHash)
			}
		})
	}

	toolCases := []struct {
		name string
		raw  string
	}{
		{name: "camel_functionCall_object", raw: `{"functionCall":{"name":"read","args":{}},"text":"ignored"}`},
		{name: "snake_function_call_object", raw: `{"function_call":{"name":"read","args":{}},"text":"ignored"}`},
		{name: "camel_functionResponse_object", raw: `{"functionResponse":{"name":"read","response":{}},"text":"ignored"}`},
		{name: "snake_function_response_object", raw: `{"function_response":{"name":"read","response":{}},"text":"ignored"}`},
	}
	for _, tc := range toolCases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotHash := antigravityReplayPartFingerprint(ojson.Parse(tc.raw))
			if gotKind != "" || gotHash != "" {
				t.Fatalf("expected empty fingerprint for tool part %s, got (%q, %q)", tc.raw, gotKind, gotHash)
			}
		})
	}

	t.Run("replay_injects_signature_onto_text_part_with_null_functionCall", func(t *testing.T) {
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"hello","functionCall":null}]}]}}`)
		item := []byte(fmt.Sprintf(
			`{"type":"thought_signature","contentIndex":1,"partIndex":0,"targetKind":%q,"targetHash":%q,"targetOccurrence":0,"thoughtSignature":"sig-replay"}`,
			wantTextKind,
			wantTextHash,
		))
		got, changed := applyAntigravityReasoningReplayItems(payload, [][]byte{item}, nil)
		if !changed {
			t.Fatal("expected replay to inject thoughtSignature onto text part with null functionCall")
		}
		if gotSig := ojson.GetBytes(got, "request.contents.1.parts.0.thoughtSignature").String(); gotSig != "sig-replay" {
			t.Fatalf("replayed thoughtSignature = %q, want %q (payload=%s)", gotSig, "sig-replay", got)
		}
	})

	t.Run("capture_from_request_and_response_with_null_functionCall_replays_signature", func(t *testing.T) {
		signedReq := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"hello","functionCall":null,"thoughtSignature":"sig-from-req"}]}]}}`)
		reqItems := antigravityReasoningReplayItemsFromRequest(signedReq)
		if len(reqItems) != 1 || ojson.GetBytes(reqItems[0], "type").String() != "thought_signature" {
			t.Fatalf("expected 1 thought_signature item from request capture, got %d (%q)", len(reqItems), reqItems)
		}

		unsignedReq := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"hello","functionCall":null}]}]}}`)
		gotFromReq, changedFromReq := applyAntigravityReasoningReplayItems(unsignedReq, reqItems, nil)
		if !changedFromReq || ojson.GetBytes(gotFromReq, "request.contents.1.parts.0.thoughtSignature").String() != "sig-from-req" {
			t.Fatalf("expected request-captured signature to replay onto null functionCall text part, changed=%v payload=%s", changedFromReq, gotFromReq)
		}

		turn1Req := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-3.6-flash-high", sessionKey: "session:null-fc-observe"}
		acc := newAntigravityReasoningReplayAccumulator(scope, turn1Req)
		acc.ObserveSSELine([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello","functionCall":null,"thoughtSignature":"sig-from-sse"}]},"finishReason":"STOP"}]}}`))
		respItems := acc.items
		if len(respItems) != 1 || ojson.GetBytes(respItems[0], "type").String() != "thought_signature" {
			t.Fatalf("expected 1 thought_signature item from response capture, got %d (%q)", len(respItems), respItems)
		}
		gotFromResp, changedFromResp := applyAntigravityReasoningReplayItems(unsignedReq, respItems, nil)
		if !changedFromResp || ojson.GetBytes(gotFromResp, "request.contents.1.parts.0.thoughtSignature").String() != "sig-from-sse" {
			t.Fatalf("expected response-captured signature to replay onto null functionCall text part, changed=%v payload=%s", changedFromResp, gotFromResp)
		}
	})

	t.Run("continuation_counts_existing_null_functionCall_text_part_occurrence", func(t *testing.T) {
		contReq := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"hello","functionCall":null}]}]}}`)
		scope := antigravityReasoningReplayScope{modelName: "gemini-3.6-flash-high", sessionKey: "session:null-fc-cont"}
		acc := newAntigravityReasoningReplayAccumulator(scope, contReq)
		acc.ObserveSSELine([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello","thoughtSignature":"sig-second"}]},"finishReason":"STOP"}]}}`))
		if len(acc.items) != 1 {
			t.Fatalf("expected 1 captured continuation item, got %d (%q)", len(acc.items), acc.items)
		}
		if occ := ojson.GetBytes(acc.items[0], "targetOccurrence").Int(); occ != 1 {
			t.Fatalf("continuation targetOccurrence = %d, want 1 (item=%s)", occ, acc.items[0])
		}

		replayReq := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"hello","functionCall":null},{"text":"hello"}]}]}}`)
		got, changed := applyAntigravityReasoningReplayItems(replayReq, acc.items, nil)
		if !changed {
			t.Fatalf("expected continuation signature to replay onto second part, payload=%s", got)
		}
		if ojson.GetBytes(got, "request.contents.1.parts.0.thoughtSignature").Exists() {
			t.Fatalf("unexpected signature attached to first part instead of continuation part: %s", got)
		}
		if gotSig := ojson.GetBytes(got, "request.contents.1.parts.1.thoughtSignature").String(); gotSig != "sig-second" {
			t.Fatalf("second part thoughtSignature = %q, want %q (payload=%s)", gotSig, "sig-second", got)
		}
	})

	t.Run("snake_case_tool_object_signature_does_not_leak_to_preceding_text_part", func(t *testing.T) {
		payloadFC := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"intro"},{"function_call":{"name":"read","args":{"path":"a.go"}},"text":"ignored","thoughtSignature":"sig-fc"}]}]}}`)
		itemsFC := antigravityReasoningReplayItemsFromRequest(payloadFC)
		for _, item := range itemsFC {
			if ojson.GetBytes(item, "type").String() == "thought_signature" {
				t.Fatalf("snake_case function_call signature leaked as thought_signature item onto preceding text: %s", item)
			}
		}
		if len(itemsFC) != 1 || ojson.GetBytes(itemsFC[0], "type").String() != "function_call_part" || ojson.GetBytes(itemsFC[0], "thoughtSignature").String() != "sig-fc" {
			t.Fatalf("expected 1 function_call_part item with sig-fc, got %d (%q)", len(itemsFC), itemsFC)
		}

		payloadFR := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"prompt"}]},{"role":"model","parts":[{"text":"intro"},{"function_response":{"name":"read","response":{"ok":true}},"text":"ignored","thoughtSignature":"sig-fr"}]}]}}`)
		itemsFR := antigravityReasoningReplayItemsFromRequest(payloadFR)
		if len(itemsFR) != 0 {
			t.Fatalf("snake_case function_response signature leaked onto preceding text: %q", itemsFR)
		}
	})
}
