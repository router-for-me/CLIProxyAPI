package helps

import (
	"bytes"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type copilotAutoResponse struct {
	plan       *CopilotAutoPlan
	items      []json.RawMessage
	generation uuid.UUID
	ambiguous  atomic.Bool
}

// Item references share the bounded response history without retaining a second copy.
type copilotAutoItem struct {
	response, generation uuid.UUID
	index                int
	ambiguous            atomic.Bool
}

func copilotAutoHistoryError() error {
	return copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "cannot recover the full conversation on this route; resend the full conversation history without previous_response_id, conversation, or stored item references"}
}

// Copilot inference is stateless. Resolve only IDs actually returned to this caller.
// A replay ID is supplied during preparation to remove private fields from older routes.
func (r *CopilotAutoRouter) resolveResponseReferences(scope, replay uuid.UUID, payload []byte) ([]byte, *CopilotAutoPlan, error) {
	root := ojson.ParseBytes(payload)
	if conversation := root.Get("conversation"); conversation.Exists() && conversation.Type != ojson.Null {
		return nil, nil, copilotAutoHistoryError()
	}
	items := root.Get("input")
	if !items.IsArray() || (!strings.Contains(items.Raw, "item_reference") && !strings.Contains(items.Raw, `\u`)) {
		return payload, nil, nil
	}
	var latest *CopilotAutoPlan
	var expanded []json.RawMessage
	var restoredBytes int
	sequence := items.Array()
	for i, item := range sequence {
		if item.Get("type").String() != "item_reference" {
			if expanded != nil {
				expanded = append(expanded, json.RawMessage(item.Raw))
			}
			continue
		}
		id := item.Get("id").String()
		link, ok := r.items.Get(copilotAutoResponseKey(scope, id))
		if !ok || link.ambiguous.Load() {
			return nil, nil, copilotAutoHistoryError()
		}
		parent, ok := r.responses.Get(link.response)
		if !ok || parent.ambiguous.Load() || parent.generation != link.generation || link.index < 0 || link.index >= len(parent.items) {
			return nil, nil, copilotAutoHistoryError()
		}
		value := parent.items[link.index]
		restoredBytes += len(value)
		if restoredBytes > copilotReplayLimit || ojson.GetBytesNoCopy(value, "id").String() != id {
			return nil, nil, copilotAutoHistoryError()
		}
		latest = parent.plan
		if expanded == nil {
			expanded = make([]json.RawMessage, 0, len(sequence))
			for _, prior := range sequence[:i] {
				expanded = append(expanded, json.RawMessage(prior.Raw))
			}
		}
		if replay != uuid.Nil && replay != parent.plan.replay {
			if ojson.GetBytesNoCopy(value, "type").String() == "reasoning" {
				continue
			}
			doc := ojson.NewDoc(value)
			_ = doc.Delete("id")
			value = doc.Bytes()
		}
		expanded = append(expanded, value)
	}
	if expanded == nil {
		return payload, nil, nil
	}
	doc := ojson.NewDoc(payload)
	_ = doc.Set("input", expanded)
	return doc.Bytes(), latest, nil
}

