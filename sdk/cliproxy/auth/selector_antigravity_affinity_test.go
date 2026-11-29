package auth

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestSessionAffinityAntigravityOrchestratorModelSwitchStaysOnSameAuth(t *testing.T) {
	t.Parallel()

	t.Run("switches across orchestrator models stay on bound antigravity auth", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Minute,
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}

		// Advance round-robin cursor on gemini-4-carbon-high so the orchestrator session binds to auth-ag-2.
		// Any cache miss on another model would start round-robin at index 0 (auth-ag-1 or auth-claude-1).
		warmupPayload := []byte(`{"request":{"sessionId":"warmup-sess","contents":[{"role":"user","parts":[{"text":"warmup"}]}]}}`)
		warmupAuth, errWarmup := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: warmupPayload,
			Metadata:        map[string]any{},
		}, auths)
		if errWarmup != nil || warmupAuth == nil || warmupAuth.ID != auth1.ID {
			t.Fatalf("warmup Pick() = (%v, %v), want %q", warmupAuth, errWarmup, auth1.ID)
		}

		payload := []byte(`{"request":{"sessionId":"orch-sess-1","contents":[{"role":"user","parts":[{"text":"plan"}]}]}}`)
		newOpts := func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				OriginalRequest: payload,
				Metadata:        map[string]any{},
			}
		}

		picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", newOpts(), auths)
		if err1 != nil || picked1 == nil || picked1.ID != auth2.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked1, err1, auth2.ID)
		}

		picked2, err2 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", newOpts(), auths)
		if err2 != nil || picked2 == nil || picked2.ID != auth2.ID {
			t.Fatalf("turn 2 Pick(gemini-4-hydrogen-high) = (%v, %v), want %q", picked2, err2, auth2.ID)
		}

		// Mixed candidate pool containing antigravity must also stay pinned to auth-ag-2.
		mixedAuths := []*Auth{
			{ID: "auth-claude-1", Provider: "claude", Status: StatusActive},
			auth1,
			auth2,
		}
		picked3, err3 := selector.Pick(context.Background(), "mixed", "claude-sonnet-5-5-high", newOpts(), mixedAuths)
		if err3 != nil || picked3 == nil || picked3.ID != auth2.ID {
			t.Fatalf("turn 3 Pick(mixed claude-sonnet-5-5-high) = (%v, %v), want %q", picked3, err3, auth2.ID)
		}
	})

	t.Run("rebindOnNever refuses cross-model failover when bound antigravity auth is unavailable", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Minute,
			RebindOn: SessionAffinityRebindOnNever,
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}

		payload := []byte(`{"request":{"sessionId":"orch-sess-never","contents":[{"role":"user","parts":[{"text":"plan"}]}]}}`)
		picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: payload,
			Metadata:        map[string]any{},
		}, auths)
		if err1 != nil || picked1 == nil || picked1.ID != auth1.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked1, err1, auth1.ID)
		}

		// Mark auth1 unavailable and switch models; rebindOnNever must refuse failover.
		auth1.Unavailable = true
		auth1.NextRetryAfter = time.Now().Add(time.Minute)
		picked2, err2 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", cliproxyexecutor.Options{
			OriginalRequest: payload,
			Metadata:        map[string]any{},
		}, auths)
		if err2 == nil || picked2 != nil {
			t.Fatalf("turn 2 Pick() with rebindOnNever = (%v, %v), want (nil, error)", picked2, err2)
		}
	})
}

func TestSessionAffinityAntigravityLCPOrchestratorModelSwitchStaysOnSameAuth(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
	auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
	auths := []*Auth{auth1, auth2}

	meta := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-orch"}
	ns1 := lcpAffinityNamespace("antigravity", "gemini-4-carbon-high", meta)
	ns2 := lcpAffinityNamespace("antigravity", "gemini-4-hydrogen-high", meta)
	if ns1 != "lcp:v1::antigravity::*::caller-orch" || ns1 != ns2 {
		t.Fatalf("lcpAffinityNamespace(antigravity) = (%q, %q), want both %q", ns1, ns2, "lcp:v1::antigravity::*::caller-orch")
	}
	nsProvider, nsModel, nsCaller, okParse := parseLCPNamespace(ns1)
	if !okParse || nsProvider != "antigravity" || nsModel != "*" || nsCaller != "caller-orch" {
		t.Fatalf("parseLCPNamespace(%q) = (%q, %q, %q, %v), want (antigravity, *, caller-orch, true)", ns1, nsProvider, nsModel, nsCaller, okParse)
	}

	newOpts := func(payload []byte) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-orch",
			},
		}
	}

	// Warm up cursor on gemini-4-carbon-high with an unrelated conversation so target binds to auth-ag-2.
	warmupPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"unrelated warmup conversation"}]}]}}`)
	warmupPicked, errWarmup := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", newOpts(warmupPayload), auths)
	if errWarmup != nil || warmupPicked == nil || warmupPicked.ID != auth1.ID {
		t.Fatalf("warmup Pick() = (%v, %v), want %q", warmupPicked, errWarmup, auth1.ID)
	}

	turn1Payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"orchestrator turn 1"}]}]}}`)
	turn2Payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"orchestrator turn 1"}]},{"role":"model","parts":[{"text":"plan step 1"}]},{"role":"user","parts":[{"text":"execute worker"}]}]}}`)
	turn3Payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"orchestrator turn 1"}]},{"role":"model","parts":[{"text":"plan step 1"}]},{"role":"user","parts":[{"text":"execute worker"}]},{"role":"model","parts":[{"text":"worker done"}]},{"role":"user","parts":[{"text":"claude review"}]}]}}`)

	opts1 := newOpts(turn1Payload)
	picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths)
	if err1 != nil || picked1 == nil || picked1.ID != auth2.ID {
		t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked1, err1, auth2.ID)
	}

	lcpSessionID, _ := opts1.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
	if lcpSessionID == "" {
		t.Fatalf("turn 1 did not record LCP session ID in metadata: %#v", opts1.Metadata)
	}

	opts2 := newOpts(turn2Payload)
	picked2, err2 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", opts2, auths)
	if err2 != nil || picked2 == nil || picked2.ID != auth2.ID {
		t.Fatalf("turn 2 Pick(gemini-4-hydrogen-high) = (%v, %v), want %q", picked2, err2, auth2.ID)
	}

	opts3 := newOpts(turn3Payload)
	picked3, err3 := selector.Pick(context.Background(), "antigravity", "claude-sonnet-5-5-high", opts3, auths)
	if err3 != nil || picked3 == nil || picked3.ID != auth2.ID {
		t.Fatalf("turn 3 Pick(claude-sonnet-5-5-high) = (%v, %v), want %q", picked3, err3, auth2.ID)
	}

	// LookupAffinity with a different Antigravity model must match the "*" wildcard namespace.
	foundID, status := selector.LookupAffinity("antigravity", "claude-sonnet-5-5-high", lcpSessionID)
	if status != "bound" || foundID != auth2.ID {
		t.Fatalf("LookupAffinity(antigravity, claude-sonnet-5-5-high) = (%q, %q), want (%q, bound)", foundID, status, auth2.ID)
	}
}

func TestSessionAffinityAntigravitySubagentRootCascadeStaysOnParentAuth(t *testing.T) {
	t.Parallel()

	t.Run("subagent inherits parent antigravity auth across models when SubagentAffinity is true", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:         &RoundRobinSelector{},
			TTL:              time.Minute,
			SubagentAffinity: boolPointer(true),
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}

		// Advance cursor so parent binds to auth-ag-2; a miss on the worker model would pick auth-ag-1.
		warmupPayload := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-warmup","root_cascade_id":"c-warmup"},"contents":[{"role":"user","parts":[{"text":"warmup"}]}]}}`)
		if warmupAuth, errWarmup := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: warmupPayload,
			Metadata:        map[string]any{},
		}, auths); errWarmup != nil || warmupAuth == nil || warmupAuth.ID != auth1.ID {
			t.Fatalf("warmup Pick() = (%v, %v), want %q", warmupAuth, errWarmup, auth1.ID)
		}

		parentPayload := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"root task"}]}]}}`)
		parentAuth, errParent := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: parentPayload,
			Metadata:        map[string]any{},
		}, auths)
		if errParent != nil || parentAuth == nil || parentAuth.ID != auth2.ID {
			t.Fatalf("parent Pick() = (%v, %v), want %q", parentAuth, errParent, auth2.ID)
		}

		subPayload := []byte(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"subagent task"}]}]}}`)
		subAuth, errSub := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", cliproxyexecutor.Options{
			OriginalRequest: subPayload,
			Metadata:        map[string]any{},
		}, auths)
		if errSub != nil || subAuth == nil || subAuth.ID != auth2.ID {
			t.Fatalf("subagent Pick(gemini-4-hydrogen-high) = (%v, %v), want parent %q", subAuth, errSub, auth2.ID)
		}
	})

	t.Run("subagent does not inherit parent antigravity auth when SubagentAffinity is false", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback:         &RoundRobinSelector{},
			TTL:              time.Minute,
			SubagentAffinity: boolPointer(false),
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}

		warmupPayload := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-warmup","root_cascade_id":"c-warmup"},"contents":[{"role":"user","parts":[{"text":"warmup"}]}]}}`)
		if _, errWarmup := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: warmupPayload,
			Metadata:        map[string]any{},
		}, auths); errWarmup != nil {
			t.Fatalf("warmup Pick() error = %v", errWarmup)
		}

		parentPayload := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"root task"}]}]}}`)
		parentAuth, errParent := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: parentPayload,
			Metadata:        map[string]any{},
		}, auths)
		if errParent != nil || parentAuth == nil || parentAuth.ID != auth2.ID {
			t.Fatalf("parent Pick() = (%v, %v), want %q", parentAuth, errParent, auth2.ID)
		}

		subPayload := []byte(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"subagent task"}]}]}}`)
		subAuth, errSub := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", cliproxyexecutor.Options{
			OriginalRequest: subPayload,
			Metadata:        map[string]any{},
		}, auths)
		if errSub != nil || subAuth == nil || subAuth.ID != auth1.ID {
			t.Fatalf("subagent Pick() with SubagentAffinity=false = (%v, %v), want %q", subAuth, errSub, auth1.ID)
		}
	})
}

func TestSessionAffinityAntigravityCrossAccountFailoverSetsMetadataFlag(t *testing.T) {
	t.Parallel()

	t.Run("explicit session failover sets CrossAccountFailoverMetadataKey", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Minute,
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}
		payload := []byte(`{"request":{"sessionId":"failover-flag-sess","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

		opts1 := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
		picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths)
		if err1 != nil || picked1 == nil || picked1.ID != auth1.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked1, err1, auth1.ID)
		}
		if flag, _ := opts1.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatal("turn 1 unexpectedly set CrossAccountFailoverMetadataKey")
		}

		// Same-account hit must not set failover flag.
		optsSame := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
		pickedSame, errSame := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", optsSame, auths)
		if errSame != nil || pickedSame == nil || pickedSame.ID != auth1.ID {
			t.Fatalf("same-account Pick() = (%v, %v), want %q", pickedSame, errSame, auth1.ID)
		}
		if flag, _ := optsSame.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatal("same-account hit unexpectedly set CrossAccountFailoverMetadataKey")
		}

		// Mark auth1 unavailable -> failover to auth2 must set CrossAccountFailoverMetadataKey.
		auth1.Unavailable = true
		auth1.NextRetryAfter = time.Now().Add(time.Minute)
		optsFailover := cliproxyexecutor.Options{OriginalRequest: payload, Metadata: map[string]any{}}
		pickedFailover, errFailover := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", optsFailover, auths)
		if errFailover != nil || pickedFailover == nil || pickedFailover.ID != auth2.ID {
			t.Fatalf("failover Pick() = (%v, %v), want %q", pickedFailover, errFailover, auth2.ID)
		}
		if flag, _ := optsFailover.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag {
			t.Fatalf("failover Pick() did not set CrossAccountFailoverMetadataKey; metadata=%#v", optsFailover.Metadata)
		}
	})

	t.Run("LCP failover sets CrossAccountFailoverMetadataKey", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Hour,
		})
		defer selector.Stop()

		auth1 := &Auth{ID: "auth-ag-lcp-1", Provider: "antigravity", Status: StatusActive}
		auth2 := &Auth{ID: "auth-ag-lcp-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{auth1, auth2}

		turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"lcp failover turn 1"}]}]}}`)
		turn2 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"lcp failover turn 1"}]},{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"turn 2"}]}]}}`)

		opts1 := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-failover"},
		}
		picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths)
		if err1 != nil || picked1 == nil || picked1.ID != auth1.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", picked1, err1, auth1.ID)
		}

		auth1.Unavailable = true
		auth1.NextRetryAfter = time.Now().Add(time.Minute)
		opts2 := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: turn2,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-failover"},
		}
		picked2, err2 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", opts2, auths)
		if err2 != nil || picked2 == nil || picked2.ID != auth2.ID {
			t.Fatalf("LCP failover Pick() = (%v, %v), want %q", picked2, err2, auth2.ID)
		}
		if flag, _ := opts2.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag {
			t.Fatalf("LCP failover Pick() did not set CrossAccountFailoverMetadataKey; metadata=%#v", opts2.Metadata)
		}
	})
}

func TestAntigravityKeepaliveReadOnlyAffinity(t *testing.T) {
	t.Parallel()

	t.Run("explicit keepalive reuses existing binding without creating new random bindings", func(t *testing.T) {
		t.Parallel()

		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Hour,
		})
		defer selector.Stop()

		authA := &Auth{ID: "auth-ag-ka-1", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "auth-ag-ka-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{authA, authB}

		// Warm up explicit session binding on authA.
		opts1 := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: []byte(`{"request":{"sessionId":"sess-ka-bound","contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`),
			Metadata:        map[string]any{},
		}
		first, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths)
		if err1 != nil || first == nil {
			t.Fatalf("initial Pick failed: auth=%v err=%v", first, err1)
		}

		// Keepalive ping for bound session reuses bound auth even on another model.
		kaOpts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: []byte(`{"request":{"sessionId":"sess-ka-bound","labels":{"prompt_cache_keep_alive":"true","request_id":"traj-1-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`),
			Metadata:        map[string]any{},
		}
		pickedKA, errKA := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", kaOpts, auths)
		if errKA != nil || pickedKA == nil {
			t.Fatalf("bound keepalive Pick failed: auth=%v err=%v", pickedKA, errKA)
		}
		if pickedKA.ID != first.ID {
			t.Fatalf("bound keepalive routed to %q, want %q", pickedKA.ID, first.ID)
		}

		// Keepalive for an UNBOUND session must NOT pick or bind any random auth.
		unboundOpts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: []byte(`{"request":{"sessionId":"sess-ka-never-bound","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`),
			Metadata:        map[string]any{},
		}
		pickedUnbound, errUnbound := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", unboundOpts, auths)
		if errUnbound == nil || pickedUnbound != nil {
			t.Fatalf("unbound keepalive should fail without selecting random auth, got auth=%v err=%v", pickedUnbound, errUnbound)
		}

		// Keepalive when bound auth is unavailable must NOT fail over to authB.
		first.Disabled = true
		unavailOpts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: []byte(`{"request":{"sessionId":"sess-ka-bound","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`),
			Metadata:        map[string]any{},
		}
		pickedUnavail, errUnavail := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", unavailOpts, auths)
		if errUnavail == nil || pickedUnavail != nil {
			t.Fatalf("keepalive with unavailable bound auth should not fail over to another account, got auth=%v err=%v", pickedUnavail, errUnavail)
		}
	})

	t.Run("LCP keepalive routes read-only without mutating Merkle tree or binding unbound pings", func(t *testing.T) {
		t.Parallel()

		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      time.Hour,
		})
		defer selector.Stop()

		authA := &Auth{ID: "auth-ag-lcp-ka-1", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "auth-ag-lcp-ka-2", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{authA, authB}

		// Unbound LCP keepalive must fail without mutating LCP tree.
		unboundKA := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			OriginalRequest: []byte(`{
				"request": {
					"labels": {"prompt_cache_keep_alive": "true"},
					"contents": [{"role": "user", "parts": [{"text": "."}]}]
				}
			}`),
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-ka",
			},
		}
		if got, errUnbound := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", unboundKA, auths); errUnbound == nil || got != nil {
			t.Fatalf("unbound LCP keepalive should fail without binding, got auth=%v err=%v", got, errUnbound)
		}

		// Turn 1 establishes a real LCP binding on authA.
		turn1 := []byte(`{
			"request": {
				"contents": [
					{"role": "user", "parts": [{"text": "inspect module"}]},
					{"role": "model", "parts": [{"text": "inspected"}]},
					{"role": "user", "parts": [{"text": "implement fix"}]}
				]
			}
		}`)
		opts1 := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-ka",
			},
		}
		first, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths)
		if err1 != nil || first == nil {
			t.Fatalf("turn 1 Pick failed: auth=%v err=%v", first, err1)
		}
		selector.OnResult(Result{
			AuthID:   first.ID,
			Provider: "antigravity",
			Model:    "gemini-4-carbon-high",
			Success:  true,
			Options:  opts1,
		})

		// Keepalive ping trims tail to "." — must hit first.ID read-only and NOT bind "." into LCP tree.
		kaPayload := []byte(`{
			"request": {
				"labels": {"prompt_cache_keep_alive": "true", "request_id": "traj-lcp-keepalive-1"},
				"contents": [
					{"role": "user", "parts": [{"text": "inspect module"}]},
					{"role": "model", "parts": [{"text": "inspected"}]},
					{"role": "user", "parts": [{"text": "."}]}
				]
			}
		}`)
		optsKA := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: kaPayload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-ka",
			},
		}
		pickedKA, errKA := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", optsKA, auths)
		if errKA != nil || pickedKA == nil {
			t.Fatalf("bound LCP keepalive Pick failed: auth=%v err=%v", pickedKA, errKA)
		}
		if pickedKA.ID != first.ID {
			t.Fatalf("bound LCP keepalive routed to %q, want %q", pickedKA.ID, first.ID)
		}
		// OnResult for keepalive must be a no-op (not writing trimmed "." sequence into LCP).
		selector.OnResult(Result{
			AuthID:   pickedKA.ID,
			Provider: "antigravity",
			Model:    "gemini-4-carbon-high",
			Success:  true,
			Options:  optsKA,
		})

		// Verify the trimmed "." sequence was NOT written into the Merkle LCP tree.
		ns := lcpAffinityNamespace("antigravity", "gemini-4-carbon-high", optsKA.Metadata)
		turnsKA := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, kaPayload)
		fpsKA, minLenKA, tailKA, envKA := selector.matcher.PrepareExt(turnsKA)
		if match, ok := selector.matcher.MatchFingerprintsWithContext(ns, fpsKA, tailKA, envKA, minLenKA); ok && match.PrefixLength == len(fpsKA) {
			t.Fatalf("keepalive trimmed sequence was erroneously written into Merkle LCP tree (exact match len=%d)", match.PrefixLength)
		}
	})
}

