package session

import (
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestExtractSessionInfoAllClients(t *testing.T) {
	t.Parallel()

	// 1. Claude Code with Subagent
	claudeHeaders := http.Header{
		"X-Claude-Code-Session-Id": []string{"claude-root-123"},
		"X-Claude-Code-Agent-Id":   []string{"subagent-checker"},
	}
	info, ok := ExtractSessionInfo(claudeHeaders, nil, nil)
	if !ok {
		t.Fatalf("ExtractSessionInfo failed for Claude Code")
	}
	if info.ClientType != "claude" {
		t.Errorf("ClientType = %q, want claude", info.ClientType)
	}
	if info.SessionID != "claude:claude-root-123:agent:subagent-checker" {
		t.Errorf("SessionID = %q", info.SessionID)
	}
	if info.ParentSessionID != "claude:claude-root-123" {
		t.Errorf("ParentSessionID = %q", info.ParentSessionID)
	}
	if info.AgentName != "subagent-checker" {
		t.Errorf("AgentName = %q", info.AgentName)
	}

	// 2. Codex CLI with parent thread
	codexHeaders := http.Header{
		"Session-Id":               []string{"codex-child-555"},
		"x-codex-parent-thread-id": []string{"codex-parent-111"},
	}
	info, ok = ExtractSessionInfo(codexHeaders, nil, nil)
	if !ok || info.ClientType != "codex" {
		t.Fatalf("ExtractSessionInfo failed for Codex CLI")
	}
	if info.SessionID != "codex:codex-child-555" || info.ParentSessionID != "codex:codex-parent-111" {
		t.Errorf("Codex session ids mismatch: %+v", info)
	}

	// 2b. Codex CLI fork with X-Codex-Turn-Metadata
	codexForkHeaders := http.Header{
		"Session-Id": []string{"codex-fork-666"},
		"X-Codex-Turn-Metadata": []string{
			`{"session_id":"codex-fork-666","forked_from_thread_id":"codex-parent-111","request_kind":"turn"}`,
		},
	}
	info, ok = ExtractSessionInfo(codexForkHeaders, nil, nil)
	if !ok || info.ClientType != "codex" {
		t.Fatalf("ExtractSessionInfo failed for Codex fork")
	}
	if info.SessionID != "codex:codex-fork-666" || info.ParentSessionID != "codex:codex-parent-111" {
		t.Errorf("Codex fork session ids mismatch: %+v", info)
	}
	if !info.IsFork {
		t.Errorf("expected IsFork=true for Codex fork: %+v", info)
	}

	// 2c. Codex CLI Multi-Agent v2 (collab_spawn)
	codexSubagentHeaders := http.Header{
		"Session-Id":        []string{"codex-root-001"},
		"Thread-Id":         []string{"codex-sub-thread-002"},
		"X-Openai-Subagent": []string{"collab_spawn"},
		"X-Codex-Turn-Metadata": []string{
			`{"session_id":"codex-root-001","thread_id":"codex-sub-thread-002","agent_name":"/root/check_readme","parent_thread_id":"codex-root-001","subagent_kind":"thread_spawn"}`,
		},
	}
	info, ok = ExtractSessionInfo(codexSubagentHeaders, nil, nil)
	if !ok || info.ClientType != "codex" {
		t.Fatalf("ExtractSessionInfo failed for Codex Multi-Agent v2")
	}
	if info.SessionID != "codex:codex-root-001:agent:check_readme" || info.ParentSessionID != "codex:codex-root-001" {
		t.Errorf("Codex Multi-Agent session ids mismatch: %+v", info)
	}
	if info.AgentName != "check_readme" || !info.IsSubagent {
		t.Errorf("Codex Multi-Agent metadata mismatch: AgentName=%q, IsSubagent=%v", info.AgentName, info.IsSubagent)
	}

	// 3. Pi Slot Session
	piHeaders := http.Header{
		"X-Slot-Session-Id": []string{"pi-slot-777"},
	}
	info, ok = ExtractSessionInfo(piHeaders, nil, nil)
	if !ok || info.ClientType != "pi" || info.SessionID != "slot:pi-slot-777" {
		t.Errorf("Pi slot mismatch: %+v", info)
	}

	// 4. OpenCode Session Affinity & Parent
	opencodeHeaders := http.Header{
		"X-Session-Affinity":        []string{"oc-child-999"},
		"X-Parent-Session-Affinity": []string{"oc-parent-333"},
	}
	info, ok = ExtractSessionInfo(opencodeHeaders, nil, nil)
	if !ok || info.ClientType != "opencode" || info.SessionID != "affinity:oc-child-999" || info.ParentSessionID != "affinity:oc-parent-333" {
		t.Errorf("OpenCode mismatch: %+v", info)
	}

	// 4b. Body-only fork in thread_id
	bodyForkPayload := []byte(`{"thread_id":"child-thread-01","forked_from_thread_id":"parent-thread-00"}`)
	info, ok = ExtractSessionInfo(nil, bodyForkPayload, nil)
	if !ok || info.SessionID != "thread:child-thread-01" || info.ParentSessionID != "thread:parent-thread-00" || !info.IsFork || info.IsSubagent {
		t.Errorf("body-only fork mismatch: %+v", info)
	}

	// 4c. Codex fork with both Session-Id and Thread-Id
	codexForkBothHeaders := http.Header{
		"Session-Id": []string{"parent-thread-00"},
		"Thread-Id":  []string{"child-thread-01"},
		"X-Codex-Turn-Metadata": []string{
			`{"session_id":"parent-thread-00","thread_id":"child-thread-01","forked_from_thread_id":"parent-thread-00"}`,
		},
	}
	info, ok = ExtractSessionInfo(codexForkBothHeaders, nil, nil)
	if !ok || info.SessionID != "codex:child-thread-01" || info.ParentSessionID != "codex:parent-thread-00" || !info.IsFork {
		t.Errorf("Codex fork with both sid and tid mismatch: %+v", info)
	}

	// 4d. Nested metadata forked_from_thread_id in body
	nestedForkPayload := []byte(`{"thread_id":"child-t-99","metadata":{"forked_from_thread_id":"parent-t-88"}}`)
	info, ok = ExtractSessionInfo(nil, nestedForkPayload, nil)
	if !ok || info.SessionID != "thread:child-t-99" || info.ParentSessionID != "thread:parent-t-88" || !info.IsFork {
		t.Errorf("nested body-only fork mismatch: %+v", info)
	}

	// 4e. Codex fork with Session-Id in header and thread_id + metadata.forked_from_thread_id in body
	codexHeaderBodyForkHeaders := http.Header{"Session-Id": []string{"parent-sess-uuid"}}
	codexHeaderBodyForkPayload := []byte(`{"thread_id":"child-thread-uuid","metadata":{"forked_from_thread_id":"parent-sess-uuid"}}`)
	info, ok = ExtractSessionInfo(codexHeaderBodyForkHeaders, codexHeaderBodyForkPayload, nil)
	if !ok || info.SessionID != "codex:child-thread-uuid" || info.ParentSessionID != "codex:parent-sess-uuid" || !info.IsFork {
		t.Errorf("Codex fork with Session-Id header and body thread_id mismatch: %+v", info)
	}

	// 5. Antigravity X-Http-Session-Id
	agyHeaders := http.Header{
		"X-Http-Session-Id": []string{"agy-sess-888"},
	}
	info, ok = ExtractSessionInfo(agyHeaders, nil, nil)
	if !ok || info.ClientType != "agy" || info.SessionID != "agy:agy-sess-888" {
		t.Errorf("Antigravity mismatch: %+v", info)
	}

	// 6. Payload with metadata.agent_id and parent_session_id
	payload := []byte(`{
		"session_id": "payload-child-10",
		"parent_session_id": "payload-parent-01",
		"metadata": {
			"agent_id": "analyzer"
		}
	}`)
	metadata := map[string]any{
		cliproxyexecutor.CallerScopeMetadataKey: "test-scope",
	}
	info, ok = ExtractSessionInfo(nil, payload, metadata)
	if !ok || info.ClientType != "generic" {
		t.Fatalf("ExtractSessionInfo failed for payload")
	}
	if info.SessionID != "session:payload-child-10:agent:analyzer" {
		t.Errorf("SessionID = %q", info.SessionID)
	}
	if info.ParentSessionID != "session:payload-parent-01" {
		t.Errorf("ParentSessionID = %q", info.ParentSessionID)
	}
	if info.CallerScope != "test-scope" {
		t.Errorf("CallerScope = %q", info.CallerScope)
	}
}

func TestExtractSessionInfoCanonicalizesPayloadParentForHeaderSessions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		headers    http.Header
		wantParent string
	}{
		{
			name:       "generic header",
			headers:    http.Header{"X-Session-ID": []string{"child"}},
			wantParent: "header:parent",
		},
		{
			name:       "codex header",
			headers:    http.Header{"Session-Id": []string{"child"}},
			wantParent: "codex:parent",
		},
		{
			name:       "claude header",
			headers:    http.Header{"X-Claude-Code-Session-Id": []string{"child"}},
			wantParent: "claude:parent",
		},
	}

	payload := []byte(`{"parent_session_id":"parent"}`)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			info, ok := ExtractSessionInfo(test.headers, payload, nil)
			if !ok {
				t.Fatal("ExtractSessionInfo() returned no session")
			}
			if info.ParentSessionID != test.wantParent {
				t.Fatalf("ParentSessionID = %q, want %q", info.ParentSessionID, test.wantParent)
			}
		})
	}
}

