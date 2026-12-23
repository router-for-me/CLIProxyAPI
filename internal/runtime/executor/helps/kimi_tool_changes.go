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
	if doc == nil || doc.Len() == 0 || provider != "kimi" {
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
				if role != "system" {
					break
				}
				if def, ok := util.ClaudeInlineToolAdditionDefinition(block); ok {
					changes = append(changes, kimiToolChange{name: def.Get("name").String(), definition: def.Raw})
				} else if block.Get("tool.type").String() == "tool_reference" {
					changes = append(changes, kimiToolChange{name: block.Get("tool.name").String()})
				}
			case "tool_removal":
				// Other reference types, such as an MCP server's tool, name a different tool.
				if role == "system" && block.Get("tool.type").String() == "tool_reference" {
					changes = append(changes, kimiToolChange{name: block.Get("tool.name").String(), remove: true})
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
					if merged := append(left, parts...); len(merged) > 0 {
						edits[previous] = merged
					}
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

// kimiToolChange is one inline tool change. An addition without a definition
// restores the tool's latest known definition.
type kimiToolChange struct {
	name       string
	definition string
	remove     bool
}

// kimiMessageParts returns content as raw blocks: an empty slice for
// empty content, and nil for content that cannot be merged.
func kimiMessageParts(content ojson.Result) []string {
	parts := []string{}
	switch {
	case content.Type == ojson.String:
		if content.String() != "" {
			parts = append(parts, `{"type":"text","text":`+content.Raw+`}`)
		}
	case content.IsArray():
		content.ForEach(func(_, block ojson.Result) bool {
			parts = append(parts, block.Raw)
			return true
		})
	default:
		return nil
	}
	return parts
}

// applyKimiToolChanges replays inline changes over top-level tools in
// conversation order: a definition replaces its name in place or appends, a
// removal drops it, and a reference re-adds its latest definition.
func applyKimiToolChanges(doc *ojson.Doc, changes []kimiToolChange) error {
	if len(changes) == 0 {
		return nil
	}
	tools := doc.Get("tools")
	if tools.Exists() && !tools.IsArray() {
		return nil
	}
	var names, entries []string
	known := make(map[string]string)
	tools.ForEach(func(_, tool ojson.Result) bool {
		name := tool.Get("name").String()
		names = append(names, name)
		entries = append(entries, tool.Raw)
		known[name] = tool.Raw
		return true
	})
	changed := false
	for _, change := range changes {
		if change.name == "" {
			continue
		}
		index := slices.Index(names, change.name)
		if change.definition != "" {
			known[change.name] = change.definition
		} else if !change.remove {
			if index >= 0 || known[change.name] == "" {
				continue
			}
			change.definition = known[change.name]
		}
		switch {
		case change.remove && index >= 0:
			names = slices.Delete(names, index, index+1)
			entries = slices.Delete(entries, index, index+1)
		case change.remove:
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
		// Kimi rejects a forced tool_choice without tools.
		for _, path := range []string{"tools", "tool_choice"} {
			if err := util.DeleteJSONDocIfExists(doc, path); err != nil {
				return fmt.Errorf("remove Kimi %s: %w", path, err)
			}
		}
		return nil
	}
	if err := doc.SetRawBytes("tools", JoinRawJSONStrings(entries)); err != nil {
		return fmt.Errorf("apply Kimi tool changes: %w", err)
	}
	// Downgrade a choice forcing a removed tool, keeping its other settings.
	choice := doc.Get("tool_choice")
	if choice.Get("type").String() == "tool" && !slices.Contains(names, choice.Get("name").String()) {
		if err := doc.Set("tool_choice.type", "auto"); err != nil {
			return fmt.Errorf("downgrade Kimi tool choice: %w", err)
		}
		if err := util.DeleteJSONDocIfExists(doc, "tool_choice.name"); err != nil {
			return fmt.Errorf("remove Kimi tool choice name: %w", err)
		}
	}
	return nil
}