type recordingAntigravityTestExecutor struct {
	provider string
	mu       sync.Mutex
	calls    []string
	meta     []map[string]any
	fails    map[string]error
}

func (e *recordingAntigravityTestExecutor) Identifier() string {
	if e.provider != "" {
		return e.provider
	}
	return "antigravity"
}

func (e *recordingAntigravityTestExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.meta = append(e.meta, cloneRequestMetadata(opts.Metadata))
	errFail := e.fails[auth.ID]
	e.mu.Unlock()
	if errFail != nil {
		return cliproxyexecutor.Response{}, errFail
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *recordingAntigravityTestExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.meta = append(e.meta, cloneRequestMetadata(opts.Metadata))
	errFail := e.fails[auth.ID]
	e.mu.Unlock()
	if errFail != nil {
		return nil, errFail
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (*recordingAntigravityTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *recordingAntigravityTestExecutor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.meta = append(e.meta, cloneRequestMetadata(opts.Metadata))
	errFail := e.fails[auth.ID]
	e.mu.Unlock()
	if errFail != nil {
		return cliproxyexecutor.Response{}, errFail
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (*recordingAntigravityTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestManagerLCPCrossModelAntigravityStaysOnAccountA(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	mgr := NewManager(nil, selector, nil)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	authA := &Auth{ID: "auth-mgr-lcp-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "auth-mgr-lcp-b", Provider: "antigravity", Status: StatusActive}
	if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
		t.Fatalf("register authA: %v", errReg)
	}
	if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
		t.Fatalf("register authB: %v", errReg)
	}
	for _, id := range []string{authA.ID, authB.ID} {
		registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{
			{ID: "claude-sonnet-5-5-high"},
			{ID: "gemini-4-hydrogen-high"},
		})
		clientID := id
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(clientID) })
	}

	// Advance the round-robin cursor on claude-sonnet-5-5-high with an unrelated warmup request
	// so Turn 1 binds to authB while gemini-4-hydrogen-high's cold-start RR cursor still points to authA.
	warmup := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"unrelated warmup prompt"}]}]}}`)
	if _, errW := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "claude-sonnet-5-5-high",
		Payload: warmup,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: warmup,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-mgr-lcp-warmup"},
	}); errW != nil {
		t.Fatalf("warmup Execute() error = %v", errW)
	}

	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"orchestrator planning prompt"}]}]}}`)
	turn2 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"orchestrator planning prompt"}]},{"role":"model","parts":[{"text":"plan ready"}]},{"role":"user","parts":[{"text":"execute step 1"}]}]}}`)

	if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "claude-sonnet-5-5-high",
		Payload: turn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-mgr-lcp"},
	}); err1 != nil {
		t.Fatalf("turn 1 Execute() error = %v", err1)
	}

	if _, err2 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen-high",
		Payload: turn2,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn2,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-mgr-lcp"},
	}); err2 != nil {
		t.Fatalf("turn 2 Execute() error = %v", err2)
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 3 {
		t.Fatalf("executor calls = %v, want 3 (warmup + turn1 + turn2)", exec.calls)
	}
	if exec.calls[0] != authA.ID {
		t.Fatalf("warmup call = %q, want %q", exec.calls[0], authA.ID)
	}
	if exec.calls[1] != authB.ID {
		t.Fatalf("turn 1 call = %q, want %q", exec.calls[1], authB.ID)
	}
	if exec.calls[2] != authB.ID {
		t.Fatalf("turn 2 fell back to cold-start %q instead of LCP cross-model hit %q", exec.calls[2], authB.ID)
	}
	sid1, _ := exec.meta[1][cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
	sid2, _ := exec.meta[2][cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
	if sid1 == "" || sid1 != sid2 {
		t.Fatalf("CanonicalSessionIDMetadataKey mismatch across cross-model LCP turns: turn1=%q turn2=%q", sid1, sid2)
	}
}

func TestAntigravitySubagentInheritsParentWhenSessionIDDiffersFromCascadeIDAndUnavailableParentSetsFailover(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback:         &RoundRobinSelector{},
		TTL:              time.Hour,
		SubagentAffinity: boolPointer(true),
	})
	defer selector.Stop()

	authA := &Auth{ID: "auth-sc-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "auth-sc-b", Provider: "antigravity", Status: StatusActive}
	auths := []*Auth{authA, authB}

	// Advance cursor so parent binds to authB (proving subagent doesn't accidentally hit authA by RR).
	warmupPayload := []byte(`{"request":{"sessionId":"warmup-sc","contents":[{"role":"user","parts":[{"text":"warmup"}]}]}}`)
	if got, errW := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
		OriginalRequest: warmupPayload,
		Metadata:        map[string]any{},
	}, auths); errW != nil || got == nil || got.ID != authA.ID {
		t.Fatalf("warmup Pick() = (%v, %v), want %q", got, errW, authA.ID)
	}

	// Parent carries BOTH sessionId="sess-S" AND labels.cascade_id="cascade-C" (S != C).
	parentPayload := []byte(`{
		"requestType": "agent",
		"request": {
			"sessionId": "sess-S",
			"labels": {"cascade_id": "cascade-C", "root_cascade_id": "cascade-C"},
			"contents": [{"role": "user", "parts": [{"text": "parent task"}]}]
		}
	}`)
	parentAuth, errParent := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
		OriginalRequest: parentPayload,
		Metadata:        map[string]any{},
	}, auths)
	if errParent != nil || parentAuth == nil || parentAuth.ID != authB.ID {
		t.Fatalf("parent Pick() = (%v, %v), want %q", parentAuth, errParent, authB.ID)
	}

	// Subagent references parent_cascade_id="cascade-C" -> must inherit authB despite S != C!
	subPayload1 := []byte(`{
		"requestType": "custom_agent",
		"request": {
			"labels": {"cascade_id": "cascade-child-1", "parent_cascade_id": "cascade-C", "root_cascade_id": "cascade-C"},
			"contents": [{"role": "user", "parts": [{"text": "subagent 1"}]}]
		}
	}`)
	subOpts1 := cliproxyexecutor.Options{OriginalRequest: subPayload1, Metadata: map[string]any{}}
	subAuth1, errSub1 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", subOpts1, auths)
	if errSub1 != nil || subAuth1 == nil || subAuth1.ID != authB.ID {
		t.Fatalf("subagent 1 Pick() = (%v, %v), want parent %q", subAuth1, errSub1, authB.ID)
	}
	if flag, _ := subOpts1.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
		t.Fatal("subagent 1 hitting same parent auth must not set CrossAccountFailoverMetadataKey")
	}

	// Now mark parent's authB unavailable -> new subagent falls back to authA and MUST set failover flag!
	authB.Unavailable = true
	authB.NextRetryAfter = time.Now().Add(time.Minute)
	subPayload2 := []byte(`{
		"requestType": "custom_agent",
		"request": {
			"labels": {"cascade_id": "cascade-child-2", "parent_cascade_id": "cascade-C", "root_cascade_id": "cascade-C"},
			"contents": [{"role": "user", "parts": [{"text": "subagent 2"}]}]
		}
	}`)
	subOpts2 := cliproxyexecutor.Options{OriginalRequest: subPayload2, Metadata: map[string]any{}}
	subAuth2, errSub2 := selector.Pick(context.Background(), "antigravity", "gemini-4-hydrogen-high", subOpts2, auths)
	if errSub2 != nil || subAuth2 == nil || subAuth2.ID != authA.ID {
		t.Fatalf("subagent 2 fallback Pick() = (%v, %v), want %q", subAuth2, errSub2, authA.ID)
	}
	if flag, _ := subOpts2.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag {
		t.Fatalf("subagent 2 falling back from unavailable parent auth must set CrossAccountFailoverMetadataKey; metadata=%#v", subOpts2.Metadata)
	}
}

func TestAntigravityKeepaliveRejectedUnderDefaultConfigZeroUpstreamRequests(t *testing.T) {
	t.Parallel()

	selectors := []struct {
		name string
		sel  Selector
	}{
		{name: "default_nil_round_robin", sel: nil},
		{name: "round_robin", sel: &RoundRobinSelector{}},
		{name: "weighted_round_robin", sel: &WeightedRoundRobinSelector{}},
		{name: "fill_first", sel: &FillFirstSelector{}},
	}
	kaPayload := []byte(`{
		"requestType": "agent",
		"request": {
			"sessionId": "sess-default-ka",
			"labels": {"prompt_cache_keep_alive": "true", "request_id": "traj-default-keepalive-1"},
			"contents": [{"role": "user", "parts": [{"text": "."}]}]
		}
	}`)

	for _, tc := range selectors {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(nil, tc.sel, nil)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)
			authID := "auth-def-" + tc.name
			if _, errReg := mgr.Register(context.Background(), &Auth{ID: authID, Provider: "antigravity", Status: StatusActive}); errReg != nil {
				t.Fatalf("register auth: %v", errReg)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })

			_, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: kaPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: kaPayload,
			})
			if errExec == nil {
				t.Fatal("expected unbound keepalive under default selector to be rejected")
			}
			exec.mu.Lock()
			callCount := len(exec.calls)
			exec.mu.Unlock()
			if callCount != 0 {
				t.Fatalf("upstream executor received %d requests for rejected keepalive, want 0", callCount)
			}
		})
	}
}

func TestAntigravityKeepaliveReadOnlyDoesNotRefreshTTLPinOrPromoteLRU(t *testing.T) {
	t.Parallel()

	t.Run("LCP keepalive peek does not extend expiry under controllable clock", func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()
		selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
			TTL:       10 * time.Minute,
			MaxGroups: 64,
			NowFunc:   clock,
		})
		selector.cache.Stop()
		selector.cache = newSessionCacheWithOptions(10*time.Minute, 64, clock)

		authA := &Auth{ID: "auth-clk-a", Provider: "antigravity", Status: StatusActive}
		auths := []*Auth{authA}

		turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"alpha"}]},{"role":"model","parts":[{"text":"beta"}]},{"role":"user","parts":[{"text":"gamma"}]}]}}`)
		opts1 := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-clk"},
		}
		if got, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", opts1, auths); err1 != nil || got == nil || got.ID != authA.ID {
			t.Fatalf("turn 1 Pick() = (%v, %v), want %q", got, err1, authA.ID)
		}
		// Also establish explicit session binding at T0.
		explTurn := []byte(`{"request":{"sessionId":"sess-clk-explicit","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if got, errE := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: explTurn,
			Metadata:        map[string]any{},
		}, auths); errE != nil || got == nil || got.ID != authA.ID {
			t.Fatalf("explicit turn Pick() = (%v, %v), want %q", got, errE, authA.ID)
		}

		// Advance 8 minutes and fire keepalive pings (must NOT refresh TTL).
		advance(8 * time.Minute)
		lcpKA := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"alpha"}]},{"role":"model","parts":[{"text":"beta"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
		if got, errKA := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: lcpKA,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-clk"},
		}, auths); errKA != nil || got == nil || got.ID != authA.ID {
			t.Fatalf("T+8m LCP keepalive Pick() = (%v, %v), want %q", got, errKA, authA.ID)
		}
		explKA := []byte(`{"request":{"sessionId":"sess-clk-explicit","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if got, errKA := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: explKA,
			Metadata:        map[string]any{},
		}, auths); errKA != nil || got == nil || got.ID != authA.ID {
			t.Fatalf("T+8m explicit keepalive Pick() = (%v, %v), want %q", got, errKA, authA.ID)
		}

		// Advance 3 more minutes -> T+11m (past original 10m TTL, but only 3m after keepalive).
		// Both LCP and explicit bindings MUST have expired!
		advance(3 * time.Minute)
		if got, errExp := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: lcpKA,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-clk"},
		}, auths); errExp == nil || got != nil {
			t.Fatalf("T+11m LCP keepalive unexpectedly succeeded (keepalive extended TTL!): got=(%v, %v)", got, errExp)
		}
		if got, errExp := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			OriginalRequest: explKA,
			Metadata:        map[string]any{},
		}, auths); errExp == nil || got != nil {
			t.Fatalf("T+11m explicit keepalive unexpectedly succeeded (keepalive extended TTL!): got=(%v, %v)", got, errExp)
		}
	})
}