func TestExtractSessionInfoRejectsControlCharacters(t *testing.T) {
	t.Parallel()

	payloadWithNewline := []byte(`{"session_id": "test\nsession"}`)
	if _, ok := ExtractSessionInfo(nil, payloadWithNewline, nil); ok {
		t.Fatal("ExtractSessionInfo accepted session_id with newline")
	}

	payloadWithNull := []byte(`{"session_id": "test\u0000session"}`)
	if _, ok := ExtractSessionInfo(nil, payloadWithNull, nil); ok {
		t.Fatal("ExtractSessionInfo accepted session_id with null byte")
	}
}

func TestExtractSessionInfoClaudeNestedParent(t *testing.T) {
	t.Parallel()

	// Nested metadata.user_id containing session_id and parent_session_id
	payload := []byte(`{
		"metadata": {
			"user_id": "{\"session_id\":\"child-session-123\",\"parent_session_id\":\"parent-session-456\",\"agent_id\":\"subagent-worker\"}"
		}
	}`)
	info, ok := ExtractSessionInfo(nil, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on nested Claude user_id")
	}
	if info.SessionID != "claude:child-session-123:agent:subagent-worker" {
		t.Fatalf("expected child session with agent, got %q", info.SessionID)
	}
	if info.ParentSessionID != "claude:parent-session-456" {
		t.Fatalf("expected parent claude:parent-session-456, got %q", info.ParentSessionID)
	}

	// Explicit header + payload body parent_session_id
	headerPayload := []byte(`{"parent_session_id":"parent-session-789"}`)
	headers := http.Header{}
	headers.Set("X-Claude-Code-Session-Id", "header-child-123")
	info2, ok := ExtractSessionInfo(headers, headerPayload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on header + body parent")
	}
	if info2.SessionID != "claude:header-child-123" {
		t.Fatalf("expected session claude:header-child-123, got %q", info2.SessionID)
	}
	if info2.ParentSessionID != "claude:parent-session-789" {
		t.Fatalf("expected parent claude:parent-session-789, got %q", info2.ParentSessionID)
	}
}

func TestExtractSessionInfoGeminiAndAntigravityHierarchy(t *testing.T) {
	t.Parallel()

	// Gemini cachedContent with parent_session_id
	geminiPayload := []byte(`{"cachedContent":"cache-child-1","parent_session_id":"cache-parent-1"}`)
	info, ok := ExtractSessionInfo(nil, geminiPayload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on Gemini cachedContent")
	}
	if info.SessionID != "geminicache:cache-child-1" {
		t.Fatalf("expected session geminicache:cache-child-1, got %q", info.SessionID)
	}
	if info.ParentSessionID != "geminicache:cache-parent-1" {
		t.Fatalf("expected parent geminicache:cache-parent-1, got %q", info.ParentSessionID)
	}
	if info.AgentName != "subagent" {
		t.Fatalf("expected subagent, got %q", info.AgentName)
	}

	// Antigravity headers with parent
	headers := http.Header{}
	headers.Set("X-Http-Session-Id", "agy-child-2")
	headers.Set("X-Parent-Session-ID", "agy-parent-2")
	info2, ok := ExtractSessionInfo(headers, nil, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on Antigravity headers")
	}
	if info2.SessionID != "agy:agy-child-2" {
		t.Fatalf("expected session agy:agy-child-2, got %q", info2.SessionID)
	}
	if info2.ParentSessionID != "agy:agy-parent-2" {
		t.Fatalf("expected parent agy:agy-parent-2, got %q", info2.ParentSessionID)
	}
	if info2.AgentName != "subagent" {
		t.Fatalf("expected subagent, got %q", info2.AgentName)
	}
}

