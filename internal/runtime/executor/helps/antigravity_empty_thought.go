package helps

import (
	"strconv"

	"github.com/MoeForge/moego/ojson"
)

// StripAntigravityEmptyThoughtPartsDoc removes thought parts that carry neither text nor a
// signature from a non-streaming response, in place on doc, and reports whether it changed.
// Upstream can place them before the answer, for example with googleSearch, and clients that
// read the first part then see an empty reply. Stream aggregation already drops the same
// parts. Any part with other fields is kept, and a candidate whose grounding refers to parts
// by index is left untouched, because removing parts would shift those indexes.
func StripAntigravityEmptyThoughtPartsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	var paths []string
	for _, prefix := range []string{"response.candidates", "candidates"} {
		for i, candidate := range doc.Get(prefix).Array() {
			if hasGroundingPartIndex(candidate) {
				continue
			}
			for j, part := range candidate.Get("content.parts").Array() {
				if isEmptyAntigravityThoughtPart(part) {
					paths = append(paths, prefix+"."+strconv.Itoa(i)+".content.parts."+strconv.Itoa(j))
				}
			}
		}
	}
	// Delete from the end so earlier part indexes stay valid.
	for i := len(paths) - 1; i >= 0; i-- {
		_ = doc.Delete(paths[i])
	}
	return len(paths) > 0
}

func hasGroundingPartIndex(candidate ojson.Result) bool {
	for _, support := range candidate.Get("groundingMetadata.groundingSupports").Array() {
		if support.Get("segment.partIndex").Exists() {
			return true
		}
	}
	return false
}

func isEmptyAntigravityThoughtPart(part ojson.Result) bool {
	if !part.IsObject() || !part.Get("thought").Bool() {
		return false
	}
	empty := true
	part.ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "thought":
		case "text", "thoughtSignature", "thought_signature":
			empty = value.String() == ""
		default:
			empty = false
		}
		return empty
	})
	return empty
}
