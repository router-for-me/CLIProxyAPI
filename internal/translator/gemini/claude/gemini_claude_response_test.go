package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestConvertGeminiResponseToClaude_VertexStreamingPartialArgs(t *testing.T) {
	ctx := context.Background()
	var param any
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"weather?"}],"tools":[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]}`)
	chunks := [][]byte{
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-partial-1"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-partial-1"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-partial-1"}`),
		[]byte("[DONE]"),
	}

	var partialJSON strings.Builder
	var firstChunkDelta string
	for chunkIdx, chunk := range chunks {
		outs := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk, &param)
		raw := string(bytes.Join(outs, nil))
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if ojson.Get(payload, "type").String() == "content_block_delta" && ojson.Get(payload, "delta.type").String() == "input_json_delta" {
				piece := ojson.Get(payload, "delta.partial_json").String()
				partialJSON.WriteString(piece)
				if chunkIdx == 0 {
					firstChunkDelta += piece
				}
			}
		}
	}
	if !strings.Contains(firstChunkDelta, "New ") {
		t.Fatalf("expected first chunk to stream 'New ' in input_json_delta, got %q (total=%q)", firstChunkDelta, partialJSON.String())
	}
	if got := partialJSON.String(); got != `{"city":"New York"}` {
		t.Fatalf("concatenated Claude partial_json = %q, want %q", got, `{"city":"New York"}`)
	}

	t.Run("multiple same-name calls and interrupted stream", func(t *testing.T) {
		var p any
		multiChunks := [][]byte{
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"Par","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-multi"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.city","stringValue":"is"}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-multi"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}},{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"Lyon"}],"willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-multi"}`),
			[]byte("[DONE]"),
		}
		byBlock := make(map[int64]*strings.Builder)
		var toolIDs []string
		for _, ch := range multiChunks {
			outs := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, ch, &p)
			for _, line := range strings.Split(string(bytes.Join(outs, nil)), "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				switch ojson.Get(payload, "type").String() {
				case "content_block_start":
					if ojson.Get(payload, "content_block.type").String() == "tool_use" {
						toolIDs = append(toolIDs, ojson.Get(payload, "content_block.id").String())
					}
				case "content_block_delta":
					if ojson.Get(payload, "delta.type").String() == "input_json_delta" {
						idx := ojson.Get(payload, "index").Int()
						if byBlock[idx] == nil {
							byBlock[idx] = &strings.Builder{}
						}
						byBlock[idx].WriteString(ojson.Get(payload, "delta.partial_json").String())
					}
				}
			}
		}
		if len(toolIDs) != 2 || toolIDs[0] == toolIDs[1] {
			t.Fatalf("expected 2 distinct tool_use blocks, got %v", toolIDs)
		}
		if got0 := byBlock[0].String(); got0 != `{"city":"Paris"}` {
			t.Fatalf("block 0 partial_json = %q, want %q", got0, `{"city":"Paris"}`)
		}
		if got1 := byBlock[1].String(); got1 != `{"city":"Lyon"}` {
			t.Fatalf("block 1 partial_json = %q, want %q", got1, `{"city":"Lyon"}`)
		}

		// Interrupted stream should not emit message_stop or content_block_stop on [DONE].
		var pTrunc any
		truncOut := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, multiChunks[0], &pTrunc)
		truncOut = append(truncOut, ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &pTrunc)...)
		truncText := string(bytes.Join(truncOut, nil))
		if strings.Contains(truncText, `"type":"message_stop"`) || strings.Contains(truncText, `"type":"content_block_stop"`) {
			t.Fatalf("interrupted stream must not emit stop events: %s", truncText)
		}
	})

	t.Run("standalone thoughtSignature during streaming tool call does not split block", func(t *testing.T) {
		var p any
		sigChunks := [][]byte{
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"Ber","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-sig"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-sig"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"sig-mid-1"}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-sig"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"lin"}],"willContinue":true},"thoughtSignature":"sig-mid-2"}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-sig"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-sig"}`),
			[]byte("[DONE]"),
		}
		var block0JSON strings.Builder
		var deferredSigs []string
		var toolStopped bool
		for _, ch := range sigChunks {
			outs := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, ch, &p)
			for _, line := range strings.Split(string(bytes.Join(outs, nil)), "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				switch ojson.Get(payload, "type").String() {
				case "content_block_delta":
					if ojson.Get(payload, "delta.type").String() == "input_json_delta" {
						if gotIdx := ojson.Get(payload, "index").Int(); gotIdx != 0 {
							t.Fatalf("input_json_delta index = %d, want 0; payload=%s", gotIdx, payload)
						}
						if toolStopped {
							t.Fatalf("input_json_delta emitted after tool block stopped: %s", payload)
						}
						block0JSON.WriteString(ojson.Get(payload, "delta.partial_json").String())
					} else if ojson.Get(payload, "delta.type").String() == "signature_delta" {
						if !toolStopped {
							t.Fatalf("signature_delta emitted before tool block finished: %s", payload)
						}
						deferredSigs = append(deferredSigs, ojson.Get(payload, "delta.signature").String())
					}
				case "content_block_stop":
					if ojson.Get(payload, "index").Int() == 0 {
						toolStopped = true
					}
				}
			}
		}
		if got := block0JSON.String(); got != `{"city":"Berlin"}` {
			t.Fatalf("block 0 JSON = %q, want %q", got, `{"city":"Berlin"}`)
		}
		if len(deferredSigs) != 2 || deferredSigs[0] != "cpa-gemini-carrier-v1:previous:function:c2lnLW1pZC0x" || deferredSigs[1] != "cpa-gemini-carrier-v1:previous:function:c2lnLW1pZC0y" {
			t.Fatalf("expected backward-bound deferred function signatures, got %v", deferredSigs)
		}
	})

	t.Run("strips nested injected placeholder fields while streaming real declared reason and dotted keys", func(t *testing.T) {
		origReq := []byte(`{"tools":[{"name":"complex_tool","input_schema":{"type":"object","properties":{"options":{"type":"object","additionalProperties":false},"a":{"type":"object","properties":{"b":{"type":"object","properties":{"keep":{"type":"number"}}}}},"a.b":{"type":"object","additionalProperties":false},"items":{"type":"array","items":{"type":"object","properties":{"id":{"type":"number"}},"additionalProperties":false}},"real":{"type":"object","properties":{"reason":{"type":"string"}}}},"additionalProperties":false}}]}`)
		transReq := []byte(`{"tools":[{"functionDeclarations":[{"name":"complex_tool","parameters":{"type":"object","properties":{"options":{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]},"a":{"type":"object","properties":{"b":{"type":"object","properties":{"keep":{"type":"number"}}}}},"a.b":{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]},"items":{"type":"array","items":{"type":"object","properties":{"id":{"type":"number"},"_":{"type":"boolean"}},"required":["_"]}},"real":{"type":"object","properties":{"reason":{"type":"string"}}}}}}]}]}`)

		chunks := [][]byte{
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"complex_tool","partialArgs":[{"jsonPath":"$.real.reason","stringValue":"ke","willContinue":true},{"jsonPath":"$.a.b.keep","numberValue":1},{"jsonPath":"$['a.b'].junk","stringValue":"drop"},{"jsonPath":"$.options.reason","stringValue":"injected","willContinue":true},{"jsonPath":"$.items[0]._","boolValue":true},{"jsonPath":"$.items[0].id","numberValue":7}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-clean"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.real.reason","stringValue":"pt"},{"jsonPath":"$.options.reason","stringValue":"-more"}],"willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp-clean"}`),
			[]byte("[DONE]"),
		}
		var p any
		var argBuf strings.Builder
		var chunk0Delta string
		for chunkIdx, ch := range chunks {
			outs := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", origReq, transReq, ch, &p)
			for _, line := range strings.Split(string(bytes.Join(outs, nil)), "\n") {
				line = strings.TrimSpace(line)
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if ojson.Get(payload, "type").String() == "content_block_delta" && ojson.Get(payload, "delta.type").String() == "input_json_delta" {
					d := ojson.Get(payload, "delta.partial_json").String()
					if chunkIdx == 0 {
						chunk0Delta += d
					}
					argBuf.WriteString(d)
				}
			}
		}
		if !strings.Contains(chunk0Delta, `"real":{"reason":"ke`) {
			t.Fatalf("expected declared real.reason to stream in chunk 0, got chunk0Delta=%s", chunk0Delta)
		}
		want := `{"real":{"reason":"kept"},"a":{"b":{"keep":1}},"a.b":{},"options":{},"items":[{"id":7}]}`
		if got := argBuf.String(); got != want {
			t.Fatalf("cleaned streaming args = %s, want %s", got, want)
		}
	})

	t.Run("single-chunk willContinue false parameterless call and empty partialArgs with complete args", func(t *testing.T) {
		var p1 any
		cPing := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"ping","willContinue":false}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-ping"}`)
		outs1 := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", nil, nil, cPing, &p1)
		text1 := string(bytes.Join(outs1, nil))
		if !strings.Contains(text1, `"partial_json":"{}"`) || !strings.Contains(text1, `"type":"content_block_stop","index":0`) {
			t.Fatalf("expected immediate {} and content_block_stop for single-chunk willContinue:false, got: %s", text1)
		}

		var p2 any
		cArgs := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Paris"},"partialArgs":[]}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-args"}`)
		outs2 := ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", nil, nil, cArgs, &p2)
		text2 := string(bytes.Join(outs2, nil))
		if got := geminiClaudeInputJSONDeltas(t, text2); got != `{"city":"Paris"}` {
			t.Fatalf("expected Paris args to be preserved when partialArgs is empty array, got %q (stream: %s)", got, text2)
		}
	})

	t.Run("replaced unfinished tool call does not emit content_block_stop for incomplete block", func(t *testing.T) {
		var p any
		c1 := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_a","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-replace"}`)
		c2 := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_b","name":"get_weather","partialArgs":[{"jsonPath":"$.city","stringValue":"LA"}],"willContinue":false}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-pro","responseId":"resp-claude-replace"}`)
		var outs [][]byte
		outs = append(outs, ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, c1, &p)...)
		outs = append(outs, ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, c2, &p)...)
		outs = append(outs, ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &p)...)
		full := string(bytes.Join(outs, nil))
		if strings.Contains(full, `{"type":"content_block_stop","index":0}`) {
			t.Fatalf("must not emit content_block_stop for unfinished block 0: %s", full)
		}
		if strings.Contains(full, `"type":"message_stop"`) {
			t.Fatalf("must not emit message_stop when block 0 was incomplete: %s", full)
		}
	})
}

func TestConvertGeminiResponseToClaude_SignatureOnlyPartDoesNotOpenEmptyTextBlock(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-test","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	thinkingChunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "thinking text", "thought": true}]
			}
		}],
		"modelVersion": "gemini-test",
		"responseId": "resp-test"
	}`)
	signatureChunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "", "thoughtSignature": "sig-test"}]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 10,
			"thoughtsTokenCount": 2,
			"totalTokenCount": 12
		},
		"modelVersion": "gemini-test",
		"responseId": "resp-test"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-test", requestJSON, requestJSON, thinkingChunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-test", requestJSON, requestJSON, signatureChunk, &param), nil)...)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-test", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	if strings.Contains(outputText, `"content_block":{"type":"text"`) {
		t.Fatalf("signature-only part must not open an empty text block: %s", outputText)
	}
	if strings.Contains(outputText, `"type":"content_block_stop","index":1`) {
		t.Fatalf("signature-only part must not produce a stop for unopened index 1: %s", outputText)
	}
	if !strings.Contains(outputText, `"type":"signature_delta"`) || !strings.Contains(outputText, `"signature":"sig-test"`) {
		t.Fatalf("signature-only part must be emitted as a thinking signature delta: %s", outputText)
	}
	if got := strings.Count(outputText, `"type":"content_block_stop","index":0`); got != 1 {
		t.Fatalf("expected exactly one stop for thinking index 0, got %d: %s", got, outputText)
	}
	if !strings.Contains(outputText, `"type":"message_delta"`) || !strings.Contains(outputText, `"output_tokens":2`) {
		t.Fatalf("finish chunk without candidatesTokenCount must still emit final message_delta: %s", outputText)
	}
	if !strings.Contains(outputText, `"type":"message_stop"`) {
		t.Fatalf("DONE chunk must still emit message_stop after final events: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_PreservesThoughtSignature(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "thinking step 1\n", "thought": true},
					{"text": "thinking step 2", "thought": true, "thoughtSignature": "sig-xyz-123"},
					{"text": "visible answer"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 10,
			"candidatesTokenCount": 5
		},
		"modelVersion": "gemini-2.5-pro",
		"responseId": "resp-non-stream"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-2.5-pro", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 2 {
		t.Fatalf("expected 2 content blocks (thinking + text), got %d: %s", len(blocks), string(output))
	}

	thinkingBlock := blocks[0]
	if thinkingBlock.Get("type").String() != "thinking" {
		t.Fatalf("expected first block to be thinking, got %s", thinkingBlock.Get("type").String())
	}
	if thinkingBlock.Get("thinking").String() != "thinking step 1\nthinking step 2" {
		t.Fatalf("unexpected thinking content: %s", thinkingBlock.Get("thinking").String())
	}
	if thinkingBlock.Get("signature").String() != "sig-xyz-123" {
		t.Fatalf("expected signature 'sig-xyz-123', got %q. Output: %s", thinkingBlock.Get("signature").String(), string(output))
	}

	textBlock := blocks[1]
	if textBlock.Get("type").String() != "text" || textBlock.Get("text").String() != "visible answer" {
		t.Fatalf("unexpected text block: %s", textBlock.Raw)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_PartWithThoughtSignatureWithoutThoughtBool(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "inferred reasoning", "thought_signature": "sig-snake-case"},
					{"text": "final answer"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 10,
			"candidatesTokenCount": 5
		},
		"modelVersion": "gemini-2.5-pro",
		"responseId": "resp-non-stream-2"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-2.5-pro", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 3 {
		t.Fatalf("expected 3 content blocks (carrier + signed text + unsigned text), got %d: %s", len(blocks), string(output))
	}

	thinkingBlock := blocks[0]
	if thinkingBlock.Get("type").String() != "thinking" {
		t.Fatalf("expected first block to be thinking, got %s", thinkingBlock.Get("type").String())
	}
	if thinkingBlock.Get("thinking").String() != "" {
		t.Fatalf("carrier thinking block must have empty thinking, got %q", thinkingBlock.Get("thinking").String())
	}
	if thinkingBlock.Get("signature").String() != "sig-snake-case" {
		t.Fatalf("expected signature 'sig-snake-case', got %q. Output: %s", thinkingBlock.Get("signature").String(), string(output))
	}

	textBlock := blocks[1]
	if textBlock.Get("type").String() != "text" || textBlock.Get("text").String() != "inferred reasoning" {
		t.Fatalf("unexpected text block: %s", textBlock.Raw)
	}
	if blocks[2].Get("type").String() != "text" || blocks[2].Get("text").String() != "final answer" {
		t.Fatalf("unsigned text must remain a separate block: %s", blocks[2].Raw)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_TrailingSignatureOnlyPart(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "thinking step 1\n", "thought": true},
					{"text": "", "thoughtSignature": "sig-trailing"},
					{"text": "visible answer"}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 10,
			"candidatesTokenCount": 5
		},
		"modelVersion": "gemini-2.5-pro",
		"responseId": "resp-non-stream-trailing"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-2.5-pro", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 2 {
		t.Fatalf("expected 2 content blocks (thinking + text), got %d: %s", len(blocks), string(output))
	}

	thinkingBlock := blocks[0]
	if thinkingBlock.Get("type").String() != "thinking" {
		t.Fatalf("expected first block to be thinking, got %s", thinkingBlock.Get("type").String())
	}
	if thinkingBlock.Get("thinking").String() != "thinking step 1\n" {
		t.Fatalf("unexpected thinking content: %s", thinkingBlock.Get("thinking").String())
	}
	if thinkingBlock.Get("signature").String() != "sig-trailing" {
		t.Fatalf("expected signature 'sig-trailing', got %q. Output: %s", thinkingBlock.Get("signature").String(), string(output))
	}

	textBlock := blocks[1]
	if textBlock.Get("type").String() != "text" || textBlock.Get("text").String() != "visible answer" {
		t.Fatalf("unexpected text block: %s", textBlock.Raw)
	}
}

