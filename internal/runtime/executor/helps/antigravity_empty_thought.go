package helps

import (
	"bytes"
	"strconv"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// StripAntigravityEmptyThoughtParts removes thought parts that carry neither text nor a
// signature from a non-streaming response. Upstream can place them before the answer, for
// example with googleSearch, and clients that read the first part then see an empty reply.
// Stream aggregation already drops the same parts. Any part with other fields is kept.
func StripAntigravityEmptyThoughtParts(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`"thought"`)) || !ojson.ValidBytes(payload) {
		return payload
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	var paths []string
	for _, prefix := range []string{"response.candidates", "candidates"} {
		for i, candidate := range root.Get(prefix).Array() {
			for j, part := range candidate.Get("content.parts").Array() {
				if isEmptyAntigravityThoughtPart(part) {
					paths = append(paths, prefix+"."+strconv.Itoa(i)+".content.parts."+strconv.Itoa(j))
				}
			}
		}
	}
	if len(paths) == 0 {
		return payload
	}
	doc := ojson.NewDoc(payload)
	// Delete from the end so earlier part indexes stay valid.
	for i := len(paths) - 1; i >= 0; i-- {
		_ = doc.Delete(paths[i])
	}
	return doc.Bytes()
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
