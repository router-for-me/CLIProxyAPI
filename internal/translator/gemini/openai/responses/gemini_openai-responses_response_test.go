package responses

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func parseSSEEvent(t *testing.T, chunk []byte) (string, ojson.Result) {
	t.Helper()

	lines := strings.Split(string(chunk), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected SSE chunk: %q", chunk)
	}

	event := strings.TrimSpace(strings.TrimPrefix(lines[0], "event:"))
	dataLine := strings.TrimSpace(strings.TrimPrefix(lines[1], "data:"))
	if !ojson.Valid(dataLine) {
		t.Fatalf("invalid SSE data JSON: %q", dataLine)
	}
	return event, ojson.Parse(dataLine)
}

func TestVertexStreamFunctionCallArgumentsResponse(t *testing.T) {
	var param any
	var deltas strings.Builder
	var done, item, output string
	parts := []string{
		`{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"name":"reply","id":"reply_1","willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.paragraphs[0]","stringValue":"下雨","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.paragraphs[0]","stringValue":"天","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.paragraphs[0]","stringValue":""}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.paragraphs[]"}]}}`,
		`{"text":""}`,
	}
	for i, part := range parts {
		finish := ""
		if i == len(parts)-1 {
			finish = `,"finishReason":"STOP"`
		}
		line := `data: {"candidates":[{"content":{"parts":[` + part + `]}` + finish + `}]}`
		before := deltas.Len()
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.1-pro-preview", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			switch event {
			case "response.function_call_arguments.delta":
				deltas.WriteString(data.Get("delta").String())
			case "response.function_call_arguments.done":
				if i != 4 || done != "" {
					t.Fatalf("unexpected done at frame %d", i)
				}
				done = data.Get("arguments").String()
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					item = data.Get("item.arguments").String()
				}
			case "response.completed":
				output = data.Get("response.output").Raw
			}
		}
		if (i == 1 || i == 2) && deltas.Len() == before {
			t.Fatalf("missing incremental text at frame %d", i)
		}
	}
	// As in the executor, flush the stream when STOP carries no usage metadata.
	for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.1-pro-preview", nil, nil, []byte("[DONE]"), &param) {
		if event, data := parseSSEEvent(t, chunk); event == "response.completed" {
			output = data.Get("response.output").Raw
		}
	}
	const want = `{"paragraphs":["下雨天"]}`
	if deltas.String() != want || done != want || item != want || output == "" {
		t.Fatalf("deltas=%s done=%s item=%s output=%s", deltas.String(), done, item, output)
	}
	replay := ojson.NewDocString(`{"input":[]}`)
	_ = replay.SetRaw("input", output)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.1-pro-preview", replay.Bytes(), false)
	if !strings.Contains(string(translated), testResponsesGeminiThoughtSignature) {
		t.Fatalf("missing first-frame signature: %s", translated)
	}
}

func TestVertexStreamFunctionCallArgumentsParallelParts(t *testing.T) {
	frames := []string{
		`{"partIndex":7,"functionCall":{"name":"reply","id":"a","willContinue":true}},{"partIndex":9,"functionCall":{"name":"reply","id":"b","willContinue":true}}`,
		`{"partIndex":9,"functionCall":{"partialArgs":[{"jsonPath":"$.x","stringValue":"B","willContinue":true}],"willContinue":true}},{"partIndex":7,"functionCall":{"partialArgs":[{"jsonPath":"$.x","stringValue":"A","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.x","stringValue":"1"}],"willContinue":true}},{"functionCall":{"partialArgs":[{"jsonPath":"$.x","stringValue":"2"}],"willContinue":true}}`,
		`{"functionCall":{}},{"functionCall":{}}`,
	}
	var param any
	got := map[string]string{}
	for _, parts := range frames {
		line := `data: {"candidates":[{"content":{"parts":[` + parts + `]}}]}`
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.1-pro-preview", nil, nil, []byte(line), &param) {
			if event, data := parseSSEEvent(t, chunk); event == "response.output_item.done" {
				got[data.Get("item.call_id").String()] = data.Get("item.arguments").String()
			}
		}
	}
	if len(got) != 2 || got["a"] != `{"x":"A1"}` || got["b"] != `{"x":"B2"}` {
		t.Fatalf("mixed parallel arguments: %v", got)
	}
}

func TestVertexStreamFunctionCallArgumentsParallel(t *testing.T) {
	var param any
	var completed bool
	calls := []string{
		`{"name":"reply","id":"a","willContinue":true}`,
		`{"name":"reply","id":"b","willContinue":true}`,
		`{"id":"b","partialArgs":[{"jsonPath":"$.text","stringValue":"B","willContinue":true}],"willContinue":true}`,
		`{"partialArgs":[{"jsonPath":"$.text","stringValue":"A"}]}`,
		`{"partialArgs":[{"jsonPath":"$.text","stringValue":"2"}]}`,
	}
	got := map[string]string{}
	for i, fc := range calls {
		finish := ""
		if i == len(calls)-1 {
			finish = `,"finishReason":"STOP"`
		}
		line := `data: {"candidates":[{"content":{"parts":[{"functionCall":` + fc + `}]}` + finish + `}],"usageMetadata":{"totalTokenCount":10}}`
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.1-pro-preview", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.output_item.done" {
				got[data.Get("item.call_id").String()] = data.Get("item.arguments").String()
			}
			if event == "response.completed" {
				completed = true
			}
		}
	}
	if !completed || len(got) != 2 || got["a"] != `{"text":"A"}` || got["b"] != `{"text":"B2"}` {
		t.Fatalf("completed=%v calls=%v", completed, got)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_VertexStreamingPartialArgs(t *testing.T) {
	ctx := context.Background()
	var param any
	chunks := []string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_1"}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_1"}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_1"}`,
	}

	var (
		deltas      []string
		doneArgs    string
		itemArgs    string
		doneInChunk = -1
	)
	for chunkIdx, line := range chunks {
		events := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(line), &param)
		for _, ev := range events {
			name, data := parseSSEEvent(t, ev)
			switch name {
			case "response.function_call_arguments.delta":
				deltas = append(deltas, data.Get("delta").String())
			case "response.function_call_arguments.done":
				doneInChunk = chunkIdx
				doneArgs = data.Get("arguments").String()
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					itemArgs = data.Get("item.arguments").String()
				}
			}
		}
	}
	if doneInChunk != 2 {
		t.Fatalf("function_call_arguments.done emitted in chunk %d, want chunk 2", doneInChunk)
	}
	if got := strings.Join(deltas, ""); got != `{"city":"New York"}` {
		t.Fatalf("concatenated argument deltas = %q, want %q", got, `{"city":"New York"}`)
	}
	if doneArgs != `{"city":"New York"}` {
		t.Fatalf("done arguments = %q, want %q", doneArgs, `{"city":"New York"}`)
	}
	if itemArgs != `{"city":"New York"}` {
		t.Fatalf("output_item.done arguments = %q, want %q", itemArgs, `{"city":"New York"}`)
	}

	t.Run("multiple same-name calls, complex paths, and thought signature", func(t *testing.T) {
		var p any
		streamLines := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"sig_before","functionCall":{"name":"query_db","partialArgs":[{"jsonPath":"$.filter.tags[0]","stringValue":"go","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_2"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.filter.tags[0]","stringValue":"lang"},{"jsonPath":"$.filter.tags[1]","stringValue":"ai"},{"jsonPath":"$.limit","numberValue":0},{"jsonPath":"$.strict","boolValue":false},{"jsonPath":"$.cursor","nullValue":null}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_2"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"sig_after","functionCall":{}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_2"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"query_db","partialArgs":[{"jsonPath":"$.filter.tags[0]","stringValue":"rust"}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_2"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_2"}`,
		}

		deltasByOutput := make(map[int64]*strings.Builder)
		doneByOutput := make(map[int64]string)
		var funcCallIDs []string
		var reasoningCount int
		var sawCompleted bool

		for _, line := range streamLines {
			for _, ev := range ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(line), &p) {
				evName, data := parseSSEEvent(t, ev)
				switch evName {
				case "response.output_item.added":
					if data.Get("item.type").String() == "function_call" {
						funcCallIDs = append(funcCallIDs, data.Get("item.call_id").String())
					}
				case "response.function_call_arguments.delta":
					idx := data.Get("output_index").Int()
					if deltasByOutput[idx] == nil {
						deltasByOutput[idx] = &strings.Builder{}
					}
					deltasByOutput[idx].WriteString(data.Get("delta").String())
				case "response.function_call_arguments.done":
					doneByOutput[data.Get("output_index").Int()] = data.Get("arguments").String()
				case "response.output_item.done":
					if data.Get("item.type").String() == "reasoning" {
						reasoningCount++
					}
				case "response.completed":
					sawCompleted = true
				}
			}
		}

		if len(funcCallIDs) != 2 || funcCallIDs[0] == funcCallIDs[1] {
			t.Fatalf("expected 2 distinct function_call items, got %v", funcCallIDs)
		}
		if reasoningCount != 2 {
			t.Fatalf("expected 2 detached reasoning signature items, got %d", reasoningCount)
		}
		if !sawCompleted {
			t.Fatalf("expected response.completed event")
		}
		wantByOutput := map[int64]string{
			1: `{"filter":{"tags":["golang","ai"]},"limit":0,"strict":false,"cursor":null}`,
			3: `{"filter":{"tags":["rust"]}}`,
		}
		for idx, want := range wantByOutput {
			if gotDone := doneByOutput[idx]; gotDone != want {
				t.Fatalf("output_index %d done = %q, want %q", idx, gotDone, want)
			}
			if gotDelta := deltasByOutput[idx].String(); gotDelta != want {
				t.Fatalf("output_index %d concatenated deltas = %q, want %q", idx, gotDelta, want)
			}
		}
	})

	t.Run("single-chunk willContinue false parameterless call and empty partialArgs with complete args", func(t *testing.T) {
		var p1 any
		evs1 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"ping","willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-pro","responseId":"resp_ping"}`), &p1)
		var pingDone string
		for _, ev := range evs1 {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.function_call_arguments.done" {
				pingDone = data.Get("arguments").String()
			}
		}
		if pingDone != "{}" {
			t.Fatalf("ping done arguments = %q, want {}", pingDone)
		}

		var p2 any
		evs2 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Paris"},"partialArgs":[]}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-pro","responseId":"resp_args"}`), &p2)
		var argsDone string
		for _, ev := range evs2 {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.function_call_arguments.done" {
				argsDone = data.Get("arguments").String()
			}
		}
		if argsDone != `{"city":"Paris"}` {
			t.Fatalf("args fallback done = %q", argsDone)
		}
	})

	t.Run("continuation chunk repeating tool name without id continues active call", func(t *testing.T) {
		var p any
		lines := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_repeat_name"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp_repeat_name"}`,
		}
		var evs [][]byte
		for _, l := range lines {
			evs = append(evs, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(l), &p)...)
		}
		var doneArgs string
		var sawCompleted bool
		for _, ev := range evs {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.function_call_arguments.done" {
				doneArgs = data.Get("arguments").String()
			}
			if evName == "response.completed" {
				sawCompleted = true
			}
		}
		if doneArgs != `{"city":"New York"}` {
			t.Fatalf("doneArgs = %q, want %q", doneArgs, `{"city":"New York"}`)
		}
		if !sawCompleted {
			t.Fatalf("expected response.completed")
		}
	})

	t.Run("replaced unfinished call does not fabricate done or completed", func(t *testing.T) {
		var p any
		lines := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_replace"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"LA"}],"willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_replace"}`,
		}
		var evs [][]byte
		for _, l := range lines {
			evs = append(evs, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(l), &p)...)
		}
		evs = append(evs, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &p)...)
		for _, ev := range evs {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.completed" {
				t.Fatalf("unexpected response.completed when call_a never finished: %s", data.Raw)
			}
			if evName == "response.function_call_arguments.done" && data.Get("item_id").String() == "fc_call_a" {
				t.Fatalf("unexpected function_call_arguments.done for unfinished call_a: %s", data.Raw)
			}
		}
	})

	t.Run("interrupted stream does not fabricate done or completed", func(t *testing.T) {
		var p any
		line := `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp_partial_trunc"}`
		evs := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte(line), &p)
		evs = append(evs, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-pro", nil, nil, []byte("[DONE]"), &p)...)
		for _, ev := range evs {
			evName, _ := parseSSEEvent(t, ev)
			if evName == "response.function_call_arguments.done" || evName == "response.completed" {
				t.Fatalf("unexpected %s event on interrupted stream", evName)
			}
		}
	})
}

