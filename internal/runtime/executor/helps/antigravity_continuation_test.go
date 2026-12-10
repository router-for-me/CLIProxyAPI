package helps

import (
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func TestAntigravityPendingContinuationReplayKey(t *testing.T) {
	if got := AntigravityPendingContinuationReplayKey("scope-a", ""); got != "" {
		t.Fatalf("empty token key = %q, want empty", got)
	}
	if got := AntigravityPendingContinuationReplayKey("scope-a", "   "); got != "" {
		t.Fatalf("whitespace token key = %q, want empty", got)
	}
	k1 := AntigravityPendingContinuationReplayKey("scope-a", "tok-1")
	k2 := AntigravityPendingContinuationReplayKey("  scope-a  ", "  tok-1  ")
	if len(k1) != 64 || k1 != k2 {
		t.Fatalf("trimmed keys mismatched or non-sha256: k1=%q k2=%q", k1, k2)
	}
	kOtherScope := AntigravityPendingContinuationReplayKey("scope-b", "tok-1")
	if k1 == kOtherScope {
		t.Fatalf("different auth scopes collided: %q", k1)
	}
	kOtherToken := AntigravityPendingContinuationReplayKey("scope-a", "tok-2")
	if k1 == kOtherToken {
		t.Fatalf("different tokens collided: %q", k1)
	}
}

func TestAntigravityDocHasContents(t *testing.T) {
	if AntigravityDocHasContents(nil) {
		t.Fatal("nil doc should not have contents")
	}
	if AntigravityDocHasContents(ojson.NewDocString(`{"request":{"continuationToken":"tok-1"}}`)) {
		t.Fatal("compact continuation doc without contents should return false")
	}
	if AntigravityDocHasContents(ojson.NewDocString(`{"request":{"contents":[]}}`)) {
		t.Fatal("empty request.contents array should return false")
	}
	if !AntigravityDocHasContents(ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)) {
		t.Fatal("non-empty request.contents should return true")
	}
	if !AntigravityDocHasContents(ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)) {
		t.Fatal("non-empty top-level contents should return true")
	}
}

