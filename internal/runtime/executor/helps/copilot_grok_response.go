package helps

import (
	"errors"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type grokStreamCall struct {
	kind, id    string
	decoder     common.ApplyPatchInputDecoder // All freeform tools use the same single-string envelope.
	input       string
	pendingDone bool
	closed      bool
}

var errGrokFreeformArguments = errors.New("invalid freeform tool arguments from Grok")

func (g *CopilotGrokResponses) streamCall(id, index string) *grokStreamCall {
	if call := g.calls[id]; call != nil {
		return call
	}
	call := g.calls["#"+index]
	if call != nil && id != "" && call.id != "" && id != call.id {
		return nil
	}
	return call
}

// readSnapshot returns the unsent suffix and whether the snapshot completes the input.
func (call *grokStreamCall) readSnapshot(arguments string, allowPartial bool) (string, bool, error) {
	var snapshot common.ApplyPatchInputDecoder
	input, err := snapshot.Push(arguments)
	complete := ojson.Valid(arguments)
	if err != nil || (!complete && !allowPartial) {
		return "", false, errGrokFreeformArguments
	}
	if tail, ok := strings.CutPrefix(input, call.input); ok && (!call.closed || tail == "") {
		call.input = input
		return tail, complete, nil
	}
	// A token-limit snapshot can end before characters already sent in deltas.
	if allowPartial && strings.HasPrefix(call.input, input) {
		return "", false, nil
	}
	return "", false, errors.New("conflicting freeform tool input from Grok")
}

// inputEvent inserts a recovered delta or deferred input completion before doc.
func (g *CopilotGrokResponses) inputEvent(doc *ojson.Doc, id, index, kind, value string) []byte {
	event := ojson.NewDocString(`{}`)
	_ = event.Set("type", "response.custom_tool_call_input."+kind)
	if id != "" {
		_ = event.Set("item_id", id)
	}
	if n, err := strconv.Atoi(index); err == nil {
		_ = event.Set("output_index", n)
	}
	if callID := doc.Get("call_id"); callID.Exists() {
		_ = event.SetRaw("call_id", callID.Raw)
	}
	if kind == "delta" {
		_ = event.Set("delta", value)
	} else {
		_ = event.Set("input", value)
	}
	if seq := doc.Get("sequence_number"); seq.Type == ojson.Number {
		_ = event.Set("sequence_number", seq.Int())
		_ = doc.Set("sequence_number", seq.Int()+1)
		g.sequenceOffset++
	}
	return event.Bytes()
}

func (g *CopilotGrokResponses) reasoningKey(item ojson.Result) uuid.UUID {
	encrypted := item.Get("encrypted_content").String()
	if g.scope == uuid.Nil || encrypted == "" || len(encrypted) > copilotReplayLimit {
		return uuid.Nil
	}
	return uuid.NewSHA1(g.scope, []byte(encrypted))
}

func (g *CopilotGrokResponses) restoreReasoning(doc *ojson.Doc, path string, item ojson.Result) {
	if key := g.reasoningKey(item); key != uuid.Nil {
		if entry, ok := g.turns.responses.Get(key); ok && !entry.ambiguous.Load() {
			_ = doc.SetRaw(path, entry.output)
			return
		}
	}
	// Codex serializes an absent content field as null, which Grok rejects.
	if content := item.Get("content"); content.Exists() && content.Type == ojson.Null {
		_ = doc.Delete(path + ".content")
	}
}

// The CLI replays the terminal output verbatim. A streaming client can echo
// the ciphertext from item.done instead, or omit fields when serializing it.
func (g *CopilotGrokResponses) rememberReasoning(item ojson.Result) {
	key := g.reasoningKey(item)
	early := g.early[item.Get("id").String()]
	if (key == uuid.Nil && early == uuid.Nil) || len(item.Raw) > copilotReplayLimit {
		return
	}
	entry := &copilotResponsesEntry{output: strings.Clone(item.Raw)}
	for _, alias := range []uuid.UUID{key, early} {
		if alias == uuid.Nil {
			continue
		}
		old := g.turns.responses.GetOrAdd(alias, func() *copilotResponsesEntry { return entry })
		if old.output != entry.output {
			old.ambiguous.Store(true)
		}
	}
}

// RestoreStream restores one upstream event before downstream translation. An
// argument completion can yield both the last input delta and the completion.
func (g *CopilotGrokResponses) RestoreStream(data []byte) ([][]byte, error) {
	doc := ojson.NewDoc(data)
	kind := doc.Get("type").String()
	seq := doc.Get("sequence_number")
	if seq.Type == ojson.Number && g.sequenceOffset != 0 {
		_ = doc.Set("sequence_number", seq.Int()+g.sequenceOffset)
	}
	var events [][]byte
	switch kind {
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		id, index := doc.Get("item_id").String(), doc.Get("output_index").String()
		call := g.streamCall(id, index)
		if call == nil {
			// Some upstream argument completions also name the function.
			name := doc.Get("name").String()
			if ref, ok := g.functions[name]; ok && ref.kind == "function" && (ref.namespace != "" || ref.name != name) {
				_ = doc.Set("name", ref.name)
				if ref.namespace != "" {
					_ = doc.Set("namespace", ref.namespace)
				}
			}
			break
		}
		if call.kind == util.ResponsesToolSearchType {
			return nil, nil
		}
		_ = util.DeleteJSONDocIfExists(doc, "name")
		if kind == "response.function_call_arguments.delta" {
			fragment := doc.Get("delta").String()
			if fragment != "" && (call.pendingDone || call.closed) {
				return nil, errGrokFreeformArguments
			}
			delta, err := call.decoder.Push(fragment)
			if err != nil || delta == "" {
				return nil, err
			}
			call.input = call.decoder.Input()
			_ = doc.Set("type", "response.custom_tool_call_input.delta")
			_ = doc.Set("delta", delta)
		} else {
			arguments := doc.Get("arguments").String()
			// This event has no item status. A valid prefix can be confirmed
			// as incomplete by the following item or terminal response.
			tail, complete, err := call.readSnapshot(arguments, true)
			if err != nil {
				return nil, err
			}
			_ = doc.Delete("arguments")
			call.pendingDone = !complete
			if !complete {
				if tail == "" {
					return nil, nil
				}
				_ = doc.Set("type", "response.custom_tool_call_input.delta")
				_ = doc.Set("delta", tail)
				break
			}
			if tail != "" {
				events = append(events, g.inputEvent(doc, id, index, "delta", tail))
			}
			_ = doc.Set("type", "response.custom_tool_call_input.done")
			_ = doc.Set("input", call.input)
			call.closed = true
		}

	case "response.output_item.added", "response.output_item.done":
		item := doc.Get("item")
		if kind == "response.output_item.done" && item.Get("type").String() == "reasoning" {
			if key, id := g.reasoningKey(item), item.Get("id").String(); key != uuid.Nil && id != "" && len(g.early) < 128 {
				if g.early == nil {
					g.early = make(map[string]uuid.UUID)
				}
				g.early[strings.Clone(id)] = key
			}
			break
		}
		if item.Get("type").String() != "function_call" {
			break
		}
		var err error
		events, err = g.restoreItem(doc, "item", item, doc.Get("output_index").String(), kind)
		if err != nil {
			return nil, err
		}

	case "", "response", "response.completed", "response.incomplete":
		var err error
		events, err = g.restoreOutput(doc)
		if err != nil {
			return nil, err
		}
	default:
		if g.sequenceOffset == 0 {
			return [][]byte{data}, nil
		}
	}
	return append(events, doc.Bytes()), nil
}

// RestoreResponse restores the output of a Responses object or terminal event.
func (g *CopilotGrokResponses) RestoreResponse(doc *ojson.Doc) error {
	_, err := g.restoreOutput(doc)
	return err
}

func (g *CopilotGrokResponses) restoreOutput(doc *ojson.Doc) ([][]byte, error) {
	path := "output"
	if strings.HasPrefix(doc.Get("type").String(), "response.") {
		path = "response.output"
	}
	var events [][]byte
	for i, item := range doc.Get(path).Array() {
		switch item.Get("type").String() {
		case "reasoning":
			g.rememberReasoning(item)
		case "function_call":
			index := strconv.Itoa(i)
			inputEvents, err := g.restoreItem(doc, path+"."+index, item, index, "")
			if err != nil {
				return nil, err
			}
			events = append(events, inputEvents...)
		}
	}
	if doc.Get("type").String() == "response.completed" {
		for _, call := range g.calls {
			if call.pendingDone {
				return nil, errors.New("unconfirmed incomplete freeform tool arguments from Grok")
			}
		}
	}
	return events, nil
}

func (g *CopilotGrokResponses) restoreItem(doc *ojson.Doc, path string, item ojson.Result, index, itemEvent string) ([][]byte, error) {
	ref, ok := g.functions[item.Get("name").String()]
	if !ok {
		return nil, nil
	}
	id := item.Get("id").String()
	call := g.streamCall(id, index)
	added := itemEvent == "response.output_item.added"
	streamed := call != nil && !added
	if call == nil && itemEvent != "" && (ref.kind == "custom" || ref.kind == util.ResponsesToolSearchType) {
		if g.calls == nil {
			g.calls = make(map[string]*grokStreamCall)
		}
		call = &grokStreamCall{kind: ref.kind, id: strings.Clone(id)}
		if id != "" {
			g.calls[call.id] = call
		}
		if index != "" {
			g.calls["#"+index] = call
		}
	}
	if ref.kind == util.ResponsesToolSearchType {
		_ = doc.Set(path+".type", util.ResponsesToolSearchCallType)
		_ = doc.Set(path+".execution", util.ResponsesToolSearchExecutionClient)
		if id := common.ExtractResponsesCallID(item); id != "" {
			_ = doc.Set(path+".call_id", id)
			if item.Get("id").String() == "" {
				_ = doc.Set(path+".id", "tsc_"+id)
			}
		}
		status := item.Get("status").String()
		if status == "" {
			status = "completed"
			if added {
				status = "in_progress"
			}
			_ = doc.Set(path+".status", status)
		}
		_ = doc.Delete(path + ".name")
		args := item.Get("arguments").String()
		switch {
		case ojson.Valid(args) && ojson.Parse(args).IsObject():
			_ = doc.SetRaw(path+".arguments", args)
		case status == "incomplete", added && status == "in_progress" && args == "":
			_ = doc.SetRaw(path+".arguments", "{}")
		default:
			return nil, errors.New("invalid tool search arguments from Grok: expected a JSON object")
		}
		return nil, nil
	}
	if ref.name != item.Get("name").String() {
		_ = doc.Set(path+".name", ref.name)
	}
	if ref.namespace != "" {
		_ = doc.Set(path+".namespace", ref.namespace)
	}
	if ref.kind != "custom" {
		return nil, nil
	}
	if call == nil || added {
		call = &grokStreamCall{}
	} else if id == "" {
		id = call.id
	}
	var events [][]byte
	if args := item.Get("arguments").String(); !added || args != "" {
		tail, _, err := call.readSnapshot(args, item.Get("status").String() == "incomplete")
		if err != nil {
			return nil, err
		}
		if streamed && tail != "" {
			events = append(events, g.inputEvent(doc, id, index, "delta", tail))
		}
	}
	if streamed && call.pendingDone {
		events = append(events, g.inputEvent(doc, id, index, "done", call.input))
		call.pendingDone = false
	}
	call.closed = !added
	_ = doc.Set(path+".type", "custom_tool_call")
	_ = doc.Set(path+".input", call.input)
	_ = doc.Delete(path + ".arguments")
	return events, nil
}
