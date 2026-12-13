package helps

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

var benchmarkSanitizeCodexInputItemIDsOutput []byte

func TestSanitizeCodexInputItemIDsBoundaries(t *testing.T) {
	id64 := strings.Repeat("a", 64)
	id65 := strings.Repeat("b", 65)
	unicode65 := strings.Repeat("界", 65)
	body := []byte(`{"input":[{"id":"` + id64 + `"},{"id":"` + id65 + `"},{"id":"` + unicode65 + `"}]}`)

	got := SanitizeCodexInputItemIDs(body)

	if actual := ojson.GetBytes(got, "input.0.id").String(); actual != id64 {
		t.Fatalf("64-character ID changed: %q", actual)
	}
	for _, path := range []string{"input.1.id", "input.2.id"} {
		actual := ojson.GetBytes(got, path).String()
		if len([]rune(actual)) != 64 {
			t.Fatalf("%s length = %d, want 64: %q", path, len([]rune(actual)), actual)
		}
		if !isPortableToolCallID(actual) {
			t.Fatalf("%s = %q, contains invalid Codex ID characters", path, actual)
		}
	}
}

func TestSanitizeCodexInputItemIDsSanitizesInvalidCharacters(t *testing.T) {
	overlongPlusSlash := "msg_" + strings.Repeat("A", 30) + "+/" + strings.Repeat("A", 414)
	overlongSlashPlus := "msg_" + strings.Repeat("A", 30) + "/+" + strings.Repeat("A", 414)
	overlongUnprefixedPlusSlash := strings.Repeat("A", 30) + "+/" + strings.Repeat("A", 414)
	overlongTailPlus := "msg_" + strings.Repeat("B", 100) + "+" + strings.Repeat("B", 100)
	overlongTailSlash := "msg_" + strings.Repeat("B", 100) + "/" + strings.Repeat("B", 100)

	body := []byte(`{"input":[` +
		`{"type":"message","role":"assistant","id":"` + overlongPlusSlash + `","content":[{"type":"output_text","text":"Hello"}]},` +
		`{"type":"message","role":"assistant","id":"` + overlongSlashPlus + `","content":[{"type":"output_text","text":"World"}]},` +
		`{"type":"message","role":"assistant","id":"` + overlongUnprefixedPlusSlash + `","content":[{"type":"output_text","text":"Unprefixed"}]},` +
		`{"type":"message","role":"assistant","id":"` + overlongTailPlus + `","content":[{"type":"output_text","text":"Tail plus"}]},` +
		`{"type":"message","role":"assistant","id":"` + overlongTailSlash + `","content":[{"type":"output_text","text":"Tail slash"}]},` +
		`{"type":"message","role":"assistant","id":"msg_short+id/with=chars","content":[{"type":"output_text","text":"Short"}]},` +
		`{"type":"message","role":"assistant","id":"msg_short_id_with_chars","content":[{"type":"output_text","text":"Short existing"}]},` +
		`{"type":"function_call","id":"call:0+1/2","call_id":"call-1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","id":"fco:0+1/2","call_id":"call-1","output":"ok"},` +
		`{"type":"tool_search_call","id":"ts_call+1/2","call_id":"call-2","execution":"client"}` +
		`]}`)

	first := SanitizeCodexInputItemIDs(body)
	second := SanitizeCodexInputItemIDs(body)
	normalizedAgain := SanitizeCodexInputItemIDs(first)

	if string(first) != string(second) {
		t.Fatalf("invalid character normalization is not deterministic: first=%s second=%s", first, second)
	}
	if string(first) != string(normalizedAgain) {
		t.Fatalf("invalid character normalization is not idempotent: first=%s normalized_again=%s", first, normalizedAgain)
	}

	items := ojson.GetBytes(first, "input").Array()
	if len(items) != 10 {
		t.Fatalf("input length = %d, want 10", len(items))
	}

	seen := make(map[string]int, len(items))
	expectedPrefixes := []string{"msg_", "msg_", "msg_", "msg_", "msg_", "msg_", "msg_", "fc_", "fco_", "tsc_"}
	for idx, item := range items {
		actual := item.Get("id").String()
		if !isPortableToolCallID(actual) {
			t.Fatalf("input.%d.id = %q, contains invalid Codex ID characters", idx, actual)
		}
		if len([]rune(actual)) > codexInputItemIDLimit {
			t.Fatalf("input.%d.id length = %d, want at most %d: %q", idx, len([]rune(actual)), codexInputItemIDLimit, actual)
		}
		if !strings.HasPrefix(actual, expectedPrefixes[idx]) {
			t.Fatalf("input.%d.id = %q, want prefix %q", idx, actual, expectedPrefixes[idx])
		}
		if prevIdx, exists := seen[actual]; exists {
			t.Fatalf("input.%d.id collided with input.%d.id: %q", idx, prevIdx, actual)
		}
		seen[actual] = idx
	}
	if got := items[6].Get("id").String(); got != "msg_short_id_with_chars" {
		t.Fatalf("existing valid ID changed: got %q, want msg_short_id_with_chars", got)
	}

	repeatedBody := []byte(`{"input":[` +
		`{"type":"message","role":"assistant","id":"` + overlongPlusSlash + `"},` +
		`{"type":"message","role":"assistant","id":"` + overlongPlusSlash + `"},` +
		`{"type":"message","role":"assistant","id":"msg_short+repeat/id"},` +
		`{"type":"message","role":"assistant","id":"msg_short+repeat/id"}` +
		`]}`)
	repeatedGot := SanitizeCodexInputItemIDs(repeatedBody)
	if id0, id1 := ojson.GetBytes(repeatedGot, "input.0.id").String(), ojson.GetBytes(repeatedGot, "input.1.id").String(); id0 != id1 || !isPortableToolCallID(id0) {
		t.Fatalf("repeated overlong invalid IDs did not map stably: %q vs %q", id0, id1)
	}
	if id2, id3 := ojson.GetBytes(repeatedGot, "input.2.id").String(), ojson.GetBytes(repeatedGot, "input.3.id").String(); id2 != id3 || id2 != "msg_short_repeat_id" {
		t.Fatalf("repeated short invalid IDs = (%q, %q), want msg_short_repeat_id", id2, id3)
	}
}

