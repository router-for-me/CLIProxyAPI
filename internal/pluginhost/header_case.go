package pluginhost

import (
	"net/http"
	"sort"
)

// canonicalHeader clones a header map that a plugin supplied, with canonical MIME
// key case. Header names are case-insensitive on the wire and a plugin passes them
// on as it received them, while http.Header lookups only find canonical keys.
// Keys that become equal are merged, the already-canonical key first.
func canonicalHeader(in http.Header) http.Header {
	if len(in) == 0 {
		return nil
	}
	canonical := make([]string, 0, len(in))
	folded := make([]string, 0, len(in))
	for key := range in {
		if http.CanonicalHeaderKey(key) == key {
			canonical = append(canonical, key)
		} else {
			folded = append(folded, key)
		}
	}
	sort.Strings(canonical)
	sort.Strings(folded)
	out := make(http.Header, len(in))
	for _, keys := range [2][]string{canonical, folded} {
		for _, key := range keys {
			name := http.CanonicalHeaderKey(key)
			out[name] = append(out[name], in[key]...)
		}
	}
	return out
}