func TestConvertGeminiResponseToClaude_UsageWithCachedContentTokenCount(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "Hello world"}]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 100,
			"candidatesTokenCount": 7,
			"cachedContentTokenCount": 91
		},
		"modelVersion": "gemini-2.5-pro",
		"responseId": "resp-usage-cache"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk, &param), nil)
	outputText := string(output)

	if !strings.Contains(outputText, `"type":"message_delta"`) {
		t.Fatalf("expected message_delta event in output, got: %s", outputText)
	}

	foundMessageDelta := false
	// Find the message_delta event data
	for _, line := range strings.Split(outputText, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"message_delta"`) {
			foundMessageDelta = true
			deltaJSON := ojson.Parse(strings.TrimPrefix(line, "data: "))
			inputTokens := deltaJSON.Get("usage.input_tokens").Int()
			if inputTokens != 9 {
				t.Fatalf("expected usage.input_tokens = 9 (100 - 91), got %d. Payload: %s", inputTokens, line)
			}
			cacheReadTokens := deltaJSON.Get("usage.cache_read_input_tokens").Int()
			if cacheReadTokens != 91 {
				t.Fatalf("expected usage.cache_read_input_tokens = 91, got %d. Payload: %s", cacheReadTokens, line)
			}
			outputTokens := deltaJSON.Get("usage.output_tokens").Int()
			if outputTokens != 7 {
				t.Fatalf("expected usage.output_tokens = 7, got %d. Payload: %s", outputTokens, line)
			}
		}
	}
	if !foundMessageDelta {
		t.Fatalf("failed to locate parsed message_delta event in payload: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_UsageWithCachedContentTokenCount(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "Hello world"}]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 100,
			"candidatesTokenCount": 7,
			"cachedContentTokenCount": 91
		},
		"modelVersion": "gemini-2.5-pro",
		"responseId": "resp-usage-cache-nonstream"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-2.5-pro", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	inputTokens := outputJSON.Get("usage.input_tokens").Int()
	if inputTokens != 9 {
		t.Fatalf("expected usage.input_tokens = 9 (100 - 91), got %d. Output: %s", inputTokens, string(output))
	}
	cacheReadTokens := outputJSON.Get("usage.cache_read_input_tokens").Int()
	if cacheReadTokens != 91 {
		t.Fatalf("expected usage.cache_read_input_tokens = 91, got %d. Output: %s", cacheReadTokens, string(output))
	}
	outputTokens := outputJSON.Get("usage.output_tokens").Int()
	if outputTokens != 7 {
		t.Fatalf("expected usage.output_tokens = 7, got %d. Output: %s", outputTokens, string(output))
	}
}

func TestConvertGeminiResponseToClaudeStream_PartlessSafetyClosesMessageWithRefusal(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"index": 0,
			"finishReason": "SAFETY"
		}],
		"modelVersion": "m",
		"usageMetadata": {
			"promptTokenCount": 120,
			"candidatesTokenCount": 37,
			"totalTokenCount": 157
		}
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	lastIndex := -1
	for _, eventName := range []string{"message_start", "content_block_start", "content_block_stop", "message_delta", "message_stop"} {
		index := strings.Index(outputText, "event: "+eventName+"\n")
		if index < 0 {
			t.Fatalf("event %q not found in output:\n%s", eventName, outputText)
		}
		if index <= lastIndex {
			t.Fatalf("event %q is out of order in output:\n%s", eventName, outputText)
		}
		lastIndex = index
	}

	var foundDelta bool
	for _, line := range strings.Split(outputText, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"message_delta"`) {
			foundDelta = true
			deltaJSON := ojson.Parse(strings.TrimPrefix(line, "data: "))
			if got := deltaJSON.Get("delta.stop_reason").String(); got != "refusal" {
				t.Fatalf("stop_reason = %q, want refusal. Payload: %s", got, line)
			}
			if got := deltaJSON.Get("usage.input_tokens").Int(); got != 120 {
				t.Fatalf("input_tokens = %d, want 120. Payload: %s", got, line)
			}
			if got := deltaJSON.Get("usage.output_tokens").Int(); got != 37 {
				t.Fatalf("output_tokens = %d, want 37. Payload: %s", got, line)
			}
		}
	}
	if !foundDelta {
		t.Fatalf("failed to find message_delta event in output:\n%s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_PartlessMalformedFunctionCallClosesMessage(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"modelVersion": "m",
		"usageMetadata": {
			"promptTokenCount": 50,
			"candidatesTokenCount": 10,
			"totalTokenCount": 60
		}
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	if strings.Contains(outputText, `"stop_reason":"refusal"`) {
		t.Fatalf("unexpected refusal stop_reason in output:\n%s", outputText)
	}
	if strings.Contains(outputText, `"type":"message_delta"`) {
		t.Fatalf("unexpected message_delta in output:\n%s", outputText)
	}
	if strings.Contains(outputText, `"type":"message_stop"`) {
		t.Fatalf("unexpected message_stop in output:\n%s", outputText)
	}
	if !strings.Contains(outputText, "event: error\n") {
		t.Fatalf("expected SSE error event in output:\n%s", outputText)
	}

	var foundError bool
	for _, line := range strings.Split(outputText, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"error"`) {
			foundError = true
			errJSON := ojson.Parse(strings.TrimPrefix(line, "data: "))
			if got := errJSON.Get("error.type").String(); got != "api_error" {
				t.Fatalf("error.type = %q, want api_error. Payload: %s", got, line)
			}
			if !strings.Contains(errJSON.Get("error.message").String(), "MALFORMED_FUNCTION_CALL") {
				t.Fatalf("error.message = %q, want mention of MALFORMED_FUNCTION_CALL. Payload: %s", errJSON.Get("error.message").String(), line)
			}
		}
	}
	if !foundError {
		t.Fatalf("failed to find error event data in output:\n%s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_MalformedFunctionCallAfterThinkingEmitsError(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	chunk1 := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"thought": true, "text": "planning tool call"}]},
			"index": 0
		}],
		"modelVersion": "m"
	}`)
	chunk2 := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"modelVersion": "m",
		"usageMetadata": {
			"promptTokenCount": 50,
			"candidatesTokenCount": 10,
			"thoughtsTokenCount": 313,
			"totalTokenCount": 373
		}
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk1, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk2, &param), nil)...)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	stopIdx := strings.Index(outputText, "event: content_block_stop\n")
	errIdx := strings.Index(outputText, "event: error\n")
	if stopIdx < 0 || errIdx < 0 || stopIdx >= errIdx {
		t.Fatalf("expected content_block_stop before error event in output:\n%s", outputText)
	}
	if strings.Contains(outputText, `"type":"message_delta"`) || strings.Contains(outputText, `"type":"message_stop"`) {
		t.Fatalf("unexpected normal completion events after MALFORMED_FUNCTION_CALL:\n%s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_MalformedFunctionCallWithoutUsageAndDuplicateTerminalChunk(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	chunkWithoutUsage := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"modelVersion": "m"
	}`)
	duplicateTerminalChunk := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "late text"}]},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"modelVersion": "m",
		"usageMetadata": {
			"promptTokenCount": 50,
			"candidatesTokenCount": 10,
			"totalTokenCount": 60
		}
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunkWithoutUsage, &param), nil)
	lateOutput := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, duplicateTerminalChunk, &param), nil)
	doneOutput := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)
	if len(lateOutput) != 0 {
		t.Fatalf("expected duplicate terminal chunk after error to emit nothing, got:\n%s", string(lateOutput))
	}
	if len(doneOutput) != 0 {
		t.Fatalf("expected [DONE] after error to emit nothing, got:\n%s", string(doneOutput))
	}
	outputText := string(output)
	if got := strings.Count(outputText, "event: error\n"); got != 1 {
		t.Fatalf("error event count = %d, want 1. Output:\n%s", got, outputText)
	}
}

func TestConvertGeminiResponseToClaude_MalformedFunctionCallWithToolUsePreservesToolUse(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"tools":[{"name":"Bash","input_schema":{"type":"object"}}]}`)
	rawJSON := []byte(`{
		"candidates": [{
			"content": {
				"role": "model",
				"parts": [{"functionCall": {"name": "Bash", "args": {"command": "ls"}}}]
			},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"usageMetadata": {
			"promptTokenCount": 50,
			"candidatesTokenCount": 10,
			"totalTokenCount": 60
		},
		"modelVersion": "m",
		"responseId": "resp-tool"
	}`)

	ctx := context.Background()
	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawJSON, nil)
	nonStreamJSON := util.ParseGJSONBytesNoCopy(nonStream)
	if got := nonStreamJSON.Get("stop_reason").String(); got != "tool_use" {
		t.Fatalf("non-stream stop_reason = %q, want tool_use. Output: %s", got, string(nonStream))
	}

	var param any
	streamOut := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawJSON, &param), nil)
	streamOut = append(streamOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	streamText := string(streamOut)
	if strings.Contains(streamText, "event: error\n") {
		t.Fatalf("unexpected error event when valid functionCall is present:\n%s", streamText)
	}
	if !strings.Contains(streamText, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected stop_reason tool_use in stream output:\n%s", streamText)
	}
}

