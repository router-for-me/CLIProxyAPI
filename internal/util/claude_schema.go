package util

import (
	"bytes"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
)

const emptyClaudeToolInputSchema = `{"type":"object","properties":{}}`

// NormalizeClaudeToolInputSchema makes a JSON Schema compatible with Claude's
// requirement that a tool input schema is an object without root-level unions.
func NormalizeClaudeToolInputSchema(schema []byte) []byte {
	var root map[string]json.RawMessage
	if len(schema) == 0 || json.Unmarshal(schema, &root) != nil || root == nil {
		return []byte(emptyClaudeToolInputSchema)
	}

	properties := claudeSchemaObject(root["properties"])
	for _, unionName := range []string{"anyOf", "oneOf", "allOf"} {
		unionRaw, exists := root[unionName]
		if !exists {
			continue
		}
		delete(root, unionName)

		var branches []json.RawMessage
		if json.Unmarshal(unionRaw, &branches) != nil {
			continue
		}
		if unionName == "allOf" {
			for _, branchRaw := range branches {
				var branch map[string]json.RawMessage
				if json.Unmarshal(branchRaw, &branch) != nil || !claudeSchemaCanBeObject(branch) {
					continue
				}
				for name, property := range claudeSchemaObject(branch["properties"]) {
					if _, existsProp := properties[name]; !existsProp {
						properties[name] = property
					}
				}
				mergeClaudeSchemaRequired(root, branch["required"])
			}
			continue
		}

		unionProperties := make(map[string]json.RawMessage)
		unionCounts := make(map[string]int)
		objectBranchCount := 0
		for _, branchRaw := range branches {
			var branch map[string]json.RawMessage
			if json.Unmarshal(branchRaw, &branch) != nil || !claudeSchemaCanBeObject(branch) {
				continue
			}
			objectBranchCount++
			for name, property := range claudeSchemaObject(branch["properties"]) {
				unionCounts[name]++
				if existing, existsInUnion := unionProperties[name]; !existsInUnion {
					unionProperties[name] = property
				} else {
					unionProperties[name] = mergeClaudeUnionProperty(existing, property)
				}
			}
		}
		for name, property := range unionProperties {
			if rootProp, existsProp := properties[name]; !existsProp {
				properties[name] = property
			} else if unionCounts[name] == objectBranchCount {
				properties[name] = mergeClaudeRootAndUnionProperty(rootProp, property)
			}
		}
	}

	root["type"] = json.RawMessage(`"object"`)
	propertiesRaw, errMarshalProperties := json.Marshal(properties)
	if errMarshalProperties != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	root["properties"] = propertiesRaw

	normalized, errMarshalRoot := json.Marshal(root)
	if errMarshalRoot != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	return normalized
}

// mergeClaudeUnionProperty reconciles a property schema shared across multiple
// anyOf/oneOf branches by keeping only constraints that hold across all branches:
// unioning types and discrete enum/const values, dropping branch-specific
// restrictions, and widening to unconstrained when any branch is boolean true.
func mergeClaudeUnionProperty(existing, incoming json.RawMessage) json.RawMessage {
	var existingObj map[string]json.RawMessage
	if json.Unmarshal(existing, &existingObj) != nil || existingObj == nil {
		var boolSchema bool
		if json.Unmarshal(existing, &boolSchema) == nil && !boolSchema {
			return incoming
		}
		return existing
	}

	var incomingObj map[string]json.RawMessage
	if json.Unmarshal(incoming, &incomingObj) != nil || incomingObj == nil {
		var boolSchema bool
		if json.Unmarshal(incoming, &boolSchema) == nil && boolSchema {
			return incoming
		}
		return existing
	}

	mergedObj := make(map[string]json.RawMessage, len(existingObj))
	for _, key := range []string{"description", "title"} {
		if val, ok := existingObj[key]; ok {
			mergedObj[key] = val
		} else if valIncoming, okIncoming := incomingObj[key]; okIncoming {
			mergedObj[key] = valIncoming
		}
	}
	for key, existingVal := range existingObj {
		switch key {
		case "type", "enum", "const", "description", "title":
			continue
		}
		if incomingVal, ok := incomingObj[key]; ok && canonicalJSONKey(existingVal) == canonicalJSONKey(incomingVal) {
			mergedObj[key] = existingVal
		}
	}

	if mergedType, okType := mergeClaudeUnionType(existingObj["type"], incomingObj["type"]); okType {
		mergedObj["type"] = mergedType
	}

	existingValues, hasExisting := claudeSchemaDiscreteValues(existingObj)
	incomingValues, hasIncoming := claudeSchemaDiscreteValues(incomingObj)
	if hasExisting && hasIncoming {
		mergedValues := deduplicateJSONValues(existingValues, incomingValues)
		if enumRaw, errMarshalEnum := json.Marshal(mergedValues); errMarshalEnum == nil {
			mergedObj["enum"] = enumRaw
		}
	}

	merged, errMarshal := json.Marshal(mergedObj)
	if errMarshal != nil {
		return existing
	}
	return merged
}