func TestSessionAffinityOnResultKeepaliveOnlySkipsAntigravity(t *testing.T) {
	t.Parallel()

	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	geminiAuth := &Auth{ID: "auth-gemini-1", Provider: "gemini", Status: StatusActive}
	agAuth := &Auth{ID: "auth-ag-1", Provider: "antigravity", Status: StatusActive}

	// A Gemini request that happens to contain prompt_cache_keep_alive="true" in its body.
	kaPayload := []byte(`{"request":{"sessionId":"sess-non-ag-ka","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	optsGem := cliproxyexecutor.Options{OriginalRequest: kaPayload, Metadata: map[string]any{}}
	if got, errPick := selector.Pick(context.Background(), "gemini", "gemini-2.5-pro", optsGem, []*Auth{geminiAuth}); errPick != nil || got == nil || got.ID != geminiAuth.ID {
		t.Fatalf("gemini Pick() = (%v, %v), want %q", got, errPick, geminiAuth.ID)
	}
	// Failed OnResult on non-antigravity provider MUST still release the binding!
	selector.OnResult(Result{
		AuthID:   geminiAuth.ID,
		Provider: "gemini",
		Model:    "gemini-2.5-pro",
		Success:  false,
		Options:  optsGem,
	})
	if _, ok := selector.cache.Get("gemini::session:sess-non-ag-ka::gemini-2.5-pro"); ok {
		t.Fatal("OnResult erroneously skipped non-antigravity provider due to keepalive marker")
	}

	// Control: Antigravity binding MUST NOT be released by keepalive OnResult failure.
	normalAG := []byte(`{"request":{"sessionId":"sess-ag-ka-ctrl","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	optsAG := cliproxyexecutor.Options{OriginalRequest: normalAG, Metadata: map[string]any{}}
	if got, errPick := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", optsAG, []*Auth{agAuth}); errPick != nil || got == nil || got.ID != agAuth.ID {
		t.Fatalf("antigravity Pick() = (%v, %v), want %q", got, errPick, agAuth.ID)
	}
	kaAGOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"request":{"sessionId":"sess-ag-ka-ctrl","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`),
		Metadata:        map[string]any{},
	}
	selector.OnResult(Result{
		AuthID:   agAuth.ID,
		Provider: "antigravity",
		Model:    "gemini-4-carbon-high",
		Success:  false,
		Options:  kaAGOpts,
	})
	if got, ok := selector.cache.Get("antigravity::session:sess-ag-ka-ctrl::gemini-4-carbon-high"); !ok || got != agAuth.ID {
		t.Fatalf("antigravity keepalive OnResult unexpectedly evicted binding: got=(%q, %v)", got, ok)
	}
}

type homeFailoverTestDispatcher struct {
	seq   atomic.Int32
	auths []Auth
}

func (*homeFailoverTestDispatcher) HeartbeatOK() bool { return true }

func (d *homeFailoverTestDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	idx := int(d.seq.Add(1)) - 1
	if idx >= len(d.auths) {
		return nil, &Error{Code: "auth_not_found", Message: "no more auths", HTTPStatus: http.StatusNotFound}
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: d.auths[idx]})
}

func (*homeFailoverTestDispatcher) AbortAmbiguousDispatch() {}

func TestHomeExecuteOncePropagatesCrossAccountFailoverMetadata(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{
		RequestRetry: 1,
		Home:         internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeFailoverTestDispatcher{
		auths: []Auth{
			{ID: "home-ag-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-ag-b", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{
		provider: "antigravity",
		fails: map[string]error{
			"home-ag-a": &Error{Code: "quota_exceeded", Message: "429", HTTPStatus: http.StatusTooManyRequests},
		},
	}
	mgr.RegisterExecutor(exec)

	if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{}); errExec != nil {
		t.Fatalf("Home Execute() error = %v", errExec)
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 2 || exec.calls[0] != "home-ag-a" || exec.calls[1] != "home-ag-b" {
		t.Fatalf("Home redispatch calls = %v, want [home-ag-a home-ag-b]", exec.calls)
	}
	if flagA, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flagA {
		t.Fatal("first Home attempt home-ag-a unexpectedly set CrossAccountFailoverMetadataKey")
	}
	if flagB, _ := exec.meta[1][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flagB {
		t.Fatalf("Home redispatch attempt home-ag-b did not receive CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[1])
	}
}

type keepaliveTestPluginScheduler struct {
	pickAuthID string
	calls      atomic.Int32
}

func (p *keepaliveTestPluginScheduler) HasScheduler() bool { return true }

func (p *keepaliveTestPluginScheduler) PickAuth(_ context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	p.calls.Add(1)
	return pluginapi.SchedulerPickResponse{
		Handled: true,
		AuthID:  p.pickAuthID,
	}, true, nil
}

func TestAntigravityKeepaliveGuardBeforePluginScheduler(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return now },
	})

	mgr := NewManager(nil, selector, nil)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	authA := &Auth{ID: "auth-plugin-ka-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "auth-plugin-ka-b", Provider: "antigravity", Status: StatusActive}
	for _, a := range []*Auth{authA, authB} {
		if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
			t.Fatalf("register %s: %v", a.ID, errReg)
		}
		id := a.ID
		registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}

	// Plugin scheduler always tries to pick authA; Antigravity keepalives must bypass it.
	plugin := &keepaliveTestPluginScheduler{pickAuthID: authA.ID}
	mgr.SetPluginScheduler(plugin)

	// 1. Unbound keepalive must be rejected with zero plugin calls and zero upstream requests.
	unboundKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"never bound"}]}]}}`)
	if _, errUnbound := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: unboundKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: unboundKeepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-plugin-ka"},
	}); errUnbound == nil {
		t.Fatal("unbound keepalive with plugin scheduler succeeded, want rejection")
	}
	if plugin.calls.Load() != 0 {
		t.Fatalf("plugin scheduler was invoked %d times for unbound keepalive, want 0", plugin.calls.Load())
	}
	exec.mu.Lock()
	if len(exec.calls) != 0 {
		t.Fatalf("executor was called %v for unbound keepalive, want 0 calls", exec.calls)
	}
	exec.mu.Unlock()

	// 2. Bind an LCP conversation on authB, then send a fork-like trimmed "." keepalive.
	// It must route read-only to authB (not plugin's authA), preserve the bound CanonicalSessionIDMetadataKey,
	// and never mutate LCP TTL or AccessNumber.
	ns := lcpAffinityNamespace("antigravity", "gemini-4-carbon-high", map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-plugin-ka"})
	boundTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"plugin session start"}]},
		{"role":"model","parts":[{"text":"plugin reply"}]},
		{"role":"user","parts":[{"text":"plugin follow up"}]}
	]}}`))
	bindRes := selector.matcher.BindWithResult(ns, boundTurns, authB.ID)

	now = now.Add(9 * time.Minute)
	forkLikeKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[
		{"role":"user","parts":[{"text":"plugin session start"}]},
		{"role":"model","parts":[{"text":"plugin reply"}]},
		{"role":"user","parts":[{"text":"."}]}
	]}}`)
	if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: forkLikeKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: forkLikeKeepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-plugin-ka"},
	}); errKA != nil {
		t.Fatalf("bound fork-like keepalive Execute() error = %v", errKA)
	}
	if plugin.calls.Load() != 0 {
		t.Fatalf("plugin scheduler was invoked %d times for Antigravity keepalive, want 0", plugin.calls.Load())
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 1 || exec.calls[0] != authB.ID {
		t.Fatalf("bound keepalive calls = %v, want [%s]", exec.calls, authB.ID)
	}
	if gotSID, _ := exec.meta[0][cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); gotSID != bindRes.SessionID {
		t.Fatalf("fork-like keepalive CanonicalSessionIDMetadataKey = %q, want stored bound session %q", gotSID, bindRes.SessionID)
	}
	// Verify TTL was not refreshed by keepalive (expires after original 10m TTL).
	now = now.Add(2 * time.Minute)
	if _, stillLive := selector.matcher.Peek(ns, boundTurns); stillLive {
		t.Fatal("keepalive unexpectedly refreshed LCP TTL")
	}
}

type homeKeepaliveTrackingDispatcher struct {
	mu         sync.Mutex
	calls      int
	sessionIDs []string
	headers    []http.Header
	auths      []Auth
}

func (*homeKeepaliveTrackingDispatcher) HeartbeatOK() bool { return true }

func (d *homeKeepaliveTrackingDispatcher) RPopAuth(_ context.Context, _ string, sessionID string, headers http.Header, _ int) ([]byte, error) {
	d.mu.Lock()
	idx := d.calls
	d.calls++
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.headers = append(d.headers, headers.Clone())
	d.mu.Unlock()
	if idx >= len(d.auths) {
		return nil, &Error{Code: "auth_not_found", Message: "no more auths", HTTPStatus: http.StatusNotFound}
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: d.auths[idx]})
}

func (*homeKeepaliveTrackingDispatcher) AbortAmbiguousDispatch() {}

func TestAntigravityKeepaliveGuardInHomeDispatchAndLCP(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return now },
	})

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeKeepaliveTrackingDispatcher{
		auths: []Auth{
			{ID: "home-ka-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-ka-a", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	// 1. Unbound LCP keepalive in Home mode must reject with zero Home RPC, zero upstream calls, and zero home-pending entries.
	unboundLCPKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"unbound home ping"}]}]}}`)
	if _, errUnbound := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: unboundLCPKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: unboundLCPKeepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-ka"},
	}); errUnbound == nil {
		t.Fatal("unbound Home LCP keepalive succeeded, want rejection")
	}
	// 2. Unbound explicit sessionId keepalive in Home mode must also reject with zero Home RPC.
	unboundExplicitKeepalive := []byte(`{"request":{"sessionId":"never-seen-home-sess","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errExplicit := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: unboundExplicitKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: unboundExplicitKeepalive,
	}); errExplicit == nil {
		t.Fatal("unbound Home explicit keepalive succeeded, want rejection")
	}
	disp.mu.Lock()
	if disp.calls != 0 {
		t.Fatalf("Home RPopAuth called %d times for unbound keepalives, want 0", disp.calls)
	}
	disp.mu.Unlock()
	ns := lcpAffinityNamespace("gemini", "gemini-4-carbon-high", map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-ka"})
	unboundTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, unboundLCPKeepalive)
	if _, okPending := selector.matcher.Peek(ns, unboundTurns); okPending {
		t.Fatal("unbound Home LCP keepalive created a home-pending entry in LCP matcher")
	}

	// 3. Execute Turn 1 in Home mode to create a genuine bound LCP session, then send a fork-like "." keepalive.
	turn1 := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"home session start"}]},
		{"role":"model","parts":[{"text":"home reply"}]},
		{"role":"user","parts":[{"text":"home follow up"}]}
	]}}`)
	if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: turn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-ka"},
	}); err1 != nil {
		t.Fatalf("Turn 1 Home Execute() error = %v", err1)
	}
	disp.mu.Lock()
	boundSessionID := disp.sessionIDs[0]
	disp.mu.Unlock()
	if boundSessionID == "" {
		t.Fatal("Turn 1 did not populate Home canonical session ID")
	}

	now = now.Add(9 * time.Minute)
	forkLikeKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[
		{"role":"user","parts":[{"text":"home session start"}]},
		{"role":"model","parts":[{"text":"home reply"}]},
		{"role":"user","parts":[{"text":"."}]}
	]}}`)
	if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: forkLikeKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: forkLikeKeepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-ka"},
	}); errKA != nil {
		t.Fatalf("bound Home fork-like keepalive Execute() error = %v", errKA)
	}

	disp.mu.Lock()
	defer disp.mu.Unlock()
	if disp.calls != 2 {
		t.Fatalf("Home RPopAuth calls = %d, want 2 (turn1 + bound keepalive)", disp.calls)
	}
	if disp.sessionIDs[1] != boundSessionID {
		t.Fatalf("Home keepalive dispatched sessionID = %q, want stored bound session %q", disp.sessionIDs[1], boundSessionID)
	}
	if gotNodeKind := disp.headers[1].Get("X-Node-Kind"); gotNodeKind != "" {
		t.Fatalf("Home keepalive unexpectedly set X-Node-Kind=%q, want empty", gotNodeKind)
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if gotCanon, _ := exec.meta[1][cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); gotCanon != boundSessionID {
		t.Fatalf("Home keepalive executor CanonicalSessionIDMetadataKey = %q, want %q", gotCanon, boundSessionID)
	}

	// Verify Home keepalive did NOT refresh LCP TTL (expires after original 10m TTL).
	now = now.Add(2 * time.Minute)
	turn1Turns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, turn1)
	if _, stillLive := selector.matcher.Peek(ns, turn1Turns); stillLive {
		t.Fatal("Home keepalive unexpectedly refreshed LCP TTL")
	}
}

func TestHomeExecuteOnceSkippedNoModelAuthDoesNotTriggerCrossAccountFailover(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	noModelID := "home-skip-no-model"
	validID := "home-valid-first-exec"
	reg.RegisterClient(noModelID, "copilot", []*registry.ModelInfo{{ID: "unrelated-other-model", SourceModelID: "unrelated-other-model"}})
	reg.RegisterClient(validID, "copilot", []*registry.ModelInfo{{ID: "gemini-4-carbon-high", SourceModelID: "gemini-4-carbon-high"}})
	t.Cleanup(func() {
		reg.UnregisterClient(noModelID)
		reg.UnregisterClient(validID)
	})

	mgr := NewManager(nil, nil, nil)
	mgr.SetConfig(&internalconfig.Config{
		RequestRetry: 1,
	})
	disp := &homeFailoverTestDispatcher{
		auths: []Auth{
			{ID: noModelID, Provider: "copilot", Status: StatusActive},
			{ID: validID, Provider: "copilot", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "copilot"}
	mgr.RegisterExecutor(exec)

	retryLimit := 1
	if _, errExec := mgr.executeHomeOnce(context.Background(), []string{"copilot"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
	}, cliproxyexecutor.Options{}, false, 2, &retryLimit); errExec != nil {
		t.Fatalf("executeHomeOnce() error = %v", errExec)
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 1 || exec.calls[0] != validID {
		t.Fatalf("Home executor calls = %v, want [%s]", exec.calls, validID)
	}
	if flag, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
		t.Fatalf("first actually-executed Home auth %s falsely received CrossAccountFailoverMetadataKey after skipped no-model auth; meta=%#v", validID, exec.meta[0])
	}
}

func TestHomeLCPCrossAccountTransitionPropagatesAcrossSubsequentTurns(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeFailoverTestDispatcher{
		auths: []Auth{
			{ID: "home-lcp-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-lcp-b", Provider: "antigravity", Status: StatusActive},
			{ID: "home-lcp-b", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
	turn2 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]},{"role":"model","parts":[{"text":"reply 1"}]},{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
	turn3 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]},{"role":"model","parts":[{"text":"reply 1"}]},{"role":"user","parts":[{"text":"turn 2"}]},{"role":"model","parts":[{"text":"reply 2"}]},{"role":"user","parts":[{"text":"turn 3"}]}]}}`)

	for i, payload := range [][]byte{turn1, turn2, turn3} {
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-lcp-xa"},
		}); errExec != nil {
			t.Fatalf("turn %d Home Execute() error = %v", i+1, errExec)
		}
	}

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 3 || exec.calls[0] != "home-lcp-a" || exec.calls[1] != "home-lcp-b" || exec.calls[2] != "home-lcp-b" {
		t.Fatalf("Home LCP calls = %v, want [home-lcp-a home-lcp-b home-lcp-b]", exec.calls)
	}
	if flag0, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag0 {
		t.Fatal("Turn 1 on Account A unexpectedly set CrossAccountFailoverMetadataKey")
	}
	if flag1, _ := exec.meta[1][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag1 {
		t.Fatalf("Turn 2 A->B Home LCP transition did not set CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[1])
	}
	if flag2, _ := exec.meta[2][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag2 {
		t.Fatalf("Turn 3 subsequent turn on B did not retain CrossAccountFailoverMetadataKey from Home LCP; meta=%#v", exec.meta[2])
	}
}

func TestAntigravityHomeKeepaliveRejectsHomePendingAndAuthlessAlias(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return now },
	})

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeKeepaliveTrackingDispatcher{
		auths: []Auth{
			{ID: "home-ka-should-not-run", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	// 1. Seed a "home-pending" LCP binding (simulating an in-flight/failed Turn 1 that never bound a real auth).
	ns := lcpAffinityNamespace("gemini", "gemini-4-carbon-high", map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-pending-ka"})
	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"pending start"}]},{"role":"model","parts":[{"text":"pending reply"}]},{"role":"user","parts":[{"text":"pending follow up"}]}]}}`)
	pendingRes := selector.matcher.BindWithResult(ns, cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, turn1), "home-pending")
	if pendingRes.SessionID == "" {
		t.Fatal("failed to seed home-pending LCP entry")
	}

	// Keepalive matching LCP fingerprints of a home-pending entry must be rejected.
	lcpKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"pending start"}]},{"role":"model","parts":[{"text":"pending reply"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errPendingLCP := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: lcpKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: lcpKeepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-pending-ka"},
	}); errPendingLCP == nil {
		t.Fatal("keepalive matching home-pending LCP entry succeeded, want rejection")
	}

	// Keepalive referencing the home-pending sessionID via its normalized explicit session:... alias
	// must actually look up the seeded alias/LCP entry and still reject because it is home-pending.
	explicitPendingKeepalive := []byte(`{"request":{"sessionId":"sess-pending-explicit","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	pendingInfo, okPendingInfo := cliproxysession.ExtractSessionInfo(nil, explicitPendingKeepalive, nil)
	if !okPendingInfo || pendingInfo.SessionID != "session:sess-pending-explicit" {
		t.Fatalf("ExtractSessionInfo(explicitPendingKeepalive) = (%+v, %v), want session:sess-pending-explicit", pendingInfo, okPendingInfo)
	}
	mgr.homeSessionAliases.canonicalWithAliases(pendingRes.SessionID, pendingInfo.SessionID, nil, time.Hour, time.Now())
	if entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), pendingInfo.SessionID); !okEntry || entry.canonical != pendingRes.SessionID {
		t.Fatalf("homeSessionAliases.peekEntry(%q) = (%+v, %v), want canonical=%q", pendingInfo.SessionID, entry, okEntry, pendingRes.SessionID)
	}
	if pendingAuths, _, okPeekPending := selector.matcher.PeekSession(pendingRes.SessionID); !okPeekPending || len(pendingAuths) != 1 || pendingAuths[0] != "home-pending" {
		t.Fatalf("matcher.PeekSession(%q) = (%v, %v), want ([home-pending], true)", pendingRes.SessionID, pendingAuths, okPeekPending)
	}
	if _, errPendingExplicit := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: explicitPendingKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: explicitPendingKeepalive,
	}); errPendingExplicit == nil {
		t.Fatal("keepalive matching home-pending explicit sessionId succeeded, want rejection")
	}

	// 2. Seed an auth-less entry in homeSessionAliases using the exact normalized session:... key.
	authlessAliasKeepalive := []byte(`{"request":{"sessionId":"sess-authless-alias","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	authlessInfo, okAuthlessInfo := cliproxysession.ExtractSessionInfo(nil, authlessAliasKeepalive, nil)
	if !okAuthlessInfo || authlessInfo.SessionID != "session:sess-authless-alias" {
		t.Fatalf("ExtractSessionInfo(authlessAliasKeepalive) = (%+v, %v), want session:sess-authless-alias", authlessInfo, okAuthlessInfo)
	}
	mgr.homeSessionAliases.canonicalWithAliases("session:sess-authless-canon", authlessInfo.SessionID, nil, time.Hour, time.Now())
	if entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), authlessInfo.SessionID); !okEntry || entry.canonical != "session:sess-authless-canon" || entry.authID != "" {
		t.Fatalf("homeSessionAliases.peekEntry(%q) = (%+v, %v), want canonical=%q with empty authID", authlessInfo.SessionID, entry, okEntry, "session:sess-authless-canon")
	}
	if _, errAuthless := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: authlessAliasKeepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: authlessAliasKeepalive,
	}); errAuthless == nil {
		t.Fatal("keepalive matching auth-less homeSessionAliases entry succeeded, want rejection")
	}

	disp.mu.Lock()
	if disp.calls != 0 {
		t.Fatalf("Home RPopAuth called %d times for pending/authless keepalives, want 0", disp.calls)
	}
	disp.mu.Unlock()
	exec.mu.Lock()
	if len(exec.calls) != 0 {
		t.Fatalf("executor called %v for pending/authless keepalives, want 0", exec.calls)
	}
	exec.mu.Unlock()
}

func TestAntigravityHomeKeepaliveRejectsMismatchedDispatchedAuth(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return now },
	})

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	// Turn 1 binds session to auth-a; keepalive dispatch misbehaves and returns auth-b.
	disp := &homeKeepaliveTrackingDispatcher{
		auths: []Auth{
			{ID: "home-pin-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-pin-b", Provider: "antigravity", Status: StatusActive},
		},
	}
	execReg := executionregistry.New()
	mgr.PublishHomeDispatch(disp, execReg, 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"pin start"}]},{"role":"model","parts":[{"text":"pin reply"}]},{"role":"user","parts":[{"text":"pin next"}]}]}}`)
	if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: turn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-pin"},
	}); err1 != nil {
		t.Fatalf("Turn 1 Home Execute() error = %v", err1)
	}

	keepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"pin start"}]},{"role":"model","parts":[{"text":"pin reply"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
	_, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: keepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: keepalive,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-pin"},
	})
	if errKA == nil {
		t.Fatal("Home keepalive with mismatched auth B succeeded, want rejection")
	}
	exec.mu.Lock()
	if len(exec.calls) != 1 || exec.calls[0] != "home-pin-a" {
		exec.mu.Unlock()
		t.Fatalf("upstream executor calls = %v, want only [home-pin-a] (0 keepalive calls)", exec.calls)
	}
	exec.mu.Unlock()
	if active := execReg.FreezeInFlight(time.Time{}).Executions; len(active) != 0 {
		t.Fatalf("Home execution scopes leaked after keepalive mismatch rejection: %v", active)
	}
}

