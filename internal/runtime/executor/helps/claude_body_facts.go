package helps

import (
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
)

// ClaudeBodyFacts answers repeated questions about one Claude request body.
// A long conversation makes the body several MB, and Claude Code sends most
// top-level keys after messages, so every lookup or classification that starts
// from the raw bytes walks the whole conversation again. The facts index the
// top-level fields in one walk and compute each classification at most once.
//
// The body must not be modified while its facts are in use.
type ClaudeBodyFacts struct {
	body []byte
	// fields is nil when the body is not a valid JSON object or repeats a key.
	// Get then reads the raw bytes, whose lookup rules for such bodies (a nested
	// path may match in a later duplicate) an index would not reproduce.
	fields        map[string]ojson.Result
	quotaProbe    func() bool
	probeOrHelper func() bool
	has1hTTL      func() bool
	subagentBody  func() bool
}

// NewClaudeBodyFacts indexes the top-level fields of body.
func NewClaudeBodyFacts(body []byte) *ClaudeBodyFacts {
	f := &ClaudeBodyFacts{body: body}
	f.quotaProbe = sync.OnceValue(func() bool { return isClaudeProbeRequest(body) })
	f.probeOrHelper = sync.OnceValue(func() bool { return f.quotaProbe() || isClaudeTitleHelperRequest(body) })
	f.has1hTTL = sync.OnceValue(func() bool { return ClaudePayloadHas1hTTL(body) })
	f.subagentBody = sync.OnceValue(func() bool { return isClaudeSubagentBody(body) })
	if !ojson.ValidBytes(body) {
		return f
	}
	root := ojson.GetBytesNoCopy(body, "@this")
	if !root.IsObject() {
		return f
	}
	fields := make(map[string]ojson.Result, 16)
	unique := true
	root.ForEach(func(key, value ojson.Result) bool {
		_, repeated := fields[key.String()]
		fields[key.String()] = value
		unique = !repeated
		return unique
	})
	if unique {
		f.fields = fields
	}
	return f
}

// Body returns the body the facts describe.
func (f *ClaudeBodyFacts) Body() []byte { return f.body }

// Get returns the same result as ojson.GetBytesNoCopy(body, path) for a path of
// plain object keys separated by dots.
func (f *ClaudeBodyFacts) Get(path string) ojson.Result {
	if f.fields == nil {
		return ojson.GetBytesNoCopy(f.body, path)
	}
	key, rest, nested := strings.Cut(path, ".")
	value := f.fields[key]
	if !nested {
		return value
	}
	if !value.IsObject() {
		return ojson.Result{}
	}
	return value.Get(rest)
}

// IsQuotaProbe is IsClaudeQuotaProbeRequest for the body.
func (f *ClaudeBodyFacts) IsQuotaProbe() bool { return f.quotaProbe() }

// IsProbeOrHelper is IsClaudeProbeOrHelperRequest for the body.
func (f *ClaudeBodyFacts) IsProbeOrHelper() bool { return f.probeOrHelper() }

// Has1hTTL is ClaudePayloadHas1hTTL for the body.
func (f *ClaudeBodyFacts) Has1hTTL() bool { return f.has1hTTL() }

// IsSubagent is IsClaudeSubagentRequest for the body and the given headers.
func (f *ClaudeBodyFacts) IsSubagent(headers http.Header) bool {
	return hasClaudeSubagentHeader(headers) || f.subagentBody()
}

// SubagentRequests1h is ClaudeSubagentRequests1h for the body and the given headers.
func (f *ClaudeBodyFacts) SubagentRequests1h(headers http.Header) bool {
	return f.has1hTTL() || claudeHeadersRequest1hTTL(headers)
}