func TestExtractSessionInfoNestedAntigravityRequest(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"project_id": "proj-123",
		"request": {
			"parentSessionId": "parent-sess-456",
			"sessionId": "child-sess-789"
		}
	}`)
	info, ok := ExtractSessionInfo(nil, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on nested Antigravity payload")
	}
	if info.SessionID != "session:child-sess-789" {
		t.Fatalf("SessionID = %q, want session:child-sess-789", info.SessionID)
	}
	if info.ParentSessionID != "session:parent-sess-456" {
		t.Fatalf("ParentSessionID = %q, want session:parent-sess-456", info.ParentSessionID)
	}
}

func TestExtractSessionInfoThreadAndConversation(t *testing.T) {
	t.Parallel()

	// 1. Thread Header
	threadHeaders := http.Header{
		"X-Thread-Id": []string{"thread-abc-123"},
	}
	info, ok := ExtractSessionInfo(threadHeaders, nil, nil)
	if !ok || info.ClientType != "openai-thread" || info.SessionID != "thread:thread-abc-123" {
		t.Fatalf("thread header failed: %+v", info)
	}

	// 2. Conversation Header
	convHeaders := http.Header{
		"X-Conversation-Id": []string{"conv-xyz-789"},
	}
	info, ok = ExtractSessionInfo(convHeaders, nil, nil)
	if !ok || info.ClientType != "conv" || info.SessionID != "conv:conv-xyz-789" {
		t.Fatalf("conversation header failed: %+v", info)
	}

	// 3. Payload Thread with parent
	threadPayload := []byte(`{
		"thread_id": "thread-child-1",
		"parent_thread_id": "thread-parent-1"
	}`)
	info, ok = ExtractSessionInfo(nil, threadPayload, nil)
	if !ok || info.ClientType != "openai-thread" || info.SessionID != "thread:thread-child-1" || info.ParentSessionID != "thread:thread-parent-1" {
		t.Fatalf("thread payload failed: %+v", info)
	}

	// 4. Payload Conversation with parent
	convPayload := []byte(`{
		"conversation_id": "conv-child-2",
		"parent_conversation_id": "conv-parent-2"
	}`)
	info, ok = ExtractSessionInfo(nil, convPayload, nil)
	if !ok || info.ClientType != "conv" || info.SessionID != "conv:conv-child-2" || info.ParentSessionID != "conv:conv-parent-2" {
		t.Fatalf("conv payload failed: %+v", info)
	}
}

func TestExtractSessionInfoSelfReferentialParentFiltered(t *testing.T) {
	t.Parallel()

	headers := http.Header{
		"X-Session-ID": []string{"self-session-123"},
	}
	payload := []byte(`{"parent_session_id": "self-session-123"}`)
	info, ok := ExtractSessionInfo(headers, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed")
	}
	if info.SessionID != "header:self-session-123" {
		t.Fatalf("SessionID = %q, want header:self-session-123", info.SessionID)
	}
	if info.ParentSessionID != "" {
		t.Fatalf("ParentSessionID = %q, want empty (self-referential parent must be rejected)", info.ParentSessionID)
	}
}

func TestDeprecatedInMemorySessionTreeStoreCompatibility(t *testing.T) {
	t.Parallel()

	var store SessionTreeStore = NewInMemorySessionTreeStore(100, 0)
	node := store.RecordNode(SessionTreeInfo{
		SessionID:       "child-1",
		ParentSessionID: "root-1",
		AgentName:       "reviewer",
		ClientType:      "pi",
	})
	if node == nil || node.SessionID != "child-1" || node.TreeDepth != 1 {
		t.Fatalf("RecordNode returned invalid node: %+v", node)
	}

	gotNode, ok := store.GetNode("child-1")
	if !ok || gotNode == nil || gotNode.SessionID != "child-1" {
		t.Fatalf("GetNode failed: %+v", gotNode)
	}

	tree := store.GetTree("root-1")
	if len(tree) != 1 || tree[0].SessionID != "child-1" {
		t.Fatalf("GetTree failed: %+v", tree)
	}

	ancestors := store.Ancestors("child-1")
	if len(ancestors) != 1 || ancestors[0] != "root-1" {
		t.Fatalf("Ancestors failed: %+v", ancestors)
	}

	if !store.UpdateAffinity("child-1", "auth-99", "claude", "sonnet") {
		t.Fatal("UpdateAffinity failed")
	}

	if store.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", store.Len())
	}

	store.Clear()
	if store.Len() != 0 {
		t.Fatalf("Len() after Clear = %d, want 0", store.Len())
	}
}

func TestExtractSessionInfoClaudePayloadOutranksGenericHeader(t *testing.T) {
	t.Parallel()

	headers := http.Header{
		"X-Session-ID": []string{"generic-fallback-session"},
	}
	payload := []byte(`{
		"metadata": {
			"user_id": "{\"session_id\":\"claude-real-session\",\"agent_id\":\"reviewer\"}"
		}
	}`)
	info, ok := ExtractSessionInfo(headers, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed")
	}
	if info.ClientType != "claude" || info.SessionID != "claude:claude-real-session:agent:reviewer" {
		t.Fatalf("expected claude identity to outrank generic header, got %+v", info)
	}
}

func TestExtractSessionInfoPromptCacheKeyAndClientReqAndMetadata(t *testing.T) {
	t.Parallel()

	// 1. prompt_cache_key with conversation alias (not a parent-child edge)
	payloadPCK := []byte(`{"prompt_cache_key":"prompt-key-123","conversation":{"id":"conv-456"}}`)
	info, ok := ExtractSessionInfo(nil, payloadPCK, nil)
	if !ok || info.SessionID != "pck:prompt-key-123" || info.ParentSessionID != "" {
		t.Fatalf("pck extraction failed (should not treat conv alias as parent): %+v", info)
	}

	// 1b. prompt_cache_key with explicit parentCandidate
	payloadPCKWithParent := []byte(`{"prompt_cache_key":"prompt-key-123","conversation":{"id":"conv-456"},"parent_session_id":"pck-parent-789"}`)
	infoWithParent, okWithParent := ExtractSessionInfo(nil, payloadPCKWithParent, nil)
	if !okWithParent || infoWithParent.SessionID != "pck:prompt-key-123" || infoWithParent.ParentSessionID != "pck:pck-parent-789" {
		t.Fatalf("pck with parent candidate extraction failed: %+v", infoWithParent)
	}

	// 2. plain metadata.user_id
	payloadUser := []byte(`{"metadata":{"user_id":"user-999"}}`)
	info, ok = ExtractSessionInfo(nil, payloadUser, nil)
	if !ok || info.SessionID != "user:user-999" {
		t.Fatalf("user_id extraction failed: %+v", info)
	}

	// 3. X-Client-Request-Id
	headersReqID := http.Header{"X-Client-Request-Id": []string{"client-req-001"}}
	info, ok = ExtractSessionInfo(headersReqID, nil, nil)
	if !ok || info.SessionID != "clientreq:client-req-001" {
		t.Fatalf("clientreq extraction failed: %+v", info)
	}

	// 4. ExecutionSessionMetadataKey
	meta := map[string]any{
		"execution_session_id": "exec-777",
	}
	info, ok = ExtractSessionInfo(nil, nil, meta)
	if !ok || info.SessionID != "execution:exec-777" {
		t.Fatalf("execution extraction failed: %+v", info)
	}
}

func TestExtractSessionInfoNestedRequestAgent(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"request": {
			"sessionId": "child-sess-1",
			"metadata": {
				"agent_id": "worker-sub"
			}
		}
	}`)
	info, ok := ExtractSessionInfo(nil, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on nested request")
	}
	if info.SessionID != "session:child-sess-1:agent:worker-sub" {
		t.Fatalf("SessionID = %q, want session:child-sess-1:agent:worker-sub", info.SessionID)
	}
	if info.ParentSessionID != "session:child-sess-1" {
		t.Fatalf("ParentSessionID = %q, want session:child-sess-1", info.ParentSessionID)
	}
	if info.AgentName != "worker-sub" {
		t.Fatalf("AgentName = %q, want worker-sub", info.AgentName)
	}
}