func TestAntigravityUnboundKeepaliveRejectedWhenAntigravityCandidatesFilteredOutInMixedRouting(t *testing.T) {
	for _, withPlugin := range []bool{false, true} {
		name := "without_plugin"
		if withPlugin {
			name = "with_plugin"
		}
		t.Run(name, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				TTL:      10 * time.Minute,
			})
			defer selector.Stop()

			mgr := NewManager(nil, selector, nil)
			agExec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			geminiExec := &recordingAntigravityTestExecutor{provider: "gemini"}
			mgr.RegisterExecutor(agExec)
			mgr.RegisterExecutor(geminiExec)

			// Antigravity auth is disabled (filtered out before selector.Pick), while Gemini auth is active.
			agAuth := &Auth{ID: "ag-filtered-out-" + name, Provider: "antigravity", Status: StatusActive, Disabled: true}
			gemAuth := &Auth{ID: "gem-active-" + name, Provider: "gemini", Status: StatusActive}
			for _, a := range []*Auth{agAuth, gemAuth} {
				if _, errReg := mgr.Register(context.Background(), a); errReg != nil {
					t.Fatalf("register %s: %v", a.ID, errReg)
				}
				id := a.ID
				prov := a.Provider
				registry.GetGlobalRegistry().RegisterClient(id, prov, []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			}

			var plugin *keepaliveTestPluginScheduler
			if withPlugin {
				plugin = &keepaliveTestPluginScheduler{pickAuthID: gemAuth.ID}
				mgr.SetPluginScheduler(plugin)
			}

			unboundKeepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"never bound mixed"}]}]}}`)
			_, errKA := mgr.Execute(context.Background(), []string{"antigravity", "gemini"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: unboundKeepalive,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: unboundKeepalive,
				Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-mixed-filtered"},
			})
			if errKA == nil {
				t.Fatal("unbound Antigravity keepalive succeeded via Gemini fallback, want rejection")
			}
			if plugin != nil && plugin.calls.Load() != 0 {
				t.Fatalf("plugin scheduler called %d times for unbound Antigravity keepalive, want 0", plugin.calls.Load())
			}
			agExec.mu.Lock()
			geminiExec.mu.Lock()
			agCount, gemCount := len(agExec.calls), len(geminiExec.calls)
			geminiExec.mu.Unlock()
			agExec.mu.Unlock()
			if agCount != 0 || gemCount != 0 {
				t.Fatalf("expected 0 upstream calls, got antigravity=%d gemini=%d", agCount, gemCount)
			}
		})
	}
}

type homePrepareFailExecutor struct {
	recordingAntigravityTestExecutor
	prepareErrByAuth map[string]error
	execErrByAuth    map[string]error
}

func (e *homePrepareFailExecutor) ShouldPrepareRequestAuth(auth *Auth) bool {
	if auth == nil {
		return false
	}
	_, fail := e.prepareErrByAuth[auth.ID]
	return fail
}

func (e *homePrepareFailExecutor) PrepareRequestAuth(_ context.Context, auth *Auth) (*Auth, error) {
	if errPrep, ok := e.prepareErrByAuth[auth.ID]; ok {
		return auth, errPrep
	}
	return auth, nil
}

func (e *homePrepareFailExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	resp, errExec := e.recordingAntigravityTestExecutor.Execute(ctx, auth, req, opts)
	if errExec != nil {
		return resp, errExec
	}
	if errInjected, ok := e.execErrByAuth[auth.ID]; ok {
		return cliproxyexecutor.Response{}, errInjected
	}
	return resp, nil
}

func (e *homePrepareFailExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.meta = append(e.meta, cloneRequestMetadata(opts.Metadata))
	errInjected := e.execErrByAuth[auth.ID]
	e.mu.Unlock()
	if errInjected != nil {
		return nil, errInjected
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"ok":true}`)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func TestHomeExecuteOnceFailedPrepareOrInterceptorDoesNotTriggerCrossAccountFailover(t *testing.T) {
	t.Run("prepareHomeRequestAuth failure does not mark first executed auth as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{RequestRetry: 1})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-prep-fail-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-prep-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
			prepareErrByAuth: map[string]error{
				"home-prep-fail-a": &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "token refresh failed"},
			},
		}
		mgr.RegisterExecutor(exec)

		retryLimit := 1
		if _, errExec := mgr.executeHomeOnce(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{}, false, 2, &retryLimit); errExec != nil {
			t.Fatalf("executeHomeOnce() error = %v", errExec)
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 1 || exec.calls[0] != "home-prep-ok-b" {
			t.Fatalf("executor calls = %v, want [home-prep-ok-b]", exec.calls)
		}
		if flag, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatalf("first executed auth after failed prepareHomeRequestAuth falsely set CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[0])
		}
	})

	t.Run("interceptor credential refusal does not mark first executed auth as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{RequestRetry: 1})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-int-refused-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-int-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
		}
		mgr.RegisterExecutor(exec)

		opts := cliproxyexecutor.Options{
			RequestAfterAuthInterceptor: func(_ context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
				if id, _ := req.Metadata[cliproxyexecutor.SelectedAuthMetadataKey].(string); id == "home-int-refused-a" {
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{
						Terminate:      true,
						TerminateScope: "credential",
						StatusCode:     http.StatusForbidden,
						ResponseBody:   []byte("refused"),
					}
				}
				return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
			},
		}

		retryLimit := 1
		if _, errExec := mgr.executeHomeOnce(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, opts, false, 2, &retryLimit); errExec != nil {
			t.Fatalf("executeHomeOnce() error = %v", errExec)
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 1 || exec.calls[0] != "home-int-ok-b" {
			t.Fatalf("executor calls = %v, want [home-int-ok-b]", exec.calls)
		}
		if flag, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatalf("first executed auth after interceptor refusal falsely set CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[0])
		}
	})

	t.Run("actual upstream failure on auth A still marks failover to auth B as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{RequestRetry: 1})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-exec-fail-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-exec-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
			execErrByAuth: map[string]error{
				"home-exec-fail-a": &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream 503"},
			},
		}
		mgr.RegisterExecutor(exec)

		retryLimit := 1
		if _, errExec := mgr.executeHomeOnce(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{}, false, 2, &retryLimit); errExec != nil {
			t.Fatalf("executeHomeOnce() error = %v", errExec)
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 2 || exec.calls[0] != "home-exec-fail-a" || exec.calls[1] != "home-exec-ok-b" {
			t.Fatalf("executor calls = %v, want [home-exec-fail-a home-exec-ok-b]", exec.calls)
		}
		if flag0, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag0 {
			t.Fatal("first attempt home-exec-fail-a unexpectedly set CrossAccountFailoverMetadataKey")
		}
		if flag1, _ := exec.meta[1][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag1 {
			t.Fatalf("failover attempt home-exec-ok-b did not receive CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[1])
		}
	})
}

type homeHierarchyTrackingDispatcher struct {
	mu           sync.Mutex
	calls        int
	sessionIDs   []string
	pinnedAuthID []string
	auths        []Auth
}

func (*homeHierarchyTrackingDispatcher) HeartbeatOK() bool { return true }

func (d *homeHierarchyTrackingDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return nil, &Error{Code: "home_unavailable", Message: "unexpected legacy RPopAuth call"}
}

func (d *homeHierarchyTrackingDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, sessionID string, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pinnedAuthID string) ([]byte, error) {
	d.mu.Lock()
	idx := d.calls
	d.calls++
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.pinnedAuthID = append(d.pinnedAuthID, pinnedAuthID)
	d.mu.Unlock()
	if idx >= len(d.auths) {
		return nil, &Error{Code: "auth_not_found", Message: "no more auths", HTTPStatus: http.StatusNotFound}
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: d.auths[idx]})
}

func (*homeHierarchyTrackingDispatcher) AbortAmbiguousDispatch() {}

func TestAntigravityHomeKeepaliveRequiresSameVerifiedBindingAndRejectsConflicts(t *testing.T) {
	t.Run("does not mix canonical session from auth-less alias with auth from different alias", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()

		mgr := NewManager(nil, selector, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{{ID: "home-auth-b", Provider: "antigravity", Status: StatusActive}},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		keepalive := []byte(`{"request":{"sessionId":"sess-alias-1","labels":{"prompt_cache_keep_alive":"true","cascade_id":"cascade-alias-2"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		info, okInfo := cliproxysession.ExtractSessionInfo(nil, keepalive, nil)
		if !okInfo || info.SessionID == "" || len(info.AliasSessionIDs) == 0 {
			t.Fatalf("ExtractSessionInfo() = (%+v, %v), want primary + cascade alias", info, okInfo)
		}

		now := time.Now()
		// Seed auth-less alias for primary -> session:canon-1, and a verified binding for cascade alias -> (session:canon-2, home-auth-b).
		mgr.homeSessionAliases.canonicalWithAliases("session:canon-1", info.SessionID, nil, time.Hour, now)
		mgr.homeSessionAliases.bindAuth("session:canon-2", info.AliasSessionIDs[0], "", nil, "home-auth-b", "antigravity", false, time.Hour, now)

		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: keepalive,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v, want success pinned to verified (session:canon-2, home-auth-b)", errExec)
		}

		disp.mu.Lock()
		defer disp.mu.Unlock()
		if disp.calls != 1 {
			t.Fatalf("Home dispatch calls = %d, want 1", disp.calls)
		}
		if disp.sessionIDs[0] != "session:canon-2" || disp.pinnedAuthID[0] != "home-auth-b" {
			t.Fatalf("Home dispatch = (session=%q, pinned=%q), want (session:canon-2, home-auth-b)", disp.sessionIDs[0], disp.pinnedAuthID[0])
		}
	})

	t.Run("rejects conflicting real bindings across multiple aliases before Home RPC", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			canon2 string
			auth2  string
		}{
			{name: "different canonical and auth", canon2: "session:canon-2", auth2: "home-auth-b"},
			{name: "different canonical same auth", canon2: "session:canon-2", auth2: "home-auth-a"},
			{name: "same canonical different auth", canon2: "session:canon-1", auth2: "home-auth-b"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &RoundRobinSelector{},
					TTL:      10 * time.Minute,
				})
				defer selector.Stop()

				mgr := NewManager(nil, selector, nil)
				mgr.SetConfig(&internalconfig.Config{
					Home: internalconfig.HomeConfig{Enabled: true},
				})
				disp := &homeHierarchyTrackingDispatcher{
					auths: []Auth{{ID: "home-auth-a", Provider: "antigravity", Status: StatusActive}},
				}
				mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
				exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
				mgr.RegisterExecutor(exec)

				keepalive := []byte(`{"request":{"sessionId":"sess-conflict-1","labels":{"prompt_cache_keep_alive":"true","cascade_id":"cascade-conflict-2"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
				info, okInfo := cliproxysession.ExtractSessionInfo(nil, keepalive, nil)
				if !okInfo || info.SessionID == "" || len(info.AliasSessionIDs) == 0 {
					t.Fatalf("ExtractSessionInfo() = (%+v, %v), want primary + cascade alias", info, okInfo)
				}

				now := time.Now()
				if tc.canon2 == "session:canon-1" {
					// Seed conflicting auth on the same canonical ID across homeSessionAliases and LCP matcher.
					ns := lcpAffinityNamespace("antigravity", "gemini-4-carbon-high", map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-same-canon-conflict"})
					lcpTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"same canon conflict seed"}]}]}}`))
					lcpBind := selector.matcher.BindWithResult(ns, lcpTurns, tc.auth2)
					if lcpBind.SessionID == "" {
						t.Fatal("failed to seed LCP binding for same-canonical conflict test")
					}
					mgr.homeSessionAliases.bindAuth(lcpBind.SessionID, info.SessionID, "", nil, "home-auth-a", "antigravity", false, time.Hour, now)
				} else {
					mgr.homeSessionAliases.bindAuth("session:canon-1", info.SessionID, "", nil, "home-auth-a", "antigravity", false, time.Hour, now)
					mgr.homeSessionAliases.bindAuth(tc.canon2, info.AliasSessionIDs[0], "", nil, tc.auth2, "antigravity", false, time.Hour, now)
				}

				if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: keepalive,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					OriginalRequest: keepalive,
				}); errExec == nil {
					t.Fatal("keepalive with conflicting alias bindings succeeded, want rejection before RPC")
				}

				disp.mu.Lock()
				calls := disp.calls
				disp.mu.Unlock()
				if calls != 0 {
					t.Fatalf("Home dispatch called %d times on conflicting aliases, want 0", calls)
				}
			})
		}
	})
}

func TestAntigravityHomeKeepaliveLCPTransitionBindsToLatestNotLexicographic(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: func() time.Time { return now },
	})

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	// auth-a < auth-z lexicographically; Turn 1 runs on auth-a, Turn 2 transitions to auth-z,
	// and keepalive must pin to auth-z (never silently pinning back to auth-a).
	disp := &homeHierarchyTrackingDispatcher{
		auths: []Auth{
			{ID: "home-lcp-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-lcp-z", Provider: "antigravity", Status: StatusActive},
			{ID: "home-lcp-z", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"lcp turn 1"}]}]}}`)
	turn2 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"lcp turn 1"}]},{"role":"model","parts":[{"text":"lcp reply 1"}]},{"role":"user","parts":[{"text":"lcp turn 2"}]}]}}`)

	for i, payload := range [][]byte{turn1, turn2} {
		now = now.Add(time.Minute)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-a-to-z"},
		}); errExec != nil {
			t.Fatalf("turn %d Execute() error = %v", i+1, errExec)
		}
	}

	disp.mu.Lock()
	lcpSessionID := disp.sessionIDs[0]
	disp.mu.Unlock()
	if lcpSessionID == "" {
		t.Fatal("Turn 1 did not establish an LCP session ID")
	}

	// Verify both prefixes are still live/unexpired in LCP matcher.
	authIDs, _, okPeek := selector.matcher.PeekSession(lcpSessionID)
	if !okPeek || len(authIDs) != 2 || authIDs[0] != "home-lcp-z" || authIDs[1] != "home-lcp-a" {
		t.Fatalf("matcher.PeekSession(%q) = (%v, %v), want ([home-lcp-z home-lcp-a], true)", lcpSessionID, authIDs, okPeek)
	}

	// Send an explicit-session keepalive referencing the LCP session via CanonicalSessionIDMetadataKey.
	keepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: keepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: keepalive,
		Metadata: map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: lcpSessionID,
		},
	}); errKA != nil {
		t.Fatalf("keepalive Execute() error = %v, want pinned to latest auth home-lcp-z", errKA)
	}

	disp.mu.Lock()
	defer disp.mu.Unlock()
	if disp.calls != 3 {
		t.Fatalf("Home dispatch calls = %d, want 3", disp.calls)
	}
	if disp.pinnedAuthID[2] != "home-lcp-z" {
		t.Fatalf("keepalive pinnedAuthID = %q, want home-lcp-z (not lexicographic home-lcp-a)", disp.pinnedAuthID[2])
	}
	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.calls) != 3 || exec.calls[2] != "home-lcp-z" {
		t.Fatalf("executor calls = %v, want [home-lcp-a home-lcp-z home-lcp-z]", exec.calls)
	}
	if xa, _ := exec.meta[2][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
		t.Fatalf("keepalive after A->B transition did not propagate CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[2])
	}
}

func TestAntigravityHomeExplicitSessionSuccessEnablesSubsequentKeepalive(t *testing.T) {
	for _, withSelector := range []bool{true, false} {
		name := "with_affinity_selector"
		if !withSelector {
			name = "without_affinity_selector"
		}
		t.Run(name, func(t *testing.T) {
			var selector Selector
			if withSelector {
				s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &RoundRobinSelector{},
					TTL:      10 * time.Minute,
				})
				defer s.Stop()
				selector = s
			}

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-explicit-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-explicit-a", Provider: "antigravity", Status: StatusActive},
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			turn1 := []byte(`{"request":{"sessionId":"explicit-home-sess-1","contents":[{"role":"user","parts":[{"text":"hello explicit home"}]}]}}`)
			if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: turn1,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: turn1,
			}); err1 != nil {
				t.Fatalf("Turn 1 explicit Home Execute() error = %v", err1)
			}

			keepalive := []byte(`{"request":{"sessionId":"explicit-home-sess-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: keepalive,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: keepalive,
			}); errKA != nil {
				t.Fatalf("subsequent explicit Home keepalive Execute() error = %v, want success pinned to home-explicit-a", errKA)
			}

			disp.mu.Lock()
			defer disp.mu.Unlock()
			if disp.calls != 2 {
				t.Fatalf("Home dispatch calls = %d, want 2", disp.calls)
			}
			if disp.sessionIDs[1] != "session:explicit-home-sess-1" {
				t.Fatalf("keepalive Home sessionID = %q, want session:explicit-home-sess-1", disp.sessionIDs[1])
			}
			if disp.pinnedAuthID[1] != "home-explicit-a" {
				t.Fatalf("keepalive Home pinnedAuthID = %q, want home-explicit-a", disp.pinnedAuthID[1])
			}
			exec.mu.Lock()
			defer exec.mu.Unlock()
			if len(exec.calls) != 2 || exec.calls[0] != "home-explicit-a" || exec.calls[1] != "home-explicit-a" {
				t.Fatalf("executor calls = %v, want [home-explicit-a home-explicit-a]", exec.calls)
			}
		})
	}
}

