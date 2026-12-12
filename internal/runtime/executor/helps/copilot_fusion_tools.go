package helps

import (
	"bytes"
	"cmp"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A draft can contain provisional text, signed reasoning and provider-local item IDs.
// Only client-visible calls with a matching result can cross the phase boundary.
type fusionToolPart struct {
	id, name string
	output   bool
	paired   bool
	raw      json.RawMessage
}

type fusionToolMessage struct {
	role, array string
	parts       []fusionToolPart
}

func fusionToolFields(item ojson.Result, fields ...string) *ojson.Doc {
	doc := ojson.NewDocString("{}")
	for _, field := range fields {
		if value := item.Get(field); value.Exists() {
			_ = doc.SetRaw(field, value.Raw)
		}
	}
	return doc
}

func fusionPublicTools(item ojson.Result, format translator.Format) fusionToolMessage {
	msg := fusionToolMessage{role: item.Get("role").String()}
	add := func(id, name string, output bool, raw []byte) {
		msg.parts = append(msg.parts, fusionToolPart{id: id, name: name, output: output, raw: raw})
	}
	switch format {
	case translator.FormatOpenAI:
		switch msg.role {
		case "assistant":
			msg.array = "tool_calls"
			for _, call := range item.Get(msg.array).Array() {
				doc := fusionToolFields(call, "id", "type", "function.name", "function.arguments", "custom.name", "custom.input")
				add(call.Get("id").String(), "", false, doc.Bytes())
			}
		case "tool":
			add(item.Get("tool_call_id").String(), "", true, fusionToolFields(item, "role", "tool_call_id", "content", "name").Bytes())
		}
	case translator.FormatClaude:
		msg.array = "content"
		for _, block := range item.Get(msg.array).Array() {
			switch block.Get("type").String() {
			case "tool_use":
				if msg.role == "assistant" {
					add(block.Get("id").String(), "", false, fusionToolFields(block, "type", "id", "name", "input").Bytes())
				}
			case "tool_result":
				if msg.role == "user" {
					add(block.Get("tool_use_id").String(), "", true, fusionToolFields(block, "type", "tool_use_id", "content", "is_error").Bytes())
				}
			}
		}
	case translator.FormatOpenAIResponse, translator.FormatCodex:
		switch item.Get("type").String() {
		case util.ResponsesToolSearchCallType, util.ResponsesToolSearchOutputType:
			if !util.IsResponsesClientToolSearchItem(item) {
				break
			}
			id := common.ExtractResponsesCallID(item)
			doc := fusionToolFields(item, "type", "arguments", "tools", "execution", "status")
			_ = doc.Set("call_id", id)
			add(id, "", isCopilotCallOutput(item), doc.Bytes())
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			id := common.ExtractResponsesCallID(item)
			doc := fusionToolFields(item, "type", "namespace", "name", "arguments", "input", "output")
			_ = doc.Set("call_id", id)
			add(id, "", isCopilotCallOutput(item), doc.Bytes())
		}
	case translator.FormatGemini:
		msg.array = "parts"
		for _, part := range item.Get(msg.array).Array() {
			if common.IsGeminiThoughtPart(part) || part.Get("text").Exists() {
				continue
			}
			for _, field := range []string{"functionCall", "function_call", "functionResponse", "function_response"} {
				fn := part.Get(field)
				if !fn.IsObject() {
					continue
				}
				output := field == "functionResponse" || field == "function_response"
				if (msg.role == "user" && !output) || (msg.role == "model" && output) {
					continue
				}
				doc := fusionToolFields(fn, "id", "call_id", "callId", "name", "args", "response", "parts")
				block := ojson.NewDocString("{}")
				_ = block.SetRaw(field, doc.String())
				id, _ := copilotGeminiToolID(fn)
				add(id, fn.Get("name").String(), output, block.Bytes())
				break
			}
		}
	case translator.FormatInteractions:
		id := cmp.Or(item.Get("call_id").String(), item.Get("id").String(), item.Get("tool_use_id").String())
		switch item.Get("type").String() {
		case "function_call":
			add(id, "", false, fusionToolFields(item, "type", "id", "call_id", "tool_use_id", "name", "namespace", "arguments", "args").Bytes())
		case "function_result":
			add(id, "", true, fusionToolFields(item, "type", "id", "call_id", "tool_use_id", "name", "result", "output", "is_error").Bytes())
		}
	}
	return msg
}

func appendFusionDraftTools(history []json.RawMessage, draft []ojson.Result, format translator.Format) []json.RawMessage {
	if len(draft) == 0 {
		return history
	}
	var messages []fusionToolMessage
	pending := make(map[string]*fusionToolPart)
	// Gemini can omit IDs. Its translator pairs same-name results in issue order.
	var geminiPending []*fusionToolPart
	for _, item := range draft {
		msg := fusionPublicTools(item, format)
		for i := range msg.parts {
			part := &msg.parts[i]
			if !part.output {
				if part.id != "" {
					pending[part.id] = part
				}
				if format == translator.FormatGemini {
					geminiPending = append(geminiPending, part)
				}
				continue
			}
			call := pending[part.id]
			if call == nil && format == translator.FormatGemini && part.name != "" {
				for _, candidate := range geminiPending {
					if !candidate.paired && candidate.name == part.name && (part.id == "" || candidate.id == "") {
						call = candidate
						break
					}
				}
			}
			if call != nil {
				call.paired, part.paired = true, true
				delete(pending, call.id)
			}
		}
		messages = append(messages, msg)
	}
	for _, msg := range messages {
		var parts []json.RawMessage
		for _, part := range msg.parts {
			if part.paired {
				parts = append(parts, part.raw)
			}
		}
		if len(parts) == 0 {
			continue
		}
		if msg.array == "" {
			history = append(history, parts...)
			continue
		}
		doc := ojson.NewDocString("{}")
		if msg.role != "" {
			_ = doc.Set("role", msg.role)
		}
		_ = doc.Set(msg.array, parts)
		history = append(history, doc.Bytes())
	}
	return history
}

// Compare actions on the final model's wire, where translated tool names and
// arguments have the same representation on both sides of the request.
func fusionActionKey(kind, namespace, name, input string) uuid.UUID {
	if name == "" {
		return uuid.Nil
	}
	prefix := uuid.NewSHA1(uuid.NameSpaceOID, []byte(namespace))
	if kind == "custom" {
		prefix = uuid.NewSHA1(prefix, []byte(kind))
		return uuid.NewSHA1(uuid.NewSHA1(prefix, []byte(name)), []byte(input))
	}
	return copilotCallDigest(prefix, "function", name, input)
}

func fusionWireAction(call ojson.Result) uuid.UUID {
	switch call.Get("type").String() {
	case "tool_use":
		return fusionActionKey("", "", call.Get("name").String(), call.Get("input").Raw)
	case "function_call":
		return fusionActionKey("", call.Get("namespace").String(), call.Get("name").String(), call.Get("arguments").String())
	case "custom_tool_call":
		return fusionActionKey("custom", call.Get("namespace").String(), call.Get("name").String(), call.Get("input").String())
	case "custom":
		return fusionActionKey("custom", "", call.Get("custom.name").String(), call.Get("custom.input").String())
	default:
		return fusionActionKey("", "", call.Get("function.name").String(), call.Get("function.arguments").String())
	}
}

// RepeatsDraftTool applies only to the first repair/revision response. A
// later user turn or an independently requested tool round can repeat a call.
func (r FusionOutput) RepeatsDraftTool(wire []byte, format translator.Format, stream bool) bool {
	if !r.Tools {
		return false
	}
	users := ParseCopilotTurnInput(wire, format, copilotAutoSelection).users
	if len(users) == 0 {
		return false
	}
	pending := make(map[string]uuid.UUID)
	answered := make(map[uuid.UUID]bool)
	for _, item := range fusionHistory(wire, format)[users[len(users)-1].index+1:] {
		for _, p := range fusionPublicTools(item, format).parts {
			if p.id == "" {
				continue
			}
			if !p.output {
				pending[p.id] = fusionWireAction(ojson.ParseBytes(p.raw))
			} else if key := pending[p.id]; key != uuid.Nil {
				answered[key] = true
				delete(pending, p.id)
			}
		}
	}
	if len(answered) == 0 {
		return false
	}
	matches := func(calls ojson.Result) bool {
		for _, c := range calls.Array() {
			if answered[fusionWireAction(c)] {
				return true
			}
		}
		return false
	}
	if !stream {
		root := ojson.ParseBytes(r.Body)
		switch format {
		case translator.FormatClaude:
			return matches(root.Get("content"))
		case translator.FormatOpenAIResponse:
			return matches(root.Get("output"))
		default:
			return matches(root.Get("choices.0.message.tool_calls"))
		}
	}
	if format == translator.FormatClaude {
		var blocks ClaudeContentStream
		blocks.ObserveSSE(r.Body)
		content, ok := blocks.Content()
		return ok && matches(ojson.ParseBytes(content))
	}
	// Chat can split both the name and arguments across arbitrary deltas.
	type deltaCall struct {
		name, input strings.Builder
		custom      bool
	}
	calls := make(map[int64]*deltaCall)
	for line := range bytes.SplitSeq(r.Body, []byte("\n")) {
		data := ExtractStreamJSONPayload(line)
		if len(data) == 0 {
			continue
		}
		event := ojson.ParseBytes(data)
		if format == translator.FormatOpenAIResponse {
			if (event.Get("type").String() == "response.output_item.done" && answered[fusionWireAction(event.Get("item"))]) || matches(event.Get("response.output")) {
				return true
			}
			continue
		}
		for _, part := range event.Get("choices.0.delta.tool_calls").Array() {
			index := part.Get("index").Int()
			c := calls[index]
			if c == nil {
				c = &deltaCall{}
				calls[index] = c
			}
			if custom := part.Get("custom"); custom.IsObject() {
				c.custom = true
				c.name.WriteString(custom.Get("name").String())
				c.input.WriteString(custom.Get("input").String())
			} else {
				c.name.WriteString(part.Get("function.name").String())
				c.input.WriteString(part.Get("function.arguments").String())
			}
		}
	}
	for _, c := range calls {
		kind := "function"
		if c.custom {
			kind = "custom"
		}
		if answered[fusionActionKey(kind, "", c.name.String(), c.input.String())] {
			return true
		}
	}
	return false
}
