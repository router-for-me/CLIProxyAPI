package helps

import (
	"strconv"

	"github.com/MoeForge/moego/ojson"
)

// StripAntigravityEmptyThoughtPartsDoc removes thought parts that carry neither text nor a
// signature from a non-streaming response, in place on doc, and reports whether it changed.
// Upstream can place them before the answer, for example with googleSearch, and clients that
// read the first part then see an empty reply. Stream aggregation already drops the same
// parts. Any part with other fields is kept.
func StripAntigravityEmptyThoughtPartsDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	var deletePaths []string
	partIndexes := map[string]int64{}
	for _, prefix := range []string{"response.candidates", "candidates"} {
		for i, candidate := range doc.Get(prefix).Array() {
			candidatePath := prefix + "." + strconv.Itoa(i)
			var removed []int64
			explicitIndexes := map[int64]bool{}
			for j, part := range candidate.Get("content.parts").Array() {
				if isEmptyAntigravityThoughtPart(part) {
					removed = append(removed, int64(j))
					deletePaths = append(deletePaths, candidatePath+".content.parts."+strconv.Itoa(j))
				} else if index := part.Get("partIndex"); index.Exists() {
					explicitIndexes[index.Int()] = true
				} else if index := part.Get("index"); index.Exists() {
					explicitIndexes[index.Int()] = true
				}
			}
			if len(removed) == 0 {
				continue
			}
			// A grounding reference to a part's own index stays valid. Any other reference is
			// positional, so keep it on the part it named.
			for j, support := range candidate.Get("groundingMetadata.groundingSupports").Array() {
				partIndex := support.Get("segment.partIndex").Int()
				if explicitIndexes[partIndex] {
					continue
				}
				var shift int64
				for _, index := range removed {
					if index < partIndex {
						shift++
					}
				}
				if shift > 0 {
					partIndexes[candidatePath+".groundingMetadata.groundingSupports."+strconv.Itoa(j)+".segment.partIndex"] = partIndex - shift
				}
			}
		}
	}
	// Delete from the end so earlier part indexes stay valid.
	for i := len(deletePaths) - 1; i >= 0; i-- {
		_ = doc.Delete(deletePaths[i])
	}
	for path, partIndex := range partIndexes {
		_ = doc.Set(path, partIndex)
	}
	return len(deletePaths) > 0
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
