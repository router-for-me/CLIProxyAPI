package util

import (
	"math"
	"strconv"
	"strings"
	"unsafe"

	gjson "github.com/MoeForge/moego/ojson"
)

// GetGJSONBytesNoCopy returns a GJSON result that may reference data directly.
// Callers must not retain the result or mutate data while using it.
func GetGJSONBytesNoCopy(data []byte, path string) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.GetBytesNoCopy(data, path)
}

// ParseGJSONBytesNoCopy parses data into a GJSON result that references data
// directly. gjson.ParseBytes copies the whole document, which is prohibitive
// for multi-megabyte payloads. Callers must not retain the result or mutate
// data while using it.
func ParseGJSONBytesNoCopy(data []byte) gjson.Result {
	if len(data) == 0 {
		return gjson.Result{}
	}
	return gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data)))
}

// ParseExactJSONInt64 parses an exact int64 value from a JSON number or a string
// strictly matching RFC 8259 JSON number grammar (including exact decimal and
// scientific notation such as 1.5e2/"1.5e2" and 100.0/"100.0", with no surrounding
// whitespace or leading zeros). Fractional values and values outside
// [math.MinInt64, math.MaxInt64] return (0, false).
func ParseExactJSONInt64(res gjson.Result) (int64, bool) {
	if !res.Exists() || res.Type == gjson.Null {
		return 0, false
	}
	var raw string
	switch res.Type {
	case gjson.Number:
		raw = strings.TrimSpace(res.Raw)
	case gjson.String:
		raw = res.Str
	default:
		return 0, false
	}
	if !isStrictJSONNumber(raw) {
		return 0, false
	}
	if n, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil {
		return n, true
	}
	return parseExactDecimalInt64(raw)
}

// isStrictJSONNumber validates s against RFC 8259 JSON number grammar:
// -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?
func isStrictJSONNumber(s string) bool {
	n := len(s)
	if n == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i == n {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < n && s[i] == '.' {
		i++
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i == n || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == n
}

func parseExactDecimalInt64(raw string) (int64, bool) {
	if !strings.ContainsAny(raw, ".eE") {
		return 0, false
	}
	s := raw
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		return 0, false
	}
	if s == "" {
		return 0, false
	}

	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expPart := s[idx+1:]
		if expPart == "" {
			return 0, false
		}
		parsedExp, errExp := strconv.ParseInt(expPart, 10, 64)
		if errExp != nil {
			return 0, false
		}
		exp = parsedExp
	}

	intPart := mantissa
	fracPart := ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		if strings.IndexByte(mantissa[dot+1:], '.') >= 0 {
			return 0, false
		}
		intPart = mantissa[:dot]
		fracPart = mantissa[dot+1:]
		if intPart == "" || fracPart == "" {
			return 0, false
		}
	}
	if intPart == "" {
		return 0, false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return 0, false
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, false
		}
	}

	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return 0, true
	}

	fracLen := int64(len(fracPart))
	if exp < math.MinInt64+fracLen {
		return 0, false
	}
	shift := exp - fracLen
	if shift < 0 {
		if shift < -int64(len(digits)) {
			return 0, false
		}
		cut := len(digits) + int(shift)
		for i := cut; i < len(digits); i++ {
			if digits[i] != '0' {
				return 0, false
			}
		}
		digits = digits[:cut]
		if digits == "" {
			return 0, true
		}
	} else if shift > 0 {
		if shift > 19 || int64(len(digits))+shift > 19 {
			return 0, false
		}
		digits += strings.Repeat("0", int(shift))
	}

	if neg {
		digits = "-" + digits
	}
	n, errParse := strconv.ParseInt(digits, 10, 64)
	if errParse != nil {
		return 0, false
	}
	return n, true
}
