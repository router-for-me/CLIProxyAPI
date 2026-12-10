package auth

import (
	"maps"

	"github.com/MoeForge/moego/ojson"
)

// nil means the picker was not observed completely. A non-nil empty set is
// positive evidence of an empty picker. Never use this as an authorization list.
func parseAntigravityPicker(top ojson.Result, models map[string]ojson.Result) map[string]struct{} {
	sorts, ok := pickerField(top, "agentModelSorts", "agent_model_sorts")
	if !ok || !sorts.IsArray() {
		return nil
	}
	if _, ok = pickerField(top, "models", ""); !ok {
		return nil
	}
	var result map[string]struct{}
	count := 0
	sorts.ForEach(func(_, sort ojson.Result) bool {
		groups, valid := pickerField(sort, "groups", "")
		if !valid || !groups.IsArray() {
			ok = false
			return false
		}
		set := make(map[string]struct{})
		groups.ForEach(func(_, group ojson.Result) bool {
			ids, valid := pickerField(group, "modelIds", "model_ids")
			if !valid || !ids.IsArray() {
				ok = false
				return false
			}
			ids.ForEach(func(_, value ojson.Result) bool {
				count++
				id := value.Str
				if count > antigravityMaxCatalogModels*8 || value.Type != ojson.String || !validAntigravityCatalogID(id) || !models[id].IsObject() || unavailableAntigravityCatalogModel(models[id]) {
					ok = false
					return false
				}
				set[id] = struct{}{}
				return true
			})
			return ok
		})
		if result != nil && !maps.Equal(result, set) {
			ok = false
		}
		result = set
		return ok
	})
	if !ok {
		return nil
	}
	if result == nil {
		return map[string]struct{}{}
	}
	return result
}

// Reject duplicate fields, partial/paginated payloads and malformed indicators
// instead of silently using the first field or an incomplete negative set.
func pickerField(obj ojson.Result, name, alternate string) (ojson.Result, bool) {
	var found ojson.Result
	if !obj.IsObject() {
		return found, false
	}
	valid := true
	obj.ForEach(func(k, v ojson.Result) bool {
		switch {
		case k.Str == name || (alternate != "" && k.Str == alternate):
			if found.Exists() {
				valid = false
			}
			found = v
		case k.Str == "partial" || k.Str == "incomplete" || k.Str == "isPartial" || k.Str == "is_partial" || k.Str == "truncated" || k.Str == "isTruncated" || k.Str == "hasMore" || k.Str == "has_more":
			valid = v.Type == ojson.False
		case k.Str == "complete" || k.Str == "isComplete" || k.Str == "is_complete":
			valid = v.Type == ojson.True
		case k.Str == "nextPageToken" || k.Str == "next_page_token":
			valid = v.Type == ojson.String && v.Str == ""
		}
		return valid
	})
	return found, valid && found.Exists()
}
