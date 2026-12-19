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
const maxDanglingRefCleanupPasses = 16

type jsonSchemaResource struct {
	root          ojson.Result
	docPath       string
	baseURI       string
	anchors       map[string]struct{}
	allowLegacyID bool
}

type refPointerRewrite struct {
	docPath string
	newRef  string // empty means delete docPath
}

type referencedCompactionPlan struct {
	rewrites    []refPointerRewrite
	keptDeletes []string
	dropDeletes []string // descending index order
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
	doc := ojson.NewDocString(raw)
	if !StripDanglingJSONSchemaRefsDoc(doc, "") {
		return raw
	}
	return doc.String()
}

// StripDanglingJSONSchemaRefsDoc performs dangling local $ref cleanup in place
// on doc at basePath (or the document root when basePath is empty). It returns
// true if any edit was applied to doc, leaving valid schemas untouched.
func StripDanglingJSONSchemaRefsDoc(doc *ojson.Doc, basePath string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	current := schemaNodeAtPathDoc(doc, basePath)
	if !current.IsObject() || !strings.Contains(current.Raw, `"$ref"`) {
		return false
	}

	allowLegacyID := usesLegacyDraftIDKeyword(current)
	modified := false

	for pass := 0; pass < maxDanglingRefCleanupPasses; pass++ {
		resource := newJSONSchemaResource(current, basePath, "", allowLegacyID)
		var refCompact *referencedCompactionPlan
		deletes, _ := planDanglingRefDeletes(current, basePath, "", resource, true, pass+1 < maxDanglingRefCleanupPasses, &refCompact)

		if refCompact != nil {
			applied := false
			for _, rw := range refCompact.rewrites {
				if rw.docPath == "" {
					continue
				}
				if rw.newRef == "" {
					if doc.Delete(rw.docPath) == nil {
						applied = true
					}
				} else {
					if doc.Set(rw.docPath, rw.newRef) == nil {
						applied = true
					}
				}
			}
			for _, p := range refCompact.keptDeletes {
				if p != "" && doc.Delete(p) == nil {
					applied = true
				}
			}
			for _, p := range refCompact.dropDeletes {
				if p != "" && doc.Delete(p) == nil {
					applied = true
				}
			}
			if !applied {
				break
			}
			modified = true
			current = schemaNodeAtPathDoc(doc, basePath)
			if !current.IsObject() {
				break
			}
			continue
		}

		if len(deletes) == 0 {
			break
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
		modified = true
		current = schemaNodeAtPathDoc(doc, basePath)
		if !current.IsObject() {
			break
		}
	}

	if !modified {
		return false
	}

	if current.IsObject() {
		resource := newJSONSchemaResource(current, basePath, "", allowLegacyID)
		var emptyDefs []string
		collectEmptyJSONSchemaDefPaths(current, basePath, "", resource, true, &emptyDefs)
		for _, path := range emptyDefs {
			_ = doc.Delete(path)
		}
	}

	return true
}

func schemaNodeAtPathDoc(doc *ojson.Doc, basePath string) ojson.Result {
	if basePath == "" {
		return doc.Get("@this")
	}
	return doc.Get(basePath)
}

func usesLegacyDraftIDKeyword(root ojson.Result) bool {
	schemaURI, ok := lookupObjectMember(root, "$schema")
	if !ok || schemaURI.Type != ojson.String {
		return false
	}
	lower := strings.ToLower(schemaURI.Str)
	return strings.Contains(lower, "draft-04") || strings.Contains(lower, "draft-03")
}

func rawSchemaIDValue(node ojson.Result, allowLegacyID bool) string {
	if idVal, ok := lookupObjectMember(node, "$id"); ok && idVal.Type == ojson.String && idVal.Str != "" {
		return idVal.Str
	}
	if allowLegacyID {
		if idVal, ok := lookupObjectMember(node, "id"); ok && idVal.Type == ojson.String && idVal.Str != "" {
			return idVal.Str
		}
	}
	return ""
}

// resolveResourceIdentifier classifies a subschema's $id (or Draft-03/04 id)
// relative to parentBaseURI. An identifier whose resolved base URI matches
// parentBaseURI (e.g. "#Text" or "https://example.com/schema#Text" inside a
// root with "$id": "https://example.com/schema") defines a same-document anchor
// rather than starting a separate schema resource.
func resolveResourceIdentifier(node ojson.Result, parentBaseURI string, allowLegacyID bool) (resolvedBaseURI, fragmentAnchor string, isNewResource bool) {
	rawID := rawSchemaIDValue(node, allowLegacyID)
	if rawID == "" {
		return parentBaseURI, "", false
	}
	if strings.HasPrefix(rawID, "#") {
		frag := rawID[1:]
		if frag != "" && !strings.HasPrefix(frag, "/") {
			return parentBaseURI, frag, false
		}
		return parentBaseURI, "", false
	}

	uriPart, fragPart, _ := strings.Cut(rawID, "#")
	resolved := uriPart
	if parentBaseURI != "" {
		if baseURL, errBase := url.Parse(parentBaseURI); errBase == nil {
			if refURL, errRef := url.Parse(uriPart); errRef == nil {
				merged := baseURL.ResolveReference(refURL)
				merged.Fragment = ""
				resolved = merged.String()
			}
		}
	}
	if fragPart != "" && !strings.HasPrefix(fragPart, "/") {
		fragmentAnchor = fragPart
	}
	if parentBaseURI != "" && resolved == parentBaseURI {
		return parentBaseURI, fragmentAnchor, false
	}
	return resolved, fragmentAnchor, true
}

func newJSONSchemaResource(root ojson.Result, docPath, parentBaseURI string, allowLegacyID bool) *jsonSchemaResource {
	baseURI, rootAnchor, _ := resolveResourceIdentifier(root, parentBaseURI, allowLegacyID)
	anchors := make(map[string]struct{})
	if rootAnchor != "" {
		anchors[rootAnchor] = struct{}{}
	}
	collectJSONSchemaResourceAnchors(root, baseURI, anchors, true, allowLegacyID)
	return &jsonSchemaResource{
		root:          root,
		docPath:       docPath,
		baseURI:       baseURI,
		anchors:       anchors,
		allowLegacyID: allowLegacyID,
	}
}

func hasEmbeddedResourceID(node ojson.Result, parentBaseURI string, allowLegacyID bool) bool {
	_, _, isNew := resolveResourceIdentifier(node, parentBaseURI, allowLegacyID)
	return isNew
}

// collectJSONSchemaResourceAnchors gathers $anchor, $dynamicAnchor, and Draft-07
// same-document $id/#anchor (including absolute base-matching URI#anchor)
// declarations belonging to the current schema resource, stopping at nested
// subschemas that establish their own resource scope.
func collectJSONSchemaResourceAnchors(node ojson.Result, baseURI string, anchors map[string]struct{}, isResourceRoot, allowLegacyID bool) {
	if !node.IsObject() {
		return
	}
	if !isResourceRoot {
		_, fragAnchor, isNew := resolveResourceIdentifier(node, baseURI, allowLegacyID)
		if isNew {
			return
		}
		if fragAnchor != "" {
			anchors[fragAnchor] = struct{}{}
		}
	}

	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		switch key {
		case "$anchor", "$dynamicAnchor":
			if val.Type == ojson.String && val.Str != "" {
				anchors[val.Str] = struct{}{}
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
						collectJSONSchemaResourceAnchors(child, baseURI, anchors, false, allowLegacyID)
					}
					return true
				})
			}
		case "oneOf", "anyOf", "allOf", "prefixItems":
			if val.IsArray() {
				val.ForEach(func(_, elem ojson.Result) bool {
					if elem.IsObject() {
						collectJSONSchemaResourceAnchors(elem, baseURI, anchors, false, allowLegacyID)
					}
					return true
				})
			}
		case "not":
			if val.IsObject() {
				collectJSONSchemaResourceAnchors(val, baseURI, anchors, false, allowLegacyID)
			}
		case "items":
			if val.IsObject() {
				collectJSONSchemaResourceAnchors(val, baseURI, anchors, false, allowLegacyID)
			} else if val.IsArray() {
				val.ForEach(func(_, elem ojson.Result) bool {
					if elem.IsObject() {
						collectJSONSchemaResourceAnchors(elem, baseURI, anchors, false, allowLegacyID)
					}
					return true
				})
			}
		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				collectJSONSchemaResourceAnchors(val, baseURI, anchors, false, allowLegacyID)
			}
		}
		return true
	})
}