func TestSanitizeCodexInputItemIDsNormalizesMessageIDs(t *testing.T) {
	const invalidID = "item_74ec40c883248ebb4885ec84"
	body := []byte(`{"input":[` +
		`{"type":"message","id":"` + invalidID + `","role":"user"},` +
		`{"type":"message","id":"msg-1","role":"assistant"},` +
		`{"type":"function_call","id":"item_call","call_id":"call-1"}` +
		`]}`)

	first := SanitizeCodexInputItemIDs(body)
	second := SanitizeCodexInputItemIDs(body)

	if got := ojson.GetBytes(first, "input.0.id").String(); got != "msg_"+invalidID {
		t.Fatalf("message ID = %q, want msg-prefixed ID", got)
	}
	if got := ojson.GetBytes(first, "input.1.id").String(); got != "msg-1" {
		t.Fatalf("valid message ID changed: %q", got)
	}
	if got := ojson.GetBytes(first, "input.2.id").String(); got != "fc_item_call" {
		t.Fatalf("function_call ID was not normalized: %q", got)
	}
	if string(first) != string(second) {
		t.Fatalf("message ID normalization is not deterministic: first=%s second=%s", first, second)
	}
}

func TestSanitizeCodexInputItemIDsNormalizesResponseItemIDs(t *testing.T) {
	const (
		messageID            = "item_message"
		reasoningID          = "item_reasoning"
		functionCallID       = "item_function_call"
		functionCallOutputID = "item_function_call_output"
		toolSearchCallID     = "item_tool_search_call"
		legacyToolSearchID   = "ts_call_4000860"
	)
	body := []byte(`{"input":[` +
		`{"type":"message","id":"` + messageID + `"},` +
		`{"type":"reasoning","id":"` + reasoningID + `"},` +
		`{"type":"function_call","id":"` + functionCallID + `","call_id":"call-1"},` +
		`{"type":"function_call_output","id":"` + functionCallOutputID + `","call_id":"call-1"},` +
		`{"type":"tool_search_call","id":"` + toolSearchCallID + `","call_id":"call-search-1","execution":"client"},` +
		`{"type":"tool_search_call","id":"` + legacyToolSearchID + `","call_id":"call_4000860","execution":"client"},` +
		`{"type":"reasoning","id":"rs-existing"},` +
		`{"type":"function_call","id":"fc-existing","call_id":"call-2"},` +
		`{"type":"tool_search_call","id":"tsc-existing","call_id":"call-search-2","execution":"client"},` +
		`{"type":"message","id":"msg-existing"}` +
		`]}`)

	got := SanitizeCodexInputItemIDs(body)
	want := []string{
		"msg_" + messageID,
		"rs_" + reasoningID,
		"fc_" + functionCallID,
		functionCallOutputID,
		"tsc_" + toolSearchCallID,
		"tsc_call_4000860",
		"rs-existing",
		"fc-existing",
		"tsc-existing",
		"msg-existing",
	}

	for index, expected := range want {
		path := fmt.Sprintf("input.%d.id", index)
		if actual := ojson.GetBytes(got, path).String(); actual != expected {
			t.Fatalf("%s = %q, want %q; payload=%s", path, actual, expected, got)
		}
	}

	if second := SanitizeCodexInputItemIDs(body); string(second) != string(got) {
		t.Fatalf("normalization is not deterministic: first=%s second=%s", got, second)
	}
}

