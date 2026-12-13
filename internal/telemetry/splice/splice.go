package splice

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

const (
	MinPayload = 256
	MinDerived = 4096

	BlobPrefix  = "$cpa_blob_v1:"
	ToolsPrefix = `{"$cpa_tools_v1":"`
	ToolsSuffix = `"}`
)

type Encoding int8

const (
	EncodingStd    Encoding = 1
	EncodingStdRaw Encoding = 2
	EncodingURL    Encoding = 3
	EncodingURLRaw Encoding = 4
)

func (e Encoding) String() string {
	switch e {
	case EncodingStd:
		return "std"
	case EncodingStdRaw:
		return "std_raw"
	case EncodingURL:
		return "url"
	case EncodingURLRaw:
		return "url_raw"
	default:
		return ""
	}
}

func ParseEncoding(s string) (Encoding, error) {
	switch s {
	case "std":
		return EncodingStd, nil
	case "std_raw":
		return EncodingStdRaw, nil
	case "url":
		return EncodingURL, nil
	case "url_raw":
		return EncodingURLRaw, nil
	default:
		return 0, fmt.Errorf("invalid splice encoding %q", s)
	}
}

type Blob struct {
	ID       string
	Encoding Encoding
	Data     []byte
}

type Tools struct {
	ID  string
	Raw []byte
}

type Encoded struct {
	Body    []byte
	IDs     []string
	Offsets []uint32
	Blobs   []Blob
	Tools   []Tools
}

func ID(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

func Text(e Encoding, data []byte) []byte {
	var enc *base64.Encoding
	switch e {
	case EncodingStd:
		enc = base64.StdEncoding
	case EncodingStdRaw:
		enc = base64.RawStdEncoding
	case EncodingURL:
		enc = base64.URLEncoding
	case EncodingURLRaw:
		enc = base64.RawURLEncoding
	default:
		return nil
	}
	return enc.AppendEncode(nil, data)
}

type replacement struct {
	start, end int
	text       []byte
	id         string
	kind       byte
}

type stringCandidate struct {
	start, end int
	enc        Encoding
	data       []byte
	id         string
}

func detectString(raw []byte, start, end int) (stringCandidate, bool) {
	s := raw[start:end]
	if len(s) < MinPayload || bytes.IndexByte(s, '\\') >= 0 {
		return stringCandidate{}, false
	}
	cand := s
	dataURL := bytes.HasPrefix(cand, []byte("data:"))
	if dataURL {
		if p := bytes.Index(cand, []byte(";base64,")); p >= 0 {
			start += p + len(";base64,")
			cand = raw[start:end]
		}
	}
	if len(cand) < MinPayload || len(cand)%4 == 1 {
		return stringCandidate{}, false
	}
	std, url, pad := false, false, -1
	for i, c := range cand {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '+':
			std = true
		case c == '/':
			std = true
		case c == '-':
			url = true
		case c == '_':
			url = true
		case c == '=':
			if pad < 0 {
				pad = i
			}
			if i < len(cand)-2 || (i == len(cand)-2 && cand[i+1] != '=') {
				return stringCandidate{}, false
			}
		default:
			return stringCandidate{}, false
		}
	}
	if std && url || pad >= 0 && pad < len(cand)-2 {
		return stringCandidate{}, false
	}
	urlAlphabet := url
	padded := pad >= 0 || len(cand)%4 == 0
	enc := EncodingStdRaw
	if urlAlphabet {
		enc = EncodingURLRaw
	}
	if padded {
		if urlAlphabet {
			enc = EncodingURL
		} else {
			enc = EncodingStd
		}
	}
	var codec *base64.Encoding
	switch enc {
	case EncodingStd:
		codec = base64.StdEncoding.Strict()
	case EncodingStdRaw:
		codec = base64.RawStdEncoding.Strict()
	case EncodingURL:
		codec = base64.URLEncoding.Strict()
	case EncodingURLRaw:
		codec = base64.RawURLEncoding.Strict()
	}
	decoded, err := codec.DecodeString(string(cand))
	if err != nil || !bytes.Equal(codec.AppendEncode(nil, decoded), cand) {
		return stringCandidate{}, false
	}
	return stringCandidate{start: start, end: end, enc: enc, data: decoded, id: ID(cand)}, true
}