func TestAntigravityContinuationStrictFirstWinsDuplicateRequest(t *testing.T) {
	// Duplicate "request" objects: 1st lacks continuationToken and contents, 2nd carries continuationToken.
	dupNoFirstToken := []byte(`{"request":{"labels":{"other":"1"}},"request":{"continuationToken":"ct-second","labels":{"cascade_id":"c-second"}}}`)
	docNoFirstToken := ojson.NewDoc(dupNoFirstToken)

	sessTok := cliproxysession.ExtractAntigravityContinuationTokenFromRequest(dupNoFirstToken)
	docTok := ExtractAntigravityRequestContinuationTokenDoc(docNoFirstToken)
	if sessTok != "" || docTok != "" {
		t.Fatalf("duplicate request fell through to 2nd request: session=%q doc=%q, want both empty", sessTok, docTok)
	}
	if HasAntigravityContinuationTokenDoc(docNoFirstToken) {
		t.Fatal("HasAntigravityContinuationTokenDoc fell through to 2nd duplicate request")
	}
	if HasAntigravityContinuationTokenBytes(dupNoFirstToken) {
		t.Fatal("HasAntigravityContinuationTokenBytes fell through to 2nd duplicate request")
	}
	if _, ok := BuildCompactAntigravityContinuationPayload(dupNoFirstToken, "gemini-4-carbon-high"); ok {
		t.Fatal("BuildCompactAntigravityContinuationPayload accepted token from 2nd duplicate request")
	}

	// Duplicate "request" objects: 1st has continuationToken without contents, 2nd has contents + different token.
	dupFirstTokenOnly := []byte(`{"request":{"continuationToken":"ct-first","labels":{"cascade_id":"c-first"}},"request":{"continuationToken":"ct-second","contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
	docFirstTokenOnly := ojson.NewDoc(dupFirstTokenOnly)

	if gotSess := cliproxysession.ExtractAntigravityContinuationTokenFromRequest(dupFirstTokenOnly); gotSess != "ct-first" {
		t.Fatalf("session.ExtractAntigravityContinuationTokenFromRequest = %q, want ct-first", gotSess)
	}
	if gotDoc := ExtractAntigravityRequestContinuationTokenDoc(docFirstTokenOnly); gotDoc != "ct-first" {
		t.Fatalf("ExtractAntigravityRequestContinuationTokenDoc = %q, want ct-first", gotDoc)
	}
	if !HasAntigravityContinuationTokenDoc(docFirstTokenOnly) || !HasAntigravityContinuationTokenBytes(dupFirstTokenOnly) {
		t.Fatal("expected HasAntigravityContinuationToken* to detect first-wins token")
	}
	if AntigravityDocHasContents(docFirstTokenOnly) {
		t.Fatal("AntigravityDocHasContents fell through to 2nd duplicate request")
	}
	compact, okCompact := BuildCompactAntigravityContinuationPayload(dupFirstTokenOnly, "gemini-4-carbon-high")
	if !okCompact {
		t.Fatal("BuildCompactAntigravityContinuationPayload failed on first-wins compact continuation")
	}
	compactStr := string(compact)
	if strings.Contains(compactStr, "ct-second") || strings.Contains(compactStr, `"contents"`) || strings.Count(compactStr, `"request":`) != 1 {
		t.Fatalf("compact continuation retained 2nd duplicate request: %s", compactStr)
	}
	if got := ojson.GetBytesNoCopy(compact, "request.continuationToken").String(); got != "ct-first" {
		t.Fatalf("compact continuationToken = %q, want ct-first", got)
	}

	// Duplicate flat top-level keys: 1st continuationToken & 1st labels must win in compact builder.
	dupFlat := []byte(`{"continuationToken":"ct-flat-1","continuationToken":"ct-flat-2","labels":{"cascade_id":"c-flat-1"},"labels":{"cascade_id":"c-flat-2"}}`)
	compactFlat, okFlat := BuildCompactAntigravityContinuationPayload(dupFlat, "gemini-4-carbon-high")
	if !okFlat {
		t.Fatal("BuildCompactAntigravityContinuationPayload failed on duplicate flat payload")
	}
	flatStr := string(compactFlat)
	if strings.Contains(flatStr, "ct-flat-2") || strings.Contains(flatStr, "c-flat-2") {
		t.Fatalf("flat compact continuation used trailing duplicate keys: %s", flatStr)
	}
	if got := ojson.GetBytesNoCopy(compactFlat, "request.continuationToken").String(); got != "ct-flat-1" {
		t.Fatalf("flat compact continuationToken = %q, want ct-flat-1", got)
	}
	if got := ojson.GetBytesNoCopy(compactFlat, "request.labels.cascade_id").String(); got != "c-flat-1" {
		t.Fatalf("flat compact cascade_id = %q, want c-flat-1", got)
	}
}

func TestAntigravityContinuationUnicodeEscapedKeys(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		wantTok string
	}{
		{
			name:    "nested unicode-escaped continuationToken",
			payload: `{"request":{"\u0063ontinuationToken":"tok-1"}}`,
			wantTok: "tok-1",
		},
		{
			name:    "nested unicode-escaped request and continuation_token",
			payload: `{"\u0072equest":{"\u0063ontinuation_token":"tok-2"}}`,
			wantTok: "tok-2",
		},
		{
			name:    "flat unicode-escaped continuationToken",
			payload: `{"\u0063ontinuationToken":"tok-3"}`,
			wantTok: "tok-3",
		},
		{
			name:    "unicode escape in unrelated text without continuationToken",
			payload: `{"request":{"contents":[{"role":"user","parts":[{"text":"\u0063hello"}]}]}}`,
			wantTok: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.payload)
			doc := ojson.NewDoc(raw)
			wantHas := tc.wantTok != ""

			if gotBytes := HasAntigravityContinuationTokenBytes(raw); gotBytes != wantHas {
				t.Fatalf("HasAntigravityContinuationTokenBytes() = %v, want %v", gotBytes, wantHas)
			}
			if gotDoc := HasAntigravityContinuationTokenDoc(doc); gotDoc != wantHas {
				t.Fatalf("HasAntigravityContinuationTokenDoc() = %v, want %v", gotDoc, wantHas)
			}
			if gotDocTok := ExtractAntigravityRequestContinuationTokenDoc(doc); gotDocTok != tc.wantTok {
				t.Fatalf("ExtractAntigravityRequestContinuationTokenDoc() = %q, want %q", gotDocTok, tc.wantTok)
			}
			if gotSessTok := cliproxysession.ExtractAntigravityContinuationTokenFromRequest(raw); gotSessTok != tc.wantTok {
				t.Fatalf("session.ExtractAntigravityContinuationTokenFromRequest() = %q, want %q", gotSessTok, tc.wantTok)
			}
		})
	}
}

func TestIsAntigravityContinuationBudgetExhaustedErrorExactJSONIntCode(t *testing.T) {
	for _, codeJSON := range []string{`3`, `"3"`, `11`, `"11"`, `400`, `"400"`} {
		body := []byte(`{"error":{"code":` + codeJSON + `,"message":"max_output_tokens has already been exhausted"}}`)
		if !IsAntigravityContinuationBudgetExhaustedError(http.StatusBadRequest, body) {
			t.Fatalf("code=%s: IsAntigravityContinuationBudgetExhaustedError = false, want true", codeJSON)
		}
	}
	for _, codeJSON := range []string{`3.00000000000000001`, `"3.00000000000000001"`, `3.5`, `"9"`, `"bogus"`} {
		body := []byte(`{"error":{"code":` + codeJSON + `,"message":"max_output_tokens has already been exhausted"}}`)
		if IsAntigravityContinuationBudgetExhaustedError(http.StatusBadRequest, body) {
			t.Fatalf("code=%s: IsAntigravityContinuationBudgetExhaustedError = true, want false", codeJSON)
		}
	}
}

func TestAntigravityContinuationReadsSnakeCaseUsageAndMetadata(t *testing.T) {
	prev := []byte(`{"promptTokenCount":12,"candidates_token_count":3,"thoughts_token_count":2,"candidates_tokens_details":[{"modality":"TEXT","token_count":3}]}`)
	curr := []byte(`{"prompt_token_count":0,"candidatesTokenCount":4,"thoughtsTokenCount":1,"tool_use_prompt_token_count":2,"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":4}]}`)
	merged := AccumulateAntigravityUsageMetadata(prev, curr)
	for path, want := range map[string]int64{
		"promptTokenCount": 0, "candidatesTokenCount": 7, "thoughtsTokenCount": 3,
		"toolUsePromptTokenCount": 2, "totalTokenCount": 12, "candidatesTokensDetails.0.tokenCount": 7,
	} {
		if got := ojson.GetBytes(merged, path); !got.Exists() || got.Int() != want {
			t.Errorf("%s = %s, want %d; usage = %s", path, got.Raw, want, merged)
		}
	}
	frame := []byte(`{"response":{"candidates":[{"finish_reason":"CONTINUATION","continuation_token":"token","grounding_metadata":{"webSearchQueries":["example"]}}]}}`)
	if token, boundary := ExtractAntigravityContinuationToken(frame); !boundary || token != "token" {
		t.Fatalf("expected continuation, got %q, %t", token, boundary)
	}
	stripped := StripAntigravityIntermediateContinuationPayload(frame)
	if ojson.GetBytes(stripped, "response.candidates.0.finish_reason").Exists() || ojson.GetBytes(stripped, "response.candidates.0.continuation_token").Exists() {
		t.Fatalf("intermediate finish reason or token was not stripped: %s", stripped)
	}
	if !AntigravityContinuationFrameHasContent(stripped) {
		t.Fatal("snake_case grounding metadata was not recognized as content")
	}
}

func TestBuildCompactAntigravityContinuationPayloadStripsTopLevelEnvelopeFields(t *testing.T) {
	cases := []struct {
		name      string
		payload   string
		wantToken string
	}{
		{
			name:      "request token with outer contents and continuation tokens",
			payload:   `{"project":"p1","contents":[],"continuationToken":"outer-tok","continuation_token":"outer-snake","request":{"sessionId":"s1","contents":[],"continuationToken":"req-tok","continuation_token":"req-snake"}}`,
			wantToken: "req-tok",
		},
		{
			name:      "top-level continuationToken promoted into request object",
			payload:   `{"project":"p1","contents":[],"continuationToken":"outer-only-tok","request":{"sessionId":"s2"}}`,
			wantToken: "outer-only-tok",
		},
		{
			name:      "top-level snake_case continuation_token and null contents",
			payload:   `{"project":"p1","contents":null,"continuation_token":"outer-snake-tok","request":{"sessionId":"s3"}}`,
			wantToken: "outer-snake-tok",
		},
		{
			name:      "unicode-escaped and duplicate top-level fields on request-wrapped payload",
			payload:   `{"project":"p1","\u0063ontents":[],"\u0063ontinuationToken":"esc-tok","continuationToken":"dup-tok","\u0063ontinuation_token":"esc-snake","request":{"sessionId":"s4"}}`,
			wantToken: "esc-tok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compact, ok := BuildCompactAntigravityContinuationPayload([]byte(tc.payload), "gemini-4-carbon-high")
			if !ok {
				t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false for %s", tc.payload)
			}
			if got := ojson.GetBytesNoCopy(compact, "request.continuationToken").String(); got != tc.wantToken {
				t.Fatalf("request.continuationToken = %q, want %q; body=%s", got, tc.wantToken, compact)
			}
			if got := ojson.GetBytesNoCopy(compact, "project").String(); got != "p1" {
				t.Fatalf("project = %q, want p1; body=%s", got, compact)
			}
			if got := ojson.GetBytesNoCopy(compact, "model").String(); got != "gemini-4-carbon-high" {
				t.Fatalf("model = %q, want gemini-4-carbon-high; body=%s", got, compact)
			}
			for _, forbidden := range []string{
				"contents",
				"continuationToken",
				"continuation_token",
				"request.contents",
				"request.continuation_token",
			} {
				if ojson.GetBytesNoCopy(compact, forbidden).Exists() {
					t.Fatalf("unexpected %q survived in compact continuation payload: %s", forbidden, compact)
				}
			}
		})
	}
}

func TestIsTerminalAntigravityFinishReason(t *testing.T) {
	nonTerminal := []string{
		"",
		"   ",
		"0",
		" 0 ",
		"FINISH_REASON_UNSPECIFIED",
		"finish_reason_unspecified",
		"  FINISH_REASON_UNSPECIFIED  ",
		"CONTINUATION",
		"continuation",
	}
	for _, reason := range nonTerminal {
		if IsTerminalAntigravityFinishReason(reason) {
			t.Fatalf("IsTerminalAntigravityFinishReason(%q) = true, want false", reason)
		}
	}

	terminal := []string{"STOP", "MAX_TOKENS", "SAFETY", "1", "OTHER"}
	for _, reason := range terminal {
		if !IsTerminalAntigravityFinishReason(reason) {
			t.Fatalf("IsTerminalAntigravityFinishReason(%q) = false, want true", reason)
		}
	}
}

func TestHasTerminalAntigravityFinishReason(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "empty", payload: "", want: false},
		{name: "camel_stop_top", payload: `{"candidates":[{"finishReason":"STOP"}]}`, want: true},
		{name: "snake_stop_top", payload: `{"candidates":[{"finish_reason":"STOP"}]}`, want: true},
		{name: "camel_stop_response", payload: `{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}`, want: true},
		{name: "snake_stop_response", payload: `{"response":{"candidates":[{"finish_reason":"STOP"}]}}`, want: true},
		{name: "null_camel_fallback_snake", payload: `{"response":{"candidates":[{"finishReason":null,"finish_reason":"STOP"}]}}`, want: true},
		{name: "empty_camel_fallback_snake", payload: `{"response":{"candidates":[{"finishReason":"","finish_reason":"STOP"}]}}`, want: true},
		{name: "unspecified_camel", payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`, want: false},
		{name: "unspecified_snake", payload: `{"response":{"candidates":[{"finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`, want: false},
		{name: "zero_string", payload: `{"response":{"candidates":[{"finishReason":"0"}]}}`, want: false},
		{name: "zero_number", payload: `{"response":{"candidates":[{"finish_reason":0}]}}`, want: false},
		{name: "zero_float", payload: `{"response":{"candidates":[{"finishReason":0.0}]}}`, want: false},
		{name: "numeric_one_stop", payload: `{"response":{"candidates":[{"finishReason":1}]}}`, want: true},
		{name: "continuation", payload: `{"response":{"candidates":[{"finishReason":"CONTINUATION"}]}}`, want: false},
		{name: "continuation_camel_precedes_snake", payload: `{"response":{"candidates":[{"finishReason":"CONTINUATION","finish_reason":"STOP"}]}}`, want: false},
		{name: "non_string_non_number_ignored", payload: `{"response":{"candidates":[{"finishReason":{}},{"finish_reason":true}]}}`, want: false},
		{name: "candidate_1_camel_stop", payload: `{"response":{"candidates":[{"content":{"parts":[{"text":"c0"}]}},{"finishReason":"STOP"}]}}`, want: true},
		{name: "candidate_1_snake_stop", payload: `{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"},{"finish_reason":"STOP"}]}}`, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasTerminalAntigravityFinishReason([]byte(tc.payload)); got != tc.want {
				t.Fatalf("HasTerminalAntigravityFinishReason(%s) = %t, want %t", tc.payload, got, tc.want)
			}
		})
	}
}