func TestConvertGeminiResponseToOpenAIResponsesOutputTokensIncludeThoughts(t *testing.T) {
	var param any
	chunk := []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":16,"candidatesTokenCount":5,"thoughtsTokenCount":42,"totalTokenCount":63},"modelVersion":"gemini-3.6-flash","responseId":"resp_usage"}`)

	result := ConvertGeminiResponseToOpenAIResponses(context.Background(), "model", nil, nil, chunk, &param)
	var completed ojson.Result
	for _, event := range result {
		name, data := parseSSEEvent(t, event)
		if name == "response.completed" {
			completed = data
		}
	}
	if !completed.Exists() {
		t.Fatalf("missing response.completed event")
	}
	outputTokens := completed.Get("response.usage.output_tokens")
	if !outputTokens.Exists() || outputTokens.Int() != 47 {
		t.Fatalf("output_tokens = %s, want present with value 47. Output: %s", outputTokens.Raw, completed.Raw)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStreamOutputTokensIncludeThoughts(t *testing.T) {
	response := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":16,"thoughtsTokenCount":42,"totalTokenCount":58},"modelVersion":"gemini-3.6-flash","responseId":"resp_usage"}`)

	result := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "model", nil, nil, response, nil)
	outputTokens := ojson.GetBytesNoCopy(result, "usage.output_tokens")
	if !outputTokens.Exists() || outputTokens.Int() != 42 {
		t.Fatalf("output_tokens = %s, want present with value 42. Output: %s", outputTokens.Raw, result)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_UnwrapAndAggregateText(t *testing.T) {
	// Vertex-style Gemini stream wraps the actual response payload under "response".
	// This test ensures we unwrap and that output_text.done contains the full text.
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"让"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"我先"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"了解"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"mcp__serena__list_dir","args":{"recursive":false,"relative_path":"internal"},"id":"toolu_1"}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15,"cachedContentTokenCount":2},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
	}

	originalReq := []byte(`{"instructions":"test instructions","model":"gpt-5","max_output_tokens":123}`)

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "test-model", originalReq, nil, []byte(line), &param)...)
	}

	var (
		gotTextDone     bool
		gotMessageDone  bool
		gotResponseDone bool
		gotFuncDone     bool

		textDone         string
		messageText      string
		responseID       string
		createdModels    string
		inProgressModels string
		instructions     string
		cachedTokens     int64

		funcName string
		funcArgs string

		posTextDone    = -1
		posPartDone    = -1
		posMessageDone = -1
		posFuncAdded   = -1
	)

	for i, chunk := range out {
		ev, data := parseSSEEvent(t, chunk)
		switch ev {
		case "response.output_text.done":
			gotTextDone = true
			if posTextDone == -1 {
				posTextDone = i
			}
			textDone = data.Get("text").String()
		case "response.content_part.done":
			if posPartDone == -1 {
				posPartDone = i
			}
		case "response.output_item.done":
			switch data.Get("item.type").String() {
			case "message":
				gotMessageDone = true
				if posMessageDone == -1 {
					posMessageDone = i
				}
				messageText = data.Get("item.content.0.text").String()
			case "function_call":
				gotFuncDone = true
				funcName = data.Get("item.name").String()
				funcArgs = data.Get("item.arguments").String()
			}
		case "response.output_item.added":
			if data.Get("item.type").String() == "function_call" && posFuncAdded == -1 {
				posFuncAdded = i
			}
		case "response.created":
			createdModels = data.Get("response.model").String()
		case "response.in_progress":
			inProgressModels = data.Get("response.model").String()
		case "response.completed":
			gotResponseDone = true
			responseID = data.Get("response.id").String()
			instructions = data.Get("response.instructions").String()
			cachedTokens = data.Get("response.usage.input_tokens_details.cached_tokens").Int()
		}
	}

	if !gotTextDone {
		t.Fatalf("missing response.output_text.done event")
	}
	if posTextDone == -1 || posPartDone == -1 || posMessageDone == -1 || posFuncAdded == -1 {
		t.Fatalf("missing ordering events: textDone=%d partDone=%d messageDone=%d funcAdded=%d", posTextDone, posPartDone, posMessageDone, posFuncAdded)
	}
	if !(posTextDone < posPartDone && posPartDone < posMessageDone && posMessageDone < posFuncAdded) {
		t.Fatalf("unexpected message/function ordering: textDone=%d partDone=%d messageDone=%d funcAdded=%d", posTextDone, posPartDone, posMessageDone, posFuncAdded)
	}
	if !gotMessageDone {
		t.Fatalf("missing message response.output_item.done event")
	}
	if !gotFuncDone {
		t.Fatalf("missing function_call response.output_item.done event")
	}
	if !gotResponseDone {
		t.Fatalf("missing response.completed event")
	}

	if textDone != "让我先了解" {
		t.Fatalf("unexpected output_text.done text: got %q", textDone)
	}
	if messageText != "让我先了解" {
		t.Fatalf("unexpected message done text: got %q", messageText)
	}

	if responseID != "resp_req_vrtx_1" {
		t.Fatalf("unexpected response id: got %q", responseID)
	}
	if createdModels != "gpt-5" {
		t.Fatalf("response.created models = %q, want gpt-5", createdModels)
	}
	if inProgressModels != "gpt-5" {
		t.Fatalf("response.in_progress models = %q, want gpt-5", inProgressModels)
	}
	if instructions != "test instructions" {
		t.Fatalf("unexpected instructions echo: got %q", instructions)
	}
	if cachedTokens != 2 {
		t.Fatalf("unexpected cached token count: got %d", cachedTokens)
	}

	if funcName != "mcp__serena__list_dir" {
		t.Fatalf("unexpected function name: got %q", funcName)
	}
	if !ojson.Valid(funcArgs) {
		t.Fatalf("invalid function arguments JSON: %q", funcArgs)
	}
	if ojson.Get(funcArgs, "recursive").Bool() != false {
		t.Fatalf("unexpected recursive arg: %v", ojson.Get(funcArgs, "recursive").Value())
	}
	if ojson.Get(funcArgs, "relative_path").String() != "internal" {
		t.Fatalf("unexpected relative_path arg: %q", ojson.Get(funcArgs, "relative_path").String())
	}
}

func differentResponsesGeminiThoughtSignature(t *testing.T) string {
	t.Helper()
	raw, errDecode := base64.StdEncoding.DecodeString(testResponsesGeminiThoughtSignature)
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	raw[len(raw)-1] ^= 1
	return base64.StdEncoding.EncodeToString(raw)
}

func decodedResponsesCarrierSignature(t *testing.T, encryptedContent string) string {
	t.Helper()
	signature, _, _, marked, ok := decodeGeminiResponsesCarrier(encryptedContent)
	if marked && !ok {
		t.Fatalf("invalid Responses carrier envelope: %q", encryptedContent)
	}
	return signature
}

