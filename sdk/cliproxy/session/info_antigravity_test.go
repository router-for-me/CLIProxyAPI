package session

import (
	"hash/fnv"
	"net/http"
	"strconv"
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
		if info.RootSessionID != "session:c-root" || !info.IsSubagent {
			t.Fatalf("root=%q subagent=%v, want session:c-root and true", info.RootSessionID, info.IsSubagent)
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
		if info.RootSessionID != "session:c-root" || !info.IsSubagent {
			t.Fatalf("root=%q subagent=%v, want session:c-root and true", info.RootSessionID, info.IsSubagent)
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

	t.Run("header child preserves the body parent and separate root", func(t *testing.T) {
		headers := http.Header{"X-Http-Session-Id": {"c-child"}}
		payload := []byte(`{"labels":{"cascade_id":"c-child","parent_cascade_id":"c-parent","root_cascade_id":"c-root"}}`)
		info, ok := ExtractSessionInfo(headers, payload, nil)
		if !ok || info.SessionID != "agy:c-child" || info.ParentSessionID != "agy:c-parent" || info.RootSessionID != "session:c-root" || !info.IsSubagent {
			t.Fatalf("ExtractSessionInfo() = (%+v, %v), want header child with parent, root and subagent flag", info, ok)
		}
		for _, alias := range info.AliasSessionIDs {
			if alias == info.RootSessionID || alias == "agy:c-root" {
				t.Fatalf("root was added as an affinity alias: %v", info.AliasSessionIDs)
			}
		}
	})

	computeFNV := func(s string) string {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s))
		return strconv.FormatInt(int64(h.Sum64()), 10)
	}

	t.Run("root agent with explicit FNV sessionId and cascade_id uses cascade_id primary and indexes sessionId alias", func(t *testing.T) {
		const casc = "8c72a1d0-1111-4222-8333-444444444444"
		fnvID := computeFNV(casc)
		payload := []byte(`{"request":{"sessionId":"` + fnvID + `","labels":{"cascade_id":"` + casc + `","root_cascade_id":"` + casc + `"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:"+casc {
			t.Fatalf("SessionID = %q, want %q", info.SessionID, "session:"+casc)
		}
		if info.ParentSessionID != "" {
			t.Fatalf("ParentSessionID = %q, want empty", info.ParentSessionID)
		}
		if info.IsSubagent {
			t.Fatalf("IsSubagent = %v, want false", info.IsSubagent)
		}
		if len(info.AliasSessionIDs) != 1 || info.AliasSessionIDs[0] != "session:"+fnvID {
			t.Fatalf("AliasSessionIDs = %v, want [session:%s]", info.AliasSessionIDs, fnvID)
		}
	})

	t.Run("parent and subagent share exact raw cascade UUID space despite FNV-1a sessionId", func(t *testing.T) {
		parentFNV := computeFNV("c-root-uuid")
		childFNV := computeFNV("c-child-uuid")
		parentPayload := []byte(`{"request":{"sessionId":"` + parentFNV + `","labels":{"cascade_id":"c-root-uuid","root_cascade_id":"c-root-uuid"},"contents":[{"role":"user","parts":[{"text":"parent"}]}]}}`)
		parentInfo, okParent := ExtractSessionInfo(nil, parentPayload, nil)
		if !okParent {
			t.Fatal("parent ExtractSessionInfo() returned ok=false")
		}
		childPayload := []byte(`{"request":{"sessionId":"` + childFNV + `","labels":{"cascade_id":"c-child-uuid","root_cascade_id":"c-root-uuid"},"contents":[{"role":"user","parts":[{"text":"child"}]}]}}`)
		childInfo, okChild := ExtractSessionInfo(nil, childPayload, nil)
		if !okChild {
			t.Fatal("child ExtractSessionInfo() returned ok=false")
		}
		if parentInfo.SessionID != "session:c-root-uuid" {
			t.Fatalf("parent SessionID = %q, want session:c-root-uuid", parentInfo.SessionID)
		}
		if childInfo.SessionID != "session:c-child-uuid" {
			t.Fatalf("child SessionID = %q, want session:c-child-uuid", childInfo.SessionID)
		}
		if childInfo.ParentSessionID != parentInfo.SessionID {
			t.Fatalf("child ParentSessionID = %q, want exact match with parent SessionID %q", childInfo.ParentSessionID, parentInfo.SessionID)
		}
		if !childInfo.IsSubagent {
			t.Fatalf("child IsSubagent = %v, want true", childInfo.IsSubagent)
		}
		if len(childInfo.AliasSessionIDs) != 1 || childInfo.AliasSessionIDs[0] != "session:"+childFNV {
			t.Fatalf("child AliasSessionIDs = %v, want [session:%s]", childInfo.AliasSessionIDs, childFNV)
		}
	})

	t.Run("flat aicode payload prefers top-level labels.cascade_id over top-level sessionId", func(t *testing.T) {
		childFNV := computeFNV("flat-child")
		payload := []byte(`{"sessionId":"` + childFNV + `","labels":{"cascade_id":"flat-child","root_cascade_id":"flat-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.SessionID != "session:flat-child" {
			t.Fatalf("SessionID = %q, want session:flat-child", info.SessionID)
		}
		if info.ParentSessionID != "session:flat-root" {
			t.Fatalf("ParentSessionID = %q, want session:flat-root", info.ParentSessionID)
		}
		if len(info.AliasSessionIDs) != 1 || info.AliasSessionIDs[0] != "session:"+childFNV {
			t.Fatalf("AliasSessionIDs = %v, want [session:%s]", info.AliasSessionIDs, childFNV)
		}
	})

	t.Run("distinct tenant headers or distinct cascades with identical generic body sessionId do not share global aliases", func(t *testing.T) {
		fnvHash := func(s string) string {
			h := fnv.New64a()
			_, _ = h.Write([]byte(s))
			return strconv.FormatInt(int64(h.Sum64()), 10)
		}

		// 1. Two distinct tenant headers sharing identical generic body sessionId must NOT share aliases.
		h1 := http.Header{"X-Session-Id": []string{"tenant-alpha"}}
		h2 := http.Header{"X-Session-Id": []string{"tenant-beta"}}
		p1 := []byte(`{"request":{"sessionId":"shared-generic-body-id","labels":{"cascade_id":"casc-alpha"},"contents":[{"role":"user","parts":[{"text":"a"}]}]}}`)
		p2 := []byte(`{"request":{"sessionId":"shared-generic-body-id","labels":{"cascade_id":"casc-beta"},"contents":[{"role":"user","parts":[{"text":"b"}]}]}}`)
		info1, ok1 := ExtractSessionInfo(h1, p1, nil)
		info2, ok2 := ExtractSessionInfo(h2, p2, nil)
		if !ok1 || !ok2 {
			t.Fatalf("ExtractSessionInfo ok=(%v,%v), want true/true", ok1, ok2)
		}
		for _, a1 := range info1.AliasSessionIDs {
			if a1 == "session:shared-generic-body-id" {
				t.Fatalf("tenant-alpha leaked unverified global body sessionId alias: %v", info1.AliasSessionIDs)
			}
			for _, a2 := range info2.AliasSessionIDs {
				if a1 == a2 {
					t.Fatalf("distinct tenants shared alias %q (info1=%+v info2=%+v)", a1, info1, info2)
				}
			}
		}

		// 2. Two distinct cascades with no header and identical non-FNV body sessionId must NOT share aliases.
		infoC1, _ := ExtractSessionInfo(nil, p1, nil)
		infoC2, _ := ExtractSessionInfo(nil, p2, nil)
		for _, a := range append(infoC1.AliasSessionIDs, infoC2.AliasSessionIDs...) {
			if a == "session:shared-generic-body-id" {
				t.Fatalf("distinct cascades emitted unverified generic sessionId alias: c1=%v c2=%v", infoC1.AliasSessionIDs, infoC2.AliasSessionIDs)
			}
		}

		// 3. Genuine native Antigravity (cascade_id, fnv1a64(cascade_id)) DOES alias cleanly.
		nativeCasc := "8c72a1d0-1111-4222-8333-444444444444"
		nativeFNV := fnvHash(nativeCasc)
		nativePayload := []byte(`{"request":{"sessionId":"` + nativeFNV + `","labels":{"cascade_id":"` + nativeCasc + `","root_cascade_id":"` + nativeCasc + `"},"contents":[{"role":"user","parts":[{"text":"native"}]}]}}`)
		nativeInfo, okNative := ExtractSessionInfo(nil, nativePayload, nil)
		if !okNative || nativeInfo.SessionID != "session:"+nativeCasc {
			t.Fatalf("native ExtractSessionInfo = (%+v, %v)", nativeInfo, okNative)
		}
		if len(nativeInfo.AliasSessionIDs) != 1 || nativeInfo.AliasSessionIDs[0] != "session:"+nativeFNV {
			t.Fatalf("native AliasSessionIDs = %v, want [session:%s]", nativeInfo.AliasSessionIDs, nativeFNV)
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

	t.Run("strict level-by-level first-wins lookup never falls through duplicate labels or request objects", func(t *testing.T) {
		// 1. Two duplicate "labels" inside "request": 1st lacks cascade_id, 2nd has cascade_id.
		dupNestedLabels := []byte(`{"request":{"labels":{"other":"1"},"labels":{"cascade_id":"c-second-labels","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, dupNestedLabels, nil); ok {
			t.Fatalf("nested duplicate labels fell through to 2nd labels: got (%+v, true), want ok=false", info)
		}
		if hasExplicitSession(nil, dupNestedLabels) {
			t.Fatalf("hasExplicitSession fell through to 2nd duplicate labels")
		}
		if IsAntigravityPromptCacheKeepalivePayload(dupNestedLabels) {
			t.Fatalf("IsAntigravityPromptCacheKeepalivePayload fell through to 2nd duplicate labels")
		}

		// 2. Two duplicate flat top-level "labels": 1st lacks cascade_id & keepalive, 2nd has them.
		dupFlatLabels := []byte(`{"labels":{"other":"1"},"labels":{"cascade_id":"c-flat-second","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-2"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		if info, ok := ExtractSessionInfo(nil, dupFlatLabels, nil); ok {
			t.Fatalf("flat duplicate labels fell through to 2nd labels: got (%+v, true), want ok=false", info)
		}
		if IsAntigravityPromptCacheKeepalivePayload(dupFlatLabels) {
			t.Fatalf("flat IsAntigravityPromptCacheKeepalivePayload fell through to 2nd duplicate labels")
		}

		// 3. Two duplicate "request" objects: 1st lacks cascade_id/keepalive/continuationToken, 2nd has them.
		dupRequestNoID := []byte(`{"request":{"labels":{"other":"1"},"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"sessionId":"s-second","continuationToken":"ct-second","labels":{"cascade_id":"c-second-req","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-3"},"contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, dupRequestNoID, nil); ok {
			t.Fatalf("duplicate request fell through to 2nd request: got (%+v, true), want ok=false", info)
		}
		if IsAntigravityPromptCacheKeepalivePayload(dupRequestNoID) {
			t.Fatalf("IsAntigravityPromptCacheKeepalivePayload fell through to 2nd duplicate request")
		}
		if ct := ExtractAntigravityContinuationTokenFromRequest(dupRequestNoID); ct != "" {
			t.Fatalf("ExtractAntigravityContinuationTokenFromRequest fell through to 2nd duplicate request: %q", ct)
		}

		// 4. Two duplicate "request" objects: 1st has sessionId only, 2nd has cascade_id -> must use 1st sessionId.
		dupRequestFirstSID := []byte(`{"request":{"sessionId":"s-first","labels":{"other":"1"},"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"labels":{"cascade_id":"c-second-req"},"contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, dupRequestFirstSID, nil); !ok || info.SessionID != "session:s-first" {
			t.Fatalf("ExtractSessionInfo(dupRequestFirstSID) = (%+v, %v), want session:s-first", info, ok)
		}

		// 5. Duplicate keys inside first "labels": 1st cascade_id is empty / keepalive is false, 2nd has values.
		dupInnerKeys := []byte(`{"request":{"labels":{"cascade_id":"","cascade_id":"c-second-inner","prompt_cache_keep_alive":"false","prompt_cache_keep_alive":"true","request_id":"traj-normal","request_id":"traj-keepalive-4"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, dupInnerKeys, nil); ok {
			t.Fatalf("duplicate inner cascade_id fell through past empty 1st key: got (%+v, true)", info)
		}
		if IsAntigravityPromptCacheKeepalivePayload(dupInnerKeys) {
			t.Fatalf("duplicate inner keepalive markers fell through past 1st key")
		}

		// 6. Positive control: 1st labels object DOES contain cascade_id and keepalive -> extracted accurately.
		firstWinsPositive := []byte(`{"request":{"labels":{"cascade_id":"c-first-wins","prompt_cache_keep_alive":"true"},"labels":{"cascade_id":"c-ignored","prompt_cache_keep_alive":"false"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, firstWinsPositive, nil); !ok || info.SessionID != "session:c-first-wins" {
			t.Fatalf("firstWinsPositive ExtractSessionInfo = (%+v, %v), want session:c-first-wins", info, ok)
		}
		if !IsAntigravityPromptCacheKeepalivePayload(firstWinsPositive) {
			t.Fatalf("firstWinsPositive IsAntigravityPromptCacheKeepalivePayload = false, want true")
		}

		// 7. Two duplicate "metadata" objects: 1st lacks session_id, 2nd has session_id -> strict first-wins.
		dupMetadata := []byte(`{"metadata":{"other":"1"},"metadata":{"session_id":"m-second"}}`)
		if info, ok := ExtractSessionInfo(nil, dupMetadata, nil); ok {
			t.Fatalf("duplicate metadata fell through to 2nd metadata: got (%+v, true), want ok=false", info)
		}
		if hasExplicitSession(nil, dupMetadata) {
			t.Fatalf("hasExplicitSession fell through to 2nd duplicate metadata")
		}
		dupNestedMetadata := []byte(`{"request":{"metadata":{"other":"1"},"metadata":{"session_id":"m-nested-second"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if info, ok := ExtractSessionInfo(nil, dupNestedMetadata, nil); ok {
			t.Fatalf("nested duplicate metadata fell through to 2nd metadata: got (%+v, true), want ok=false", info)
		}
		firstWinsMetadata := []byte(`{"metadata":{"session_id":"m-first"},"metadata":{"session_id":"m-second"}}`)
		if info, ok := ExtractSessionInfo(nil, firstWinsMetadata, nil); !ok || info.SessionID != "session:m-first" {
			t.Fatalf("firstWinsMetadata ExtractSessionInfo = (%+v, %v), want session:m-first", info, ok)
		}
	})
}
