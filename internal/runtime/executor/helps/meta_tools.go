package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// InlineMetaToolRefsDoc breaks local reference cycles in simple function schemas.
func InlineMetaToolRefsDoc(doc *ojson.Doc) error {
	if doc == nil {
		return nil
	}
	var paths []string
	var collect func(ojson.Result, string)
	collect = func(tools ojson.Result, prefix string) {
		for i, tool := range tools.Array() {
			switch tool.Get("type").String() {
			case "namespace":
				collect(tool.Get("tools"), fmt.Sprintf("%s.%d.tools", prefix, i))
			case "function":
				params := tool.Get("parameters")
				if strings.Contains(params.Raw, `"$ref"`) && !hasMetaSchemaResources(params, true) {
					paths = append(paths, fmt.Sprintf("%s.%d.parameters", prefix, i))
				}
			}
		}
	}
	collect(doc.Get("tools"), "tools")
	for _, path := range paths {
		raw := doc.Get(path).Raw
		inlined := util.InlineLocalRefs(raw)
		if inlined == raw {
			continue
		}
		if err := doc.SetRaw(path, inlined); err != nil {
			return fmt.Errorf("inline %s: %w", path, err)
		}
		if !strings.Contains(inlined, `"$ref"`) {
			for _, key := range []string{".$defs", ".definitions"} {
				if err := doc.Delete(path + key); err != nil {
					return fmt.Errorf("remove %s%s: %w", path, key, err)
				}
			}
		}
	}
	return nil
}

// Skip the whole tool rather than duplicating identifiers or changing reference scope.
// A root $id alone does not introduce a nested resource.
func hasMetaSchemaResources(node ojson.Result, root bool) bool {
	found := false
	node.ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "$id":
			found = !root && value.Type == ojson.String
		case "$anchor", "$dynamicAnchor", "$recursiveAnchor", "$dynamicRef", "$recursiveRef":
			found = true
		case "$ref":
			found = value.Type == ojson.String && !strings.HasPrefix(value.String(), "#/")
		}
		if !found && (value.IsObject() || value.IsArray()) {
			found = hasMetaSchemaResources(value, false)
		}
		return !found
	})
	return found
}

// SanitizeMetaWebSearchTools strips unsupported fields from web_search tool definitions
// for Meta Muse upstreams. Specifically, Meta rejects search_content_types when tool type
// is "web_search" (it is only accepted on "web_search_preview" tools).
func SanitizeMetaWebSearchTools(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	doc := ojson.NewDoc(body)
	if !SanitizeMetaWebSearchToolsDoc(doc) {
		return body
	}
	return doc.Bytes()
}

// SanitizeMetaWebSearchToolsDoc strips unsupported fields from web_search tool definitions
// in place on doc for Meta Muse upstreams.
func SanitizeMetaWebSearchToolsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	tools := doc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	var pathsToDelete []string
	tools.ForEach(func(index, tool ojson.Result) bool {
		if tool.Get("type").String() == "web_search" && tool.Get("search_content_types").Exists() {
			pathsToDelete = append(pathsToDelete, fmt.Sprintf("tools.%d.search_content_types", index.Int()))
		}
		if tool.Get("type").String() == "namespace" {
			subtools := tool.Get("tools")
			if subtools.Exists() && subtools.IsArray() {
				subtools.ForEach(func(subIndex, subtool ojson.Result) bool {
					if subtool.Get("type").String() == "web_search" && subtool.Get("search_content_types").Exists() {
						pathsToDelete = append(pathsToDelete, fmt.Sprintf("tools.%d.tools.%d.search_content_types", index.Int(), subIndex.Int()))
					}
					return true
				})
			}
		}
		return true
	})
	if len(pathsToDelete) == 0 {
		return false
	}
	modified := false
	for _, p := range pathsToDelete {
		if errDel := doc.Delete(p); errDel == nil {
			modified = true
		}
	}
	return modified
}
