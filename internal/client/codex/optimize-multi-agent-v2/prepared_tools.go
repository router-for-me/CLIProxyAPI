package multiagentv2

import (
	"context"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

const originalCodexToolDefinitionsContextKey = "codex_multi_agent_v2_original_tools"

type preparedCodexToolDefinition struct {
	path     string
	original string
	prepared any
}

type preparedCodexToolDefinitions struct {
	changed   []preparedCodexToolDefinition
	unchanged []preparedCodexToolDefinition
}

func preparedCodexToolsContext(ctx context.Context) *gin.Context {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value("gin").(*gin.Context)
	return c
}

func clearPreparedCodexToolDefinitions(ctx context.Context) {
	if c := preparedCodexToolsContext(ctx); c != nil {
		// A WebSocket Gin context is reused across turns. Never reuse a prior
		// turn's definitions when its successor omits tools or disables preparation.
		c.Set(originalCodexToolDefinitionsContextKey, preparedCodexToolDefinitions{})
	}
}

func capturePreparedCodexToolDefinitions(doc *ojson.Doc, ctx context.Context, paths []string) []preparedCodexToolDefinition {
	if preparedCodexToolsContext(ctx) == nil {
		return nil
	}
	originals := make([]preparedCodexToolDefinition, 0, len(paths))
	for _, path := range paths {
		if preparedCodexToolNamespace(doc, path) != codexCollaborationNamespace {
			continue
		}
		originals = append(originals, preparedCodexToolDefinition{path: path, original: strings.Clone(doc.Get(path).Raw)})
	}
	return originals
}

func preparedCodexToolNamespace(doc *ojson.Doc, path string) string {
	var namespace string
	for {
		separator := strings.LastIndex(path, ".tools.")
		if separator < 0 {
			return namespace
		}
		path = path[:separator]
		parent := doc.Get(path)
		if parent.Get("type").String() != "namespace" {
			continue
		}
		name := parent.Get("name").String()
		if namespace == "" {
			namespace = name
		} else {
			namespace = name + "." + namespace
		}
	}
}

func rememberPreparedCodexToolDefinitions(doc *ojson.Doc, ctx context.Context, originals []preparedCodexToolDefinition) {
	c := preparedCodexToolsContext(ctx)
	if c == nil {
		return
	}
	var definitions preparedCodexToolDefinitions
	for _, original := range originals {
		prepared := doc.Get(original.path).Raw
		if json.Unmarshal([]byte(prepared), &original.prepared) != nil {
			continue
		}
		if prepared == original.original {
			// Unchanged declarations can become indistinguishable from prepared
			// ones after an interceptor removes or shifts a tool.
			original.original = ""
			definitions.unchanged = append(definitions.unchanged, original)
		} else {
			definitions.changed = append(definitions.changed, original)
		}
	}
	c.Set(originalCodexToolDefinitionsContextKey, definitions)
}

// HasPreparedCodexMultiAgentV2Tools avoids parsing payloads when the boundary did
// not change any declarations, including when optimization is disabled.
func HasPreparedCodexMultiAgentV2Tools(ctx context.Context) bool {
	c := preparedCodexToolsContext(ctx)
	if c == nil {
		return false
	}
	value, _ := c.Get(originalCodexToolDefinitionsContextKey)
	definitions, _ := value.(preparedCodexToolDefinitions)
	return len(definitions.changed) != 0
}

// RestorePreparedCodexMultiAgentV2ToolsDoc restores declarations changed by the
// Responses boundary for upstreams that validate native reserved tool schemas.
// Prefer the original position, or a unique matching declaration after history
// expansion. Do not annotate unchanged duplicates or unrelated namespaces.
// Call before payload configuration so explicit user rules remain authoritative.
func RestorePreparedCodexMultiAgentV2ToolsDoc(doc *ojson.Doc, ctx context.Context) bool {
	c := preparedCodexToolsContext(ctx)
	if doc == nil || c == nil {
		return false
	}
	value, _ := c.Get(originalCodexToolDefinitionsContextKey)
	definitions, _ := value.(preparedCodexToolDefinitions)
	if len(definitions.changed) == 0 {
		return false
	}
	currentTools := make(map[string]any)
	for _, path := range codexCollaborationMessageToolPathsDoc(doc) {
		if preparedCodexToolNamespace(doc, path) != codexCollaborationNamespace {
			continue
		}
		var current any
		if json.Unmarshal([]byte(doc.Get(path).Raw), &current) != nil {
			continue
		}
		currentTools[path] = current
	}
	changed := false
	for _, original := range definitions.changed {
		hasUnchangedMatch, unchangedPositionsIntact := false, true
		for _, unchanged := range definitions.unchanged {
			if !reflect.DeepEqual(unchanged.prepared, original.prepared) {
				continue
			}
			hasUnchangedMatch = true
			if current, exists := currentTools[unchanged.path]; !exists || !reflect.DeepEqual(current, unchanged.prepared) {
				unchangedPositionsIntact = false
				break
			}
		}
		if !unchangedPositionsIntact {
			// A shifted unchanged copy can occupy the changed tool's old path.
			continue
		}
		path := ""
		if current, exists := currentTools[original.path]; exists && reflect.DeepEqual(current, original.prepared) {
			path = original.path
		} else if !hasUnchangedMatch {
			// Value equality alone cannot distinguish an unchanged declaration
			// from a removed original, even if only one candidate survives.
			for candidate, current := range currentTools {
				if !reflect.DeepEqual(current, original.prepared) {
					continue
				}
				if path != "" {
					// A duplicate is ambiguous after positions change. Leave it alone.
					path = ""
					break
				}
				path = candidate
			}
		}
		if path != "" {
			if errSet := doc.SetRaw(path, original.original); errSet == nil {
				changed = true
				delete(currentTools, path)
			}
		}
	}
	return changed
}