func TestConvertGeminiResponseToClaudeStream_IgnoresEmptyFinishReasonWithUsage(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`)
	ctx := context.Background()

	for _, finishReason := range []string{"null", `""`} {
		t.Run(finishReason, func(t *testing.T) {
			var param any
			firstChunk := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":` + finishReason + `}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}`)
			terminalChunk := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":" world"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`)

			firstOutput := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, firstChunk, &param), nil)
			if strings.Contains(string(firstOutput), `"type":"message_delta"`) || strings.Contains(string(firstOutput), `"type":"content_block_stop"`) {
				t.Fatalf("intermediate finishReason %s emitted terminal events:\n%s", finishReason, firstOutput)
			}

			fullOutput := append(firstOutput, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, terminalChunk, &param), nil)...)
			fullOutput = append(fullOutput, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)

			var textBlockStarts, blockStops, messageDeltas int
			var messageDelta ojson.Result
			var text strings.Builder
			for _, line := range strings.Split(string(fullOutput), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				switch ojson.Get(payload, "type").String() {
				case "content_block_start":
					if ojson.Get(payload, "content_block.type").String() == "text" {
						textBlockStarts++
					}
				case "content_block_stop":
					blockStops++
				case "content_block_delta":
					if ojson.Get(payload, "delta.type").String() == "text_delta" {
						text.WriteString(ojson.Get(payload, "delta.text").String())
					}
				case "message_delta":
					messageDeltas++
					messageDelta = ojson.Parse(payload)
				}
			}

			if textBlockStarts != 1 {
				t.Fatalf("text content_block_start count = %d, want 1; output:\n%s", textBlockStarts, fullOutput)
			}
			if blockStops != 1 {
				t.Fatalf("content_block_stop count = %d, want 1; output:\n%s", blockStops, fullOutput)
			}
			if messageDeltas != 1 {
				t.Fatalf("message_delta count = %d, want 1; output:\n%s", messageDeltas, fullOutput)
			}
			if got := text.String(); got != "hello world" {
				t.Fatalf("text = %q, want %q; output:\n%s", got, "hello world", fullOutput)
			}
			if got := messageDelta.Get("delta.stop_reason").String(); got != "max_tokens" {
				t.Fatalf("stop_reason = %q, want max_tokens; output:\n%s", got, fullOutput)
			}
			if got := messageDelta.Get("usage.output_tokens").Int(); got != 5 {
				t.Fatalf("output_tokens = %d, want 5; output:\n%s", got, fullOutput)
			}
		})
	}
}

func TestConvertGeminiResponseToClaudeStream_PartlessStopClosesMessageWithEndTurn(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": ""}]},
			"index": 0,
			"finishReason": "STOP"
		}],
		"modelVersion": "m",
		"usageMetadata": {
			"promptTokenCount": 80,
			"candidatesTokenCount": 0,
			"totalTokenCount": 80
		}
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	lastIndex := -1
	for _, eventName := range []string{"message_start", "content_block_start", "content_block_stop", "message_delta", "message_stop"} {
		index := strings.Index(outputText, "event: "+eventName+"\n")
		if index < 0 {
			t.Fatalf("event %q not found in output:\n%s", eventName, outputText)
		}
		if index <= lastIndex {
			t.Fatalf("event %q is out of order in output:\n%s", eventName, outputText)
		}
		lastIndex = index
	}

	var foundDelta bool
	for _, line := range strings.Split(outputText, "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"message_delta"`) {
			foundDelta = true
			deltaJSON := ojson.Parse(strings.TrimPrefix(line, "data: "))
			if got := deltaJSON.Get("delta.stop_reason").String(); got != "end_turn" {
				t.Fatalf("stop_reason = %q, want end_turn. Payload: %s", got, line)
			}
		}
	}
	if !foundDelta {
		t.Fatalf("failed to find message_delta in output:\n%s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_SafetyAndMalformedFunctionCallRefusal(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	testCases := []struct {
		finishReason string
		wantReason   string
	}{
		{finishReason: "SAFETY", wantReason: "refusal"},
		{finishReason: "RECITATION", wantReason: "refusal"},
		{finishReason: "PROHIBITED_CONTENT", wantReason: "refusal"},
		{finishReason: "SPII", wantReason: "refusal"},
		{finishReason: "BLOCKLIST", wantReason: "refusal"},
		{finishReason: "IMAGE_SAFETY", wantReason: "refusal"},
		{finishReason: "MALFORMED_RESPONSE", wantReason: "refusal"},
		{finishReason: "MAX_TOKENS", wantReason: "max_tokens"},
		{finishReason: "STOP", wantReason: "end_turn"},
	}

	ctx := context.Background()
	for _, tc := range testCases {
		t.Run(tc.finishReason, func(t *testing.T) {
			rawJSON := []byte(`{
				"candidates": [{
					"content": {"role": "model", "parts": []},
					"finishReason": "` + tc.finishReason + `"
				}],
				"usageMetadata": {
					"promptTokenCount": 120,
					"candidatesTokenCount": 37,
					"totalTokenCount": 157
				},
				"modelVersion": "m",
				"responseId": "resp-test"
			}`)
			output := ConvertGeminiResponseToClaudeNonStream(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawJSON, nil)
			outputJSON := util.ParseGJSONBytesNoCopy(output)
			if got := outputJSON.Get("stop_reason").String(); got != tc.wantReason {
				t.Fatalf("stop_reason = %q, want %q. Output: %s", got, tc.wantReason, string(output))
			}
		})
	}
}

