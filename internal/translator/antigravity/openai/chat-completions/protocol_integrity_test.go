package chat_completions

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestAntigravityChatToolPairsWithRepeatedAndMissingIDs(t *testing.T) {
	input := []byte(`{"messages":[
		{"role":"tool","tool_call_id":"dup","content":"leading orphan"},
		{"role":"system","content":"system prompt"},
		{"role":"user","content":"first"},{"role":"user","content":"second"},
		{"role":"assistant","tool_calls":[
			{"id":"dup","type":"function","function":{"name":"one"}},
			{"id":"dup","type":"function","function":{"name":"two"}},
			{"id":"","type":"function","function":{"name":"three"}},
			{"type":"function","function":{"name":"four"}},
			{"id":"explicit","type":"function","function":{"name":"five"}}
		]},
		{"role":"tool","tool_call_id":"explicit","content":"explicit result"},
		{"role":"tool","tool_call_id":"dup","content":"first duplicate"},
		{"role":"tool","tool_call_id":"","content":"first missing"},
		{"role":"developer","content":"temporary"},
		{"role":"tool","tool_call_id":"dup","content":"second duplicate"},
		{"role":"tool","content":""},
		{"role":"user","content":"later"},
		{"role":"tool","tool_call_id":"dup","content":"late orphan"},
		{"role":"assistant","tool_calls":[{"id":"dup","type":"function","function":{"name":"six"}}]},
		{"role":"tool","content":"positional result"}
	]}`)
	out, err := ConvertOpenAIRequestToAntigravity("gemini-3-flash", input, false)
	if err != nil {
		t.Fatal(err)
	}
	replay, errReplay := ConvertOpenAIRequestToAntigravity("gemini-3-flash", input, true)
	if errReplay != nil || ojson.GetBytesNoCopy(replay, "request.contents").Raw != ojson.GetBytesNoCopy(out, "request.contents").Raw {
		t.Fatalf("request replay changed tool IDs or ordering: %v\noriginal: %s\nreplay: %s", errReplay, out, replay)
	}
	root := ojson.GetBytesNoCopy(out, "request")
	if got := root.Get("systemInstruction.parts.0.text").String(); got != "system prompt" {
		t.Fatalf("leading tool displaced system instruction: %s", out)
	}
	turns := root.Get("contents").Array()
	if len(turns) != 5 || turns[0].Get("parts.1.text").String() != "second" || turns[2].Get("parts.6.text").String() != "later" {
		t.Fatalf("unexpected merged turns: %s", out)
	}
	if bytes.Contains(out, []byte("orphan")) {
		t.Fatalf("an orphaned tool result leaked: %s", out)
	}
	ids := map[string]bool{}
	assertPairs := func(callTurn, resultTurn ojson.Result, outputs ...string) {
		t.Helper()
		calls, results := callTurn.Get("parts").Array(), resultTurn.Get("parts").Array()
		if len(calls) != len(outputs) || len(results) < len(outputs) {
			t.Fatalf("missing tool parts: %s", out)
		}
		for i, want := range outputs {
			call, result := calls[i].Get("functionCall"), results[i].Get("functionResponse")
			id, output := call.Get("id").String(), result.Get("response.output")
			if id == "" || ids[id] || result.Get("id").String() != id || !output.Exists() || output.String() != want {
				t.Fatalf("call or result %d is wrong: %s", i, out)
			}
			ids[id] = true
		}
	}
	assertPairs(turns[1], turns[2], "first duplicate", "second duplicate", "first missing", "", "explicit result")
	assertPairs(turns[3], turns[4], "positional result")
	if errPair := signature.ValidateGeminiFunctionCallPairing(out); errPair != nil {
		t.Fatalf("upstream tool pairing failed: %v; body: %s", errPair, out)
	}
}

func TestAntigravityChatRejectsOnlyOrphanedTools(t *testing.T) {
	_, err := ConvertOpenAIRequestToAntigravity("gemini-3-flash", []byte(`{"messages":[{"role":"tool","content":"orphan"}]}`), false)
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
		t.Fatalf("expected a request-scoped 400, got %v", err)
	}
}

