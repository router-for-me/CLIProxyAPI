package helps

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
)

// Responses clients accept at most 64 characters for a function_call item ID.
var copilotFunctionItemID = regexp.MustCompile(`^fc_[A-Za-z0-9_-]{1,61}$`)

// CopilotFunctionItemIDs rebuilds Responses function_call item IDs as
// fc_<call_id>, the form the Copilot CLI sends for historical items. Copilot can
// return item IDs of several hundred characters. A client that shortens one by
// hashing it also changes the call_id, which Fusion needs to find its turn.
// Use one value for each response stream.
type CopilotFunctionItemIDs struct {
	public map[string]string // Upstream item ID to the rebuilt ID.
}

// Rewrite returns body with its function_call item IDs rebuilt. Body is a
// Responses object or one stream event. Other payloads are returned unchanged.
func (c *CopilotFunctionItemIDs) Rewrite(body []byte) []byte {
	// Every shape that carries a function_call item or its arguments names it.
	if !bytes.Contains(body, []byte("function_call")) {
		return body
	}
	root := ojson.ParseBytes(body)
	var doc *ojson.Doc
	set := func(path, id string) {
		if doc == nil {
			doc = ojson.NewDoc(body)
		}
		_ = doc.Set(path, id)
	}
	rebuild := func(path string, item ojson.Result) {
		if item.Get("type").String() != "function_call" {
			return
		}
		id, rebuilt := item.Get("id").String(), "fc_"+item.Get("call_id").String()
		if id == "" || id == rebuilt || !copilotFunctionItemID.MatchString(rebuilt) {
			return
		}
		if c.public == nil {
			c.public = make(map[string]string)
		}
		c.public[strings.Clone(id)] = rebuilt
		set(path+".id", rebuilt)
	}
	switch root.Get("type").String() {
	case "response.output_item.added", "response.output_item.done":
		rebuild("item", root.Get("item"))
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		if rebuilt, ok := c.public[root.Get("item_id").String()]; ok {
			set("item_id", rebuilt)
		}
	case "":
		for i, item := range root.Get("output").Array() {
			rebuild("output."+strconv.Itoa(i), item)
		}
	default:
		for i, item := range root.Get("response.output").Array() {
			rebuild("response.output."+strconv.Itoa(i), item)
		}
	}
	if doc == nil {
		return body
	}
	return doc.Bytes()
}