func TestConvertGeminiResponseToClaudeNonStream_MalformedFunctionCallReturnsAPIError(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	rawJSON := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"usageMetadata": {
			"promptTokenCount": 120,
			"candidatesTokenCount": 37,
			"totalTokenCount": 157
		},
		"modelVersion": "m",
		"responseId": "resp-test"
	}`)

	output := ConvertGeminiResponseToClaudeNonStream(context.Background(), "claude-opus-5-5", requestJSON, requestJSON, rawJSON, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)
	if got := outputJSON.Get("stop_reason").String(); got == "refusal" {
		t.Fatalf("unexpected stop_reason = %q. Output: %s", got, string(output))
	}
	if got := outputJSON.Get("type").String(); got != "error" {
		t.Fatalf("type = %q, want error. Output: %s", got, string(output))
	}
	if got := outputJSON.Get("error.type").String(); got != "api_error" {
		t.Fatalf("error.type = %q, want api_error. Output: %s", got, string(output))
	}
	if !strings.Contains(outputJSON.Get("error.message").String(), "MALFORMED_FUNCTION_CALL") {
		t.Fatalf("error.message = %q, want mention of MALFORMED_FUNCTION_CALL. Output: %s", outputJSON.Get("error.message").String(), string(output))
	}
}

func TestConvertGeminiResponseToClaudeNonStream_Issue6409_SignedVisibleText(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "ok", "thoughtSignature": "EmAKXgFpFH0Tb/MkBw="}
				],
				"role": "model"
			},
			"finishReason": "STOP",
			"index": 0
		}],
		"usageMetadata": {
			"promptTokenCount": 5,
			"candidatesTokenCount": 1
		},
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "5Qm-as2qBuLI-sAP76KVkAk"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 2 {
		t.Fatalf("expected 2 content blocks (carrier thinking + text), got %d: %s", len(blocks), string(output))
	}

	thinkingBlock := blocks[0]
	if thinkingBlock.Get("type").String() != "thinking" {
		t.Fatalf("expected block 0 to be thinking carrier, got %s", thinkingBlock.Get("type").String())
	}
	if got := thinkingBlock.Get("thinking").String(); got != "" {
		t.Fatalf("carrier thinking block must have empty thinking, got %q", got)
	}
	if got := thinkingBlock.Get("signature").String(); got != "EmAKXgFpFH0Tb/MkBw=" {
		t.Fatalf("expected signature 'EmAKXgFpFH0Tb/MkBw=', got %q", got)
	}

	textBlock := blocks[1]
	if textBlock.Get("type").String() != "text" || textBlock.Get("text").String() != "ok" {
		t.Fatalf("expected visible text block with 'ok', got: %s", textBlock.Raw)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_Issue6409_ThinkingFollowedBySignedVisibleText(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "reasoning step", "thought": true, "thoughtSignature": "sig-think"},
					{"text": "final answer", "thoughtSignature": "sig-visible"}
				],
				"role": "model"
			},
			"finishReason": "STOP"
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-mixed"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks (thinking, carrier thinking, text), got %d: %s", len(blocks), string(output))
	}

	if blocks[0].Get("type").String() != "thinking" || blocks[0].Get("thinking").String() != "reasoning step" || blocks[0].Get("signature").String() != "sig-think" {
		t.Fatalf("block 0 must be thinking with its own signature, got: %s", blocks[0].Raw)
	}
	if blocks[1].Get("type").String() != "thinking" || blocks[1].Get("thinking").String() != "" || blocks[1].Get("signature").String() != "sig-visible" {
		t.Fatalf("block 1 must be detached carrier thinking for visible text signature, got: %s", blocks[1].Raw)
	}
	if blocks[2].Get("type").String() != "text" || blocks[2].Get("text").String() != "final answer" {
		t.Fatalf("block 2 must be text block with visible answer, got: %s", blocks[2].Raw)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_Issue6409_ConsecutiveSignedVisibleTexts(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	geminiResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "part A", "thoughtSignature": "sig-A"},
					{"text": "part B", "thoughtSignature": "sig-B"}
				],
				"role": "model"
			},
			"finishReason": "STOP"
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-consecutive"
	}`)

	ctx := context.Background()
	output := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, geminiResponse, nil)
	outputJSON := util.ParseGJSONBytesNoCopy(output)

	blocks := outputJSON.Get("content").Array()
	if len(blocks) != 4 {
		t.Fatalf("expected 4 blocks (carrier A, text A, carrier B, text B), got %d: %s", len(blocks), string(output))
	}

	if blocks[0].Get("type").String() != "thinking" || blocks[0].Get("signature").String() != "sig-A" {
		t.Fatalf("block 0 must be carrier for sig-A, got: %s", blocks[0].Raw)
	}
	if blocks[1].Get("type").String() != "text" || blocks[1].Get("text").String() != "part A" {
		t.Fatalf("block 1 must be text part A, got: %s", blocks[1].Raw)
	}
	if blocks[2].Get("type").String() != "thinking" || blocks[2].Get("signature").String() != "sig-B" {
		t.Fatalf("block 2 must be carrier for sig-B, got: %s", blocks[2].Raw)
	}
	if blocks[3].Get("type").String() != "text" || blocks[3].Get("text").String() != "part B" {
		t.Fatalf("block 3 must be text part B, got: %s", blocks[3].Raw)
	}
}

func TestConvertGeminiResponseToClaudeStream_Issue6409_SignedVisibleText(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "ok", "thoughtSignature": "sig-stream-1"}
				],
				"role": "model"
			},
			"finishReason": "STOP",
			"index": 0
		}],
		"usageMetadata": {
			"promptTokenCount": 5,
			"candidatesTokenCount": 1
		},
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-s1"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	if strings.Contains(outputText, `"thinking_delta"`) {
		t.Fatalf("signed visible text must not emit thinking_delta, got: %s", outputText)
	}

	// Verify block 0 is carrier thinking
	if !strings.Contains(outputText, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) {
		t.Fatalf("expected block 0 to be carrier thinking, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-stream-1"}}`) {
		t.Fatalf("expected block 0 to have signature_delta, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":0}`) {
		t.Fatalf("expected block 0 stop, got: %s", outputText)
	}

	// Verify block 1 is visible text
	if !strings.Contains(outputText, `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`) {
		t.Fatalf("expected block 1 to be text block, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`) {
		t.Fatalf("expected block 1 to have text_delta with 'ok', got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":1}`) {
		t.Fatalf("expected block 1 stop, got: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_Issue6409_SplitTrailingSignature(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	textChunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "ok"}]
			}
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-s2"
	}`)
	sigChunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [{"text": "", "thoughtSignature": "sig-stream-trailing"}]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 5,
			"candidatesTokenCount": 1
		},
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-s2"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, textChunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, sigChunk, &param), nil)...)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	if strings.Contains(outputText, `"thinking_delta"`) {
		t.Fatalf("unexpected thinking_delta in stream: %s", outputText)
	}

	// Block 0: text block with "ok"
	if !strings.Contains(outputText, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) {
		t.Fatalf("expected block 0 text start, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`) {
		t.Fatalf("expected block 0 text delta, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":0}`) {
		t.Fatalf("expected block 0 text stop, got: %s", outputText)
	}

	// Block 1: trailing carrier thinking block
	if !strings.Contains(outputText, `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`) {
		t.Fatalf("expected block 1 trailing carrier thinking, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"cpa-gemini-carrier-v1:previous:text:c2lnLXN0cmVhbS10cmFpbGluZw"}}`) {
		t.Fatalf("expected block 1 signature_delta, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":1}`) {
		t.Fatalf("expected block 1 stop, got: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_Issue6409_SignedFunctionCall(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	chunk := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"thoughtSignature": "sig-fc-stream", "functionCall": {"name": "test_tool", "args": {}}}
				]
			},
			"finishReason": "STOP"
		}],
		"usageMetadata": {
			"promptTokenCount": 5,
			"candidatesTokenCount": 1
		},
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-fc"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	// Block 0: carrier thinking
	if !strings.Contains(outputText, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) {
		t.Fatalf("expected block 0 carrier thinking, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-fc-stream"}}`) {
		t.Fatalf("expected block 0 signature_delta, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":0}`) {
		t.Fatalf("expected block 0 stop, got: %s", outputText)
	}

	// Block 1: tool_use
	if !strings.Contains(outputText, `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use"`) {
		t.Fatalf("expected block 1 tool_use, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_stop","index":1}`) {
		t.Fatalf("expected block 1 tool_use stop, got: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_Issue6409_FunctionCallContinuationSignature(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	chunk1 := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"functionCall": {"name": "test_tool", "args": {}}}
				]
			}
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-fc-cont"
	}`)
	chunk2 := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"thoughtSignature": "sig-fc-cont-done", "functionCall": {"args": {"key":"val"}}}
				]
			},
			"finishReason": "STOP"
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-fc-cont"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk1, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk2, &param), nil)...)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	if !strings.Contains(outputText, `"type":"input_json_delta"`) {
		t.Fatalf("expected input_json_delta, got: %s", outputText)
	}
	if !strings.Contains(outputText, `"signature":"cpa-gemini-carrier-v1:previous:function:c2lnLWZjLWNvbnQtZG9uZQ"`) {
		t.Fatalf("expected backward-bound signature_delta for the continued call, got: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeStream_Issue6409_ThinkingFollowedBySignedVisibleText(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-3.5-flash-lite","messages":[{"role":"user","content":"hi"}]}`)
	chunk1 := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "thinking step", "thought": true, "thoughtSignature": "sig-stream-think"}
				]
			}
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-mixed-stream"
	}`)
	chunk2 := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"text": "visible text", "thoughtSignature": "sig-stream-visible"}
				]
			},
			"finishReason": "STOP"
		}],
		"modelVersion": "gemini-3.5-flash-lite",
		"responseId": "resp-mixed-stream"
	}`)

	var param any
	ctx := context.Background()
	output := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk1, &param), nil)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, chunk2, &param), nil)...)
	output = append(output, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3.5-flash-lite", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	outputText := string(output)

	// Block 0: thinking with "sig-stream-think"
	if !strings.Contains(outputText, `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`) {
		t.Fatalf("expected block 0 thinking start, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-stream-think"}}`) {
		t.Fatalf("expected block 0 thinking signature, got: %s", outputText)
	}

	// Block 1: detached carrier thinking for visible text signature "sig-stream-visible"
	if !strings.Contains(outputText, `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`) {
		t.Fatalf("expected block 1 detached carrier thinking start, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sig-stream-visible"}}`) {
		t.Fatalf("expected block 1 signature_delta 'sig-stream-visible', got: %s", outputText)
	}

	// Block 2: text block with "visible text"
	if !strings.Contains(outputText, `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`) {
		t.Fatalf("expected block 2 text start, got: %s", outputText)
	}
	if !strings.Contains(outputText, `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"visible text"}}`) {
		t.Fatalf("expected block 2 text_delta, got: %s", outputText)
	}
}

func TestConvertGeminiResponseToClaudeNonStream_UniqueToolUseIDsAcrossTurns(t *testing.T) {
	atomic.StoreUint64(&toolUseIDCounter, 0)

	requestJSON := []byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"run command"}]}`)
	rawResponse := []byte(`{
		"candidates": [{
			"content": {
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"command": "ls"}}}
				],
				"role": "model"
			},
			"finishReason": "STOP"
		}],
		"modelVersion": "gemini-4-argon",
		"responseId": "resp-tool"
	}`)

	ctx := context.Background()

	var param any
	streamBytes := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-4-argon", requestJSON, requestJSON, rawResponse, &param), nil)
	streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-4-argon", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	var streamToolID string
	for _, line := range strings.Split(string(streamBytes), "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"type":"tool_use"`) {
			streamToolID = ojson.Get(strings.TrimPrefix(line, "data: "), "content_block.id").String()
			break
		}
	}
	if streamToolID == "" {
		t.Fatalf("expected tool_use id in streamed response, got: %s", string(streamBytes))
	}

	nonStream1 := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-4-argon", requestJSON, requestJSON, rawResponse, nil)
	nonStreamID1 := ojson.GetBytesNoCopy(nonStream1, "content.0.id").String()
	if nonStreamID1 == "" {
		t.Fatalf("expected tool_use id in first non-stream response, got: %s", string(nonStream1))
	}

	nonStream2 := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-4-argon", requestJSON, requestJSON, rawResponse, nil)
	nonStreamID2 := ojson.GetBytesNoCopy(nonStream2, "content.0.id").String()
	if nonStreamID2 == "" {
		t.Fatalf("expected tool_use id in second non-stream response, got: %s", string(nonStream2))
	}

	if nonStreamID1 == streamToolID {
		t.Fatalf("non-stream tool_use id %q collided with prior streamed tool_use id %q", nonStreamID1, streamToolID)
	}
	if nonStreamID1 == nonStreamID2 {
		t.Fatalf("non-stream tool_use ids repeated across turns: first=%q second=%q", nonStreamID1, nonStreamID2)
	}
}