func TestExtractSessionInfoClaudeMetadataUserIDWithAgentHeader(t *testing.T) {
	t.Parallel()

	headers := http.Header{
		"X-Claude-Code-Agent-Id": []string{"subagent-uuid-123"},
	}
	payload := []byte(`{
		"metadata": {
			"user_id": "{\"device_id\":\"dev-1\",\"session_id\":\"main-sess-456\"}"
		}
	}`)
	info, ok := ExtractSessionInfo(headers, payload, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on Claude metadata user_id with agent header")
	}
	if info.ClientType != "claude" {
		t.Fatalf("ClientType = %q, want claude", info.ClientType)
	}
	if info.SessionID != "claude:main-sess-456:agent:subagent-uuid-123" {
		t.Fatalf("SessionID = %q, want claude:main-sess-456:agent:subagent-uuid-123", info.SessionID)
	}
	if info.ParentSessionID != "claude:main-sess-456" {
		t.Fatalf("ParentSessionID = %q, want claude:main-sess-456", info.ParentSessionID)
	}
	if info.AgentName != "subagent-uuid-123" {
		t.Fatalf("AgentName = %q, want subagent-uuid-123", info.AgentName)
	}
}

func TestExtractClaudeLegacySessionSuffix(t *testing.T) {
	t.Parallel()

	for _, userID := range []string{"agent_one_session_FACE", "agent_two_session_FACE"} {
		payload := []byte(`{"metadata":{"user_id":"` + userID + `"}}`)
		info, ok := ExtractSessionInfo(nil, payload, nil)
		if !ok || info.SessionID != "user:"+userID {
			t.Errorf("session for %q = %q, want opaque user identity", userID, info.SessionID)
		}
		if got := ExtractExplicitConversationID(nil, payload, nil); got != "" {
			t.Errorf("explicit conversation for %q = %q, want none", userID, got)
		}
	}

	payload := []byte(`{"metadata":{"user_id":"agent_one_session_FACEDBAD-1234-4ABC-8DEF-0123456789AB"}}`)
	const want = "claude:facedbad-1234-4abc-8def-0123456789ab"
	if got := ExtractExplicitConversationID(nil, payload, nil); got != want {
		t.Errorf("explicit conversation = %q, want %q", got, want)
	}
}

func TestExtractSessionInfoNestedSubagentIDAndUserID(t *testing.T) {
	t.Parallel()

	// 1. Nested request with subagent_id
	payloadSub := []byte(`{
		"request": {
			"sessionId": "main-sess-999",
			"metadata": {
				"subagent_id": "worker-sub-999"
			}
		}
	}`)
	info, ok := ExtractSessionInfo(nil, payloadSub, nil)
	if !ok {
		t.Fatal("ExtractSessionInfo failed on nested subagent_id request")
	}
	if info.SessionID != "session:main-sess-999:agent:worker-sub-999" {
		t.Fatalf("SessionID = %q, want session:main-sess-999:agent:worker-sub-999", info.SessionID)
	}
	if info.ParentSessionID != "session:main-sess-999" {
		t.Fatalf("ParentSessionID = %q, want session:main-sess-999", info.ParentSessionID)
	}
	if info.AgentName != "worker-sub-999" {
		t.Fatalf("AgentName = %q, want worker-sub-999", info.AgentName)
	}

	// 2. Nested request with plain user_id
	payloadUser := []byte(`{
		"request": {
			"metadata": {
				"user_id": "nested-user-123"
			}
		}
	}`)
	infoUser, okUser := ExtractSessionInfo(nil, payloadUser, nil)
	if !okUser {
		t.Fatal("ExtractSessionInfo failed on nested user_id request")
	}
	if infoUser.SessionID != "user:nested-user-123" {
		t.Fatalf("SessionID = %q, want user:nested-user-123", infoUser.SessionID)
	}

	// 3. Nested request with promptCacheKey
	payloadPCK := []byte(`{
		"request": {
			"promptCacheKey": "nested-pck-456"
		}
	}`)
	infoPCK, okPCK := ExtractSessionInfo(nil, payloadPCK, nil)
	if !okPCK {
		t.Fatal("ExtractSessionInfo failed on nested promptCacheKey request")
	}
	if infoPCK.SessionID != "pck:nested-pck-456" {
		t.Fatalf("SessionID = %q, want pck:nested-pck-456", infoPCK.SessionID)
	}

	// 4. Nested promptCacheKey when top-level prompt_cache_key is empty string
	payloadPCKShadow := []byte(`{
		"prompt_cache_key": "",
		"request": {
			"promptCacheKey": "nested-pck-valid"
		}
	}`)
	infoShadow, okShadow := ExtractSessionInfo(nil, payloadPCKShadow, nil)
	if !okShadow {
		t.Fatal("ExtractSessionInfo failed on shadowed promptCacheKey request")
	}
	if infoShadow.SessionID != "pck:nested-pck-valid" {
		t.Fatalf("SessionID = %q, want pck:nested-pck-valid", infoShadow.SessionID)
	}
}

func TestBoundSessionIdentitySafetyAndUniqueness(t *testing.T) {
	t.Parallel()

	// Short ID remains unchanged
	shortID := "session:normal-length-session"
	if got := BoundSessionIdentity(shortID); got != shortID {
		t.Fatalf("shortID = %q, want %q", got, shortID)
	}

	// Long ID with Chinese UTF-8 characters exceeding 256 bytes
	longChinese := strings.Repeat("会话测试超长标识符", 20) // ~18 bytes * 20 = 360 bytes
	bounded1 := BoundSessionIdentity(longChinese)
	if len(bounded1) > 256 {
		t.Fatalf("bounded length = %d, want <= 256", len(bounded1))
	}
	if !utf8.ValidString(bounded1) {
		t.Fatalf("bounded string is not valid UTF-8: %q", bounded1)
	}

	// Uniqueness: two long strings differing only at the end must produce distinct bounded IDs
	longA := strings.Repeat("a", 250) + "-worker-1"
	longB := strings.Repeat("a", 250) + "-worker-2"
	boundedA := BoundSessionIdentity(longA)
	boundedB := BoundSessionIdentity(longB)
	if boundedA == boundedB {
		t.Fatalf("collision detected between boundedA and boundedB: %q", boundedA)
	}
	if len(boundedA) > 256 || len(boundedB) > 256 {
		t.Fatalf("bounded lengths = (%d, %d), want <= 256", len(boundedA), len(boundedB))
	}
}