func scanStrings(raw []byte, skip []span) []stringCandidate {
	var out []stringCandidate
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' || inSpan(i, skip) {
			continue
		}
		start := i + 1
		escaped := false
		for j := start; j < len(raw); j++ {
			if raw[j] == '\\' {
				escaped = true
				j++
				continue
			}
			if raw[j] == '"' {
				if !escaped {
					if c, ok := detectString(raw, start, j); ok {
						out = append(out, c)
					}
				}
				i = j
				break
			}
		}
	}
	return out
}

type span struct{ start, end int }

func inSpan(i int, spans []span) bool {
	for _, s := range spans {
		if i >= s.start && i < s.end {
			return true
		}
	}
	return false
}

func skipSpace(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\t') {
		i++
	}
	return i
}

func stringEnd(raw []byte, i int) int {
	for i++; i < len(raw); i++ {
		if raw[i] == '\\' {
			i++
		} else if raw[i] == '"' {
			return i + 1
		}
	}
	return -1
}

func valueEnd(raw []byte, i int) int {
	i = skipSpace(raw, i)
	if i >= len(raw) {
		return -1
	}
	if raw[i] == '"' {
		return stringEnd(raw, i)
	}
	if raw[i] != '{' && raw[i] != '[' {
		j := i
		for j < len(raw) && !bytes.ContainsRune([]byte(" \t\r\n,}]"), rune(raw[j])) {
			j++
		}
		return j
	}
	stack := []byte{raw[i]}
	for j := i + 1; j < len(raw); j++ {
		switch raw[j] {
		case '"':
			j = stringEnd(raw, j) - 1
			if j < 0 {
				return -1
			}
		case '{', '[':
			stack = append(stack, raw[j])
		case '}', ']':
			if len(stack) == 0 || (raw[j] == '}' && stack[len(stack)-1] != '{') || (raw[j] == ']' && stack[len(stack)-1] != '[') {
				return -1
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return j + 1
			}
		}
	}
	return -1
}

func jsonStringRaw(raw []byte, i, end int) []byte {
	if i >= end || raw[i] != '"' || end-i < 2 {
		return nil
	}
	return raw[i+1 : end-1]
}

func findTools(raw []byte) []span {
	root := skipSpace(raw, 0)
	if root >= len(raw) || (raw[root] != '{' && raw[root] != '[') {
		return nil
	}
	rootResponse := rootObjectResponse(raw)
	var walk func(int, []string, bool) int
	var found []span
	walk = func(i int, path []string, root bool) int {
		i = skipSpace(raw, i)
		if i >= len(raw) {
			return -1
		}
		if raw[i] == '{' {
			j := i + 1
			for {
				j = skipSpace(raw, j)
				if j >= len(raw) {
					return -1
				}
				if raw[j] == '}' {
					return j + 1
				}
				if raw[j] != '"' {
					return -1
				}
				ke := stringEnd(raw, j)
				if ke < 0 {
					return -1
				}
				key := string(raw[j+1 : ke-1])
				j = skipSpace(raw, ke)
				if j >= len(raw) || raw[j] != ':' {
					return -1
				}
				vs := skipSpace(raw, j+1)
				ve := valueEnd(raw, vs)
				if ve < 0 {
					return -1
				}
				if key == "tools" && (rootResponse && root || len(path) == 1 && path[0] == "response") && vs < len(raw) && raw[vs] == '[' && ve-vs >= MinPayload {
					found = append(found, span{vs, ve})
				}
				if vs < len(raw) && (raw[vs] == '{' || raw[vs] == '[') {
					next := append(append([]string(nil), path...), key)
					walk(vs, next, false)
				}
				j = skipSpace(raw, ve)
				if j < len(raw) && raw[j] == ',' {
					j++
					continue
				}
				if j < len(raw) && raw[j] == '}' {
					return j + 1
				}
				return -1
			}
		}
		if raw[i] == '[' {
			j := i + 1
			for {
				j = skipSpace(raw, j)
				if j >= len(raw) {
					return -1
				}
				if raw[j] == ']' {
					return j + 1
				}
				ve := valueEnd(raw, j)
				if ve < 0 {
					return -1
				}
				if raw[j] == '{' || raw[j] == '[' {
					walk(j, path, false)
				}
				j = skipSpace(raw, ve)
				if j < len(raw) && raw[j] == ',' {
					j++
					continue
				}
				if j < len(raw) && raw[j] == ']' {
					return j + 1
				}
				return -1
			}
		}
		return valueEnd(raw, i)
	}
	walk(root, nil, true)
	return found
}

