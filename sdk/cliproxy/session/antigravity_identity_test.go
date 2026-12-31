package session

import (
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestExtractOfficialAntigravityConversationID(t *testing.T) {
	t.Run("windows path CRLF and mixed case", func(t *testing.T) {
		parts := []string{
			"You are Antigravity.\r\n<user_information>\r\n" +
				"The USER's OS version is windows.\r\n" +
				"App Data Directory: C:\\Users\\vboxuser\\.gemini\\antigravity-cli\r\n" +
				"Conversation ID: 719B1CD4-4DAE-42CE-99FD-F779C348CCD8\r\n" +
				"Artifact Directory Path: C:\\Users\\vboxuser\\.gemini\\antigravity-cli\\BRAIN\\719b1cd4-4dae-42ce-99fd-f779c348ccd8\\\r\n" +
				"</user_information>",
		}
		if got := extractOfficialAntigravityConversationID(parts); got != "719b1cd4-4dae-42ce-99fd-f779c348ccd8" {
			t.Fatalf("got %q, want 719b1cd4-4dae-42ce-99fd-f779c348ccd8", got)
		}
	})

	t.Run("unix path out of order across adjacent parts", func(t *testing.T) {
		parts := []string{
			"Artifact Directory Path: /Users/dev/.gemini/antigravity-cli/brain/4a706dbe-f6c8-4150-8cb4-e2b5e4fe5064/",
			"Conversation ID: 4a706dbe-f6c8-4150-8cb4-e2b5e4fe5064\nApp Data Directory: /Users/dev/.gemini/antigravity-cli",
		}
		if got := extractOfficialAntigravityConversationID(parts); got != "4a706dbe-f6c8-4150-8cb4-e2b5e4fe5064" {
			t.Fatalf("got %q, want 4a706dbe-f6c8-4150-8cb4-e2b5e4fe5064", got)
		}
	})

	t.Run("last valid triplet wins over quoted earlier example", func(t *testing.T) {
		parts := []string{
			"Example:\n" +
				"App Data Directory: /example\n" +
				"Conversation ID: 11111111-1111-1111-1111-111111111111\n" +
				"Artifact Directory Path: /example/brain/11111111-1111-1111-1111-111111111111\n" +
				strings.Repeat("filler\n", 30) +
				"<user_information>\n" +
				"App Data Directory: /real\n" +
				"Conversation ID: 22222222-2222-2222-2222-222222222222\n" +
				"Artifact Directory Path: /real/brain/22222222-2222-2222-2222-222222222222\n" +
				"</user_information>",
		}
		if got := extractOfficialAntigravityConversationID(parts); got != "22222222-2222-2222-2222-222222222222" {
			t.Fatalf("got %q, want 22222222-2222-2222-2222-222222222222", got)
		}
	})

	rejectCases := []struct {
		name string
		sys  string
	}{
		{
			name: "missing app data directory",
			sys:  "Conversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8\nArtifact Directory Path: /a/brain/719b1cd4-4dae-42ce-99fd-f779c348ccd8",
		},
		{
			name: "missing artifact directory path",
			sys:  "App Data Directory: /a\nConversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8",
		},
		{
			name: "mismatched UUID between conversation and artifact path",
			sys:  "App Data Directory: /a\nConversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8\nArtifact Directory Path: /a/brain/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		},
		{
			name: "non-UUID conversation ID",
			sys:  "App Data Directory: /a\nConversation ID: conv-1\nArtifact Directory Path: /a/brain/conv-1",
		},
		{
			name: "missing path separator before brain segment",
			sys:  "App Data Directory: /a\nConversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8\nArtifact Directory Path: /a/mybrain/719b1cd4-4dae-42ce-99fd-f779c348ccd8",
		},
		{
			name: "line span exceeds 20 lines",
			sys: "App Data Directory: /a\n" +
				strings.Repeat("gap\n", 21) +
				"Conversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8\n" +
				"Artifact Directory Path: /a/brain/719b1cd4-4dae-42ce-99fd-f779c348ccd8",
		},
		{
			name: "empty app data line resets stale earlier value",
			sys: "App Data Directory: /stale\n" +
				"App Data Directory:   \n" +
				"Conversation ID: 719b1cd4-4dae-42ce-99fd-f779c348ccd8\n" +
				"Artifact Directory Path: /stale/brain/719b1cd4-4dae-42ce-99fd-f779c348ccd8",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractOfficialAntigravityConversationID([]string{tc.sys}); got != "" {
				t.Fatalf("got %q, want empty", got)
			}
		})
	}
}

func TestExtractSessionInfoAntigravitySystemInstructionTriplet(t *testing.T) {
	const convUUID = "77c19910-6da4-49b3-8200-4430a60911f6"
	tripletText := "<user_information>\n" +
		"The USER's OS version is mac.\n" +
		"App Data Directory: /Users/dev/.gemini/antigravity-cli\n" +
		"Conversation ID: " + convUUID + "\n" +
		"Artifact Directory Path: /Users/dev/.gemini/antigravity-cli/brain/" + convUUID + "\n" +
		"</user_information>"

	mustMarshal := func(t *testing.T, v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		return raw
	}

	t.Run("direct Gemini API mode emits agy:<uuid> and canonical UUID", func(t *testing.T) {
		payload := mustMarshal(t, map[string]any{
			"systemInstruction": map[string]any{
				"parts": []map[string]any{
					{"text": "You are Antigravity."},
					{"text": tripletText},
				},
			},
			"contents": []map[string]any{
				{"role": "user", "parts": []map[string]any{{"text": "hello"}}},
			},
		})
		if got := AntigravitySystemInstructionSessionID(payload); got != convUUID {
			t.Fatalf("AntigravitySystemInstructionSessionID() = %q, want %q", got, convUUID)
		}
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok {
			t.Fatal("ExtractSessionInfo() returned ok=false, want true")
		}
		if info.ClientType != "agy" || info.SessionID != "agy:"+convUUID || info.AgentName != "main" {
			t.Fatalf("ExtractSessionInfo() = %+v, want ClientType=agy SessionID=agy:%s AgentName=main", info, convUUID)
		}
		if !hasExplicitSession(nil, payload) {
			t.Fatal("hasExplicitSession() = false, want true")
		}
		if got := NormalizeToCanonicalUUID(info.SessionID); got != convUUID {
			t.Fatalf("NormalizeToCanonicalUUID(%q) = %q, want %q", info.SessionID, got, convUUID)
		}

		// Enrich promotes triplet to CanonicalSessionIDMetadataKey without DerivedSessionIDMetadataKey.
		req, opts := Enrich(cliproxyexecutor.Request{Payload: payload}, cliproxyexecutor.Options{OriginalRequest: payload})
		if got, _ := opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); got != "agy:"+convUUID {
			t.Fatalf("Enrich CanonicalSessionID = %q, want agy:%s", got, convUUID)
		}
		if _, hasDerived := req.Metadata[cliproxyexecutor.DerivedSessionIDMetadataKey]; hasDerived {
			t.Fatalf("Enrich unexpectedly set DerivedSessionIDMetadataKey: %#v", req.Metadata)
		}
	})

	t.Run("systemInstruction null falls back to system_instruction and nested request", func(t *testing.T) {
		snakePayload := mustMarshal(t, map[string]any{
			"systemInstruction":  nil,
			"system_instruction": tripletText,
			"input":              "hi",
		})
		info, ok := ExtractSessionInfo(nil, snakePayload, nil)
		if !ok || info.ClientType != "agy" || info.SessionID != "agy:"+convUUID {
			t.Fatalf("snake_case payload = (%+v, %v), want agy:%s", info, ok, convUUID)
		}

		nestedPayload := mustMarshal(t, map[string]any{
			"request": map[string]any{
				"systemInstruction": map[string]any{
					"parts": []map[string]any{{"text": tripletText}},
				},
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			},
		})
		infoNested, okNested := ExtractSessionInfo(nil, nestedPayload, nil)
		if !okNested || infoNested.ClientType != "agy" || infoNested.SessionID != "agy:"+convUUID {
			t.Fatalf("nested payload = (%+v, %v), want agy:%s", infoNested, okNested, convUUID)
		}
	})

	t.Run("supports Claude system blocks and Responses instructions", func(t *testing.T) {
		claudeSystemPayload := mustMarshal(t, map[string]any{
			"system": []map[string]any{{"type": "text", "text": tripletText}},
		})
		if info, ok := ExtractSessionInfo(nil, claudeSystemPayload, nil); !ok || info.SessionID != "agy:"+convUUID {
			t.Fatalf("claude system payload = (%+v, %v), want agy:%s", info, ok, convUUID)
		}

		responsesPayload := mustMarshal(t, map[string]any{
			"instructions": tripletText,
		})
		if info, ok := ExtractSessionInfo(nil, responsesPayload, nil); !ok || info.SessionID != "agy:"+convUUID {
			t.Fatalf("responses instructions payload = (%+v, %v), want agy:%s", info, ok, convUUID)
		}
	})

	t.Run("precedence matches harness ordering", func(t *testing.T) {
		geminiPayload := mustMarshal(t, map[string]any{
			"systemInstruction": map[string]any{
				"parts": []map[string]any{{"text": tripletText}},
			},
			"prompt_cache_key": "soft-pck-1",
			"metadata":         map[string]any{"user_id": "plain-user-1"},
			"contents":         []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
		})

		// Beats generic headers, pck, metadata.user_id, and LCP metadata.
		genericHeaders := http.Header{
			"X-Session-ID":        []string{"generic-hdr-1"},
			"X-Client-Request-Id": []string{"req-1"},
		}
		metaWithLCP := map[string]any{
			cliproxyexecutor.LCPAffinitySessionIDMetadataKey: "lcp:v1:abc",
		}
		info, ok := ExtractSessionInfo(genericHeaders, geminiPayload, metaWithLCP)
		if !ok || info.ClientType != "agy" || info.SessionID != "agy:"+convUUID {
			t.Fatalf("triplet vs generic/soft = (%+v, %v), want agy:%s", info, ok, convUUID)
		}

		// X-Http-Session-Id outranks systemInstruction triplet.
		agyHdr := http.Header{"X-Http-Session-Id": []string{"hdr-agy-sess"}}
		infoHdr, okHdr := ExtractSessionInfo(agyHdr, geminiPayload, nil)
		if !okHdr || infoHdr.ClientType != "agy" || infoHdr.SessionID != "agy:hdr-agy-sess" {
			t.Fatalf("X-Http-Session-Id = (%+v, %v), want agy:hdr-agy-sess", infoHdr, okHdr)
		}

		// Claude Code and Codex headers outrank systemInstruction triplet.
		claudeHdr := http.Header{"X-Claude-Code-Session-Id": []string{"claude-sess-1"}}
		if infoC, okC := ExtractSessionInfo(claudeHdr, geminiPayload, nil); !okC || infoC.SessionID != "claude:claude-sess-1" {
			t.Fatalf("Claude header = (%+v, %v), want claude:claude-sess-1", infoC, okC)
		}
		codexHdr := http.Header{"Session-Id": []string{"codex-sess-1"}}
		if infoX, okX := ExtractSessionInfo(codexHdr, geminiPayload, nil); !okX || infoX.SessionID != "codex:codex-sess-1" {
			t.Fatalf("Codex header = (%+v, %v), want codex:codex-sess-1", infoX, okX)
		}
	})

	t.Run("native CloudCode labels.cascade_id preserves session:<cascade> and FNV alias", func(t *testing.T) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(convUUID))
		fnvSID := strconv.FormatInt(int64(h.Sum64()), 10)

		cloudCodePayload := mustMarshal(t, map[string]any{
			"request": map[string]any{
				"sessionId": fnvSID,
				"labels": map[string]any{
					"cascade_id":      convUUID,
					"root_cascade_id": convUUID,
				},
				"systemInstruction": map[string]any{
					"parts": []map[string]any{{"text": tripletText}},
				},
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			},
		})
		info, ok := ExtractSessionInfo(nil, cloudCodePayload, nil)
		if !ok || info.SessionID != "session:"+convUUID {
			t.Fatalf("native CloudCode = (%+v, %v), want session:%s", info, ok, convUUID)
		}
		if len(info.AliasSessionIDs) != 1 || info.AliasSessionIDs[0] != "session:"+fnvSID {
			t.Fatalf("native CloudCode AliasSessionIDs = %v, want [session:%s]", info.AliasSessionIDs, fnvSID)
		}
	})

	t.Run("duplicate systemInstruction or request keys remain strict first-wins", func(t *testing.T) {
		tripletJSON := mustMarshal(t, tripletText)
		dupSys := []byte("{\"systemInstruction\":{\"parts\":[{\"text\":\"clean\"}]},\"systemInstruction\":{\"parts\":[{\"text\":" + string(tripletJSON) + "}]},\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"hi\"}]}]}")
		if info, ok := ExtractSessionInfo(nil, dupSys, nil); ok {
			t.Fatalf("duplicate systemInstruction fell through to 2nd key: got (%+v, true)", info)
		}
		if hasExplicitSession(nil, dupSys) {
			t.Fatal("hasExplicitSession fell through to 2nd duplicate systemInstruction")
		}

		dupReq := []byte("{\"request\":{\"systemInstruction\":{\"parts\":[{\"text\":\"clean\"}]},\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"first\"}]}]},\"request\":{\"systemInstruction\":{\"parts\":[{\"text\":" + string(tripletJSON) + "}]},\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"second\"}]}]}}")
		if info, ok := ExtractSessionInfo(nil, dupReq, nil); ok {
			t.Fatalf("duplicate request fell through to 2nd request: got (%+v, true)", info)
		}
	})

	t.Run("JSON unicode-escaped Conversation ID marker is decoded and extracted", func(t *testing.T) {
		payload := []byte(`{"systemInstruction":{"parts":[{"text":"App Data Directory: /Users/dev/.gemini/antigravity-cli\nConversation\u0020ID\u003a ` + convUUID + `\nArtifact Directory Path: /Users/dev/.gemini/antigravity-cli/brain/` + convUUID + `"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok || info.ClientType != "agy" || info.SessionID != "agy:"+convUUID {
			t.Fatalf("escaped triplet = (%+v, %v), want agy:%s", info, ok, convUUID)
		}
		if !hasExplicitSession(nil, payload) {
			t.Fatal("hasExplicitSession(escaped triplet) = false, want true")
		}
	})

	t.Run("triplet yields to explicit body sessionId for FNV keepalives and body forks", func(t *testing.T) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(convUUID))
		fnvSID := strconv.FormatInt(int64(h.Sum64()), 10)

		tripletWithFNV := mustMarshal(t, map[string]any{
			"request": map[string]any{
				"sessionId": fnvSID,
				"systemInstruction": map[string]any{
					"parts": []map[string]any{{"text": tripletText}},
				},
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			},
		})
		infoFNV, okFNV := ExtractSessionInfo(nil, tripletWithFNV, nil)
		if !okFNV || infoFNV.SessionID != "session:"+fnvSID {
			t.Fatalf("triplet+FNV sessionId = (%+v, %v), want session:%s", infoFNV, okFNV, fnvSID)
		}

		forkPayload := mustMarshal(t, map[string]any{
			"request": map[string]any{
				"sessionId":  convUUID,
				"forkSource": map[string]any{"sessionId": "parent-uuid-1234"},
				"systemInstruction": map[string]any{
					"parts": []map[string]any{{"text": tripletText}},
				},
				"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			},
		})
		infoFork, okFork := ExtractSessionInfo(nil, forkPayload, nil)
		if !okFork || infoFork.SessionID != "session:"+convUUID || infoFork.ParentSessionID != "session:parent-uuid-1234" || !infoFork.IsFork || infoFork.IsSubagent {
			t.Fatalf("body fork with triplet = (%+v, %v), want session:%s fork of session:parent-uuid-1234", infoFork, okFork, convUUID)
		}

		tripletOnlyFork := mustMarshal(t, map[string]any{
			"forkSource": map[string]any{"sessionId": "parent-uuid-5678"},
			"systemInstruction": map[string]any{
				"parts": []map[string]any{{"text": tripletText}},
			},
			"contents": []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
		})
		infoTripletFork, okTripletFork := ExtractSessionInfo(nil, tripletOnlyFork, nil)
		if !okTripletFork || infoTripletFork.SessionID != "agy:"+convUUID || infoTripletFork.ParentSessionID != "agy:parent-uuid-5678" || !infoTripletFork.IsFork || infoTripletFork.IsSubagent {
			t.Fatalf("triplet-only fork = (%+v, %v), want agy:%s fork of agy:parent-uuid-5678", infoTripletFork, okTripletFork, convUUID)
		}
	})

	t.Run("labels.conversation_id from genaisdk Vertex/Interactions path", func(t *testing.T) {
		payload := []byte("{\"labels\":{\"conversation_id\":\"vertex-conv-123\"},\"contents\":[{\"role\":\"user\",\"parts\":[{\"text\":\"hi\"}]}]}")
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok || info.ClientType != "conv" || info.SessionID != "conv:vertex-conv-123" {
			t.Fatalf("labels.conversation_id = (%+v, %v), want conv:vertex-conv-123", info, ok)
		}
		if !hasExplicitSession(nil, payload) {
			t.Fatal("hasExplicitSession(labels.conversation_id) = false, want true")
		}
	})
}