// mergeClaudeRootAndUnionProperty combines a root-level property definition with
// the reconciled property schema produced by an anyOf/oneOf whose object branches
// all declare that property (conjunction: root AND union).
func mergeClaudeRootAndUnionProperty(rootProp, unionProp json.RawMessage) json.RawMessage {
	var rootObj map[string]json.RawMessage
	if json.Unmarshal(rootProp, &rootObj) != nil || rootObj == nil {
		var boolSchema bool
		if json.Unmarshal(rootProp, &boolSchema) == nil && boolSchema {
			return unionProp
		}
		return rootProp
	}

	var unionObj map[string]json.RawMessage
	if json.Unmarshal(unionProp, &unionObj) != nil || unionObj == nil {
		return rootProp
	}

	unionValues, hasUnion := claudeSchemaDiscreteValues(unionObj)
	rootValues, hasRoot := claudeSchemaDiscreteValues(rootObj)

	changed := false
	if _, hasRootType := rootObj["type"]; !hasRootType {
		if unionType, hasUnionType := unionObj["type"]; hasUnionType {
			rootObj["type"] = unionType
			changed = true
		}
	}

	if hasUnion {
		var effective []json.RawMessage
		if !hasRoot {
			effective = deduplicateJSONValues(unionValues)
		} else {
			unionSet := make(map[string]struct{}, len(unionValues))
			for _, val := range unionValues {
				unionSet[canonicalJSONKey(val)] = struct{}{}
			}
			effective = make([]json.RawMessage, 0, len(rootValues))
			seen := make(map[string]struct{}, len(rootValues))
			for _, val := range rootValues {
				key := canonicalJSONKey(val)
				if _, allowed := unionSet[key]; !allowed {
					continue
				}
				if _, duplicate := seen[key]; duplicate {
					continue
				}
				seen[key] = struct{}{}
				effective = append(effective, bytes.TrimSpace(val))
			}
		}
		if len(effective) > 0 {
			if enumRaw, errMarshalEnum := json.Marshal(effective); errMarshalEnum == nil {
				delete(rootObj, "const")
				rootObj["enum"] = enumRaw
				changed = true
			}
		}
	}

	if !changed {
		return rootProp
	}
	merged, errMarshal := json.Marshal(rootObj)
	if errMarshal != nil {
		return rootProp
	}
	return merged
}