// PrepareHistory preserves the current route's prefix and rebuilds any older
// prefix from visible messages and tool interactions before translation.
func (r *CopilotAutoRouter) PrepareHistory(plan *CopilotAutoPlan, payload []byte, format translator.Format) ([]byte, error) {
	path := "messages"
	responses := format == translator.FormatOpenAIResponse || format == translator.FormatCodex
	if responses {
		path = "input"
		var err error
		payload, _, err = r.resolveResponseReferences(plan.turn.scope, plan.replay, payload)
		if err != nil {
			return nil, err
		}
	} else if format == translator.FormatGemini {
		path = "contents"
	}
	var rebuilt []json.RawMessage
	var older int
	root := ojson.ParseBytes(payload)
	if responses {
		if previous := root.Get("previous_response_id").String(); previous != "" {
			parent := r.response(plan.turn.scope, previous)
			if parent == nil {
				return nil, copilotAutoHistoryError()
			}
			// Copilot inference is stateless even on the same Responses model.
			// A stored prefix already contains any cleanup done on preceding switches.
			if parent.plan.replay != plan.replay {
				older = len(parent.items)
				users := ParseCopilotTurnInput(payload, format, copilotAutoSelection).users
				if len(users) > 0 {
					older += users[len(users)-1].index
				}
			}
			var ok bool
			if rebuilt, ok = appendCopilotAutoResponses(parent.items, root.Get(path)); !ok {
				return nil, copilotAutoHistoryError()
			}
		}
	}
	items := root.Get(path).Array()
	if rebuilt == nil && len(items) == 0 {
		return payload, nil
	}

	doc := ojson.NewDoc(payload)
	before := len(items)
	if rebuilt != nil {
		_ = doc.Delete("previous_response_id")
		_ = doc.Set(path, rebuilt)
		items = doc.Get(path).Array()
		before = older
	} else {
		for _, user := range ParseCopilotTurnInput(payload, format, copilotAutoSelection).users {
			if user.digest == plan.firstUser {
				before = user.index
				break
			}
		}
	}
	for i := before - 1; i >= 0; i-- {
		item := items[i]
		key := path + "." + strconv.Itoa(i)
		switch {
		case responses:
			switch item.Get("type").String() {
			case "reasoning":
				_ = doc.Delete(key)
				continue
			case "compaction", "item_reference":
				return nil, copilotAutoHistoryError()
			}
			_ = doc.Delete(key + ".id") // Upstream item ID; call_id still associates tools.
		case format != translator.FormatGemini && item.Get("role").String() == "assistant":
			for _, field := range []string{"reasoning_text", "reasoning_content", "reasoning_opaque", "reasoning_signature", "signature", "encrypted_content"} {
				_ = doc.Delete(key + "." + field)
			}
			// The CLI preserves a tool's Google signature across Chat models only.
			if plan.Route().Endpoint != copilot.Chat {
				for j := range item.Get("tool_calls").Array() {
					_ = doc.Delete(key + ".tool_calls." + strconv.Itoa(j) + ".extra_content.google.thought_signature")
				}
			}
			blocks := item.Get("content").Array()
			for j := len(blocks) - 1; j >= 0; j-- {
				switch blocks[j].Get("type").String() {
				case "thinking", "redacted_thinking":
					_ = doc.Delete(key + ".content." + strconv.Itoa(j))
				}
			}
			if format == translator.FormatClaude && doc.Get(key+".content").IsArray() && len(doc.Get(key+".content").Array()) == 0 {
				_ = doc.Delete(key)
			}
		case format == translator.FormatGemini:
			parts := item.Get("parts").Array()
			for j := len(parts) - 1; j >= 0; j-- {
				part := key + ".parts." + strconv.Itoa(j)
				if parts[j].Get("thought").Bool() {
					_ = doc.Delete(part)
				} else if plan.Route().Endpoint != copilot.Chat {
					for _, field := range []string{"thoughtSignature", "thought_signature", "functionCall.thoughtSignature", "functionCall.thought_signature", "function_call.thoughtSignature", "function_call.thought_signature"} {
						_ = doc.Delete(part + "." + field)
					}
				}
			}
			if len(parts) > 0 && len(doc.Get(key+".parts").Array()) == 0 {
				_ = doc.Delete(key)
			}
		}
	}
	return doc.Bytes(), nil
}

func copilotAutoResponseKey(scope uuid.UUID, id string) uuid.UUID {
	return uuid.NewSHA1(scope, []byte("auto-history:"+id))
}

func (r *CopilotAutoRouter) response(scope uuid.UUID, id string) *copilotAutoResponse {
	row, ok := r.responses.Get(copilotAutoResponseKey(scope, id))
	if !ok || row.items == nil || row.ambiguous.Load() {
		return nil
	}
	return row
}

// ObserveResponse binds the ID and output delivered to a Responses client to
// the expanded input of that request, regardless of the upstream protocol.
func (r *CopilotAutoRouter) ObserveResponse(plan *CopilotAutoPlan, input, response, output ojson.Result) {
	id := response.Get("id").String()
	if id == "" {
		return
	}
	entry := &copilotAutoResponse{plan: plan, generation: uuid.New()}
	if output.IsArray() && len(input.Raw)+len(output.Raw) <= copilotReplayLimit {
		entry.items, _ = appendCopilotAutoResponses(nil, input, output)
	}
	key := copilotAutoResponseKey(plan.turn.scope, id)
	stored := r.responses.GetOrAdd(key, func() *copilotAutoResponse { return entry })
	if stored != entry {
		equalItem := func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }
		if entry.items == nil || stored.plan != plan || !slices.EqualFunc(stored.items, entry.items, equalItem) {
			stored.ambiguous.Store(true)
		}
	}
	if output.IsArray() {
		outputs := output.Array()
		offset := len(entry.items) - len(outputs)
		for i, item := range outputs {
			id := item.Get("id").String()
			if id == "" {
				continue
			}
			index := offset + i
			link := r.items.GetOrAdd(copilotAutoResponseKey(plan.turn.scope, id), func() *copilotAutoItem {
				return &copilotAutoItem{response: key, generation: stored.generation, index: index}
			})
			if link.response != key || link.generation != stored.generation || link.index != index {
				link.ambiguous.Store(true)
			}
		}
	}
}

func appendCopilotAutoResponses(prefix []json.RawMessage, inputs ...ojson.Result) ([]json.RawMessage, bool) {
	items := append([]json.RawMessage{}, prefix...)
	for _, input := range inputs {
		if input.Type == ojson.String {
			doc := ojson.NewDocString(`{"type":"message","role":"user"}`)
			_ = doc.SetRaw("content", input.Raw)
			items = append(items, doc.Bytes())
			continue
		}
		if !input.IsArray() {
			return nil, false
		}
		for _, item := range input.Array() {
			switch item.Get("type").String() {
			case "", "message", "reasoning", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "additional_tools":
				items = append(items, json.RawMessage(item.Raw))
			case util.ResponsesToolSearchCallType, util.ResponsesToolSearchOutputType:
				if !util.IsResponsesClientToolSearchItem(item) {
					return nil, false
				}
				items = append(items, json.RawMessage(item.Raw))
			default:
				return nil, false
			}
		}
	}
	return items, true
}