func TestHomeExecuteStreamFailedPrepareOrInterceptorDoesNotTriggerCrossAccountFailover(t *testing.T) {
	t.Run("prepareHomeRequestAuth failure does not mark first streamed auth as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{
			RequestRetry: 1,
			Home:         internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-stream-prep-fail-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-stream-prep-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
			prepareErrByAuth: map[string]error{
				"home-stream-prep-fail-a": &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "token refresh failed"},
			},
		}
		mgr.RegisterExecutor(exec)

		streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 1 || exec.calls[0] != "home-stream-prep-ok-b" {
			t.Fatalf("executor calls = %v, want [home-stream-prep-ok-b]", exec.calls)
		}
		if flag, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatalf("first streamed auth after failed prepareHomeRequestAuth falsely set CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[0])
		}
	})

	t.Run("interceptor credential refusal does not mark first streamed auth as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{
			RequestRetry: 1,
			Home:         internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-stream-int-refused-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-stream-int-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
		}
		mgr.RegisterExecutor(exec)

		opts := cliproxyexecutor.Options{
			Stream: true,
			RequestAfterAuthInterceptor: func(_ context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
				if id, _ := req.Metadata[cliproxyexecutor.SelectedAuthMetadataKey].(string); id == "home-stream-int-refused-a" {
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{
						Terminate:      true,
						TerminateScope: "credential",
						StatusCode:     http.StatusForbidden,
						ResponseBody:   []byte("refused"),
					}
				}
				return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
			},
		}

		streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 1 || exec.calls[0] != "home-stream-int-ok-b" {
			t.Fatalf("executor calls = %v, want [home-stream-int-ok-b]", exec.calls)
		}
		if flag, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag {
			t.Fatalf("first streamed auth after interceptor refusal falsely set CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[0])
		}
	})

	t.Run("actual upstream stream failure on auth A still marks failover to auth B as cross-account", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{
			RequestRetry: 1,
			Home:         internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeFailoverTestDispatcher{
			auths: []Auth{
				{ID: "home-stream-exec-fail-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-stream-exec-ok-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &homePrepareFailExecutor{
			recordingAntigravityTestExecutor: recordingAntigravityTestExecutor{provider: "antigravity"},
			execErrByAuth: map[string]error{
				"home-stream-exec-fail-a": &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "upstream 503"},
			},
		}
		mgr.RegisterExecutor(exec)

		streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 2 || exec.calls[0] != "home-stream-exec-fail-a" || exec.calls[1] != "home-stream-exec-ok-b" {
			t.Fatalf("executor calls = %v, want [home-stream-exec-fail-a home-stream-exec-ok-b]", exec.calls)
		}
		if flag0, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); flag0 {
			t.Fatal("first stream attempt home-stream-exec-fail-a unexpectedly set CrossAccountFailoverMetadataKey")
		}
		if flag1, _ := exec.meta[1][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !flag1 {
			t.Fatalf("stream failover attempt home-stream-exec-ok-b did not receive CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[1])
		}
	})
}

func TestAntigravityKeepaliveOnResultPrefersMetadataMarkerOverStrippedPayload(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()
	selector.cache.Stop()
	selector.cache = newSessionCacheWithOptions(10*time.Minute, defaultMaxSessionEntries, func() time.Time { return now })

	authA := &Auth{ID: "auth-ka-marker-a", Provider: "antigravity", Status: StatusActive}
	authB := &Auth{ID: "auth-ka-marker-b", Provider: "antigravity", Status: StatusActive}
	auths := []*Auth{authA, authB}

	// 1. Normal turn binds explicit session to authA at T0.
	turn1Payload := []byte(`{"request":{"sessionId":"ka-marker-sess","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	picked1, err1 := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1Payload,
		Metadata:        map[string]any{},
	}, auths)
	if err1 != nil || picked1 == nil || picked1.ID != authA.ID {
		t.Fatalf("Turn 1 Pick() = (%v, %v), want %q", picked1, err1, authA.ID)
	}

	// 2. Advance to T0+9m and select a keepalive; selection records internal keepalive marker.
	now = now.Add(9 * time.Minute)
	keepalivePayload := []byte(`{"request":{"sessionId":"ka-marker-sess","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	kaOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: keepalivePayload,
		Metadata:        map[string]any{},
	}
	pickedKA, errKA := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", kaOpts, auths)
	if errKA != nil || pickedKA == nil || pickedKA.ID != authA.ID {
		t.Fatalf("Keepalive Pick() = (%v, %v), want %q", pickedKA, errKA, authA.ID)
	}
	if !isAntigravityKeepaliveMarked(kaOpts.Metadata) {
		t.Fatal("Keepalive Pick() did not record internal keepalive metadata marker")
	}

	// 3. Simulate a post-selection interceptor stripping labels from OriginalRequest.
	kaOpts.OriginalRequest = []byte(`{"request":{"sessionId":"ka-marker-sess","contents":[{"role":"user","parts":[{"text":"."}]}]}}`)

	// Failure result must NOT delete the binding.
	selector.OnResult(Result{
		AuthID:   authA.ID,
		Provider: "antigravity",
		Model:    "gemini-4-carbon-high",
		Success:  false,
		Error:    &Error{Code: "upstream_error", HTTPStatus: http.StatusServiceUnavailable},
		Options:  kaOpts,
	})
	cacheKey := "antigravity::session:ka-marker-sess::gemini-4-carbon-high"
	if gotID, ok := selector.cache.Get(cacheKey); !ok || gotID != authA.ID {
		t.Fatalf("keepalive OnResult(failure) deleted binding after payload labels were stripped: got (%q, %v)", gotID, ok)
	}

	// Success result must NOT refresh TTL beyond the original T0+10m expiration.
	selector.OnResult(Result{
		AuthID:   authA.ID,
		Provider: "antigravity",
		Model:    "gemini-4-carbon-high",
		Success:  true,
		Options:  kaOpts,
	})
	now = now.Add(2 * time.Minute)
	if gotID, stillLive := selector.cache.Get(cacheKey); stillLive {
		t.Fatalf("keepalive OnResult(success) unexpectedly refreshed TTL after payload labels were stripped: got %q", gotID)
	}
}

func TestAntigravityHomeAliasMergeBeforeFailedRPCDoesNotFabricateBinding(t *testing.T) {
	for _, preseedUnverifiedC1 := range []bool{true, false} {
		name := "unseen_c1_merged_with_verified_c2"
		if preseedUnverifiedC1 {
			name = "existing_unverified_c1_merged_with_verified_c2"
		}
		t.Run(name, func(t *testing.T) {
			mgr := NewManager(nil, nil, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			// Empty auth list causes Home RPC itself to fail right after alias canonicalization/merge.
			disp := &homeHierarchyTrackingDispatcher{}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			now := time.Now()
			// Seed verified (C2, home-merge-auth-a).
			mgr.homeSessionAliases.bindAuth("session:verified-c2", "session:verified-c2", "", nil, "home-merge-auth-a", "antigravity", false, time.Hour, now)
			if preseedUnverifiedC1 {
				// Seed unverified C1 (no verified auth).
				mgr.homeSessionAliases.canonicalWithAliases("session:unverified-c1", "", nil, time.Hour, now)
			}

			// Normal request carries both C1 (primary sessionId) and C2 (cascade_id alias),
			// merging them before Home RPC, and then Home RPC fails before any execution succeeds.
			combined := []byte(`{"request":{"sessionId":"unverified-c1","labels":{"cascade_id":"verified-c2"},"contents":[{"role":"user","parts":[{"text":"merge before failed rpc"}]}]}}`)
			if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: combined,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: combined,
			}); errExec == nil {
				t.Fatal("combined Execute() succeeded, want simulated Home RPC failure")
			}

			disp.mu.Lock()
			callsAfterFailedRPC := disp.calls
			disp.mu.Unlock()
			if callsAfterFailedRPC != 1 {
				t.Fatalf("Home dispatch calls after failed RPC = %d, want 1", callsAfterFailedRPC)
			}

			c1Entry, okC1Entry := mgr.homeSessionAliases.peekEntry(time.Now(), "session:unverified-c1")
			if okC1Entry && c1Entry.isVerifiedFor("session:unverified-c1") {
				t.Fatalf("failed RPC merge fabricated verified binding for unverified C1: %+v", c1Entry)
			}
			if preseedUnverifiedC1 && okC1Entry && c1Entry.authID != "" {
				t.Fatalf("unverified C1 canonical group unexpectedly inherited authID %q from C2: %+v", c1Entry.authID, c1Entry)
			}

			// A subsequent C1-only keepalive must NOT bind to home-merge-auth-a.
			c1Keepalive := []byte(`{"request":{"sessionId":"unverified-c1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: c1Keepalive,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: c1Keepalive,
			}); errKA == nil {
				t.Fatal("C1-only keepalive succeeded after failed alias merge, want rejection before RPC")
			}

			disp.mu.Lock()
			callsAfterKeepalive := disp.calls
			disp.mu.Unlock()
			if callsAfterKeepalive != callsAfterFailedRPC {
				t.Fatalf("Home dispatch called %d times total, want %d (0 RPCs for unverified C1 keepalive)", callsAfterKeepalive, callsAfterFailedRPC)
			}

			// In both cases (existing unverified C1 and unseen C1), pre-RPC merge must NOT
			// destroy the existing verified (C2, home-merge-auth-a) binding: C2-only keepalive
			// must still succeed and pin to home-merge-auth-a.
			c2Entry, okC2Entry := mgr.homeSessionAliases.peekEntry(time.Now(), "session:verified-c2")
			if !okC2Entry || !c2Entry.isVerifiedFor("session:verified-c2") || c2Entry.authID != "home-merge-auth-a" {
				t.Fatalf("pre-RPC merge damaged existing verified C2 binding: ok=%v entry=%+v", okC2Entry, c2Entry)
			}
			disp.mu.Lock()
			disp.auths = []Auth{
				{ID: "home-merge-auth-a", Provider: "antigravity", Status: StatusActive},
				{ID: "home-merge-auth-a", Provider: "antigravity", Status: StatusActive},
			}
			disp.mu.Unlock()
			c2Keepalive := []byte(`{"request":{"sessionId":"verified-c2","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errC2 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: c2Keepalive,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: c2Keepalive,
			}); errC2 != nil {
				t.Fatalf("verified C2-only keepalive failed = %v, want success", errC2)
			}
		})
	}
}

func TestAntigravityHomeImplicitLCPKeepaliveResolvesLatestBindingAndIgnoresAuthlessAlias(t *testing.T) {
	t.Run("shorter newer trajectory on B wins over longer older trajectory on A and auth-less alias cannot hijack canonical", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()
		selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return now },
		})

		mgr := NewManager(nil, selector, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{
				{ID: "home-lcp-fresh-b", Provider: "antigravity", Status: StatusActive},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		callerMeta := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-longer-older-a"}
		ns := lcpAffinityNamespace("gemini", "gemini-4-carbon-high", callerMeta)

		longOlder := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"shared root prompt"}]},{"role":"model","parts":[{"text":"shared root reply"}]},{"role":"user","parts":[{"text":"deeper older follow-up"}]},{"role":"model","parts":[{"text":"deeper older answer"}]}]}}`)
		shortNewer := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"shared root prompt"}]},{"role":"model","parts":[{"text":"shared root reply"}]}]}}`)
		longTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, longOlder)
		shortTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, shortNewer)

		// T0: Auth A binds the longer older 4-turn trajectory.
		resA := selector.matcher.BindWithResult(ns, longTurns, "home-lcp-stale-a")
		if resA.SessionID == "" {
			t.Fatal("failed to bind longer older trajectory on A")
		}
		// T0+1m: Auth B binds the shorter newer 2-turn trajectory on the exact same LCP session.
		now = now.Add(time.Minute)
		resB := selector.matcher.BindWithResult(ns, shortTurns, "home-lcp-fresh-b")
		if resB.SessionID != resA.SessionID {
			t.Fatalf("expected shared LCP session ID, got A=%q B=%q", resA.SessionID, resB.SessionID)
		}

		// Confirm the underlying fingerprint peek indeed returns the longer older group A.
		keepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"shared root prompt"}]},{"role":"model","parts":[{"text":"shared root reply"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
		kaTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, keepalive)
		kaFPs, kaMinLen, kaTails, kaEnv := selector.matcher.PrepareExt(kaTurns)
		rawPeek, okRaw := selector.matcher.PeekFingerprintsWithContext(ns, kaFPs, kaTails, kaEnv, kaMinLen)
		if !okRaw || rawPeek.AuthID != "home-lcp-stale-a" {
			t.Fatalf("PeekFingerprintsWithContext() = (%+v, %v), want raw longest-prefix match on home-lcp-stale-a", rawPeek, okRaw)
		}

		// Seed an auth-less alias attempting to rewrite the LCP session ID to a different canonical ID.
		mgr.homeSessionAliases.canonicalWithAliases("session:rogue-authless-canon", resA.SessionID, nil, time.Hour, time.Now())

		if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: keepalive,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-longer-older-a"},
		}); errKA != nil {
			t.Fatalf("implicit LCP keepalive Execute() error = %v, want pinned to latest auth home-lcp-fresh-b", errKA)
		}

		disp.mu.Lock()
		defer disp.mu.Unlock()
		if disp.calls != 1 {
			t.Fatalf("Home dispatch calls = %d, want 1", disp.calls)
		}
		if disp.pinnedAuthID[0] != "home-lcp-fresh-b" {
			t.Fatalf("keepalive pinnedAuthID = %q, want home-lcp-fresh-b (never stale longer-prefix A)", disp.pinnedAuthID[0])
		}
		if disp.sessionIDs[0] != resA.SessionID {
			t.Fatalf("keepalive sessionID = %q, want original LCP session %q (auth-less alias must not overwrite canonical)", disp.sessionIDs[0], resA.SessionID)
		}
		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.calls) != 1 || exec.calls[0] != "home-lcp-fresh-b" {
			t.Fatalf("executor calls = %v, want [home-lcp-fresh-b]", exec.calls)
		}
		if xa, _ := exec.meta[0][cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool); !xa {
			t.Fatalf("keepalive did not propagate CrossAccountFailoverMetadataKey; meta=%#v", exec.meta[0])
		}
	})

	t.Run("rejects implicit LCP keepalive before RPC when verified explicit alias disagrees", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 13, 10, 0, 0, time.UTC)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()
		selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return now },
		})

		mgr := NewManager(nil, selector, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{{ID: "home-lcp-fresh-b", Provider: "antigravity", Status: StatusActive}},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		callerMeta := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-alias-conflict"}
		ns := lcpAffinityNamespace("gemini", "gemini-4-carbon-high", callerMeta)
		turns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"conflict root"}]},{"role":"model","parts":[{"text":"conflict reply"}]}]}}`))
		res := selector.matcher.BindWithResult(ns, turns, "home-lcp-fresh-b")
		mgr.homeSessionAliases.bindAuth(res.SessionID, res.SessionID, "", nil, "home-lcp-conflict-c", "antigravity", false, time.Hour, time.Now())

		keepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"conflict root"}]},{"role":"model","parts":[{"text":"conflict reply"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
		kaTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, keepalive)
		kaFPs, kaMinLen, kaTails, kaEnv := selector.matcher.PrepareExt(kaTurns)
		if _, okPeek := selector.matcher.PeekFingerprintsWithContext(ns, kaFPs, kaTails, kaEnv, kaMinLen); !okPeek {
			t.Fatal("expected LCP fingerprint peek hit before alias conflict rejection")
		}
		if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: keepalive,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-alias-conflict"},
		}); errKA == nil {
			t.Fatal("implicit LCP keepalive with conflicting verified alias succeeded, want rejection before RPC")
		}

		disp.mu.Lock()
		calls := disp.calls
		disp.mu.Unlock()
		if calls != 0 {
			t.Fatalf("Home dispatch calls = %d, want 0", calls)
		}
	})

	t.Run("local Pick implicit LCP keepalive also resolves latest binding B over longer older A", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 13, 20, 0, 0, time.UTC)
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()
		selector.matcher = cliproxysession.NewMerklePrefixMatcherWithConfig(cliproxysession.MerklePrefixMatcherConfig{
			TTL:     10 * time.Minute,
			NowFunc: func() time.Time { return now },
		})

		authA := &Auth{ID: "local-lcp-stale-a", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "local-lcp-fresh-b", Provider: "antigravity", Status: StatusActive}
		callerMeta := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-local-lcp-longer-a"}
		ns := lcpAffinityNamespace("antigravity", "gemini-4-carbon-high", callerMeta)

		longTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"local root"}]},{"role":"model","parts":[{"text":"local reply"}]},{"role":"user","parts":[{"text":"local deeper"}]}]}}`))
		shortTurns := cliproxysession.ExtractCanonicalTurns(sdktranslator.FormatAntigravity, []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"local root"}]},{"role":"model","parts":[{"text":"local reply"}]}]}}`))
		selector.matcher.BindWithResult(ns, longTurns, authA.ID)
		now = now.Add(time.Minute)
		selector.matcher.BindWithResult(ns, shortTurns, authB.ID)

		keepalive := []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"local root"}]},{"role":"model","parts":[{"text":"local reply"}]},{"role":"user","parts":[{"text":"."}]}]}}`)
		picked, errPick := selector.Pick(context.Background(), "antigravity", "gemini-4-carbon-high", cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-local-lcp-longer-a"},
		}, []*Auth{authA, authB})
		if errPick != nil || picked == nil || picked.ID != authB.ID {
			t.Fatalf("local keepalive Pick() = (%v, %v), want %q", picked, errPick, authB.ID)
		}
	})
}