func mergeClaudeUnionType(existingRaw, incomingRaw json.RawMessage) (json.RawMessage, bool) {
	if len(existingRaw) == 0 || len(incomingRaw) == 0 {
		return nil, false
	}
	existingTypes, okExisting := claudeSchemaTypes(existingRaw)
	incomingTypes, okIncoming := claudeSchemaTypes(incomingRaw)
	if !okExisting || !okIncoming {
		return nil, false
	}

	merged := make([]string, 0, len(existingTypes)+len(incomingTypes))
	seen := make(map[string]struct{}, len(existingTypes)+len(incomingTypes))
	for _, t := range existingTypes {
		if _, duplicate := seen[t]; duplicate {
			continue
		}
		seen[t] = struct{}{}
		merged = append(merged, t)
	}
	for _, t := range incomingTypes {
		if _, duplicate := seen[t]; duplicate {
			continue
		}
		seen[t] = struct{}{}
		merged = append(merged, t)
	}
	if len(merged) == 0 {
		return nil, false
	}
	if len(merged) == 1 {
		encoded, errMarshalSingle := json.Marshal(merged[0])
		if errMarshalSingle != nil {
			return nil, false
		}
		return encoded, true
	}
	encoded, errMarshalList := json.Marshal(merged)
	if errMarshalList != nil {
		return nil, false
	}
	return encoded, true
}

func claudeSchemaTypes(raw json.RawMessage) ([]string, bool) {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return []string{single}, true
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list, true
	}
	return nil, false
}

// claudeSchemaDiscreteValues extracts the effective discrete values allowed by
// a schema object's "enum" and/or "const" keywords. When both are declared on
// the same schema object, their intersection is returned.
func claudeSchemaDiscreteValues(obj map[string]json.RawMessage) ([]json.RawMessage, bool) {
	var enumValues []json.RawMessage
	hasEnum := false
	if enumRaw, ok := obj["enum"]; ok {
		if json.Unmarshal(enumRaw, &enumValues) == nil {
			hasEnum = true
		}
	}
	constRaw, hasConst := obj["const"]
	if hasEnum && hasConst {
		constKey := canonicalJSONKey(constRaw)
		for _, val := range enumValues {
			if canonicalJSONKey(val) == constKey {
				return []json.RawMessage{constRaw}, true
			}
		}
		return []json.RawMessage{}, true
	}
	if hasEnum {
		return enumValues, true
	}
	if hasConst {
		return []json.RawMessage{constRaw}, true
	}
	return nil, false
}

func deduplicateJSONValues(groups ...[]json.RawMessage) []json.RawMessage {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	merged := make([]json.RawMessage, 0, total)
	seen := make(map[string]struct{}, total)
	for _, group := range groups {
		for _, val := range group {
			key := canonicalJSONKey(val)
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, bytes.TrimSpace(val))
		}
	}
	return merged
}

func canonicalJSONKey(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if errDecode := dec.Decode(&val); errDecode == nil {
		var buf bytes.Buffer
		writeCanonicalJSONValue(&buf, val)
		return buf.String()
	}
	return string(bytes.TrimSpace(raw))
}

func writeCanonicalJSONValue(buf *bytes.Buffer, val any) {
	switch v := val.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString("n:")
		buf.WriteString(canonicalJSONNumber(string(v)))
	case string:
		if encoded, errMarshal := json.Marshal(v); errMarshal == nil {
			buf.Write(encoded)
		} else {
			buf.WriteString(v)
		}
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalJSONValue(buf, item)
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalJSONValue(buf, k)
			buf.WriteByte(':')
			writeCanonicalJSONValue(buf, v[k])
		}
		buf.WriteByte('}')
	default:
		if encoded, errMarshal := json.Marshal(v); errMarshal == nil {
			buf.Write(encoded)
		}
	}
}

func canonicalJSONNumber(num string) string {
	if len(num) <= 128 && !hasHugeExponent(num) {
		if r, ok := new(big.Rat).SetString(num); ok {
			return r.RatString()
		}
	}
	return num
}

func hasHugeExponent(num string) bool {
	idx := strings.IndexAny(num, "eE")
	if idx < 0 || idx+1 >= len(num) {
		return false
	}
	exp, errParse := strconv.Atoi(num[idx+1:])
	if errParse != nil {
		return true
	}
	return exp > 1000 || exp < -1000
}