func appendJSONPointerSegment(basePointer, segment string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(segment, "~", "~0"), "/", "~1")
	return basePointer + "/" + escaped
}

// planDanglingRefDeletes computes an ordered list of ojson.Doc delete paths for
// one cleanup pass. If compacting a combinator array would shift indices referenced
// by another local JSON Pointer within the same resource, it populates refCompact
// so those pointers are rewritten atomically before the array elements are deleted.
func planDanglingRefDeletes(node ojson.Result, docPath, relPointer string, resource *jsonSchemaResource, isResourceRoot, hasNextPass bool, refCompact **referencedCompactionPlan) (deletes []string, becameEmpty bool) {
	if !node.IsObject() || *refCompact != nil {
		return nil, false
	}
	activeResource := resource
	activePointer := relPointer
	if !isResourceRoot && hasEmbeddedResourceID(node, resource.baseURI, resource.allowLegacyID) {
		activeResource = newJSONSchemaResource(node, docPath, resource.baseURI, resource.allowLegacyID)
		activePointer = ""
	}

	deletedKeys := make(map[string]struct{})
	lostConstraint := false

	node.ForEach(func(keyRes, val ojson.Result) bool {
		if *refCompact != nil {
			return false
		}
		key := keyRes.Str
		if isLiteralValueKeyword(key) {
			return true
		}
		childDocPath := joinPath(docPath, ojson.Escape(key))
		childPointer := appendJSONPointerSegment(activePointer, key)

		switch key {
		case "$ref":
			if val.Type == ojson.String && isLocalRefDangling(val.Str, activeResource) {
				deletes = append(deletes, childDocPath)
				deletedKeys[key] = struct{}{}
				lostConstraint = true
			}

		case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
			if !val.IsObject() {
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if *refCompact != nil {
					return false
				}
				if !child.IsObject() {
					return true // array dependencies or boolean schemas are not object subschemas
				}
				entryDocPath := joinPath(childDocPath, ojson.Escape(nameRes.Str))
				entryPointer := appendJSONPointerSegment(childPointer, nameRes.Str)
				childDeletes, _ := planDanglingRefDeletes(child, entryDocPath, entryPointer, activeResource, false, hasNextPass, refCompact)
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
			droppedSet := make(map[int]bool)
			for idx, elem := range elems {
				if *refCompact != nil {
					return false
				}
				if !elem.IsObject() {
					continue
				}
				idxStr := strconv.Itoa(idx)
				elemDocPath := joinPath(childDocPath, idxStr)
				elemPointer := childPointer + "/" + idxStr
				elemDeletes, elemEmpty := planDanglingRefDeletes(elem, elemDocPath, elemPointer, activeResource, false, hasNextPass, refCompact)
				if *refCompact != nil {
					return false
				}
				if elemEmpty {
					dropIndices = append(dropIndices, idx)
					droppedSet[idx] = true
					continue
				}
				keptDeletes = append(keptDeletes, elemDeletes...)
			}
			if len(dropIndices) == len(elems) && len(elems) > 0 {
				deletes = append(deletes, childDocPath)
				deletedKeys[key] = struct{}{}
				lostConstraint = true
			} else if len(dropIndices) > 0 {
				indexMap := make([]int, len(elems))
				nextIdx := 0
				for i := range elems {
					if droppedSet[i] {
						indexMap[i] = -1
						continue
					}
					indexMap[i] = nextIdx
					nextIdx++
				}
				rewrites := collectCombinatorPointerRewrites(activeResource, childPointer, indexMap, len(elems), hasNextPass)
				dropDeletes := make([]string, 0, len(dropIndices))
				for i := len(dropIndices) - 1; i >= 0; i-- {
					dropDeletes = append(dropDeletes, joinPath(childDocPath, strconv.Itoa(dropIndices[i])))
				}
				if len(rewrites) > 0 {
					*refCompact = &referencedCompactionPlan{
						rewrites:    rewrites,
						keptDeletes: keptDeletes,
						dropDeletes: dropDeletes,
					}
					return false
				}
				deletes = append(deletes, keptDeletes...)
				deletes = append(deletes, dropDeletes...)
			} else {
				deletes = append(deletes, keptDeletes...)
			}

		case "not":
			if !val.IsObject() {
				return true
			}
			childDeletes, childEmpty := planDanglingRefDeletes(val, childDocPath, childPointer, activeResource, false, hasNextPass, refCompact)
			if *refCompact != nil {
				return false
			}
			if childEmpty {
				deletes = append(deletes, childDocPath)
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
				if *refCompact != nil {
					return false
				}
				if !elem.IsObject() {
					continue
				}
				idxStr := strconv.Itoa(idx)
				elemDocPath := joinPath(childDocPath, idxStr)
				elemPointer := childPointer + "/" + idxStr
				elemDeletes, _ := planDanglingRefDeletes(elem, elemDocPath, elemPointer, activeResource, false, hasNextPass, refCompact)
				deletes = append(deletes, elemDeletes...)
			}

		case "items":
			if val.IsObject() {
				childDeletes, _ := planDanglingRefDeletes(val, childDocPath, childPointer, activeResource, false, hasNextPass, refCompact)
				deletes = append(deletes, childDeletes...)
			} else if val.IsArray() {
				for idx, elem := range val.Array() {
					if *refCompact != nil {
						return false
					}
					if !elem.IsObject() {
						continue
					}
					idxStr := strconv.Itoa(idx)
					elemDocPath := joinPath(childDocPath, idxStr)
					elemPointer := childPointer + "/" + idxStr
					elemDeletes, _ := planDanglingRefDeletes(elem, elemDocPath, elemPointer, activeResource, false, hasNextPass, refCompact)
					deletes = append(deletes, elemDeletes...)
				}
			}

		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				childDeletes, _ := planDanglingRefDeletes(val, childDocPath, childPointer, activeResource, false, hasNextPass, refCompact)
				deletes = append(deletes, childDeletes...)
			}
		}
		return true
	})

	if *refCompact != nil {
		return nil, false
	}
	return deletes, lostConstraint && isRemainingSchemaEmptyOrAnnotationOnly(node, deletedKeys)
}