func TestSanitizeCodexInputItemIDsAvoidsNormalizationCollisions(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		itemType string
		prefix   string
	}{
		{name: "message", itemType: "message", prefix: "msg_"},
		{name: "reasoning", itemType: "reasoning", prefix: "rs_"},
		{name: "function call", itemType: "function_call", prefix: "fc_"},
		{name: "custom tool call", itemType: "custom_tool_call", prefix: "ctc_"},
		{name: "custom tool call output", itemType: "custom_tool_call_output", prefix: "ctco_"},
		{name: "tool search call", itemType: "tool_search_call", prefix: "tsc_"},
	} {
		for _, idCase := range []struct {
			name      string
			invalidID string
		}{
			{name: "short", invalidID: "item_collision"},
			{name: "overlong", invalidID: strings.Repeat("x", codexInputItemIDLimit-len([]rune(testCase.prefix))+1)},
		} {
			prefixedID := testCase.prefix + idCase.invalidID
			for _, order := range []struct {
				name          string
				ids           [2]string
				prefixedIndex int
			}{
				{name: "local first", ids: [2]string{idCase.invalidID, prefixedID}, prefixedIndex: 1},
				{name: "prefixed first", ids: [2]string{prefixedID, idCase.invalidID}, prefixedIndex: 0},
			} {
				t.Run(testCase.name+"/"+idCase.name+"/"+order.name, func(t *testing.T) {
					body := []byte(fmt.Sprintf(`{"input":[{"type":%q,"id":%q},{"type":%q,"id":%q}]}`, testCase.itemType, order.ids[0], testCase.itemType, order.ids[1]))

					first := SanitizeCodexInputItemIDs(body)
					second := SanitizeCodexInputItemIDs(body)
					normalizedAgain := SanitizeCodexInputItemIDs(first)
					ids := [2]string{
						ojson.GetBytes(first, "input.0.id").String(),
						ojson.GetBytes(first, "input.1.id").String(),
					}

					if ids[0] == ids[1] {
						t.Fatalf("distinct IDs collided after normalization: %q; payload=%s", ids[0], first)
					}
					for index, id := range ids {
						if !strings.HasPrefix(id, testCase.prefix) {
							t.Fatalf("input.%d.id = %q, want prefix %q", index, id, testCase.prefix)
						}
						if len([]rune(id)) > codexInputItemIDLimit {
							t.Fatalf("input.%d.id length = %d, want at most %d: %q", index, len([]rune(id)), codexInputItemIDLimit, id)
						}
					}
					if len([]rune(prefixedID)) <= codexInputItemIDLimit && ids[order.prefixedIndex] != prefixedID {
						t.Fatalf("existing valid ID changed: got %q want %q", ids[order.prefixedIndex], prefixedID)
					}
					if string(first) != string(second) {
						t.Fatalf("collision resolution is not deterministic: first=%s second=%s", first, second)
					}
					if string(first) != string(normalizedAgain) {
						t.Fatalf("collision resolution is not idempotent: first=%s normalized_again=%s", first, normalizedAgain)
					}
				})
			}
		}
	}
}