func TestIsNonTerminalAntigravityFinishReasonUnspecifiedAndZero(t *testing.T) {
	for _, reason := range []string{
		"CONTINUATION",
		"  continuation ",
		"FINISH_REASON_UNSPECIFIED",
		" finish_reason_unspecified ",
		"0",
		" 0 ",
	} {
		if !IsNonTerminalAntigravityFinishReason(reason) {
			t.Errorf("IsNonTerminalAntigravityFinishReason(%q) = false, want true", reason)
		}
	}
	for _, reason := range []string{"STOP", "MAX_TOKENS", "SAFETY", "", "1"} {
		if IsNonTerminalAntigravityFinishReason(reason) {
			t.Errorf("IsNonTerminalAntigravityFinishReason(%q) = true, want false", reason)
		}
	}

	// FINISH_REASON_UNSPECIFIED and "0" / 0 are non-terminal, but must NOT be
	// treated as CONTINUATION boundaries by ExtractAntigravityContinuationToken.
	for _, tc := range []struct {
		name     string
		payload  string
		wantTok  string
		wantCont bool
	}{
		{
			name:     "unspecified without token",
			payload:  `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			wantTok:  "",
			wantCont: false,
		},
		{
			name:     "string zero without token",
			payload:  `{"candidates":[{"finishReason":"0"}]}`,
			wantTok:  "",
			wantCont: false,
		},
		{
			name:     "numeric zero without token",
			payload:  `{"candidates":[{"finishReason":0}]}`,
			wantTok:  "",
			wantCont: false,
		},
		{
			name:     "unspecified with token stays non-boundary",
			payload:  `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED","continuationToken":"tok-unspec"}]}}`,
			wantTok:  "tok-unspec",
			wantCont: false,
		},
		{
			name:     "explicit continuation boundary",
			payload:  `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-cont"}]}}`,
			wantTok:  "tok-cont",
			wantCont: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotTok, gotCont := ExtractAntigravityContinuationToken([]byte(tc.payload))
			if gotTok != tc.wantTok || gotCont != tc.wantCont {
				t.Fatalf("ExtractAntigravityContinuationToken(%s) = (%q, %v), want (%q, %v)", tc.payload, gotTok, gotCont, tc.wantTok, tc.wantCont)
			}
		})
	}

	// Verify usage and response-model callers treat FINISH_REASON_UNSPECIFIED and "0" as non-terminal.
	for _, reasonJSON := range []string{`"FINISH_REASON_UNSPECIFIED"`, `"0"`, `0`} {
		withUsage := []byte(`{"response":{"candidates":[{"finishReason":` + reasonJSON + `}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}}`)
		stripped, changed := StripUsageMetadataFromJSON(withUsage)
		if !changed || ojson.GetBytesNoCopy(stripped, "response.usageMetadata").Exists() || !ojson.GetBytesNoCopy(stripped, "response.cpaUsageMetadata").Exists() {
			t.Errorf("StripUsageMetadataFromJSON(reason=%s) changed=%v, got=%s; expected usageMetadata renamed to cpaUsageMetadata", reasonJSON, changed, stripped)
		}

		withoutUsage := []byte(`{"response":{"candidates":[{"finishReason":` + reasonJSON + `}]}}`)
		if isStopChunkWithoutUsage(withoutUsage) {
			t.Errorf("isStopChunkWithoutUsage(reason=%s) = true, want false", reasonJSON)
		}

		if _, terminal := extractGeminiResponseModelEvent(withoutUsage); terminal {
			t.Errorf("extractGeminiResponseModelEvent(reason=%s) terminal = true, want false", reasonJSON)
		}
	}
}