// collectCombinatorPointerRewrites scans a schema resource for local JSON
// Pointer $refs targeting elements of combPointer and returns atomic rewrites
// preserving each kept element's target and invalidating dropped element refs.
func collectCombinatorPointerRewrites(resource *jsonSchemaResource, combPointer string, indexMap []int, origLen int, hasNextPass bool) []refPointerRewrite {
	prefix := combPointer + "/"
	var rewrites []refPointerRewrite
	var walk func(node ojson.Result, docPath string, isRoot bool)
	walk = func(node ojson.Result, docPath string, isRoot bool) {
		if !node.IsObject() {
			return
		}
		if !isRoot && hasEmbeddedResourceID(node, resource.baseURI, resource.allowLegacyID) {
			return
		}
		node.ForEach(func(keyRes, val ojson.Result) bool {
			key := keyRes.Str
			if isLiteralValueKeyword(key) {
				return true
			}
			childPath := joinPath(docPath, ojson.Escape(key))
			switch key {
			case "$ref":
				if val.Type != ojson.String {
					return true
				}
				if newRef, needsRewrite := rewriteCombinatorElementRef(val.Str, combPointer, prefix, indexMap, origLen, hasNextPass); needsRewrite {
					rewrites = append(rewrites, refPointerRewrite{docPath: childPath, newRef: newRef})
				}
			case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
				if val.IsObject() {
					val.ForEach(func(nameRes, child ojson.Result) bool {
						if child.IsObject() {
							walk(child, joinPath(childPath, ojson.Escape(nameRes.Str)), false)
						}
						return true
					})
				}
			case "oneOf", "anyOf", "allOf", "prefixItems":
				if val.IsArray() {
					for idx, elem := range val.Array() {
						if elem.IsObject() {
							walk(elem, joinPath(childPath, strconv.Itoa(idx)), false)
						}
					}
				}
			case "not":
				if val.IsObject() {
					walk(val, childPath, false)
				}
			case "items":
				if val.IsObject() {
					walk(val, childPath, false)
				} else if val.IsArray() {
					for idx, elem := range val.Array() {
						if elem.IsObject() {
							walk(elem, joinPath(childPath, strconv.Itoa(idx)), false)
						}
					}
				}
			default:
				if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
					walk(val, childPath, false)
				}
			}
			return true
		})
	}
	walk(resource.root, resource.docPath, true)
	return rewrites
}