func TestConvertGeminiResponseToOpenAIResponses_ConsecutiveSignedVisibleTextPreservesEverySignature(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"a"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"signed-text"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"b","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"signed-text"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"c","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"signed-text"}}`,
		`data: [DONE]`,
	}
	var param any
	added := make(map[string]string)
	done := make(map[string]string)
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if data.Get("item.type").String() == "reasoning" {
				switch event {
				case "response.output_item.added":
					added[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				case "response.output_item.done":
					done[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				}
			}
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	if len(added) != 0 || len(done) != 0 {
		t.Fatalf("text signatures emitted reasoning items: added=%d done=%d", len(added), len(done))
	}

	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var visibleParts []ojson.Result
	for _, part := range ojson.GetBytesNoCopy(translated, "contents.0.parts").Array() {
		if !part.Get("thought").Bool() && part.Get("text").String() != "" {
			visibleParts = append(visibleParts, part)
		}
	}
	if len(visibleParts) != 2 || visibleParts[0].Get("text").String() != "ab" || visibleParts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || visibleParts[1].Get("text").String() != "c" || visibleParts[1].Get("thoughtSignature").String() != signature2 {
		t.Fatalf("signed visible text did not round-trip by segment: %s", translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_ConsecutiveSignedVisibleTextPreservesEverySignature(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"a"},{"text":"b","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"c","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"signed-text-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	output := ojson.GetBytesNoCopy(out, "output")
	if decodedResponsesCarrierSignature(t, output.Get("0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || output.Get("1.content.0.text").String() != "ab" || decodedResponsesCarrierSignature(t, output.Get("2.encrypted_content").String()) != signature2 || output.Get("3.content.0.text").String() != "c" {
		t.Fatalf("non-stream signed visible text was not segmented: %s", out)
	}

	outputWithoutIDsDoc := ojson.NewDocString(output.Raw)
	_ = outputWithoutIDsDoc.Delete("0.id")
	_ = outputWithoutIDsDoc.Delete("2.id")
	outputWithoutIDs := outputWithoutIDsDoc.Bytes()
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", outputWithoutIDs)
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var visibleParts []ojson.Result
	for _, part := range ojson.GetBytesNoCopy(translated, "contents.0.parts").Array() {
		if !part.Get("thought").Bool() && part.Get("text").String() != "" {
			visibleParts = append(visibleParts, part)
		}
	}
	if len(visibleParts) != 2 || visibleParts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || visibleParts[1].Get("thoughtSignature").String() != signature2 {
		t.Fatalf("non-stream signatures did not round-trip after client stripped reasoning IDs: %s", translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_SignedVisibleThenUnsignedPreservesBoundary(t *testing.T) {
	lines := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"signed","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"signed-then-unsigned"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"unsigned"}]},"finishReason":"STOP"}],"responseId":"signed-then-unsigned"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range lines {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "signed" || parts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || parts[1].Get("text").String() != "unsigned" || parts[1].Get("thoughtSignature").String() != "" {
		t.Fatalf("signed/unsigned visible boundary changed: output=%s translated=%s", completed.Raw, translated)
	}
	if strings.Contains(completed.Raw, geminiResponsesCarrierPrefix) || strings.Contains(string(translated), geminiResponsesCarrierPrefix) {
		t.Fatalf("Cached text carrier must not appear on either wire: output=%s translated=%s", completed.Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_LeadingCarrierDoesNotCrossSignedThought(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	lines := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"leading-before-signed-thought"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"reason","thought":true,"thoughtSignature":"` + signature2 + `"}]}}],"responseId":"leading-before-signed-thought"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"responseId":"leading-before-signed-thought"}}`,
		`data: [DONE]`,
	}
	var param any
	var streamOutput ojson.Result
	for _, line := range lines {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				streamOutput = data.Get("response.output")
			}
		}
	}
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"reason","thought":true,"thoughtSignature":"` + signature2 + `"},{"text":"answer"}]},"finishReason":"STOP"}],"responseId":"leading-before-signed-thought-nonstream"}`)
	nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)

	for name, output := range map[string]ojson.Result{"stream": streamOutput, "non-stream": ojson.GetBytesNoCopy(nonStream, "output")} {
		request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
		request, _ = ojson.SetRawBytes(request, "input", []byte(output.Raw))
		translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
		parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
		if len(parts) != 3 || !parts[0].Get("text").Exists() || parts[0].Get("text").String() != "" || parts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || parts[1].Get("text").String() != "reason" || !parts[1].Get("thought").Bool() || parts[1].Get("thoughtSignature").String() != signature2 || parts[2].Get("text").String() != "answer" || parts[2].Get("thoughtSignature").String() != "" {
			t.Fatalf("%s leading carrier crossed signed thought: output=%s translated=%s", name, output.Raw, translated)
		}
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_SignedVisibleThenUnsignedPreservesBoundary(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"signed","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"unsigned"}]},"finishReason":"STOP"}],"responseId":"signed-then-unsigned-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(ojson.GetBytesNoCopy(out, "output").Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "signed" || parts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || parts[1].Get("text").String() != "unsigned" || parts[1].Get("thoughtSignature").String() != "" {
		t.Fatalf("non-stream signed/unsigned visible boundary changed: output=%s translated=%s", ojson.GetBytesNoCopy(out, "output").Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_TrailingCarrierDirectionDoesNotDependOnID(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"trailing-direction-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(ojson.GetBytesNoCopy(out, "output").Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "answer" || parts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || !parts[1].Get("text").Exists() || parts[1].Get("text").String() != "" || parts[1].Get("thoughtSignature").String() != signature2 {
		t.Fatalf("non-stream trailing carrier changed direction: output=%s translated=%s", ojson.GetBytesNoCopy(out, "output").Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_CachedTrailingCarrierPreservesDirection(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	lines := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"trailing-direction-stream"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"trailing-direction-stream"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range lines {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != "answer" || parts[0].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature || !parts[1].Get("text").Exists() || parts[1].Get("text").String() != "" || parts[1].Get("thoughtSignature").String() != signature2 {
		t.Fatalf("Cached trailing carrier changed direction: output=%s translated=%s", completed.Raw, translated)
	}
	if strings.Contains(completed.Raw, geminiResponsesCarrierPrefix) || strings.Contains(string(translated), geminiResponsesCarrierPrefix) {
		t.Fatalf("Cached Responses carrier leaked across protocol boundary: output=%s translated=%s", completed.Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_VisibleSignatureDoesNotOverwriteSignedThought(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"one","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"signed-thought-visible"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"signed-thought-visible"}}`,
		`data: [DONE]`,
	}
	var param any
	added := make(map[string]string)
	done := make(map[string]string)
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if data.Get("item.type").String() == "reasoning" {
				switch event {
				case "response.output_item.added":
					added[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				case "response.output_item.done":
					done[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				}
			}
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	for id, signature := range added {
		if done[id] != signature {
			t.Fatalf("reasoning item %s changed signature from %q to %q", id, signature, done[id])
		}
	}
	if len(completed.Array()) != 2 || decodedResponsesCarrierSignature(t, completed.Get("0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || completed.Get("1.type").String() != "message" {
		t.Fatalf("Visible signature changed the reasoning timeline: %s", completed.Raw)
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var signatures []string
	visibleSignature := ""
	for _, part := range ojson.GetBytesNoCopy(translated, "contents.0.parts").Array() {
		if signature := part.Get("thoughtSignature").String(); signature != "" {
			signatures = append(signatures, signature)
			if part.Get("text").String() == "answer" {
				visibleSignature = signature
			}
		}
	}
	if len(signatures) != 2 || visibleSignature != signature2 {
		t.Fatalf("thought/visible signatures did not round-trip: signatures=%v visible=%q translated=%s", signatures, visibleSignature, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_FlushesVisibleSignatureBeforeLaterThought(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	const signature3 = "third-distinct-gemini-signature-123456"
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"thought-a","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"visible-before-thought"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + signature2 + `"}]}}],"responseId":"visible-before-thought"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"thought-c","thought":true,"thoughtSignature":"` + signature3 + `"}]},"finishReason":"STOP"}],"responseId":"visible-before-thought"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	if len(completed.Array()) != 3 || decodedResponsesCarrierSignature(t, completed.Get("0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || completed.Get("1.type").String() != "message" || decodedResponsesCarrierSignature(t, completed.Get("2.encrypted_content").String()) != signature3 {
		t.Fatalf("visible signature crossed later thought: %s", completed.Raw)
	}
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", []byte(`{"input":`+completed.Raw+`}`), false)
	if ojson.GetBytesNoCopy(translated, "contents.0.parts.1.text").String() != "answer" || ojson.GetBytesNoCopy(translated, "contents.0.parts.1.thoughtSignature").String() != signature2 || ojson.GetBytesNoCopy(translated, "contents.0.parts.2.text").String() != "thought-c" {
		t.Fatalf("cached visible signature crossed later thought on replay: %s", translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_FunctionAndTrailingSignaturesRoundTrip(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"name":"run_command","args":{"command":"true"}}}]}}],"responseId":"function-trailing"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"function-trailing"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var signatures []string
	for _, content := range ojson.GetBytesNoCopy(translated, "contents").Array() {
		for _, part := range content.Get("parts").Array() {
			if signature := part.Get("thoughtSignature").String(); signature != "" {
				signatures = append(signatures, signature)
			}
		}
	}
	if len(signatures) != 2 || signatures[0] != testResponsesGeminiThoughtSignature || signatures[1] != signature2 {
		t.Fatalf("function/trailing signatures = %v; completed=%s translated=%s", signatures, completed.Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_FunctionAndTrailingSignaturesPreserveOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"name":"run_command","args":{"command":"true"}}},{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"function-trailing-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || ojson.GetBytesNoCopy(out, "output.1.type").String() != "function_call" || decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.2.encrypted_content").String()) != signature2 {
		t.Fatalf("non-stream function/trailing order malformed: %s", out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_FunctionThenTrailingSignatureHasStreamParity(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"preamble"},{"functionCall":{"name":"run_command","args":{"command":"true"}}},{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]},"finishReason":"STOP"}],"responseId":"function-trailing-parity"}`)

	var param any
	var streamOutput ojson.Result
	streamEvents := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, append([]byte("data: "), raw...), &param)
	streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("[DONE]"), &param)...)
	for _, chunk := range streamEvents {
		event, data := parseSSEEvent(t, chunk)
		if event == "response.completed" {
			streamOutput = data.Get("response.output")
		}
	}
	nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	nonStreamOutput := ojson.GetBytesNoCopy(nonStream, "output")
	for name, output := range map[string]ojson.Result{"stream": streamOutput, "non-stream": nonStreamOutput} {
		items := output.Array()
		if len(items) != 3 || items[0].Get("type").String() != "message" || items[1].Get("type").String() != "function_call" || items[2].Get("type").String() != "reasoning" {
			t.Fatalf("%s function/trailing order malformed: %s", name, output.Raw)
		}
		signature, direction, targetKind, marked, ok := decodeGeminiResponsesCarrier(items[2].Get("encrypted_content").String())
		if !marked || !ok || signature != testResponsesGeminiThoughtSignature || direction != geminiResponsesCarrierPrevious || targetKind != geminiResponsesCarrierFunction {
			t.Fatalf("%s function/trailing carrier malformed: %s", name, output.Raw)
		}
		request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
		request, _ = ojson.SetRawBytes(request, "input", []byte(output.Raw))
		translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
		parts := ojson.GetBytesNoCopy(translated, "contents.0.parts").Array()
		if len(parts) != 2 || parts[0].Get("text").String() != "preamble" || parts[1].Get("functionCall.name").String() != "run_command" || parts[1].Get("thoughtSignature").String() != testResponsesGeminiThoughtSignature {
			t.Fatalf("%s trailing function signature did not replay: %s", name, translated)
		}
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_TrailingSignatureFollowsPendingReasoning(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"thought","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"reasoning-trailing-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.1.encrypted_content").String()) != signature2 {
		t.Fatalf("non-stream reasoning/trailing order malformed: %s", out)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_UnsignedThoughtDoesNotStealFunctionSignature(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"parts":[{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"name":"run_command","args":{"command":"true"}}},{"text":"later thought","thought":true}]},"finishReason":"STOP"}],"responseId":"function-unsigned-thought"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || ojson.GetBytesNoCopy(out, "output.1.type").String() != "function_call" || ojson.GetBytesNoCopy(out, "output.2.summary.0.text").String() != "later thought" || ojson.GetBytesNoCopy(out, "output.2.encrypted_content").String() != "" {
		t.Fatalf("unsigned thought stole function signature: %s", out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_InterleavedThoughtAndTextPreservesOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	line := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"thought-a","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"answer-a"},{"text":"thought-b","thought":true,"thoughtSignature":"` + signature2 + `"},{"text":"answer-b"}]},"finishReason":"STOP"}],"responseId":"interleaved"}}`)
	var param any
	var doneTypes []string
	var completed ojson.Result
	streamEvents := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, line, &param)
	streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("[DONE]"), &param)...)
	for _, chunk := range streamEvents {
		event, data := parseSSEEvent(t, chunk)
		if event == "response.output_item.done" {
			doneTypes = append(doneTypes, data.Get("item.type").String())
		}
		if event == "response.completed" {
			completed = data.Get("response.output")
		}
	}
	if got := strings.Join(doneTypes, ","); got != "reasoning,message,reasoning,message" {
		t.Fatalf("interleaved done order = %q", got)
	}
	if completed.Get("0.summary.0.text").String() != "thought-a" || completed.Get("1.content.0.text").String() != "answer-a" || completed.Get("2.summary.0.text").String() != "thought-b" || completed.Get("3.content.0.text").String() != "answer-b" {
		t.Fatalf("interleaved completed output malformed: %s", completed.Raw)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_InterleavedThoughtAndTextPreservesOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"thought-a","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"answer-a"},{"text":"thought-b","thought":true,"thoughtSignature":"` + signature2 + `"},{"text":"answer-b"}]},"finishReason":"STOP"}],"responseId":"interleaved-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.#").Int(); got != 4 {
		t.Fatalf("interleaved non-stream output count = %d; output=%s", got, out)
	}
	if ojson.GetBytesNoCopy(out, "output.0.type").String() != "reasoning" || ojson.GetBytesNoCopy(out, "output.1.type").String() != "message" || ojson.GetBytesNoCopy(out, "output.2.type").String() != "reasoning" || ojson.GetBytesNoCopy(out, "output.3.type").String() != "message" {
		t.Fatalf("interleaved non-stream order malformed: %s", out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_LeadingEmptyAndSignedTextRoundTripInOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"leading-empty-signed-text"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"leading-empty-signed-text"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var signatures []string
	visibleSignature := ""
	for _, part := range ojson.GetBytesNoCopy(translated, "contents.0.parts").Array() {
		if signature := part.Get("thoughtSignature").String(); signature != "" {
			signatures = append(signatures, signature)
			if part.Get("text").String() == "answer" {
				visibleSignature = signature
			}
		}
	}
	if len(signatures) != 2 || signatures[0] != testResponsesGeminiThoughtSignature || visibleSignature != signature2 {
		t.Fatalf("leading empty/signed text signatures=%v visible=%q translated=%s", signatures, visibleSignature, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_SignedTextAndTrailingSignatureRoundTripInOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"responseId":"signed-text-trailing"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"signed-text-trailing"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	if len(completed.Array()) != 1 || completed.Get("0.type").String() != "message" {
		t.Fatalf("signed text/trailing completed order malformed: %s", completed.Raw)
	}
	request := []byte(`{"model":"gemini-3.6-flash-high","input":[]}`)
	request, _ = ojson.SetRawBytes(request, "input", []byte(completed.Raw))
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	var signatures []string
	for _, part := range ojson.GetBytesNoCopy(translated, "contents.0.parts").Array() {
		if signature := part.Get("thoughtSignature").String(); signature != "" {
			signatures = append(signatures, signature)
		}
	}
	if len(signatures) != 2 || signatures[0] != testResponsesGeminiThoughtSignature || signatures[1] != signature2 {
		t.Fatalf("signed text/trailing signatures = %v; translated=%s", signatures, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_PreservesMultipleLeadingEmptySignatures(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	line := []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"leading-empty-signatures"}}`)
	var param any
	var completed ojson.Result
	streamEvents := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, line, &param)
	streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("[DONE]"), &param)...)
	for _, chunk := range streamEvents {
		event, data := parseSSEEvent(t, chunk)
		if event == "response.completed" {
			completed = data.Get("response.output")
		}
	}
	if decodedResponsesCarrierSignature(t, completed.Get("0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || decodedResponsesCarrierSignature(t, completed.Get("1.encrypted_content").String()) != signature2 {
		t.Fatalf("leading empty signatures were not preserved: %s", completed.Raw)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_SignedTextAndTrailingSignatureRoundTripInOrder(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"","thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"signed-text-trailing-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()) != testResponsesGeminiThoughtSignature || ojson.GetBytesNoCopy(out, "output.1.type").String() != "message" || decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.2.encrypted_content").String()) != signature2 {
		t.Fatalf("non-stream signed text/trailing order malformed: %s", out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_DistinctSignedThoughtsUseDistinctItems(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"one","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"signed-thoughts"}}`,
		`data: {"response":{"candidates":[{"content":{"parts":[{"text":"two","thought":true,"thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"signed-thoughts"}}`,
		`data: [DONE]`,
	}
	var param any
	added := make(map[string]string)
	done := make(map[string]string)
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if data.Get("item.type").String() == "reasoning" {
				switch event {
				case "response.output_item.added":
					added[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				case "response.output_item.done":
					done[data.Get("item.id").String()] = data.Get("item.encrypted_content").String()
				}
			}
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	if len(added) != 2 || len(done) != 2 {
		t.Fatalf("reasoning items added/done = %d/%d, want 2/2", len(added), len(done))
	}
	for id, signature := range added {
		if done[id] != signature {
			t.Fatalf("reasoning item %s changed signature from %q to %q", id, signature, done[id])
		}
	}
	if got := decodedResponsesCarrierSignature(t, completed.Get("0.encrypted_content").String()); got != testResponsesGeminiThoughtSignature {
		t.Fatalf("first completed signature = %q", got)
	}
	if got := decodedResponsesCarrierSignature(t, completed.Get("1.encrypted_content").String()); got != signature2 {
		t.Fatalf("second completed signature = %q", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_DistinctSignedThoughtsUseDistinctItems(t *testing.T) {
	signature2 := differentResponsesGeminiThoughtSignature(t)
	raw := []byte(`{"candidates":[{"content":{"parts":[{"text":"one","thought":true,"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"},{"text":"two","thought":true,"thoughtSignature":"` + signature2 + `"}]},"finishReason":"STOP"}],"responseId":"signed-thoughts-nonstream"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.#").Int(); got != 2 {
		t.Fatalf("reasoning output count = %d, want 2; output=%s", got, out)
	}
	if got := decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()); got != testResponsesGeminiThoughtSignature {
		t.Fatalf("first signature = %q; output=%s", got, out)
	}
	if got := decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.1.encrypted_content").String()); got != signature2 {
		t.Fatalf("second signature = %q; output=%s", got, out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_VisibleSignatureCompletesActiveReasoning(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hidden thought","thought":true}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_active_reasoning"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"visible answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":15},"modelVersion":"gemini-3.6-flash","responseId":"resp_active_reasoning"}}`,
	}
	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param)...)
	}
	var doneTypes []string
	var addedID, addedSignature, doneID, doneSignature string
	for _, chunk := range out {
		event, data := parseSSEEvent(t, chunk)
		if event == "response.output_item.added" && data.Get("item.type").String() == "reasoning" {
			addedID = data.Get("item.id").String()
			addedSignature = data.Get("item.encrypted_content").String()
		}
		if event != "response.output_item.done" {
			continue
		}
		doneTypes = append(doneTypes, data.Get("item.type").String())
		if data.Get("item.type").String() == "reasoning" {
			doneID = data.Get("item.id").String()
			doneSignature = data.Get("item.encrypted_content").String()
		}
	}
	if got := strings.Join(doneTypes, ","); got != "reasoning,message" {
		t.Fatalf("done item order = %q, want reasoning,message", got)
	}
	if addedID == "" || addedID != doneID || decodedResponsesCarrierSignature(t, addedSignature) != testResponsesGeminiThoughtSignature || doneSignature != addedSignature {
		t.Fatalf("reasoning item changed between added and done: added=(%q,%q) done=(%q,%q)", addedID, addedSignature, doneID, doneSignature)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_LateThoughtSignatureIsImmutable(t *testing.T) {
	signature := differentResponsesGeminiThoughtSignature(t)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"one","thought":true}]}}],"responseId":"late-thought-signature"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"two","thought":true,"thoughtSignature":"` + signature + `"}]},"finishReason":"STOP"}],"responseId":"late-thought-signature"}}`,
		`data: [DONE]`,
	}
	var param any
	var addedID, addedSignature, doneID, doneSignature, doneText string
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "reasoning" {
					addedID = data.Get("item.id").String()
					addedSignature = data.Get("item.encrypted_content").String()
				}
			case "response.output_item.done":
				if data.Get("item.type").String() == "reasoning" {
					doneID = data.Get("item.id").String()
					doneSignature = data.Get("item.encrypted_content").String()
					doneText = data.Get("item.summary.0.text").String()
				}
			}
		}
	}
	if addedID == "" || addedID != doneID || decodedResponsesCarrierSignature(t, addedSignature) != signature || doneSignature != addedSignature || doneText != "onetwo" {
		t.Fatalf("late thought signature replay malformed: added=(%q,%q) done=(%q,%q,%q)", addedID, addedSignature, doneID, doneSignature, doneText)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_DoneFinalizesStartedStreamExactlyOnce(t *testing.T) {
	var param any
	ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"unsigned thought","thought":true}]}}],"responseId":"done-finalize"}}`), &param)
	out := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("[DONE]"), &param)

	var deltas []string
	outputDoneCount := 0
	completedCount := 0
	for _, chunk := range out {
		event, data := parseSSEEvent(t, chunk)
		switch event {
		case "response.reasoning_summary_text.delta":
			deltas = append(deltas, data.Get("delta").String())
		case "response.output_item.done":
			outputDoneCount++
		case "response.completed":
			completedCount++
		}
	}
	if strings.Join(deltas, "") != "unsigned thought" || outputDoneCount != 1 || completedCount != 1 {
		t.Fatalf("DONE finalization malformed: deltas=%q output_done=%d completed=%d", deltas, outputDoneCount, completedCount)
	}
	if duplicate := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("[DONE]"), &param); len(duplicate) != 0 {
		t.Fatalf("duplicate DONE emitted %d events", len(duplicate))
	}
}

