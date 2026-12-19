// Package util provides utility functions for the CLI Proxy API server.
package util

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// jsonSchemaAnnotationKeywords are JSON Schema annotation keywords that carry
// no validation constraints on their own.
var jsonSchemaAnnotationKeywords = map[string]struct{}{
	"title":       {},
	"description": {},
	"$comment":    {},
	"deprecated":  {},
	"readOnly":    {},
	"writeOnly":   {},
	"default":     {},
	"example":     {},
	"examples":    {},
}

// jsonSchemaSingleSubschemaKeywords are JSON Schema keywords whose object value
// is a single subschema.
var jsonSchemaSingleSubschemaKeywords = map[string]struct{}{
	"items":                 {},
	"additionalItems":       {},
	"additionalProperties":  {},
	"unevaluatedItems":      {},
	"unevaluatedProperties": {},
	"contains":              {},
	"propertyNames":         {},
	"contentSchema":         {},
	"if":                    {},
	"then":                  {},
	"else":                  {},
}

// maxDanglingRefCleanupPasses bounds convergence passes when removing a
// combinator branch shifts array indices referenced by another local pointer.
const maxDanglingRefCleanupPasses = 8

type jsonSchemaResource struct {
	root    ojson.Result
	anchors map[string]struct{}
}

// StripDanglingJSONSchemaRefs removes unresolvable local fragment $ref pointers
// (such as #/$defs/__schema0 when $defs is empty), drops combinator branches
// (oneOf/anyOf/allOf/not) that become empty as a result, and prunes empty
// $defs/definitions containers left behind.
//
// All mutations are applied through a single *ojson.Doc and serialized once at
// exit. Valid schemas — including those with valid local $ref/$defs, $anchor,
// $dynamicAnchor, $id resource scoping, JSON Pointer escapes (~0/~1/%XX),
// recursive refs, and external URI refs — are returned byte-for-byte untouched.
func StripDanglingJSONSchemaRefs(raw string) string {
	if raw == "" || !strings.Contains(raw, `"$ref"`) {
		return raw
	}

	root := ojson.Parse(raw)
	if !root.IsObject() {
		return raw
	}

	var doc *ojson.Doc
	current := root
	for pass := 0; pass < maxDanglingRefCleanupPasses; pass++ {
		resource := newJSONSchemaResource(current)
		deletes, _ := planDanglingRefDeletes(current, "", resource, true)
		if len(deletes) == 0 {
			break
		}
		if doc == nil {
			doc = ojson.NewDocString(raw)
		}
		applied := false
		for _, path := range deletes {
			if path == "" {
				continue
			}
			if doc.Delete(path) == nil {
				applied = true
			}
		}
		if !applied {
			break
		}
		current = doc.Get("@this")
		if !current.IsObject() {
			break
		}
	}

	if doc == nil {
		return raw
	}

	if current.IsObject() {
		var emptyDefs []string
		collectEmptyJSONSchemaDefPaths(current, "", &emptyDefs)
		for _, path := range emptyDefs {
			_ = doc.Delete(path)
		}
	}

	return doc.String()
}

func newJSONSchemaResource(root ojson.Result) *jsonSchemaResource {
	anchors := make(map[string]struct{})
	collectJSONSchemaResourceAnchors(root, anchors, true)
	return &jsonSchemaResource{
		root:    root,
		anchors: anchors,
	}
}

func hasEmbeddedResourceID(node ojson.Result) bool {
	for _, idKey := range []string{"$id", "id"} {
		if idVal, ok := lookupObjectMember(node, idKey); ok && idVal.Type == ojson.String {
			if idVal.Str != "" && !strings.HasPrefix(idVal.Str, "#") {
				return true
			}
		}
	}
	return false
}

// collectJSONSchemaResourceAnchors gathers $anchor, $dynamicAnchor, and Draft-07
// fragment $id/#anchor declarations belonging to the current schema resource,
// stopping at nested subschemas that establish their own $id resource scope.
func collectJSONSchemaResourceAnchors(node ojson.Result, anchors map[string]struct{}, isResourceRoot bool) {
	if !node.IsObject() {
		return
	}
	if !isResourceRoot && hasEmbeddedResourceID(node) {
		return
	}

	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		switch key {
		case "$anchor", "$dynamicAnchor":
			if val.Type == ojson.String && val.Str != "" {
				anchors[val.Str] = struct{}{}
			}
			return true
		case "$id", "id":
			if val.Type == ojson.String && strings.HasPrefix(val.Str, "#") && len(val.Str) > 1 {
				anchors[val.Str[1:]] = struct{}{}
			}
			return true
		}
		if isLiteralValueKeyword(key) {
			return true
		}
		switch key {
		case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
			if val.IsObject() {
				val.ForEach(func(_, child ojson.Result) bool {
					if child.IsObject() {
						collectJSONSchemaResourceAnchors(child, anchors, false)
					}
					return true
				})
			}
		case "oneOf", "anyOf", "allOf", "prefixItems":
			if val.IsArray() {
				val.ForEach(func(_, elem ojson.Result) bool {
					if elem.IsObject() {
						collectJSONSchemaResourceAnchors(elem, anchors, false)
					}
					return true
				})
			}
		case "not":
			if val.IsObject() {
				collectJSONSchemaResourceAnchors(val, anchors, false)
			}
		case "items":
			if val.IsObject() {
				collectJSONSchemaResourceAnchors(val, anchors, false)
			} else if val.IsArray() {
				val.ForEach(func(_, elem ojson.Result) bool {
					if elem.IsObject() {
						collectJSONSchemaResourceAnchors(elem, anchors, false)
					}
					return true
				})
			}
		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				collectJSONSchemaResourceAnchors(val, anchors, false)
			}
		}
		return true
	})
}