func TestAntigravityHomeKeepaliveDoesNotShareBindingViaMessageHash(t *testing.T) {
	for _, tc := range []struct {
		name           string
		withSelector   bool
		caller1Scope   string
		caller2Scope   string
		directHomeExec bool
		expectMsgSID   bool
	}{
		{
			name:           "bare_msg_hash_without_selector",
			withSelector:   false,
			directHomeExec: true,
			expectMsgSID:   true,
		},
		{
			name:           "bare_msg_hash_with_selector_and_no_caller_scope",
			withSelector:   true,
			directHomeExec: true,
			expectMsgSID:   true,
		},
		{
			name:         "unscoped_derived_hash_without_selector",
			withSelector: false,
		},
		{
			name:         "with_selector_distinct_caller_scopes",
			withSelector: true,
			caller1Scope: "independent-caller-1",
			caller2Scope: "independent-caller-2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selector Selector
			if tc.withSelector {
				s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &RoundRobinSelector{},
					TTL:      10 * time.Minute,
				})
				defer s.Stop()
				selector = s
			}

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-msg-hash-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-msg-hash-a", Provider: "antigravity", Status: StatusActive},
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			// Caller 1 sends opening text without any explicit session ID.
			caller1Turn := []byte(`{"contents":[{"role":"user","parts":[{"text":"shared generic hello prompt"}]}]}`)
			msgHash, _ := extractMessageHashIDs(caller1Turn)
			if msgHash == "" {
				t.Fatal("expected non-empty msg: hash for caller1Turn")
			}
			opts1 := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: caller1Turn,
			}
			if tc.caller1Scope != "" {
				opts1.Metadata = map[string]any{cliproxyexecutor.CallerScopeMetadataKey: tc.caller1Scope}
			}
			req1 := cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: caller1Turn,
			}
			var err1 error
			if tc.directHomeExec {
				_, err1 = mgr.executeHome(context.Background(), []string{"antigravity"}, req1, opts1, false)
			} else {
				_, err1 = mgr.Execute(context.Background(), []string{"antigravity"}, req1, opts1)
			}
			if err1 != nil {
				t.Fatalf("Caller 1 execution error = %v", err1)
			}

			disp.mu.Lock()
			gotTurn1SID := disp.sessionIDs[0]
			disp.mu.Unlock()
			if tc.expectMsgSID && gotTurn1SID != msgHash {
				t.Fatalf("Caller 1 Home dispatch sessionID = %q, want msg hash %q", gotTurn1SID, msgHash)
			}
			if entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), msgHash); okEntry && entry.isVerifiedFor(msgHash) {
				t.Fatalf("unauthenticated msg: hash %q was erroneously registered as verified Home binding: %+v", msgHash, entry)
			}
			if tc.caller1Scope == "" && gotTurn1SID != "" {
				if entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), gotTurn1SID); okEntry && entry.isVerifiedFor(gotTurn1SID) {
					t.Fatalf("unauthenticated content hash %q was erroneously registered as verified Home binding: %+v", gotTurn1SID, entry)
				}
			}

			// Independent Caller 2 sends a keepalive with identical opening text and no explicit session ID.
			caller2Keepalive := []byte(`{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"shared generic hello prompt"}]}]}`)
			opts2 := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: caller2Keepalive,
			}
			if tc.caller2Scope != "" {
				opts2.Metadata = map[string]any{cliproxyexecutor.CallerScopeMetadataKey: tc.caller2Scope}
			}
			req2 := cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: caller2Keepalive,
			}
			var err2 error
			if tc.directHomeExec {
				_, err2 = mgr.executeHome(context.Background(), []string{"antigravity"}, req2, opts2, false)
			} else {
				_, err2 = mgr.Execute(context.Background(), []string{"antigravity"}, req2, opts2)
			}
			if err2 == nil {
				t.Fatal("Caller 2 keepalive succeeded via shared content hash, want rejection before RPC")
			}

			disp.mu.Lock()
			calls := disp.calls
			disp.mu.Unlock()
			if calls != 1 {
				t.Fatalf("Home dispatch calls = %d, want 1 (0 RPCs for Caller 2 keepalive)", calls)
			}
		})
	}
}

func TestAntigravityHomeConcurrentExplicitCompletionsNeverDiverge(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeHierarchyTrackingDispatcher{
		auths: []Auth{
			{ID: "home-conc-a", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	payload := []byte(`{"request":{"sessionId":"conc-sess-1","labels":{"cascade_id":"conc-cascade-1"},"contents":[{"role":"user","parts":[{"text":"concurrent turn"}]}]}}`)
	keepalive := []byte(`{"request":{"sessionId":"conc-sess-1","labels":{"prompt_cache_keep_alive":"true","cascade_id":"conc-cascade-1"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)

	for round := 0; round < 64; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		for _, authID := range []string{"home-conc-a", "home-conc-b"} {
			aid := authID
			go func() {
				defer wg.Done()
				<-start
				mgr.reportHomeResult(context.Background(), Result{
					AuthID:   aid,
					Provider: "antigravity",
					Model:    "gemini-4-carbon-high",
					Success:  true,
					Options: cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatAntigravity,
						OriginalRequest: payload,
						Metadata: map[string]any{
							cliproxyexecutor.CanonicalSessionIDMetadataKey: "session:conc-sess-1",
						},
					},
				}, &Auth{ID: aid, Provider: "antigravity", Status: StatusActive})
			}()
		}
		close(start)
		wg.Wait()

		res := mgr.resolveHomeDispatchSession(cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata:        map[string]any{},
		})
		if !res.keepaliveBound || (res.matchedLCPAuthID != "home-conc-a" && res.matchedLCPAuthID != "home-conc-b") {
			t.Fatalf("round %d: keepalive entered conflict/unbound state after concurrent completions: %+v", round, res)
		}
		if !res.crossAccount {
			t.Fatalf("round %d: expected crossAccount=true after concurrent A/B completions, got %+v", round, res)
		}
	}

	// Execute a real keepalive matching whichever winner won the final round.
	finalRes := mgr.resolveHomeDispatchSession(cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: keepalive,
		Metadata:        map[string]any{},
	})
	disp.mu.Lock()
	disp.auths = []Auth{{ID: finalRes.matchedLCPAuthID, Provider: "antigravity", Status: StatusActive}}
	disp.mu.Unlock()
	if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: keepalive,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: keepalive,
	}); errKA != nil {
		t.Fatalf("final keepalive Execute() error = %v", errKA)
	}
}

type retainingAntigravityWSExecutor struct {
	mu    sync.Mutex
	calls []string
	meta  []map[string]any
	fails map[int]error
}

func (*retainingAntigravityWSExecutor) Identifier() string { return "antigravity" }

func (e *retainingAntigravityWSExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if lifecycle, ok := opts.ExecutionLifecycle.(interface{ Retain() }); ok {
		lifecycle.Retain()
	}
	e.mu.Lock()
	idx := len(e.calls)
	e.calls = append(e.calls, auth.ID)
	e.meta = append(e.meta, cloneRequestMetadata(opts.Metadata))
	errFail := e.fails[idx]
	e.mu.Unlock()
	if errFail != nil {
		return cliproxyexecutor.Response{}, errFail
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (*retainingAntigravityWSExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (*retainingAntigravityWSExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (*retainingAntigravityWSExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (*retainingAntigravityWSExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestAntigravityHomeReusedWebsocketSelectionDoesNotDropOrLeakKeepaliveFlag(t *testing.T) {
	t.Run("keepalive turn reusing normal WS selection retains keepalive flag", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{
				{ID: "home-ws-auth-a", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"websockets": "true"}},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &retainingAntigravityWSExecutor{
			fails: map[int]error{
				// Turn 2 (keepalive) returns a 503 failure; because the keepalive flag must NOT be dropped,
				// reportHomeResult must NOT unbind the session.
				1: &Error{Code: "upstream_error", HTTPStatus: http.StatusServiceUnavailable, Message: "keepalive 503"},
			},
		}
		mgr.RegisterExecutor(exec)

		wsCtx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

		// Turn 1: Normal WS turn creates and retains the HomeDispatchSelection.
		turn1 := []byte(`{"request":{"sessionId":"ws-drop-sess-1","contents":[{"role":"user","parts":[{"text":"ws turn 1"}]}]}}`)
		if _, err1 := mgr.Execute(wsCtx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: turn1,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
			Metadata: map[string]any{
				cliproxyexecutor.ExecutionSessionMetadataKey: "ws-exec-drop-1",
			},
		}); err1 != nil {
			t.Fatalf("Turn 1 WS Execute() error = %v", err1)
		}

		// Turn 2: Keepalive WS turn reuses the retained selection AND interceptor strips labels from OriginalRequest.
		keepalive := []byte(`{"request":{"sessionId":"ws-drop-sess-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		_, _ = mgr.Execute(wsCtx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: keepalive,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata: map[string]any{
				cliproxyexecutor.ExecutionSessionMetadataKey: "ws-exec-drop-1",
			},
			RequestAfterAuthInterceptor: func(_ context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
				// Strip keepalive labels from payload to prove the per-request metadata marker is preserved.
				return cliproxyexecutor.RequestAfterAuthInterceptResponse{
					Body: []byte(`{"request":{"sessionId":"ws-drop-sess-1","contents":[{"role":"user","parts":[{"text":"."}]}]}}`),
				}
			},
		})

		disp.mu.Lock()
		calls := disp.calls
		disp.mu.Unlock()
		if calls != 1 {
			t.Fatalf("Home dispatch calls = %d, want 1 (Turn 2 must reuse retained WS selection)", calls)
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.meta) != 2 {
			t.Fatalf("executor calls = %d, want 2", len(exec.meta))
		}
		if isAntigravityKeepaliveMarked(exec.meta[0]) {
			t.Fatalf("Turn 1 (normal) unexpectedly had keepalive metadata marker: %#v", exec.meta[0])
		}
		if !isAntigravityKeepaliveMarked(exec.meta[1]) {
			t.Fatalf("Turn 2 (keepalive reusing normal WS selection) dropped keepalive metadata marker: %#v", exec.meta[1])
		}
		// Binding must remain intact after keepalive failure.
		entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), "session:ws-drop-sess-1")
		if !okEntry || entry.authID != "home-ws-auth-a" {
			t.Fatalf("binding after failed keepalive = (%+v, %v), want preserved auth home-ws-auth-a", entry, okEntry)
		}
	})

	t.Run("normal turn reusing keepalive WS selection does not inherit keepalive flag", func(t *testing.T) {
		mgr := NewManager(nil, nil, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{
				{ID: "home-ws-auth-b", Provider: "antigravity", Status: StatusActive, Attributes: map[string]string{"websockets": "true"}},
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &retainingAntigravityWSExecutor{}
		mgr.RegisterExecutor(exec)

		// Pre-bind session:ws-leak-sess-1 -> home-ws-auth-b so the first WS turn can be a keepalive.
		mgr.homeSessionAliases.bindAuth("session:ws-leak-sess-1", "session:ws-leak-sess-1", "", nil, "home-ws-auth-b", "antigravity", false, time.Hour, time.Now())

		wsCtx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())

		// Turn 1 (WS keepalive): dispatches a fresh HomeDispatchSelection and retains it.
		keepalive := []byte(`{"request":{"sessionId":"ws-leak-sess-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if _, errKA := mgr.Execute(wsCtx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: keepalive,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: keepalive,
			Metadata: map[string]any{
				cliproxyexecutor.ExecutionSessionMetadataKey: "ws-exec-leak-1",
			},
		}); errKA != nil {
			t.Fatalf("Turn 1 WS keepalive Execute() error = %v", errKA)
		}

		// Turn 2 (normal WS turn): reuses the selection retained by Turn 1 and introduces a new cascade alias.
		normalTurn := []byte(`{"request":{"sessionId":"ws-leak-sess-1","labels":{"cascade_id":"ws-leak-cascade-2"},"contents":[{"role":"user","parts":[{"text":"normal follow-up"}]}]}}`)
		if _, errNormal := mgr.Execute(wsCtx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: normalTurn,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: normalTurn,
			Metadata: map[string]any{
				cliproxyexecutor.ExecutionSessionMetadataKey: "ws-exec-leak-1",
			},
		}); errNormal != nil {
			t.Fatalf("Turn 2 normal WS Execute() error = %v", errNormal)
		}

		disp.mu.Lock()
		calls := disp.calls
		disp.mu.Unlock()
		if calls != 1 {
			t.Fatalf("Home dispatch calls = %d, want 1 (Turn 2 must reuse retained WS selection)", calls)
		}

		exec.mu.Lock()
		defer exec.mu.Unlock()
		if len(exec.meta) != 2 {
			t.Fatalf("executor calls = %d, want 2", len(exec.meta))
		}
		if !isAntigravityKeepaliveMarked(exec.meta[0]) {
			t.Fatalf("Turn 1 (keepalive) missing keepalive metadata marker: %#v", exec.meta[0])
		}
		if isAntigravityKeepaliveMarked(exec.meta[1]) {
			t.Fatalf("Turn 2 (normal reusing keepalive WS selection) leaked keepalive metadata marker: %#v", exec.meta[1])
		}
		// Because Turn 2 was a normal turn, recordHomeSessionBinding must have verified its new cascade alias.
		entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), "session:ws-leak-cascade-2")
		if !okEntry || !entry.isVerifiedFor("session:ws-leak-cascade-2") || entry.authID != "home-ws-auth-b" {
			t.Fatalf("normal Turn 2 did not record verified binding for new alias (possible leaked keepalive flag): entry=(%+v, %v)", entry, okEntry)
		}
	})
}

func TestAntigravityCountTokensDoesNotCreateOrOverwriteSessionBindings(t *testing.T) {
	t.Run("Home mode CountTokens never overwrites, unbinds, or creates generation session bindings", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()

		mgr := NewManager(nil, selector, nil)
		mgr.SetConfig(&internalconfig.Config{
			Home: internalconfig.HomeConfig{Enabled: true},
		})
		disp := &homeHierarchyTrackingDispatcher{
			auths: []Auth{
				{ID: "home-ct-auth-a", Provider: "antigravity", Status: StatusActive}, // Turn 1 generation
				{ID: "home-ct-auth-b", Provider: "antigravity", Status: StatusActive}, // CountTokens on bound session
				{ID: "home-ct-auth-a", Provider: "antigravity", Status: StatusActive}, // Failed CountTokens on bound session
			},
		}
		mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		boundPayload := []byte(`{"request":{"sessionId":"ct-home-bound-1","contents":[{"role":"user","parts":[{"text":"gen turn 1"}]}]}}`)
		if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		}); err1 != nil {
			t.Fatalf("Turn 1 Execute() error = %v", err1)
		}

		// CountTokens on auth B with the same sessionId must NOT overwrite A -> B.
		if _, errCT1 := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		}); errCT1 != nil {
			t.Fatalf("ExecuteCount(auth-b) error = %v", errCT1)
		}

		// Failing CountTokens on auth A must NOT unbind A.
		exec.mu.Lock()
		exec.fails = map[string]error{"home-ct-auth-a": &Error{Code: "upstream_error", HTTPStatus: http.StatusServiceUnavailable, Message: "count_tokens 503"}}
		exec.mu.Unlock()
		_, _ = mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		})
		exec.mu.Lock()
		exec.fails = nil
		exec.mu.Unlock()

		// CountTokens on an unbound session must NOT create a new verified binding.
		disp.mu.Lock()
		disp.auths = append(disp.auths,
			Auth{ID: "home-ct-auth-b", Provider: "antigravity", Status: StatusActive}, // CountTokens on unbound session
			Auth{ID: "home-ct-auth-a", Provider: "antigravity", Status: StatusActive}, // Subsequent keepalive for bound session
		)
		disp.calls = len(disp.auths) - 2
		disp.mu.Unlock()
		unboundPayload := []byte(`{"request":{"sessionId":"ct-home-unbound-1","contents":[{"role":"user","parts":[{"text":"count only"}]}]}}`)
		if _, errCT3 := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: unboundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: unboundPayload,
		}); errCT3 != nil {
			t.Fatalf("ExecuteCount(unbound) error = %v", errCT3)
		}

		// Keepalive for bound session must still pin to home-ct-auth-a.
		boundKA := []byte(`{"request":{"sessionId":"ct-home-bound-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if _, errKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundKA,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundKA,
		}); errKA != nil {
			t.Fatalf("bound keepalive Execute() error = %v, want pinned to home-ct-auth-a", errKA)
		}

		disp.mu.Lock()
		callsAfterBoundKA := disp.calls
		lastPinned := disp.pinnedAuthID[len(disp.pinnedAuthID)-1]
		disp.mu.Unlock()
		if lastPinned != "home-ct-auth-a" {
			t.Fatalf("keepalive pinnedAuthID = %q, want home-ct-auth-a (CountTokens must not rebind to B)", lastPinned)
		}

		// Keepalive for unbound session must still be rejected before Home RPC.
		unboundKA := []byte(`{"request":{"sessionId":"ct-home-unbound-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if _, errUnboundKA := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: unboundKA,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: unboundKA,
		}); errUnboundKA == nil {
			t.Fatal("keepalive for CountTokens-only session succeeded, want rejection before RPC")
		}
		disp.mu.Lock()
		finalCalls := disp.calls
		disp.mu.Unlock()
		if finalCalls != callsAfterBoundKA {
			t.Fatalf("Home dispatch calls after unbound keepalive = %d, want %d (0 RPCs)", finalCalls, callsAfterBoundKA)
		}
	})

	t.Run("Local mode CountTokens never overwrites or creates session affinity bindings", func(t *testing.T) {
		selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
			Fallback: &RoundRobinSelector{},
			TTL:      10 * time.Minute,
		})
		defer selector.Stop()

		mgr := NewManager(nil, selector, nil)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		authA := &Auth{ID: "local-ct-auth-a", Provider: "antigravity", Status: StatusActive}
		authB := &Auth{ID: "local-ct-auth-b", Provider: "antigravity", Status: StatusActive}
		if _, errA := mgr.Register(context.Background(), authA); errA != nil {
			t.Fatalf("register authA: %v", errA)
		}
		if _, errB := mgr.Register(context.Background(), authB); errB != nil {
			t.Fatalf("register authB: %v", errB)
		}
		for _, id := range []string{authA.ID, authB.ID} {
			registry.GetGlobalRegistry().RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
			clientID := id
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(clientID) })
		}

		// Turn 1 binds local-ct-sess-1 to authA.
		boundPayload := []byte(`{"request":{"sessionId":"local-ct-sess-1","contents":[{"role":"user","parts":[{"text":"local turn 1"}]}]}}`)
		if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		}); err1 != nil {
			t.Fatalf("Turn 1 Execute() error = %v", err1)
		}
		cacheKey := "mixed::session:local-ct-sess-1::gemini-4-carbon-high"
		boundID, okBound := selector.cache.Get(cacheKey)
		if !okBound || boundID == "" {
			t.Fatalf("expected initial local binding for %s, got (%q, %v)", cacheKey, boundID, okBound)
		}
		otherID := authB.ID
		if boundID == authB.ID {
			otherID = authA.ID
		}

		// Force CountTokens onto the other credential while keeping original bound session.
		if _, errCT := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
			Metadata:        map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: otherID},
		}); errCT != nil {
			t.Fatalf("local ExecuteCount(other auth) error = %v", errCT)
		}
		if afterID, okAfter := selector.cache.Get(cacheKey); !okAfter || afterID != boundID {
			t.Fatalf("local binding after CountTokens on %q = (%q, %v), want preserved %q", otherID, afterID, okAfter, boundID)
		}

		// CountTokens on an unbound session must NOT create any SessionCache binding.
		unboundPayload := []byte(`{"request":{"sessionId":"local-ct-unbound-1","contents":[{"role":"user","parts":[{"text":"count only"}]}]}}`)
		if _, errCTUnbound := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: unboundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: unboundPayload,
		}); errCTUnbound != nil {
			t.Fatalf("local ExecuteCount(unbound) error = %v", errCTUnbound)
		}
		if createdID, okCreated := selector.cache.Get("mixed::session:local-ct-unbound-1::gemini-4-carbon-high"); okCreated {
			t.Fatalf("local CountTokens unexpectedly created SessionCache binding %q", createdID)
		}
		// Keepalive for unbound CountTokens-only session must be rejected.
		unboundKA := []byte(`{"request":{"sessionId":"local-ct-unbound-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if _, errKAUnbound := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: unboundKA,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: unboundKA,
		}); errKAUnbound == nil {
			t.Fatal("local keepalive for CountTokens-only session succeeded, want rejection")
		}
	})
}

type blockingHomeTestExecutor struct {
	provider      string
	entered       chan struct{}
	release       chan struct{}
	enterOnce     sync.Once
	mu            sync.Mutex
	executedAuths []string
}

func (e *blockingHomeTestExecutor) Identifier() string { return e.provider }

func (e *blockingHomeTestExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.executedAuths = append(e.executedAuths, auth.ID)
	callCount := len(e.executedAuths)
	e.mu.Unlock()
	if callCount == 1 {
		e.enterOnce.Do(func() { close(e.entered) })
		<-e.release
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *blockingHomeTestExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *blockingHomeTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *blockingHomeTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"totalTokens":1}`)}, nil
}

func (e *blockingHomeTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

type sessionSelectiveHomeDispatcher struct {
	mu           sync.Mutex
	calls        int
	sessionIDs   []string
	pinnedAuthID []string
	bySession    map[string]Auth
}

func (d *sessionSelectiveHomeDispatcher) HeartbeatOK() bool       { return true }
func (d *sessionSelectiveHomeDispatcher) AbortAmbiguousDispatch() {}

func (d *sessionSelectiveHomeDispatcher) RPopAuth(ctx context.Context, model, sessionID string, headers http.Header, authCount int) ([]byte, error) {
	return d.RPopAuthWithSessionHierarchy(ctx, model, sessionID, "", headers, authCount, "", nil, nil, "")
}

func (d *sessionSelectiveHomeDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _, sessionID, _ string, _ http.Header, _ int, _ string, _ *int, _ []string, pinnedAuthID string) ([]byte, error) {
	d.mu.Lock()
	d.calls++
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.pinnedAuthID = append(d.pinnedAuthID, pinnedAuthID)
	selected, ok := d.bySession[sessionID]
	d.mu.Unlock()
	if !ok {
		return nil, &Error{Code: "auth_not_found", Message: "no auth available", HTTPStatus: http.StatusServiceUnavailable}
	}
	rawAuth, errMarshal := json.Marshal(selected)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return rawAuth, nil
}

func TestAntigravityHomeConcurrentAliasMergeDoesNotPromoteUnverifiedAliasOnCompletion(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &sessionSelectiveHomeDispatcher{
		bySession: map[string]Auth{
			"session:concurrent-c2": {ID: "home-conc-auth-a", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &blockingHomeTestExecutor{
		provider: "antigravity",
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	mgr.RegisterExecutor(exec)

	// Seed unverified C1 before Request 1 starts.
	mgr.homeSessionAliases.canonicalWithAliases("session:concurrent-c1", "", nil, time.Hour, time.Now())

	// Request 1 carries ONLY C2, dispatches with canonicalSessionID=session:concurrent-c2,
	// and pauses inside executor.Execute before completing.
	c2Payload := []byte(`{"request":{"sessionId":"concurrent-c2","contents":[{"role":"user","parts":[{"text":"c2 turn 1"}]}]}}`)
	req1Done := make(chan error, 1)
	go func() {
		_, err1 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: c2Payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: c2Payload,
		})
		req1Done <- err1
	}()
	select {
	case <-exec.entered:
	case err1 := <-req1Done:
		t.Fatalf("Request 1 Execute() returned before entering executor: %v", err1)
	}

	// While Request 1 is in-flight, Request 2 carries BOTH C1 (primary) and C2 (alias),
	// merging unverified C2 into unverified C1 before failing Home RPC.
	mergePayload := []byte(`{"request":{"sessionId":"concurrent-c1","labels":{"cascade_id":"concurrent-c2"},"contents":[{"role":"user","parts":[{"text":"merge race"}]}]}}`)
	if _, err2 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: mergePayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: mergePayload,
	}); err2 == nil {
		close(exec.release)
		<-req1Done
		t.Fatal("Request 2 merge Execute() succeeded, want Home RPC failure")
	}

	// Confirm the concurrent pre-RPC merge actually placed C2 under C1's unverified group.
	midEntry, okMid := mgr.homeSessionAliases.peekEntry(time.Now(), "session:concurrent-c2")
	if !okMid || midEntry.canonical != "session:concurrent-c1" {
		close(exec.release)
		<-req1Done
		t.Fatalf("expected concurrent pre-RPC merge to point C2 at unverified C1, got ok=%v entry=%+v", okMid, midEntry)
	}

	// Allow Request 1 (dispatched with canonical=session:concurrent-c2) to complete on home-conc-auth-a.
	close(exec.release)
	if err1 := <-req1Done; err1 != nil {
		t.Fatalf("Request 1 Execute() error = %v", err1)
	}

	// C2 must be verified on home-conc-auth-a with canonical session:concurrent-c2.
	c2Entry, okC2 := mgr.homeSessionAliases.peekEntry(time.Now(), "session:concurrent-c2")
	if !okC2 || c2Entry.canonical != "session:concurrent-c2" || !c2Entry.isVerifiedFor("session:concurrent-c2") || c2Entry.authID != "home-conc-auth-a" {
		t.Fatalf("C2 binding after completion = (ok=%v, %+v), want verified canonical=session:concurrent-c2 auth=home-conc-auth-a", okC2, c2Entry)
	}
	// C1 must NOT be promoted to verified!
	c1Entry, okC1 := mgr.homeSessionAliases.peekEntry(time.Now(), "session:concurrent-c1")
	if okC1 && (c1Entry.isVerifiedFor("session:concurrent-c1") || isRealHomeBoundAuthID(c1Entry.authID)) {
		t.Fatalf("C2 completion erroneously promoted unverified C1: %+v", c1Entry)
	}

	disp.mu.Lock()
	callsBeforeKeepalives := disp.calls
	disp.mu.Unlock()

	// C1-only keepalive must be rejected before Home RPC (0 RPCs).
	c1KA := []byte(`{"request":{"sessionId":"concurrent-c1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errC1KA := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: c1KA,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: c1KA,
	}); errC1KA == nil {
		t.Fatal("C1-only keepalive succeeded, want rejection before RPC")
	}
	disp.mu.Lock()
	callsAfterC1KA := disp.calls
	disp.mu.Unlock()
	if callsAfterC1KA != callsBeforeKeepalives {
		t.Fatalf("Home dispatch calls after C1 keepalive = %d, want %d (0 RPCs)", callsAfterC1KA, callsBeforeKeepalives)
	}

	// C2-only keepalive must succeed and pin to home-conc-auth-a.
	c2KA := []byte(`{"request":{"sessionId":"concurrent-c2","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errC2KA := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: c2KA,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: c2KA,
	}); errC2KA != nil {
		t.Fatalf("C2-only keepalive Execute() error = %v, want success pinned to home-conc-auth-a", errC2KA)
	}
	disp.mu.Lock()
	lastPinned := disp.pinnedAuthID[len(disp.pinnedAuthID)-1]
	lastSID := disp.sessionIDs[len(disp.sessionIDs)-1]
	disp.mu.Unlock()
	if lastPinned != "home-conc-auth-a" || lastSID != "session:concurrent-c2" {
		t.Fatalf("C2 keepalive dispatched (session=%q, pinned=%q), want (session:concurrent-c2, home-conc-auth-a)", lastSID, lastPinned)
	}
}

func TestAntigravityHomeRoutingProviderHomeRetainsKeepaliveMarkerAcrossPostAuthInterceptor(t *testing.T) {
	for _, streamMode := range []bool{false, true} {
		name := "execute_non_stream"
		if streamMode {
			name = "execute_stream"
		}
		t.Run(name, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				TTL:      10 * time.Minute,
			})
			defer selector.Stop()

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-route-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-route-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-route-auth-a", Provider: "antigravity", Status: StatusActive},
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			// Turn 1: real Home routing passes providers = []string{"home"} (handlers_routing.go:198-199).
			turn1Payload := []byte(`{"request":{"sessionId":"home-route-ka-1","contents":[{"role":"user","parts":[{"text":"turn 1 via home"}]}]}}`)
			if _, err1 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: turn1Payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: turn1Payload,
			}); err1 != nil {
				t.Fatalf("Turn 1 Execute([home]) error = %v", err1)
			}

			// Turn 2: keepalive via []string{"home"} with post-auth interceptor stripping keepalive label
			// AND upstream returning 503. The keepalive metadata marker must survive so the 503 does NOT unbind auth A.
			kaPayload := []byte(`{"request":{"sessionId":"home-route-ka-1","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			strippedBody := []byte(`{"request":{"sessionId":"home-route-ka-1","contents":[{"role":"user","parts":[{"text":"stripped"}]}]}}`)
			intercepted := false
			exec.mu.Lock()
			exec.fails = map[string]error{
				"home-route-auth-a": &Error{Code: "upstream_error", HTTPStatus: http.StatusServiceUnavailable, Message: "keepalive 503"},
			}
			exec.mu.Unlock()

			kaOpts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: kaPayload,
				Stream:          streamMode,
				RequestAfterAuthInterceptor: func(_ context.Context, _ cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
					intercepted = true
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: strippedBody}
				},
			}
			if streamMode {
				streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"home"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: kaPayload,
				}, kaOpts)
				if errStream == nil && streamRes != nil {
					for range streamRes.Chunks {
					}
				}
			} else {
				if _, errKA := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: kaPayload,
				}, kaOpts); errKA == nil {
					t.Fatal("keepalive Turn 2 succeeded, want simulated 503")
				}
			}
			if !intercepted {
				t.Fatal("expected RequestAfterAuthInterceptor to run")
			}
			exec.mu.Lock()
			turn2Meta := exec.meta[len(exec.meta)-1]
			exec.fails = nil
			exec.mu.Unlock()
			if !isAntigravityKeepaliveMarked(turn2Meta) {
				t.Fatalf("keepalive Turn 2 via providers=[home] dropped %s metadata marker: meta=%#v", antigravityKeepaliveMetadataKey, turn2Meta)
			}

			// Turn 3: session binding must still be verified on home-route-auth-a!
			if _, err3 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: kaPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: kaPayload,
			}); err3 != nil {
				t.Fatalf("Turn 3 keepalive after stripped failing keepalive failed = %v, want preserved binding on home-route-auth-a", err3)
			}
		})
	}
}