func TestSanitizeCodexInputItemIDsNormalizesLegacyToolSearchCallIDs(t *testing.T) {
	original := []byte(`{"input":[` +
		`{"type":"reasoning","id":"rs_signed","encrypted_content":"gAAAA-opaque-signature","summary":[]},` +
		`{"type":"tool_search_call","id":"ts_call_4000860","call_id":"call_4000860","execution":"client","status":"completed","arguments":{"query":"agents"}},` +
		`{"type":"tool_search_output","id":"tso_call_4000860","call_id":"call_4000860","execution":"client","status":"completed","tools":[]}` +
		`]}`)
	snapshot := string(original)

	got := SanitizeCodexInputItemIDs(original)

	if string(original) != snapshot {
		t.Fatalf("SanitizeCodexInputItemIDs mutated caller slice: got %s, want %s", original, snapshot)
	}
	if actual := ojson.GetBytes(got, "input.0.id").String(); actual != "rs_signed" {
		t.Fatalf("reasoning id = %q, want rs_signed", actual)
	}
	if actual := ojson.GetBytes(got, "input.0.encrypted_content").String(); actual != "gAAAA-opaque-signature" {
		t.Fatalf("encrypted_content = %q, want gAAAA-opaque-signature", actual)
	}
	if actual := ojson.GetBytes(got, "input.1.id").String(); actual != "tsc_call_4000860" {
		t.Fatalf("tool_search_call id = %q, want tsc_call_4000860", actual)
	}
	if actual := ojson.GetBytes(got, "input.1.call_id").String(); actual != "call_4000860" {
		t.Fatalf("tool_search_call call_id = %q, want call_4000860", actual)
	}
	if actual := ojson.GetBytes(got, "input.2.call_id").String(); actual != "call_4000860" {
		t.Fatalf("tool_search_output call_id = %q, want call_4000860", actual)
	}

	overlongBase := strings.Repeat("x", codexInputItemIDLimit)
	for _, ids := range [][2]string{
		{"ts_call_4000860", "tsc_call_4000860"},
		{"tsc_call_4000860", "ts_call_4000860"},
		{"ts_call_4000860", "call_4000860"},
		{"call_4000860", "ts_call_4000860"},
		{"ts_" + overlongBase, overlongBase},
		{overlongBase, "ts_" + overlongBase},
	} {
		collisionBody := []byte(fmt.Sprintf(`{"input":[{"type":"tool_search_call","id":%q},{"type":"tool_search_call","id":%q}]}`, ids[0], ids[1]))
		first := SanitizeCodexInputItemIDs(collisionBody)
		second := SanitizeCodexInputItemIDs(collisionBody)
		again := SanitizeCodexInputItemIDs(first)
		id0 := ojson.GetBytes(first, "input.0.id").String()
		id1 := ojson.GetBytes(first, "input.1.id").String()
		if id0 == id1 {
			t.Fatalf("distinct tool_search_call IDs %v collided: %q; payload=%s", ids, id0, first)
		}
		if !strings.HasPrefix(id0, "tsc_") || !strings.HasPrefix(id1, "tsc_") {
			t.Fatalf("normalized IDs must start with tsc_: got (%q, %q)", id0, id1)
		}
		if string(first) != string(second) || string(first) != string(again) {
			t.Fatalf("legacy collision normalization must be deterministic and idempotent: first=%s second=%s again=%s", first, second, again)
		}
	}
}

func TestSanitizeCodexInputItemIDsNormalizesCustomToolCallIDs(t *testing.T) {
	const invalidID = "item_44e13caebc1ddf25f1337cbe"
	body := []byte(`{"input":[{"type":"custom_tool_call","id":"` + invalidID + `","call_id":"call-1","name":"lookup","input":"{}"}]}`)

	got := SanitizeCodexInputItemIDs(body)
	if actual := ojson.GetBytes(got, "input.0.id").String(); actual != "ctc_"+invalidID {
		t.Fatalf("custom_tool_call ID = %q, want ctc-prefixed ID", actual)
	}
}

func TestSanitizeCodexInputItemIDsNormalizesCustomToolCallOutputIDs(t *testing.T) {
	const (
		invalidID = "item_44e13caebc1ddf25f1337cbe_output"
		validID   = "ctco-existing"
	)
	body := []byte(`{"input":[` +
		`{"type":"custom_tool_call_output","id":"` + invalidID + `","call_id":"call-1","output":"done"},` +
		`{"type":"custom_tool_call_output","id":"` + validID + `","call_id":"call-2","output":"done"}` +
		`]}`)

	first := SanitizeCodexInputItemIDs(body)
	second := SanitizeCodexInputItemIDs(body)
	normalizedAgain := SanitizeCodexInputItemIDs(first)

	if actual := ojson.GetBytes(first, "input.0.id").String(); actual != "ctco_"+invalidID {
		t.Fatalf("custom_tool_call_output ID = %q, want ctco-prefixed ID", actual)
	}
	if actual := ojson.GetBytes(first, "input.1.id").String(); actual != validID {
		t.Fatalf("valid custom_tool_call_output ID changed: %q", actual)
	}
	if string(first) != string(second) {
		t.Fatalf("custom_tool_call_output ID normalization is not deterministic: first=%s second=%s", first, second)
	}
	if string(first) != string(normalizedAgain) {
		t.Fatalf("custom_tool_call_output ID normalization is not idempotent: first=%s normalized_again=%s", first, normalizedAgain)
	}
}