// planDanglingRefDeletes computes an ordered list of ojson.Doc delete paths for
// one cleanup pass. Edits inside kept array elements are emitted before any
// element deletions on that array, and array element deletions are emitted in
// descending index order so every path stays index-valid when applied.
func planDanglingRefDeletes(node ojson.Result, path string, resource *jsonSchemaResource, isResourceRoot bool) (deletes []string, becameEmpty bool) {
	if !node.IsObject() {
		return nil, false
	}
	activeResource := resource
	if !isResourceRoot && hasEmbeddedResourceID(node) {
		activeResource = newJSONSchemaResource(node)
	}

	deletedKeys := make(map[string]struct{})
	lostConstraint := false

	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		if isLiteralValueKeyword(key) {
			return true
		}
		childPath := joinPath(path, ojson.Escape(key))

		switch key {
		case "$ref":
			if val.Type == ojson.String && isLocalRefDangling(val.Str, activeResource) {
				deletes = append(deletes, childPath)
				deletedKeys[key] = struct{}{}
				lostConstraint = true
			}

		case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
			if !val.IsObject() {
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if !child.IsObject() {
					return true // array dependencies or boolean schemas are not object subschemas
				}
				entryPath := joinPath(childPath, ojson.Escape(nameRes.Str))
				childDeletes, _ := planDanglingRefDeletes(child, entryPath, activeResource, false)
				deletes = append(deletes, childDeletes...)
				return true
			})

		case "oneOf", "anyOf", "allOf":
			if !val.IsArray() {
				return true
			}
			elems := val.Array()
			var keptDeletes []string
			var dropIndices []int
			for idx, elem := range elems {
				if !elem.IsObject() {
					continue
				}
				elemPath := joinPath(childPath, strconv.Itoa(idx))
				elemDeletes, elemEmpty := planDanglingRefDeletes(elem, elemPath, activeResource, false)
				if elemEmpty {
					dropIndices = append(dropIndices, idx)
					continue
				}
				keptDeletes = append(keptDeletes, elemDeletes...)
			}
			if len(dropIndices) == len(elems) && len(elems) > 0 {
				deletes = append(deletes, childPath)
				deletedKeys[key] = struct{}{}
				lostConstraint = true
			} else {
				deletes = append(deletes, keptDeletes...)
				for i := len(dropIndices) - 1; i >= 0; i-- {
					deletes = append(deletes, joinPath(childPath, strconv.Itoa(dropIndices[i])))
				}
			}

		case "not":
			if !val.IsObject() {
				return true
			}
			childDeletes, childEmpty := planDanglingRefDeletes(val, childPath, activeResource, false)
			if childEmpty {
				deletes = append(deletes, childPath)
				deletedKeys[key] = struct{}{}
				lostConstraint = true
			} else {
				deletes = append(deletes, childDeletes...)
			}

		case "prefixItems":
			if !val.IsArray() {
				return true
			}
			for idx, elem := range val.Array() {
				if !elem.IsObject() {
					continue
				}
				elemPath := joinPath(childPath, strconv.Itoa(idx))
				elemDeletes, _ := planDanglingRefDeletes(elem, elemPath, activeResource, false)
				deletes = append(deletes, elemDeletes...)
			}

		case "items":
			if val.IsObject() {
				childDeletes, _ := planDanglingRefDeletes(val, childPath, activeResource, false)
				deletes = append(deletes, childDeletes...)
			} else if val.IsArray() {
				for idx, elem := range val.Array() {
					if !elem.IsObject() {
						continue
					}
					elemPath := joinPath(childPath, strconv.Itoa(idx))
					elemDeletes, _ := planDanglingRefDeletes(elem, elemPath, activeResource, false)
					deletes = append(deletes, elemDeletes...)
				}
			}

		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				childDeletes, _ := planDanglingRefDeletes(val, childPath, activeResource, false)
				deletes = append(deletes, childDeletes...)
			}
		}
		return true
	})

	return deletes, lostConstraint && isRemainingSchemaEmptyOrAnnotationOnly(node, deletedKeys)
}

func isRemainingSchemaEmptyOrAnnotationOnly(node ojson.Result, deletedKeys map[string]struct{}) bool {
	emptyOrAnnotationOnly := true
	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		if _, deleted := deletedKeys[key]; deleted {
			return true
		}
		if _, isAnnotation := jsonSchemaAnnotationKeywords[key]; isAnnotation {
			return true
		}
		if (key == "$defs" || key == "definitions") && val.IsObject() && isEmptyJSONObject(val) {
			return true
		}
		emptyOrAnnotationOnly = false
		return false
	})
	return emptyOrAnnotationOnly
}