func TestExtractSessionInfoEnhancedHarnesses(t *testing.T) {
	t.Parallel()

	// 1. Roo Code / Cline task headers
	rooHeaders := http.Header{}
	rooHeaders.Set("X-Task-ID", "task-child-001")
	rooHeaders.Set("X-Parent-Task-ID", "task-parent-001")
	info, ok := ExtractSessionInfo(rooHeaders, nil, nil)
	if !ok || info.SessionID != "task:task-child-001" || info.ParentSessionID != "task:task-parent-001" || info.ClientType != "task" || info.AgentName != "subagent" {
		t.Fatalf("Roo Code headers extraction failed: %+v", info)
	}

	// 2. Roo Code / Cline payload
	rooPayload := []byte(`{"taskId":"task-child-002","parentTaskId":"task-parent-002"}`)
	info, ok = ExtractSessionInfo(nil, rooPayload, nil)
	if !ok || info.SessionID != "task:task-child-002" || info.ParentSessionID != "task:task-parent-002" || info.ClientType != "task" || info.AgentName != "subagent" {
		t.Fatalf("Roo Code payload extraction failed: %+v", info)
	}

	// 3. OpenCode parent_id / parentID in payload
	opencodePayload := []byte(`{"session_id":"opencode-child-100","parent_id":"opencode-parent-100"}`)
	info, ok = ExtractSessionInfo(nil, opencodePayload, nil)
	if !ok || info.SessionID != "session:opencode-child-100" || info.ParentSessionID != "session:opencode-parent-100" || info.AgentName != "subagent" {
		t.Fatalf("OpenCode parent_id extraction failed: %+v", info)
	}

	opencodePayload2 := []byte(`{"sessionID":"opencode-child-200","parentID":"opencode-parent-200"}`)
	info, ok = ExtractSessionInfo(nil, opencodePayload2, nil)
	if !ok || info.SessionID != "session:opencode-child-200" || info.ParentSessionID != "session:opencode-parent-200" {
		t.Fatalf("OpenCode parentID extraction failed: %+v", info)
	}

	// 4. OpenClaw forkSource.sessionId & previousSessionId
	openclawPayload1 := []byte(`{"sessionId":"claw-child-1","forkSource":{"sessionId":"claw-parent-1"}}`)
	info, ok = ExtractSessionInfo(nil, openclawPayload1, nil)
	if !ok || info.SessionID != "session:claw-child-1" || info.ParentSessionID != "session:claw-parent-1" || !info.IsFork {
		t.Fatalf("OpenClaw forkSource extraction failed: %+v", info)
	}

	openclawPayload2 := []byte(`{"sessionId":"claw-child-2","previousSessionId":"claw-parent-2"}`)
	info, ok = ExtractSessionInfo(nil, openclawPayload2, nil)
	if !ok || info.SessionID != "session:claw-child-2" || info.ParentSessionID != "session:claw-parent-2" || !info.IsFork {
		t.Fatalf("OpenClaw previousSessionId extraction failed: %+v", info)
	}

	// 5. Hermes Agent child_session_id & parent_subagent_id
	hermesPayload := []byte(`{"child_session_id":"hermes-child-1","parent_subagent_id":"hermes-parent-1"}`)
	info, ok = ExtractSessionInfo(nil, hermesPayload, nil)
	if !ok || info.SessionID != "session:hermes-child-1" || info.ParentSessionID != "session:hermes-parent-1" {
		t.Fatalf("Hermes Agent extraction failed: %+v", info)
	}

	// 6. OpenHands action_id & parent_action_id
	openhandsPayload := []byte(`{"action_id":"openhands-action-1","parent_action_id":"openhands-parent-action"}`)
	info, ok = ExtractSessionInfo(nil, openhandsPayload, nil)
	if !ok || info.SessionID != "task:openhands-action-1" || info.ParentSessionID != "task:openhands-parent-action" || info.ClientType != "task" {
		t.Fatalf("OpenHands action extraction failed: %+v", info)
	}

	// 7. Pi Coding Agent slot parent & parent_session payload
	piSlotHeaders := http.Header{}
	piSlotHeaders.Set("X-Slot-Session-Id", "slot-child-001")
	piSlotHeaders.Set("X-Parent-Slot-Session-Id", "slot-parent-001")
	info, ok = ExtractSessionInfo(piSlotHeaders, nil, nil)
	if !ok || info.SessionID != "slot:slot-child-001" || info.ParentSessionID != "slot:slot-parent-001" || info.ClientType != "pi" || info.AgentName != "subagent" {
		t.Fatalf("Pi slot parent extraction failed: %+v", info)
	}

	piPayload := []byte(`{"prompt_cache_key":"pi-pck-001","parent_session":"pi-parent-001"}`)
	info, ok = ExtractSessionInfo(nil, piPayload, nil)
	if !ok || info.SessionID != "pck:pi-pck-001" || info.ParentSessionID != "pck:pi-parent-001" {
		t.Fatalf("Pi parent_session extraction failed: %+v", info)
	}

	// 8. Claude Code Body metadata.parent_agent_id
	claudeBody := []byte(`{
		"metadata": {
			"user_id": "user_123_acc__session_01a06a06-e830-7da9-a866-98470a94389c",
			"agent_id": "worker-reviewer",
			"parent_agent_id": "orchestrator-main"
		}
	}`)
	info, ok = ExtractSessionInfo(nil, claudeBody, nil)
	if !ok || info.SessionID != "claude:01a06a06-e830-7da9-a866-98470a94389c:agent:worker-reviewer" ||
		info.ParentSessionID != "claude:01a06a06-e830-7da9-a866-98470a94389c:agent:orchestrator-main" ||
		info.AgentName != "worker-reviewer" {
		t.Fatalf("Claude metadata parent_agent_id extraction failed: %+v", info)
	}

	// 9. Generic universal parent headers
	genericHeaders := http.Header{}
	genericHeaders.Set("X-Session-ID", "gen-child-001")
	genericHeaders.Set("X-Parent-ID", "gen-parent-001")
	info, ok = ExtractSessionInfo(genericHeaders, nil, nil)
	if !ok || info.SessionID != "header:gen-child-001" || info.ParentSessionID != "header:gen-parent-001" {
		t.Fatalf("Generic X-Parent-ID header extraction failed: %+v", info)
	}

	convHeaders := http.Header{}
	convHeaders.Set("X-Conversation-Id", "conv-child-001")
	convHeaders.Set("X-Parent-Conversation-Id", "conv-parent-001")
	info, ok = ExtractSessionInfo(convHeaders, nil, nil)
	if !ok || info.SessionID != "conv:conv-child-001" || info.ParentSessionID != "conv:conv-parent-001" {
		t.Fatalf("Conversation X-Parent-Conversation-Id extraction failed: %+v", info)
	}

	threadHeaders := http.Header{}
	threadHeaders.Set("X-Thread-Id", "thread-child-001")
	threadHeaders.Set("X-Parent-Thread-Id", "thread-parent-001")
	info, ok = ExtractSessionInfo(threadHeaders, nil, nil)
	if !ok || info.SessionID != "thread:thread-child-001" || info.ParentSessionID != "thread:thread-parent-001" {
		t.Fatalf("Thread X-Parent-Thread-Id extraction failed: %+v", info)
	}
}