func rewriteCombinatorElementRef(ref, combPointer, prefix string, indexMap []int, origLen int, hasNextPass bool) (string, bool) {
	if !strings.HasPrefix(ref, "#") || ref == "#" {
		return "", false
	}
	rawFragment := ref[1:]
	if strings.HasPrefix(rawFragment, prefix) {
		rest := rawFragment[len(prefix):]
		idxToken := rest
		suffix := ""
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			idxToken = rest[:slash]
			suffix = rest[slash:]
		}
		if oldIdx, err := strconv.Atoi(idxToken); err == nil && oldIdx >= 0 && oldIdx < len(indexMap) {
			newIdx := indexMap[oldIdx]
			if newIdx == oldIdx {
				return "", false
			}
			if newIdx < 0 {
				if hasNextPass {
					return "#" + combPointer + "/" + strconv.Itoa(origLen) + suffix, true
				}
				return "", true // delete directly when no further pass remains
			}
			return "#" + combPointer + "/" + strconv.Itoa(newIdx) + suffix, true
		}
	}

	decodedFragment, err := url.PathUnescape(rawFragment)
	if err != nil || !strings.HasPrefix(decodedFragment, prefix) {
		return "", false
	}
	rest := decodedFragment[len(prefix):]
	idxToken := rest
	suffix := ""
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		idxToken = rest[:slash]
		suffix = rest[slash:]
	}
	oldIdx, err := strconv.Atoi(idxToken)
	if err != nil || oldIdx < 0 || oldIdx >= len(indexMap) {
		return "", false
	}
	newIdx := indexMap[oldIdx]
	if newIdx == oldIdx {
		return "", false
	}
	if newIdx < 0 {
		if hasNextPass {
			return "#" + encodeJSONPointerFragment(combPointer+"/"+strconv.Itoa(origLen)+suffix), true
		}
		return "", true
	}
	return "#" + encodeJSONPointerFragment(combPointer+"/"+strconv.Itoa(newIdx)+suffix), true
}