func TestSanitizeCodexInputItemIDsDropsOverlongEncryptedReasoningItem(t *testing.T) {
	longReasoningID := "rs_" + strings.Repeat("a", 64)
	shortReasoningID := "rs_" + strings.Repeat("b", 48)
	longCallID := strings.Repeat("call-item-", 8)
	body := []byte(`{"input":[` +
		`{"type":"message","id":"msg-1","role":"user","content":"before"},` +
		`{"type":"reasoning","id":"` + longReasoningID + `","encrypted_content":"gAAAA-encrypted","summary":[{"type":"summary_text","text":"drop me"}]},` +
		`{"type":"reasoning","id":"` + shortReasoningID + `","encrypted_content":"gAAAA-encrypted","summary":[]},` +
		`{"type":"function_call","id":"` + longCallID + `","call_id":"call-1","name":"lookup","arguments":"{}"}` +
		`]}`)

	got := SanitizeCodexInputItemIDs(body)
	input := ojson.GetBytes(got, "input").Array()

	if len(input) != 3 {
		t.Fatalf("input length = %d, want 3: %s", len(input), got)
	}
	if gotID := input[0].Get("id").String(); gotID != "msg-1" {
		t.Fatalf("input.0.id = %q, want msg-1", gotID)
	}
	if gotID := input[1].Get("id").String(); gotID != shortReasoningID {
		t.Fatalf("short encrypted reasoning id changed: %q", gotID)
	}
	if gotID := input[2].Get("id").String(); gotID == longCallID || len([]rune(gotID)) != 64 {
		t.Fatalf("ordinary overlong id was not shortened: %q", gotID)
	}
}

func TestSanitizeCodexInputItemIDsShortensOverlongReasoningWithoutEncryptedContent(t *testing.T) {
	longReasoningID := "rs_" + strings.Repeat("a", 64)
	for _, testCase := range []struct {
		name             string
		encryptedContent string
	}{
		{name: "missing"},
		{name: "empty", encryptedContent: `,"encrypted_content":""`},
		{name: "null", encryptedContent: `,"encrypted_content":null`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := []byte(`{"input":[{"type":"reasoning","id":"` + longReasoningID + `"` + testCase.encryptedContent + `,"summary":[]}]}`)

			got := SanitizeCodexInputItemIDs(body)
			input := ojson.GetBytes(got, "input").Array()
			if len(input) != 1 {
				t.Fatalf("input length = %d, want 1: %s", len(input), got)
			}
			gotID := input[0].Get("id").String()
			if gotID == longReasoningID || len([]rune(gotID)) != 64 {
				t.Fatalf("overlong reasoning id was not shortened: %q", gotID)
			}
		})
	}
}

func TestSanitizeCodexInputItemIDsAvoidsExistingIDCollision(t *testing.T) {
	longID := strings.Repeat("grok-item-", 10)
	collidingValidID := shortenCodexInputItemID(longID)
	body := []byte(`{"input":[{"id":"` + longID + `"},{"id":"` + collidingValidID + `"}]}`)

	first := SanitizeCodexInputItemIDs(body)
	second := SanitizeCodexInputItemIDs(body)

	shortened := ojson.GetBytes(first, "input.0.id").String()
	if shortened == collidingValidID {
		t.Fatalf("shortened ID collided with an existing valid ID: %q", shortened)
	}
	if len([]rune(shortened)) > 64 {
		t.Fatalf("shortened ID length = %d, want at most 64", len([]rune(shortened)))
	}
	if actual := ojson.GetBytes(first, "input.1.id").String(); actual != collidingValidID {
		t.Fatalf("existing valid ID changed: %q", actual)
	}
	if actual := ojson.GetBytes(second, "input.0.id").String(); actual != shortened {
		t.Fatalf("collision resolution is not deterministic: first=%q second=%q", shortened, actual)
	}
}

func TestSanitizeCodexInputItemIDsLeavesUnsupportedPayloadsUnchanged(t *testing.T) {
	for _, body := range [][]byte{
		[]byte(`not-json`),
		[]byte(`{"input":{"id":"item-1"}}`),
		[]byte(`{"input":[1,{"id":2},{"id":"item-1"}]}`),
	} {
		if got := string(SanitizeCodexInputItemIDs(body)); got != string(body) {
			t.Fatalf("payload changed: got=%q want=%q", got, body)
		}
	}
}