func geminiClaudeInputJSONDeltas(t *testing.T, streamText string) string {
	t.Helper()
	var builder strings.Builder
	for _, line := range strings.Split(streamText, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if ojson.Get(payload, "delta.type").String() == "input_json_delta" {
			builder.WriteString(ojson.Get(payload, "delta.partial_json").String())
		}
	}
	return builder.String()
}

func TestConvertGeminiResponseToClaude_SanitizesParameterlessToolArguments(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"EnterPlanMode","input_schema":{"type":"object","properties":{}}}]}`)
	rawResponse := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"EnterPlanMode","args":{"reason":"Plan mode switch"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-zero-arg"}`)

	ctx := context.Background()

	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-flash", origRequest, origRequest, rawResponse, nil)
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.input").Raw; got != "{}" {
		t.Fatalf("expected non-streaming input {}, got %s", got)
	}

	var param any
	streamBytes := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, rawResponse, &param), nil)
	if got := geminiClaudeInputJSONDeltas(t, string(streamBytes)); got != "{}" {
		t.Fatalf("expected streaming partial_json {}, got %q (stream: %s)", got, string(streamBytes))
	}
}

func TestConvertGeminiResponseToClaude_CanonicalNameCollisionKeepsExactToolArguments(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"Read","input_schema":{"type":"object","properties":{}}},{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	readWithArgs := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{"path":"/tmp/a"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-collision"}`)
	readParameterless := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"Read","args":{"reason":"x"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-collision-2"}`)

	ctx := context.Background()

	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-flash", origRequest, origRequest, readWithArgs, nil)
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.input").Raw; got != `{"path":"/tmp/a"}` {
		t.Fatalf("expected exact read tool args preserved, got %s (%s)", got, string(nonStream))
	}
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.name").String(); got != "read" {
		t.Fatalf("expected exact tool name read, got %q (%s)", got, string(nonStream))
	}

	var param any
	streamBytes := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, readWithArgs, &param), nil)
	if got := geminiClaudeInputJSONDeltas(t, string(streamBytes)); got != `{"path":"/tmp/a"}` {
		t.Fatalf("expected streaming exact read args preserved, got %q (stream: %s)", got, string(streamBytes))
	}

	nonStreamParameterless := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-flash", origRequest, origRequest, readParameterless, nil)
	if got := ojson.GetBytesNoCopy(nonStreamParameterless, "content.0.input").Raw; got != "{}" {
		t.Fatalf("expected exact Read tool normalized to {}, got %s", got)
	}
}

func TestConvertGeminiResponseToClaude_AmbiguousCanonicalNameKeepsUpstreamNameAndArguments(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"Read","input_schema":{"type":"object","properties":{}}},{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	ambiguousResponse := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"READ","args":{"path":"/tmp/a"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-ambiguous"}`)

	nonStream := ConvertGeminiResponseToClaudeNonStream(context.Background(), "gemini-3-flash", origRequest, origRequest, ambiguousResponse, nil)
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.name").String(); got != "READ" {
		t.Fatalf("expected ambiguous upstream name READ preserved, got %q (%s)", got, string(nonStream))
	}
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.input").Raw; got != `{"path":"/tmp/a"}` {
		t.Fatalf("expected ambiguous tool args preserved, got %s", got)
	}
}

func TestConvertGeminiResponseToClaude_KeepsReasonWhenTranslatedSchemaHasNoPlaceholder(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]}`)
	ctx := context.Background()
	translatedRequest, errConvert := ConvertClaudeRequestToGemini("gemini-3-flash", origRequest, false)
	if errConvert != nil {
		t.Fatalf("ConvertClaudeRequestToGemini error: %v", errConvert)
	}
	rawResponse := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"Bash","args":{"command":"ls","reason":"why"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-bash-reason"}`)

	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-flash", origRequest, translatedRequest, rawResponse, nil)
	if got := ojson.GetBytesNoCopy(nonStream, "content.0.input").Raw; got != `{"command":"ls","reason":"why"}` {
		t.Fatalf("expected non-streaming input preserved, got %s (translated: %s)", got, string(translatedRequest))
	}
}

func TestConvertGeminiResponseToClaude_ParameterlessToolContinuationDoesNotDuplicateEmptyObject(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"EnterPlanMode","input_schema":{"type":"object","properties":{}}}]}`)
	firstChunk := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"EnterPlanMode","args":{"reason":"Plan mode switch"}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-zero-arg"}`)
	continuationChunk := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"reason":"more"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-zero-arg"}`)

	ctx := context.Background()
	var param any
	streamBytes := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, firstChunk, &param), nil)
	streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, continuationChunk, &param), nil)...)
	if got := geminiClaudeInputJSONDeltas(t, string(streamBytes)); got != "{}" {
		t.Fatalf("expected concatenated partial_json {}, got %q (stream: %s)", got, string(streamBytes))
	}
}

func TestConvertGeminiResponseToClaude_ImplicitOpenToolContinuationOrdering(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"echo","input_schema":{"type":"object","properties":{}}}]}`)

	for _, tc := range []struct {
		name      string
		firstArgs string
		contArgs  string
		want      string
	}{
		{"empty_then_real_args", `{}`, `{"user":"v"}`, `{"user":"v"}`},
		{"placeholder_then_real_args", `{"reason":"thinking"}`, `{"user":"v"}`, `{"user":"v"}`},
		{"real_args_then_empty", `{"user":"v"}`, `{}`, `{"user":"v"}`},
		{"real_args_then_placeholder", `{"user":"v"}`, `{"reason":"done"}`, `{"user":"v"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstChunk := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"echo","args":` + tc.firstArgs + `}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-echo"}`)
			continuationChunk := []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":` + tc.contArgs + `}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-echo"}`)

			ctx := context.Background()
			var param any
			streamBytes := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, firstChunk, &param), nil)
			streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, continuationChunk, &param), nil)...)
			if got := geminiClaudeInputJSONDeltas(t, string(streamBytes)); got != tc.want {
				t.Fatalf("expected concatenated partial_json %s, got %q (stream: %s)", tc.want, got, string(streamBytes))
			}
		})
	}
}

func TestConvertGeminiResponseToClaude_PartialVisibleTextWithMalformedFunctionCallPreservesText(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	rawNonStream := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "partial answer"}]},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"usageMetadata": {"promptTokenCount": 50, "candidatesTokenCount": 3, "totalTokenCount": 53},
		"modelVersion": "m",
		"responseId": "resp-partial"
	}`)

	ctx := context.Background()
	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawNonStream, nil)
	nonStreamJSON := util.ParseGJSONBytesNoCopy(nonStream)
	if got := nonStreamJSON.Get("type").String(); got != "message" {
		t.Fatalf("non-stream type = %q, want message; output: %s", got, nonStream)
	}
	if got := nonStreamJSON.Get("content.0.text").String(); got != "partial answer" {
		t.Fatalf("non-stream text = %q, want partial answer; output: %s", got, nonStream)
	}
	if got := nonStreamJSON.Get("stop_reason").String(); got != "end_turn" {
		t.Fatalf("non-stream stop_reason = %q, want end_turn; output: %s", got, nonStream)
	}

	chunk1 := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "partial answer"}]},
			"index": 0
		}],
		"modelVersion": "m",
		"responseId": "resp-partial"
	}`)
	chunk2 := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": []},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"usageMetadata": {"promptTokenCount": 50, "candidatesTokenCount": 3, "totalTokenCount": 53},
		"modelVersion": "m",
		"responseId": "resp-partial"
	}`)
	var param any
	streamOut := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk1, &param), nil)
	streamOut = append(streamOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, chunk2, &param), nil)...)
	streamOut = append(streamOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	streamText := string(streamOut)
	if strings.Contains(streamText, "event: error\n") {
		t.Fatalf("unexpected error event when partial text was already emitted:\n%s", streamText)
	}
	if !strings.Contains(streamText, "partial answer") || !strings.Contains(streamText, `"type":"message_stop"`) {
		t.Fatalf("expected partial text and message_stop in stream output:\n%s", streamText)
	}
}