func TestAntigravityChatRejectsInvalidMIMEAlongsideText(t *testing.T) {
	for _, dataURL := range []string{"data:Application/Octet-Stream;base64,QUJD", "data:;base64,QUJD", "data:invalid;base64,QUJD"} {
		t.Run(dataURL, func(t *testing.T) {
			input := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"` + dataURL + `"}}]}]}`)
			_, err := ConvertOpenAIRequestToAntigravity("gemini-3-flash", input, true)
			var unsupported *translatorcommon.UnsupportedPartError
			if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !strings.Contains(unsupported.Error(), "MIME") {
				t.Fatalf("expected a MIME validation error, got %v", err)
			}
		})
	}
}

func TestAntigravityChatResponseUsesRealMIMEType(t *testing.T) {
	response := []byte(`{"response":{"candidates":[{"content":{"parts":[
		{"inlineData":{"data":"/9j/4AAQSkZJRg=="}},
		{"inline_data":{"mime_type":"image/webp","data":"QUJD"}},
		{"inlineData":{"mimeType":"application/octet-stream","data":"R0lGODlhAQABAIAAAAUEBA=="}},
		{"inlineData":{"data":"QUJD"}},
		{"inlineData":{"mimeType":"application/octet-stream","data":"QUJD"}}
	]}}]}}`)
	var state any
	stream := ConvertAntigravityResponseToOpenAI(t.Context(), "gemini-3-flash", nil, nil, response, &state)
	if len(stream) != 1 {
		t.Fatalf("unexpected stream frames: %q", stream)
	}
	nonStream := ConvertAntigravityResponseToOpenAINonStream(t.Context(), "gemini-3-flash", nil, nil, response, nil)
	for name, body := range map[string][]byte{"stream": stream[0], "non-stream": nonStream} {
		if bytes.Count(body, []byte("data:")) != 3 || !bytes.Contains(body, []byte("data:image/jpeg;base64,/9j/")) || !bytes.Contains(body, []byte("data:image/webp;base64,QUJD")) || !bytes.Contains(body, []byte("data:image/gif;base64,R0lGODlhAQABAIAAAAUEBA==")) {
			t.Fatalf("%s: incorrect MIME or data lost: %s", name, body)
		}
		if !bytes.Contains(body, []byte(`"code":"unsupported_inline_media"`)) {
			t.Fatalf("%s: missing media warning: %s", name, body)
		}
	}
}

func TestAntigravityChatUnrepresentableMediaDoesNotBreakTerminalFrame(t *testing.T) {
	var state any
	raw := []byte(`{"response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"QUJD"}}]}}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2}}}`)
	frames := ConvertAntigravityResponseToOpenAI(t.Context(), "model", nil, nil, raw, &state)
	if len(frames) != 2 || !bytes.Contains(frames[0], []byte(`"code":"unsupported_inline_media"`)) ||
		!bytes.Contains(frames[1], []byte(`"finish_reason":"stop"`)) || !bytes.Contains(frames[1], []byte(`"completion_tokens":2`)) {
		t.Fatalf("warning and terminal frames = %q", frames)
	}
	if tail := ConvertAntigravityResponseToOpenAI(t.Context(), "model", nil, nil, []byte("[DONE]"), &state); len(tail) != 0 {
		t.Fatalf("duplicated terminal frame: %q", tail)
	}
}

func TestAntigravityChatMergesUserMediaWithoutCrossingModelTurns(t *testing.T) {
	input := []byte(`{"messages":[
		{"role":"user","content":"first"},
		{"role":"assistant","content":"","reasoning_content":"unsigned"},
		{"role":"user","content":[` + mediaImageData + `,{"type":"text","text":"after image"}]},
		{"role":"assistant","content":"visible"},
		{"role":"user","content":"next"}
	]}`)
	for _, stream := range []bool{false, true} {
		out, errConvert := ConvertOpenAIRequestToAntigravity("claude-sonnet-4-6", input, stream)
		if errConvert != nil {
			t.Fatal(errConvert)
		}
		turns := ojson.GetBytesNoCopy(out, "request.contents").Array()
		if len(turns) != 3 || turns[0].Get("role").String() != "user" || turns[1].Get("role").String() != "model" || turns[2].Get("role").String() != "user" ||
			turns[1].Get("parts.0.text").String() != "visible" || turns[2].Get("parts.0.text").String() != "next" || bytes.Contains(out, []byte("unsigned")) {
			t.Fatalf("unexpected turn boundaries or unsigned thought: %s", out)
		}
		parts := turns[0].Get("parts").Array()
		if len(parts) != 3 || parts[0].Get("text").String() != "first" || parts[1].Get("inlineData.mimeType").String() != "image/png" ||
			parts[1].Get("inlineData.data").String() != "iVBORw0KGgo=" || parts[2].Get("text").String() != "after image" {
			t.Fatalf("multimodal parts were lost or reordered during merging: %s", out)
		}
	}
}
