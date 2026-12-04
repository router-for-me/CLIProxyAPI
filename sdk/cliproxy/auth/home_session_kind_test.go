package auth

import (
	"context"
	"hash/fnv"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type sessionKindCaptureDispatcher struct {
	fixtureHomeDispatcher
	headers         http.Header
	sessionID       string
	parentSessionID string
	sessionAliases  []string
}

func (d *sessionKindCaptureDispatcher) RPopAuthWithSessionHierarchy(ctx context.Context, _ string, sessionID, parentSessionID string, headers http.Header, _ int, _ string, _ *int, _ []string, _ string) ([]byte, error) {
	d.headers = headers.Clone()
	d.sessionID = sessionID
	d.parentSessionID = parentSessionID
	d.sessionAliases = home.SessionAliasesFromContext(ctx)
	return d.payload, nil
}

func TestHomeDispatchPreservesForkAndCompactionKind(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		metadata map[string]any
		want     string
	}{
		{name: "body fork", body: `{"thread_id":"child","metadata":{"forked_from_thread_id":"parent"}}`, want: "fork"},
		{name: "compaction", body: `{"session_id":"child","parent_session_id":"parent"}`, metadata: map[string]any{cliproxyexecutor.NodeKindMetadataKey: "compaction"}, want: "compaction"},
		{name: "ordinary child", body: `{"session_id":"child","parent_session_id":"parent"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dispatcher := &sessionKindCaptureDispatcher{fixtureHomeDispatcher: fixtureHomeDispatcher{payload: []byte(`{"auth":{"id":"kind-auth","provider":"kind-provider"}}`)}}
			manager := newHomeSelectionTestManager(t, dispatcher)
			manager.RegisterExecutor(schedulerTestExecutor{provider: "kind-provider"})
			headers := http.Header{"User-Agent": {"test-client"}}
			opts := cliproxyexecutor.Options{Headers: headers, OriginalRequest: []byte(tc.body), Metadata: tc.metadata}
			opts.EnsureMetadata()
			selection, errSelection := manager.pickHomeDispatchSelection(t.Context(), "model", opts)
			if errSelection != nil {
				t.Fatal(errSelection)
			}
			selection.End("test_complete")
			if dispatcher.sessionID == "" || dispatcher.parentSessionID == "" || dispatcher.sessionID == dispatcher.parentSessionID {
				t.Fatalf("lost session hierarchy: child=%q parent=%q", dispatcher.sessionID, dispatcher.parentSessionID)
			}
			if got := dispatcher.headers.Get("X-Node-Kind"); got != tc.want {
				t.Fatalf("node kind=%q, want %q", got, tc.want)
			}
			if got := headers.Get("X-Node-Kind"); got != "" {
				t.Fatalf("caller headers mutated: %q", got)
			}
		})
	}
}

func TestHomeDispatchForwardsAntigravitySessionAliases(t *testing.T) {
	dispatcher := &sessionKindCaptureDispatcher{
		fixtureHomeDispatcher: fixtureHomeDispatcher{
			payload: []byte(`{"auth":{"id":"ag-a","provider":"antigravity"}}`),
		},
	}
	manager := newHomeSelectionTestManager(t, dispatcher)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})

	h := fnv.New64a()
	_, _ = h.Write([]byte("casc-C"))
	sessS := strconv.FormatInt(int64(h.Sum64()), 10)
	parentBody := []byte(`{"requestType":"agent","request":{"sessionId":"` + sessS + `","labels":{"cascade_id":"casc-C","root_cascade_id":"casc-C"},"contents":[{"role":"user","parts":[{"text":"plan"}]}]}}`)
	opts := cliproxyexecutor.Options{OriginalRequest: parentBody}
	opts.EnsureMetadata()
	selection, errSelection := manager.pickHomeDispatchSelection(t.Context(), "gemini-pro-orchestrator", opts)
	if errSelection != nil {
		t.Fatal(errSelection)
	}
	selection.End("test_complete")

	if dispatcher.sessionID != "session:casc-C" {
		t.Fatalf("sessionID = %q, want %q", dispatcher.sessionID, "session:casc-C")
	}
	if dispatcher.parentSessionID != "" {
		t.Fatalf("parentSessionID = %q, want empty", dispatcher.parentSessionID)
	}
	if want := []string{"session:" + sessS}; !reflect.DeepEqual(dispatcher.sessionAliases, want) {
		t.Fatalf("sessionAliases = %#v, want %#v", dispatcher.sessionAliases, want)
	}

	// Subsequent request without distinct aliases must not leak prior ctx aliases.
	plainOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"request":{"sessionId":"sess-plain","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}
	plainOpts.EnsureMetadata()
	staleCtx := home.WithSessionAliases(t.Context(), []string{"session:stale"})
	plainSelection, errPlain := manager.pickHomeDispatchSelection(staleCtx, "gemini-pro-orchestrator", plainOpts)
	if errPlain != nil {
		t.Fatal(errPlain)
	}
	plainSelection.End("test_complete")
	if len(dispatcher.sessionAliases) != 0 {
		t.Fatalf("plain request leaked sessionAliases = %#v, want empty", dispatcher.sessionAliases)
	}
}
