package responses

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var claudeToolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// claudeToolNames maps qualified Responses tool identities to unique Claude
// tool names for one request, and back. The request and response translators
// build it from the same Responses JSON, so both sides agree.
type claudeToolNames struct {
	toClaude   map[string]string
	fromClaude map[string]string
}

func buildClaudeToolNames(root ojson.Result, toolSearch bool) claudeToolNames {
	return buildClaudeToolNamesWithWinners(root, responsesToolWinners(root, toolSearch), toolSearch)
}

func buildClaudeToolNamesWithWinners(root ojson.Result, winners map[string]responsesToolDescriptor, toolSearch bool) claudeToolNames {
	m := claudeToolNames{toClaude: map[string]string{}, fromClaude: map[string]string{}}
	taken := map[string]bool{}
	// Allocate top-level tools first, then input-level declarations grouped by
	// chronological input index (earliest appearance per name), so later
	// additional_tools or tool_search_output items never rename earlier tools.
	descriptors := responsesToolDescriptors(root, toolSearch)
	var topLevel []string
	var detachedAdditional []string
	type inputToolEntry struct {
		inputIndex int
		order      int
		name       string
	}
	var inputEntries []inputToolEntry
	seenScheduled := map[string]bool{}
	for _, d := range descriptors {
		w, ok := winners[d.name]
		if !ok {
			continue
		}
		if w.toolType != "function" && w.toolType != "custom" {
			if w.order == d.order {
				m.assign(d.name, d.name, taken)
			}
			continue
		}
		if d.sourcePriority == 0 {
			if !seenScheduled[d.name] {
				seenScheduled[d.name] = true
				topLevel = append(topLevel, d.name)
			}
		}
	}
	for _, d := range descriptors {
		w, ok := winners[d.name]
		if !ok || (w.toolType != "function" && w.toolType != "custom") || seenScheduled[d.name] {
			continue
		}
		if d.inputIndex < 0 {
			seenScheduled[d.name] = true
			detachedAdditional = append(detachedAdditional, d.name)
			continue
		}
		inputEntries = append(inputEntries, inputToolEntry{
			inputIndex: d.inputIndex,
			order:      d.order,
			name:       d.name,
		})
	}
	sort.Slice(inputEntries, func(i, j int) bool {
		if inputEntries[i].inputIndex != inputEntries[j].inputIndex {
			return inputEntries[i].inputIndex < inputEntries[j].inputIndex
		}
		return inputEntries[i].order < inputEntries[j].order
	})
	m.allocate(topLevel, taken)
	m.allocate(detachedAdditional, taken)
	for i := 0; i < len(inputEntries); {
		idx := inputEntries[i].inputIndex
		var group []string
		for i < len(inputEntries) && inputEntries[i].inputIndex == idx {
			name := inputEntries[i].name
			i++
			if seenScheduled[name] {
				continue
			}
			seenScheduled[name] = true
			group = append(group, name)
		}
		m.allocate(group, taken)
	}
	m.allocate(responsesHistoryToolIdentities(root), taken)
	return m
}

// claudeName returns the Claude name for a qualified Responses identity.
func (m claudeToolNames) claudeName(identity string) string {
	if name, ok := m.toClaude[identity]; ok {
		return name
	}
	return util.SanitizeClaudeFunctionName(identity)
}

// identity returns the qualified Responses identity for a Claude name.
// Unknown names are returned unchanged.
func (m claudeToolNames) identity(claudeName string) string {
	if identity, ok := m.fromClaude[claudeName]; ok {
		return identity
	}
	return claudeName
}

func (m claudeToolNames) assign(identity, name string, taken map[string]bool) {
	m.toClaude[identity] = name
	m.fromClaude[name] = identity
	taken[name] = true
}

func (m claudeToolNames) allocate(identities []string, taken map[string]bool) {
	var changed []string
	seen := map[string]bool{}
	for _, id := range identities {
		if _, done := m.toClaude[id]; done || id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if claudeToolNamePattern.MatchString(id) && !taken[id] {
			m.assign(id, id, taken)
			continue
		}
		changed = append(changed, id)
	}
	count := map[string]int{}
	for _, id := range changed {
		count[util.SanitizeClaudeFunctionName(id)]++
	}
	var hashed []string
	for _, id := range changed {
		if base := util.SanitizeClaudeFunctionName(id); count[base] == 1 && !taken[base] {
			m.assign(id, base, taken)
		} else {
			hashed = append(hashed, id)
		}
	}
	sort.Strings(hashed)
	for _, id := range hashed {
		base := util.SanitizeClaudeFunctionName(id)
		if len(base) > 53 {
			base = base[:53]
		}
		for n := 0; ; n++ {
			seed := id
			if n > 0 {
				seed += "\x00" + strconv.Itoa(n)
			}
			sum := sha256.Sum256([]byte(seed))
			if name := base + "_" + hex.EncodeToString(sum[:])[:10]; !taken[name] {
				m.assign(id, name, taken)
				break
			}
		}
	}
}

// responsesHistoryToolIdentities lists qualified names of function_call and
// custom_tool_call items in input, in order.
func responsesHistoryToolIdentities(root ojson.Result) []string {
	var ids []string
	input := root.Get("input")
	if input.Exists() && input.IsArray() {
		input.ForEach(func(_, item ojson.Result) bool {
			switch item.Get("type").String() {
			case "function_call", "custom_tool_call":
				name := item.Get("name").String()
				if ns := strings.TrimSpace(item.Get("namespace").String()); ns != "" {
					name = qualifyResponsesNamespaceToolName(ns, name)
				}
				if name != "" {
					ids = append(ids, name)
				}
			}
			return true
		})
	}
	return ids
}