func TestAntigravityHomeKeepaliveDoesNotShareBindingViaDerivedID(t *testing.T) {
	for _, tc := range []struct {
		name               string
		withSelector       bool
		prepopulateCanon   bool
		prepopulateDerived bool
	}{
		{
			name:               "without_selector_prepopulated_derived_metadata",
			withSelector:       false,
			prepopulateDerived: true,
		},
		{
			name:             "without_selector_prepopulated_canonical_derived",
			withSelector:     false,
			prepopulateCanon: true,
		},
		{
			name:               "with_selector_prepopulated_canonical_and_derived",
			withSelector:       true,
			prepopulateCanon:   true,
			prepopulateDerived: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selector Selector
			if tc.withSelector {
				s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
					Fallback: &RoundRobinSelector{},
					TTL:      10 * time.Minute,
				})
				defer s.Stop()
				selector = s
			}

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-derived-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-derived-auth-a", Provider: "antigravity", Status: StatusActive},
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			const rawDerived = "ctx:v1:shared-prepopulated-derived-id"
			const prefixedDerived = "derived:" + rawDerived

			buildMeta := func(callerScope string) map[string]any {
				meta := map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: callerScope,
				}
				if tc.prepopulateDerived {
					meta[cliproxyexecutor.DerivedSessionIDMetadataKey] = rawDerived
				}
				if tc.prepopulateCanon {
					meta[cliproxyexecutor.CanonicalSessionIDMetadataKey] = prefixedDerived
				}
				return meta
			}

			// Caller 1 with non-empty CallerScope completes normally without any explicit session ID.
			turn1Payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"shared opening prompt for derived test"}]}]}`)
			if _, err1 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: turn1Payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: turn1Payload,
				Metadata:        buildMeta("caller-derived-1"),
			}); err1 != nil {
				t.Fatalf("Caller 1 Execute() error = %v", err1)
			}

			if entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), prefixedDerived); okEntry && entry.isVerifiedFor(prefixedDerived) {
				t.Fatalf("non-LCP derived: hash was erroneously registered as verified Home binding: %+v", entry)
			}

			// Caller 2 with a DIFFERENT CallerScope sends a keepalive with the SAME pre-populated derived: ID.
			kaPayload := []byte(`{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"shared opening prompt for derived test"}]}]}`)
			if _, err2 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: kaPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: kaPayload,
				Metadata:        buildMeta("caller-derived-2"),
			}); err2 == nil {
				t.Fatal("Caller 2 keepalive with shared pre-populated derived: ID succeeded, want rejection before RPC")
			}

			disp.mu.Lock()
			calls := disp.calls
			disp.mu.Unlock()
			if calls != 1 {
				t.Fatalf("Home dispatch calls = %d, want 1 (0 RPCs for Caller 2 derived: keepalive)", calls)
			}
		})
	}
}

func TestAntigravityCountTokensWithKeepaliveLabelIsNotRejectedAndPreservesBindings(t *testing.T) {
	t.Run("Home mode CountTokens carrying keepalive label executes normally and never mutates bindings", func(t *testing.T) {
		for _, providers := range [][]string{{"home"}, {"antigravity"}} {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				TTL:      10 * time.Minute,
			})
			defer selector.Stop()

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-ct-ka-auth-a", Provider: "antigravity", Status: StatusActive}, // Turn 1 binds bound-sess
					{ID: "home-ct-ka-auth-b", Provider: "antigravity", Status: StatusActive}, // CountTokens with keepalive label on unbound-sess
					{ID: "home-ct-ka-auth-b", Provider: "antigravity", Status: StatusActive}, // CountTokens with keepalive label on bound-sess
					{ID: "home-ct-ka-auth-a", Provider: "antigravity", Status: StatusActive}, // Subsequent keepalive for bound-sess
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			// Turn 1 binds ct-ka-bound to auth A.
			boundNormal := []byte(`{"request":{"sessionId":"ct-ka-bound","contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
			if _, err1 := mgr.Execute(context.Background(), providers, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: boundNormal,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: boundNormal,
			}); err1 != nil {
				t.Fatalf("providers=%v Turn 1 Execute() error = %v", providers, err1)
			}

			// CountTokens carrying keepalive label on an UNBOUND session must NOT be rejected before Home RPC.
			unboundCountKA := []byte(`{"request":{"sessionId":"ct-ka-unbound","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errCTUnbound := mgr.ExecuteCount(context.Background(), providers, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: unboundCountKA,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: unboundCountKA,
			}); errCTUnbound != nil {
				t.Fatalf("providers=%v ExecuteCount(unbound with keepalive label) error = %v, want success", providers, errCTUnbound)
			}

			// CountTokens carrying keepalive label on a BOUND session dispatched to auth B must NOT overwrite auth A.
			boundCountKA := []byte(`{"request":{"sessionId":"ct-ka-bound","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errCTBound := mgr.ExecuteCount(context.Background(), providers, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: boundCountKA,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: boundCountKA,
			}); errCTBound != nil {
				t.Fatalf("providers=%v ExecuteCount(bound with keepalive label) error = %v, want success", providers, errCTBound)
			}

			// Generation keepalive for bound session must still pin to auth A.
			if _, errKA := mgr.Execute(context.Background(), providers, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: boundCountKA,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: boundCountKA,
			}); errKA != nil {
				t.Fatalf("providers=%v bound keepalive Execute() error = %v", providers, errKA)
			}
			disp.mu.Lock()
			callsAfterBoundKA := disp.calls
			lastPinned := disp.pinnedAuthID[len(disp.pinnedAuthID)-1]
			disp.mu.Unlock()
			if lastPinned != "home-ct-ka-auth-a" {
				t.Fatalf("providers=%v keepalive pinnedAuthID = %q, want home-ct-ka-auth-a", providers, lastPinned)
			}

			// Generation keepalive for CountTokens-only unbound session must still be rejected before RPC.
			if _, errUnboundKA := mgr.Execute(context.Background(), providers, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: unboundCountKA,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: unboundCountKA,
			}); errUnboundKA == nil {
				t.Fatalf("providers=%v generation keepalive for CountTokens-only session succeeded, want rejection", providers)
			}
			disp.mu.Lock()
			finalCalls := disp.calls
			disp.mu.Unlock()
			if finalCalls != callsAfterBoundKA {
				t.Fatalf("providers=%v Home dispatch calls = %d, want %d (0 RPCs)", providers, finalCalls, callsAfterBoundKA)
			}
		}
	})

	t.Run("Local mode CountTokens carrying keepalive label is never rejected even without affinity selector", func(t *testing.T) {
		mgr := NewManager(nil, &RoundRobinSelector{}, nil)
		exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
		mgr.RegisterExecutor(exec)

		authA := &Auth{ID: "local-ct-ka-auth-a", Provider: "antigravity", Status: StatusActive}
		if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("register authA: %v", errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: "gemini-4-carbon-high"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authA.ID) })

		countKA := []byte(`{"request":{"sessionId":"local-ct-ka-unbound","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if _, errCT := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: countKA,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: countKA,
		}); errCT != nil {
			t.Fatalf("local ExecuteCount(with keepalive label) error = %v, want success", errCT)
		}
	})
}

func TestHomeSessionAliasPreRPCMergeProtectsVerifiedCanonicalInGroupsOnly(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const (
		verifiedCanon = "pck:verified-canon-old"
		rotatedPCK    = "pck:verified-canon-new"
		verifiedConv  = "conv:verified-conv-1"
	)

	// Bind verifiedCanon + verifiedConv on auth-a, then rotate pck: so verifiedCanon
	// is compacted out of entries and exists ONLY in groups[verifiedCanon].
	cache.bindAuth(verifiedCanon, verifiedCanon, verifiedConv, nil, "auth-a", "antigravity", false, time.Hour, now)
	if got := cache.canonicalWithAliases(rotatedPCK, verifiedConv, nil, time.Hour, now.Add(time.Second)); got != verifiedCanon {
		t.Fatalf("rotated canonical = %q, want %q", got, verifiedCanon)
	}
	cache.bindAuth(verifiedCanon, rotatedPCK, verifiedConv, nil, "auth-a", "antigravity", false, time.Hour, now.Add(2*time.Second))

	cache.mu.RLock()
	_, canonInEntries := cache.entries[verifiedCanon]
	_, canonInGroups := cache.groups[verifiedCanon]
	cache.mu.RUnlock()
	if canonInEntries || !canonInGroups {
		t.Fatalf("precondition failed: verifiedCanon inEntries=%v inGroups=%v, want false/true", canonInEntries, canonInGroups)
	}

	// Pre-RPC merge attempts carrying verifiedCanon alongside unverified primaries/fallbacks
	// must NOT destroy groups[verifiedCanon] or shadow entries[verifiedCanon].
	cache.canonicalWithAliases("session:unverified-new", verifiedCanon, nil, time.Hour, now.Add(3*time.Second))
	cache.canonicalWithAliases("session:unverified-existing", "", nil, time.Hour, now.Add(4*time.Second))
	cache.canonicalWithAliases("session:unverified-existing", "", []string{verifiedCanon}, time.Hour, now.Add(5*time.Second))
	cache.canonicalWithAliases(verifiedCanon, "session:unverified-existing", nil, time.Hour, now.Add(6*time.Second))

	cache.mu.RLock()
	_, shadowedInEntries := cache.entries[verifiedCanon]
	cache.mu.RUnlock()
	if shadowedInEntries {
		t.Fatalf("pre-RPC unverified merge shadowed entries[%q]", verifiedCanon)
	}

	entry, ok := cache.peekEntry(now.Add(7*time.Second), verifiedCanon)
	if !ok || entry.canonical != verifiedCanon || entry.authID != "auth-a" || !entry.isVerifiedFor(verifiedCanon) {
		t.Fatalf("peekEntry(%q) = (ok=%v, %+v), want verified canonical=%q auth=auth-a", verifiedCanon, ok, entry, verifiedCanon)
	}
	for _, unverified := range []string{"session:unverified-new", "session:unverified-existing"} {
		uEntry, okU := cache.peekEntry(now.Add(7*time.Second), unverified)
		if okU && (uEntry.isVerifiedFor(unverified) || isRealHomeBoundAuthID(uEntry.authID)) {
			t.Fatalf("unverified key %q erroneously acquired verified binding: %+v", unverified, uEntry)
		}
	}
}

func TestAntigravityHomePostAuthInterceptorRecomputingCanonicalDoesNotSplitVerifiedGroup(t *testing.T) {
	for _, tc := range []struct {
		name           string
		streamMode     bool
		intercepted    []byte
		wantExecCanon  string
		wantCanonExist bool
	}{
		{
			name:           "non_stream_body_rewrite_recomputes_alias_canonical",
			streamMode:     false,
			intercepted:    []byte(`{"request":{"labels":{"cascade_id":"post-auth-c1"},"contents":[{"role":"user","parts":[{"text":"rewritten"}]}]}}`),
			wantExecCanon:  "session:post-auth-c1",
			wantCanonExist: true,
		},
		{
			name:           "stream_body_rewrite_recomputes_alias_canonical",
			streamMode:     true,
			intercepted:    []byte(`{"request":{"labels":{"cascade_id":"post-auth-c1"},"contents":[{"role":"user","parts":[{"text":"rewritten stream"}]}]}}`),
			wantExecCanon:  "session:post-auth-c1",
			wantCanonExist: true,
		},
		{
			name:           "non_stream_body_rewrite_clears_canonical_metadata",
			streamMode:     false,
			intercepted:    []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"stripped session"}]}]}}`),
			wantExecCanon:  "",
			wantCanonExist: false,
		},
		{
			name:           "stream_body_rewrite_clears_canonical_metadata",
			streamMode:     true,
			intercepted:    []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"stripped stream session"}]}]}}`),
			wantExecCanon:  "",
			wantCanonExist: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				Fallback: &RoundRobinSelector{},
				TTL:      10 * time.Minute,
			})
			defer selector.Stop()

			mgr := NewManager(nil, selector, nil)
			mgr.SetConfig(&internalconfig.Config{
				Home: internalconfig.HomeConfig{Enabled: true},
			})
			disp := &homeHierarchyTrackingDispatcher{
				auths: []Auth{
					{ID: "home-post-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-post-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-post-auth-a", Provider: "antigravity", Status: StatusActive},
					{ID: "home-post-auth-a", Provider: "antigravity", Status: StatusActive},
				},
			}
			mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
			exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
			mgr.RegisterExecutor(exec)

			// Turn 1 binds session:post-auth-s1 + agy:post-auth-c1 into one verified group on auth A.
			turn1Payload := []byte(`{"request":{"sessionId":"post-auth-s1","labels":{"cascade_id":"post-auth-c1"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
			if _, err1 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: turn1Payload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: turn1Payload,
			}); err1 != nil {
				t.Fatalf("Turn 1 Execute() error = %v", err1)
			}

			// Turn 2 arrives with ONLY cascade_id=post-auth-c1 (dispatched under canonical session:post-auth-s1)
			// while a post-auth interceptor rewrites the body, causing prepareRequestAfterAuth to recompute
			// or delete CanonicalSessionIDMetadataKey.
			turn2Payload := []byte(`{"request":{"labels":{"cascade_id":"post-auth-c1"},"contents":[{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
			turn2Opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: turn2Payload,
				Stream:          tc.streamMode,
				RequestAfterAuthInterceptor: func(_ context.Context, _ cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
					return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: tc.intercepted}
				},
			}
			if tc.streamMode {
				streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"home"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: turn2Payload,
				}, turn2Opts)
				if errStream != nil {
					t.Fatalf("Turn 2 ExecuteStream() error = %v", errStream)
				}
				for range streamRes.Chunks {
				}
			} else {
				if _, err2 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
					Model:   "gemini-4-carbon-high",
					Payload: turn2Payload,
				}, turn2Opts); err2 != nil {
					t.Fatalf("Turn 2 Execute() error = %v", err2)
				}
			}

			exec.mu.Lock()
			turn2Meta := exec.meta[len(exec.meta)-1]
			exec.mu.Unlock()
			gotExecCanon, exists := turn2Meta[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
			if exists != tc.wantCanonExist || gotExecCanon != tc.wantExecCanon {
				t.Fatalf("executor CanonicalSessionIDMetadataKey = (%q, exists=%v), want (%q, exists=%v)", gotExecCanon, exists, tc.wantExecCanon, tc.wantCanonExist)
			}

			// The verified binding group must NOT be split: both session:post-auth-s1 and session:post-auth-c1
			// must still resolve to canonical session:post-auth-s1 on home-post-auth-a.
			now := time.Now()
			s1Entry, okS1 := mgr.homeSessionAliases.peekEntry(now, "session:post-auth-s1")
			c1Entry, okC1 := mgr.homeSessionAliases.peekEntry(now, "session:post-auth-c1")
			if !okS1 || !okC1 || s1Entry.canonical != "session:post-auth-s1" || c1Entry.canonical != "session:post-auth-s1" ||
				!sameHomeSessionAliasGroup(s1Entry, c1Entry) || !c1Entry.isVerifiedFor("session:post-auth-c1") || c1Entry.authID != "home-post-auth-a" {
				t.Fatalf("verified group split after post-auth interceptor: s1=(%v,%+v) c1=(%v,%+v)", okS1, s1Entry, okC1, c1Entry)
			}

			// Keepalive by cascade_id must still dispatch with canonical session:post-auth-s1 pinned to auth A.
			kaPayload := []byte(`{"request":{"labels":{"cascade_id":"post-auth-c1","prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
			if _, errKA := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: kaPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				OriginalRequest: kaPayload,
			}); errKA != nil {
				t.Fatalf("keepalive Execute() error = %v", errKA)
			}
			disp.mu.Lock()
			lastSID := disp.sessionIDs[len(disp.sessionIDs)-1]
			lastPinned := disp.pinnedAuthID[len(disp.pinnedAuthID)-1]
			disp.mu.Unlock()
			if lastSID != "session:post-auth-s1" || lastPinned != "home-post-auth-a" {
				t.Fatalf("keepalive dispatched (session=%q, pinned=%q), want (session:post-auth-s1, home-post-auth-a)", lastSID, lastPinned)
			}
		})
	}
}

