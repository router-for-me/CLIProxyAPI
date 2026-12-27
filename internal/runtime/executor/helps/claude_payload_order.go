package helps

import (
	"cmp"
	"slices"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const (
	claudeTopLevelRankOther = 100
	claudeTopLevelRankTail  = 200
)

// claudeCanonicalTopLevelKeyRank maps top-level Anthropic Messages keys to
// native Claude Code wire order:
// model, messages, system, tools, metadata, max_tokens, thinking,
// context_management, output_config, [other keys...], diagnostics, stream.
func claudeCanonicalTopLevelKeyRank(key string) int {
	switch key {
	case "model":
		return 1
	case "messages":
		return 2
	case "system":
		return 3
	case "tools":
		return 4
	case "metadata":
		return 5
	case "max_tokens":
		return 6
	case "thinking":
		return 7
	case "context_management":
		return 8
	case "output_config":
		return 9
	case "diagnostics":
		return claudeTopLevelRankTail
	case "stream":
		return claudeTopLevelRankTail + 1
	default:
		return claudeTopLevelRankOther
	}
}

type claudeTopLevelMember struct {
	keyRaw string
	valRaw string
	rank   int
}

// OrderClaudeTopLevelKeysBytes reorders top-level JSON object keys on a
// serialized Anthropic Messages body into native Claude Code order without
// altering values, re-escaping keys, or adding absent keys. Non-canonical keys
// preserve their relative order before diagnostics and stream. Already-ordered,
// non-object, malformed, or duplicate/empty-key objects are returned untouched.
func OrderClaudeTopLevelKeysBytes(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return body
	}

	var members []claudeTopLevelMember
	seen := make(map[string]struct{}, 12)
	canReorder := true
	alreadyOrdered := true
	prevRank := 0
	root.ForEach(func(key, val ojson.Result) bool {
		k := key.String()
		if k == "" || key.Raw == "" || val.Raw == "" {
			canReorder = false
			return false
		}
		if _, dup := seen[k]; dup {
			canReorder = false
			return false
		}
		seen[k] = struct{}{}
		rank := claudeCanonicalTopLevelKeyRank(k)
		if rank < prevRank {
			alreadyOrdered = false
		}
		prevRank = rank
		members = append(members, claudeTopLevelMember{
			keyRaw: key.Raw,
			valRaw: val.Raw,
			rank:   rank,
		})
		return true
	})

	if !canReorder || alreadyOrdered || len(members) <= 1 || !ojson.ValidBytes(body) {
		return body
	}

	slices.SortStableFunc(members, func(a, b claudeTopLevelMember) int {
		return cmp.Compare(a.rank, b.rank)
	})

	out := make([]byte, 0, len(body))
	out = append(out, '{')
	for i, m := range members {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, m.keyRaw...)
		out = append(out, ':')
		out = append(out, m.valRaw...)
	}
	out = append(out, '}')
	return out
}

// MoveClaudeTopLevelKeyBeforeBytes moves top-level member key immediately
// before beforeKey when key currently appears after beforeKey on a valid JSON
// object without empty or duplicate top-level keys. All other member positions
// and raw key/value bytes are preserved verbatim. If either key is absent, key
// already precedes beforeKey, or the payload is unsafe/malformed, body is
// returned untouched.
func MoveClaudeTopLevelKeyBeforeBytes(body []byte, key, beforeKey string) []byte {
	if len(body) == 0 || key == "" || beforeKey == "" || key == beforeKey {
		return body
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if !root.IsObject() {
		return body
	}

	var members []claudeTopLevelMember
	seen := make(map[string]struct{}, 12)
	keyIdx := -1
	beforeIdx := -1
	canReorder := true
	root.ForEach(func(kRes, vRes ojson.Result) bool {
		k := kRes.String()
		if k == "" || kRes.Raw == "" || vRes.Raw == "" {
			canReorder = false
			return false
		}
		if _, dup := seen[k]; dup {
			canReorder = false
			return false
		}
		seen[k] = struct{}{}
		if k == key {
			keyIdx = len(members)
		}
		if k == beforeKey {
			beforeIdx = len(members)
		}
		members = append(members, claudeTopLevelMember{keyRaw: kRes.Raw, valRaw: vRes.Raw})
		return true
	})

	if !canReorder || keyIdx < 0 || beforeIdx < 0 || keyIdx < beforeIdx || !ojson.ValidBytes(body) {
		return body
	}

	out := make([]byte, 0, len(body))
	out = append(out, '{')
	written := 0
	for i, m := range members {
		if i == keyIdx {
			continue
		}
		if i == beforeIdx {
			if written > 0 {
				out = append(out, ',')
			}
			out = append(out, members[keyIdx].keyRaw...)
			out = append(out, ':')
			out = append(out, members[keyIdx].valRaw...)
			written++
		}
		if written > 0 {
			out = append(out, ',')
		}
		out = append(out, m.keyRaw...)
		out = append(out, ':')
		out = append(out, m.valRaw...)
		written++
	}
	out = append(out, '}')
	return out
}
