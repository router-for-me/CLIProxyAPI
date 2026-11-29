package session

import (
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestExtractSessionInfoAntigravityCascadeSubagentLabels(t *testing.T) {
	t.Run("nested v1internal subagent prefers parent_cascade_id", func(t *testing.T) {
		payload := []byte(`{"request":{"labels":{"cascade_id":"c-child","parent_cascade_id":"c-parent","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:c-child" {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:c-child")
		}
		if info.ParentSessionID != "session:c-parent" {
			t.Fatalf("ParentSessionID = %q, want %q", info.ParentSessionID, "session:c-parent")
		}
		if !info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want true", info.IsSubagent)
		}
	})

	t.Run("flat aicode subagent falls back to root_cascade_id", func(t *testing.T) {
		payload := []byte(`{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:c-child" {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:c-child")
		}
		if info.ParentSessionID != "session:c-root" {
			t.Fatalf("ParentSessionID = %q, want %q", info.ParentSessionID, "session:c-root")
		}
		if !info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want true", info.IsSubagent)
		}
	})

	t.Run("root agent with matching cascade_id and root_cascade_id is not subagent", func(t *testing.T) {
		payload := []byte(`{"request":{"labels":{"cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:c-root" {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:c-root")
		}
		if info.ParentSessionID != "" {
			t.Fatalf("ParentSessionID = %q, want empty", info.ParentSessionID)
		}
		if info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want false", info.IsSubagent)
		}
	})

	t.Run("root agent with explicit sessionId and matching cascade labels stays root and indexes cascade alias", func(t *testing.T) {
		payload := []byte(`{"request":{"sessionId":"sess-root","labels":{"cascade_id":"c-root","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:sess-root" {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:sess-root")
		}
		if info.ParentSessionID != "" {
			t.Fatalf("ParentSessionID = %q, want empty", info.ParentSessionID)
		}
		if info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want false", info.IsSubagent)
		}
		if len(info.AliasSessionIDs) != 1 || info.AliasSessionIDs[0] != "session:c-root" {
			t.Fatalf("AliasSessionIDs = %v, want [session:c-root]", info.AliasSessionIDs)
		}
	})

	t.Run("subagent with explicit sessionId emits parent from cascade labels", func(t *testing.T) {
		payload := []byte(`{"request":{"sessionId":"sess-child","labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:sess-child" {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:sess-child")
		}
		if info.ParentSessionID != "session:c-root" {
			t.Fatalf("ParentSessionID = %q, want %q", info.ParentSessionID, "session:c-root")
		}
		if !info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want true", info.IsSubagent)
		}
	})

	t.Run("Enrich treats cascade_id as explicit session and records parent metadata", func(t *testing.T) {
		payload := []byte(`{"request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		req := cliproxyexecutor.Request{Payload: payload}
		opts := cliproxyexecutor.Options{OriginalRequest: payload}
		_, enrichedOpts := Enrich(req, opts)
		if got, _ := enrichedOpts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); got != "session:c-child" {
			t.Fatalf("CanonicalSessionIDMetadataKey = %q, want %q", got, "session:c-child")
		}
		if got, _ := enrichedOpts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string); got != "session:c-root" {
			t.Fatalf("ParentSessionIDMetadataKey = %q, want %q", got, "session:c-root")
		}
	})
}