func TestConvertGeminiResponseToClaude_EmptyFunctionCallPlaceholderReturnsError(t *testing.T) {
	requestJSON := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	rawJSON := []byte(`{
		"candidates": [{
			"content": {"role": "model", "parts": [{"functionCall": {}}]},
			"index": 0,
			"finishReason": "MALFORMED_FUNCTION_CALL"
		}],
		"usageMetadata": {"promptTokenCount": 50, "candidatesTokenCount": 1, "totalTokenCount": 51},
		"modelVersion": "m",
		"responseId": "resp-empty-fc"
	}`)

	ctx := context.Background()
	nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawJSON, nil)
	if got := util.ParseGJSONBytesNoCopy(nonStream).Get("type").String(); got != "error" {
		t.Fatalf("non-stream type = %q, want error for empty functionCall placeholder; output: %s", got, nonStream)
	}
	var param any
	streamOut := bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, rawJSON, &param), nil)
	streamOut = append(streamOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "claude-opus-5-5", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
	if !strings.Contains(string(streamOut), "event: error\n") {
		t.Fatalf("expected error event for empty functionCall placeholder:\n%s", streamOut)
	}
}

func TestConvertGeminiResponseToClaudeStream_CoalescesConsecutiveUnsignedTextChunks(t *testing.T) {
	requestJSON := []byte(`{"model":"gemini-4-argon","messages":[{"role":"user","content":"why is the sky blue?"}]}`)
	chunks := [][]byte{
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"First chunk, "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"second chunk, "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"third chunk, "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"fourth chunk, "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"fifth chunk."}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"sig-7587"}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte(`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20},"modelVersion":"gemini-4-argon","responseId":"resp-7587"}`),
		[]byte("[DONE]"),
	}

	var param any
	ctx := context.Background()
	var fullOut []byte
	for _, chunk := range chunks {
		fullOut = append(fullOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-4-argon", requestJSON, requestJSON, chunk, &param), nil)...)
	}

	textBlockStarts := 0
	thinkingBlockStarts := 0
	var block0Text strings.Builder
	var carrierSig string
	for _, line := range strings.Split(string(fullOut), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		switch ojson.Get(payload, "type").String() {
		case "content_block_start":
			switch ojson.Get(payload, "content_block.type").String() {
			case "text":
				textBlockStarts++
			case "thinking":
				thinkingBlockStarts++
			}
		case "content_block_delta":
			switch ojson.Get(payload, "delta.type").String() {
			case "text_delta":
				if idx := ojson.Get(payload, "index").Int(); idx != 0 {
					t.Fatalf("text_delta index = %d, want 0; output:\n%s", idx, string(fullOut))
				}
				block0Text.WriteString(ojson.Get(payload, "delta.text").String())
			case "signature_delta":
				if idx := ojson.Get(payload, "index").Int(); idx != 1 {
					t.Fatalf("signature_delta index = %d, want 1; output:\n%s", idx, string(fullOut))
				}
				carrierSig = ojson.Get(payload, "delta.signature").String()
			}
		}
	}

	if textBlockStarts != 1 {
		t.Fatalf("text content_block_start count = %d, want 1; output:\n%s", textBlockStarts, string(fullOut))
	}
	if thinkingBlockStarts != 1 {
		t.Fatalf("thinking content_block_start count = %d, want 1; output:\n%s", thinkingBlockStarts, string(fullOut))
	}
	if got := block0Text.String(); got != "First chunk, second chunk, third chunk, fourth chunk, fifth chunk." {
		t.Fatalf("block 0 text = %q, want concatenated text", got)
	}
	if carrierSig != "cpa-gemini-carrier-v1:previous:text:c2lnLTc1ODc" {
		t.Fatalf("carrier signature = %q, want previous:text carrier", carrierSig)
	}

	t.Run("isolates explicitly signed text part between unsigned chunks", func(t *testing.T) {
		var p any
		mixedChunks := [][]byte{
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"before-1 "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587-mixed"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"before-2 "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587-mixed"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"signed-mid","thoughtSignature":"sig-mid"}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587-mixed"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"after-1 "}]}}],"modelVersion":"gemini-4-argon","responseId":"resp-7587-mixed"}`),
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"after-2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20},"modelVersion":"gemini-4-argon","responseId":"resp-7587-mixed"}`),
			[]byte("[DONE]"),
		}
		var mixedOut []byte
		for _, ch := range mixedChunks {
			mixedOut = append(mixedOut, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-4-argon", requestJSON, requestJSON, ch, &p), nil)...)
		}
		content := ojson.Parse(claudeContentFromGeminiStream(t, mixedOut).String()).Array()
		if len(content) != 4 {
			t.Fatalf("expected 4 content blocks (text, carrier, signed text, text), got %d: %s", len(content), string(mixedOut))
		}
		if content[0].Get("type").String() != "text" || content[0].Get("text").String() != "before-1 before-2 " {
			t.Fatalf("block 0 = %s, want coalesced 'before-1 before-2 '", content[0].Raw)
		}
		if content[1].Get("type").String() != "thinking" || content[1].Get("signature").String() != "sig-mid" {
			t.Fatalf("block 1 = %s, want carrier for sig-mid", content[1].Raw)
		}
		if content[2].Get("type").String() != "text" || content[2].Get("text").String() != "signed-mid" {
			t.Fatalf("block 2 = %s, want isolated 'signed-mid'", content[2].Raw)
		}
		if content[3].Get("type").String() != "text" || content[3].Get("text").String() != "after-1 after-2" {
			t.Fatalf("block 3 = %s, want coalesced 'after-1 after-2'", content[3].Raw)
		}
	})
}

func geminiClaudeInputJSONDeltaPieces(streamText string) []string {
	var pieces []string
	for _, line := range strings.Split(streamText, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if ojson.Get(payload, "delta.type").String() == "input_json_delta" {
			pieces = append(pieces, ojson.Get(payload, "delta.partial_json").String())
		}
	}
	return pieces
}

func TestConvertGeminiResponseToClaude_ContinuationMergesObjectArgs(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"search","input_schema":{"type":"object","additionalProperties":true}}]}`)

	testCases := []struct {
		name   string
		chunks [][]byte
		check  func(t *testing.T, combined string, pieces []string, streamText string)
	}{
		{
			name: "merges_two_continuation_objects_into_single_json_object",
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{"k1":1}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-merge-2"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"k2":2}}}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5},"modelVersion":"gemini-3-flash","responseId":"resp-merge-2"}`),
				[]byte("[DONE]"),
			},
			check: func(t *testing.T, combined string, _ []string, streamText string) {
				t.Helper()
				if !ojson.Valid(combined) {
					t.Fatalf("expected valid merged JSON, got %q (stream: %s)", combined, streamText)
				}
				parsed := ojson.Parse(combined)
				if !parsed.IsObject() || parsed.Get("k1").Int() != 1 || parsed.Get("k2").Int() != 2 {
					t.Fatalf("expected {k1:1, k2:2}, got %q (stream: %s)", combined, streamText)
				}
			},
		},
		{
			name: "merges_three_continuation_objects_before_next_block",
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{"a":"x"}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-merge-3"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"b":2}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-merge-3"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"c":true}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-merge-3"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"text":"done"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5},"modelVersion":"gemini-3-flash","responseId":"resp-merge-3"}`),
				[]byte("[DONE]"),
			},
			check: func(t *testing.T, combined string, _ []string, streamText string) {
				t.Helper()
				if !ojson.Valid(combined) {
					t.Fatalf("expected valid merged JSON, got %q (stream: %s)", combined, streamText)
				}
				parsed := ojson.Parse(combined)
				if !parsed.IsObject() || parsed.Get("a").String() != "x" || parsed.Get("b").Int() != 2 || !parsed.Get("c").Bool() {
					t.Fatalf("expected {a:x, b:2, c:true}, got %q (stream: %s)", combined, streamText)
				}
			},
		},
		{
			name: "whitespace_empty_object_then_real_args",
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{ }}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-ws-1"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"k":"v"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-ws-1"}`),
				[]byte("[DONE]"),
			},
			check: func(t *testing.T, combined string, _ []string, streamText string) {
				t.Helper()
				if !ojson.Valid(combined) || ojson.Parse(combined).Get("k").String() != "v" {
					t.Fatalf("expected valid JSON object with k=v, got %q (stream: %s)", combined, streamText)
				}
			},
		},
		{
			name: "single_chunk_whitespace_empty_object",
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{ }}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-ws-2"}`),
				[]byte("[DONE]"),
			},
			check: func(t *testing.T, combined string, _ []string, streamText string) {
				t.Helper()
				if combined != "{}" {
					t.Fatalf("expected {}, got %q (stream: %s)", combined, streamText)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var param any
			var streamBytes []byte
			for _, chunk := range tc.chunks {
				streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, chunk, &param), nil)...)
			}
			streamText := string(streamBytes)
			pieces := geminiClaudeInputJSONDeltaPieces(streamText)
			for i, piece := range pieces {
				if piece == "" {
					t.Fatalf("unexpected empty input_json_delta at index %d (pieces=%q, stream: %s)", i, pieces, streamText)
				}
			}
			tc.check(t, strings.Join(pieces, ""), pieces, streamText)
		})
	}
}