func TestHomeSessionAliasPCKRotationPreservesVerifiedCanonicalID(t *testing.T) {
	selector := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &RoundRobinSelector{},
		TTL:      10 * time.Minute,
	})
	defer selector.Stop()

	mgr := NewManager(nil, selector, nil)
	mgr.SetConfig(&internalconfig.Config{
		Home: internalconfig.HomeConfig{Enabled: true},
	})
	disp := &homeHierarchyTrackingDispatcher{
		auths: []Auth{
			{ID: "home-pck-rot-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-pck-rot-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-pck-rot-a", Provider: "antigravity", Status: StatusActive},
			{ID: "home-pck-rot-a", Provider: "antigravity", Status: StatusActive},
		},
	}
	mgr.PublishHomeDispatch(disp, executionregistry.New(), 1)
	exec := &recordingAntigravityTestExecutor{provider: "antigravity"}
	mgr.RegisterExecutor(exec)

	// Turn 1: establishes canonical pck:rot-old + conv:rot-conv on home-pck-rot-a.
	turn1 := []byte(`{"prompt_cache_key":"rot-old","conversation":{"id":"rot-conv"},"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
	if _, err1 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: turn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1,
	}); err1 != nil {
		t.Fatalf("Turn 1 Execute() error = %v", err1)
	}

	// Turn 2: rotates prompt_cache_key to rot-new while sharing conv:rot-conv.
	// Home dispatches under canonical pck:rot-old; compactHomeSessionAliases evicts pck:rot-old
	// from aliases/verifiedAliases in favor of pck:rot-new, yet pck:rot-old must remain verified.
	turn2 := []byte(`{"prompt_cache_key":"rot-new","conversation":{"id":"rot-conv"},"request":{"contents":[{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
	if _, err2 := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: turn2,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn2,
	}); err2 != nil {
		t.Fatalf("Turn 2 Execute() error = %v", err2)
	}

	mgr.homeSessionAliases.mu.RLock()
	_, oldInEntries := mgr.homeSessionAliases.entries["pck:rot-old"]
	mgr.homeSessionAliases.mu.RUnlock()
	if oldInEntries {
		t.Fatal("expected pck:rot-old to be compacted out of entries after rotation")
	}

	entry, okEntry := mgr.homeSessionAliases.peekEntry(time.Now(), "pck:rot-old")
	if !okEntry || entry.canonical != "pck:rot-old" || !entry.isVerifiedFor("pck:rot-old") || !entry.isVerifiedFor("pck:rot-new") || entry.authID != "home-pck-rot-a" {
		t.Fatalf("peekEntry(pck:rot-old) = (ok=%v, %+v), want verified pck:rot-old & pck:rot-new on home-pck-rot-a", okEntry, entry)
	}

	// Keepalive referencing the older canonical pck:rot-old must succeed and pin to home-pck-rot-a.
	kaOld := []byte(`{"prompt_cache_key":"rot-old","request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errKA := mgr.Execute(context.Background(), []string{"home"}, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: kaOld,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: kaOld,
	}); errKA != nil {
		t.Fatalf("keepalive on older canonical pck:rot-old failed = %v, want success", errKA)
	}
	disp.mu.Lock()
	lastSID := disp.sessionIDs[len(disp.sessionIDs)-1]
	lastPinned := disp.pinnedAuthID[len(disp.pinnedAuthID)-1]
	disp.mu.Unlock()
	if lastSID != "pck:rot-old" || lastPinned != "home-pck-rot-a" {
		t.Fatalf("keepalive dispatched (session=%q, pinned=%q), want (pck:rot-old, home-pck-rot-a)", lastSID, lastPinned)
	}
}

func TestHomeSessionAliasBindAuthSplitPreservesVerifiedCrossAccountHistoryOnly(t *testing.T) {
	t.Run("verified key split onto different auth marks crossAccount", func(t *testing.T) {
		var cache homeSessionAliasCache
		now := time.Now()
		cache.bindAuth("session:orig-b", "session:orig-b", "agy:moved-key", nil, "auth-b", "antigravity", false, time.Hour, now)

		// Split verified agy:moved-key out of session:orig-b onto a new canonical completing on auth-a.
		cache.bindAuth("session:new-a", "session:new-a", "agy:moved-key", nil, "auth-a", "antigravity", false, time.Hour, now.Add(time.Second))

		newEntry, okNew := cache.peekEntry(now.Add(2*time.Second), "agy:moved-key")
		if !okNew || newEntry.canonical != "session:new-a" || newEntry.authID != "auth-a" || !newEntry.crossAccount {
			t.Fatalf("split verified key entry = (ok=%v, %+v), want canonical=session:new-a auth=auth-a crossAccount=true", okNew, newEntry)
		}
		origEntry, okOrig := cache.peekEntry(now.Add(2*time.Second), "session:orig-b")
		if !okOrig || origEntry.canonical != "session:orig-b" || origEntry.authID != "auth-b" || !origEntry.isVerifiedFor("session:orig-b") || origEntry.isVerifiedFor("agy:moved-key") {
			t.Fatalf("remaining original group = (ok=%v, %+v), want intact auth-b without agy:moved-key", okOrig, origEntry)
		}
	})

	t.Run("verified key split preserves prior crossAccount even on same auth", func(t *testing.T) {
		var cache homeSessionAliasCache
		now := time.Now()
		cache.bindAuth("session:xa-orig", "session:xa-orig", "agy:xa-key", nil, "auth-a", "antigravity", true, time.Hour, now)

		cache.bindAuth("session:xa-split", "session:xa-split", "agy:xa-key", nil, "auth-a", "antigravity", false, time.Hour, now.Add(time.Second))

		splitEntry, okSplit := cache.peekEntry(now.Add(2*time.Second), "agy:xa-key")
		if !okSplit || splitEntry.canonical != "session:xa-split" || !splitEntry.crossAccount {
			t.Fatalf("split entry = (ok=%v, %+v), want crossAccount=true preserved from verified history", okSplit, splitEntry)
		}
	})

	t.Run("unverified alias split does not inherit crossAccount history", func(t *testing.T) {
		var cache homeSessionAliasCache
		now := time.Now()
		// Verified group on auth-b with crossAccount=true, plus a pre-RPC unverified alias merged into it.
		cache.bindAuth("session:verified-b", "session:verified-b", "", nil, "auth-b", "antigravity", true, time.Hour, now)
		cache.canonicalWithAliases("session:verified-b", "session:unverified-alias", nil, time.Hour, now.Add(time.Second))

		// Completing the unverified alias under its own canonical on auth-a must NOT inherit auth-b's crossAccount history.
		cache.bindAuth("session:unverified-alias", "session:unverified-alias", "", nil, "auth-a", "antigravity", false, time.Hour, now.Add(2*time.Second))

		unvEntry, okUnv := cache.peekEntry(now.Add(3*time.Second), "session:unverified-alias")
		if !okUnv || unvEntry.canonical != "session:unverified-alias" || unvEntry.authID != "auth-a" || unvEntry.crossAccount {
			t.Fatalf("detached unverified alias entry = (ok=%v, %+v), want auth=auth-a crossAccount=false", okUnv, unvEntry)
		}
		origEntry, okOrig := cache.peekEntry(now.Add(3*time.Second), "session:verified-b")
		if !okOrig || origEntry.authID != "auth-b" || !origEntry.crossAccount {
			t.Fatalf("original verified group = (ok=%v, %+v), want auth=auth-b crossAccount=true", okOrig, origEntry)
		}
	})
}