func TestConvertGeminiResponseToOpenAIResponses_FinishReasonThenDoneDoesNotDuplicateCompletion(t *testing.T) {
	var param any
	out := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"responseId":"finish-then-done"}}`), &param)
	out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("data: [DONE]"), &param)...)

	completedCount := 0
	for _, chunk := range out {
		event, _ := parseSSEEvent(t, chunk)
		if event == "response.completed" {
			completedCount++
		}
	}
	if completedCount != 1 {
		t.Fatalf("finish reason followed by DONE emitted %d completion events", completedCount)
	}
	if duplicate := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("data: [DONE]"), &param); len(duplicate) != 0 {
		t.Fatalf("DONE after finish reason emitted %d events", len(duplicate))
	}
	if late := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(`{"candidates":[{"content":{"parts":[{"text":"late"}]}}]}`), &param); len(late) != 0 {
		t.Fatalf("input after completion emitted %d events", len(late))
	}
}

func TestConvertGeminiResponseToOpenAIResponses_BareDoneBeforeStartEmitsNothing(t *testing.T) {
	var param any
	out := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte("data: [DONE]"), &param)
	if len(out) != 0 {
		t.Fatalf("bare DONE emitted %d events", len(out))
	}
	st := param.(*geminiToResponsesState)
	if st.Started || st.Completed {
		t.Fatalf("bare DONE changed stream state: started=%t completed=%t", st.Started, st.Completed)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_VisibleSignatureCompletesReasoning(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hidden thought","thought":true},{"text":"visible answer","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"resp_nonstream_active"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.0.type").String(); got != "reasoning" {
		t.Fatalf("output.0.type = %q, want reasoning; output=%s", got, out)
	}
	if got := decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()); got != testResponsesGeminiThoughtSignature {
		t.Fatalf("reasoning signature = %q, want %q; output=%s", got, testResponsesGeminiThoughtSignature, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.1.type").String(); got != "message" {
		t.Fatalf("output.1.type = %q, want message; output=%s", got, out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_PreservesTextAroundFunction(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"preface"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_mixed_stream"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_command","args":{"command":"true"}}}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_mixed_stream"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"after"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"resp_mixed_stream"}}`,
		`data: [DONE]`,
	}
	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param)...)
	}
	var doneTypes []string
	var completed ojson.Result
	for _, chunk := range out {
		event, data := parseSSEEvent(t, chunk)
		if event == "response.output_item.done" {
			doneTypes = append(doneTypes, data.Get("item.type").String())
		}
		if event == "response.completed" {
			completed = data.Get("response.output")
		}
	}
	if got := strings.Join(doneTypes, ","); got != "message,function_call,message" {
		t.Fatalf("done item order = %q, want message,function_call,message", got)
	}
	if got := completed.Get("0.content.0.text").String(); got != "preface" {
		t.Fatalf("completed first message = %q", got)
	}
	if got := completed.Get("2.content.0.text").String(); got != "after" {
		t.Fatalf("completed trailing message = %q", got)
	}

	requestDoc := ojson.NewDocString(`{"model":"gemini-3.6-flash-high","input":[]}`)
	_ = requestDoc.SetRawBytes("input", []byte(completed.Raw))
	functionOutput := []byte(`{"type":"function_call_output","call_id":"","output":"ok"}`)
	functionOutput, _ = ojson.SetBytes(functionOutput, "call_id", completed.Get("1.call_id").String())
	_ = requestDoc.SetRawBytes("input.-1", functionOutput)
	request := requestDoc.Bytes()
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)
	contents := ojson.GetBytesNoCopy(translated, "contents").Array()
	if len(contents) != 2 || contents[0].Get("role").String() != "model" || contents[1].Get("role").String() != "user" {
		t.Fatalf("mixed turn round-trip roles malformed: %s", translated)
	}
	parts := contents[0].Get("parts").Array()
	if len(parts) != 3 || parts[0].Get("text").String() != "preface" || !parts[1].Get("functionCall").Exists() || parts[2].Get("text").String() != "after" {
		t.Fatalf("mixed turn model parts malformed: %s", translated)
	}
	if !contents[1].Get("parts.0.functionResponse").Exists() {
		t.Fatalf("function response must immediately follow the combined model turn: %s", translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_PendingSignatureBeforeFunctionRoundTrips(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"pending-function-signature"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"native-pending-call","name":"run_command","args":{"command":"true"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"pending-function-signature"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	if !completed.IsArray() {
		t.Fatal("stream did not emit response.completed output")
	}
	callID := ""
	completed.ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "function_call" {
			callID = item.Get("call_id").String()
		}
		return true
	})
	if callID == "" {
		t.Fatalf("completed output has no function call: %s", completed.Raw)
	}

	requestDoc := ojson.NewDocString(`{"model":"gemini-3.6-flash-high","input":[]}`)
	_ = requestDoc.SetRawBytes("input", []byte(completed.Raw))
	functionOutput := []byte(`{"type":"function_call_output","call_id":"","output":"ok"}`)
	functionOutput, _ = ojson.SetBytes(functionOutput, "call_id", callID)
	_ = requestDoc.SetRawBytes("input.-1", functionOutput)
	request := requestDoc.Bytes()
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)

	functionSignature := ""
	detachedSignatures := 0
	ojson.GetBytesNoCopy(translated, "contents.0.parts").ForEach(func(_, part ojson.Result) bool {
		if part.Get("functionCall").Exists() {
			functionSignature = part.Get("thoughtSignature").String()
		}
		if part.Get("text").Exists() && part.Get("text").String() == "" && part.Get("thoughtSignature").String() != "" {
			detachedSignatures++
		}
		return true
	})
	if functionSignature != testResponsesGeminiThoughtSignature || detachedSignatures != 0 {
		t.Fatalf("pending signature was not rebound to function call: function signature=%q detached=%d translated=%s", functionSignature, detachedSignatures, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_SignedTextBeforeSignedFunctionRoundTrips(t *testing.T) {
	toolRaw, errDecode := base64.StdEncoding.DecodeString(testResponsesGeminiThoughtSignature)
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	toolRaw[len(toolRaw)-1] ^= 1
	toolSignature := base64.StdEncoding.EncodeToString(toolRaw)
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"before "}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_signed_mixed"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"tool","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_signed_mixed"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + toolSignature + `","functionCall":{"name":"run_command","args":{"command":"true"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"resp_signed_mixed"}}`,
		`data: [DONE]`,
	}
	var param any
	var completed ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			if event == "response.completed" {
				completed = data.Get("response.output")
			}
		}
	}
	requestDoc := ojson.NewDocString(`{"model":"gemini-3.6-flash-high","input":[]}`)
	_ = requestDoc.SetRawBytes("input", []byte(completed.Raw))
	callID := completed.Get("3.call_id").String()
	functionOutput := []byte(`{"type":"function_call_output","call_id":"","output":"ok"}`)
	functionOutput, _ = ojson.SetBytes(functionOutput, "call_id", callID)
	_ = requestDoc.SetRawBytes("input.-1", functionOutput)
	request := requestDoc.Bytes()
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", request, false)

	var textSignature, functionSignature string
	for _, content := range ojson.GetBytesNoCopy(translated, "contents").Array() {
		for _, part := range content.Get("parts").Array() {
			if part.Get("functionCall").Exists() {
				functionSignature = part.Get("thoughtSignature").String()
			} else if part.Get("text").String() == "before tool" {
				textSignature = part.Get("thoughtSignature").String()
			}
		}
	}
	if textSignature != testResponsesGeminiThoughtSignature {
		t.Fatalf("text signature = %q, want %q; translated=%s", textSignature, testResponsesGeminiThoughtSignature, translated)
	}
	if functionSignature != toolSignature {
		t.Fatalf("function signature = %q, want %q; completed=%s translated=%s", functionSignature, toolSignature, completed.Raw, translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_PreservesTextAroundSignedFunction(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"preface"},{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"name":"run_command","args":{"command":"true"}}},{"text":"after"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3.6-flash","responseId":"resp_nonstream_order"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.0.type").String(); got != "message" {
		t.Fatalf("output.0.type = %q, want message; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.1.type").String(); got != "reasoning" {
		t.Fatalf("output.1.type = %q, want reasoning; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.2.type").String(); got != "function_call" {
		t.Fatalf("output.2.type = %q, want function_call; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.3.type").String(); got != "message" {
		t.Fatalf("output.3.type = %q, want trailing message; output=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.3.content.0.text").String(); got != "after" {
		t.Fatalf("trailing message = %q, want after; output=%s", got, out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_CachesSignatureAfterVisibleText(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"visible answer"}]}}],"modelVersion":"gemini-3.6-flash","responseId":"resp_detached"}}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":15},"modelVersion":"gemini-3.6-flash","responseId":"resp_detached"}}`,
	}
	var param any
	var doneTypes []string
	var completedOutput ojson.Result
	for _, line := range in {
		for _, chunk := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param) {
			event, data := parseSSEEvent(t, chunk)
			switch event {
			case "response.output_item.done":
				doneTypes = append(doneTypes, data.Get("item.type").String())
			case "response.completed":
				completedOutput = data.Get("response.output")
			}
		}
	}
	if got := strings.Join(doneTypes, ","); got != "message" || len(completedOutput.Array()) != 1 {
		t.Fatalf("unexpected client timeline: done=%s output=%s", got, completedOutput.Raw)
	}
	translated, _ := ConvertOpenAIResponsesRequestToGemini("gemini-3.6-flash-high", []byte(`{"input":`+completedOutput.Raw+`}`), false)
	if ojson.GetBytesNoCopy(translated, "contents.0.parts.0.thoughtSignature").String() != testResponsesGeminiThoughtSignature {
		t.Fatalf("cached signature was not replayed: %s", translated)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_GeminiToolSignature(t *testing.T) {
	line := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + testResponsesGeminiThoughtSignature + `","functionCall":{"id":"native-id","name":"run_command","args":{"command":"true"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":15},"modelVersion":"gemini-3.6-flash","responseId":"resp_tool_sig"}}`
	var param any
	out := ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-3.6-flash-high", nil, nil, []byte(line), &param)
	var doneTypes []string
	var signature string
	for _, chunk := range out {
		event, data := parseSSEEvent(t, chunk)
		if event != "response.output_item.done" {
			continue
		}
		doneTypes = append(doneTypes, data.Get("item.type").String())
		if data.Get("item.type").String() == "reasoning" {
			signature = data.Get("item.encrypted_content").String()
		}
	}
	if got := strings.Join(doneTypes, ","); got != "reasoning,function_call" {
		t.Fatalf("tool signature item order = %q, want reasoning,function_call", got)
	}
	if decodedResponsesCarrierSignature(t, signature) != testResponsesGeminiThoughtSignature {
		t.Fatalf("tool signature = %q, want %q", signature, testResponsesGeminiThoughtSignature)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_DetachedSignature(t *testing.T) {
	raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"visible answer"},{"text":"","thoughtSignature":"` + testResponsesGeminiThoughtSignature + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"thoughtsTokenCount":3,"totalTokenCount":15},"modelVersion":"gemini-3.6-flash","responseId":"resp_nonstream_detached"}`)
	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-3.6-flash-high", nil, nil, raw, nil)
	if got := ojson.GetBytesNoCopy(out, "output.0.type").String(); got != "reasoning" {
		t.Fatalf("output.0.type = %q, want reasoning; output=%s", got, out)
	}
	if got := decodedResponsesCarrierSignature(t, ojson.GetBytesNoCopy(out, "output.0.encrypted_content").String()); got != testResponsesGeminiThoughtSignature {
		t.Fatalf("detached signature = %q, want %q; output=%s", got, testResponsesGeminiThoughtSignature, out)
	}
	if got := ojson.GetBytesNoCopy(out, "output.1.type").String(); got != "message" {
		t.Fatalf("output.1.type = %q, want message; output=%s", got, out)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_ReasoningEncryptedContent(t *testing.T) {
	sig := "RXE0RENrZ0lDeEFDR0FJcVFOZDdjUzlleGFuRktRdFcvSzNyZ2MvWDNCcDQ4RmxSbGxOWUlOVU5kR1l1UHMrMGdkMVp0Vkg3ekdKU0g4YVljc2JjN3lNK0FrdGpTNUdqamI4T3Z0VVNETzdQd3pmcFhUOGl3U3hXUEJvTVFRQ09mWTFyMEtTWGZxUUlJakFqdmFGWk83RW1XRlBKckJVOVpkYzdDKw=="
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"thoughtSignature":"` + sig + `","text":""}]}}],"modelVersion":"test-model","responseId":"req_vrtx_sig"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"a"}]}}],"modelVersion":"test-model","responseId":"req_vrtx_sig"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}],"modelVersion":"test-model","responseId":"req_vrtx_sig"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"modelVersion":"test-model","responseId":"req_vrtx_sig"},"traceId":"t1"}`,
		`data: [DONE]`,
	}

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "test-model", nil, nil, []byte(line), &param)...)
	}

	var (
		addedEnc string
		doneEnc  string
	)
	for _, chunk := range out {
		ev, data := parseSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.added":
			if data.Get("item.type").String() == "reasoning" {
				addedEnc = data.Get("item.encrypted_content").String()
			}
		case "response.output_item.done":
			if data.Get("item.type").String() == "reasoning" {
				doneEnc = data.Get("item.encrypted_content").String()
			}
		}
	}

	if decodedResponsesCarrierSignature(t, addedEnc) != sig {
		t.Fatalf("unexpected encrypted_content in response.output_item.added: got %q", addedEnc)
	}
	if doneEnc != addedEnc || decodedResponsesCarrierSignature(t, doneEnc) != sig {
		t.Fatalf("unexpected encrypted_content in response.output_item.done: got %q", doneEnc)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_FunctionCallEventOrder(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"tool0"}}]}}],"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"tool1"}}]}}],"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"tool2","args":{"a":1}}}]}}],"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_1"},"traceId":"t1"}`,
	}

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "test-model", nil, nil, []byte(line), &param)...)
	}

	posAdded := []int{-1, -1, -1}
	posArgsDelta := []int{-1, -1, -1}
	posArgsDone := []int{-1, -1, -1}
	posItemDone := []int{-1, -1, -1}
	posCompleted := -1
	deltaByIndex := map[int]string{}

	for i, chunk := range out {
		ev, data := parseSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.added":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			idx := int(data.Get("output_index").Int())
			if idx >= 0 && idx < len(posAdded) {
				posAdded[idx] = i
			}
		case "response.function_call_arguments.delta":
			idx := int(data.Get("output_index").Int())
			if idx >= 0 && idx < len(posArgsDelta) {
				posArgsDelta[idx] = i
				deltaByIndex[idx] = data.Get("delta").String()
			}
		case "response.function_call_arguments.done":
			idx := int(data.Get("output_index").Int())
			if idx >= 0 && idx < len(posArgsDone) {
				posArgsDone[idx] = i
			}
		case "response.output_item.done":
			if data.Get("item.type").String() != "function_call" {
				continue
			}
			idx := int(data.Get("output_index").Int())
			if idx >= 0 && idx < len(posItemDone) {
				posItemDone[idx] = i
			}
		case "response.completed":
			posCompleted = i

			output := data.Get("response.output")
			if !output.Exists() || !output.IsArray() {
				t.Fatalf("missing response.output in response.completed")
			}
			if len(output.Array()) != 3 {
				t.Fatalf("unexpected response.output length: got %d", len(output.Array()))
			}
			if data.Get("response.output.0.name").String() != "tool0" || data.Get("response.output.0.arguments").String() != "{}" {
				t.Fatalf("unexpected output[0]: %s", data.Get("response.output.0").Raw)
			}
			if data.Get("response.output.1.name").String() != "tool1" || data.Get("response.output.1.arguments").String() != "{}" {
				t.Fatalf("unexpected output[1]: %s", data.Get("response.output.1").Raw)
			}
			if data.Get("response.output.2.name").String() != "tool2" {
				t.Fatalf("unexpected output[2] name: %s", data.Get("response.output.2").Raw)
			}
			if !ojson.Valid(data.Get("response.output.2.arguments").String()) {
				t.Fatalf("unexpected output[2] arguments: %q", data.Get("response.output.2.arguments").String())
			}
		}
	}

	if posCompleted == -1 {
		t.Fatalf("missing response.completed event")
	}
	for idx := 0; idx < 3; idx++ {
		if posAdded[idx] == -1 || posArgsDelta[idx] == -1 || posArgsDone[idx] == -1 || posItemDone[idx] == -1 {
			t.Fatalf("missing function call events for output_index %d: added=%d argsDelta=%d argsDone=%d itemDone=%d", idx, posAdded[idx], posArgsDelta[idx], posArgsDone[idx], posItemDone[idx])
		}
		if !(posAdded[idx] < posArgsDelta[idx] && posArgsDelta[idx] < posArgsDone[idx] && posArgsDone[idx] < posItemDone[idx]) {
			t.Fatalf("unexpected ordering for output_index %d: added=%d argsDelta=%d argsDone=%d itemDone=%d", idx, posAdded[idx], posArgsDelta[idx], posArgsDone[idx], posItemDone[idx])
		}
		if idx > 0 && !(posItemDone[idx-1] < posAdded[idx]) {
			t.Fatalf("function call events overlap between %d and %d: prevDone=%d nextAdded=%d", idx-1, idx, posItemDone[idx-1], posAdded[idx])
		}
	}

	if deltaByIndex[0] != "{}" {
		t.Fatalf("unexpected delta for output_index 0: got %q", deltaByIndex[0])
	}
	if deltaByIndex[1] != "{}" {
		t.Fatalf("unexpected delta for output_index 1: got %q", deltaByIndex[1])
	}
	if deltaByIndex[2] == "" || !ojson.Valid(deltaByIndex[2]) || ojson.Get(deltaByIndex[2], "a").Int() != 1 {
		t.Fatalf("unexpected delta for output_index 2: got %q", deltaByIndex[2])
	}
	if !(posItemDone[2] < posCompleted) {
		t.Fatalf("response.completed should be after last output_item.done: last=%d completed=%d", posItemDone[2], posCompleted)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_ResponseOutputOrdering(t *testing.T) {
	in := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"tool0","args":{"x":"y"}}}]}}],"modelVersion":"test-model","responseId":"req_vrtx_2"},"traceId":"t2"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}],"modelVersion":"test-model","responseId":"req_vrtx_2"},"traceId":"t2"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2,"cachedContentTokenCount":0},"modelVersion":"test-model","responseId":"req_vrtx_2"},"traceId":"t2"}`,
	}

	var param any
	var out [][]byte
	for _, line := range in {
		out = append(out, ConvertGeminiResponseToOpenAIResponses(context.Background(), "test-model", nil, nil, []byte(line), &param)...)
	}

	posFuncDone := -1
	posMsgAdded := -1
	posCompleted := -1

	for i, chunk := range out {
		ev, data := parseSSEEvent(t, chunk)
		switch ev {
		case "response.output_item.done":
			if data.Get("item.type").String() == "function_call" && data.Get("output_index").Int() == 0 {
				posFuncDone = i
			}
		case "response.output_item.added":
			if data.Get("item.type").String() == "message" && data.Get("output_index").Int() == 1 {
				posMsgAdded = i
			}
		case "response.completed":
			posCompleted = i
			if data.Get("response.output.0.type").String() != "function_call" {
				t.Fatalf("expected response.output[0] to be function_call: %s", data.Get("response.output.0").Raw)
			}
			if data.Get("response.output.1.type").String() != "message" {
				t.Fatalf("expected response.output[1] to be message: %s", data.Get("response.output.1").Raw)
			}
			if data.Get("response.output.1.content.0.text").String() != "hi" {
				t.Fatalf("unexpected message text in response.output[1]: %s", data.Get("response.output.1").Raw)
			}
		}
	}

	if posFuncDone == -1 || posMsgAdded == -1 || posCompleted == -1 {
		t.Fatalf("missing required events: funcDone=%d msgAdded=%d completed=%d", posFuncDone, posMsgAdded, posCompleted)
	}
	if !(posFuncDone < posMsgAdded) {
		t.Fatalf("expected function_call to complete before message is added: funcDone=%d msgAdded=%d", posFuncDone, posMsgAdded)
	}
	if !(posMsgAdded < posCompleted) {
		t.Fatalf("expected response.completed after message added: msgAdded=%d completed=%d", posMsgAdded, posCompleted)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_RestoresAdditionalNamespaceCustomToolCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gemini-2.5-flash",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	chunks := [][]byte{
		[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__exec","args":{"input":"pwd"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-flash","responseId":"resp_custom_stream"}`),
		[]byte("data: [DONE]"),
	}

	var param any
	var added, inputDone, done, completed ojson.Result
	functionEvents := 0
	for _, chunk := range chunks {
		for _, output := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", originalRequest, nil, chunk, &param) {
			event, data := parseSSEEvent(t, output)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "custom_tool_call" {
					added = data
				}
			case "response.custom_tool_call_input.done":
				inputDone = data
			case "response.output_item.done":
				if data.Get("item.type").String() == "custom_tool_call" {
					done = data
				}
			case "response.function_call_arguments.delta", "response.function_call_arguments.done":
				functionEvents++
			case "response.completed":
				completed = data
			}
		}
	}

	if !added.Exists() || !inputDone.Exists() || !done.Exists() || !completed.Exists() {
		t.Fatalf("missing custom tool lifecycle events: added=%v input_done=%v done=%v completed=%v", added.Exists(), inputDone.Exists(), done.Exists(), completed.Exists())
	}
	if functionEvents != 0 {
		t.Fatalf("function call events = %d, want 0", functionEvents)
	}
	for _, test := range []struct {
		label string
		item  ojson.Result
	}{
		{label: "added", item: added.Get("item")},
		{label: "done", item: done.Get("item")},
		{label: "completed", item: completed.Get("response.output.0")},
	} {
		if got := test.item.Get("name").String(); got != "exec" {
			t.Fatalf("%s name = %q, want exec", test.label, got)
		}
		if got := test.item.Get("namespace").String(); got != "functions" {
			t.Fatalf("%s namespace = %q, want functions", test.label, got)
		}
	}
	if got := inputDone.Get("input").String(); got != "pwd" {
		t.Fatalf("custom input.done input = %q, want pwd", got)
	}
	if got := done.Get("item.input").String(); got != "pwd" {
		t.Fatalf("done input = %q, want pwd", got)
	}
	if got := completed.Get("response.output.0.type").String(); got != "custom_tool_call" {
		t.Fatalf("completed output type = %q, want custom_tool_call", got)
	}
	if got := completed.Get("response.output.0.input").String(); got != "pwd" {
		t.Fatalf("completed input = %q, want pwd", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_RestoresAdditionalNamespaceCustomToolCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gemini-2.5-flash",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__exec","args":{"input":"pwd"}}}]}}],"modelVersion":"gemini-2.5-flash","responseId":"resp_custom_nonstream"}`)

	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-2.5-flash", originalRequest, nil, raw, nil)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("output.0.type").String(); got != "custom_tool_call" {
		t.Fatalf("non-stream output type = %q, want custom_tool_call; raw: %s", got, out)
	}
	if got := root.Get("output.0.name").String(); got != "exec" {
		t.Fatalf("non-stream output name = %q, want exec", got)
	}
	if got := root.Get("output.0.namespace").String(); got != "functions" {
		t.Fatalf("non-stream output namespace = %q, want functions", got)
	}
	if got := root.Get("output.0.input").String(); got != "pwd" {
		t.Fatalf("non-stream output input = %q, want pwd", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_RestoresAdditionalNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gemini-2.5-flash",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"function","name":"continuity_probe","parameters":{"type":"object","properties":{"value":{"type":"string"}}}}]}]
		}]
	}`)
	chunks := [][]byte{
		[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__continuity_probe","args":{"value":"PROBE"}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-2.5-flash","responseId":"resp_func_stream"}`),
		[]byte("data: [DONE]"),
	}

	var param any
	var added, argDone, done, completed ojson.Result
	for _, chunk := range chunks {
		for _, output := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", originalRequest, nil, chunk, &param) {
			event, data := parseSSEEvent(t, output)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "function_call" {
					added = data
				}
			case "response.function_call_arguments.done":
				argDone = data
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					done = data
				}
			case "response.completed":
				completed = data
			}
		}
	}

	if !added.Exists() || !argDone.Exists() || !done.Exists() || !completed.Exists() {
		t.Fatalf("missing function tool lifecycle events: added=%v arg_done=%v done=%v completed=%v", added.Exists(), argDone.Exists(), done.Exists(), completed.Exists())
	}
	for _, test := range []struct {
		label string
		item  ojson.Result
	}{
		{label: "added", item: added.Get("item")},
		{label: "done", item: done.Get("item")},
		{label: "completed", item: completed.Get("response.output.0")},
	} {
		if got := test.item.Get("name").String(); got != "continuity_probe" {
			t.Fatalf("%s name = %q, want continuity_probe", test.label, got)
		}
		if got := test.item.Get("namespace").String(); got != "functions" {
			t.Fatalf("%s namespace = %q, want functions", test.label, got)
		}
	}
	if got := completed.Get("response.output.0.type").String(); got != "function_call" {
		t.Fatalf("completed output type = %q, want function_call", got)
	}
	if got := ojson.Get(completed.Get("response.output.0.arguments").String(), "value").String(); got != "PROBE" {
		t.Fatalf("completed value = %q, want PROBE", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponsesNonStream_RestoresAdditionalNamespaceFunctionCall(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gemini-2.5-flash",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"function","name":"continuity_probe","parameters":{"type":"object","properties":{"value":{"type":"string"}}}}]}]
		}]
	}`)
	raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__continuity_probe","args":{"value":"PROBE"}}}]}}],"modelVersion":"gemini-2.5-flash","responseId":"resp_func_nonstream"}`)

	out := ConvertGeminiResponseToOpenAIResponsesNonStream(context.Background(), "gemini-2.5-flash", originalRequest, nil, raw, nil)
	root := util.ParseGJSONBytesNoCopy(out)

	if got := root.Get("output.0.type").String(); got != "function_call" {
		t.Fatalf("non-stream output type = %q, want function_call; raw: %s", got, out)
	}
	if got := root.Get("output.0.name").String(); got != "continuity_probe" {
		t.Fatalf("non-stream output name = %q, want continuity_probe", got)
	}
	if got := root.Get("output.0.namespace").String(); got != "functions" {
		t.Fatalf("non-stream output namespace = %q, want functions", got)
	}
	if got := ojson.Get(root.Get("output.0.arguments").String(), "value").String(); got != "PROBE" {
		t.Fatalf("non-stream output value = %q, want PROBE", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_MessageOutputItemDoneFields(t *testing.T) {
	chunks := [][]byte{
		[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-flash","responseId":"resp_item_done_test"}`),
	}
	originalReq := []byte(`{"model":"gemini-2.5-flash","input":"Reply with exactly: hello"}`)

	var param any
	var gotItemDone bool
	for _, chunk := range chunks {
		for _, output := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", originalReq, nil, chunk, &param) {
			event, data := parseSSEEvent(t, output)
			if event == "response.output_item.done" && data.Get("item.type").String() == "message" {
				gotItemDone = true
				if !data.Get("item.content.0.annotations").Exists() {
					t.Fatalf("missing item.content.0.annotations in response.output_item.done: %s", data.Raw)
				}
				if !data.Get("item.content.0.annotations").IsArray() {
					t.Fatalf("item.content.0.annotations should be an array: %s", data.Raw)
				}
				if !data.Get("item.content.0.logprobs").Exists() {
					t.Fatalf("missing item.content.0.logprobs in response.output_item.done: %s", data.Raw)
				}
				if !data.Get("item.content.0.logprobs").IsArray() {
					t.Fatalf("item.content.0.logprobs should be an array: %s", data.Raw)
				}
			}
		}
	}

	if !gotItemDone {
		t.Fatalf("missing message response.output_item.done event")
	}
}

func TestConvertGeminiResponseToOpenAIResponses_PinsRequestPerStream(t *testing.T) {
	originalRequest := []byte(`{
		"model":"gemini-2.5-flash",
		"instructions":"pinned-instructions",
		"input":[{"type":"additional_tools","role":"developer","tools":[
			{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}
		]}]
	}`)
	chunks := [][]byte{
		[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"starting"}]}}],"modelVersion":"gemini-2.5-flash","responseId":"resp_pinned"}`),
		[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"functions__exec","args":{"input":"pwd"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-flash","responseId":"resp_pinned"}`),
		[]byte("data: [DONE]"),
	}

	var param any
	var added, completed ojson.Result
	for i, chunk := range chunks {
		var requestForChunk []byte
		if i == 0 {
			requestForChunk = originalRequest
		}
		for _, output := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", requestForChunk, nil, chunk, &param) {
			event, data := parseSSEEvent(t, output)
			switch event {
			case "response.output_item.added":
				if data.Get("item.type").String() == "custom_tool_call" {
					added = data
				}
			case "response.completed":
				completed = data
			}
		}
	}

	if !added.Exists() || !completed.Exists() {
		t.Fatalf("missing lifecycle events: added=%v completed=%v", added.Exists(), completed.Exists())
	}
	if got := added.Get("item.name").String(); got != "exec" {
		t.Fatalf("added name = %q, want exec", got)
	}
	if got := added.Get("item.namespace").String(); got != "functions" {
		t.Fatalf("added namespace = %q, want functions", got)
	}
	if got := completed.Get("response.instructions").String(); got != "pinned-instructions" {
		t.Fatalf("completed instructions = %q, want pinned-instructions", got)
	}

	// Verify nil tool maps resolved on the first chunk are not rebuilt on subsequent chunks.
	var nilMapParam any
	firstReqNoTools := []byte(`{"model":"gemini-2.5-flash","instructions":"pinned-no-tools"}`)
	laterReqWithTool := []byte(`{"model":"gemini-2.5-flash","instructions":"later-instructions","tools":[{"type":"function","name":"mcp/search","parameters":{"type":"object"}}]}`)
	ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", firstReqNoTools, nil, chunks[0], &nilMapParam)
	var funcAdded, noToolsCompleted ojson.Result
	laterChunk := []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"mcp_search","args":{}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"gemini-2.5-flash","responseId":"resp_pinned_nil"}`)
	for _, output := range ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", laterReqWithTool, nil, laterChunk, &nilMapParam) {
		event, data := parseSSEEvent(t, output)
		switch event {
		case "response.output_item.added":
			if data.Get("item.type").String() == "function_call" {
				funcAdded = data
			}
		case "response.completed":
			noToolsCompleted = data
		}
	}
	if got := funcAdded.Get("item.name").String(); got != "mcp_search" {
		t.Fatalf("nil-map stream tool name = %q, want mcp_search (must not rebuild tool maps on later chunk)", got)
	}
	if got := noToolsCompleted.Get("response.instructions").String(); got != "pinned-no-tools" {
		t.Fatalf("nil-map stream completed instructions = %q, want pinned-no-tools", got)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_NonNormalFinishReasonsMapToIncompleteContentFilter(t *testing.T) {
	ctx := context.Background()
	req := []byte(`{"model":"gemini-4-argon"}`)
	for _, reason := range []string{"MALFORMED_RESPONSE", "MALFORMED_FUNCTION_CALL", "SAFETY", "RECITATION", "PROHIBITED_CONTENT"} {
		t.Run("stream/"+reason, func(t *testing.T) {
			var param any
			chunk := []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"` + reason + `"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11},"modelVersion":"gemini-4-argon","responseId":"resp_1"}`)
			var sawIncomplete bool
			for _, out := range ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-4-argon", req, nil, chunk, &param) {
				event, data := parseSSEEvent(t, out)
				if event == "response.incomplete" {
					sawIncomplete = true
					if got := data.Get("response.status").String(); got != "incomplete" {
						t.Fatalf("response.status = %q, want incomplete", got)
					}
					if got := data.Get("response.incomplete_details.reason").String(); got != "content_filter" {
						t.Fatalf("incomplete_details.reason = %q, want content_filter", got)
					}
				}
				if event == "response.completed" {
					t.Fatalf("unexpected response.completed for finishReason %s: %s", reason, out)
				}
			}
			if !sawIncomplete {
				t.Fatalf("expected response.incomplete event for finishReason %s", reason)
			}
		})

		t.Run("nonstream/"+reason, func(t *testing.T) {
			raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"` + reason + `"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11},"modelVersion":"gemini-4-argon","responseId":"resp_1"}`)
			out := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-4-argon", req, nil, raw, nil)
			if got := ojson.GetBytesNoCopy(out, "status").String(); got != "incomplete" {
				t.Fatalf("non-stream status = %q, want incomplete; payload=%s", got, out)
			}
			if got := ojson.GetBytesNoCopy(out, "incomplete_details.reason").String(); got != "content_filter" {
				t.Fatalf("non-stream incomplete_details.reason = %q, want content_filter; payload=%s", got, out)
			}
		})
	}
}

func TestConvertGeminiResponseToOpenAIResponses_InputBufferReuse(t *testing.T) {
	ctx := context.Background()
	req := []byte(`{"model":"gemini-2.5-flash","tools":[{"googleSearch":{}}]}`)
	chunks := []string{
		`data: {"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"plan","thoughtSignature":"sig-thought-1"}]}}],"modelVersion":"gemini-2.5-flash","responseId":"resp_reused_buf"}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"buffered search answer"}]}}],"modelVersion":"gemini-2.5-flash","responseId":"resp_reused_buf"}`,
		`data: {"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP","groundingMetadata":{"webSearchQueries":["go memory"]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":4,"totalTokenCount":9},"modelVersion":"gemini-2.5-flash","responseId":"resp_reused_buf"}`,
	}

	var param any
	var buf []byte
	var all [][]byte
	for _, chunk := range chunks {
		buf = append(buf[:0], chunk...)
		outs := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-flash", nil, req, buf, &param)
		all = append(all, outs...)
		for i := range buf {
			buf[i] = 'X'
		}
	}

	var completed ojson.Result
	for _, out := range all {
		event, data := parseSSEEvent(t, out)
		if event == "response.completed" {
			completed = data
		}
	}
	if !completed.Exists() {
		t.Fatalf("missing response.completed event")
	}
	if got := completed.Get("response.id").String(); got != "resp_reused_buf" {
		t.Fatalf("response.id = %q, want resp_reused_buf", got)
	}
	if got := completed.Get("response.status").String(); got != "completed" {
		t.Fatalf("response.status = %q, want completed", got)
	}
	var sawReasoningSig, sawSearchText bool
	for _, item := range completed.Get("response.output").Array() {
		switch item.Get("type").String() {
		case "reasoning":
			if item.Get("encrypted_content").String() == encodeGeminiResponsesCarrier("sig-thought-1", geminiResponsesCarrierStandalone, geminiResponsesCarrierText) {
				sawReasoningSig = true
			}
		case "message":
			if item.Get("content.0.text").String() == "buffered search answer" {
				sawSearchText = true
			}
		}
	}
	if !sawReasoningSig {
		t.Fatalf("reasoning signature corrupted after buffer reuse: %s", completed.Raw)
	}
	if !sawSearchText {
		t.Fatalf("buffered web search text corrupted after buffer reuse: %s", completed.Raw)
	}
}