func TestConvertGeminiResponseToClaude_NoSpuriousEmptyInputJSONDelta(t *testing.T) {
	testCases := []struct {
		name        string
		origRequest []byte
		chunks      [][]byte
		wantJSON    string
	}{
		{
			name:        "real_args_then_empty_continuation",
			origRequest: []byte(`{"model":"gemini-3-flash","tools":[{"name":"echo","input_schema":{"type":"object","properties":{}}}]}`),
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"echo","args":{"user":"v"}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-1"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-1"}`),
				[]byte("[DONE]"),
			},
			wantJSON: `{"user":"v"}`,
		},
		{
			name:        "real_args_then_placeholder_continuation",
			origRequest: []byte(`{"model":"gemini-3-flash","tools":[{"name":"echo","input_schema":{"type":"object","properties":{}}}]}`),
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"echo","args":{"user":"v"}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-2"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"reason":"done"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-2"}`),
				[]byte("[DONE]"),
			},
			wantJSON: `{"user":"v"}`,
		},
		{
			name:        "parameterless_closed_schema_with_continuation",
			origRequest: []byte(`{"model":"gemini-3-flash","tools":[{"name":"EnterPlanMode","input_schema":{"type":"object","properties":{},"additionalProperties":false}}]}`),
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"EnterPlanMode","args":{"reason":"start"}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-3"}`),
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"reason":"more"}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-3"}`),
				[]byte("[DONE]"),
			},
			wantJSON: "{}",
		},
		{
			name:        "parameterless_missing_schema_single_chunk",
			origRequest: []byte(`{"model":"gemini-3-flash","tools":[{"name":"Ping"}]}`),
			chunks: [][]byte{
				[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"Ping","args":{}}}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"gemini-3-flash","responseId":"resp-empty-4"}`),
				[]byte("[DONE]"),
			},
			wantJSON: "{}",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var param any
			var streamBytes []byte
			for _, chunk := range tc.chunks {
				streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", tc.origRequest, tc.origRequest, chunk, &param), nil)...)
			}
			streamText := string(streamBytes)
			pieces := geminiClaudeInputJSONDeltaPieces(streamText)
			if len(pieces) == 0 {
				t.Fatalf("expected at least one input_json_delta, got none (stream: %s)", streamText)
			}
			for i, piece := range pieces {
				if piece == "" {
					t.Fatalf("unexpected spurious empty input_json_delta at index %d (pieces=%q, stream: %s)", i, pieces, streamText)
				}
			}
			if got := strings.Join(pieces, ""); got != tc.wantJSON {
				t.Fatalf("concatenated partial_json = %q, want %q (pieces=%q, stream: %s)", got, tc.wantJSON, pieces, streamText)
			}
		})
	}
}

func TestConvertGeminiResponseToClaude_ContinuationMiddleThoughtSignatureKeepsOpenToolBlock(t *testing.T) {
	origRequest := []byte(`{"model":"gemini-3-flash","tools":[{"name":"search","input_schema":{"type":"object","additionalProperties":true}}]}`)
	chunks := [][]byte{
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{"a":1}}}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-mid-sig"}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"b":2}},"thoughtSignature":"sig-mid-cont"}],"role":"model"}}],"modelVersion":"gemini-3-flash","responseId":"resp-mid-sig"}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"c":3}}}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5},"modelVersion":"gemini-3-flash","responseId":"resp-mid-sig"}`),
		[]byte("[DONE]"),
	}

	ctx := context.Background()
	var param any
	var streamBytes []byte
	for _, chunk := range chunks {
		streamBytes = append(streamBytes, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-flash", origRequest, origRequest, chunk, &param), nil)...)
	}
	streamText := string(streamBytes)

	toolUseStarts := 0
	var toolIndex int64 = -1
	var toolName string
	var toolInputPieces []string
	var carrierSig string
	for _, line := range strings.Split(streamText, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		switch ojson.Get(payload, "type").String() {
		case "content_block_start":
			if ojson.Get(payload, "content_block.type").String() == "tool_use" {
				toolUseStarts++
				toolIndex = ojson.Get(payload, "index").Int()
				toolName = ojson.Get(payload, "content_block.name").String()
			}
		case "content_block_delta":
			switch ojson.Get(payload, "delta.type").String() {
			case "input_json_delta":
				piece := ojson.Get(payload, "delta.partial_json").String()
				if piece == "" {
					t.Fatalf("unexpected empty input_json_delta (stream: %s)", streamText)
				}
				if gotIdx := ojson.Get(payload, "index").Int(); gotIdx != toolIndex {
					t.Fatalf("input_json_delta index = %d, want %d (stream: %s)", gotIdx, toolIndex, streamText)
				}
				toolInputPieces = append(toolInputPieces, piece)
			case "signature_delta":
				carrierSig = ojson.Get(payload, "delta.signature").String()
			}
		}
	}

	if toolUseStarts != 1 {
		t.Fatalf("expected exactly 1 tool_use block, got %d (stream: %s)", toolUseStarts, streamText)
	}
	if toolName != "search" {
		t.Fatalf("tool_use name = %q, want %q (stream: %s)", toolName, "search", streamText)
	}
	combined := strings.Join(toolInputPieces, "")
	if !ojson.Valid(combined) {
		t.Fatalf("expected valid merged JSON, got %q (stream: %s)", combined, streamText)
	}
	parsed := ojson.Parse(combined)
	if !parsed.IsObject() || parsed.Get("a").Int() != 1 || parsed.Get("b").Int() != 2 || parsed.Get("c").Int() != 3 {
		t.Fatalf("expected {a:1, b:2, c:3}, got %q (stream: %s)", combined, streamText)
	}
	wantSig := translatorcommon.EncodeGeminiClaudeCarrierSignature("sig-mid-cont", translatorcommon.GeminiClaudeCarrierPrevious, translatorcommon.GeminiClaudeCarrierFunction)
	if carrierSig != wantSig {
		t.Fatalf("carrier signature = %q, want %q (stream: %s)", carrierSig, wantSig, streamText)
	}
}

func extractGeminiClaudeStreamToolUseIDs(streamBytes []byte) []string {
	var ids []string
	for _, line := range strings.Split(string(streamBytes), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if ojson.Get(payload, "type").String() == "content_block_start" &&
			ojson.Get(payload, "content_block.type").String() == "tool_use" {
			ids = append(ids, ojson.Get(payload, "content_block.id").String())
		}
	}
	return ids
}

func TestConvertGeminiResponseToClaude_PreservesUpstreamFunctionCallID(t *testing.T) {
	ctx := context.Background()
	requestJSON := []byte(`{"model":"gemini-3-pro","messages":[{"role":"user","content":"read files"}]}`)

	t.Run("standard stream, vertex stream, and non-stream preserve upstream IDs and roundtrip", func(t *testing.T) {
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
			"responseId": "resp_claude_ids"
		}`)
		wantIDs := []string{"call_upstream_abc123", "call_upstream_def456"}

		// Non-stream
		nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-pro", requestJSON, requestJSON, rawResponse, nil)
		blocks := ojson.GetBytesNoCopy(nonStream, "content").Array()
		if len(blocks) != 2 {
			t.Fatalf("non-stream block count = %d, want 2; raw=%s", len(blocks), nonStream)
		}
		for i, wantID := range wantIDs {
			if got := blocks[i].Get("id").String(); got != wantID {
				t.Fatalf("non-stream content[%d].id = %q, want %q; raw=%s", i, got, wantID, nonStream)
			}
		}

		// Standard stream
		var stdParam any
		stdStream := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-pro", requestJSON, requestJSON, rawResponse, &stdParam), nil)
		stdStream = append(stdStream, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-pro", requestJSON, requestJSON, []byte("[DONE]"), &stdParam), nil)...)
		stdIDs := extractGeminiClaudeStreamToolUseIDs(stdStream)
		if len(stdIDs) != 2 || stdIDs[0] != wantIDs[0] || stdIDs[1] != wantIDs[1] {
			t.Fatalf("standard stream tool_use IDs = %v, want %v", stdIDs, wantIDs)
		}

		// Vertex partialArgs stream
		vertexChunks := [][]byte{
			[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_vertex_1","name":"read","partialArgs":[{"jsonPath":"$.path","stringValue":"README","willContinue":true}],"willContinue":true}}]}}]}`),
			[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_vertex_1","partialArgs":[{"jsonPath":"$.path","stringValue":".md"}],"willContinue":false}}]}}]}`),
			[]byte(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_vertex_2","name":"read","partialArgs":[{"jsonPath":"$.path","stringValue":"AGENTS.md"}],"willContinue":false}}]},"finishReason":"STOP"}]}`),
			[]byte("[DONE]"),
		}
		var vtxParam any
		var vtxStream []byte
		for _, ch := range vertexChunks {
			vtxStream = append(vtxStream, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-pro", requestJSON, requestJSON, ch, &vtxParam), nil)...)
		}
		vtxIDs := extractGeminiClaudeStreamToolUseIDs(vtxStream)
		if len(vtxIDs) != 2 || vtxIDs[0] != "call_vertex_1" || vtxIDs[1] != "call_vertex_2" {
			t.Fatalf("vertex stream tool_use IDs = %v, want [call_vertex_1 call_vertex_2]", vtxIDs)
		}

		// Round-trip turn 2 back to Gemini
		turn2Doc := ojson.NewDocString(`{"model":"gemini-3-pro","messages":[{"role":"user","content":"read files"},{"role":"assistant","content":[]},{"role":"user","content":[]}]}`)
		_ = turn2Doc.SetRaw("messages.1.content", ojson.GetBytesNoCopy(nonStream, "content").Raw)
		_ = turn2Doc.SetRaw("messages.2.content.-1", `{"type":"tool_result","tool_use_id":"call_upstream_def456","content":"agents"}`)
		_ = turn2Doc.SetRaw("messages.2.content.-1", `{"type":"tool_result","tool_use_id":"call_upstream_abc123","content":"readme"}`)
		geminiTurn2, errTurn2 := ConvertClaudeRequestToGemini("gemini-3-pro", turn2Doc.Bytes(), false)
		if errTurn2 != nil {
			t.Fatalf("ConvertClaudeRequestToGemini error: %v", errTurn2)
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

	t.Run("sanitizes invalid characters without stealing valid IDs and isolates reserved namespace", func(t *testing.T) {
		reservedID := util.GeminiClaudeToolUseID("native-call-1", "read", `{"path":"d.go"}`)
		rawResponse := []byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"functionCall": {"id": "call:a", "name": "read", "args": {"path": "1.go"}}},
						{"functionCall": {"id": "call_a", "name": "read", "args": {"path": "2.go"}}},
						{"functionCall": {"id": "call/a", "name": "read", "args": {"path": "3.go"}}},
						{"functionCall": {"id": "` + reservedID + `", "name": "read", "args": {"path": "4.go"}}}
					]
				},
				"finishReason": "STOP"
			}],
			"responseId": "resp_claude_sanitize"
		}`)

		nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-pro", requestJSON, requestJSON, rawResponse, nil)
		blocks := ojson.GetBytesNoCopy(nonStream, "content").Array()
		if len(blocks) != 4 {
			t.Fatalf("non-stream block count = %d, want 4; raw=%s", len(blocks), nonStream)
		}
		nsColon, nsValid, nsSlash, nsReserved := blocks[0].Get("id").String(), blocks[1].Get("id").String(), blocks[2].Get("id").String(), blocks[3].Get("id").String()
		if nsValid != "call_a" {
			t.Fatalf("valid Claude ID was overwritten: got %q, want call_a", nsValid)
		}
		if !strings.HasPrefix(nsColon, "call_a-") || !strings.HasPrefix(nsSlash, "call_a-") || nsColon == nsSlash || nsColon == nsValid || nsSlash == nsValid {
			t.Fatalf("non-stream disambiguated IDs collided: colon=%q valid=%q slash=%q", nsColon, nsValid, nsSlash)
		}
		if util.SanitizeClaudeToolID(nsColon) != nsColon || util.SanitizeClaudeToolID(nsSlash) != nsSlash {
			t.Fatalf("non-stream disambiguated IDs are not valid Claude IDs: %q, %q", nsColon, nsSlash)
		}
		if nsReserved == "" || nsReserved == reservedID || util.IsGeminiClaudeToolUseID(nsReserved) {
			t.Fatalf("reserved namespace leaked in non-stream ID = %q", nsReserved)
		}

		var param any
		stream := bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-pro", requestJSON, requestJSON, rawResponse, &param), nil)
		stream = append(stream, bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-3-pro", requestJSON, requestJSON, []byte("[DONE]"), &param), nil)...)
		sIDs := extractGeminiClaudeStreamToolUseIDs(stream)
		if len(sIDs) != 4 {
			t.Fatalf("stream tool_use IDs = %v, want 4 IDs", sIDs)
		}
		if sIDs[1] != "call_a" || !strings.HasPrefix(sIDs[0], "call_a-") || !strings.HasPrefix(sIDs[2], "call_a-") || sIDs[0] == sIDs[2] || util.IsGeminiClaudeToolUseID(sIDs[3]) {
			t.Fatalf("stream sanitized/disambiguated IDs = %v", sIDs)
		}
	})

	t.Run("fallback IDs preserve hyphenated tool name recovery without stealing later valid IDs", func(t *testing.T) {
		rawFallback := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"my-tool","args":{"x":1}}},{"functionCall":{"args":{"y":2}}},{"functionCall":{"id":"explicit_valid_id","name":"my-tool","args":{"z":3}}}]},"finishReason":"STOP"}],"responseId":"resp_claude_fallback"}`)
		nonStream := ConvertGeminiResponseToClaudeNonStream(ctx, "gemini-3-pro", requestJSON, requestJSON, rawFallback, nil)
		blocks := ojson.GetBytesNoCopy(nonStream, "content").Array()
		if len(blocks) != 3 {
			t.Fatalf("fallback block count = %d, want 3; raw=%s", len(blocks), nonStream)
		}
		if gotName := toolNameFromClaudeToolUseID(blocks[0].Get("id").String()); gotName != "my-tool" {
			t.Fatalf("toolNameFromClaudeToolUseID(%q) = %q, want my-tool", blocks[0].Get("id").String(), gotName)
		}
		if !strings.HasPrefix(blocks[1].Get("id").String(), "tool-") {
			t.Fatalf("empty-name fallback ID = %q, want prefix tool-", blocks[1].Get("id").String())
		}
		if got := blocks[2].Get("id").String(); got != "explicit_valid_id" {
			t.Fatalf("explicit valid ID = %q, want explicit_valid_id", got)
		}
	})
}