func TestSessionExtractionClonesStringsAgainstBufferMutation(t *testing.T) {
	raw := []byte(`{"session_id":"sess-alpha","parent_session_id":"sess-parent","metadata":{"agent_id":"worker-one"},"messages":[{"role":"user","content":"hello world"}]}`)
	info, ok := ExtractSessionInfo(nil, raw, nil)
	if !ok {
		t.Fatal("expected ExtractSessionInfo to succeed")
	}
	turns := ExtractCanonicalTurns("", raw)
	if len(turns) != 1 || len(turns[0].Parts) != 1 {
		t.Fatalf("unexpected turns: %+v", turns)
	}
	for i := range raw {
		raw[i] = 'X'
	}
	if info.AgentName != "worker-one" {
		t.Fatalf("AgentName corrupted after buffer mutation: got %q, want worker-one", info.AgentName)
	}
	if turns[0].Role != "user" || turns[0].Parts[0].Value != "hello world" {
		t.Fatalf("CanonicalTurn corrupted after buffer mutation: %+v", turns[0])
	}
}

func TestExtractSessionInfoHeaderSessionsIsolateSubagentIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		headers        http.Header
		payload        []byte
		wantClientType string
		wantSessionID  string
		wantParentID   string
		wantAgentName  string
		wantIsSubagent bool
	}{
		{
			name: "antigravity X-Http-Session-Id with X-Agent-Id",
			headers: http.Header{
				"X-Http-Session-Id": []string{"cascade-root-1"},
				"X-Agent-Id":        []string{"swarm-worker-1"},
			},
			wantClientType: "agy",
			wantSessionID:  "agy:cascade-root-1:agent:swarm-worker-1",
			wantParentID:   "agy:cascade-root-1",
			wantAgentName:  "swarm-worker-1",
			wantIsSubagent: true,
		},
		{
			name: "generic X-Session-Id with metadata.agent_id",
			headers: http.Header{
				"X-Session-Id": []string{"sess-root-2"},
			},
			payload:        []byte(`{"metadata":{"agent_id":"teamwork-worker-2"},"messages":[{"role":"user","content":"hi"}]}`),
			wantClientType: "generic",
			wantSessionID:  "header:sess-root-2:agent:teamwork-worker-2",
			wantParentID:   "header:sess-root-2",
			wantAgentName:  "teamwork-worker-2",
			wantIsSubagent: true,
		},
		{
			name: "opencode X-Session-Affinity with non-canonical x-agent-id",
			headers: http.Header{
				"X-Session-Affinity": []string{"oc-root-3"},
				"x-agent-id":         []string{"oc-worker-3"},
			},
			wantClientType: "opencode",
			wantSessionID:  "affinity:oc-root-3:agent:oc-worker-3",
			wantParentID:   "affinity:oc-root-3",
			wantAgentName:  "oc-worker-3",
			wantIsSubagent: true,
		},
		{
			name: "pi X-Slot-Session-Id with metadata.subagent_id",
			headers: http.Header{
				"X-Slot-Session-Id": []string{"pi-slot-4"},
			},
			payload:        []byte(`{"metadata":{"subagent_id":"pi-worker-4"}}`),
			wantClientType: "pi",
			wantSessionID:  "slot:pi-slot-4:agent:pi-worker-4",
			wantParentID:   "slot:pi-slot-4",
			wantAgentName:  "pi-worker-4",
			wantIsSubagent: true,
		},
		{
			name: "pi X-Slot-Session-Id with main agent stays root slot",
			headers: http.Header{
				"X-Slot-Session-Id": []string{"pi-slot-main"},
				"X-Agent-Id":        []string{"main"},
			},
			wantClientType: "pi",
			wantSessionID:  "slot:pi-slot-main",
			wantParentID:   "",
			wantAgentName:  "slot",
			wantIsSubagent: false,
		},
		{
			name: "task X-Task-ID with nested request.metadata.agent_id",
			headers: http.Header{
				"X-Task-ID": []string{"task-root-5"},
			},
			payload:        []byte(`{"request":{"metadata":{"agent_id":"task-worker-5"}}}`),
			wantClientType: "task",
			wantSessionID:  "task:task-root-5:agent:task-worker-5",
			wantParentID:   "task:task-root-5",
			wantAgentName:  "task-worker-5",
			wantIsSubagent: true,
		},
		{
			name: "conversation X-Conversation-Id with X-Claude-Code-Agent-Id",
			headers: http.Header{
				"X-Conversation-Id":      []string{"conv-root-6"},
				"X-Claude-Code-Agent-Id": []string{"conv-worker-6"},
			},
			wantClientType: "conv",
			wantSessionID:  "conv:conv-root-6:agent:conv-worker-6",
			wantParentID:   "conv:conv-root-6",
			wantAgentName:  "conv-worker-6",
			wantIsSubagent: true,
		},
		{
			name: "thread X-Thread-Id with nested request.metadata.subagent_id",
			headers: http.Header{
				"X-Thread-Id": []string{"thread-root-7"},
			},
			payload:        []byte(`{"request":{"metadata":{"subagent_id":"thread-worker-7"}}}`),
			wantClientType: "openai-thread",
			wantSessionID:  "thread:thread-root-7:agent:thread-worker-7",
			wantParentID:   "thread:thread-root-7",
			wantAgentName:  "thread-worker-7",
			wantIsSubagent: true,
		},
		{
			name: "client request X-Client-Request-Id with X-Agent-Id",
			headers: http.Header{
				"X-Client-Request-Id": []string{"req-root-8"},
				"X-Agent-Id":          []string{"req-worker-8"},
			},
			wantClientType: "generic",
			wantSessionID:  "clientreq:req-root-8:agent:req-worker-8",
			wantParentID:   "clientreq:req-root-8",
			wantAgentName:  "req-worker-8",
			wantIsSubagent: true,
		},
		{
			name: "main agent id does not split root session",
			headers: http.Header{
				"X-Http-Session-Id": []string{"cascade-root-main"},
				"X-Agent-Id":        []string{"main"},
			},
			wantClientType: "agy",
			wantSessionID:  "agy:cascade-root-main",
			wantParentID:   "",
			wantAgentName:  "main",
			wantIsSubagent: false,
		},
		{
			name: "distinct parent session header already splits session",
			headers: http.Header{
				"X-Http-Session-Id":   []string{"agy-child-9"},
				"X-Parent-Session-ID": []string{"agy-root-9"},
				"X-Agent-Id":          []string{"worker-9"},
			},
			wantClientType: "agy",
			wantSessionID:  "agy:agy-child-9",
			wantParentID:   "agy:agy-root-9",
			wantAgentName:  "worker-9",
			wantIsSubagent: true,
		},
		{
			name: "self-referential parent session header still splits by agent id",
			headers: http.Header{
				"X-Http-Session-Id":   []string{"agy-root-10"},
				"X-Parent-Session-ID": []string{"agy-root-10"},
				"X-Agent-Id":          []string{"worker-10"},
			},
			wantClientType: "agy",
			wantSessionID:  "agy:agy-root-10:agent:worker-10",
			wantParentID:   "agy:agy-root-10",
			wantAgentName:  "worker-10",
			wantIsSubagent: true,
		},
		{
			name: "nested parent_agent_id scopes parent under root session",
			headers: http.Header{
				"X-Http-Session-Id": []string{"agy-root-11"},
				"X-Agent-Id":        []string{"leaf-11"},
			},
			payload:        []byte(`{"metadata":{"parent_agent_id":"lead-11"}}`),
			wantClientType: "agy",
			wantSessionID:  "agy:agy-root-11:agent:leaf-11",
			wantParentID:   "agy:agy-root-11:agent:lead-11",
			wantAgentName:  "leaf-11",
			wantIsSubagent: true,
		},
		{
			name: "self-referential parent_agent_id falls back to root session parent",
			headers: http.Header{
				"X-Http-Session-Id": []string{"agy-root-12"},
				"X-Agent-Id":        []string{"worker-12"},
			},
			payload:        []byte(`{"metadata":{"parent_agent_id":"worker-12"}}`),
			wantClientType: "agy",
			wantSessionID:  "agy:agy-root-12:agent:worker-12",
			wantParentID:   "agy:agy-root-12",
			wantAgentName:  "worker-12",
			wantIsSubagent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info, ok := ExtractSessionInfo(tc.headers, tc.payload, nil)
			if !ok {
				t.Fatal("ExtractSessionInfo() returned ok=false, want true")
			}
			if info.ClientType != tc.wantClientType {
				t.Errorf("ClientType = %q, want %q", info.ClientType, tc.wantClientType)
			}
			if info.SessionID != tc.wantSessionID {
				t.Errorf("SessionID = %q, want %q", info.SessionID, tc.wantSessionID)
			}
			if info.ParentSessionID != tc.wantParentID {
				t.Errorf("ParentSessionID = %q, want %q", info.ParentSessionID, tc.wantParentID)
			}
			if info.AgentName != tc.wantAgentName {
				t.Errorf("AgentName = %q, want %q", info.AgentName, tc.wantAgentName)
			}
			if info.IsSubagent != tc.wantIsSubagent {
				t.Errorf("IsSubagent = %v, want %v", info.IsSubagent, tc.wantIsSubagent)
			}
		})
	}
}