func isEmptyJSONObject(obj ojson.Result) bool {
	if !obj.IsObject() {
		return false
	}
	empty := true
	obj.ForEach(func(_, _ ojson.Result) bool {
		empty = false
		return false
	})
	return empty
}

func collectEmptyJSONSchemaDefPaths(node ojson.Result, path string, paths *[]string) {
	if !node.IsObject() {
		return
	}
	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		if isLiteralValueKeyword(key) {
			return true
		}
		childPath := joinPath(path, ojson.Escape(key))
		switch key {
		case "$defs", "definitions":
			if !val.IsObject() {
				return true
			}
			if isEmptyJSONObject(val) {
				*paths = append(*paths, childPath)
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if child.IsObject() {
					collectEmptyJSONSchemaDefPaths(child, joinPath(childPath, ojson.Escape(nameRes.Str)), paths)
				}
				return true
			})
		case "properties", "patternProperties", "dependentSchemas", "dependencies":
			if !val.IsObject() {
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if child.IsObject() {
					collectEmptyJSONSchemaDefPaths(child, joinPath(childPath, ojson.Escape(nameRes.Str)), paths)
				}
				return true
			})
		case "oneOf", "anyOf", "allOf", "prefixItems":
			if !val.IsArray() {
				return true
			}
			for idx, elem := range val.Array() {
				if elem.IsObject() {
					collectEmptyJSONSchemaDefPaths(elem, joinPath(childPath, strconv.Itoa(idx)), paths)
				}
			}
		case "not":
			if val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, paths)
			}
		case "items":
			if val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, paths)
			} else if val.IsArray() {
				for idx, elem := range val.Array() {
					if elem.IsObject() {
						collectEmptyJSONSchemaDefPaths(elem, joinPath(childPath, strconv.Itoa(idx)), paths)
					}
				}
			}
		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, paths)
			}
		}
		return true
	})
}

func isLocalRefDangling(ref string, resource *jsonSchemaResource) bool {
	if !strings.HasPrefix(ref, "#") {
		return false
	}
	if ref == "#" {
		return false
	}

	rawFragment := ref[1:]
	decodedFragment, errUnescape := url.PathUnescape(rawFragment)

	// Per RFC 6901 Section 6 (URI Fragment Identifier Representation), percent-decode
	// the entire URI fragment before splitting JSON Pointer tokens.
	if errUnescape == nil && strings.HasPrefix(decodedFragment, "/") {
		if resolveJSONPointerOnResult(resource.root, strings.Split(decodedFragment[1:], "/"), false) {
			return false
		}
		if strings.HasPrefix(rawFragment, "/") && resolveJSONPointerOnResult(resource.root, strings.Split(rawFragment[1:], "/"), true) {
			return false
		}
		return true
	}

	if strings.HasPrefix(rawFragment, "/") {
		return !resolveJSONPointerOnResult(resource.root, strings.Split(rawFragment[1:], "/"), true)
	}

	// Plain-name fragment (#anchor / #$dynamicAnchor)
	if errUnescape == nil {
		if _, ok := resource.anchors[decodedFragment]; ok {
			return false
		}
	}
	_, ok := resource.anchors[rawFragment]
	return !ok
}

func resolveJSONPointerOnResult(current ojson.Result, parts []string, allowSegmentFallback bool) bool {
	if len(parts) == 0 {
		return true
	}
	rawPart := parts[0]
	rest := parts[1:]

	primary := unescapeJSONPointerToken(rawPart)
	var fallback string
	hasFallback := false
	if allowSegmentFallback {
		if unescaped, err := url.PathUnescape(rawPart); err == nil && unescaped != rawPart {
			alt := unescapeJSONPointerToken(unescaped)
			if alt != primary {
				fallback = primary
				primary = alt
				hasFallback = true
			}
		}
	}

	if current.IsObject() {
		if next, ok := lookupObjectMember(current, primary); ok && resolveJSONPointerOnResult(next, rest, allowSegmentFallback) {
			return true
		}
		if hasFallback {
			if next, ok := lookupObjectMember(current, fallback); ok && resolveJSONPointerOnResult(next, rest, allowSegmentFallback) {
				return true
			}
		}
		return false
	}
	if current.IsArray() {
		index, err := strconv.Atoi(primary)
		if err != nil || index < 0 {
			return false
		}
		arr := current.Array()
		if index >= len(arr) {
			return false
		}
		return resolveJSONPointerOnResult(arr[index], rest, allowSegmentFallback)
	}
	return false
}

func lookupObjectMember(obj ojson.Result, targetKey string) (ojson.Result, bool) {
	var found ojson.Result
	ok := false
	obj.ForEach(func(k, v ojson.Result) bool {
		if k.Str == targetKey {
			found = v
			ok = true
			return false
		}
		return true
	})
	return found, ok
}

func unescapeJSONPointerToken(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
}
