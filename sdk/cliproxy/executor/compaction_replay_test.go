package executor_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestMemoizedCompactionHooksBindRequestAndReplayIdentity(t *testing.T) {
	var calls atomic.Int32
	hooks := &coreexecutor.CompactionHooks{Expand: func(_ context.Context, req coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
		calls.Add(1)
		return coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`{"role":"developer","content":"saved summary"}`)}}
	}}
	memo := coreexecutor.MemoizeCompactionHooks(hooks)
	req := coreexecutor.CompactionExpandHookRequest{Provider: "gemini", Model: "model", BaseModel: "model", RequestedModel: "alias", ItemID: "plugin", EncryptedContent: "opaque", RawItem: []byte(`{"type":"compaction","encrypted_content":"opaque"}`), Metadata: map[string]any{coreexecutor.CallerScopeMetadataKey: "caller-a"}}
	first := memo.Expand(context.Background(), req)
	first.ReplacementItems[0][0] = '!'
	second := memo.Expand(context.Background(), req)
	if calls.Load() != 1 || !ojson.ValidBytes(second.ReplacementItems[0]) {
		t.Fatal("repeated expansion lost isolation or invoked plugin twice")
	}
	changed := req
	changed.Model = "other-model"
	memo.Expand(context.Background(), changed)
	changed = req
	changed.Metadata = map[string]any{coreexecutor.CallerScopeMetadataKey: "caller-b"}
	memo.Expand(context.Background(), changed)
	changed = req
	changed.RawItem = []byte(`{"type":"compaction","encrypted_content":"opaque","extra":true}`)
	memo.Expand(context.Background(), changed)
	changed = req
	changed.Metadata = map[string]any{coreexecutor.CallerScopeMetadataKey: "caller-a", coreexecutor.ExecutionSessionMetadataKey: "other-session"}
	memo.Expand(context.Background(), changed)
	coreexecutor.MemoizeCompactionHooks(hooks).Expand(context.Background(), req)
	if calls.Load() != 6 {
		t.Errorf("identity or request boundaries reused unrelated results: calls=%d", calls.Load())
	}
}

func TestMemoizedCompactionHooksConcurrentExpansion(t *testing.T) {
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	memo := coreexecutor.MemoizeCompactionHooks(&coreexecutor.CompactionHooks{Expand: func(context.Context, coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "summary"}
	}})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if response := memo.Expand(context.Background(), coreexecutor.CompactionExpandHookRequest{RawItem: []byte(`{"type":"compaction"}`)}); response.Summary != "summary" {
				t.Error("concurrent expansion lost summary")
			}
		})
	}
	<-started
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("concurrent plugin calls=%d, want one", calls.Load())
	}
}

func TestValidateCompactionExpandHookResponseRejectsInvalidReplay(t *testing.T) {
	for _, tc := range []struct {
		name            string
		response        coreexecutor.CompactionExpandHookResponse
		handled, failed bool
	}{
		{"unhandled", coreexecutor.CompactionExpandHookResponse{}, false, false},
		{"summary", coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "summary"}, true, false},
		{"replacement", coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`{"role":"developer","content":"summary"}`)}}, true, false},
		{"empty", coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "  "}, false, true},
		{"malformed", coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`bad`)}}, false, true},
		{"array", coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`[]`)}}, false, true},
		{"recursive", coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`{"type":"compaction"}`)}}, false, true},
		{"trigger", coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`{"type":"compaction_trigger"}`)}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errValidate := coreexecutor.ValidateCompactionExpandHookResponse(tc.response)
			if got != tc.handled || (errValidate != nil) != tc.failed {
				t.Errorf("handled=%t,error=%v", got, errValidate)
			}
		})
	}
}

func TestMemoizedCompactionHooksKeepOriginalHookChain(t *testing.T) {
	hooks := &coreexecutor.CompactionHooks{Expand: func(context.Context, coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
		return coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "original chain"}
	}}
	memo := coreexecutor.MemoizeCompactionHooks(hooks)
	hooks.Expand = func(context.Context, coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
		return coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "replacement chain"}
	}
	if got := memo.Expand(context.Background(), coreexecutor.CompactionExpandHookRequest{EncryptedContent: "new item"}); got.Summary != "original chain" {
		t.Error("request-owned memo followed a replaced hook chain")
	}
}