func TestConvertGeminiResponseToOpenAIResponses_MissingAndNullFunctionCallArgs(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "missing args",
			raw:  `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"ping"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"totalTokenCount":6},"modelVersion":"gemini-2.5-flash","responseId":"resp_missing_args"}`,
		},
		{
			name: "null args",
			raw:  `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"ping","args":null}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"totalTokenCount":6},"modelVersion":"gemini-2.5-flash","responseId":"resp_null_args"}`,
		},
	}

	for _, tc := range cases {
		t.Run("nonstream_"+tc.name, func(t *testing.T) {
			out := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-2.5-flash", nil, nil, []byte(tc.raw), nil)
			root := ojson.ParseBytes(out)
			item := root.Get("output.0")
			if item.Get("type").String() != "function_call" {
				t.Fatalf("output.0 type = %q, want function_call (raw=%s)", item.Get("type").String(), out)
			}
			if got := item.Get("arguments").String(); got != "{}" {
				t.Fatalf("non-stream output.0.arguments = %q, want {}", got)
			}
		})

		t.Run("stream_"+tc.name, func(t *testing.T) {
			var param any
			events := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-flash", nil, nil, []byte("data: "+tc.raw), &param)
			var deltaArgs, doneArgs, itemDoneArgs, completedArgs string
			for _, ev := range events {
				evName, data := parseSSEEvent(t, ev)
				switch evName {
				case "response.function_call_arguments.delta":
					deltaArgs = data.Get("delta").String()
				case "response.function_call_arguments.done":
					doneArgs = data.Get("arguments").String()
				case "response.output_item.done":
					if data.Get("item.type").String() == "function_call" {
						itemDoneArgs = data.Get("item.arguments").String()
					}
				case "response.completed":
					completedArgs = data.Get("response.output.0.arguments").String()
				}
			}
			if deltaArgs != "{}" || doneArgs != "{}" || itemDoneArgs != "{}" || completedArgs != "{}" {
				t.Fatalf("stream args mismatch: delta=%q done=%q itemDone=%q completed=%q, want all {}", deltaArgs, doneArgs, itemDoneArgs, completedArgs)
			}
		})
	}
}