func rootObjectResponse(raw []byte) bool {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return false
	}
	i++
	for {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] == '}' {
			return false
		}
		if raw[i] != '"' {
			return false
		}
		ke := stringEnd(raw, i)
		if ke < 0 {
			return false
		}
		key := string(raw[i+1 : ke-1])
		i = skipSpace(raw, ke)
		if i >= len(raw) || raw[i] != ':' {
			return false
		}
		vs := skipSpace(raw, i+1)
		ve := valueEnd(raw, vs)
		if ve < 0 {
			return false
		}
		if key == "object" && bytes.Equal(raw[vs:ve], []byte(`"response"`)) {
			return true
		}
		i = skipSpace(raw, ve)
		if i >= len(raw) || raw[i] != ',' {
			return false
		}
		i++
	}
}

func streamDocs(body []byte) []span {
	if ojson.ValidBytes(body) {
		return []span{{0, len(body)}}
	}
	var docs []span
	for from := 0; from < len(body); {
		p := bytes.Index(body[from:], []byte("data:"))
		if p < 0 {
			break
		}
		p += from
		i := p + len("data:")
		if i < len(body) && body[i] == ' ' {
			i++
		}
		if i >= len(body) || (body[i] != '{' && body[i] != '[') {
			from = i
			continue
		}
		end := valueEnd(body, i)
		if end < 0 {
			break
		}
		if ojson.ValidBytes(body[i:end]) {
			docs = append(docs, span{i, end})
			from = end
		} else {
			from = i + 1
		}
	}
	return docs
}

func encode(raw []byte, response bool) Encoded {
	out := Encoded{Body: raw}
	if len(raw) < MinPayload || uint64(len(raw)) > math.MaxUint32 {
		return out
	}
	docs := []span{{0, len(raw)}}
	if response {
		docs = streamDocs(raw)
		if len(docs) == 0 {
			return out
		}
	}
	var reps []replacement
	for _, doc := range docs {
		part := raw[doc.start:doc.end]
		toolsSpans := []span(nil)
		if response {
			toolsSpans = findTools(part)
		}
		for _, s := range toolsSpans {
			abs := span{doc.start + s.start, doc.start + s.end}
			rawArray := raw[abs.start:abs.end]
			id := ID(rawArray)
			reps = append(reps, replacement{abs.start, abs.end, []byte(ToolsPrefix + id + ToolsSuffix), id, 't'})
			if !hasTool(out.Tools, id) {
				out.Tools = append(out.Tools, Tools{ID: id, Raw: append([]byte(nil), rawArray...)})
			}
		}
		for _, c := range scanStrings(part, toolsSpans) {
			abs := stringCandidate{doc.start + c.start, doc.start + c.end, c.enc, c.data, c.id}
			text := []byte(BlobPrefix + c.id)
			reps = append(reps, replacement{abs.start, abs.end, text, c.id, 'b'})
			if !hasBlob(out.Blobs, c.id) {
				out.Blobs = append(out.Blobs, Blob{ID: c.id, Encoding: c.enc, Data: append([]byte(nil), c.data...)})
			}
		}
	}
	if len(reps) == 0 {
		return out
	}
	sort.SliceStable(reps, func(i, j int) bool { return reps[i].start < reps[j].start })
	var body []byte
	last := 0
	for _, r := range reps {
		if r.start < last || r.start < 0 || r.end > len(raw) {
			continue
		}
		body = append(body, raw[last:r.start]...)
		off := len(body)
		body = append(body, r.text...)
		out.Offsets = append(out.Offsets, uint32(off))
		out.IDs = append(out.IDs, r.id)
		last = r.end
	}
	body = append(body, raw[last:]...)
	out.Body = body
	if decoded, err := Decode(out.Body, out.IDs, out.Offsets, Resolver{Blob: func(id string) ([]byte, error) {
		for _, b := range out.Blobs {
			if b.ID == id {
				return Text(b.Encoding, b.Data), nil
			}
		}
		return nil, fmt.Errorf("missing blob %s", id)
	}, Tools: func(id string) ([]byte, error) {
		for _, t := range out.Tools {
			if t.ID == id {
				return t.Raw, nil
			}
		}
		return nil, fmt.Errorf("missing tools %s", id)
	}}); err != nil || !bytes.Equal(decoded, raw) {
		return Encoded{Body: raw}
	}
	return out
}

