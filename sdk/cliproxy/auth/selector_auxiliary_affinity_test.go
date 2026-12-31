package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestIsAuxiliaryMemoryRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		headers http.Header
		want    bool
	}{
		{name: "empty", headers: nil, want: false},
		{name: "interactive_chat", headers: http.Header{"Session_id": []string{"t1"}}, want: false},
		{name: "guardian_subagent", headers: http.Header{"X-Openai-Subagent": []string{"guardian"}}, want: false},
		{name: "collab_subagent", headers: http.Header{"X-Openai-Subagent": []string{"collab_spawn"}}, want: false},
		{name: "memory_exact", headers: http.Header{"X-Openai-Subagent": []string{"memory"}}, want: true},
		{name: "memory_consolidation_mixed_case", headers: http.Header{"x-openai-subagent": []string{"  MeMoRy_Consolidation  "}}, want: true},
		{name: "memory_unrelated_prefix", headers: http.Header{"X-Openai-Subagent": []string{"memorylane"}}, want: false},
		{name: "memgen_true", headers: http.Header{"X-OpenAI-Memgen-Request": []string{"true"}}, want: true},
		{name: "memgen_upper_whitespace", headers: http.Header{"x-openai-memgen-request": []string{" TRUE "}}, want: true},
		{name: "memgen_false", headers: http.Header{"X-OpenAI-Memgen-Request": []string{"false"}}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isAuxiliaryMemoryRequest(tt.headers); got != tt.want {
				t.Fatalf("isAuxiliaryMemoryRequest(%v) = %v, want %v", tt.headers, got, tt.want)
			}
		})
	}
}

func TestSessionAffinityAuxiliaryMemoryRespectsSubagentFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		subagentAffinity bool
		auxHeaders       http.Header
		wantAuxAuth      string
	}{
		{
			name:             "memory_subagent_isolated_when_subagent_affinity_disabled",
			subagentAffinity: false,
			auxHeaders: http.Header{
				"Session_id":        []string{"memory-worker-1"},
				"X-Openai-Subagent": []string{"memory_consolidation"},
			},
			wantAuxAuth: "auth-a",
		},
		{
			name:             "memgen_isolated_when_subagent_affinity_disabled",
			subagentAffinity: false,
			auxHeaders: http.Header{
				"Session_id":              []string{"skysight-worker-1"},
				"X-OpenAI-Memgen-Request": []string{"true"},
			},
			wantAuxAuth: "auth-a",
		},
		{
			name:             "memory_subagent_inherits_when_subagent_affinity_enabled",
			subagentAffinity: true,
			auxHeaders: http.Header{
				"Session_id":        []string{"memory-worker-2"},
				"X-Openai-Subagent": []string{"memory"},
			},
			wantAuxAuth: "auth-b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enabled := tt.subagentAffinity
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback:         &FillFirstSelector{},
				TTL:              time.Minute,
				SubagentAffinity: &enabled,
			})
			t.Cleanup(selector.Stop)

			authA := &Auth{ID: "auth-a", Provider: "codex"}
			authB := &Auth{ID: "auth-b", Provider: "codex"}

			// Bind parent interactive thread to auth-b.
			parentOpts := cliproxyexecutor.Options{
				Headers:  http.Header{"Session_id": []string{"main-thread"}},
				Metadata: map[string]any{},
			}
			gotParent, err := selector.Pick(context.Background(), "codex", "gpt-6.2-sol", parentOpts, []*Auth{authB})
			if err != nil || gotParent == nil || gotParent.ID != "auth-b" {
				t.Fatalf("parent pick = (%v, %v), want auth-b", gotParent, err)
			}

			// Auxiliary memory/memgen request referencing parent via X-Codex-Parent-Thread-Id.
			auxHeaders := tt.auxHeaders.Clone()
			auxHeaders.Set("X-Codex-Parent-Thread-Id", "main-thread")
			auxOpts := cliproxyexecutor.Options{
				Headers:  auxHeaders,
				Metadata: map[string]any{},
			}
			gotAux, err := selector.Pick(context.Background(), "codex", "gpt-6.2-sol", auxOpts, []*Auth{authA, authB})
			if err != nil || gotAux == nil || gotAux.ID != tt.wantAuxAuth {
				t.Fatalf("aux pick = (%v, %v), want %s", gotAux, err, tt.wantAuxAuth)
			}

			// Subsequent step of the same auxiliary worker preserves its own affinity
			// (e.g., Skysight multi-turn cache) without altering parent binding.
			gotAux2, err := selector.Pick(context.Background(), "codex", "gpt-6.2-sol", auxOpts, []*Auth{authB, authA})
			if err != nil || gotAux2 == nil || gotAux2.ID != tt.wantAuxAuth {
				t.Fatalf("aux second turn pick = (%v, %v), want %s", gotAux2, err, tt.wantAuxAuth)
			}

			// Parent interactive thread remains pinned to auth-b.
			gotParent2, err := selector.Pick(context.Background(), "codex", "gpt-6.2-sol", parentOpts, []*Auth{authA, authB})
			if err != nil || gotParent2 == nil || gotParent2.ID != "auth-b" {
				t.Fatalf("parent re-pick = (%v, %v), want auth-b", gotParent2, err)
			}
		})
	}
}