func TestConvertGeminiResponseToOpenAIResponses_NullEchoedRequestFieldsNotCoerced(t *testing.T) {
	ctx := context.Background()
	nullReq := []byte(`{
		"model": null,
		"instructions": null,
		"max_output_tokens": null,
		"max_tool_calls": null,
		"parallel_tool_calls": null,
		"previous_response_id": null,
		"prompt_cache_key": null,
		"reasoning": null,
		"safety_identifier": null,
		"service_tier": null,
		"store": null,
		"temperature": null,
		"text": null,
		"tool_choice": null,
		"tools": null,
		"top_logprobs": null,
		"top_p": null,
		"truncation": null,
		"user": null,
		"metadata": null,
		"input": "hello"
	}`)
	rawResp := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-2.5-flash","responseId":"resp_null_echo"}`

	omittedWhenNull := []string{
		"instructions",
		"max_output_tokens",
		"max_tool_calls",
		"parallel_tool_calls",
		"previous_response_id",
		"prompt_cache_key",
		"reasoning",
		"safety_identifier",
		"service_tier",
		"store",
		"temperature",
		"text",
		"tool_choice",
		"tools",
		"top_logprobs",
		"top_p",
		"truncation",
		"user",
		"metadata",
	}

	t.Run("nonstream_null_fields", func(t *testing.T) {
		out := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-2.5-flash", nullReq, nil, []byte(rawResp), nil)
		root := ojson.ParseBytes(out)
		for _, field := range omittedWhenNull {
			if v := root.Get(field); v.Exists() {
				t.Fatalf("non-stream field %q unexpectedly present with value %s", field, v.Raw)
			}
		}
		if got := root.Get("model").String(); got != "gemini-2.5-flash" {
			t.Fatalf("non-stream model = %q, want fallback gemini-2.5-flash", got)
		}
	})

	t.Run("stream_null_fields", func(t *testing.T) {
		var param any
		events := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-flash", nullReq, nil, []byte("data: "+rawResp), &param)
		var completed ojson.Result
		for _, ev := range events {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.completed" {
				completed = data.Get("response")
			}
		}
		if !completed.Exists() {
			t.Fatalf("missing response.completed event")
		}
		for _, field := range append(append([]string{}, omittedWhenNull...), "model") {
			if v := completed.Get(field); v.Exists() {
				t.Fatalf("stream response.completed field %q unexpectedly present with value %s", field, v.Raw)
			}
		}
	})

	t.Run("explicit_zero_typed_values_preserved", func(t *testing.T) {
		typedReq := []byte(`{
			"model": "gpt-5",
			"instructions": "",
			"max_output_tokens": 0,
			"max_tool_calls": 0,
			"parallel_tool_calls": false,
			"store": false,
			"temperature": 0,
			"top_logprobs": 0,
			"top_p": 0
		}`)

		nonStreamOut := ojson.ParseBytes(ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-2.5-flash", typedReq, nil, []byte(rawResp), nil))
		var param any
		var streamCompleted ojson.Result
		for _, ev := range ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-2.5-flash", typedReq, nil, []byte("data: "+rawResp), &param) {
			evName, data := parseSSEEvent(t, ev)
			if evName == "response.completed" {
				streamCompleted = data.Get("response")
			}
		}

		for label, doc := range map[string]ojson.Result{"nonstream": nonStreamOut, "stream": streamCompleted} {
			if v := doc.Get("model"); !v.Exists() || v.String() != "gpt-5" {
				t.Fatalf("%s model = %s, want gpt-5", label, v.Raw)
			}
			if v := doc.Get("instructions"); !v.Exists() || v.Type != ojson.String || v.String() != "" {
				t.Fatalf("%s instructions = %s, want empty string", label, v.Raw)
			}
			if v := doc.Get("max_output_tokens"); !v.Exists() || v.Type != ojson.Number || v.Int() != 0 {
				t.Fatalf("%s max_output_tokens = %s, want 0", label, v.Raw)
			}
			if v := doc.Get("max_tool_calls"); !v.Exists() || v.Type != ojson.Number || v.Int() != 0 {
				t.Fatalf("%s max_tool_calls = %s, want 0", label, v.Raw)
			}
			if v := doc.Get("parallel_tool_calls"); !v.Exists() || v.Type != ojson.False {
				t.Fatalf("%s parallel_tool_calls = %s, want false", label, v.Raw)
			}
			if v := doc.Get("store"); !v.Exists() || v.Type != ojson.False {
				t.Fatalf("%s store = %s, want false", label, v.Raw)
			}
			if v := doc.Get("temperature"); !v.Exists() || v.Type != ojson.Number || v.Float() != 0 {
				t.Fatalf("%s temperature = %s, want 0", label, v.Raw)
			}
			if v := doc.Get("top_logprobs"); !v.Exists() || v.Type != ojson.Number || v.Int() != 0 {
				t.Fatalf("%s top_logprobs = %s, want 0", label, v.Raw)
			}
			if v := doc.Get("top_p"); !v.Exists() || v.Type != ojson.Number || v.Float() != 0 {
				t.Fatalf("%s top_p = %s, want 0", label, v.Raw)
			}
		}
	})
}