func hasBlob(xs []Blob, id string) bool {
	for _, x := range xs {
		if x.ID == id {
			return true
		}
	}
	return false
}
func hasTool(xs []Tools, id string) bool {
	for _, x := range xs {
		if x.ID == id {
			return true
		}
	}
	return false
}

func EncodeDocument(raw []byte) Encoded  { return encode(raw, false) }
func EncodeResponse(body []byte) Encoded { return encode(body, true) }

func placeholderAt(stored []byte, off uint32) (kind byte, id string, end int, err error) {
	start := uint64(off)
	if start >= uint64(len(stored)) {
		return 0, "", 0, fmt.Errorf("offset %d out of bounds", off)
	}
	if bytes.HasPrefix(stored[start:], []byte(BlobPrefix)) {
		end = int(start) + len(BlobPrefix) + 32
		if end > len(stored) {
			return 0, "", 0, fmt.Errorf("blob placeholder at offset %d is truncated", off)
		}
		id = string(stored[int(start)+len(BlobPrefix) : end])
		if !hexID(id) {
			return 0, "", 0, fmt.Errorf("invalid blob placeholder at offset %d", off)
		}
		return 'b', id, end, nil
	}
	if bytes.HasPrefix(stored[start:], []byte(ToolsPrefix)) {
		end = int(start) + len(ToolsPrefix) + 32 + len(ToolsSuffix)
		if end > len(stored) || !bytes.Equal(stored[end-len(ToolsSuffix):end], []byte(ToolsSuffix)) {
			return 0, "", 0, fmt.Errorf("invalid tools placeholder at offset %d", off)
		}
		id = string(stored[int(start)+len(ToolsPrefix) : int(start)+len(ToolsPrefix)+32])
		if !hexID(id) {
			return 0, "", 0, fmt.Errorf("invalid tools placeholder at offset %d", off)
		}
		return 't', id, end, nil
	}
	return 0, "", 0, fmt.Errorf("missing placeholder at offset %d", off)
}

func hexID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validateRefs(stored []byte, ids []string, offsets []uint32) ([]byte, error) {
	if len(ids) != len(offsets) {
		return nil, fmt.Errorf("ids and offsets length mismatch: %d != %d", len(ids), len(offsets))
	}
	var prev uint32
	var ends []int
	for i, off := range offsets {
		if i > 0 && off < prev {
			return nil, fmt.Errorf("offsets are not ascending at index %d", i)
		}
		kind, id, end, err := placeholderAt(stored, off)
		if err != nil {
			return nil, err
		}
		if id != ids[i] {
			return nil, fmt.Errorf("placeholder ID mismatch at index %d: %s != %s", i, id, ids[i])
		}
		if i > 0 && int(off) < ends[i-1] {
			return nil, fmt.Errorf("overlapping placeholder at index %d", i)
		}
		_ = kind
		prev = off
		ends = append(ends, end)
	}
	return nil, nil
}