func TestAntigravityContinuationFrameHasContentIgnoresNullStructuredFields(t *testing.T) {
	nullFields := []string{
		"functionCall", "function_call",
		"inlineData", "inline_data",
		"fileData", "file_data",
		"executableCode", "executable_code",
		"codeExecutionResult", "code_execution_result",
		"audioTranscription", "audio_transcription",
	}
	for _, field := range nullFields {
		nullPayload := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"` + field + `":null}]}}]}}`)
		if AntigravityContinuationFrameHasContent(nullPayload) {
			t.Errorf("AntigravityContinuationFrameHasContent(%s=null) = true, want false", field)
		}
		scalarPayload := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"` + field + `":"not-an-object"}]}}]}`)
		if AntigravityContinuationFrameHasContent(scalarPayload) {
			t.Errorf("AntigravityContinuationFrameHasContent(%s=string) = true, want false", field)
		}
		objPayload := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"` + field + `":{}}]}}]}}`)
		if !AntigravityContinuationFrameHasContent(objPayload) {
			t.Errorf("AntigravityContinuationFrameHasContent(%s={}) = false, want true", field)
		}
	}

	nullPartPayload := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[null]}}]}}`)
	if AntigravityContinuationFrameHasContent(nullPartPayload) {
		t.Error("AntigravityContinuationFrameHasContent(parts=[null]) = true, want false")
	}
}

