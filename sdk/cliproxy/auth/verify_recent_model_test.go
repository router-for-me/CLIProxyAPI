package auth

import (
	"testing"
	"time"
)

func TestRecentVerifyModelPrefersOwnThenProviderHistory(t *testing.T) {
	now := time.Now()
	observed := func(at time.Time) *ModelState { return &ModelState{Quota: QuotaState{ObservedAt: at}} }
	m := NewManager(nil, nil, nil)
	m.auths = map[string]*Auth{
		"own": {ID: "own", Provider: "claude", ModelStates: map[string]*ModelState{
			"claude-fable-5-2": observed(now.Add(-2 * time.Hour)),
			"claude-opus-5-5":  observed(now.Add(-time.Hour)),
			"never-answered":   {},
		}},
		"other": {ID: "other", Provider: "claude", ModelStates: map[string]*ModelState{
			"claude-sonnet-5-5": observed(now),
		}},
		"codex": {ID: "codex", Provider: "codex", ModelStates: map[string]*ModelState{
			"gpt-5.5": observed(now.Add(time.Hour)),
		}},
		"fresh": {ID: "fresh", Provider: "claude"},
	}

	if got := m.recentVerifyModel(m.auths["own"]); got != "claude-opus-5-5" {
		t.Fatalf("own history: got %q, want claude-opus-5-5", got)
	}
	if got := m.recentVerifyModel(m.auths["fresh"]); got != "claude-sonnet-5-5" {
		t.Fatalf("provider history: got %q, want claude-sonnet-5-5", got)
	}
	if got := m.recentVerifyModel(&Auth{ID: "x", Provider: "antigravity"}); got != "" {
		t.Fatalf("no history: got %q, want empty", got)
	}
}