func BenchmarkSanitizeCodexInputItemIDsLargeNoopPayload(b *testing.B) {
	body := []byte(`{"input":[{"type":"message","id":"msg_1","role":"user","content":"` + strings.Repeat("x", 8<<20) + `"}]}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		benchmarkSanitizeCodexInputItemIDsOutput = SanitizeCodexInputItemIDs(body)
	}
}

func BenchmarkSanitizeCodexInputItemIDsLargeHistory(b *testing.B) {
	var payload strings.Builder
	payload.Grow(64 << 10)
	payload.WriteString(`{"input":[`)
	for index := range 1000 {
		if index > 0 {
			payload.WriteByte(',')
		}
		fmt.Fprintf(&payload, `{"type":"message","id":"msg_%d","role":"user","content":"x"}`, index)
	}
	payload.WriteString(`]}`)
	body := []byte(payload.String())

	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for b.Loop() {
		benchmarkSanitizeCodexInputItemIDsOutput = SanitizeCodexInputItemIDs(body)
	}
}

// Synthetic opaque replay IDs with a shared turn/call suffix. The rule is based on
// the original item's ID length, not a particular provider, item type or prefix.
var overlongUpstreamItems = []struct {
	name string
	item string
	id   string
}{
	{"reasoning", `{"type":"reasoning","id":"%s","summary":[],"encrypted_content":"xai-opaque"}`,
		"tco_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002"},
	{"custom_tool_call", `{"type":"custom_tool_call","id":"%s","call_id":"xs_call-1","name":"x_keyword_search","input":"{}"}`,
		"ctc_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002"},
	{"web_search_call", `{"type":"web_search_call","id":"%s","status":"completed"}`,
		"ws_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002c"},
	{"function_call", `{"type":"function_call","id":"%s","call_id":"call_1","name":"read","arguments":"{}"}`,
		"fc_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002c"},
	{"message", `{"type":"message","id":"%s","role":"assistant"}`,
		"msg_00000000-0000-4000-8000-000000000001_call-00000000-0000-4000-8000-000000000002"},
}

func overlongUpstreamBody(item, id string) []byte {
	return []byte(`{"input":[` + fmt.Sprintf(item, id) +
		`,{"type":"function_call","id":"call_2","call_id":"call_2","name":"read","arguments":"{}"}]}`)
}

func TestSanitizeCodexInputItemIDsWithCompatKeepsUpstreamIDsOverTheLimitVerbatim(t *testing.T) {
	for _, tc := range overlongUpstreamItems {
		t.Run(tc.name, func(t *testing.T) {
			if len([]rune(tc.id)) <= codexInputItemIDLimit {
				t.Fatalf("fixture ID is %d runes, want over %d", len([]rune(tc.id)), codexInputItemIDLimit)
			}
			body := overlongUpstreamBody(tc.item, tc.id)

			got := SanitizeCodexInputItemIDsWithCompat(body, true)

			items := ojson.GetBytes(got, "input").Array()
			if len(items) != 2 || items[0].Raw != ojson.GetBytes(body, "input.0").Raw {
				t.Fatalf("upstream item not kept verbatim: %s", got)
			}
			// IDs within the limit are normalized as before.
			if actual := items[1].Get("id").String(); actual != "fc_call_2" {
				t.Fatalf("short function_call ID = %q, want fc_call_2", actual)
			}
		})
	}
}

func TestSanitizeCodexInputItemIDsWithoutCompatIsUnchanged(t *testing.T) {
	for _, tc := range overlongUpstreamItems {
		t.Run(tc.name, func(t *testing.T) {
			body := overlongUpstreamBody(tc.item, tc.id)

			got := SanitizeCodexInputItemIDsWithCompat(body, false)

			if string(got) != string(SanitizeCodexInputItemIDs(body)) {
				t.Fatalf("without compat the result differs from SanitizeCodexInputItemIDs:\n%s\n%s", got, SanitizeCodexInputItemIDs(body))
			}
			items := ojson.GetBytes(got, "input").Array()
			if tc.name == "reasoning" {
				if len(items) != 1 {
					t.Fatalf("overlong encrypted reasoning not removed: %s", got)
				}
				return
			}
			actual := items[0].Get("id").String()
			if len([]rune(actual)) != codexInputItemIDLimit || actual == tc.id {
				t.Fatalf("ID = %q, want %q shortened to %d runes", actual, tc.id, codexInputItemIDLimit)
			}
		})
	}
}