func claudeSchemaObject(raw json.RawMessage) map[string]json.RawMessage {
	object := make(map[string]json.RawMessage)
	if len(raw) == 0 {
		return object
	}
	if errUnmarshal := json.Unmarshal(raw, &object); errUnmarshal != nil || object == nil {
		return make(map[string]json.RawMessage)
	}
	return object
}

func claudeSchemaCanBeObject(schema map[string]json.RawMessage) bool {
	typeRaw, exists := schema["type"]
	if !exists {
		return true
	}

	var schemaType string
	if json.Unmarshal(typeRaw, &schemaType) == nil {
		return schemaType == "object"
	}

	var schemaTypes []string
	if json.Unmarshal(typeRaw, &schemaTypes) != nil {
		return false
	}
	for _, candidate := range schemaTypes {
		if candidate == "object" {
			return true
		}
	}
	return false
}

func mergeClaudeSchemaRequired(root map[string]json.RawMessage, branchRequired json.RawMessage) {
	var required []string
	if rootRequired, exists := root["required"]; exists {
		if errUnmarshal := json.Unmarshal(rootRequired, &required); errUnmarshal != nil {
			required = nil
		}
	}

	var branchNames []string
	if json.Unmarshal(branchRequired, &branchNames) != nil {
		return
	}

	seen := make(map[string]struct{}, len(required)+len(branchNames))
	for _, name := range required {
		seen[name] = struct{}{}
	}
	for _, name := range branchNames {
		if _, exists := seen[name]; exists {
			continue
		}
		required = append(required, name)
		seen[name] = struct{}{}
	}
	if len(required) == 0 {
		return
	}
	requiredRaw, errMarshal := json.Marshal(required)
	if errMarshal == nil {
		root["required"] = requiredRaw
	}
}

// HasUnsupportedUnicodePropertyEscape reports whether a regular expression string
// contains a construct that strict upstream JSON Schema validators reject when
// they compile "pattern" values on the way to a provider.
//
// Two constructs are known to fail, both of which Anthropic's own API accepts
// verbatim (it does not validate pattern values), so they only surface after the
// request is translated or forwarded:
//
//   - Unicode property escapes (\p{...} or \P{...}): Python's built-in re module,
//     and validators relying on it, fail with "bad escape \p".
//   - The octal NUL escape (\0): validators that re-serialize or normalize the
//     schema reject it with "is not a 'regex'", while the equivalent \x00
//     spelling is accepted. Claude Code's built-in Artifact tool emits \0 in its
//     NUL guards (e.g. "^[^\0]*$" on the upload_asset file_paths item).
//
// Dropping the attribute is safe: the client validates its own input locally, so
// removing an upstream-side pattern constraint does not make a call succeed that
// would otherwise have been rejected by the tool.
func HasUnsupportedUnicodePropertyEscape(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		if i+1 >= len(pattern) {
			break
		}
		next := pattern[i+1]
		if (next == 'p' || next == 'P') && i+2 < len(pattern) && pattern[i+2] == '{' {
			return true
		}
		if next == '0' {
			return true
		}
		i++ // skip the escaped character (including escaped backslash)
	}
	return false
}

// SchemaMapKeywords lists JSON Schema keywords whose values are maps of subschemas.
var SchemaMapKeywords = [...]string{
	"properties",
	"$defs",
	"definitions",
	"patternProperties",
	"dependentSchemas",
	"dependencies",
}

// SchemaValueKeywords lists JSON Schema keywords with a single nested subschema or a slice of subschemas.
var SchemaValueKeywords = [...]string{
	"items",
	"prefixItems",
	"contains",
	"additionalProperties",
	"propertyNames",
	"unevaluatedProperties",
	"unevaluatedItems",
	"additionalItems",
	"contentSchema",
	"anyOf",
	"oneOf",
	"allOf",
	"not",
	"if",
	"then",
	"else",
}