func Split(stored []byte, ids []string, offsets []uint32) (blobIDs, toolIDs []string, err error) {
	if _, err = validateRefs(stored, ids, offsets); err != nil {
		return nil, nil, err
	}
	for i, off := range offsets {
		kind, id, _, _ := placeholderAt(stored, off)
		if kind == 'b' && !contains(blobIDs, id) {
			blobIDs = append(blobIDs, id)
		}
		if kind == 't' && !contains(toolIDs, id) {
			toolIDs = append(toolIDs, id)
		}
		_ = i
	}
	return blobIDs, toolIDs, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

type Resolver struct {
	Blob  func(id string) ([]byte, error)
	Tools func(id string) ([]byte, error)
}

func Decode(stored []byte, ids []string, offsets []uint32, r Resolver) ([]byte, error) {
	if _, err := validateRefs(stored, ids, offsets); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return append([]byte(nil), stored...), nil
	}
	out := make([]byte, 0, len(stored))
	last := 0
	for i, off := range offsets {
		kind, id, end, _ := placeholderAt(stored, off)
		out = append(out, stored[last:int(off)]...)
		var value []byte
		var err error
		if kind == 'b' {
			if r.Blob == nil {
				return nil, fmt.Errorf("blob resolver is nil")
			}
			value, err = r.Blob(id)
		} else {
			if r.Tools == nil {
				return nil, fmt.Errorf("tools resolver is nil")
			}
			value, err = r.Tools(id)
		}
		if err != nil {
			return nil, fmt.Errorf("resolve %s %s: %w", string(kind), id, err)
		}
		if ID(value) != id {
			return nil, fmt.Errorf("resolved %s %s has digest %s", string(kind), id, ID(value))
		}
		out = append(out, value...)
		last = end
		_ = i
	}
	return append(out, stored[last:]...), nil
}

type Base int8

const (
	BaseInline           Base = 0
	BaseRequest          Base = 1
	BaseRequestWithoutLF Base = 2
)

func (b Base) String() string {
	switch b {
	case BaseInline:
		return "inline"
	case BaseRequest:
		return "request"
	case BaseRequestWithoutLF:
		return "request_without_lf"
	default:
		return ""
	}
}

func ParseBase(s string) (Base, error) {
	switch s {
	case "inline":
		return BaseInline, nil
	case "request":
		return BaseRequest, nil
	case "request_without_lf":
		return BaseRequestWithoutLF, nil
	default:
		return 0, fmt.Errorf("invalid splice base %q", s)
	}
}

type Derived struct {
	Base   Base
	Prefix uint32
	Suffix uint32
	Hunk   []byte
}

func commonPrefix(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}
func commonSuffix(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return i
}

func Derive(attempt, client []byte) (Derived, bool) {
	if len(attempt) < MinDerived || len(client) == 0 || uint64(len(attempt)) > math.MaxUint32 || uint64(len(client)) > math.MaxUint32 {
		return Derived{}, false
	}
	base := bytes.ReplaceAll(client, []byte{'\n'}, nil)
	candidates := []struct {
		kind Base
		data []byte
	}{{BaseRequest, client}, {BaseRequestWithoutLF, base}}
	best := Derived{}
	bestScore := -1
	for _, c := range candidates {
		p := commonPrefix(attempt, c.data)
		s := commonSuffix(attempt[p:], c.data[p:])
		if p+s > bestScore {
			bestScore = p + s
			best = Derived{Base: c.kind, Prefix: uint32(p), Suffix: uint32(s), Hunk: append([]byte(nil), attempt[p:len(attempt)-s]...)}
		}
	}
	if bestScore < 0 || 2*bestScore < len(attempt) {
		return Derived{}, false
	}
	if applied, err := best.Apply(client); err != nil || !bytes.Equal(applied, attempt) {
		return Derived{}, false
	}
	return best, true
}

func (d Derived) Apply(client []byte) ([]byte, error) {
	if d.Base == BaseInline {
		return append([]byte(nil), d.Hunk...), nil
	}
	base := client
	if d.Base == BaseRequestWithoutLF {
		base = bytes.ReplaceAll(client, []byte{'\n'}, nil)
	}
	if d.Base != BaseRequest && d.Base != BaseRequestWithoutLF {
		return nil, fmt.Errorf("invalid derived base %d", d.Base)
	}
	if uint64(d.Prefix)+uint64(d.Suffix) > uint64(len(base)) {
		return nil, fmt.Errorf("derived prefix and suffix exceed base length")
	}
	out := make([]byte, 0, int(d.Prefix)+len(d.Hunk)+int(d.Suffix))
	out = append(out, base[:int(d.Prefix)]...)
	out = append(out, d.Hunk...)
	out = append(out, base[len(base)-int(d.Suffix):]...)
	return out, nil
}
