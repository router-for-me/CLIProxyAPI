// Package modelusage aggregates usage per model across providers.
//
// Users define model groups (for example "Claude Opus 5.5") that match the
// model ids different providers use for the same model (for example
// "claude-opus-5.5" on Kiro, "devin/claude-opus-5-5" on Devin and
// "claude-opus-5-5-thinking" on Antigravity). The store keeps per
// provider+model totals and merges them per group on read.
package modelusage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const flushDelay = 5 * time.Second

// Group is a user-defined model that merges usage from every matching provider model id.
type Group struct {
	Name string `json:"name"`
	// Models lists match patterns. Patterns are normalized like model ids and
	// may end with "*" for a prefix match. When empty, the normalized group
	// name is used as the only pattern.
	Models []string `json:"models,omitempty"`
}

// Totals holds accumulated usage counters.
type Totals struct {
	Requests        int64     `json:"requests"`
	Failed          int64     `json:"failed"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	ReasoningTokens int64     `json:"reasoning_tokens"`
	CachedTokens    int64     `json:"cached_tokens"`
	TotalTokens     int64     `json:"total_tokens"`
	LastUsed        time.Time `json:"last_used,omitempty"`
}

func (t *Totals) add(o Totals) {
	t.Requests += o.Requests
	t.Failed += o.Failed
	t.InputTokens += o.InputTokens
	t.OutputTokens += o.OutputTokens
	t.ReasoningTokens += o.ReasoningTokens
	t.CachedTokens += o.CachedTokens
	t.TotalTokens += o.TotalTokens
	if o.LastUsed.After(t.LastUsed) {
		t.LastUsed = o.LastUsed
	}
}

// ModelTotals is the usage of one provider model id.
type ModelTotals struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Totals
}

// ProviderTotals is the merged usage of one provider inside a group.
type ProviderTotals struct {
	Provider string   `json:"provider"`
	Models   []string `json:"models"`
	Totals
}

// GroupUsage is the merged view of one group.
type GroupUsage struct {
	Name      string           `json:"name"`
	Patterns  []string         `json:"patterns"`
	Total     Totals           `json:"total"`
	Providers []ProviderTotals `json:"providers"`
}

// Snapshot is the full read model returned to clients.
type Snapshot struct {
	Groups []GroupUsage `json:"groups"`
	// Models lists every provider model id seen, so clients can offer them when adding groups.
	Models []ModelTotals `json:"models"`
}

type modelKey struct {
	Provider string
	Model    string
}

type persisted struct {
	Groups []Group       `json:"groups"`
	Models []ModelTotals `json:"models"`
}

// Store aggregates usage records. It is safe for concurrent use.
type Store struct {
	mu     sync.Mutex
	path   string
	groups []Group
	models map[modelKey]Totals
	timer  *time.Timer
	// dirty marks counters not yet on disk, so a process that recorded
	// nothing (a one-shot CLI command) never rewrites the file on exit.
	dirty bool
	// closed is set by Close; records that arrive later are written at once
	// because the process is exiting and no timer would fire.
	closed bool
}

// NewStore returns an empty in-memory store.
func NewStore() *Store {
	return &Store{models: make(map[modelKey]Totals)}
}

var defaultStore = NewStore()

func init() {
	coreusage.RegisterNamedPlugin("model-usage", defaultStore)
}

// Default returns the process-wide store fed by the usage manager.
func Default() *Store { return defaultStore }

// Load sets the persistence file and merges its content into the store.
// A missing file is not an error.
func (s *Store) Load(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = path
	data, errRead := os.ReadFile(path)
	if errors.Is(errRead, os.ErrNotExist) {
		return nil
	}
	if errRead != nil {
		return errRead
	}
	var p persisted
	if errUnmarshal := json.Unmarshal(data, &p); errUnmarshal != nil {
		return errUnmarshal
	}
	if len(s.groups) == 0 {
		s.groups = cleanGroups(p.Groups)
	}
	for _, m := range p.Models {
		key := modelKey{Provider: m.Provider, Model: m.Model}
		t := s.models[key]
		t.add(m.Totals)
		s.models[key] = t
	}
	return nil
}

// totalsFromDetail prefers the canonical token breakdown, whose input includes
// cache reads/writes and whose output includes reasoning for every provider.
// The legacy fields disagree on that across providers, so they are only the
// fallback when no valid breakdown was recorded.
func totalsFromDetail(d coreusage.Detail) Totals {
	if b := d.TokenBreakdown; b.Valid() {
		return Totals{
			InputTokens:     b.Input.TotalTokens,
			OutputTokens:    b.Output.TotalTokens,
			ReasoningTokens: b.Output.ReasoningTokens,
			CachedTokens:    b.Input.CacheReadTokens,
			TotalTokens:     b.TotalTokens,
		}
	}
	cached := d.CachedTokens
	if cached == 0 {
		cached = d.CacheReadTokens
	}
	total := d.TotalTokens
	if total == 0 {
		total = d.InputTokens + d.OutputTokens
	}
	return Totals{
		InputTokens:     d.InputTokens,
		OutputTokens:    d.OutputTokens,
		ReasoningTokens: d.ReasoningTokens,
		CachedTokens:    cached,
		TotalTokens:     total,
	}
}

// HandleUsage implements coreusage.Plugin.
func (s *Store) HandleUsage(_ context.Context, record coreusage.Record) {
	// usage-statistics-enabled: false means usage data is discarded, so count nothing.
	if !redisqueue.UsageStatisticsEnabled() {
		return
	}
	model := strings.TrimSpace(record.Model)
	if model == "" {
		return
	}
	provider := strings.ToLower(strings.TrimSpace(record.Provider))
	if provider == "" {
		provider = "unknown"
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = time.Now()
	}
	delta := totalsFromDetail(record.Detail)
	delta.Requests = 1
	delta.LastUsed = at
	if record.Failed {
		delta.Failed = 1
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := modelKey{Provider: provider, Model: model}
	t := s.models[key]
	t.add(delta)
	s.models[key] = t
	s.scheduleFlushLocked()
}

// Groups returns a copy of the configured groups.
func (s *Store) Groups() []Group {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneGroups(s.groups)
}

// SetGroups replaces the configured groups and persists them.
func (s *Store) SetGroups(groups []Group) error {
	return s.updateGroups(func([]Group) []Group { return groups })
}

// AddGroup adds a group or replaces the one with the same name (case-insensitive).
func (s *Store) AddGroup(group Group) error {
	return s.updateGroups(func(groups []Group) []Group {
		for i := range groups {
			if strings.EqualFold(groups[i].Name, strings.TrimSpace(group.Name)) {
				groups[i] = group
				return groups
			}
		}
		return append(groups, group)
	})
}

// RemoveGroup removes the group with the given name (case-insensitive).
func (s *Store) RemoveGroup(name string) error {
	return s.updateGroups(func(groups []Group) []Group {
		out := groups[:0]
		for _, g := range groups {
			if !strings.EqualFold(g.Name, strings.TrimSpace(name)) {
				out = append(out, g)
			}
		}
		return out
	})
}

// updateGroups applies edit and persists the result under one lock, so
// concurrent edits cannot drop each other's changes.
func (s *Store) updateGroups(edit func([]Group) []Group) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cleanGroups(edit(cloneGroups(s.groups)))
	if err := s.writeLocked(next, s.models); err != nil {
		return err
	}
	s.groups = next
	return nil
}

// Reset clears all usage counters but keeps the groups.
func (s *Store) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[modelKey]Totals)
	if err := s.writeLocked(s.groups, next); err != nil {
		return err
	}
	s.models = next
	return nil
}

// Snapshot merges counters per group.
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	groups := cloneGroups(s.groups)
	models := make([]ModelTotals, 0, len(s.models))
	for k, t := range s.models {
		models = append(models, ModelTotals{Provider: k.Provider, Model: k.Model, Totals: t})
	}
	s.mu.Unlock()

	sort.Slice(models, func(i, j int) bool {
		if models[i].Model != models[j].Model {
			return models[i].Model < models[j].Model
		}
		return models[i].Provider < models[j].Provider
	})

	out := Snapshot{Groups: make([]GroupUsage, 0, len(groups)), Models: models}
	for _, g := range groups {
		patterns := groupPatterns(g)
		gu := GroupUsage{Name: g.Name, Patterns: patterns, Providers: []ProviderTotals{}}
		byProvider := map[string]*ProviderTotals{}
		for _, m := range models {
			if !matchesAny(patterns, NormalizeModel(m.Model)) {
				continue
			}
			pt, ok := byProvider[m.Provider]
			if !ok {
				pt = &ProviderTotals{Provider: m.Provider}
				byProvider[m.Provider] = pt
			}
			pt.Models = append(pt.Models, m.Model)
			pt.add(m.Totals)
			gu.Total.add(m.Totals)
		}
		for _, pt := range byProvider {
			gu.Providers = append(gu.Providers, *pt)
		}
		sort.Slice(gu.Providers, func(i, j int) bool {
			return gu.Providers[i].TotalTokens > gu.Providers[j].TotalTokens ||
				(gu.Providers[i].TotalTokens == gu.Providers[j].TotalTokens && gu.Providers[i].Provider < gu.Providers[j].Provider)
		})
		out.Groups = append(out.Groups, gu)
	}
	return out
}

// effortSuffixes are the reasoning-effort variants Antigravity appends to its
// model ids ("gemini-4-neon-xhigh"). "max" is left out because it names
// distinct models such as gpt-5.1-codex-max.
var effortSuffixes = []string{"-minimal", "-low", "-medium", "-high", "-xhigh"}

// NormalizeModel maps provider-specific model ids to a comparable form:
// lowercase, provider prefix ("devin/"), thinking suffixes ("(high)",
// "-thinking") and effort suffixes ("-xhigh") removed, and ".", "_", spaces
// turned into "-".
func NormalizeModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	if i := strings.Index(m, "("); i >= 0 {
		m = m[:i]
	}
	var b strings.Builder
	lastDash := false
	for _, r := range m {
		if r == '.' || r == '_' || r == ' ' || r == '-' {
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
			}
			lastDash = true
			continue
		}
		b.WriteRune(r)
		lastDash = false
	}
	out := strings.Trim(b.String(), "-")
	for _, suffix := range effortSuffixes {
		if trimmed, ok := strings.CutSuffix(out, suffix); ok {
			out = trimmed
			break
		}
	}
	return strings.TrimSuffix(out, "-thinking")
}

func groupPatterns(g Group) []string {
	raw := g.Models
	if len(raw) == 0 {
		raw = []string{g.Name}
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		wildcard := strings.HasSuffix(strings.TrimSpace(p), "*")
		n := NormalizeModel(strings.TrimSuffix(strings.TrimSpace(p), "*"))
		if n == "" {
			continue
		}
		if wildcard {
			n += "*"
		}
		out = append(out, n)
	}
	return out
}

func matchesAny(patterns []string, normalized string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(normalized, prefix) {
				return true
			}
			continue
		}
		if normalized == p {
			return true
		}
	}
	return false
}

func cleanGroups(groups []Group) []Group {
	out := make([]Group, 0, len(groups))
	seen := map[string]bool{}
	for _, g := range groups {
		name := strings.TrimSpace(g.Name)
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		models := make([]string, 0, len(g.Models))
		for _, m := range g.Models {
			if m = strings.TrimSpace(m); m != "" {
				models = append(models, m)
			}
		}
		out = append(out, Group{Name: name, Models: models})
	}
	return out
}

func cloneGroups(groups []Group) []Group {
	out := make([]Group, len(groups))
	for i, g := range groups {
		out[i] = Group{Name: g.Name, Models: append([]string(nil), g.Models...)}
	}
	return out
}

func (s *Store) scheduleFlushLocked() {
	s.dirty = true
	if s.closed {
		if errFlush := s.flushLocked(); errFlush != nil {
			log.Warnf("model usage: failed to persist usage: %v", errFlush)
		}
		return
	}
	if s.path == "" || s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(flushDelay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.timer = nil
		if errFlush := s.flushLocked(); errFlush != nil {
			log.Warnf("model usage: failed to persist usage: %v", errFlush)
		}
	})
}

// Flush writes pending counters to disk immediately.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flushLocked()
}

// Close flushes pending counters and writes any later record immediately.
// Call it on shutdown, when the delayed flush timer may never fire.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	return s.flushLocked()
}

func (s *Store) flushLocked() error {
	if !s.dirty {
		return nil
	}
	return s.writeLocked(s.groups, s.models)
}

// writeLocked persists the given state; callers commit it to the store only
// after the write succeeds, so a failed edit leaves both disk and memory unchanged.
func (s *Store) writeLocked(groups []Group, models map[modelKey]Totals) error {
	if s.path == "" {
		return nil
	}
	p := persisted{Groups: groups, Models: make([]ModelTotals, 0, len(models))}
	for k, t := range models {
		p.Models = append(p.Models, ModelTotals{Provider: k.Provider, Model: k.Model, Totals: t})
	}
	data, errMarshal := json.MarshalIndent(p, "", "  ")
	if errMarshal != nil {
		return errMarshal
	}
	if errMkdir := os.MkdirAll(filepath.Dir(s.path), 0o700); errMkdir != nil {
		return errMkdir
	}
	tmp := s.path + ".tmp"
	if errWrite := os.WriteFile(tmp, data, 0o600); errWrite != nil {
		return errWrite
	}
	if errRename := os.Rename(tmp, s.path); errRename != nil {
		return errRename
	}
	// Only a write of the live counters clears dirty; a group edit or reset
	// writes them too (or replaces them), so pending records are on disk.
	s.dirty = false
	return nil
}
