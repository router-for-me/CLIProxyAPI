package helps

import (
	"fmt"
	"strconv"

	"github.com/MoeForge/moego/ojson"
)

// NormalizeKimiToolChangesDoc flattens unsupported inline tool changes onto the
// Kimi Messages wire. Keep registered tools available to historical tool calls.
func NormalizeKimiToolChangesDoc(provider string, doc *ojson.Doc) error {
	if provider != "kimi" {
		return nil
	}

	list := doc.Get("messages")
	if !list.IsArray() {
		return nil
	}
	messages := list.Array()
	edits := make(map[int][]string) // A nil value drops the message.
	var additions []ojson.Result
	var dropped bool
	previous := -1
	for i, message := range messages {
		content := message.Get("content")
		var blocks []ojson.Result
		if content.IsArray() {
			blocks = content.Array()
		}
		kept := blocks[:0]
		for _, block := range blocks {
			switch block.Get("type").String() {
			case "tool_addition":
				if block.Get("tool.type").String() == "tool_definition" {
					additions = append(additions, block.Get("tool.definition"))
				}
			case "tool_removal":
			default:
				kept = append(kept, block)
			}
		}
		var parts []string
		if len(kept) < len(blocks) {
			if len(kept) == 0 {
				edits[i] = nil
				dropped = true
				continue
			}
			for _, block := range kept {
				parts = append(parts, block.Raw)
			}
			edits[i] = parts
		}

		role := message.Get("role").String()
		if dropped && previous >= 0 && (role == "user" || role == "assistant") {
			prev := messages[previous]
			// Do not coalesce turns carrying message-level metadata.
			if prev.Get("role").String() == role && len(prev.Map()) == 2 && len(message.Map()) == 2 {
				left := edits[previous]
				if left == nil {
					left = kimiMessageParts(prev.Get("content"))
				}
				if parts == nil {
					parts = kimiMessageParts(content)
				}
				if left != nil && parts != nil {
					edits[previous] = append(left, parts...)
					edits[i] = nil
					dropped = false
					continue
				}
			}
		}
		previous = i
		dropped = false
	}

	if len(edits) == 0 {
		return nil
	}
	for i := len(messages) - 1; i >= 0; i-- {
		parts, changed := edits[i]
		if !changed {
			continue
		}
		path := "messages." + strconv.Itoa(i)
		if parts == nil {
			if err := doc.Delete(path); err != nil {
				return fmt.Errorf("drop empty Kimi message: %w", err)
			}
		} else if err := doc.SetRawBytes(path+".content", JoinRawJSONStrings(parts)); err != nil {
			return fmt.Errorf("normalize Kimi message content: %w", err)
		}
	}
	return appendKimiToolDefinitions(doc, additions)
}

func kimiMessageParts(content ojson.Result) []string {
	if content.Type == ojson.String {
		return []string{`{"type":"text","text":` + content.Raw + `}`}
	}
	var parts []string
	if content.IsArray() {
		content.ForEach(func(_, block ojson.Result) bool {
			parts = append(parts, block.Raw)
			return true
		})
	}
	return parts
}

func appendKimiToolDefinitions(doc *ojson.Doc, additions []ojson.Result) error {
	if len(additions) == 0 {
		return nil
	}
	tools := doc.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return nil
	}
	names := make(map[string]bool)
	var entries []string
	tools.ForEach(func(_, tool ojson.Result) bool {
		names[tool.Get("name").String()] = true
		entries = append(entries, tool.Raw)
		return true
	})
	originalCount := len(entries)
	for _, definition := range additions {
		name := definition.Get("name")
		if name.Type == ojson.String && name.String() != "" && !names[name.String()] {
			names[name.String()] = true
			entries = append(entries, definition.Raw)
		}
	}
	if len(entries) != originalCount {
		if err := doc.SetRawBytes("tools", JoinRawJSONStrings(entries)); err != nil {
			return fmt.Errorf("promote Kimi tool definitions: %w", err)
		}
	}
	return nil
}
