package modelusage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestMain(m *testing.M) {
	redisqueue.SetUsageStatisticsEnabled(true)
	os.Exit(m.Run())
}

func TestHandleUsageRespectsStatisticsOptOut(t *testing.T) {
	redisqueue.SetUsageStatisticsEnabled(false)
	defer redisqueue.SetUsageStatisticsEnabled(true)
	s := NewStore()
	s.HandleUsage(context.Background(), record("kiro", "claude-opus-5.5", 100, 10, false))
	if seen := s.Snapshot().Models; len(seen) != 0 {
		t.Fatalf("recorded %d models with usage statistics disabled", len(seen))
	}
}

func record(provider, model string, in, out int64, failed bool) coreusage.Record {
	return coreusage.Record{Provider: provider, Model: model, Failed: failed, Detail: coreusage.Detail{InputTokens: in, OutputTokens: out}}
}

func TestNormalizeModel(t *testing.T) {
	cases := map[string]string{
		"Claude Opus 5.5":           "claude-opus-5-5",
		"claude-opus-5.5":           "claude-opus-5-5",
		"devin/claude-opus-5-5":     "claude-opus-5-5",
		"claude-opus-5-5-thinking":  "claude-opus-5-5",
		"gemini-4-neon(high)":       "gemini-4-neon",
		"Gemini_4_Neon":             "gemini-4-neon",
		"  models/gemini-4-neon  ":  "gemini-4-neon",
		"claude-opus-5":             "claude-opus-5",
		"claude-opus-5-5-1m":        "claude-opus-5-5-1m",
		"claude-sonnet-5--thinking": "claude-sonnet-5",
		"gemini-4-neon-xhigh":       "gemini-4-neon",
		"claude-opus-5-5-high":      "claude-opus-5-5",
		"claude-opus-5-5-low":       "claude-opus-5-5",
		"gemini-3.8-flash-medium":   "gemini-3-8-flash",
		"gpt-5.1-codex-max":         "gpt-5-1-codex-max",
	}
	for in, want := range cases {
		if got := NormalizeModel(in); got != want {
			t.Errorf("NormalizeModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSnapshotMergesProvidersPerGroup(t *testing.T) {
	s := NewStore()
	ctx := context.Background()
	s.HandleUsage(ctx, record("kiro", "claude-opus-5.5", 100, 10, false))
	s.HandleUsage(ctx, record("claude", "claude-opus-5-5", 200, 20, false))
	s.HandleUsage(ctx, record("devin", "devin/claude-opus-5-5", 300, 30, true))
	s.HandleUsage(ctx, record("antigravity", "claude-opus-5-5-thinking", 400, 40, false))
	s.HandleUsage(ctx, record("antigravity", "gemini-4-neon", 1000, 100, false))
	s.HandleUsage(ctx, record("devin", "devin/gemini-4-neon", 2000, 200, false))
	s.HandleUsage(ctx, record("kiro", "claude-opus-5", 5, 5, false))

	if err := s.SetGroups([]Group{{Name: "Claude Opus 5.5"}, {Name: "Gemini 4 Neon"}, {Name: "Opus family", Models: []string{"claude-opus-*"}}}); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()
	if len(snap.Groups) != 3 {
		t.Fatalf("groups = %d", len(snap.Groups))
	}

	opus := snap.Groups[0]
	if opus.Total.Requests != 4 || opus.Total.Failed != 1 || opus.Total.InputTokens != 1000 || opus.Total.OutputTokens != 100 || opus.Total.TotalTokens != 1100 {
		t.Fatalf("opus total = %+v", opus.Total)
	}
	if len(opus.Providers) != 4 {
		t.Fatalf("opus providers = %+v", opus.Providers)
	}
	if opus.Providers[0].Provider != "antigravity" {
		t.Fatalf("providers should be sorted by tokens desc, got %+v", opus.Providers)
	}

	gemini := snap.Groups[1]
	if gemini.Total.Requests != 2 || gemini.Total.InputTokens != 3000 || len(gemini.Providers) != 2 {
		t.Fatalf("gemini = %+v", gemini)
	}

	family := snap.Groups[2]
	if family.Total.Requests != 5 {
		t.Fatalf("wildcard group should include claude-opus-5 too: %+v", family.Total)
	}
	if len(snap.Models) != 7 {
		t.Fatalf("models = %d", len(snap.Models))
	}
}

func TestGroupsAndCountersPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.dat")
	s := NewStore()
	if err := s.Load(path); err != nil {
		t.Fatal(err)
	}
	s.HandleUsage(context.Background(), record("kiro", "claude-opus-5.5", 7, 3, false))
	if err := s.AddGroup(Group{Name: "Claude Opus 5.5"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGroup(Group{Name: "claude opus 5.5", Models: []string{"claude-opus-5-5"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGroup(Group{Name: "Gemini 4 Neon"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveGroup("GEMINI 4 NEON"); err != nil {
		t.Fatal(err)
	}

	reloaded := NewStore()
	if err := reloaded.Load(path); err != nil {
		t.Fatal(err)
	}
	groups := reloaded.Groups()
	if len(groups) != 1 || len(groups[0].Models) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	snap := reloaded.Snapshot()
	if snap.Groups[0].Total.TotalTokens != 10 {
		t.Fatalf("persisted totals = %+v", snap.Groups[0].Total)
	}
}

func TestHandleUsagePrefersCanonicalBreakdown(t *testing.T) {
	s := NewStore()
	r := record("claude", "claude-opus-5-5", 10, 5, false)
	// Claude-style legacy fields leave the 90 cache-read tokens out of InputTokens.
	r.Detail.CacheReadTokens = 90
	r.Detail.TokenBreakdown = coreusage.NewSubsetTokenBreakdown(100, 90, 0, 5, 0, 105)
	s.HandleUsage(context.Background(), r)
	got := s.Snapshot().Models[0].Totals
	if got.InputTokens != 100 || got.OutputTokens != 5 || got.TotalTokens != 105 || got.CachedTokens != 90 {
		t.Fatalf("totals = %+v, want input 100, output 5, total 105, cached 90", got)
	}
}

func TestFailedGroupEditLeavesStateUnchanged(t *testing.T) {
	dir := t.TempDir()
	s := NewStore()
	blocker := filepath.Join(dir, "sub")
	if err := s.Load(filepath.Join(blocker, "usage.dat")); err != nil {
		t.Fatal(err)
	}
	// The parent "directory" becomes a file, so every write fails.
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGroup(Group{Name: "Claude Opus 5.5"}); err == nil {
		t.Fatal("AddGroup succeeded with an unwritable path")
	}
	if groups := s.Groups(); len(groups) != 0 {
		t.Fatalf("failed AddGroup still changed groups: %+v", groups)
	}
}

func TestFlushWithoutNewRecordsDoesNotRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.dat")
	if err := os.WriteFile(path, []byte(`{"groups":[{"name":"From server"}],"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := NewStore()
	if err := cli.Load(path); err != nil {
		t.Fatal(err)
	}
	// A live server sharing the auth dir updates the file meanwhile.
	if err := os.WriteFile(path, []byte(`{"groups":[{"name":"Newer"}],"models":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "Newer") {
		t.Fatalf("one-shot exit overwrote newer state: %s", data)
	}
}
