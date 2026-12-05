package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newAvoidCandidatesTestManager(t *testing.T, selector Selector) *Manager {
	t.Helper()
	manager := NewManager(nil, selector, nil)
	manager.executors["claude"] = schedulerTestExecutor{}
	for _, candidate := range []*Auth{
		{ID: "busy-high", Provider: "claude", Attributes: map[string]string{"priority": "100"}},
		{ID: "idle-low", Provider: "claude", Attributes: map[string]string{"priority": "50"}},
	} {
		if _, errRegister := manager.Register(context.Background(), candidate); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", candidate.ID, errRegister)
		}
	}
	return manager
}

func avoidingScheduler(avoid ...string) *fakePluginScheduler {
	return &fakePluginScheduler{
		resp:    pluginapi.SchedulerPickResponse{Handled: false, AvoidCandidates: avoid},
		handled: false,
	}
}

func pickedID(auth *Auth) string {
	if auth == nil {
		return "<nil>"
	}
	return auth.ID
}

func sessionOpts(sessionID string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{sessionID}}}
}

func TestManagerPluginSchedulerAvoidCandidatesKeepsBoundSessionAndMovesNewSessions(t *testing.T) {
	affinity := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(affinity.Stop)
	manager := newAvoidCandidatesTestManager(t, affinity)

	bound, _, errBound := manager.pickNext(context.Background(), "claude", "", sessionOpts("sess-bound"), nil)
	if errBound != nil || bound == nil || bound.ID != "busy-high" {
		t.Fatalf("initial pick = (%s, %v), want busy-high", pickedID(bound), errBound)
	}

	manager.SetPluginScheduler(avoidingScheduler("busy-high"))

	again, _, errAgain := manager.pickNext(context.Background(), "claude", "", sessionOpts("sess-bound"), nil)
	if errAgain != nil || again == nil || again.ID != "busy-high" {
		t.Fatalf("bound session pick = (%s, %v), want busy-high", pickedID(again), errAgain)
	}

	fresh, _, errFresh := manager.pickNext(context.Background(), "claude", "", sessionOpts("sess-new"), nil)
	if errFresh != nil || fresh == nil || fresh.ID != "idle-low" {
		t.Fatalf("new session pick = (%s, %v), want idle-low", pickedID(fresh), errFresh)
	}

	mixed, _, mixedProvider, errMixed := manager.pickNextMixed(context.Background(), []string{"claude"}, "", sessionOpts("sess-bound"), nil)
	if errMixed != nil || mixed == nil || mixed.ID != "busy-high" || mixedProvider != "claude" {
		t.Fatalf("mixed bound session pick = (%s, %q, %v), want busy-high", pickedID(mixed), mixedProvider, errMixed)
	}

	mixedFresh, _, _, errMixedFresh := manager.pickNextMixed(context.Background(), []string{"claude"}, "", sessionOpts("sess-new-mixed"), nil)
	if errMixedFresh != nil || mixedFresh == nil || mixedFresh.ID != "idle-low" {
		t.Fatalf("mixed new session pick = (%s, %v), want idle-low", pickedID(mixedFresh), errMixedFresh)
	}
}

func TestManagerPluginSchedulerAvoidCandidatesKeepsLCPBoundConversation(t *testing.T) {
	affinity := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(affinity.Stop)
	manager := newAvoidCandidatesTestManager(t, affinity)
	const model = "avoid-candidates-lcp-model"
	for _, authID := range []string{"busy-high", "idle-low"} {
		registry.GetGlobalRegistry().RegisterClient(authID, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}
	claudeOpts := func(payload string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: []byte(payload),
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-avoid"},
		}
	}

	turn1 := `{"messages":[{"role":"user","content":"plan the refactor of the billing module"}]}`
	turn2 := `{"messages":[{"role":"user","content":"plan the refactor of the billing module"},{"role":"assistant","content":"step one: split the invoice service"},{"role":"user","content":"continue with step two"}]}`
	other := `{"messages":[{"role":"user","content":"write a haiku about autumn rain"}]}`

	first, _, errFirst := manager.pickNext(context.Background(), "claude", model, claudeOpts(turn1), nil)
	if errFirst != nil || first == nil || first.ID != "busy-high" {
		t.Fatalf("turn 1 pick = (%s, %v), want busy-high", pickedID(first), errFirst)
	}

	manager.SetPluginScheduler(avoidingScheduler("busy-high"))

	next, _, errNext := manager.pickNext(context.Background(), "claude", model, claudeOpts(turn2), nil)
	if errNext != nil || next == nil || next.ID != "busy-high" {
		t.Fatalf("turn 2 pick = (%s, %v), want busy-high", pickedID(next), errNext)
	}

	fresh, _, errFresh := manager.pickNext(context.Background(), "claude", model, claudeOpts(other), nil)
	if errFresh != nil || fresh == nil || fresh.ID != "idle-low" {
		t.Fatalf("new conversation pick = (%s, %v), want idle-low", pickedID(fresh), errFresh)
	}
}

func TestManagerPluginSchedulerAvoidCandidatesWithoutSessionAffinity(t *testing.T) {
	manager := newAvoidCandidatesTestManager(t, &FillFirstSelector{})
	manager.SetPluginScheduler(avoidingScheduler("busy-high"))

	got, _, errPick := manager.pickNext(context.Background(), "claude", "", cliproxyexecutor.Options{}, nil)
	if errPick != nil || got == nil || got.ID != "idle-low" {
		t.Fatalf("pickNext() = (%s, %v), want idle-low", pickedID(got), errPick)
	}
}

func TestManagerPluginSchedulerAvoidCandidatesIgnoredWhenNoOtherAuthAvailable(t *testing.T) {
	affinity := NewSessionAffinitySelector(&FillFirstSelector{})
	t.Cleanup(affinity.Stop)
	manager := newAvoidCandidatesTestManager(t, affinity)
	manager.SetPluginScheduler(avoidingScheduler("busy-high", "idle-low"))

	got, _, errPick := manager.pickNext(context.Background(), "claude", "", sessionOpts("sess-all-busy"), nil)
	if errPick != nil || got == nil || got.ID != "busy-high" {
		t.Fatalf("pickNext() = (%s, %v), want busy-high", pickedID(got), errPick)
	}

	tried := map[string]struct{}{"idle-low": {}}
	got, _, errPick = manager.pickNext(context.Background(), "claude", "", sessionOpts("sess-other-tried"), tried)
	if errPick != nil || got == nil || got.ID != "busy-high" {
		t.Fatalf("pickNext() with idle-low tried = (%s, %v), want busy-high", pickedID(got), errPick)
	}
}