func encodeJSONPointerFragment(pointer string) string {
	parts := strings.Split(pointer, "/")
	for i := 1; i < len(parts); i++ {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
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

func resourceHasRefTargetingPointer(resource *jsonSchemaResource, targetPointer string) bool {
	found := false
	var walk func(node ojson.Result, isRoot bool)
	walk = func(node ojson.Result, isRoot bool) {
		if found || !node.IsObject() {
			return
		}
		if !isRoot && hasEmbeddedResourceID(node, resource.baseURI, resource.allowLegacyID) {
			return
		}
		node.ForEach(func(keyRes, val ojson.Result) bool {
			if found {
				return false
			}
			key := keyRes.Str
			if isLiteralValueKeyword(key) {
				return true
			}
			switch key {
			case "$ref":
				if val.Type == ojson.String && strings.HasPrefix(val.Str, "#") {
					rawFrag := val.Str[1:]
					if rawFrag == targetPointer {
						found = true
						return false
					}
					if decoded, err := url.PathUnescape(rawFrag); err == nil && decoded == targetPointer {
						found = true
						return false
					}
				}
			case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions", "dependencies":
				if val.IsObject() {
					val.ForEach(func(_, child ojson.Result) bool {
						if child.IsObject() {
							walk(child, false)
						}
						return !found
					})
				}
			case "oneOf", "anyOf", "allOf", "prefixItems":
				if val.IsArray() {
					for _, elem := range val.Array() {
						if elem.IsObject() {
							walk(elem, false)
						}
						if found {
							break
						}
					}
				}
			case "not":
				if val.IsObject() {
					walk(val, false)
				}
			case "items":
				if val.IsObject() {
					walk(val, false)
				} else if val.IsArray() {
					for _, elem := range val.Array() {
						if elem.IsObject() {
							walk(elem, false)
						}
						if found {
							break
						}
					}
				}
			default:
				if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
					walk(val, false)
				}
			}
			return !found
		})
	}
	walk(resource.root, true)
	return found
}

func collectEmptyJSONSchemaDefPaths(node ojson.Result, path, relPointer string, resource *jsonSchemaResource, isResourceRoot bool, paths *[]string) {
	if !node.IsObject() {
		return
	}
	activeResource := resource
	activePointer := relPointer
	if !isResourceRoot && hasEmbeddedResourceID(node, resource.baseURI, resource.allowLegacyID) {
		activeResource = newJSONSchemaResource(node, path, resource.baseURI, resource.allowLegacyID)
		activePointer = ""
	}
	node.ForEach(func(keyRes, val ojson.Result) bool {
		key := keyRes.Str
		if isLiteralValueKeyword(key) {
			return true
		}
		childPath := joinPath(path, ojson.Escape(key))
		childPointer := appendJSONPointerSegment(activePointer, key)
		switch key {
		case "$defs", "definitions":
			if !val.IsObject() {
				return true
			}
			if isEmptyJSONObject(val) {
				if !resourceHasRefTargetingPointer(activeResource, childPointer) {
					*paths = append(*paths, childPath)
				}
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if child.IsObject() {
					collectEmptyJSONSchemaDefPaths(child, joinPath(childPath, ojson.Escape(nameRes.Str)), appendJSONPointerSegment(childPointer, nameRes.Str), activeResource, false, paths)
				}
				return true
			})
		case "properties", "patternProperties", "dependentSchemas", "dependencies":
			if !val.IsObject() {
				return true
			}
			val.ForEach(func(nameRes, child ojson.Result) bool {
				if child.IsObject() {
					collectEmptyJSONSchemaDefPaths(child, joinPath(childPath, ojson.Escape(nameRes.Str)), appendJSONPointerSegment(childPointer, nameRes.Str), activeResource, false, paths)
				}
				return true
			})
		case "oneOf", "anyOf", "allOf", "prefixItems":
			if !val.IsArray() {
				return true
			}
			for idx, elem := range val.Array() {
				if elem.IsObject() {
					idxStr := strconv.Itoa(idx)
					collectEmptyJSONSchemaDefPaths(elem, joinPath(childPath, idxStr), childPointer+"/"+idxStr, activeResource, false, paths)
				}
			}
		case "not":
			if val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, childPointer, activeResource, false, paths)
			}
		case "items":
			if val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, childPointer, activeResource, false, paths)
			} else if val.IsArray() {
				for idx, elem := range val.Array() {
					if elem.IsObject() {
						idxStr := strconv.Itoa(idx)
						collectEmptyJSONSchemaDefPaths(elem, joinPath(childPath, idxStr), childPointer+"/"+idxStr, activeResource, false, paths)
					}
				}
			}
		default:
			if _, isSingle := jsonSchemaSingleSubschemaKeywords[key]; isSingle && val.IsObject() {
				collectEmptyJSONSchemaDefPaths(val, childPath, childPointer, activeResource, false, paths)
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

// protoUppercaseSchemaTypes maps uppercase Google Protobuf Schema.Type enum
// string spellings to standard lowercase JSON Schema type names.
var protoUppercaseSchemaTypes = map[string]string{
	"STRING":  "string",
	"NUMBER":  "number",
	"INTEGER": "integer",
	"BOOLEAN": "boolean",
	"ARRAY":   "array",
	"OBJECT":  "object",
	"NULL":    "null",
}

// protoOnlySchemaKeywords are OpenAPI 3.0 / Google Protobuf Schema fields that
// are not standard JSON Schema Draft 2020-12 keywords.
var protoOnlySchemaKeywords = map[string]struct{}{
	"nullable":          {},
	"any_of":            {},
	"min_length":        {},
	"max_length":        {},
	"min_items":         {},
	"max_items":         {},
	"min_properties":    {},
	"max_properties":    {},
	"property_ordering": {},
}

// jsonSchemaOnlyKeywords are JSON Schema keywords unsupported by Google's
// Protobuf Schema message (FunctionDeclaration.parameters).
var jsonSchemaOnlyKeywords = map[string]struct{}{
	"$ref":                  {},
	"$defs":                 {},
	"definitions":           {},
	"oneOf":                 {},
	"allOf":                 {},
	"not":                   {},
	"additionalProperties":  {},
	"additionalItems":       {},
	"$schema":               {},
	"$id":                   {},
	"$anchor":               {},
	"$dynamicAnchor":        {},
	"const":                 {},
	"exclusiveMinimum":      {},
	"exclusiveMaximum":      {},
	"multipleOf":            {},
	"uniqueItems":           {},
	"contains":              {},
	"minContains":           {},
	"maxContains":           {},
	"dependentRequired":     {},
	"patternProperties":     {},
	"prefixItems":           {},
	"dependentSchemas":      {},
	"dependencies":          {},
	"if":                    {},
	"then":                  {},
	"else":                  {},
	"propertyNames":         {},
	"unevaluatedProperties": {},
	"unevaluatedItems":      {},
	"contentSchema":         {},
}

// IsGeminiProtobufSchema reports whether node uses Google Protobuf Schema
// conventions (uppercase type names such as OBJECT/STRING or Protobuf-only
// fields such as nullable/any_of) without any JSON-Schema-only keywords.
func IsGeminiProtobufSchema(node ojson.Result) bool {
	if !node.IsObject() {
		return false
	}
	hasProtoFeature := false
	hasJSONSchemaOnly := false
	walkJSONSchemaFields(node, "", func(key string, val ojson.Result, _ string) {
		if hasJSONSchemaOnly {
			return
		}
		if _, isJSONOnly := jsonSchemaOnlyKeywords[key]; isJSONOnly {
			hasJSONSchemaOnly = true
			return
		}
		if _, isProtoOnly := protoOnlySchemaKeywords[key]; isProtoOnly {
			hasProtoFeature = true
			return
		}
		if key == "type" {
			if val.IsArray() {
				hasJSONSchemaOnly = true
				return
			}
			if val.Type == ojson.String {
				if _, isUpper := protoUppercaseSchemaTypes[val.Str]; isUpper {
					hasProtoFeature = true
				}
			}
		}
	})
	return hasProtoFeature && !hasJSONSchemaOnly
}

// NormalizeJSONSchemaProtobufTypesDoc lowercases uppercase Google Protobuf
// Schema.Type enum string spellings (STRING, OBJECT, etc.) on schema "type"
// keywords in place on doc at basePath.
func NormalizeJSONSchemaProtobufTypesDoc(doc *ojson.Doc, basePath string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	node := schemaNodeAtPathDoc(doc, basePath)
	if !node.IsObject() {
		return false
	}
	changed := false
	walkJSONSchemaFields(node, basePath, func(key string, val ojson.Result, path string) {
		if key != "type" || val.Type != ojson.String {
			return
		}
		if lower, ok := protoUppercaseSchemaTypes[val.Str]; ok {
			if doc.Set(path, lower) == nil {
				changed = true
			}
		}
	})
	return changed
}