func TestConvertGeminiResponseToClaudeStream_CpaUsageMetadataFallback(t *testing.T) {
	ctx := context.Background()
	requestJSON := []byte(`{"model":"gemini-2.5-pro","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	collectMessageDeltas := func(raw string) []string {
		var deltas []string
		for _, line := range strings.Split(raw, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if ojson.Get(data, "type").String() == "message_delta" {
				deltas = append(deltas, data)
			}
		}
		return deltas
	}

	t.Run("terminal_finish_without_usage_uses_prior_cpaUsageMetadata_on_DONE", func(t *testing.T) {
		chunk1 := []byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}],"role":"model"},"index":0}],"cpaUsageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":64,"candidatesTokenCount":2,"thoughtsTokenCount":56,"totalTokenCount":158},"modelVersion":"gemini-2.5-pro","responseId":"resp_example"}`)
		chunk2 := []byte(`{"candidates":[{"index":0}]}`)
		chunk3 := []byte(`{"candidates":[{"finishReason":"STOP","index":0}]}`)

		var param any
		out1 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk1, &param), nil))
		out2 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk2, &param), nil))
		out3 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk3, &param), nil))
		if len(collectMessageDeltas(out3)) != 0 {
			t.Fatalf("finish chunk without real usageMetadata must defer message_delta until trailing usage or [DONE]: %s", out3)
		}
		outDone := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &param), nil))

		deltas := collectMessageDeltas(out1 + out2 + out3 + outDone)
		if len(deltas) != 1 {
			t.Fatalf("message_delta count = %d, want 1; deltas=%v", len(deltas), deltas)
		}
		delta := deltas[0]
		if got := ojson.Get(delta, "usage.input_tokens").Int(); got != 36 {
			t.Fatalf("message_delta input_tokens = %d, want 36; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.output_tokens").Int(); got != 58 {
			t.Fatalf("message_delta output_tokens = %d, want 58; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.cache_read_input_tokens").Int(); got != 64 {
			t.Fatalf("message_delta cache_read_input_tokens = %d, want 64; payload=%s", got, delta)
		}
	})

	t.Run("vertex_split_terminal_authoritative_usageMetadata_wins", func(t *testing.T) {
		chunk1 := []byte(`{"candidates":[{"content":{"parts":[{"text":"hel"}],"role":"model"},"index":0}],"cpaUsageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12},"modelVersion":"gemini-2.5-flash","responseId":"resp-split"}`)
		chunk2 := []byte(`{"candidates":[{"content":{"parts":[{"text":"lo"}],"role":"model"},"finishReason":"STOP","index":0}],"modelVersion":"gemini-2.5-flash","responseId":"resp-split"}`)
		chunk3 := []byte(`{"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":15},"modelVersion":"gemini-2.5-flash","responseId":"resp-split"}`)

		var param any
		out1 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-flash", requestJSON, requestJSON, chunk1, &param), nil))
		out2 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-flash", requestJSON, requestJSON, chunk2, &param), nil))
		if len(collectMessageDeltas(out2)) != 0 {
			t.Fatalf("finish chunk without authoritative usageMetadata must not emit message_delta early: %s", out2)
		}
		out3 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-flash", requestJSON, requestJSON, chunk3, &param), nil))
		outDone := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-flash", requestJSON, requestJSON, []byte("[DONE]"), &param), nil))

		deltas := collectMessageDeltas(out1 + out2 + out3 + outDone)
		if len(deltas) != 1 {
			t.Fatalf("message_delta count = %d, want 1; deltas=%v", len(deltas), deltas)
		}
		delta := deltas[0]
		if got := ojson.Get(delta, "usage.input_tokens").Int(); got != 7 {
			t.Fatalf("message_delta input_tokens = %d, want 7; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.output_tokens").Int(); got != 5 {
			t.Fatalf("message_delta output_tokens = %d, want 5; payload=%s", got, delta)
		}
		if got := ojson.Get(delta, "usage.cache_read_input_tokens").Int(); got != 3 {
			t.Fatalf("message_delta cache_read_input_tokens = %d, want 3; payload=%s", got, delta)
		}
	})

	t.Run("null_usage_and_snake_case_fallback_and_no_overwrite_after_real_usage", func(t *testing.T) {
		chunk1 := []byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}],"role":"model"},"index":0}],"cpa_usage_metadata":{"promptTokenCount":36,"candidatesTokenCount":2,"thoughtsTokenCount":56,"totalTokenCount":94},"modelVersion":"gemini-2.5-pro","responseId":"resp-null"}`)
		chunk2 := []byte(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":null}`)

		var param any
		out1 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk1, &param), nil))
		out2 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, chunk2, &param), nil))
		if len(collectMessageDeltas(out2)) != 0 {
			t.Fatalf("null usageMetadata must not trigger premature message_delta: %s", out2)
		}
		outDone := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &param), nil))

		deltas := collectMessageDeltas(out1 + out2 + outDone)
		if len(deltas) != 1 {
			t.Fatalf("message_delta count = %d, want 1; deltas=%v", len(deltas), deltas)
		}
		if got := ojson.Get(deltas[0], "usage.input_tokens").Int(); got != 36 {
			t.Fatalf("message_delta input_tokens = %d, want 36; payload=%s", got, deltas[0])
		}
		if got := ojson.Get(deltas[0], "usage.output_tokens").Int(); got != 58 {
			t.Fatalf("message_delta output_tokens = %d, want 58; payload=%s", got, deltas[0])
		}

		// Authoritative usageMetadata must not be overwritten by a subsequent cpaUsageMetadata chunk.
		var param2 any
		authChunk1 := []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":9,"totalTokenCount":59}}`)
		authChunk2 := []byte(`{"candidates":[{"finishReason":"STOP"}],"cpaUsageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`)
		o1 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, authChunk1, &param2), nil))
		o2 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, authChunk2, &param2), nil))
		o3 := string(bytes.Join(ConvertGeminiResponseToClaude(ctx, "gemini-2.5-pro", requestJSON, requestJSON, []byte("[DONE]"), &param2), nil))
		authDeltas := collectMessageDeltas(o1 + o2 + o3)
		if len(authDeltas) != 1 {
			t.Fatalf("authoritative message_delta count = %d, want 1", len(authDeltas))
		}
		if got := ojson.Get(authDeltas[0], "usage.input_tokens").Int(); got != 50 {
			t.Fatalf("authoritative input_tokens = %d, want 50; payload=%s", got, authDeltas[0])
		}
		if got := ojson.Get(authDeltas[0], "usage.output_tokens").Int(); got != 9 {
			t.Fatalf("authoritative output_tokens = %d, want 9; payload=%s", got, authDeltas[0])
		}
	})
}