func TestSessionAffinityAuxiliaryPreservesSameSessionConversationAlias(t *testing.T) {
	t.Parallel()

	disabled := false
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &RoundRobinSelector{},
		TTL:              time.Minute,
		SubagentAffinity: &disabled,
	})
	t.Cleanup(selector.Stop)

	authA := &Auth{ID: "auth-a", Provider: "codex"}
	authB := &Auth{ID: "auth-b", Provider: "codex"}

	// First turn of an auxiliary worker omits session headers and supplies both
	// prompt_cache_key and conversation (same-session alias, not a parent thread).
	firstOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-OpenAI-Memgen-Request": []string{"true"},
		},
		OriginalRequest: []byte(`{"prompt_cache_key":"pck-worker-1","conversation":"conv-worker-1"}`),
		Metadata:        map[string]any{},
	}
	firstPick, err := selector.Pick(context.Background(), "codex", "gpt-6.1-terra", firstOpts, []*Auth{authA, authB})
	if err != nil || firstPick == nil {
		t.Fatalf("first auxiliary pick = (%v, %v), want non-nil auth", firstPick, err)
	}

	// Follow-up turn supplies only the same conversation ID; it must stay pinned
	// to the worker's bound credential instead of cold-selecting under round-robin.
	secondOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-OpenAI-Memgen-Request": []string{"true"},
		},
		OriginalRequest: []byte(`{"conversation":"conv-worker-1"}`),
		Metadata:        map[string]any{},
	}
	secondPick, err := selector.Pick(context.Background(), "codex", "gpt-6.1-terra", secondOpts, []*Auth{authA, authB})
	if err != nil || secondPick == nil || secondPick.ID != firstPick.ID {
		t.Fatalf("second auxiliary pick = (%v, %v), want %s", secondPick, err, firstPick.ID)
	}
}

func TestSessionAffinityAuxiliaryPreservesMessageHashContinuation(t *testing.T) {
	t.Parallel()

	disabled := false
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &RoundRobinSelector{},
		TTL:              time.Minute,
		SubagentAffinity: &disabled,
	})
	t.Cleanup(selector.Stop)

	authA := &Auth{ID: "auth-a", Provider: "codex"}
	authB := &Auth{ID: "auth-b", Provider: "codex"}

	// First turn of an auxiliary SDK request without explicit session headers or
	// caller scope has only system+user messages (msg:<short>).
	firstOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-OpenAI-Memgen-Request": []string{"true"},
		},
		OriginalRequest: []byte(`{"messages":[{"role":"system","content":"You summarize memory."},{"role":"user","content":"turn one memory batch"}]}`),
		Metadata:        map[string]any{},
	}
	firstPick, err := selector.Pick(context.Background(), "codex", "gpt-6.1-terra", firstOpts, []*Auth{authA, authB})
	if err != nil || firstPick == nil {
		t.Fatalf("first auxiliary msg-hash pick = (%v, %v), want non-nil auth", firstPick, err)
	}

	// Second turn appends the first assistant reply, so extractMessageHashIDs
	// produces primary=msg:<full> and fallback=msg:<short> (distinct msg: IDs).
	// It must hit the fallback binding and stay pinned to the worker's credential
	// instead of cold-selecting under round-robin.
	secondPayload := []byte(`{"messages":[{"role":"system","content":"You summarize memory."},{"role":"user","content":"turn one memory batch"},{"role":"assistant","content":"ack"},{"role":"user","content":"turn two follow-up"}]}`)
	primaryID, fallbackID := extractMessageHashIDs(secondPayload)
	if primaryID == "" || fallbackID == "" || primaryID == fallbackID {
		t.Fatalf("expected distinct msg: primary/fallback IDs, got primary=%q fallback=%q", primaryID, fallbackID)
	}
	secondOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-OpenAI-Memgen-Request": []string{"true"},
		},
		OriginalRequest: secondPayload,
		Metadata:        map[string]any{},
	}
	secondPick, err := selector.Pick(context.Background(), "codex", "gpt-6.1-terra", secondOpts, []*Auth{authA, authB})
	if err != nil || secondPick == nil || secondPick.ID != firstPick.ID {
		t.Fatalf("second auxiliary msg-hash pick = (%v, %v), want %s", secondPick, err, firstPick.ID)
	}
}