func TestExtractSessionInfoHeaderMainAgentDoesNotShadowMetadataSubagent(t *testing.T) {
	t.Parallel()

	// Two workers sharing X-Agent-Id: main with distinct metadata.subagent_id must isolate.
	headers := http.Header{
		"X-Http-Session-Id": []string{"cascade-root-1"},
		"X-Agent-Id":        []string{"main"},
	}
	worker1, ok1 := ExtractSessionInfo(headers, []byte(`{"metadata":{"subagent_id":"worker-1"}}`), nil)
	if !ok1 {
		t.Fatal("worker 1 ExtractSessionInfo() returned ok=false")
	}
	worker2, ok2 := ExtractSessionInfo(headers, []byte(`{"metadata":{"subagent_id":"worker-2"}}`), nil)
	if !ok2 {
		t.Fatal("worker 2 ExtractSessionInfo() returned ok=false")
	}
	if worker1.SessionID != "agy:cascade-root-1:agent:worker-1" || worker1.ParentSessionID != "agy:cascade-root-1" || worker1.AgentName != "worker-1" || !worker1.IsSubagent {
		t.Fatalf("worker 1 mismatch: %+v", worker1)
	}
	if worker2.SessionID != "agy:cascade-root-1:agent:worker-2" || worker2.ParentSessionID != "agy:cascade-root-1" || worker2.AgentName != "worker-2" || !worker2.IsSubagent {
		t.Fatalf("worker 2 mismatch: %+v", worker2)
	}
	if worker1.SessionID == worker2.SessionID {
		t.Fatalf("workers collapsed onto same SessionID %q", worker1.SessionID)
	}

	// X-Agent-Id: main must also not shadow nested request.metadata.subagent_id.
	nested, okNested := ExtractSessionInfo(headers, []byte(`{"request":{"metadata":{"subagent_id":"nested-worker-3"}}}`), nil)
	if !okNested || nested.SessionID != "agy:cascade-root-1:agent:nested-worker-3" || nested.ParentSessionID != "agy:cascade-root-1" || nested.AgentName != "nested-worker-3" || !nested.IsSubagent {
		t.Fatalf("nested subagent mismatch: %+v", nested)
	}

	// Top-level metadata.agent_id takes the same priority over X-Agent-Id as body session_id branch.
	prioHeaders := http.Header{
		"X-Session-ID": []string{"sess-prio"},
		"X-Agent-Id":   []string{"header-worker"},
	}
	prioBody := []byte(`{"metadata":{"agent_id":"body-worker"}}`)
	prioInfo, okPrio := ExtractSessionInfo(prioHeaders, prioBody, nil)
	if !okPrio || prioInfo.SessionID != "header:sess-prio:agent:body-worker" || prioInfo.AgentName != "body-worker" || !prioInfo.IsSubagent {
		t.Fatalf("priority mismatch: %+v", prioInfo)
	}
	// Body metadata.agent_id: main falls through to metadata.subagent_id.
	mainMetaInfo, okMainMeta := ExtractSessionInfo(
		http.Header{"X-Session-ID": []string{"sess-prio"}},
		[]byte(`{"metadata":{"agent_id":"main","subagent_id":"sub-worker"}}`),
		nil,
	)
	if !okMainMeta || mainMetaInfo.SessionID != "header:sess-prio:agent:sub-worker" || mainMetaInfo.AgentName != "sub-worker" || !mainMetaInfo.IsSubagent {
		t.Fatalf("metadata.agent_id=main fallback mismatch: %+v", mainMetaInfo)
	}

	// metadata.parent_agent_id: main must not leak into ParentSessionID as a sibling session.
	parentMainInfo, okParentMain := ExtractSessionInfo(
		http.Header{"X-Http-Session-Id": []string{"agy-root-pm"}, "X-Agent-Id": []string{"worker-pm"}},
		[]byte(`{"metadata":{"parent_agent_id":"main"}}`),
		nil,
	)
	if !okParentMain || parentMainInfo.SessionID != "agy:agy-root-pm:agent:worker-pm" || parentMainInfo.ParentSessionID != "agy:agy-root-pm" {
		t.Fatalf("parent_agent_id=main mismatch: %+v", parentMainInfo)
	}
}

