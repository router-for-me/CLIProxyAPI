package helps

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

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
func (r *CopilotAutoRouter) resolveResponseReferences(ctx context.Context, store *copilotAutoStore, scope, replay uuid.UUID, payload []byte) ([]byte, *CopilotAutoPlan, error) {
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
	parents := make(map[string]*copilotAutoResponse)
	sequence := items.Array()
	for i, item := range sequence {
		if item.Get("type").String() != "item_reference" {
			if expanded != nil {
				expanded = append(expanded, json.RawMessage(item.Raw))
			}
			continue
		}
		id := item.Get("id").String()
		var parent *copilotAutoResponse
		var index int
		if store != nil {
			item, errItem := readCopilotHistory[copilotSharedItem](ctx, store, scope, "item:", id)
			if errItem != nil {
				return nil, nil, errItem
			}
			index = item.Index
			parent = parents[item.Response]
			if parent == nil {
				var errResponse error
				parent, errResponse = r.response(ctx, store, scope, item.Response)
				if errResponse != nil {
					return nil, nil, errResponse
				}
				parents[item.Response] = parent
			}
		} else {
			link, ok := r.items.Get(copilotAutoResponseKey(scope, id))
			if !ok || link.ambiguous.Load() {
				return nil, nil, copilotAutoHistoryError()
			}
			index = link.index
			parent, _ = r.responses.Get(link.response)
			if parent != nil && parent.generation != link.generation {
				return nil, nil, copilotAutoHistoryError()
			}
		}
		if parent == nil || parent.ambiguous.Load() || index < 0 || index >= len(parent.items) {
			return nil, nil, copilotAutoHistoryError()
		}
		value := parent.items[index]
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
func (r *CopilotAutoRouter) PrepareHistory(ctx context.Context, plan *CopilotAutoPlan, payload []byte, format translator.Format) ([]byte, error) {
	path := "messages"
	responses := format == translator.FormatOpenAIResponse || format == translator.FormatCodex
	if responses {
		path = "input"
		var err error
		payload, _, err = r.resolveResponseReferences(ctx, plan.store, plan.turn.scope, plan.replay, payload)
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
			parent, err := r.response(ctx, plan.store, plan.turn.scope, previous)
			if err != nil {
				return nil, err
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

type copilotSharedUser struct {
	Text  string
	Image bool
}

type copilotSharedResponse struct {
	Interaction uuid.UUID
	Items       []string
	Recent      []copilotSharedUser `json:",omitempty"`
	copilotBindingState
}

type copilotSharedItem struct {
	Response string
	Index    int
	copilotBindingState
}

// The opaque link outlives private history so an expired reference can still
// be distinguished from an ID the caller never received.
func readCopilotHistory[T interface{ check(time.Time) error }](ctx context.Context, store *copilotAutoStore, scope uuid.UUID, kind, id string) (T, error) {
	key := copilotAutoKVPrefix + kind + copilotAutoResponseKey(scope, id).String()
	row, found, err := getCopilotKV[T](ctx, key)
	if err != nil {
		return row, err
	}
	if !found {
		if _, _, errLink := store.link(ctx, scope, kind, id, uuid.Nil); errLink != nil {
			return row, errLink
		}
		return row, copilotAutoHistoryError()
	}
	return row, row.check(store.now())
}

func (r *CopilotAutoRouter) response(ctx context.Context, store *copilotAutoStore, scope uuid.UUID, id string) (*copilotAutoResponse, error) {
	if store == nil {
		if row, ok := r.responses.Get(copilotAutoResponseKey(scope, id)); ok && row.items != nil && !row.ambiguous.Load() {
			return row, nil
		}
		return nil, copilotAutoHistoryError()
	}
	row, err := readCopilotHistory[copilotSharedResponse](ctx, store, scope, "response:", id)
	if err != nil {
		return nil, err
	}
	if row.Items == nil {
		return nil, copilotAutoHistoryError()
	}
	plan, errPlan := store.plan(ctx, scope, row.Interaction)
	if errPlan != nil {
		return nil, errPlan
	}
	if plan == nil {
		return nil, copilotAutoHistoryError()
	}
	for _, user := range row.Recent {
		plan.recent = append(plan.recent, copilotAutoUser{text: user.Text, image: user.Image})
	}
	items := make([]json.RawMessage, len(row.Items))
	for i, item := range row.Items {
		items[i] = json.RawMessage(item)
	}
	return &copilotAutoResponse{plan: plan, items: items}, nil
}

// ObserveResponse binds the ID and output delivered to a Responses client to
// the expanded input of that request, regardless of the upstream protocol.
func (r *CopilotAutoRouter) ObserveResponse(ctx context.Context, delivery *CopilotDelivery, plan *CopilotAutoPlan, input, response, output ojson.Result) error {
	id := response.Get("id").String()
	if id == "" {
		return nil
	}
	entry := &copilotAutoResponse{plan: plan, generation: uuid.New()}
	if output.IsArray() && len(input.Raw)+len(output.Raw) <= copilotReplayLimit {
		entry.items, _ = appendCopilotAutoResponses(nil, input, output)
	}
	if plan.store != nil {
		if err := delivery.savePlan(ctx, plan); err != nil {
			return err
		}
		return plan.saveResponse(ctx, id, entry.items, output)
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
	return nil
}

func (p *CopilotAutoPlan) saveResponse(ctx context.Context, id string, items []json.RawMessage, output ojson.Result) error {
	state := copilotBindingState{ExpiresAt: p.selection.ExpiresAt}
	record := copilotSharedResponse{copilotBindingState: state, Interaction: p.turn.interaction}
	if items != nil {
		record.Items = make([]string, len(items))
		for i, item := range items {
			record.Items[i] = string(item)
		}
		for _, user := range p.recent {
			record.Recent = append(record.Recent, copilotSharedUser{Text: user.text, Image: user.image})
		}
	}
	key := copilotAutoKVPrefix + "response:" + copilotAutoResponseKey(p.turn.scope, id).String()
	if err := updateCopilotKV(ctx, key, p.store.now, func(old copilotSharedResponse, found bool) (copilotSharedResponse, time.Time, bool) {
		if !found {
			return record, record.ExpiresAt, true
		}
		conflict := old.Interaction != record.Interaction || (old.Items == nil) != (record.Items == nil) || !slices.Equal(old.Items, record.Items)
		changed := old.merge(record.ExpiresAt, conflict)
		if old.Ambiguous {
			old.Items, old.Recent = nil, nil
		}
		return old, old.ExpiresAt, changed
	}); err != nil {
		return err
	}
	outputs := output.Array()
	for i, item := range outputs {
		itemID := item.Get("id").String()
		if itemID == "" {
			continue
		}
		index := -1
		if items != nil {
			index = len(items) - len(outputs) + i
		}
		itemKey := copilotAutoKVPrefix + "item:" + copilotAutoResponseKey(p.turn.scope, itemID).String()
		if err := updateCopilotKV(ctx, itemKey, p.store.now, func(old copilotSharedItem, found bool) (copilotSharedItem, time.Time, bool) {
			if !found {
				return copilotSharedItem{copilotBindingState: state, Response: id, Index: index}, state.ExpiresAt, true
			}
			changed := old.merge(state.ExpiresAt, old.Response != id || old.Index != index)
			return old, old.ExpiresAt, changed
		}); err != nil {
			return err
		}
	}
	return nil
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
