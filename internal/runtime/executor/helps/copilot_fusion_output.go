package helps

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// FusionOutput holds one speculative phase until its public disposition is
// known. Only answer text goes to the reviewer. Private reasoning never does.
type FusionOutput struct {
	Body  []byte
	Text  string
	Tools bool
	Usage StreamUsageBuffer
}

func fusionBlocks(blocks ojson.Result) (string, bool) {
	var text strings.Builder
	var tools bool
	for _, block := range blocks.Array() {
		switch block.Get("type").String() {
		case "text", "output_text":
			text.WriteString(block.Get("text").String())
		case "tool_use", "function_call", "custom_tool_call":
			tools = true
		case "message":
			t, _ := fusionBlocks(block.Get("content"))
			text.WriteString(t)
		}
	}
	return text.String(), tools
}

func ReadFusionOutput(ctx context.Context, body io.Reader, format translator.Format, stream bool, check func([]byte) error) (FusionOutput, error) {
	const limit = 64 << 20
	var result FusionOutput
	if !stream {
		raw, err := io.ReadAll(io.LimitReader(body, limit+1))
		if err != nil {
			return result, err
		}
		if len(raw) > limit || !ojson.ValidBytes(raw) {
			return result, fmt.Errorf("copilot: invalid Fusion phase response")
		}
		result.Body = raw
		if err = check(raw); err != nil {
			return result, err
		}
		root := ojson.ParseBytes(raw)
		switch format {
		case translator.FormatOpenAI:
			msg := root.Get("choices.0.message")
			if !msg.IsObject() {
				return result, fmt.Errorf("copilot: missing Fusion phase message")
			}
			if msg.Get("content").IsArray() {
				result.Text, _ = fusionBlocks(msg.Get("content"))
			} else {
				result.Text = msg.Get("content").String()
			}
			result.Tools = msg.Get("tool_calls.0").Exists()
		case translator.FormatClaude:
			if !root.Get("content").IsArray() {
				return result, fmt.Errorf("copilot: missing Fusion phase content")
			}
			result.Text, result.Tools = fusionBlocks(root.Get("content"))
		case translator.FormatOpenAIResponse:
			if !root.Get("output").IsArray() {
				return result, fmt.Errorf("copilot: missing Fusion phase output")
			}
			result.Text, result.Tools = fusionBlocks(root.Get("output"))
		}
		return result, nil
	}

	var wire bytes.Buffer
	var text strings.Builder
	var complete bool
	scanner := NewCodexSSEScanner(ctx, body, 16<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 {
			continue
		}
		if wire.Len()+len(line)+2 > limit {
			return result, fmt.Errorf("copilot: Fusion phase stream exceeds buffer limit")
		}
		wire.Write(line)
		wire.WriteString("\n\n")
		if bytes.Equal(data, []byte("[DONE]")) {
			break
		}
		if !ojson.ValidBytes(data) {
			return result, fmt.Errorf("copilot: invalid Fusion phase event")
		}
		if err := check(data); err != nil {
			return result, err
		}
		root := ojson.ParseBytes(data)
		typ := root.Get("type").String()
		switch format {
		case translator.FormatOpenAI:
			result.Usage.ObserveOpenAIStream(line)
			text.WriteString(root.Get("choices.0.delta.content").String())
			result.Tools = result.Tools || root.Get("choices.0.delta.tool_calls.0").Exists()
			complete = complete || root.Get("choices.0.finish_reason").String() != ""
		case translator.FormatClaude:
			result.Usage.ObserveClaudeStream(line)
			if typ == "content_block_start" {
				b := root.Get("content_block")
				if b.Get("type").String() == "text" {
					text.WriteString(b.Get("text").String())
				}
				result.Tools = result.Tools || b.Get("type").String() == "tool_use"
			}
			if typ == "content_block_delta" && root.Get("delta.type").String() == "text_delta" {
				text.WriteString(root.Get("delta.text").String())
			}
			complete = typ == "message_stop"
		case translator.FormatOpenAIResponse:
			result.Usage.ObserveResponsesStream(data)
			if typ == "response.output_text.delta" {
				text.WriteString(root.Get("delta").String())
			}
			result.Tools = result.Tools || fusionToolBlock(root.Get("item"))
			complete = typ == "response.completed" || typ == "response.incomplete"
			if complete {
				full, tools := fusionBlocks(root.Get("response.output"))
				if full != "" {
					text.Reset()
					text.WriteString(full)
				}
				result.Tools = result.Tools || tools
			}
		}
		if complete && format != translator.FormatOpenAI {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := scanner.Err(); err != nil {
		return result, err
	}
	if !complete {
		return result, fmt.Errorf("copilot: incomplete Fusion phase stream")
	}
	result.Body, result.Text = wire.Bytes(), text.String()
	return result, nil
}

func fusionToolBlock(b ojson.Result) bool {
	switch b.Get("type").String() {
	case "tool_use", "function_call", "custom_tool_call":
		return true
	}
	return false
}

func fusionOnlyToolBlocks(doc *ojson.Doc, path string) {
	if !doc.Get(path).IsArray() {
		return
	}
	blocks := []json.RawMessage{}
	for _, b := range doc.Get(path).Array() {
		if fusionToolBlock(b) {
			blocks = append(blocks, json.RawMessage(b.Raw))
		}
	}
	_ = doc.Set(path, blocks)
}

// ToolBody removes provisional prose and reasoning before exposing a draft's
// calls. Keep the native protocol and its call IDs for the normal translators.
func (r FusionOutput) ToolBody(format translator.Format, stream bool, observe func(ojson.Result)) []byte {
	indexes := make(map[int64]int)
	filter := func(raw []byte) []byte {
		if observe != nil {
			observe(ojson.ParseBytes(raw))
		}
		doc := ojson.NewDoc(raw)
		switch format {
		case translator.FormatOpenAI:
			msg := "choices.0.message"
			if stream {
				msg = "choices.0.delta"
			}
			if in := doc.Get(msg); in.IsObject() {
				for i, call := range in.Get("tool_calls").Array() {
					if call.Get("extra_content.google.thought_signature").Exists() {
						_ = doc.Delete(msg + ".tool_calls." + strconv.Itoa(i) + ".extra_content.google.thought_signature")
					}
				}
				for key := range in.Map() {
					if key != "tool_calls" && key != "role" {
						_ = doc.Delete(msg + "." + key)
					}
				}
			}
			_ = doc.Delete("choices.0.logprobs")
			if choices := doc.Get("choices").Array(); len(choices) > 1 {
				_ = doc.Set("choices", []json.RawMessage{json.RawMessage(choices[0].Raw)})
			}
		case translator.FormatClaude:
			if !stream {
				fusionOnlyToolBlocks(doc, "content")
				break
			}
			typ := doc.Get("type").String()
			if typ == "message_start" {
				fusionOnlyToolBlocks(doc, "message.content")
			}
			if strings.HasPrefix(typ, "content_block_") {
				i := doc.Get("index").Int()
				if typ == "content_block_start" && fusionToolBlock(doc.Get("content_block")) {
					indexes[i] = len(indexes)
				}
				j, ok := indexes[i]
				if !ok {
					return nil
				}
				_ = doc.Set("index", j)
			}
		case translator.FormatOpenAIResponse:
			if !stream {
				_ = doc.Delete("output_text")
				fusionOnlyToolBlocks(doc, "output")
				break
			}
			switch doc.Get("type").String() {
			case "response.created", "response.queued", "response.in_progress", "response.completed", "response.incomplete":
				fusionOnlyToolBlocks(doc, "response.output")
				_ = doc.Delete("response.output_text")
			case "response.output_item.added", "response.output_item.done":
				if !fusionToolBlock(doc.Get("item")) {
					return nil
				}
			case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
			default:
				return nil
			}
			if index := doc.Get("output_index"); index.Exists() {
				i := index.Int()
				if fusionToolBlock(doc.Get("item")) {
					if _, ok := indexes[i]; !ok {
						indexes[i] = len(indexes)
					}
				}
				j, ok := indexes[i]
				if !ok {
					return nil
				}
				_ = doc.Set("output_index", j)
			}
		}
		return doc.Bytes()
	}
	if !stream {
		return filter(r.Body)
	}
	var out bytes.Buffer
	for line := range bytes.SplitSeq(r.Body, []byte("\n")) {
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if !bytes.Equal(data, []byte("[DONE]")) {
			data = filter(data)
		}
		if len(data) > 0 {
			out.WriteString("data: ")
			out.Write(data)
			out.WriteString("\n\n")
		}
	}
	return out.Bytes()
}
