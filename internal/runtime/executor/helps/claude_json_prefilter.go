package helps

import "bytes"

// jsonMayContainASCII reports whether decoding the JSON document body could
// yield a key or string value containing any of needles.
//
// It lets the request classifiers below skip their gjson walks: a Claude Code
// request body carries the whole conversation (often several MB), and each
// walk re-scans it. bytes.Contains is far cheaper than a gjson walk.
//
// Every needle must be printable ASCII without '\\' or '/' (JSON may spell
// '/' as `\/`). A '"' may only stand at
// either end of a needle, where it matches a structural string delimiter
// (`"1h"` matches the whole string value 1h). JSON can only
// spell such a character as itself or as a \u00XX escape, so when body holds
// no \u escape of a printable ASCII character, a needle that is absent from
// the raw bytes is absent from every decoded string too. If such an escape is
// present the function answers true and the caller falls back to its full
// walk, so the result never changes, only the cost.
func jsonMayContainASCII(body []byte, needles ...string) bool {
	if hasPrintableASCIIUnicodeEscape(body) {
		return true
	}
	for _, needle := range needles {
		if bytes.Contains(body, []byte(needle)) {
			return true
		}
	}
	return false
}

// hasPrintableASCIIUnicodeEscape reports whether body contains a \u00XX
// escape whose first hex digit is 2-7, i.e. a printable ASCII character. It
// errs only toward "yes": it also matches DEL (7F), malformed escapes such as
// a 2-7 digit followed by a non-hex character, an escape truncated after that
// digit, and an escaped backslash followed by literal text such as `\\u0041`.
// Each of those only makes the caller fall back to a full walk.
func hasPrintableASCIIUnicodeEscape(body []byte) bool {
	for rest := body; ; {
		i := bytes.Index(rest, []byte(`\u00`))
		if i < 0 || i+4 >= len(rest) {
			return false
		}
		if c := rest[i+4]; c >= '2' && c <= '7' {
			return true
		}
		rest = rest[i+4:]
	}
}

// bytesContainsASCIIFold reports whether body contains lowerNeedle matching
// ASCII letters case-insensitively without allocating. lowerNeedle must be
// lowercase ASCII.
func bytesContainsASCIIFold(body []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(body) < n {
		return false
	}
	// Prefer a non-letter anchor byte (e.g. '_' in "tool_addition") so SIMD
	// bytes.IndexByte skips across the payload at memory bandwidth.
	anchor := -1
	for i := 0; i < n; i++ {
		if c := lowerNeedle[i]; c < 'a' || c > 'z' {
			anchor = i
			break
		}
	}
	if anchor >= 0 {
		target := lowerNeedle[anchor]
		for off := anchor; off <= len(body)-(n-anchor); {
			idx := bytes.IndexByte(body[off:], target)
			if idx < 0 {
				return false
			}
			start := off + idx - anchor
			if start+n <= len(body) && asciiEqualFoldBytes(body[start:start+n], lowerNeedle) {
				return true
			}
			off += idx + 1
		}
		return false
	}
	for i := 0; i <= len(body)-n; i++ {
		if asciiEqualFoldBytes(body[i:i+n], lowerNeedle) {
			return true
		}
	}
	return false
}

func asciiEqualFoldBytes(a []byte, lower string) bool {
	for i := 0; i < len(lower); i++ {
		c := a[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}