func TestExtractSessionInfoHeaderSessionReservedAgentDelimiterNoCollision(t *testing.T) {
	t.Parallel()

	// Raw root session containing ":agent:" must not collide with root "r" + subagent "w".
	rootLiteral, okRoot := ExtractSessionInfo(http.Header{"X-Http-Session-Id": []string{"r:agent:w"}}, nil, nil)
	if !okRoot {
		t.Fatal("root literal ExtractSessionInfo() returned ok=false")
	}
	subNormal, okSub := ExtractSessionInfo(http.Header{
		"X-Http-Session-Id": []string{"r"},
		"X-Agent-Id":        []string{"w"},
	}, nil, nil)
	if !okSub {
		t.Fatal("normal subagent ExtractSessionInfo() returned ok=false")
	}
	if subNormal.SessionID != "agy:r:agent:w" || subNormal.ParentSessionID != "agy:r" || !subNormal.IsSubagent {
		t.Fatalf("normal subagent format changed: %+v", subNormal)
	}
	if rootLiteral.SessionID == subNormal.SessionID {
		t.Fatalf("collision between raw root session %q and subagent (%q, %q): both produced %q", "r:agent:w", "r", "w", rootLiteral.SessionID)
	}
	if rootLiteral.IsSubagent || strings.Contains(rootLiteral.SessionID, ":agent:") {
		t.Fatalf("raw root session must remain non-subagent without reserved delimiter: %+v", rootLiteral)
	}

	// Additional delimiter / escape boundary cases must all be pairwise distinct.
	cases := []struct {
		name    string
		headers http.Header
	}{
		{name: "root r:agent:w", headers: http.Header{"X-Http-Session-Id": []string{"r:agent:w"}}},
		{name: "root r:agent~;w", headers: http.Header{"X-Http-Session-Id": []string{"r:agent~;w"}}},
		{name: "root :agent:agent:", headers: http.Header{"X-Http-Session-Id": []string{":agent:agent:"}}},
		{name: "sub (r, w)", headers: http.Header{"X-Http-Session-Id": []string{"r"}, "X-Agent-Id": []string{"w"}}},
		{name: "sub (r:agent:a, b)", headers: http.Header{"X-Http-Session-Id": []string{"r:agent:a"}, "X-Agent-Id": []string{"b"}}},
		{name: "sub (r, a:agent:b)", headers: http.Header{"X-Http-Session-Id": []string{"r"}, "X-Agent-Id": []string{"a:agent:b"}}},
	}
	seen := make(map[string]string, len(cases))
	for _, tc := range cases {
		info, ok := ExtractSessionInfo(tc.headers, nil, nil)
		if !ok {
			t.Fatalf("%s: ExtractSessionInfo() returned ok=false", tc.name)
		}
		if prev, dup := seen[info.SessionID]; dup {
			t.Fatalf("SessionID collision %q between %q and %q", info.SessionID, prev, tc.name)
		}
		seen[info.SessionID] = tc.name
	}

	// Child subagent and explicit parent header under raw root "r:agent:w" must link to rootLiteral.SessionID.
	subUnderLiteral, okSubLit := ExtractSessionInfo(http.Header{
		"X-Http-Session-Id": []string{"r:agent:w"},
		"X-Agent-Id":        []string{"child"},
	}, nil, nil)
	if !okSubLit || subUnderLiteral.ParentSessionID != rootLiteral.SessionID || !subUnderLiteral.IsSubagent {
		t.Fatalf("subagent under escaped root did not link to root %q: %+v", rootLiteral.SessionID, subUnderLiteral)
	}
	childWithParentHeader, okChildHdr := ExtractSessionInfo(http.Header{
		"X-Http-Session-Id":   []string{"child-sess"},
		"X-Parent-Session-ID": []string{"r:agent:w"},
	}, nil, nil)
	if !okChildHdr || childWithParentHeader.ParentSessionID != rootLiteral.SessionID {
		t.Fatalf("explicit parent header did not link to root %q: %+v", rootLiteral.SessionID, childWithParentHeader)
	}

	// Shared header/body namespaces (thread:, task:, conv:, session:) must encode consistently
	// so body root IDs containing ":agent:" never collide with header/body subagent IDs.
	sharedCases := []struct {
		name           string
		bodyRoot       []byte
		subHeaders     http.Header
		subBody        []byte
		wantSubSession string
	}{
		{
			name:           "thread namespace body root vs header subagent",
			bodyRoot:       []byte(`{"thread_id":"r:agent:w"}`),
			subHeaders:     http.Header{"X-Thread-Id": []string{"r"}, "X-Agent-Id": []string{"w"}},
			wantSubSession: "thread:r:agent:w",
		},
		{
			name:           "task namespace body root vs header subagent",
			bodyRoot:       []byte(`{"task_id":"r:agent:w"}`),
			subHeaders:     http.Header{"X-Task-ID": []string{"r"}, "X-Agent-Id": []string{"w"}},
			wantSubSession: "task:r:agent:w",
		},
		{
			name:           "conv object namespace body root vs header subagent",
			bodyRoot:       []byte(`{"conversation":{"id":"r:agent:w"}}`),
			subHeaders:     http.Header{"X-Conversation-Id": []string{"r"}, "X-Agent-Id": []string{"w"}},
			wantSubSession: "conv:r:agent:w",
		},
		{
			name:           "conv legacy namespace body root vs header subagent",
			bodyRoot:       []byte(`{"conversation_id":"r:agent:w"}`),
			subHeaders:     http.Header{"X-Conversation-Id": []string{"r"}, "X-Agent-Id": []string{"w"}},
			wantSubSession: "conv:r:agent:w",
		},
		{
			name:           "session namespace body root vs body subagent",
			bodyRoot:       []byte(`{"session_id":"r:agent:w"}`),
			subBody:        []byte(`{"session_id":"r","metadata":{"agent_id":"w"}}`),
			wantSubSession: "session:r:agent:w",
		},
	}
	for _, tc := range sharedCases {
		bodyRootInfo, okBody := ExtractSessionInfo(nil, tc.bodyRoot, nil)
		if !okBody {
			t.Fatalf("%s: body root ExtractSessionInfo() returned ok=false", tc.name)
		}
		subInfo, okSubCase := ExtractSessionInfo(tc.subHeaders, tc.subBody, nil)
		if !okSubCase {
			t.Fatalf("%s: subagent ExtractSessionInfo() returned ok=false", tc.name)
		}
		if subInfo.SessionID != tc.wantSubSession {
			t.Fatalf("%s: subagent SessionID = %q, want %q", tc.name, subInfo.SessionID, tc.wantSubSession)
		}
		if bodyRootInfo.SessionID == subInfo.SessionID {
			t.Fatalf("%s: collision between body root and subagent: both produced %q", tc.name, bodyRootInfo.SessionID)
		}
		if strings.Contains(bodyRootInfo.SessionID, ":agent:") {
			t.Fatalf("%s: body root SessionID %q still contains reserved delimiter", tc.name, bodyRootInfo.SessionID)
		}
	}

	// Header child referencing body thread root "r:agent:w" must resolve to the same encoded root ID.
	bodyThreadRoot, okThreadRoot := ExtractSessionInfo(nil, []byte(`{"thread_id":"r:agent:w"}`), nil)
	if !okThreadRoot {
		t.Fatal("body thread root ExtractSessionInfo() returned ok=false")
	}
	headerThreadSub, okThreadSub := ExtractSessionInfo(http.Header{
		"X-Thread-Id": []string{"r:agent:w"},
		"X-Agent-Id":  []string{"child"},
	}, nil, nil)
	if !okThreadSub || headerThreadSub.ParentSessionID != bodyThreadRoot.SessionID {
		t.Fatalf("header thread subagent parent = %q, want encoded body root %q", headerThreadSub.ParentSessionID, bodyThreadRoot.SessionID)
	}
}