func TestSynthesizeAntigravityMaxTokensPayloadRequiresCandidateObject(t *testing.T) {
	for _, payload := range []string{
		`{"candidates":[null]}`,
		`{"candidates":["not-an-object"]}`,
	} {
		out := SynthesizeAntigravityMaxTokensPayload([]byte(payload))
		if got := ojson.GetBytesNoCopy(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Errorf("SynthesizeAntigravityMaxTokensPayload(%s) response.candidates.0.finishReason = %q, want MAX_TOKENS; out=%s", payload, got, out)
		}
	}

	flatObj := []byte(`{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-flat"}]}`)
	outFlat := SynthesizeAntigravityMaxTokensPayload(flatObj)
	if got := ojson.GetBytesNoCopy(outFlat, "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
		t.Errorf("SynthesizeAntigravityMaxTokensPayload(flat object) candidates.0.finishReason = %q, want MAX_TOKENS; out=%s", got, outFlat)
	}
	if ojson.GetBytesNoCopy(outFlat, "candidates.0.continuationToken").Exists() {
		t.Errorf("SynthesizeAntigravityMaxTokensPayload(flat object) retained continuationToken: %s", outFlat)
	}
}

func TestStripAntigravityIntermediateContinuationPayloadStripsPlaceholderFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		key     string
	}{
		{
			name:    "FINISH_REASON_UNSPECIFIED without token",
			payload: `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
			key:     "response.candidates.0.finishReason",
		},
		{
			name:    "string zero without token",
			payload: `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"0"}]}`,
			key:     "candidates.0.finishReason",
		},
		{
			name:    "numeric zero without token",
			payload: `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finish_reason":0}]}`,
			key:     "candidates.0.finish_reason",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stripped := StripAntigravityIntermediateContinuationPayload([]byte(tc.payload))
			if ojson.GetBytesNoCopy(stripped, tc.key).Exists() {
				t.Fatalf("expected %s to be stripped: %s", tc.key, stripped)
			}
			if !strings.Contains(string(stripped), `"hi"`) {
				t.Fatalf("expected frame text content to be preserved: %s", stripped)
			}
		})
	}

	stopFrame := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}}`)
	if got := StripAntigravityIntermediateContinuationPayload(stopFrame); string(got) != string(stopFrame) {
		t.Fatalf("terminal STOP frame modified unexpectedly: %s", got)
	}
}

func TestBuildCompactAntigravityContinuationPayloadHoistsSnakeCaseEnvelopeFields(t *testing.T) {
	t.Run("hoists snake_case metadata and excludes from request", func(t *testing.T) {
		payload := []byte(`{"continuation_token":"tok-123","user_agent":"agent/1.0","request_type":"web_search","request_id":"req-1","enabled_credit_types":["GOOGLE_ONE_AI"],"labels":{"custom":"keep"}}`)
		compact, ok := BuildCompactAntigravityContinuationPayload(payload, "gemini-4-carbon-high")
		if !ok {
			t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false")
		}
		for path, want := range map[string]string{
			"model":                     "gemini-4-carbon-high",
			"userAgent":                 "agent/1.0",
			"requestType":               "web_search",
			"requestId":                 "req-1",
			"enabledCreditTypes.0":      "GOOGLE_ONE_AI",
			"request.continuationToken": "tok-123",
			"request.labels.custom":     "keep",
		} {
			if got := ojson.GetBytesNoCopy(compact, path).String(); got != want {
				t.Errorf("%s = %q, want %q; body=%s", path, got, want, compact)
			}
		}
		for _, forbidden := range []string{
			"user_agent",
			"request_type",
			"request_id",
			"enabled_credit_types",
			"request.user_agent",
			"request.request_type",
			"request.request_id",
			"request.enabled_credit_types",
		} {
			if ojson.GetBytesNoCopy(compact, forbidden).Exists() {
				t.Errorf("unexpected %q survived in compact payload: %s", forbidden, compact)
			}
		}
	})

	t.Run("camelCase takes precedence over snake_case without leaking snake_case", func(t *testing.T) {
		payload := []byte(`{"continuationToken":"tok-camel","userAgent":"camel-ua","user_agent":"snake-ua","requestType":"agent","request_type":"web_search","requestId":"req-camel","request_id":"req-snake","enabledCreditTypes":["GOOGLE_ONE_AI"],"enabled_credit_types":[2]}`)
		compact, ok := BuildCompactAntigravityContinuationPayload(payload, "gemini-4-carbon-high")
		if !ok {
			t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false")
		}
		for path, want := range map[string]string{
			"userAgent":            "camel-ua",
			"requestType":          "agent",
			"requestId":            "req-camel",
			"enabledCreditTypes.0": "GOOGLE_ONE_AI",
		} {
			if got := ojson.GetBytesNoCopy(compact, path).String(); got != want {
				t.Errorf("%s = %q, want %q; body=%s", path, got, want, compact)
			}
		}
		for _, forbidden := range []string{
			"request.user_agent",
			"request.request_type",
			"request.request_id",
			"request.enabled_credit_types",
		} {
			if ojson.GetBytesNoCopy(compact, forbidden).Exists() {
				t.Errorf("unexpected %q leaked into request: %s", forbidden, compact)
			}
		}
	})

	t.Run("null or blank camelCase falls back to snake_case", func(t *testing.T) {
		payload := []byte(`{"continuation_token":"tok-fb","userAgent":null,"user_agent":"snake-ua","requestType":"  ","request_type":"chat","requestId":"","request_id":"req-fb","enabledCreditTypes":null,"enabled_credit_types":["GOOGLE_ONE_AI"]}`)
		compact, ok := BuildCompactAntigravityContinuationPayload(payload, "gemini-4-carbon-high")
		if !ok {
			t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false")
		}
		for path, want := range map[string]string{
			"userAgent":            "snake-ua",
			"requestType":          "chat",
			"requestId":            "req-fb",
			"enabledCreditTypes.0": "GOOGLE_ONE_AI",
		} {
			if got := ojson.GetBytesNoCopy(compact, path).String(); got != want {
				t.Errorf("%s = %q, want %q; body=%s", path, got, want, compact)
			}
		}
		for _, forbidden := range []string{
			"request.user_agent",
			"request.request_type",
			"request.request_id",
			"request.enabled_credit_types",
		} {
			if ojson.GetBytesNoCopy(compact, forbidden).Exists() {
				t.Errorf("unexpected %q leaked into request: %s", forbidden, compact)
			}
		}
	})

	t.Run("null or non-array snake_case metadata does not leak into request", func(t *testing.T) {
		payload := []byte(`{"continuation_token":"tok-null","user_agent":null,"request_type":null,"request_id":null,"enabled_credit_types":"not-an-array"}`)
		compact, ok := BuildCompactAntigravityContinuationPayload(payload, "gemini-4-carbon-high")
		if !ok {
			t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false")
		}
		for _, forbidden := range []string{
			"userAgent",
			"requestType",
			"requestId",
			"enabledCreditTypes",
			"request.user_agent",
			"request.request_type",
			"request.request_id",
			"request.enabled_credit_types",
		} {
			if ojson.GetBytesNoCopy(compact, forbidden).Exists() {
				t.Errorf("unexpected %q present in compact payload: %s", forbidden, compact)
			}
		}
	})
}

func TestSynthesizeAntigravityMaxTokensPayloadNormalizesContainersAndExtraCandidates(t *testing.T) {
	malformedCases := []struct {
		name    string
		payload string
	}{
		{name: "empty response object", payload: `{"response":{}}`},
		{name: "empty candidates array", payload: `{"response":{"candidates":[]}}`},
		{name: "null candidates", payload: `{"response":{"candidates":null}}`},
		{name: "object candidates container", payload: `{"response":{"candidates":{}}}`},
		{name: "nested array candidate element", payload: `{"response":{"candidates":[[]]}}`},
		{name: "null candidate 0 with trailing continuation candidate", payload: `{"response":{"candidates":[null,{"finishReason":"CONTINUATION","continuationToken":"tok-2"}]}}`},
		{name: "array response container", payload: `{"response":[]}`},
		{name: "top-level array", payload: `[]`},
		{name: "flat object candidates container", payload: `{"candidates":{"0":{"finishReason":"CONTINUATION"}}}`},
		{name: "flat null candidate 0 with trailing continuation candidate", payload: `{"candidates":[null,{"finishReason":"CONTINUATION","continuationToken":"tok-2"}]}`},
	}

	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			out := SynthesizeAntigravityMaxTokensPayload([]byte(tc.payload))
			if !ojson.ValidBytes(out) {
				t.Fatalf("invalid JSON output: %s", out)
			}
			cands := ojson.GetBytesNoCopy(out, "response.candidates")
			if !cands.IsArray() {
				t.Fatalf("response.candidates is not an array: %s", out)
			}
			if gotLen := len(cands.Array()); gotLen != 1 {
				t.Fatalf("len(response.candidates) = %d, want 1; out=%s", gotLen, out)
			}
			if got := ojson.GetBytesNoCopy(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
				t.Fatalf("response.candidates.0.finishReason = %q, want MAX_TOKENS; out=%s", got, out)
			}
			if ojson.GetBytesNoCopy(out, "candidates").Exists() {
				t.Fatalf("output retained stale top-level candidates: %s", out)
			}
			if strings.Contains(string(out), "CONTINUATION") || strings.Contains(string(out), "tok-2") {
				t.Fatalf("output retained non-terminal continuation payload: %s", out)
			}
		})
	}

	t.Run("wrapped multi-candidate response drops secondary candidates", func(t *testing.T) {
		payload := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"keep"}]},"finishReason":"CONTINUATION","finish_reason":"CONTINUATION","continuationToken":"tok-1","continuation_token":"tok-1s"},{"finishReason":"CONTINUATION","continuationToken":"tok-2"}],"modelVersion":"gemini-4-carbon-high"}}`)
		out := SynthesizeAntigravityMaxTokensPayload(payload)
		cands := ojson.GetBytesNoCopy(out, "response.candidates")
		if !cands.IsArray() || len(cands.Array()) != 1 {
			t.Fatalf("response.candidates = %s, want single-element array; out=%s", cands.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "response.candidates.0.content.parts.0.text").String(); got != "keep" {
			t.Fatalf("content text = %q, want keep; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "response.modelVersion").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("modelVersion = %q, want gemini-4-carbon-high; out=%s", got, out)
		}
		for _, forbidden := range []string{"finish_reason", "continuationToken", "continuation_token", "tok-2"} {
			if strings.Contains(string(out), forbidden) {
				t.Fatalf("unexpected %q survived in output: %s", forbidden, out)
			}
		}
	})

	t.Run("flat multi-candidate response drops secondary candidates", func(t *testing.T) {
		payload := []byte(`{"candidates":[{"content":{"parts":[{"text":"flat-keep"}]},"finishReason":"CONTINUATION","continuationToken":"tok-f1"},{"finishReason":"CONTINUATION","continuationToken":"tok-f2"}],"modelVersion":"gemini-4-flat"}`)
		out := SynthesizeAntigravityMaxTokensPayload(payload)
		cands := ojson.GetBytesNoCopy(out, "candidates")
		if !cands.IsArray() || len(cands.Array()) != 1 {
			t.Fatalf("candidates = %s, want single-element array; out=%s", cands.Raw, out)
		}
		if got := ojson.GetBytesNoCopy(out, "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; out=%s", got, out)
		}
		if got := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.text").String(); got != "flat-keep" {
			t.Fatalf("content text = %q, want flat-keep; out=%s", got, out)
		}
		if strings.Contains(string(out), "tok-f2") || ojson.GetBytesNoCopy(out, "candidates.0.continuationToken").Exists() {
			t.Fatalf("continuation token survived in flat output: %s", out)
		}
	})
}