func TestConvertGeminiResponseToOpenAIResponses_PreservesUpstreamFunctionCallID(t *testing.T) {
	ctx := context.Background()

	t.Run("regular parallel function calls preserve upstream IDs and roundtrip", func(t *testing.T) {
		requestJSON := []byte(`{"model":"gemini-3-pro","tools":[{"type":"function","name":"read"}]}`)
		rawResponse := []byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call_upstream_abc123", "name": "read", "args": {"path": "README.md"}}},
						{"functionCall": {"id": "  call_upstream_def456  ", "name": "read", "args": {"path": "AGENTS.md"}}}
					]
				},
				"finishReason": "STOP"
			}],
			"modelVersion": "gemini-3-pro",
			"responseId": "resp_fc_ids"
		}`)

		wantIDs := []string{"call_upstream_abc123", "call_upstream_def456"}

		// Non-streaming
		nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, nil)
		nonStreamRoot := util.ParseGJSONBytesNoCopy(nonStream)
		outputs := nonStreamRoot.Get("output").Array()
		if len(outputs) != 2 {
			t.Fatalf("non-stream output count = %d, want 2; raw=%s", len(outputs), nonStream)
		}
		for i, wantID := range wantIDs {
			if got := outputs[i].Get("call_id").String(); got != wantID {
				t.Fatalf("non-stream output[%d].call_id = %q, want %q; raw=%s", i, got, wantID, nonStream)
			}
			if got := outputs[i].Get("id").String(); got != "fc_"+wantID {
				t.Fatalf("non-stream output[%d].id = %q, want %q; raw=%s", i, got, "fc_"+wantID, nonStream)
			}
		}

		// Streaming
		var param any
		var streamEvents [][]byte
		streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, &param)...)
		streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, []byte("[DONE]"), &param)...)

		var addedIDs, deltaItemIDs, argsDoneItemIDs, itemDoneIDs []string
		var completed ojson.Result
		for _, chunk := range streamEvents {
			evName, data := parseSSEEvent(t, chunk)
			switch evName {
			case "response.output_item.added":
				if data.Get("item.type").String() == "function_call" {
					addedIDs = append(addedIDs, data.Get("item.call_id").String())
					if got, want := data.Get("item.id").String(), "fc_"+data.Get("item.call_id").String(); got != want {
						t.Fatalf("added item.id = %q, want %q", got, want)
					}
				}
			case "response.function_call_arguments.delta":
				deltaItemIDs = append(deltaItemIDs, data.Get("item_id").String())
			case "response.function_call_arguments.done":
				argsDoneItemIDs = append(argsDoneItemIDs, data.Get("item_id").String())
			case "response.output_item.done":
				if data.Get("item.type").String() == "function_call" {
					itemDoneIDs = append(itemDoneIDs, data.Get("item.call_id").String())
					if got, want := data.Get("item.id").String(), "fc_"+data.Get("item.call_id").String(); got != want {
						t.Fatalf("done item.id = %q, want %q", got, want)
					}
				}
			case "response.completed":
				completed = data.Get("response")
			}
		}
		for i, wantID := range wantIDs {
			if len(addedIDs) != 2 || addedIDs[i] != wantID {
				t.Fatalf("stream added call_ids = %v, want %v", addedIDs, wantIDs)
			}
			if len(itemDoneIDs) != 2 || itemDoneIDs[i] != wantID {
				t.Fatalf("stream done call_ids = %v, want %v", itemDoneIDs, wantIDs)
			}
			if len(deltaItemIDs) != 2 || deltaItemIDs[i] != "fc_"+wantID {
				t.Fatalf("stream delta item_ids = %v, want fc_ prefixed %v", deltaItemIDs, wantIDs)
			}
			if len(argsDoneItemIDs) != 2 || argsDoneItemIDs[i] != "fc_"+wantID {
				t.Fatalf("stream args.done item_ids = %v, want fc_ prefixed %v", argsDoneItemIDs, wantIDs)
			}
			if got := completed.Get(fmt.Sprintf("output.%d.call_id", i)).String(); got != wantID {
				t.Fatalf("completed output[%d].call_id = %q, want %q", i, got, wantID)
			}
		}

		// Round-trip turn 2 request back to Gemini
		turn2Doc := ojson.NewDocString(`{"model":"gemini-3-pro","input":[{"type":"message","role":"user","content":"read files"}]}`)
		_ = turn2Doc.SetRaw("input.-1", outputs[0].Raw)
		_ = turn2Doc.SetRaw("input.-1", outputs[1].Raw)
		_ = turn2Doc.SetRaw("input.-1", `{"type":"function_call_output","call_id":"call_upstream_def456","output":"agents"}`)
		_ = turn2Doc.SetRaw("input.-1", `{"type":"function_call_output","call_id":"call_upstream_abc123","output":"readme"}`)
		geminiTurn2, errTurn2 := ConvertOpenAIResponsesRequestToGemini("gemini-3-pro", turn2Doc.Bytes(), false)
		if errTurn2 != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToGemini error: %v", errTurn2)
		}
		for i, wantID := range wantIDs {
			if got := ojson.GetBytesNoCopy(geminiTurn2, fmt.Sprintf("contents.1.parts.%d.functionCall.id", i)).String(); got != wantID {
				t.Fatalf("turn2 functionCall[%d].id = %q, want %q; raw=%s", i, got, wantID, geminiTurn2)
			}
			if got := ojson.GetBytesNoCopy(geminiTurn2, fmt.Sprintf("contents.2.parts.%d.functionResponse.id", i)).String(); got != wantID {
				t.Fatalf("turn2 functionResponse[%d].id = %q, want %q; raw=%s", i, got, wantID, geminiTurn2)
			}
		}
	})

	t.Run("custom non-patch tool call preserves upstream ID", func(t *testing.T) {
		requestJSON := []byte(`{"model":"gemini-3-pro","tools":[{"type":"custom","name":"sql_runner"}]}`)
		rawResponse := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_custom_789","name":"sql_runner","args":{"input":"SELECT 1"}}}]},"finishReason":"STOP"}],"responseId":"resp_custom_id"}`)

		nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, nil)
		if got := ojson.GetBytesNoCopy(nonStream, "output.0.call_id").String(); got != "call_custom_789" {
			t.Fatalf("non-stream custom call_id = %q, want call_custom_789; raw=%s", got, nonStream)
		}
		if got := ojson.GetBytesNoCopy(nonStream, "output.0.id").String(); got != "ctc_call_custom_789" {
			t.Fatalf("non-stream custom id = %q, want ctc_call_custom_789; raw=%s", got, nonStream)
		}

		var param any
		streamEvents := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, &param)
		streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, []byte("[DONE]"), &param)...)
		var sawCompleted bool
		for _, chunk := range streamEvents {
			evName, data := parseSSEEvent(t, chunk)
			switch evName {
			case "response.output_item.added", "response.output_item.done":
				if data.Get("item.type").String() == "custom_tool_call" {
					if got := data.Get("item.call_id").String(); got != "call_custom_789" {
						t.Fatalf("%s call_id = %q, want call_custom_789", evName, got)
					}
					if got := data.Get("item.id").String(); got != "ctc_call_custom_789" {
						t.Fatalf("%s id = %q, want ctc_call_custom_789", evName, got)
					}
				}
			case "response.custom_tool_call_input.done":
				if got := data.Get("item_id").String(); got != "ctc_call_custom_789" {
					t.Fatalf("custom_tool_call_input.done item_id = %q, want ctc_call_custom_789", got)
				}
			case "response.completed":
				sawCompleted = true
				if got := data.Get("response.output.0.call_id").String(); got != "call_custom_789" {
					t.Fatalf("completed custom call_id = %q, want call_custom_789", got)
				}
			}
		}
		if !sawCompleted {
			t.Fatal("expected response.completed")
		}
	})

	t.Run("synthesizes fallback call_id when upstream omits or blanks id", func(t *testing.T) {
		rawResponse := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"   ","name":"read","args":{"path":"b"}}}]},"finishReason":"STOP"}],"responseId":"resp_fallback_id"}`)

		nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-3-pro", nil, nil, rawResponse, nil)
		ns0 := ojson.GetBytesNoCopy(nonStream, "output.0.call_id").String()
		ns1 := ojson.GetBytesNoCopy(nonStream, "output.1.call_id").String()
		if !strings.HasPrefix(ns0, "call_") || !strings.HasPrefix(ns1, "call_") || ns0 == ns1 {
			t.Fatalf("non-stream fallback call_ids = (%q, %q), want distinct call_ IDs", ns0, ns1)
		}

		var param any
		streamEvents := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", nil, nil, rawResponse, &param)
		streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", nil, nil, []byte("[DONE]"), &param)...)
		var streamIDs []string
		for _, chunk := range streamEvents {
			evName, data := parseSSEEvent(t, chunk)
			if evName == "response.output_item.done" && data.Get("item.type").String() == "function_call" {
				streamIDs = append(streamIDs, data.Get("item.call_id").String())
			}
		}
		if len(streamIDs) != 2 || !strings.HasPrefix(streamIDs[0], "call_") || !strings.HasPrefix(streamIDs[1], "call_") || streamIDs[0] == streamIDs[1] {
			t.Fatalf("stream fallback call_ids = %v, want 2 distinct call_ IDs", streamIDs)
		}
	})

	t.Run("disambiguates duplicate upstream IDs across parallel calls without losing turn 2 results", func(t *testing.T) {
		requestJSON := []byte(`{"model":"gemini-3-pro","tools":[{"type":"function","name":"read"},{"type":"function","name":"write"}]}`)
		rawResponse := []byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call_dup", "name": "read", "args": {"path": "a.md"}}},
						{"functionCall": {"id": "  call_dup  ", "name": "write", "args": {"path": "b.md"}}}
					]
				},
				"finishReason": "STOP"
			}],
			"responseId": "resp_dup_ids"
		}`)

		// Non-stream
		nonStream := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, nil)
		nsOutputs := ojson.GetBytesNoCopy(nonStream, "output").Array()
		if len(nsOutputs) != 2 {
			t.Fatalf("non-stream output count = %d, want 2; raw=%s", len(nsOutputs), nonStream)
		}
		nsID0, nsID1 := nsOutputs[0].Get("call_id").String(), nsOutputs[1].Get("call_id").String()
		if nsID0 != "call_dup" || !strings.HasPrefix(nsID1, "call_") || nsID1 == nsID0 {
			t.Fatalf("non-stream duplicate call_ids = (%q, %q), want (call_dup, distinct call_*)", nsID0, nsID1)
		}
		if nsOutputs[0].Get("id").String() == nsOutputs[1].Get("id").String() {
			t.Fatalf("non-stream item IDs collided: %q", nsOutputs[0].Get("id").String())
		}

		// Turn 2 round-trip must preserve both distinct tool names and both tool outputs
		turn2Doc := ojson.NewDocString(`{"model":"gemini-3-pro","input":[{"type":"message","role":"user","content":"go"}]}`)
		_ = turn2Doc.SetRaw("input.-1", nsOutputs[0].Raw)
		_ = turn2Doc.SetRaw("input.-1", nsOutputs[1].Raw)
		out0Doc := ojson.NewDocString(`{"type":"function_call_output","call_id":"","output":"read_ok"}`)
		_ = out0Doc.Set("call_id", nsID0)
		out1Doc := ojson.NewDocString(`{"type":"function_call_output","call_id":"","output":"write_ok"}`)
		_ = out1Doc.Set("call_id", nsID1)
		_ = turn2Doc.SetRawBytes("input.-1", out0Doc.Bytes())
		_ = turn2Doc.SetRawBytes("input.-1", out1Doc.Bytes())

		geminiTurn2, errTurn2 := ConvertOpenAIResponsesRequestToGemini("gemini-3-pro", turn2Doc.Bytes(), false)
		if errTurn2 != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToGemini error: %v", errTurn2)
		}
		respParts := ojson.GetBytesNoCopy(geminiTurn2, "contents.2.parts").Array()
		if len(respParts) != 2 {
			t.Fatalf("turn2 functionResponse count = %d, want 2; raw=%s", len(respParts), geminiTurn2)
		}
		if respParts[0].Get("functionResponse.name").String() != "read" || respParts[0].Get("functionResponse.response.result").String() != "read_ok" {
			t.Fatalf("turn2 functionResponse[0] = %s, want read/read_ok", respParts[0].Raw)
		}
		if respParts[1].Get("functionResponse.name").String() != "write" || respParts[1].Get("functionResponse.response.result").String() != "write_ok" {
			t.Fatalf("turn2 functionResponse[1] = %s, want write/write_ok", respParts[1].Raw)
		}

		// Stream
		var param any
		streamEvents := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, rawResponse, &param)
		streamEvents = append(streamEvents, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-3-pro", requestJSON, nil, []byte("[DONE]"), &param)...)
		var sCallIDs, sItemIDs []string
		for _, chunk := range streamEvents {
			evName, data := parseSSEEvent(t, chunk)
			if evName == "response.output_item.done" && data.Get("item.type").String() == "function_call" {
				sCallIDs = append(sCallIDs, data.Get("item.call_id").String())
				sItemIDs = append(sItemIDs, data.Get("item.id").String())
			}
		}
		if len(sCallIDs) != 2 || sCallIDs[0] != "call_dup" || !strings.HasPrefix(sCallIDs[1], "call_") || sCallIDs[0] == sCallIDs[1] || sItemIDs[0] == sItemIDs[1] {
			t.Fatalf("stream duplicate call_ids=%v item_ids=%v, want distinct second IDs", sCallIDs, sItemIDs)
		}
	})
}

func BenchmarkConvertGeminiResponseToOpenAIResponses_TextDelta(b *testing.B) {
	request := []byte(`{"model":"gemini-2.5-flash","instructions":"` + strings.Repeat("x", 1024*1024) + `"}`)
	delta := []byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"token "}]} }],"modelVersion":"gemini-2.5-flash","responseId":"resp_bench"}`)
	done := []byte(`data: [DONE]`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var param any
		for j := 0; j < 64; j++ {
			ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", request, nil, delta, &param)
		}
		ConvertGeminiResponseToOpenAIResponses(context.Background(), "gemini-2.5-flash", request, nil, done, &param)
	}
}
