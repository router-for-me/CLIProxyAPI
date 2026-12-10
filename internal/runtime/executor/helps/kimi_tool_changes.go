package helps

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// NormalizeKimiToolChangesDoc flattens unsupported inline tool changes onto the
// Kimi Messages wire: the blocks are dropped and top-level tools becomes the
// active set they leave. Kimi accepts history calling a tool no longer declared.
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
	var changes []kimiToolChange
	var dropped bool
	previous := -1
	for i, message := range messages {
		role := message.Get("role").String()
		content := message.Get("content")
		var blocks []ojson.Result
		if content.IsArray() {
			blocks = content.Array()
		}
		kept := blocks[:0]
		for _, block := range blocks {
			// Kimi rejects these blocks in any role; only a system turn changes the tool set.
			switch block.Get("type").String() {
			case "tool_addition":
				if def, ok := util.ClaudeInlineToolAdditionDefinition(block); ok && role == "system" {
					changes = append(changes, kimiToolChange{name: def.Get("name").String(), definition: def.Raw})
				}
			case "tool_removal":
				if role == "system" {
					changes = append(changes, kimiToolChange{name: block.Get("tool.name").String()})
				}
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
	return applyKimiToolChanges(doc, changes)
}

// kimiToolChange is one inline tool change; an empty definition removes the tool.
type kimiToolChange struct {
	name       string
	definition string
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

// applyKimiToolChanges replays inline changes over top-level tools in
// conversation order: a definition replaces its name in place or appends, a
// removal drops it.
func applyKimiToolChanges(doc *ojson.Doc, changes []kimiToolChange) error {
	if len(changes) == 0 {
		return nil
	}
	tools := doc.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return nil
	}
	var names, entries []string
	tools.ForEach(func(_, tool ojson.Result) bool {
		names = append(names, tool.Get("name").String())
		entries = append(entries, tool.Raw)
		return true
	})
	changed := false
	for _, change := range changes {
		if change.name == "" {
			continue
		}
		index := slices.Index(names, change.name)
		switch {
		case change.definition == "" && index >= 0:
			names = slices.Delete(names, index, index+1)
			entries = slices.Delete(entries, index, index+1)
		case change.definition == "":
			continue
		case index >= 0:
			if entries[index] == change.definition {
				continue
			}
			entries[index] = change.definition
		default:
			names = append(names, change.name)
			entries = append(entries, change.definition)
		}
		changed = true
	}
	if !changed {
		return nil
	}
	if len(entries) == 0 {
		if err := doc.Delete("tools"); err != nil {
			return fmt.Errorf("remove Kimi tools: %w", err)
		}
		return nil
	}
	if err := doc.SetRawBytes("tools", JoinRawJSONStrings(entries)); err != nil {
		return fmt.Errorf("apply Kimi tool changes: %w", err)
	}
	return nil
}
