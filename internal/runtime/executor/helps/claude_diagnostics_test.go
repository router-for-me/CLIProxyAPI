package helps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeDiagnosticsTracksCompletedMessagePerCredentialSession(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	key, sequence, previous := BeginClaudeDiagnostics("credential-a", "session-a")
	if key == "" || sequence != 1 || previous != "" {
		t.Fatalf("first begin = %q/%d/%q, want key/1/empty", key, sequence, previous)
	}
	CommitClaudeDiagnostics(key, sequence, "msg_first")
	_, secondSequence, previous := BeginClaudeDiagnostics("credential-a", "session-a")
	if secondSequence != 2 || previous != "msg_first" {
		t.Fatalf("second begin = %d/%q, want 2/msg_first", secondSequence, previous)
	}

	_, _, otherSession := BeginClaudeDiagnostics("credential-a", "session-b")
	_, _, otherCredential := BeginClaudeDiagnostics("credential-b", "session-a")
	if otherSession != "" || otherCredential != "" {
		t.Fatalf("diagnostics leaked across identity: session=%q credential=%q", otherSession, otherCredential)
	}
}

func TestClaudeDiagnosticsRejectsExpiredGenerationCommit(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	key, expiredSequence, _ := BeginClaudeDiagnostics("credential", "session")
	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[key]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeDiagnosticsState.entries[key] = entry
	claudeDiagnosticsState.Unlock()

	newKey, currentSequence, previous := BeginClaudeDiagnostics("credential", "session")
	if newKey != key || currentSequence <= expiredSequence || previous != "" {
		t.Fatalf("new generation = %q/%d/%q, want same key/new sequence/empty", newKey, currentSequence, previous)
	}
	CommitClaudeDiagnostics(newKey, currentSequence, "msg_current")
	CommitClaudeDiagnostics(key, expiredSequence, "msg_expired")
	_, _, previous = BeginClaudeDiagnostics("credential", "session")
	if previous != "msg_current" {
		t.Fatalf("previous message = %q, want current generation", previous)
	}
}

func TestClaudeDiagnosticsCacheEvictsOldestEntriesWithinCapacity(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	firstKey, firstSequence, _ := BeginClaudeDiagnostics("credential", "session-0")
	var newestKey string
	for index := 1; index <= claudeDiagnosticsMaxEntries; index++ {
		newestKey, _, _ = BeginClaudeDiagnostics("credential", fmt.Sprintf("session-%d", index))
	}

	claudeDiagnosticsState.Lock()
	entryCount := len(claudeDiagnosticsState.entries)
	_, firstFound := claudeDiagnosticsState.entries[firstKey]
	_, newestFound := claudeDiagnosticsState.entries[newestKey]
	claudeDiagnosticsState.Unlock()
	if entryCount > claudeDiagnosticsMaxEntries {
		t.Fatalf("cache entries = %d, want at most %d", entryCount, claudeDiagnosticsMaxEntries)
	}
	if firstFound {
		t.Fatal("oldest diagnostics entry was not evicted")
	}
	if !newestFound {
		t.Fatal("newest diagnostics entry was evicted")
	}

	newKey, newSequence, _ := BeginClaudeDiagnostics("credential", "session-0")
	if newKey != firstKey || newSequence <= firstSequence {
		t.Fatalf("recreated generation = %q/%d, want same key after sequence %d", newKey, newSequence, firstSequence)
	}
	CommitClaudeDiagnostics(newKey, newSequence, "msg_recreated")
	CommitClaudeDiagnostics(firstKey, firstSequence, "msg_evicted")
	_, _, previous := BeginClaudeDiagnostics("credential", "session-0")
	if previous != "msg_recreated" {
		t.Fatalf("previous message = %q, want recreated generation", previous)
	}
}

func TestClaudeDiagnosticsRejectsLateOlderCommit(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	key, first, _ := BeginClaudeDiagnostics("credential", "session")
	_, second, _ := BeginClaudeDiagnostics("credential", "session")
	CommitClaudeDiagnostics(key, second, "msg_newer")
	CommitClaudeDiagnostics(key, first, "msg_older")
	_, _, previous := BeginClaudeDiagnostics("credential", "session")
	if previous != "msg_newer" {
		t.Fatalf("previous message = %q, want newer completed generation", previous)
	}
}

func TestClaudeContinuityTracksRequestIDAndPromptID(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Turn 1: New prompt turn
	key, seq1, prevMsg, prevReq, prompt1 := BeginClaudeContinuity("cred-1", "sess-1", true, "")
	if prevMsg != "" || prevReq != "" || prompt1 == "" {
		t.Fatalf("turn 1 = prevMsg:%q prevReq:%q prompt:%q, want empty prevs and fresh prompt", prevMsg, prevReq, prompt1)
	}
	CommitClaudeContinuity(key, seq1, "msg_01aaa", "req_01bbb", prompt1)

	// Turn 1.1: Tool continuation turn (not new prompt)
	_, seq2, prevMsg, prevReq, prompt2 := BeginClaudeContinuity("cred-1", "sess-1", false, "")
	if prevMsg != "msg_01aaa" || prevReq != "req_01bbb" {
		t.Fatalf("turn 1.1 = prevMsg:%q prevReq:%q, want msg_01aaa / req_01bbb", prevMsg, prevReq)
	}
	if prompt2 != prompt1 {
		t.Fatalf("turn 1.1 prompt = %q, want same prompt %q as turn 1", prompt2, prompt1)
	}
	CommitClaudeContinuity(key, seq2, "msg_01ccc", "req_01ddd", prompt2)

	// Turn 2: New prompt turn
	_, _, prevMsg, prevReq, prompt3 := BeginClaudeContinuity("cred-1", "sess-1", true, "")
	if prevMsg != "msg_01ccc" || prevReq != "req_01ddd" {
		t.Fatalf("turn 2 = prevMsg:%q prevReq:%q, want msg_01ccc / req_01ddd", prevMsg, prevReq)
	}
	if prompt3 == prompt1 {
		t.Fatalf("turn 2 prompt = %q, want new prompt different from %q", prompt3, prompt1)
	}
}

func TestClaudeContinuityHelperPredicates(t *testing.T) {
	probeBody := []byte(`{"model":"claude-fable-5-1","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]}`)
	if !IsClaudeProbeOrHelperRequest(probeBody) {
		t.Fatal("IsClaudeProbeOrHelperRequest(fable probe) = false, want true")
	}

	quotaProbeBody := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`)
	if !IsClaudeProbeOrHelperRequest(quotaProbeBody) {
		t.Fatal("IsClaudeProbeOrHelperRequest(quota probe) = false, want true")
	}

	ordinaryHiMaxTokens1 := []byte(`{"model":"claude-fable-5-1","max_tokens":1,"messages":[{"role":"user","content":"Hi"}]}`)
	if IsClaudeProbeOrHelperRequest(ordinaryHiMaxTokens1) {
		t.Fatal("IsClaudeProbeOrHelperRequest(ordinary Hi max_tokens=1) = true, want false")
	}

	multiTurnMaxTokens1 := []byte(`{"model":"claude-sonnet-5","max_tokens":1,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"what is 1+1?"}]}`)
	if IsClaudeProbeOrHelperRequest(multiTurnMaxTokens1) {
		t.Fatal("IsClaudeProbeOrHelperRequest(multi-turn max_tokens=1) = true, want false")
	}

	withToolsMaxTokens1 := []byte(`{"model":"claude-sonnet-5","max_tokens":1,"messages":[{"role":"user","content":"Hi"}],"tools":[{"name":"t1","description":"tool"}]}`)
	if IsClaudeProbeOrHelperRequest(withToolsMaxTokens1) {
		t.Fatal("IsClaudeProbeOrHelperRequest(tools max_tokens=1) = true, want false")
	}

	titleBody := []byte(`{"model":"claude-haiku-4-5-20251001","output_config":{"format":{"schema":{"properties":{"title":{"type":"string"}}}}},"messages":[{"role":"user","content":"Return a short title summarizing this conversation"}]}`)
	if !IsClaudeProbeOrHelperRequest(titleBody) {
		t.Fatal("IsClaudeProbeOrHelperRequest(title helper) = false, want true")
	}

	ordinaryTitleSchema := []byte(`{"model":"claude-haiku-4-5-20251001","output_config":{"format":{"schema":{"properties":{"title":{"type":"string"}}}}},"messages":[{"role":"user","content":"what is the title of the book?"}]}`)
	if IsClaudeProbeOrHelperRequest(ordinaryTitleSchema) {
		t.Fatal("IsClaudeProbeOrHelperRequest(ordinary title schema) = true, want false")
	}

	relocatedTitleBody := []byte(`{"model":"claude-sonnet-5","system":[{"type":"text","text":"cli-identity"}],"messages":[{"role":"system","content":"Return a short title summarizing this conversation"}]}`)
	if !IsClaudeProbeOrHelperRequest(relocatedTitleBody) {
		t.Fatal("IsClaudeProbeOrHelperRequest(relocated title system in messages) = false, want true")
	}

	toolResultBody := []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	if IsClaudeNewPromptTurn(toolResultBody) {
		t.Fatal("IsClaudeNewPromptTurn(tool_result) = true, want false")
	}

	newPromptBody := []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"explain sorting"}]}`)
	if !IsClaudeNewPromptTurn(newPromptBody) {
		t.Fatal("IsClaudeNewPromptTurn(user text) = false, want true")
	}

	subagentHeader := http.Header{"X-Claude-Code-Agent-Id": []string{"sub-1"}}
	if !IsClaudeSubagentRequest(subagentHeader, []byte(`{}`)) {
		t.Fatal("IsClaudeSubagentRequest(agent header) = false, want true")
	}

	subagentMetaBody := []byte(`{"metadata":{"user_id":"{\"device_id\":\"dev\",\"session_id\":\"sess\",\"parent_session_id\":\"parent-1\"}"}}`)
	if !IsClaudeSubagentRequest(nil, subagentMetaBody) {
		t.Fatal("IsClaudeSubagentRequest(parent_session_id) = false, want true")
	}

	billingSystemBody := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.258.1e2; cc_entrypoint=cli; cch=00000; cc_prev_req=req_01abc; cc_prompt_id=3c6489dc-badc-42b2-bd28-49f8ebabfedd;"}]}`)
	prevReq, promptID := ExtractClaudeBillingTags(billingSystemBody)
	if prevReq != "req_01abc" || promptID != "3c6489dc-badc-42b2-bd28-49f8ebabfedd" {
		t.Fatalf("ExtractClaudeBillingTags = %q, %q; want req_01abc, 3c6489dc-badc-42b2-bd28-49f8ebabfedd", prevReq, promptID)
	}
}

func TestIsValidClaudePromptID(t *testing.T) {
	v4 := uuid.NewString()
	if !IsValidClaudePromptID(v4) {
		t.Fatalf("IsValidClaudePromptID(%q) = false, want true", v4)
	}

	// UUIDv1 should be rejected
	v1 := "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	if IsValidClaudePromptID(v1) {
		t.Fatalf("IsValidClaudePromptID(v1 %q) = true, want false", v1)
	}

	// UUIDv4 with non-RFC4122 variant (variant bits 0xxx instead of 10xx, e.g. '0' instead of '8','9','a','b')
	nonRFC4122 := "3c6489dc-badc-42b2-0d28-49f8ebabfedd"
	if IsValidClaudePromptID(nonRFC4122) {
		t.Fatalf("IsValidClaudePromptID(non-RFC4122 variant %q) = true, want false", nonRFC4122)
	}

	// All zeros UUID should be rejected (version 0)
	allZeros := "00000000-0000-0000-0000-000000000000"
	if IsValidClaudePromptID(allZeros) {
		t.Fatalf("IsValidClaudePromptID(all zeros %q) = true, want false", allZeros)
	}

	// Invalid format strings
	for _, invalid := range []string{"", "not-a-uuid", "12345", "3c6489dc-badc-42b2-bd28-49f8ebabfedd-extra"} {
		if IsValidClaudePromptID(invalid) {
			t.Fatalf("IsValidClaudePromptID(%q) = true, want false", invalid)
		}
	}
}

func TestClaudeContinuityConcurrentOverlappingPromptID(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Turn 1 starts (in-flight, not committed)
	key, seq1, _, _, prompt1 := BeginClaudeContinuity("cred-1", "sess-1", true, "")

	// Turn 2 starts concurrently before Turn 1 commits
	_, seq2, _, _, prompt2 := BeginClaudeContinuity("cred-1", "sess-1", true, "")
	if prompt1 == prompt2 {
		t.Fatalf("turn 1 and turn 2 got same prompt %q, want distinct", prompt1)
	}

	// Turn 1 completes upstream and commits
	CommitClaudeContinuity(key, seq1, "msg_01aaa", "req_01bbb", prompt1)

	// Turn 1.1 tool continuation starts (not new turn)
	_, _, prevMsg, prevReq, prompt11 := BeginClaudeContinuity("cred-1", "sess-1", false, "")
	if prevMsg != "msg_01aaa" || prevReq != "req_01bbb" {
		t.Fatalf("turn 1.1 prevMsg=%q prevReq=%q, want msg_01aaa / req_01bbb", prevMsg, prevReq)
	}
	if prompt11 != prompt1 {
		t.Fatalf("turn 1.1 prompt=%q, want committed turn 1 prompt %q, not overwritten by uncommitted turn 2 (%q)", prompt11, prompt1, prompt2)
	}

	// Turn 2 completes upstream and commits
	CommitClaudeContinuity(key, seq2, "msg_01ccc", "req_01ddd", prompt2)

	// Turn 2.1 tool continuation starts
	_, _, prevMsg2, prevReq2, prompt21 := BeginClaudeContinuity("cred-1", "sess-1", false, "")
	if prevMsg2 != "msg_01ccc" || prevReq2 != "req_01ddd" {
		t.Fatalf("turn 2.1 prevMsg=%q prevReq=%q, want msg_01ccc / req_01ddd", prevMsg2, prevReq2)
	}
	if prompt21 != prompt2 {
		t.Fatalf("turn 2.1 prompt=%q, want committed turn 2 prompt %q", prompt21, prompt2)
	}
}

func TestClaudeContinuityClearsStaleRequestID(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Turn 1: has valid request-id
	key, seq1, _, _, p1 := BeginClaudeContinuity("cred-1", "sess-1", true, "")
	CommitClaudeContinuity(key, seq1, "msg_01aaa", "req_01bbb", p1)

	// Turn 1.1: verify prevReq is req_01bbb
	_, seq2, _, prevReq1, p2 := BeginClaudeContinuity("cred-1", "sess-1", false, "")
	if prevReq1 != "req_01bbb" {
		t.Fatalf("turn 1.1 prevReq = %q, want req_01bbb", prevReq1)
	}

	// Turn 1.1 finishes, but upstream returned no request-id
	CommitClaudeContinuity(key, seq2, "msg_01ccc", "", p2)

	// Turn 2: verify prevReq is empty, NOT stale req_01bbb
	_, _, prevMsg, prevReq2, _ := BeginClaudeContinuity("cred-1", "sess-1", true, "")
	if prevMsg != "msg_01ccc" {
		t.Fatalf("turn 2 prevMsg = %q, want msg_01ccc", prevMsg)
	}
	if prevReq2 != "" {
		t.Fatalf("turn 2 prevReq = %q, want empty (must not retain stale request-id from prior turn)", prevReq2)
	}
}

func TestClaudeContinuity_ExpiredEntryDoesNotInheritPromptID(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	key, _, _, _, p1 := BeginClaudeContinuity("cred-expire", "sess-expire", true, "")
	if p1 == "" {
		t.Fatal("expected non-empty promptID")
	}

	// Expire entry manually
	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[key]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeDiagnosticsState.entries[key] = entry
	claudeDiagnosticsState.Unlock()

	// Tool continuation call (isNewPromptTurn = false) without explicit prompt ID on expired entry
	_, _, _, _, p2 := BeginClaudeContinuity("cred-expire", "sess-expire", false, "")
	if p2 == "" {
		t.Fatal("new generation must generate non-empty prompt ID")
	}
	if p2 == p1 {
		t.Fatalf("new generation inherited expired prompt ID: %s", p1)
	}
}

func TestIsClaudeProbeRequest_MultiContentBlocksNotAProbe(t *testing.T) {
	// A request with max_tokens: 1 and multiple content blocks where one happens to be "quota"
	// but another is a regular prompt must NOT be treated as a probe.
	payload := []byte(`{
		"model": "claude-sonnet-5",
		"max_tokens": 1,
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "quota"},
				{"type": "text", "text": "Please write an analysis of the codebase."}
			]
		}]
	}`)
	if IsClaudeProbeOrHelperRequest(payload) {
		t.Fatal("multi-content user prompt with non-quota text must not be classified as a probe")
	}
}

func TestIsClaudeProbeRequest_SingleContentBlockWithReminderIsProbe(t *testing.T) {
	// A probe request with a system-reminder block and a single quota block IS a probe.
	payload := []byte(`{
		"model": "claude-sonnet-5",
		"max_tokens": 1,
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "<system-reminder>some reminder</system-reminder>"},
				{"type": "text", "text": "quota"}
			]
		}]
	}`)
	if !IsClaudeProbeOrHelperRequest(payload) {
		t.Fatal("probe with system reminder and single quota block must be classified as a probe")
	}
}

func TestClaudePayloadHas1hTTL(t *testing.T) {
	tests := []struct {
		name    string
		payload []byte
		want    bool
	}{
		{
			name:    "empty payload",
			payload: []byte(""),
			want:    false,
		},
		{
			name:    "invalid json",
			payload: []byte("not-json"),
			want:    false,
		},
		{
			name:    "no cache control",
			payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
			want:    false,
		},
		{
			name:    "default 5m ephemeral",
			payload: []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`),
			want:    false,
		},
		{
			name:    "message content with 1h ttl",
			payload: []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`),
			want:    true,
		},
		{
			name:    "system block with 1h ttl",
			payload: []byte(`{"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`),
			want:    true,
		},
		{
			name:    "tool block with 1h ttl",
			payload: []byte(`{"tools":[{"name":"tool1","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`),
			want:    true,
		},
		{
			name:    "message text mentions ttl 1h without cache control",
			payload: []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"can you set ttl: 1h"}]}]}`),
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClaudePayloadHas1hTTL(tt.payload); got != tt.want {
				t.Fatalf("ClaudePayloadHas1hTTL() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClaudeSubagentRequests1h(t *testing.T) {
	// 1. Neither header nor payload has 1h
	headers := http.Header{}
	payload := []byte(`{"messages":[{"role":"user","content":"task"}]}`)
	if ClaudeSubagentRequests1h(headers, payload) {
		t.Fatal("ClaudeSubagentRequests1h() = true, want false when no 1h requested")
	}

	// 2. Payload has 1h
	payloadWith1h := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"task","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
	if !ClaudeSubagentRequests1h(headers, payloadWith1h) {
		t.Fatal("ClaudeSubagentRequests1h() = false, want true when payload has 1h")
	}

	// 3. Header has extended-cache-ttl beta
	headersWithBeta := http.Header{}
	headersWithBeta.Set("Anthropic-Beta", "claude-code-20250219,extended-cache-ttl-2025-04-11")
	if !ClaudeSubagentRequests1h(headersWithBeta, payload) {
		t.Fatal("ClaudeSubagentRequests1h() = false, want true when header has extended-cache-ttl beta")
	}
}

func TestPinClaudeSessionDateAnchorsFirstRequestAndReanchorsAfterTTL(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	key, _, _ := BeginClaudeDiagnostics("credential", "session")
	if got := PinClaudeSessionDate(key, "session", "2026-08-01", 0); got != "2026-08-01" {
		t.Fatalf("first pin = %q, want 2026-08-01", got)
	}
	// Later requests of the same session keep the anchor even when the
	// candidate date has flipped past local midnight.
	if got := PinClaudeSessionDate(key, "session", "2026-08-02", 0); got != "2026-08-01" {
		t.Fatalf("second pin = %q, want anchored 2026-08-01", got)
	}

	// With no retention, continuity TTL expiry preserves the legacy anchor.
	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[key]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeDiagnosticsState.entries[key] = entry
	claudeDiagnosticsState.Unlock()
	BeginClaudeDiagnostics("credential", "session")
	if got := PinClaudeSessionDate(key, "session", "2026-08-02", 0); got != "2026-08-02" {
		t.Fatalf("post-TTL pin = %q, want re-anchored 2026-08-02", got)
	}

	// Unknown keys (no continuity entry) fall back to the candidate date,
	// preserving the pre-pinning per-request behaviour.
	if got := PinClaudeSessionDate("unknown-key", "", "2026-08-03", 0); got != "2026-08-03" {
		t.Fatalf("unknown key pin = %q, want candidate 2026-08-03", got)
	}
}

func TestPinClaudeSessionDateRetentionSurvivesContinuityTTLAndCredentialSwitch(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	retention := 7 * 24 * time.Hour
	keyA, _, _ := BeginClaudeDiagnostics("credential-a", "session")
	if got := PinClaudeSessionDate(keyA, "session", "2026-08-01", retention); got != "2026-08-01" {
		t.Fatalf("first pin = %q, want 2026-08-01", got)
	}

	claudeDiagnosticsState.Lock()
	entry := claudeDiagnosticsState.entries[keyA]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeDiagnosticsState.entries[keyA] = entry
	claudeDiagnosticsState.lastCleanup = time.Time{}
	claudeDiagnosticsState.Unlock()
	BeginClaudeDiagnostics("credential-a", "session")
	if got := PinClaudeSessionDate(keyA, "session", "2026-08-02", retention); got != "2026-08-01" {
		t.Fatalf("post-continuity-TTL pin = %q, want anchored 2026-08-01", got)
	}

	keyB, _, _ := BeginClaudeDiagnostics("credential-b", "session")
	if got := PinClaudeSessionDate(keyB, "session", "2026-08-02", retention); got != "2026-08-01" {
		t.Fatalf("post-credential-switch pin = %q, want anchored 2026-08-01", got)
	}

	claudeDiagnosticsState.Lock()
	delete(claudeDiagnosticsState.entries, keyA)
	delete(claudeDiagnosticsState.entries, keyB)
	for pinKey := range claudeDiagnosticsState.datePins {
		pin := claudeDiagnosticsState.datePins[pinKey]
		pin.expiresAt = time.Now().Add(-time.Second)
		claudeDiagnosticsState.datePins[pinKey] = pin
	}
	claudeDiagnosticsState.lastCleanup = time.Time{}
	claudeDiagnosticsState.Unlock()
	keyC, _, _ := BeginClaudeDiagnostics("credential-c", "session")
	if got := PinClaudeSessionDate(keyC, "session", "2026-08-02", retention); got != "2026-08-02" {
		t.Fatalf("post-pin-TTL pin = %q, want re-anchored 2026-08-02", got)
	}
}

type fakeClaudeSessionDatePinKVClient struct {
	mu           sync.Mutex
	values       map[string][]byte
	err          error
	casErr       error
	getCalls     int
	setNXCalls   int
	casCalls     int
	lastSetNXTTL time.Duration
	lastCASTTL   time.Duration
	onKVGet      func()
}

func (f *fakeClaudeSessionDatePinKVClient) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	f.mu.Lock()
	f.getCalls++
	if f.err != nil {
		err := f.err
		f.mu.Unlock()
		return nil, false, err
	}
	raw, ok := f.values[key]
	var cloned []byte
	if ok {
		cloned = append([]byte(nil), raw...)
	}
	hook := f.onKVGet
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if !ok {
		return nil, false, nil
	}
	return cloned, true, nil
}

func (f *fakeClaudeSessionDatePinKVClient) KVSetNX(_ context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setNXCalls++
	if f.err != nil {
		return false, f.err
	}
	f.lastSetNXTTL = ttl
	if _, exists := f.values[key]; exists {
		return false, nil
	}
	f.values[key] = append([]byte(nil), value...)
	return true, nil
}

func (f *fakeClaudeSessionDatePinKVClient) KVCompareAndSwap(_ context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.casCalls++
	if f.err != nil {
		return false, f.err
	}
	if f.casErr != nil {
		return false, f.casErr
	}
	f.lastCASTTL = ttl
	cur, exists := f.values[key]
	if exists != expectedExists {
		return false, nil
	}
	if expectedExists && !bytes.Equal(cur, expected) {
		return false, nil
	}
	f.values[key] = append([]byte(nil), value...)
	return true, nil
}

func TestPinClaudeSessionDateKVPersistsPermanentlyAndIgnoresRetention(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	fakeKV := &fakeClaudeSessionDatePinKVClient{values: make(map[string][]byte)}
	prevClientFunc := currentClaudeSessionDatePinKVClient
	currentClaudeSessionDatePinKVClient = func() (claudeSessionDatePinKVClient, bool, error) {
		return fakeKV, true, nil
	}
	defer func() {
		currentClaudeSessionDatePinKVClient = prevClientFunc
	}()

	if !IsClaudeSessionDatePinKVActive() {
		t.Fatal("IsClaudeSessionDatePinKVActive() = false, want true")
	}

	// First request with retention = 0 still persists permanently in KV.
	keyA, _, _ := BeginClaudeDiagnostics("credential-a", "session-kv")
	if got := PinClaudeSessionDate(keyA, "session-kv", "2026-08-01", 0); got != "2026-08-01" {
		t.Fatalf("first KV pin = %q, want 2026-08-01", got)
	}
	if fakeKV.setNXCalls != 1 || fakeKV.casCalls != 0 {
		t.Fatalf("KV writes after first pin: setNX=%d cas=%d, want 1/0", fakeKV.setNXCalls, fakeKV.casCalls)
	}
	if fakeKV.lastSetNXTTL != 0 {
		t.Fatalf("KVSetNX TTL = %v, want 0 (permanent)", fakeKV.lastSetNXTTL)
	}
	wantKVKey := "cpa:claude:session-date-pin:" + ClaudeSessionDatePinKey("session-kv")
	if string(fakeKV.values[wantKVKey]) != "2026-08-01" {
		t.Fatalf("KV stored value at %q = %q, want 2026-08-01", wantKVKey, string(fakeKV.values[wantKVKey]))
	}

	// Lookup ignores retention <= 0 when KV is active.
	if got := LookupClaudeSessionDatePin("session-kv", 0); got != "2026-08-01" {
		t.Fatalf("LookupClaudeSessionDatePin(retention=0) = %q, want 2026-08-01", got)
	}

	// Simulate process restart (wiping all in-memory state) and credential switch.
	resetClaudeDiagnosticsForTest()
	keyB, _, _ := BeginClaudeDiagnostics("credential-b", "session-kv")
	if got := PinClaudeSessionDate(keyB, "session-kv", "2026-09-15", 0); got != "2026-08-01" {
		t.Fatalf("post-restart KV pin = %q, want anchored 2026-08-01", got)
	}
	if fakeKV.setNXCalls != 1 || fakeKV.casCalls != 0 {
		t.Fatalf("subsequent request must perform zero KV writes: setNX=%d cas=%d, want 1/0", fakeKV.setNXCalls, fakeKV.casCalls)
	}

	// Invalid input date is never written to KV.
	keyInvalid, _, _ := BeginClaudeDiagnostics("credential-a", "session-invalid-date")
	if got := PinClaudeSessionDate(keyInvalid, "session-invalid-date", "not-a-valid-date", 0); got != "not-a-valid-date" {
		t.Fatalf("invalid date pin = %q, want unchanged input", got)
	}
	if fakeKV.setNXCalls != 1 || fakeKV.casCalls != 0 {
		t.Fatalf("invalid date must not write to KV: setNX=%d cas=%d, want 1/0", fakeKV.setNXCalls, fakeKV.casCalls)
	}
}

func TestPinClaudeSessionDateKVConcurrentCorruptedRepairUsesCAS(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	fakeKV := &fakeClaudeSessionDatePinKVClient{values: make(map[string][]byte)}
	prevClientFunc := currentClaudeSessionDatePinKVClient
	currentClaudeSessionDatePinKVClient = func() (claudeSessionDatePinKVClient, bool, error) {
		return fakeKV, true, nil
	}
	defer func() {
		currentClaudeSessionDatePinKVClient = prevClientFunc
	}()

	wantKVKey := "cpa:claude:session-date-pin:" + ClaudeSessionDatePinKey("session-cas")
	fakeKV.values[wantKVKey] = []byte("corrupted-value")

	key1, _, _ := BeginClaudeDiagnostics("cred-1", "session-cas")
	key2, _, _ := BeginClaudeDiagnostics("cred-2", "session-cas")

	// Synchronize the first two KVGet calls so both callers deterministically
	// observe the same corrupted bytes before either executes KVCompareAndSwap.
	var getBarrier sync.WaitGroup
	getBarrier.Add(2)
	var barrierOnce sync.Mutex
	barrierCount := 0
	fakeKV.onKVGet = func() {
		barrierOnce.Lock()
		barrierCount++
		waitForBoth := barrierCount <= 2
		barrierOnce.Unlock()
		if waitForBoth {
			getBarrier.Done()
			getBarrier.Wait()
		}
	}

	var (
		wg   sync.WaitGroup
		got1 string
		got2 string
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		got1 = PinClaudeSessionDate(key1, "session-cas", "2026-08-01", 0)
	}()
	go func() {
		defer wg.Done()
		got2 = PinClaudeSessionDate(key2, "session-cas", "2026-08-02", 0)
	}()
	wg.Wait()
	fakeKV.onKVGet = nil

	if got1 != got2 {
		t.Fatalf("concurrent CAS repair returned divergent dates: %q vs %q", got1, got2)
	}
	if got1 != "2026-08-01" && got1 != "2026-08-02" {
		t.Fatalf("concurrent CAS repair date = %q, want 2026-08-01 or 2026-08-02", got1)
	}
	if string(fakeKV.values[wantKVKey]) != got1 {
		t.Fatalf("KV value after concurrent repair = %q, want %q", string(fakeKV.values[wantKVKey]), got1)
	}
	if fakeKV.casCalls != 2 {
		t.Fatalf("CAS repair calls: cas=%d, want 2", fakeKV.casCalls)
	}
	if fakeKV.lastCASTTL != 0 {
		t.Fatalf("KVCompareAndSwap TTL = %v, want 0 (permanent)", fakeKV.lastCASTTL)
	}

	// When KVCompareAndSwap returns ErrCompareAndSwapUnsupported, concurrent callers
	// must still converge on a single deterministic date via the mutex-protected L1
	// fallback without performing an unconditional KV overwrite race.
	resetClaudeDiagnosticsForTest()
	fakeKV.values[wantKVKey] = []byte("corrupted-again")
	fakeKV.casErr = homekv.ErrCompareAndSwapUnsupported
	key3, _, _ := BeginClaudeDiagnostics("cred-3", "session-cas")
	key4, _, _ := BeginClaudeDiagnostics("cred-4", "session-cas")

	var unsupportedBarrier sync.WaitGroup
	unsupportedBarrier.Add(2)
	unsupportedCount := 0
	fakeKV.onKVGet = func() {
		barrierOnce.Lock()
		unsupportedCount++
		waitForBoth := unsupportedCount <= 2
		barrierOnce.Unlock()
		if waitForBoth {
			unsupportedBarrier.Done()
			unsupportedBarrier.Wait()
		}
	}

	var (
		wgUnsupported sync.WaitGroup
		got3          string
		got4          string
	)
	wgUnsupported.Add(2)
	go func() {
		defer wgUnsupported.Done()
		got3 = PinClaudeSessionDate(key3, "session-cas", "2026-08-05", 0)
	}()
	go func() {
		defer wgUnsupported.Done()
		got4 = PinClaudeSessionDate(key4, "session-cas", "2026-08-06", 0)
	}()
	wgUnsupported.Wait()
	fakeKV.onKVGet = nil

	if got3 != got4 {
		t.Fatalf("concurrent CAS-unsupported fallback returned divergent dates: %q vs %q", got3, got4)
	}
	if got3 != "2026-08-05" && got3 != "2026-08-06" {
		t.Fatalf("concurrent CAS-unsupported fallback date = %q, want 2026-08-05 or 2026-08-06", got3)
	}
	if got := PinClaudeSessionDate(key3, "session-cas", "2026-08-07", 0); got != got3 {
		t.Fatalf("subsequent call after CAS-unsupported fallback = %q, want %q", got, got3)
	}
}

func TestPinClaudeSessionDateKVTransientFailureAndRecovery(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	fakeKV := &fakeClaudeSessionDatePinKVClient{values: make(map[string][]byte)}
	var clientErr error
	prevClientFunc := currentClaudeSessionDatePinKVClient
	currentClaudeSessionDatePinKVClient = func() (claudeSessionDatePinKVClient, bool, error) {
		if clientErr != nil {
			return nil, true, clientErr
		}
		return fakeKV, true, nil
	}
	defer func() {
		currentClaudeSessionDatePinKVClient = prevClientFunc
	}()

	// Part 1: KV is unavailable on initial anchor and across midnight, then recovers.
	clientErr = errors.New("home kv transiently unavailable")
	if !IsClaudeSessionDatePinKVActive() {
		t.Fatal("IsClaudeSessionDatePinKVActive() during transient KV error = false, want true")
	}

	keyA, _, _ := BeginClaudeDiagnostics("cred-a", "session-transient-1")
	if got := PinClaudeSessionDate(keyA, "session-transient-1", "2026-08-01", 0); got != "2026-08-01" {
		t.Fatalf("initial pin during KV outage = %q, want 2026-08-01", got)
	}
	if got := LookupClaudeSessionDatePin("session-transient-1", 0); got != "2026-08-01" {
		t.Fatalf("LookupClaudeSessionDatePin during KV outage (retention=0) = %q, want 2026-08-01", got)
	}

	// Across midnight with a credential switch while KV is still down (with operation-level error).
	clientErr = nil
	fakeKV.err = errors.New("kv network timeout")
	keyB, _, _ := BeginClaudeDiagnostics("cred-b", "session-transient-1")
	if got := LookupClaudeSessionDatePin("session-transient-1", 0); got != "2026-08-01" {
		t.Fatalf("LookupClaudeSessionDatePin across midnight during KV timeout = %q, want 2026-08-01", got)
	}
	if got := PinClaudeSessionDate(keyB, "session-transient-1", "2026-08-02", 0); got != "2026-08-01" {
		t.Fatalf("PinClaudeSessionDate across midnight during KV timeout = %q, want 2026-08-01", got)
	}

	// KV recovers on day 3: PinClaudeSessionDate backfills the original 2026-08-01 anchor into KV.
	fakeKV.err = nil
	if got := PinClaudeSessionDate(keyB, "session-transient-1", "2026-08-03", 0); got != "2026-08-01" {
		t.Fatalf("PinClaudeSessionDate after KV recovery = %q, want original anchor 2026-08-01", got)
	}
	wantKVKey1 := "cpa:claude:session-date-pin:" + ClaudeSessionDatePinKey("session-transient-1")
	if string(fakeKV.values[wantKVKey1]) != "2026-08-01" {
		t.Fatalf("KV backfilled date = %q, want 2026-08-01", string(fakeKV.values[wantKVKey1]))
	}

	// Part 2: Mid-session transient KV outage after L1 mirror is populated from KV.
	keyC, _, _ := BeginClaudeDiagnostics("cred-c", "session-transient-2")
	if got := PinClaudeSessionDate(keyC, "session-transient-2", "2026-08-10", 0); got != "2026-08-10" {
		t.Fatalf("initial healthy KV pin = %q, want 2026-08-10", got)
	}
	// Simulate restart, then populate L1 via Lookup while KV is healthy.
	resetClaudeDiagnosticsForTest()
	if got := LookupClaudeSessionDatePin("session-transient-2", 0); got != "2026-08-10" {
		t.Fatalf("LookupClaudeSessionDatePin after restart = %q, want 2026-08-10", got)
	}
	// KV goes down mid-session across midnight with retention = 0.
	fakeKV.err = errors.New("mid-session kv error")
	keyD, _, _ := BeginClaudeDiagnostics("cred-d", "session-transient-2")
	if got := LookupClaudeSessionDatePin("session-transient-2", 0); got != "2026-08-10" {
		t.Fatalf("LookupClaudeSessionDatePin during mid-session outage = %q, want 2026-08-10", got)
	}
	if got := PinClaudeSessionDate(keyD, "session-transient-2", "2026-08-11", 0); got != "2026-08-10" {
		t.Fatalf("PinClaudeSessionDate during mid-session outage = %q, want 2026-08-10", got)
	}
}

func TestBeginClaudeContinuityWithCounters_21354Semantics(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Empty identity/session defaults to 1/1.
	_, _, _, _, _, defPrompt, defTurn, defHasPrior := BeginClaudeContinuityWithCounters("", "", true, "")
	if defPrompt != 1 || defTurn != 1 || defHasPrior {
		t.Fatalf("empty begin = (%d/%d, hasPrior=%v), want (1/1, false)", defPrompt, defTurn, defHasPrior)
	}

	// Step 1: Turn 1 human prompt -> 1/1
	key, seq1, prevMsg1, prevReq1, pid1, p1, t1, hasPrior1 := BeginClaudeContinuityWithCounters("cred-9386", "sess-9386", true, "")
	if p1 != 1 || t1 != 1 || hasPrior1 || prevMsg1 != "" || prevReq1 != "" || !IsValidClaudePromptID(pid1) {
		t.Fatalf("step 1 = (%d/%d, hasPrior=%v, prev=%q/%q, pid=%q), want (1/1, false, empty, valid uuid)", p1, t1, hasPrior1, prevMsg1, prevReq1, pid1)
	}
	CommitClaudeContinuityWithCounters(key, seq1, "msg_1", "req_1", pid1, p1, t1)

	// Step 2: Turn 1 tool_result -> 1/1, same pid
	_, seq2, prevMsg2, prevReq2, pid2, p2, t2, hasPrior2 := BeginClaudeContinuityWithCounters("cred-9386", "sess-9386", false, "")
	if p2 != 1 || t2 != 1 || !hasPrior2 || prevMsg2 != "msg_1" || prevReq2 != "req_1" || pid2 != pid1 {
		t.Fatalf("step 2 = (%d/%d, hasPrior=%v, prev=%q/%q, pid=%q), want (1/1, true, msg_1/req_1, %q)", p2, t2, hasPrior2, prevMsg2, prevReq2, pid2, pid1)
	}
	CommitClaudeContinuityWithCounters(key, seq2, "msg_2", "req_2", pid2, p2, t2)

	// Step 3: Turn 2 human prompt -> 2/2, fresh pid
	_, seq3, prevMsg3, prevReq3, pid3, p3, t3, hasPrior3 := BeginClaudeContinuityWithCounters("cred-9386", "sess-9386", true, "")
	if p3 != 2 || t3 != 2 || !hasPrior3 || prevMsg3 != "msg_2" || prevReq3 != "req_2" || !IsValidClaudePromptID(pid3) || pid3 == pid1 {
		t.Fatalf("step 3 = (%d/%d, hasPrior=%v, prev=%q/%q, pid=%q), want (2/2, true, msg_2/req_2, fresh uuid != %q)", p3, t3, hasPrior3, prevMsg3, prevReq3, pid3, pid1)
	}
	CommitClaudeContinuityWithCounters(key, seq3, "msg_3", "req_3", pid3, p3, t3)

	// Step 4: Turn 2 tool_result -> 2/2, same pid3
	_, _, prevMsg4, prevReq4, pid4, p4, t4, hasPrior4 := BeginClaudeContinuityWithCounters("cred-9386", "sess-9386", false, "")
	if p4 != 2 || t4 != 2 || !hasPrior4 || prevMsg4 != "msg_3" || prevReq4 != "req_3" || pid4 != pid3 {
		t.Fatalf("step 4 = (%d/%d, hasPrior=%v, prev=%q/%q, pid=%q), want (2/2, true, msg_3/req_3, %q)", p4, t4, hasPrior4, prevMsg4, prevReq4, pid4, pid3)
	}
}

func TestBeginClaudeContinuityForRequest_ReplayAndThreadLinking(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Turn 1: initial turn commits msg_1 / req_1 with hash h1.
	r1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-replay",
		SessionID:          "sess-1",
		IsNewPromptTurn:    true,
		RequestHash:        "h1",
	})
	if r1.IsReplay || r1.PromptIndex != 1 || r1.TurnIndex != 1 {
		t.Fatalf("turn 1 = %+v, want 1/1 non-replay", r1)
	}
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   r1.Key,
		Sequence:              r1.Sequence,
		MessageID:             "msg_1",
		RequestID:             "req_1",
		PromptID:              r1.PromptID,
		PromptIndex:           r1.PromptIndex,
		TurnIndex:             r1.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h1",
		SentPreviousMessageID: "",
		SentPreviousRequestID: "",
	})

	// Turn 2 linked via ThreadPrevMessageID under a different derived session ID.
	r2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-replay",
		SessionID:           "sess-different-turn2",
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ThreadPrevMessageID: "msg_1",
	})
	if r2.IsReplay || r2.Key != r1.Key || r2.PreviousMessageID != "msg_1" || r2.PreviousRequestID != "req_1" || r2.PromptID == r1.PromptID || r2.PromptIndex != 2 || r2.TurnIndex != 2 {
		t.Fatalf("turn 2 thread-linked = %+v, want key=%q msg_1/req_1 2/2 fresh prompt", r2, r1.Key)
	}
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   r2.Key,
		Sequence:              r2.Sequence,
		MessageID:             "msg_2",
		RequestID:             "req_2",
		PromptID:              r2.PromptID,
		PromptIndex:           r2.PromptIndex,
		TurnIndex:             r2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		SentPreviousMessageID: "msg_1",
		SentPreviousRequestID: "req_1",
	})

	// Exact replay of Turn 2 must preserve 2/2, promptID, and prior sent tags (msg_1/req_1).
	r2Replay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-replay",
		SessionID:           "sess-different-turn2",
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ThreadPrevMessageID: "msg_1",
	})
	if !r2Replay.IsReplay || r2Replay.Key != r1.Key || r2Replay.PreviousMessageID != "msg_1" || r2Replay.PreviousRequestID != "req_1" || r2Replay.PromptID != r2.PromptID || r2Replay.PromptIndex != 2 || r2Replay.TurnIndex != 2 {
		t.Fatalf("turn 2 replay = %+v, want replay of msg_1/req_1 %q 2/2", r2Replay, r2.PromptID)
	}
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   r2Replay.Key,
		Sequence:              r2Replay.Sequence,
		MessageID:             "msg_2_retry",
		RequestID:             "req_2_retry",
		PromptID:              r2Replay.PromptID,
		PromptIndex:           r2Replay.PromptIndex,
		TurnIndex:             r2Replay.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		SentPreviousMessageID: "msg_1",
		SentPreviousRequestID: "req_1",
		IsReplay:              true,
		ReplayBaseSequence:    r2Replay.ReplayBaseSequence,
	})

	// Turn 3 after replay chains to msg_2_retry / req_2_retry and advances to 3/3.
	r3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-replay",
		SessionID:           "sess-different-turn3",
		IsNewPromptTurn:     true,
		RequestHash:         "h3",
		ThreadPrevMessageID: "msg_2_retry",
	})
	if r3.IsReplay || r3.Key != r1.Key || r3.PreviousMessageID != "msg_2_retry" || r3.PreviousRequestID != "req_2_retry" || r3.PromptID == r2.PromptID || r3.PromptIndex != 3 || r3.TurnIndex != 3 {
		t.Fatalf("turn 3 = %+v, want msg_2_retry/req_2_retry fresh prompt 3/3", r3)
	}

	// Another credential must NOT link via msg_2_retry.
	rOtherCred := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-other",
		SessionID:           "sess-other",
		IsNewPromptTurn:     true,
		RequestHash:         "h3",
		ThreadPrevMessageID: "msg_2_retry",
	})
	if rOtherCred.HasPriorCommitted || rOtherCred.PreviousMessageID != "" || rOtherCred.PromptIndex != 1 || rOtherCred.TurnIndex != 1 {
		t.Fatalf("other credential unexpectedly linked thread state: %+v", rOtherCred)
	}
}

func TestBeginClaudeContinuityForRequest_ConcurrentReplayDoesNotCorruptNewerTurn(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// A commits at seq 1 (hA, pA, 1/1).
	rA := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-race",
		SessionID:          "sess-race",
		IsNewPromptTurn:    true,
		RequestHash:        "hA",
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:             rA.Key,
		Sequence:        rA.Sequence,
		MessageID:       "msg_A",
		RequestID:       "req_A",
		PromptID:        rA.PromptID,
		PromptIndex:     rA.PromptIndex,
		TurnIndex:       rA.TurnIndex,
		CommitCounters:  true,
		CommitMessageID: true,
		RequestHash:     "hA",
	})

	// B starts (seq 2, hB, pB, 2/2) while A is the latest committed turn.
	rB := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-race",
		SessionID:          "sess-race",
		IsNewPromptTurn:    true,
		RequestHash:        "hB",
	})
	if rB.IsReplay || rB.PromptIndex != 2 || rB.TurnIndex != 2 {
		t.Fatalf("B begin = %+v, want 2/2 non-replay", rB)
	}

	// Replay of A starts (seq 3 > B's seq 2) before B commits.
	rAReplay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-race",
		SessionID:          "sess-race",
		IsNewPromptTurn:    true,
		RequestHash:        "hA",
	})
	if !rAReplay.IsReplay || rAReplay.ReplayBaseSequence != rA.Sequence {
		t.Fatalf("A replay begin = %+v, want IsReplay=true baseSeq=%d", rAReplay, rA.Sequence)
	}

	// B commits first, advancing state to hB / pB / 2/2.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rB.Key,
		Sequence:              rB.Sequence,
		MessageID:             "msg_B",
		RequestID:             "req_B",
		PromptID:              rB.PromptID,
		PromptIndex:           rB.PromptIndex,
		TurnIndex:             rB.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "hB",
		SentPreviousMessageID: "msg_A",
		SentPreviousRequestID: "req_A",
	})

	// Late commit from Replay A (higher sequence, stale base) must NOT overwrite B's snapshot.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rAReplay.Key,
		Sequence:              rAReplay.Sequence,
		MessageID:             "msg_A_retry",
		RequestID:             "req_A_retry",
		PromptID:              rAReplay.PromptID,
		PromptIndex:           rAReplay.PromptIndex,
		TurnIndex:             rAReplay.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "hA",
		SentPreviousMessageID: "",
		SentPreviousRequestID: "",
		IsReplay:              true,
		ReplayBaseSequence:    rAReplay.ReplayBaseSequence,
	})

	// Replaying B now must still return B's promptID, 2/2, and msg_A/req_A.
	rBReplay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-race",
		SessionID:          "sess-race",
		IsNewPromptTurn:    true,
		RequestHash:        "hB",
	})
	if !rBReplay.IsReplay || rBReplay.PromptID != rB.PromptID || rBReplay.PromptIndex != 2 || rBReplay.TurnIndex != 2 ||
		rBReplay.PreviousMessageID != "msg_A" || rBReplay.PreviousRequestID != "req_A" {
		t.Fatalf("B replay after stale A replay commit = %+v, want B snapshot (pid=%q 2/2 msg_A/req_A)", rBReplay, rB.PromptID)
	}
}

func TestBeginClaudeContinuityForRequest_ThreadContinueAfterCreateReplayPreservesOriginalMsg(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Turn 1 create commits msg_1 / req_1.
	r1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-thr-replay",
		SessionID:          "sess-create",
		IsNewPromptTurn:    true,
		RequestHash:        "hCreate",
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:             r1.Key,
		Sequence:        r1.Sequence,
		MessageID:       "msg_1",
		RequestID:       "req_1",
		PromptID:        r1.PromptID,
		PromptIndex:     r1.PromptIndex,
		TurnIndex:       r1.TurnIndex,
		CommitCounters:  true,
		CommitMessageID: true,
		RequestHash:     "hCreate",
	})

	// Repeated create replays and commits msg_2 / req_2.
	r1Replay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity: "cred-thr-replay",
		SessionID:          "sess-create",
		IsNewPromptTurn:    true,
		RequestHash:        "hCreate",
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                r1Replay.Key,
		Sequence:           r1Replay.Sequence,
		MessageID:          "msg_2",
		RequestID:          "req_2",
		PromptID:           r1Replay.PromptID,
		PromptIndex:        r1Replay.PromptIndex,
		TurnIndex:          r1Replay.TurnIndex,
		CommitCounters:     true,
		CommitMessageID:    true,
		RequestHash:        "hCreate",
		IsReplay:           true,
		ReplayBaseSequence: r1Replay.ReplayBaseSequence,
	})

	// Continuing from the ORIGINAL msg_1 must still link to r1.Key and restore msg_1 / req_1.
	r2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-thr-replay",
		SessionID:           "sess-continue",
		IsNewPromptTurn:     true,
		RequestHash:         "hContinueFromMsg1",
		ThreadPrevMessageID: "msg_1",
	})
	if r2.IsReplay || r2.Key != r1.Key || r2.PreviousMessageID != "msg_1" || r2.PreviousRequestID != "req_1" || r2.PromptID == r1.PromptID || r2.PromptIndex != 2 || r2.TurnIndex != 2 {
		t.Fatalf("continue from original msg_1 after create replay = %+v, want key=%q msg_1/req_1 2/2 fresh prompt", r2, r1.Key)
	}
}
func TestBeginClaudeContinuityForRequest_HistoryLineageDisambiguationAndAmbiguity(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// 1. A1 and B1 share opening h1, finish out of order (B1 seq=2 before A1 seq=1),
	//    and return distinct assistant responses.
	rA1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	rB1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	if rA1.HasPriorCommitted || rB1.HasPriorCommitted || rA1.PromptIndex != 1 || rB1.PromptIndex != 1 {
		t.Fatalf("concurrent turn 1 unexpected: A1=%+v B1=%+v", rA1, rB1)
	}
	// B1 commits first (higher sequence), then A1 commits second (lower sequence).
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rB1.Key,
		Sequence:            rB1.Sequence,
		MessageID:           "msg_B1",
		RequestID:           "req_B1",
		PromptID:            rB1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_beta",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})

	// Duplicate commit for the same sequence (e.g. stream reader + stream end) must update in place.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})

	// A2 and B2 start concurrently, disambiguated by ParentAssistantHash.
	rA2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hA2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rA2.HasPriorCommitted || rA2.AmbiguousParent || rA2.PreviousMessageID != "msg_A1" || rA2.PreviousRequestID != "req_A1" || rA2.PromptIndex != 2 || rA2.TurnIndex != 2 {
		t.Fatalf("A2 begin = %+v, want msg_A1/req_A1 2/2", rA2)
	}
	rB2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hB2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_beta",
		MatchHistoryLineage: true,
	})
	if !rB2.HasPriorCommitted || rB2.AmbiguousParent || rB2.PreviousMessageID != "msg_B1" || rB2.PreviousRequestID != "req_B1" || rB2.PromptIndex != 2 || rB2.TurnIndex != 2 {
		t.Fatalf("B2 begin = %+v, want msg_B1/req_B1 2/2", rB2)
	}

	// B2 commits before A2; A2 commit must NOT be dropped by higher B2 sequence.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rB2.Key,
		Sequence:              rB2.Sequence,
		MessageID:             "msg_B2",
		RequestID:             "req_B2",
		PromptID:              rB2.PromptID,
		PromptIndex:           rB2.PromptIndex,
		TurnIndex:             rB2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       false, // verify diagnostics-filtered branch keeps reqID but omits msgID
		RequestHash:           "hB2",
		ResponseContentHash:   "resp_beta_2",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rB2.PreviousMessageID,
		SentPreviousRequestID: rB2.PreviousRequestID,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence,
		MessageID:             "msg_A2",
		RequestID:             "req_A2",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "hA2",
		ResponseContentHash:   "resp_alpha_2",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
	})

	// A3 chains uniquely to A2 when ParentAssistantHash matches A2's committed response hash.
	rA3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hA3",
		ParentRequestHash:   "hA2",
		ParentAssistantHash: "resp_alpha_2",
		MatchHistoryLineage: true,
	})
	if !rA3.HasPriorCommitted || rA3.PreviousMessageID != "msg_A2" || rA3.PreviousRequestID != "req_A2" || rA3.PromptIndex != 3 || rA3.TurnIndex != 3 {
		t.Fatalf("A3 begin = %+v, want msg_A2/req_A2 3/3", rA3)
	}

	// Single cached response on hA2 with an explicitly mismatched assistant hash
	// (for example, a sibling branch expired) must NOT inherit msg_A2/req_A2.
	rA3Mismatch := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hA3_mismatch",
		ParentRequestHash:   "hA2",
		ParentAssistantHash: "resp_from_other_expired_branch",
		MatchHistoryLineage: true,
	})
	if rA3Mismatch.HasPriorCommitted || !rA3Mismatch.AmbiguousParent {
		t.Fatalf("single-candidate mismatched parent = %+v, want AmbiguousParent=true and HasPriorCommitted=false", rA3Mismatch)
	}
	if rA3Mismatch.PreviousMessageID != "" || rA3Mismatch.PreviousRequestID != "" || rA3Mismatch.PromptIndex != 1 || rA3Mismatch.TurnIndex != 1 {
		t.Fatalf("single-candidate mismatched parent must omit prev IDs and reset to 1/1, got %+v", rA3Mismatch)
	}

	// Single unobserved response (empty ResponseContentHash, e.g. abandoned stream observer)
	// must also refuse to link.
	rUnobs1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage-unobs",
		SessionID:           "sess-root-unobs",
		IsNewPromptTurn:     true,
		RequestHash:         "hU1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rUnobs1.Key,
		Sequence:            rUnobs1.Sequence,
		MessageID:           "msg_U1",
		RequestID:           "req_U1",
		PromptID:            uuid.NewString(),
		PromptIndex:         rUnobs1.PromptIndex,
		TurnIndex:           rUnobs1.TurnIndex,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "hU1",
		ResponseContentHash: "",
		MatchHistoryLineage: true,
	})
	rUnobs2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage-unobs",
		SessionID:           "sess-root-unobs",
		IsNewPromptTurn:     true,
		RequestHash:         "hU2",
		ParentRequestHash:   "hU1",
		ParentAssistantHash: "resp_any",
		MatchHistoryLineage: true,
	})
	if rUnobs2.HasPriorCommitted || !rUnobs2.AmbiguousParent || rUnobs2.PreviousMessageID != "" || rUnobs2.PreviousRequestID != "" {
		t.Fatalf("unobserved parent response must not link, got %+v", rUnobs2)
	}

	// B3 chains to B2 (CommitMessageID=false -> PreviousMessageID="", PreviousRequestID="req_B2", 3/3).
	rB3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hB3",
		ParentRequestHash:   "hB2",
		ParentAssistantHash: "resp_beta_2",
		MatchHistoryLineage: true,
	})
	if !rB3.HasPriorCommitted || rB3.PreviousMessageID != "" || rB3.PreviousRequestID != "req_B2" || rB3.PromptIndex != 3 || rB3.TurnIndex != 3 {
		t.Fatalf("B3 begin = %+v, want empty msgID + req_B2 3/3", rB3)
	}

	// Replay of A2 after B2 committed must restore A2 snapshot (msg_A1/req_A1, 2/2, rA2.PromptID).
	rA2Replay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hA2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rA2Replay.IsReplay || rA2Replay.PreviousMessageID != "msg_A1" || rA2Replay.PreviousRequestID != "req_A1" ||
		rA2Replay.PromptID != rA2.PromptID || rA2Replay.PromptIndex != 2 || rA2Replay.TurnIndex != 2 {
		t.Fatalf("A2 replay = %+v, want replay of A2 snapshot (pid=%q msg_A1/req_A1 2/2)", rA2Replay, rA2.PromptID)
	}

	// Ambiguous parent: non-matching assistant hash against multi-response h1.
	rUnknown := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hC2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_unmatched",
		MatchHistoryLineage: true,
	})
	if rUnknown.HasPriorCommitted || !rUnknown.AmbiguousParent || rUnknown.PreviousMessageID != "" || rUnknown.PreviousRequestID != "" || rUnknown.PromptIndex != 1 || rUnknown.TurnIndex != 1 {
		t.Fatalf("unmatched multi-response begin = %+v, want AmbiguousParent=true empty prev 1/1", rUnknown)
	}

	// Ambiguous parent: duplicate identical response hash on h1.
	rC1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rC1.Key,
		Sequence:            rC1.Sequence,
		MessageID:           "msg_C1",
		RequestID:           "req_C1",
		PromptID:            rC1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
		IsReplay:            rC1.IsReplay,
		ReplayBaseSequence:  rC1.ReplayBaseSequence,
	})
	rDupMatch := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-lineage",
		SessionID:           "sess-root",
		IsNewPromptTurn:     true,
		RequestHash:         "hD2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if rDupMatch.HasPriorCommitted || !rDupMatch.AmbiguousParent || rDupMatch.PreviousMessageID != "" || rDupMatch.PreviousRequestID != "" {
		t.Fatalf("duplicate response hash match = %+v, want AmbiguousParent=true empty prev", rDupMatch)
	}

	// Verify history node capacity remains bounded under LRU eviction.
	for i := 0; i < claudeDiagnosticsMaxHistoryNodes+10; i++ {
		h := fmt.Sprintf("h_evict_%d", i)
		r := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  "cred-evict",
			SessionID:           "sess-evict",
			IsNewPromptTurn:     true,
			RequestHash:         h,
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                 r.Key,
			Sequence:            r.Sequence,
			MessageID:           fmt.Sprintf("msg_ev_%d", i),
			RequestID:           fmt.Sprintf("req_ev_%d", i),
			PromptID:            r.PromptID,
			PromptIndex:         1,
			TurnIndex:           1,
			CommitCounters:      true,
			CommitMessageID:     true,
			RequestHash:         h,
			ResponseContentHash: "r",
			MatchHistoryLineage: true,
		})
	}
	claudeDiagnosticsState.Lock()
	for _, entry := range claudeDiagnosticsState.entries {
		if len(entry.historyNodes) > claudeDiagnosticsMaxHistoryNodes {
			claudeDiagnosticsState.Unlock()
			t.Fatalf("historyNodes len = %d, exceeds max %d", len(entry.historyNodes), claudeDiagnosticsMaxHistoryNodes)
		}
	}
	claudeDiagnosticsState.Unlock()
}

func TestClaudeContinuityAssistantContentHash_Parity(t *testing.T) {
	hashStr := ClaudeContinuityAssistantContentHash(ojson.Parse(`"Alpha"`), nil)
	hashArr := ClaudeContinuityAssistantContentHash(ojson.Parse(`[{"type":"text","text":"Alpha","cache_control":{"type":"ephemeral"}}]`), nil)
	hashSplit := ClaudeContinuityAssistantContentHash(ojson.Parse(`[{"type":"thinking","thinking":"secret","signature":"sig"},{"type":"text","text":"Al"},{"type":"text","text":"pha"}]`), nil)
	hashJSON := ClaudeContinuityResponseContentHashFromJSON([]byte(`{"id":"msg_1","role":"assistant","content":[{"type":"thinking","thinking":"secret"},{"type":"text","text":"Alpha"}]}`), nil)
	sseText := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"content\":[]}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"secret\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"Al\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"pha\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	hashSSE := ClaudeContinuityResponseContentHashFromSSE([]byte(sseText), nil)
	if hashStr == "" || hashStr != hashArr || hashStr != hashSplit || hashStr != hashJSON || hashStr != hashSSE {
		t.Fatalf("text parity mismatch: str=%q arr=%q split=%q json=%q sse=%q", hashStr, hashArr, hashSplit, hashJSON, hashSSE)
	}

	// Tool use parity across JSON, SSE (with chunked input_json_delta + OAuth reverse map), and request.
	reverseMap := map[string]string{"mcp_cpa_bash": "bash"}
	toolReq := ClaudeContinuityAssistantContentHash(ojson.Parse(`[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"a":1,"b":"x"},"cache_control":{"type":"ephemeral"}}]`), nil)
	toolJSON := ClaudeContinuityResponseContentHashFromJSON([]byte(`{"content":[{"type":"tool_use","id":"toolu_1","name":"mcp_cpa_bash","input":{"b":"x","a":1}}]}`), reverseMap)
	sseTool := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"mcp_cpa_bash\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"b\\\":\\\"x\\\",\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"a\\\":1}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	toolSSE := ClaudeContinuityResponseContentHashFromSSE([]byte(sseTool), reverseMap)
	if toolReq == "" || toolReq != toolJSON || toolReq != toolSSE {
		t.Fatalf("tool_use parity mismatch: req=%q json=%q sse=%q", toolReq, toolJSON, toolSSE)
	}

	// Empty input_json_delta falls back to empty object {}.
	emptyToolReq := ClaudeContinuityAssistantContentHash(ojson.Parse(`[{"type":"tool_use","id":"toolu_2","name":"ping","input":{}}]`), nil)
	sseEmptyTool := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"ping\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	emptyToolSSE := ClaudeContinuityResponseContentHashFromSSE([]byte(sseEmptyTool), nil)
	if emptyToolReq == "" || emptyToolReq != emptyToolSSE {
		t.Fatalf("empty tool input parity mismatch: req=%q sse=%q", emptyToolReq, emptyToolSSE)
	}

	// Thinking-only response falls back cleanly.
	thinkReq := ClaudeContinuityAssistantContentHash(ojson.Parse(`[{"type":"thinking","thinking":"only thought"}]`), nil)
	thinkJSON := ClaudeContinuityResponseContentHashFromJSON([]byte(`{"content":[{"type":"thinking","thinking":"only thought"}]}`), nil)
	if thinkReq == "" || thinkReq != thinkJSON {
		t.Fatalf("thinking-only parity mismatch: req=%q json=%q", thinkReq, thinkJSON)
	}

	// HashClaudeMessageContentSemantic unifies string and pure single text block (with cache_control),
	// while distinguishing blocks with extra semantic fields.
	hashMsg := func(raw string) string {
		h := sha256.New()
		HashClaudeMessageContentSemantic(h, ojson.Parse(raw))
		return hex.EncodeToString(h.Sum(nil))
	}
	mStr := hashMsg(`"Suggest a name."`)
	mBlk := hashMsg(`[{"type":"text","text":"Suggest a name.","cache_control":{"type":"ephemeral"}}]`)
	mCit := hashMsg(`[{"type":"text","text":"Suggest a name.","citations":[{"type":"char_location"}]}]`)
	if mStr != mBlk {
		t.Fatalf("single pure text block should match string content: str=%q blk=%q", mStr, mBlk)
	}
	if mStr == mCit {
		t.Fatalf("text block with citations must not collide with plain string: %q", mCit)
	}
}

func TestBeginClaudeContinuityForRequest_HistoryLineageResponseEvictionRemainsAmbiguous(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	// Commit 9 responses on the same opening node h1: responses #1 and #2 both
	// return "resp_alpha", and #3..#9 return distinct replies so #1 is evicted
	// past claudeDiagnosticsMaxNodeResponses (8), leaving only #2 with "resp_alpha".
	replies := []string{
		"resp_alpha", "resp_alpha",
		"resp_3", "resp_4", "resp_5", "resp_6", "resp_7", "resp_8", "resp_9",
	}
	pidRoot := uuid.NewString()
	for i, respHash := range replies {
		turn := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  "cred-evict",
			SessionID:           "sess-evict",
			IsNewPromptTurn:     true,
			RequestHash:         "h1",
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                 turn.Key,
			Sequence:            turn.Sequence,
			MessageID:           fmt.Sprintf("msg_%d", i+1),
			RequestID:           fmt.Sprintf("req_%d", i+1),
			PromptID:            pidRoot,
			PromptIndex:         turn.PromptIndex,
			TurnIndex:           turn.TurnIndex,
			CommitCounters:      true,
			CommitMessageID:     true,
			RequestHash:         "h1",
			IsReplay:            turn.IsReplay,
			ReplayBaseSequence:  turn.ReplayBaseSequence,
			ResponseContentHash: respHash,
			MatchHistoryLineage: true,
		})
	}

	// Even though only msg_2 remains in the 8-slot window with "resp_alpha",
	// eviction truncated the bucket so uniqueness can no longer be guaranteed.
	child := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  "cred-evict",
		SessionID:           "sess-evict",
		IsNewPromptTurn:     true,
		RequestHash:         "h2_alpha",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if child.HasPriorCommitted || !child.AmbiguousParent {
		t.Fatalf("truncated parent response bucket must be treated as ambiguous, got %+v", child)
	}
	if child.PreviousMessageID != "" || child.PreviousRequestID != "" || child.PromptIndex != 1 || child.TurnIndex != 1 {
		t.Fatalf("truncated parent continuation must omit prev IDs and reset to 1/1, got %+v", child)
	}
}

func TestCommitClaudeContinuity_HistoryReplayDoesNotClobberAdvancedThreadState(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	const (
		credID = "cred-thread-race"
		sessID = "sess-thread-race"
	)

	pidCreate := uuid.NewString()
	pidContinue := uuid.NewString()

	// 1. Thread create commits 1/1 on the shared entry.
	create := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "hCreate",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 create.Key,
		Sequence:            create.Sequence,
		MessageID:           "msg_create_1",
		RequestID:           "req_create_1",
		PromptID:            pidCreate,
		PromptIndex:         create.PromptIndex,
		TurnIndex:           create.TurnIndex,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "hCreate",
		ResponseContentHash: "resp_create_1",
		MatchHistoryLineage: true,
	})

	// 2. Thread continue (MatchHistoryLineage=false) begins anchored on msg_create_1.
	cont := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "hContinue",
		ThreadPrevMessageID: "msg_create_1",
	})
	if cont.PromptIndex != 2 || cont.TurnIndex != 2 || cont.PreviousMessageID != "msg_create_1" {
		t.Fatalf("continue expected 2/2 anchored on msg_create_1, got %+v", cont)
	}

	// 3. Replay of original Thread create begins BEFORE continue commits.
	createReplay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "hCreate",
		MatchHistoryLineage: true,
	})
	if !createReplay.IsReplay || createReplay.ReplayBaseSequence != create.Sequence {
		t.Fatalf("expected create replay against sequence %d, got %+v", create.Sequence, createReplay)
	}

	// 4. Thread continue commits 2/2 FIRST.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   cont.Key,
		Sequence:              cont.Sequence,
		MessageID:             "msg_cont_2",
		RequestID:             "req_cont_2",
		PromptID:              pidContinue,
		PromptIndex:           cont.PromptIndex,
		TurnIndex:             cont.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "hContinue",
		SentPreviousMessageID: cont.PreviousMessageID,
		SentPreviousRequestID: cont.PreviousRequestID,
	})

	// 5. Stale create replay commits AFTER continue.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 createReplay.Key,
		Sequence:            createReplay.Sequence,
		MessageID:           "msg_create_retry",
		RequestID:           "req_create_retry",
		PromptID:            pidCreate,
		PromptIndex:         createReplay.PromptIndex,
		TurnIndex:           createReplay.TurnIndex,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "hCreate",
		IsReplay:            createReplay.IsReplay,
		ReplayBaseSequence:  createReplay.ReplayBaseSequence,
		ResponseContentHash: "resp_create_retry",
		MatchHistoryLineage: true,
	})

	// Replaying continue must still observe continue's pidContinue and 2/2, NOT pidCreate and 1/1.
	contReplay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "hContinue",
		ThreadPrevMessageID: "msg_create_1",
	})
	if !contReplay.IsReplay {
		t.Fatalf("expected continue replay to remain detected as replay, got %+v", contReplay)
	}
	if contReplay.PromptID != pidContinue || contReplay.PromptIndex != 2 || contReplay.TurnIndex != 2 {
		t.Fatalf("create replay clobbered shared Thread state: got PromptID=%q %d/%d, want %q 2/2", contReplay.PromptID, contReplay.PromptIndex, contReplay.TurnIndex, pidContinue)
	}
	if contReplay.PreviousMessageID != "msg_create_1" || contReplay.PreviousRequestID != "req_create_1" {
		t.Fatalf("continue replay lost prior turn IDs: %+v", contReplay)
	}
}

func TestClaudeAssistantStreamObserver_InterleavedIndexedBlocksAndMemoryBudget(t *testing.T) {
	// Interleaved SSE blocks: index 1 (tool_use) starts before index 0 (thinking),
	// followed by index 2 (redacted_thinking), matching claude_content_stream_test.go.
	interleavedSSE := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_interleaved\",\"content\":[]}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_1\",\"name\":\"mcp_lookup\",\"input\":{}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"part \"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"b\\\":2,\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"two\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig_end\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"a\\\":1}\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"opaque\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}, "")
	reverseMap := map[string]string{"mcp_lookup": "lookup"}
	sseHash := ClaudeContinuityResponseContentHashFromSSE([]byte(interleavedSSE), reverseMap)
	if sseHash == "" {
		t.Fatal("expected non-empty hash for interleaved SSE stream")
	}
	clientEcho := ojson.Parse(`[{"type":"tool_use","id":"call_1","name":"lookup","input":{"a":1,"b":2}}]`)
	clientHash := ClaudeContinuityAssistantContentHash(clientEcho, nil)
	if sseHash != clientHash {
		t.Fatalf("interleaved SSE hash %q != canonical client hash %q", sseHash, clientHash)
	}

	// Out-of-order text + tool_use indices must hash in logical index order (0 before 1).
	outOfOrderSSE := strings.Join([]string{
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_2\",\"name\":\"Bash\",\"input\":{}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Running \"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"now.\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
	}, "")
	orderedClient := ojson.Parse(`[{"type":"text","text":"Running now."},{"type":"tool_use","id":"call_2","name":"Bash","input":{"cmd":"ls"}}]`)
	if got, want := ClaudeContinuityResponseContentHashFromSSE([]byte(outOfOrderSSE), nil), ClaudeContinuityAssistantContentHash(orderedClient, nil); got != want {
		t.Fatalf("out-of-order indexed blocks hash %q != logical order hash %q", got, want)
	}

	// Unsupported delta type must conservatively abandon matching.
	unsupportedObs := NewClaudeAssistantStreamObserver(nil)
	unsupportedObs.ObserveSSEEvent([]byte("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"hi\"}}\n\n"))
	unsupportedObs.ObserveSSEEvent([]byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"future_delta\",\"value\":\"x\"}}\n\n"))
	unsupportedObs.ObserveSSEEvent([]byte("data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))
	if !unsupportedObs.Abandoned() || unsupportedObs.Sum() != "" {
		t.Fatalf("expected unsupported delta to abandon observer, abandoned=%v sum=%q", unsupportedObs.Abandoned(), unsupportedObs.Sum())
	}

	// Cumulative memory budget (> maxClaudeStreamBytes = 8 MiB) must abandon and free buffers,
	// while WrapClaudeContinuityStream still forwards the complete stream downstream.
	chunk := strings.Repeat("a", 256*1024) // 256 KiB
	var overBudgetStream strings.Builder
	overBudgetStream.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_big\",\"content\":[]}}\n\n")
	overBudgetStream.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_big\",\"name\":\"Write\",\"input\":{}}}\n\n")
	overBudgetStream.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"data\\\":\\\"\"}}\n\n")
	for i := 0; i < 34; i++ { // 34 * 256 KiB = 8.5 MiB > 8 MiB
		overBudgetStream.WriteString(fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%q}}\n\n", chunk))
	}
	overBudgetStream.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"}\"}}\n\n")
	overBudgetStream.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	overBudgetStream.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
	overBudgetStream.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

	bigObs := NewClaudeAssistantStreamObserver(nil)
	for _, evt := range strings.Split(overBudgetStream.String(), "\n\n") {
		if strings.TrimSpace(evt) != "" {
			bigObs.ObserveSSEEvent([]byte(evt + "\n\n"))
		}
	}
	if !bigObs.Abandoned() || bigObs.bytesUsed != 0 || bigObs.blocks != nil || bigObs.Sum() != "" {
		t.Fatalf("expected >8MiB tool input to abandon and release buffers, abandoned=%v bytesUsed=%d blocks=%v", bigObs.Abandoned(), bigObs.bytesUsed, bigObs.blocks)
	}

	var completedID, completedHash string
	wrapped := WrapClaudeContinuityStream(strings.NewReader(overBudgetStream.String()), nil, func(messageID, responseContentHash string) {
		completedID = messageID
		completedHash = responseContentHash
	})
	forwarded, errReadAll := io.ReadAll(wrapped)
	if errReadAll != nil {
		t.Fatalf("WrapClaudeContinuityStream ReadAll error = %v", errReadAll)
	}
	if string(forwarded) != overBudgetStream.String() {
		t.Fatalf("WrapClaudeContinuityStream altered forwarded stream bytes (got %d, want %d)", len(forwarded), overBudgetStream.Len())
	}
	if completedID != "msg_big" || completedHash != "" {
		t.Fatalf("expected completedID=msg_big with empty abandoned hash, got id=%q hash=%q", completedID, completedHash)
	}
}

type failingTailReader struct {
	payload []byte
	offset  int
	err     error
}

func (r *failingTailReader) Read(p []byte) (int, error) {
	if r.offset < len(r.payload) {
		n := copy(p, r.payload[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, r.err
}

func TestClaudeAssistantStreamObserver_StrictEventValidation(t *testing.T) {
	cases := []struct {
		name   string
		events []string
	}{
		{
			name: "string index on delta",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
				"data: {\"type\":\"content_block_delta\",\"index\":\"0\",\"delta\":{\"type\":\"text_delta\",\"text\":\"bad\"}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
		{
			name: "non-integer float index on delta",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
				"data: {\"type\":\"content_block_delta\",\"index\":0.5,\"delta\":{\"type\":\"text_delta\",\"text\":\"bad\"}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
		{
			name: "string index on start",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":\"bad\",\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
		{
			name: "duplicate content_block_stop",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
		{
			name: "signature_delta on text block",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\n",
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig\"}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
		{
			name: "citations_delta on tool_use block",
			events: []string{
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_1\",\"name\":\"Bash\",\"input\":{}}}\n\n",
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\",\"citation\":{}}}\n\n",
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obs := NewClaudeAssistantStreamObserver(nil)
			for _, evt := range tc.events {
				obs.ObserveSSEEvent([]byte(evt))
			}
			if !obs.Abandoned() || obs.Sum() != "" {
				t.Fatalf("expected observer to abandon on %s, abandoned=%v sum=%q", tc.name, obs.Abandoned(), obs.Sum())
			}
		})
	}
}

func TestWrapClaudeContinuityStream_DoesNotLeakTerminalOnAbnormalEnd(t *testing.T) {
	prefix := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_abn\",\"content\":[]}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Alpha\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"

	t.Run("truncated EOF drops withheld stop_reason", func(t *testing.T) {
		committed := false
		r := WrapClaudeContinuityStream(strings.NewReader(prefix), nil, func(_, _ string) {
			committed = true
		})
		out, errRead := io.ReadAll(r)
		if errRead != nil {
			t.Fatalf("ReadAll unexpected error = %v", errRead)
		}
		if committed {
			t.Fatal("truncated stream must not invoke onComplete")
		}
		if strings.Contains(string(out), "stop_reason") {
			t.Fatalf("truncated stream leaked unconfirmed stop_reason: %s", out)
		}
	})

	t.Run("error event drops withheld stop_reason", func(t *testing.T) {
		committed := false
		input := prefix + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"boom\"}}\n\n"
		r := WrapClaudeContinuityStream(strings.NewReader(input), nil, func(_, _ string) {
			committed = true
		})
		out, errRead := io.ReadAll(r)
		if errRead != nil {
			t.Fatalf("ReadAll unexpected error = %v", errRead)
		}
		if committed {
			t.Fatal("error stream must not invoke onComplete")
		}
		if strings.Contains(string(out), "stop_reason") {
			t.Fatalf("error stream leaked unconfirmed stop_reason: %s", out)
		}
		if !strings.Contains(string(out), "\"type\":\"error\"") {
			t.Fatalf("error stream must still forward error event: %s", out)
		}
	})

	t.Run("pending buffer overflow errors without leaking stop_reason", func(t *testing.T) {
		committed := false
		oversizedPing := "event: ping\ndata: {\"type\":\"ping\",\"pad\":\"" + strings.Repeat("p", claudeContinuityStreamPendingLimit+1024) + "\"}\n\n"
		r := WrapClaudeContinuityStream(strings.NewReader(prefix+oversizedPing), nil, func(_, _ string) {
			committed = true
		})
		out, errRead := io.ReadAll(r)
		if errRead == nil {
			t.Fatal("expected buffer overflow error")
		}
		if committed {
			t.Fatal("overflowed stream must not invoke onComplete")
		}
		if strings.Contains(string(out), "stop_reason") {
			t.Fatalf("overflowed stream leaked unconfirmed stop_reason: %s", out)
		}
	})

	t.Run("scanner error on message_stop drops terminal events", func(t *testing.T) {
		committed := false
		// No trailing blank line after message_stop, followed immediately by a transport read error.
		input := prefix + "event: message_stop\ndata: {\"type\":\"message_stop\"}\n"
		sentinel := errors.New("connection reset")
		r := WrapClaudeContinuityStream(&failingTailReader{payload: []byte(input), err: sentinel}, nil, func(_, _ string) {
			committed = true
		})
		out, errRead := io.ReadAll(r)
		if !errors.Is(errRead, sentinel) {
			t.Fatalf("expected sentinel read error, got %v", errRead)
		}
		if committed {
			t.Fatal("scanner error must not invoke onComplete")
		}
		if strings.Contains(string(out), "stop_reason") || strings.Contains(string(out), "message_stop") {
			t.Fatalf("scanner error leaked terminal events: %s", out)
		}
	})
}

func TestBeginClaudeContinuityForRequest_ReplayWithNowAmbiguousParentOmitsPrevIDs(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	const (
		credID = "cred-9452-ambig-replay"
		sessID = "sess-9452-ambig-replay"
	)

	// 1. A1 commits "resp_alpha" on h1.
	rA1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         rA1.PromptIndex,
		TurnIndex:           rA1.TurnIndex,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})

	// 2. A2 links uniquely to A1 and commits h2 with sentPrev=(msg_A1, req_A1).
	rA2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if rA2.PreviousMessageID != "msg_A1" || rA2.PreviousRequestID != "req_A1" || rA2.AmbiguousParent {
		t.Fatalf("A2 begin = %+v, want msg_A1/req_A1 unambiguous", rA2)
	}
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence,
		MessageID:             "msg_A2",
		RequestID:             "req_A2",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_alpha",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
	})

	// 3. B1 commits an identical "resp_alpha" on h1, making h1 ambiguous.
	rB1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rB1.Key,
		Sequence:            rB1.Sequence,
		MessageID:           "msg_B1",
		RequestID:           "req_B1",
		PromptID:            rB1.PromptID,
		PromptIndex:         rB1.PromptIndex,
		TurnIndex:           rB1.TurnIndex,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
		IsReplay:            rB1.IsReplay,
		ReplayBaseSequence:  rB1.ReplayBaseSequence,
	})

	// 4. B2 shares h2 with A2, so it hits the replay node, but parent h1 is now ambiguous.
	//    It must omit previous IDs while preserving the replay node's prompt ID.
	rB2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rB2.IsReplay || !rB2.AmbiguousParent {
		t.Fatalf("B2 begin = %+v, want IsReplay=true AmbiguousParent=true", rB2)
	}
	if rB2.PreviousMessageID != "" || rB2.PreviousRequestID != "" {
		t.Fatalf("B2 must omit ambiguous previous IDs, got msg=%q req=%q", rB2.PreviousMessageID, rB2.PreviousRequestID)
	}
	if rB2.PromptID != rA2.PromptID {
		t.Fatalf("B2 PromptID = %q, want preserved %q", rB2.PromptID, rA2.PromptID)
	}

	// 5. B2 commits an identical reply with empty sentPrev; it must NOT overwrite A2's response,
	//    so h2 becomes ambiguous for a subsequent "resp_alpha" turn.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rB2.Key,
		Sequence:              rB2.Sequence,
		MessageID:             "msg_B2",
		RequestID:             "req_B2",
		PromptID:              rB2.PromptID,
		PromptIndex:           rB2.PromptIndex,
		TurnIndex:             rB2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_alpha",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rB2.PreviousMessageID,
		SentPreviousRequestID: rB2.PreviousRequestID,
		IsReplay:              rB2.IsReplay,
		ReplayBaseSequence:    rB2.ReplayBaseSequence,
	})
	rB3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h3",
		ParentRequestHash:   "h2",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if rB3.HasPriorCommitted || !rB3.AmbiguousParent || rB3.PreviousMessageID != "" || rB3.PreviousRequestID != "" {
		t.Fatalf("B3 after ambiguous B2 identical reply = %+v, want ambiguous with empty prev IDs", rB3)
	}
}

func TestCommitClaudeContinuity_SamePredecessorIdenticalRetryDeduplicatesAndKeepsLatest(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	const (
		credID = "cred-9452-retry"
		sessID = "sess-9452-retry"
	)

	// A1 commits on h1.
	rA1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})

	// A2 links to A1 and commits "resp_alpha".
	rA2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence,
		MessageID:             "msg_A2",
		RequestID:             "req_A2",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_alpha",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
	})

	// Repeated retries (> claudeDiagnosticsMaxNodeResponses) with the same predecessor IDs
	// and same content hash must update in place without truncating the response bucket.
	var latestMsgID, latestReqID string
	for i := 1; i <= claudeDiagnosticsMaxNodeResponses+2; i++ {
		rRetry := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  credID,
			SessionID:           sessID,
			IsNewPromptTurn:     true,
			RequestHash:         "h2",
			ParentRequestHash:   "h1",
			ParentAssistantHash: "resp_alpha",
			MatchHistoryLineage: true,
		})
		if !rRetry.IsReplay || rRetry.AmbiguousParent || rRetry.PreviousMessageID != "msg_A1" || rRetry.PreviousRequestID != "req_A1" {
			t.Fatalf("retry %d begin = %+v, want replay anchored to msg_A1/req_A1", i, rRetry)
		}
		latestMsgID = fmt.Sprintf("msg_A2retry_%d", i)
		latestReqID = fmt.Sprintf("req_A2retry_%d", i)
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                   rRetry.Key,
			Sequence:              rRetry.Sequence,
			MessageID:             latestMsgID,
			RequestID:             latestReqID,
			PromptID:              rRetry.PromptID,
			PromptIndex:           rRetry.PromptIndex,
			TurnIndex:             rRetry.TurnIndex,
			CommitCounters:        true,
			CommitMessageID:       true,
			RequestHash:           "h2",
			ResponseContentHash:   "resp_alpha",
			MatchHistoryLineage:   true,
			SentPreviousMessageID: rRetry.PreviousMessageID,
			SentPreviousRequestID: rRetry.PreviousRequestID,
			IsReplay:              rRetry.IsReplay,
			ReplayBaseSequence:    rRetry.ReplayBaseSequence,
		})
	}

	// An older out-of-order concurrent attempt finishing later must neither regress
	// latest IDs nor append a duplicate response.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence + 1,
		MessageID:             "msg_A2_stale",
		RequestID:             "req_A2_stale",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_alpha",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
		IsReplay:              true,
		ReplayBaseSequence:    rA2.Sequence,
	})

	// A3 must chain uniquely to the latest retry IDs with incremented counters.
	rA3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h3",
		ParentRequestHash:   "h2",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rA3.HasPriorCommitted || rA3.AmbiguousParent {
		t.Fatalf("A3 begin = %+v, want HasPriorCommitted=true AmbiguousParent=false", rA3)
	}
	if rA3.PreviousMessageID != latestMsgID || rA3.PreviousRequestID != latestReqID || rA3.PromptIndex != 3 || rA3.TurnIndex != 3 {
		t.Fatalf("A3 begin = %+v, want %s/%s 3/3", rA3, latestMsgID, latestReqID)
	}

	// A retry that returns a DIFFERENT reply must preserve both responses for disambiguation.
	rDiffRetry := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rDiffRetry.Key,
		Sequence:              rDiffRetry.Sequence,
		MessageID:             "msg_A2_alt",
		RequestID:             "req_A2_alt",
		PromptID:              rDiffRetry.PromptID,
		PromptIndex:           rDiffRetry.PromptIndex,
		TurnIndex:             rDiffRetry.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_beta",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rDiffRetry.PreviousMessageID,
		SentPreviousRequestID: rDiffRetry.PreviousRequestID,
		IsReplay:              rDiffRetry.IsReplay,
		ReplayBaseSequence:    rDiffRetry.ReplayBaseSequence,
	})
	rA3Alt := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h3_alt",
		ParentRequestHash:   "h2",
		ParentAssistantHash: "resp_beta",
		MatchHistoryLineage: true,
	})
	if !rA3Alt.HasPriorCommitted || rA3Alt.PreviousMessageID != "msg_A2_alt" || rA3Alt.PreviousRequestID != "req_A2_alt" {
		t.Fatalf("A3 alt begin = %+v, want msg_A2_alt/req_A2_alt", rA3Alt)
	}
	rA3Orig := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h3_orig",
		ParentRequestHash:   "h2",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rA3Orig.HasPriorCommitted || rA3Orig.PreviousMessageID != latestMsgID || rA3Orig.PreviousRequestID != latestReqID {
		t.Fatalf("A3 orig begin = %+v, want %s/%s", rA3Orig, latestMsgID, latestReqID)
	}

	// Single-anchor retry (e.g. diagnostics filtered so only SentPreviousRequestID is non-empty)
	// must also deduplicate safely.
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA3Orig.Key,
		Sequence:              rA3Orig.Sequence,
		MessageID:             "msg_A3_1",
		RequestID:             "req_A3_1",
		PromptID:              rA3Orig.PromptID,
		PromptIndex:           3,
		TurnIndex:             3,
		CommitCounters:        true,
		CommitMessageID:       false,
		RequestHash:           "h3_reqonly",
		ResponseContentHash:   "resp_gamma",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: "",
		SentPreviousRequestID: latestReqID,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA3Orig.Key,
		Sequence:              rA3Orig.Sequence + 100,
		MessageID:             "msg_A3_2",
		RequestID:             "req_A3_2",
		PromptID:              rA3Orig.PromptID,
		PromptIndex:           3,
		TurnIndex:             3,
		CommitCounters:        true,
		CommitMessageID:       false,
		RequestHash:           "h3_reqonly",
		ResponseContentHash:   "resp_gamma",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: "",
		SentPreviousRequestID: latestReqID,
		IsReplay:              true,
		ReplayBaseSequence:    rA3Orig.Sequence,
	})
	rA4 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h4_reqonly",
		ParentRequestHash:   "h3_reqonly",
		ParentAssistantHash: "resp_gamma",
		MatchHistoryLineage: true,
	})
	if !rA4.HasPriorCommitted || rA4.AmbiguousParent || rA4.PreviousMessageID != "" || rA4.PreviousRequestID != "req_A3_2" || rA4.PromptIndex != 4 || rA4.TurnIndex != 4 {
		t.Fatalf("A4 single-anchor retry begin = %+v, want empty msg + req_A3_2 4/4", rA4)
	}
}

func TestBeginClaudeContinuityForRequest_ReplayWithEvictedParentOmitsStalePrevIDs(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	const (
		credID = "cred-9452-evict-parent"
		sessID = "sess-9452-evict-parent"
	)

	// 1. A1 commits on h1.
	rA1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})

	// 2. A2 links to A1 and stores sentPrev=(msg_A1, req_A1) on node h2.
	rA2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if rA2.PreviousMessageID != "msg_A1" || rA2.PreviousRequestID != "req_A1" {
		t.Fatalf("A2 begin = %+v, want msg_A1/req_A1", rA2)
	}
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence,
		MessageID:             "msg_A2",
		RequestID:             "req_A2",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   "resp_a2",
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
	})

	// 3. Evict h1 from the LRU history bucket while keeping h2 hot.
	for i := 0; i < claudeDiagnosticsMaxHistoryNodes+2; i++ {
		fillerHash := fmt.Sprintf("filler_%d", i)
		rFill := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  credID,
			SessionID:           sessID,
			IsNewPromptTurn:     true,
			RequestHash:         fillerHash,
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                 rFill.Key,
			Sequence:            rFill.Sequence,
			MessageID:           fmt.Sprintf("msg_fill_%d", i),
			RequestID:           fmt.Sprintf("req_fill_%d", i),
			PromptID:            rFill.PromptID,
			PromptIndex:         1,
			TurnIndex:           1,
			CommitCounters:      true,
			CommitMessageID:     true,
			RequestHash:         fillerHash,
			ResponseContentHash: "resp_fill",
			MatchHistoryLineage: true,
		})
		// Touch h2 periodically without touching h1 so h1 gets evicted first.
		if i%10 == 0 {
			_ = BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
				CredentialIdentity:  credID,
				SessionID:           sessID,
				IsNewPromptTurn:     true,
				RequestHash:         "h2",
				ParentRequestHash:   "h_nonexistent",
				ParentAssistantHash: "resp_alpha",
				MatchHistoryLineage: true,
			})
		}
	}

	// 4. Now h1 is evicted while h2 remains cached. A replay of h2 cannot verify parent
	//    uniqueness, so it must omit stale prevMsg/prevReq while keeping replay prompt ID.
	rReplay := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rReplay.IsReplay {
		t.Fatalf("expected h2 to still be cached as replay node, got %+v", rReplay)
	}
	if rReplay.PreviousMessageID != "" || rReplay.PreviousRequestID != "" {
		t.Fatalf("replay with evicted parent must omit stale prev IDs, got msg=%q req=%q", rReplay.PreviousMessageID, rReplay.PreviousRequestID)
	}
	if rReplay.PromptID != rA2.PromptID || rReplay.PromptIndex != rA2.PromptIndex || rReplay.TurnIndex != rA2.TurnIndex {
		t.Fatalf("replay with evicted parent lost prompt/counters: got %+v want prompt=%q %d/%d", rReplay, rA2.PromptID, rA2.PromptIndex, rA2.TurnIndex)
	}

	// 5. Even if a new chat B1 recreates evicted parent h1 with the same reply ("resp_alpha"),
	//    B2 hitting cached h2 (whose stored sentPrev is A1) must detect the predecessor mismatch
	//    and omit stale A1 IDs instead of cross-linking B2 to A1.
	rB1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rB1.Key,
		Sequence:            rB1.Sequence,
		MessageID:           "msg_B1",
		RequestID:           "req_B1",
		PromptID:            rB1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	rB2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_alpha",
		MatchHistoryLineage: true,
	})
	if !rB2.IsReplay {
		t.Fatalf("expected B2 to hit cached h2 node, got %+v", rB2)
	}
	if rB2.PreviousMessageID != "" || rB2.PreviousRequestID != "" {
		t.Fatalf("B2 after evicted-and-recreated parent h1 must not leak stale A1 IDs, got msg=%q req=%q", rB2.PreviousMessageID, rB2.PreviousRequestID)
	}
}

func TestHashClaudeAssistantHistoryContentSemantic_PreservesCitationsAndExtraFieldsWhileIgnoringThinking(t *testing.T) {
	hashOf := func(raw string) string {
		h := sha256.New()
		if !HashClaudeAssistantHistoryContentSemantic(h, ojson.Parse(raw)) {
			t.Fatalf("HashClaudeAssistantHistoryContentSemantic(%s) returned false", raw)
		}
		return hex.EncodeToString(h.Sum(nil))
	}

	// Stripping thinking/redacted_thinking from visible text matches plain string and pure text block.
	plainStr := hashOf(`"Answer 1"`)
	pureBlock := hashOf(`[{"type":"text","text":"Answer 1","cache_control":{"type":"ephemeral"}}]`)
	withThinking := hashOf(`[{"type":"thinking","thinking":"step 1","signature":"sig1"},{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"Answer 1"}]`)
	if plainStr != pureBlock || plainStr != withThinking {
		t.Fatalf("stripped thinking/cache_control must hash identically: str=%q block=%q thinking=%q", plainStr, pureBlock, withThinking)
	}

	// Citations on text blocks must be preserved so distinct cited responses do not collide.
	citedA := hashOf(`[{"type":"text","text":"Answer 1","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`)
	citedB := hashOf(`[{"type":"text","text":"Answer 1","citations":[{"type":"char_location","document_index":1,"cited_text":"doc B"}]}]`)
	if citedA == plainStr || citedA == citedB {
		t.Fatalf("citations must remain distinct in history hash: plain=%q citedA=%q citedB=%q", plainStr, citedA, citedB)
	}

	// Extra semantic metadata on tool_use blocks must remain distinct while ignoring thinking.
	toolA := hashOf(`[{"type":"thinking","thinking":"plan"},{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"go"},"caller":{"type":"direct"}}]`)
	toolAStripped := hashOf(`[{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"go"},"caller":{"type":"direct"}}]`)
	toolB := hashOf(`[{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"go"},"caller":{"type":"code_execution"}}]`)
	if toolA != toolAStripped {
		t.Fatalf("stripped thinking before tool_use must match: with=%q stripped=%q", toolA, toolAStripped)
	}
	if toolA == toolB {
		t.Fatalf("extra tool_use metadata must not collide: toolA=%q toolB=%q", toolA, toolB)
	}

	// Thinking-only assistant messages preserve their semantic content instead of collapsing.
	thinkOnlyA := hashOf(`[{"type":"thinking","thinking":"alpha"}]`)
	thinkOnlyB := hashOf(`[{"type":"thinking","thinking":"beta"}]`)
	if thinkOnlyA == thinkOnlyB {
		t.Fatalf("thinking-only assistant messages must remain distinct: A=%q B=%q", thinkOnlyA, thinkOnlyB)
	}
}

func TestClaudeContinuityResponseDetailHash_DistinguishesCitationsAndPreventsWrongDeduplication(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	plainJSON := []byte(`{"content":[{"type":"text","text":"Fact"}]}`)
	citedAJSON := []byte(`{"content":[{"type":"thinking","thinking":"step"},{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]}`)
	citedBJSON := []byte(`{"content":[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":1,"cited_text":"doc B"}]}]}`)
	citedASSE := []byte(
		"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_1","content":[]}}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step"}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Fact"}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"cited_text":"doc A","document_index":0,"type":"char_location"}}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
			"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
	)

	plainContent, plainDetail := ClaudeContinuityResponseHashesFromJSON(plainJSON, nil)
	citedAContent, citedADetail := ClaudeContinuityResponseHashesFromJSON(citedAJSON, nil)
	citedBContent, citedBDetail := ClaudeContinuityResponseHashesFromJSON(citedBJSON, nil)
	sseAContent, sseADetail := ClaudeContinuityResponseHashesFromSSE(citedASSE, nil)

	if plainDetail != "" {
		t.Fatalf("plain response detailHash = %q, want empty", plainDetail)
	}
	if citedAContent != plainContent || citedBContent != plainContent || sseAContent != citedAContent {
		t.Fatalf("canonical content hashes should match: plain=%q A=%q B=%q sseA=%q", plainContent, citedAContent, citedBContent, sseAContent)
	}
	if citedADetail == "" || citedBDetail == "" || citedADetail == citedBDetail {
		t.Fatalf("distinct citations must produce distinct non-empty detail hashes: A=%q B=%q", citedADetail, citedBDetail)
	}
	if sseADetail != citedADetail {
		t.Fatalf("SSE and JSON detail hashes must match for identical citations: sse=%q json=%q", sseADetail, citedADetail)
	}

	toolAJSON := []byte(`{"content":[{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"go"},"caller":{"type":"direct"}}]}`)
	toolBJSON := []byte(`{"content":[{"type":"tool_use","id":"t1","name":"lookup","input":{"q":"go"},"caller":{"type":"code_execution"}}]}`)
	toolAContent, toolADetail := ClaudeContinuityResponseHashesFromJSON(toolAJSON, nil)
	toolBContent, toolBDetail := ClaudeContinuityResponseHashesFromJSON(toolBJSON, nil)
	if toolAContent != toolBContent || toolADetail == "" || toolBDetail == "" || toolADetail == toolBDetail {
		t.Fatalf("distinct tool_use extra metadata must produce distinct detail hashes: A=%q/%q B=%q/%q", toolAContent, toolADetail, toolBContent, toolBDetail)
	}

	// Verify CommitClaudeContinuityWithRequest does NOT deduplicate two same-predecessor
	// responses that share canonical content hash but have different detail hashes.
	const (
		credID = "cred-9452-detail-dedup"
		sessID = "sess-9452-detail-dedup"
	)
	rA1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                 rA1.Key,
		Sequence:            rA1.Sequence,
		MessageID:           "msg_A1",
		RequestID:           "req_A1",
		PromptID:            rA1.PromptID,
		PromptIndex:         1,
		TurnIndex:           1,
		CommitCounters:      true,
		CommitMessageID:     true,
		RequestHash:         "h1",
		ResponseContentHash: "resp_1",
		MatchHistoryLineage: true,
	})

	rA2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2.Key,
		Sequence:              rA2.Sequence,
		MessageID:             "msg_A2_docA",
		RequestID:             "req_A2_docA",
		PromptID:              rA2.PromptID,
		PromptIndex:           rA2.PromptIndex,
		TurnIndex:             rA2.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   citedAContent,
		ResponseDetailHash:    citedADetail,
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2.PreviousMessageID,
		SentPreviousRequestID: rA2.PreviousRequestID,
	})

	// Retry on h2 with identical text "Fact" but different citation doc B must NOT overwrite doc A.
	rA2Retry := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h2",
		ParentRequestHash:   "h1",
		ParentAssistantHash: "resp_1",
		MatchHistoryLineage: true,
	})
	CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
		Key:                   rA2Retry.Key,
		Sequence:              rA2Retry.Sequence,
		MessageID:             "msg_A2_docB",
		RequestID:             "req_A2_docB",
		PromptID:              rA2Retry.PromptID,
		PromptIndex:           rA2Retry.PromptIndex,
		TurnIndex:             rA2Retry.TurnIndex,
		CommitCounters:        true,
		CommitMessageID:       true,
		RequestHash:           "h2",
		ResponseContentHash:   citedBContent,
		ResponseDetailHash:    citedBDetail,
		MatchHistoryLineage:   true,
		SentPreviousMessageID: rA2Retry.PreviousMessageID,
		SentPreviousRequestID: rA2Retry.PreviousRequestID,
		IsReplay:              rA2Retry.IsReplay,
		ReplayBaseSequence:    rA2Retry.ReplayBaseSequence,
	})

	// A3 must fail closed (AmbiguousParent=true, empty prev IDs) instead of linking to doc B.
	rA3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
		CredentialIdentity:  credID,
		SessionID:           sessID,
		IsNewPromptTurn:     true,
		RequestHash:         "h3",
		ParentRequestHash:   "h2",
		ParentAssistantHash: citedAContent,
		MatchHistoryLineage: true,
	})
	if !rA3.AmbiguousParent || rA3.PreviousMessageID != "" || rA3.PreviousRequestID != "" {
		t.Fatalf("A3 after distinct-citation retry = %+v, want ambiguous with empty prev IDs", rA3)
	}

	// Distinct citation text spans over the same concatenated text must produce distinct detail hashes
	// in both JSON and SSE, while matching between JSON and SSE for the same span.
	spanSplitJSON := []byte(`{"content":[{"type":"text","text":"Alpha","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]},{"type":"text","text":" Beta"}]}`)
	spanFullJSON := []byte(`{"content":[{"type":"text","text":"Alpha Beta","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]}`)
	spanSplitSSE := []byte(
		"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_s","content":[]}}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Alpha"}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"char_location","document_index":0,"cited_text":"doc A"}}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" Beta"}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
			"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
	)
	splitContent, splitDetail := ClaudeContinuityResponseHashesFromJSON(spanSplitJSON, nil)
	fullContent, fullDetail := ClaudeContinuityResponseHashesFromJSON(spanFullJSON, nil)
	sseSplitContent, sseSplitDetail := ClaudeContinuityResponseHashesFromSSE(spanSplitSSE, nil)
	if splitContent != fullContent || splitContent != sseSplitContent {
		t.Fatalf("concatenated canonical content hashes should match: split=%q full=%q sse=%q", splitContent, fullContent, sseSplitContent)
	}
	if splitDetail == "" || fullDetail == "" || splitDetail == fullDetail {
		t.Fatalf("different citation text spans must produce distinct detail hashes: split=%q full=%q", splitDetail, fullDetail)
	}
	if sseSplitDetail != splitDetail {
		t.Fatalf("SSE and JSON citation span detail hashes must match: sse=%q json=%q", sseSplitDetail, splitDetail)
	}

	// Distinct citation offsets over identical concatenated text, block index, and span text
	// (["X ", "go"(C), " go."] vs ["X go ", "go"(C), "."]) must also produce distinct detail hashes.
	offsetAJSON := []byte(`{"content":[{"type":"text","text":"X "},{"type":"text","text":"go","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]},{"type":"text","text":" go."}]}`)
	offsetBJSON := []byte(`{"content":[{"type":"text","text":"X go "},{"type":"text","text":"go","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]},{"type":"text","text":"."}]}`)
	offsetASSE := []byte(
		"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_o","content":[]}}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"X "}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"go"}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"type":"char_location","document_index":0,"cited_text":"doc A"}}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
			"event: content_block_start\ndata: " + `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":" go."}}` + "\n\n" +
			"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":2}` + "\n\n" +
			"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
	)
	offAContent, offADetail := ClaudeContinuityResponseHashesFromJSON(offsetAJSON, nil)
	offBContent, offBDetail := ClaudeContinuityResponseHashesFromJSON(offsetBJSON, nil)
	offASSEContent, offASSEDetail := ClaudeContinuityResponseHashesFromSSE(offsetASSE, nil)
	if offAContent != offBContent || offAContent != offASSEContent {
		t.Fatalf("canonical content hashes should match: A=%q B=%q sseA=%q", offAContent, offBContent, offASSEContent)
	}
	if offADetail == "" || offBDetail == "" || offADetail == offBDetail {
		t.Fatalf("different citation offsets must produce distinct detail hashes: A=%q B=%q", offADetail, offBDetail)
	}
	if offASSEDetail != offADetail {
		t.Fatalf("SSE and JSON citation offset detail hashes must match: sse=%q json=%q", offASSEDetail, offADetail)
	}
}

func TestClaudeContinuityFormatHashesAndDetailMatching(t *testing.T) {
	t.Run("openai_chat_merges_text_around_tool_use_across_json_sse_and_request", func(t *testing.T) {
		respJSON := []byte(`{"content":[{"type":"text","text":"Look "},{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}},{"type":"text","text":"up"}]}`)
		respSSE := []byte(
			"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_1","content":[]}}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Look "}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_1","name":"lookup","input":{}}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"go\"}"}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"up"}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":2}` + "\n\n" +
				"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
		)
		echoed := ojson.Parse(`[{"type":"text","text":"Look up"},{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}}]`)
		different := ojson.Parse(`[{"type":"text","text":"Look down"},{"type":"tool_use","id":"call_1","name":"lookup","input":{"q":"go"}}]`)

		jsonHash, _ := ClaudeContinuityResponseHashesFromJSONForFormat(respJSON, nil, sdktranslator.FormatOpenAI)
		sseHash, _ := ClaudeContinuityResponseHashesFromSSEForFormat(respSSE, nil, sdktranslator.FormatOpenAI)
		echoHash, _ := ClaudeContinuityAssistantContentHashesForFormat(echoed, nil, sdktranslator.FormatOpenAI)
		diffHash, _ := ClaudeContinuityAssistantContentHashesForFormat(different, nil, sdktranslator.FormatOpenAI)
		if jsonHash == "" || jsonHash != sseHash || jsonHash != echoHash {
			t.Fatalf("OpenAI Chat hashes mismatch: json=%q sse=%q echo=%q", jsonHash, sseHash, echoHash)
		}
		if diffHash == jsonHash {
			t.Fatalf("distinct OpenAI Chat text must not collide: %q", diffHash)
		}

		// Whitespace-only text alongside tool_use is dropped on OpenAI Chat replay.
		wsResp := []byte(`{"content":[{"type":"text","text":"   "},{"type":"tool_use","id":"call_2","name":"lookup","input":{}}]}`)
		wsEcho := ojson.Parse(`[{"type":"tool_use","id":"call_2","name":"lookup","input":{}}]`)
		wsRespHash, _ := ClaudeContinuityResponseHashesFromJSONForFormat(wsResp, nil, sdktranslator.FormatOpenAI)
		wsEchoHash, _ := ClaudeContinuityAssistantContentHashesForFormat(wsEcho, nil, sdktranslator.FormatOpenAI)
		if wsRespHash == "" || wsRespHash != wsEchoHash {
			t.Fatalf("whitespace-only OpenAI Chat text mismatch: resp=%q echo=%q", wsRespHash, wsEchoHash)
		}

		// OpenAI Chat hash matches native Claude canonical hash for plain [text, tool_use] and [tool_use].
		nativeEchoHash, _ := ClaudeContinuityAssistantContentHashesForFormat(echoed, nil, sdktranslator.FormatClaude)
		if echoHash != nativeEchoHash {
			t.Fatalf("OpenAI Chat [text, tool_use] should match native Claude hash: openai=%q claude=%q", echoHash, nativeEchoHash)
		}
		nativeToolOnly, _ := ClaudeContinuityAssistantContentHashesForFormat(wsEcho, nil, sdktranslator.FormatClaude)
		if wsEchoHash != nativeToolOnly {
			t.Fatalf("OpenAI Chat [tool_use] should match native Claude hash: openai=%q claude=%q", wsEchoHash, nativeToolOnly)
		}

		// Request-side extra non-text/non-tool blocks (e.g. image) must not match a plain response.
		plainRespHash, _ := ClaudeContinuityResponseHashesFromJSONForFormat([]byte(`{"content":[{"type":"text","text":"Fact"}]}`), nil, sdktranslator.FormatOpenAI)
		extraImageEcho := ojson.Parse(`[{"type":"text","text":"Fact"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]`)
		extraImageHash, _ := ClaudeContinuityAssistantContentHashesForFormat(extraImageEcho, nil, sdktranslator.FormatOpenAI)
		if extraImageHash == plainRespHash {
			t.Fatalf("OpenAI Chat echo with extra image block must not match plain text response: %q", extraImageHash)
		}
	})

	t.Run("detail_hash_ignores_uncited_text_splits_but_preserves_tool_boundaries", func(t *testing.T) {
		splitPrefix := ojson.Parse(`[{"type":"text","text":"A"},{"type":"text","text":"B"},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`)
		mergedPrefix := ojson.Parse(`[{"type":"text","text":"AB"},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`)
		c1, d1 := ClaudeContinuityAssistantContentHashes(splitPrefix, nil)
		c2, d2 := ClaudeContinuityAssistantContentHashes(mergedPrefix, nil)
		if c1 != c2 || d1 == "" || d1 != d2 {
			t.Fatalf("uncited prefix merge should keep identical hashes: split=(%q,%q) merged=(%q,%q)", c1, d1, c2, d2)
		}

		beforeTool := ojson.Parse(`[{"type":"text","text":"A"},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]},{"type":"tool_use","id":"t1","name":"lookup","input":{}}]`)
		afterTool := ojson.Parse(`[{"type":"text","text":"A"},{"type":"tool_use","id":"t1","name":"lookup","input":{}},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`)
		_, dBefore := ClaudeContinuityAssistantContentHashes(beforeTool, nil)
		_, dAfter := ClaudeContinuityAssistantContentHashes(afterTool, nil)
		if dBefore == "" || dAfter == "" || dBefore == dAfter {
			t.Fatalf("tool boundary must produce distinct detail hashes: before=%q after=%q", dBefore, dAfter)
		}

		// History prefix hashing also coalesces consecutive pure uncited text blocks
		// while preserving cited spans and tool boundaries.
		histHash := func(raw string) string {
			h := sha256.New()
			HashClaudeAssistantHistoryContentSemantic(h, ojson.Parse(raw))
			return hex.EncodeToString(h.Sum(nil))
		}
		if hSplit, hMerged := histHash(splitPrefix.Raw), histHash(mergedPrefix.Raw); hSplit != hMerged {
			t.Fatalf("history hash must coalesce consecutive uncited text blocks: split=%q merged=%q", hSplit, hMerged)
		}
		emptyCitSplit := `[{"type":"text","text":"A","citations":[]},{"type":"text","text":"B","citations":null},{"type":"text","text":"C","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`
		if hEmptyCit := histHash(emptyCitSplit); hEmptyCit != histHash(mergedPrefix.Raw) {
			t.Fatalf("history hash must ignore empty/null citations when coalescing text blocks: got=%q want=%q", hEmptyCit, histHash(mergedPrefix.Raw))
		}
		if histHash(`[{"type":"text","text":"A","citations":[]},{"type":"text","text":"B","citations":null}]`) != histHash(`"AB"`) {
			t.Fatalf("pure text history hash must ignore empty/null citations")
		}
		if hBefore, hAfter := histHash(beforeTool.Raw), histHash(afterTool.Raw); hBefore == hAfter {
			t.Fatalf("history hash must preserve tool boundaries: %q", hBefore)
		}
		if hDiffSpan := histHash(`[{"type":"text","text":"ABC","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`); hDiffSpan == histHash(mergedPrefix.Raw) {
			t.Fatalf("history hash must keep distinct citation spans separate: %q", hDiffSpan)
		}

		// Incremental continuation candidates must match full HashClaudeAssistantHistoryContentSemantic
		// bit-for-bit across >8 pause boundaries and coalesced pure-text prefixes.
		baseH := sha256.New()
		WriteClaudeContinuityHashField(baseH, "role", "user")
		HashClaudeMessageContentSemantic(baseH, ojson.Parse(`"Search"`))
		baseState, errMarshal := baseH.(encoding.BinaryMarshaler).MarshalBinary()
		if errMarshal != nil {
			t.Fatalf("MarshalBinary error = %v", errMarshal)
		}
		var blkRaw []string
		blkRaw = append(blkRaw, `{"type":"thinking","thinking":"plan"}`, `{"type":"text","text":"A"}`, `{"type":"text","text":"B"}`)
		for i := 0; i < 6; i++ {
			id := fmt.Sprintf("srvtoolu_%d", i)
			blkRaw = append(blkRaw,
				fmt.Sprintf(`{"type":"server_tool_use","id":%q,"name":"web_search","input":{"query":"q%d"}}`, id, i),
				fmt.Sprintf(`{"type":"web_search_tool_result","tool_use_id":%q,"content":[]}`, id),
			)
		}
		blkRaw = append(blkRaw, `{"type":"text","text":"Done"}`)
		fullContent := ojson.Parse("[" + strings.Join(blkRaw, ",") + "]")
		cands := BuildClaudeContinuityContinuationCandidates(baseState, fullContent, ojson.Result{}, sdktranslator.FormatOpenAIResponse, nil, nil)
		if len(cands) != 12 {
			t.Fatalf("len(cands) = %d, want 12 (all 6*2 pause boundaries)", len(cands))
		}
		// Deepest boundary is after the 6th web_search_tool_result (index 14 -> prefix len 15).
		// Shallowest boundary is after the 1st server_tool_use (index 3 -> prefix len 4).
		expectPrefix := func(prefixLen int) string {
			h := sha256.New()
			WriteClaudeContinuityHashField(h, "role", "user")
			HashClaudeMessageContentSemantic(h, ojson.Parse(`"Search"`))
			WriteClaudeContinuityHashField(h, "role", "assistant")
			HashClaudeAssistantHistoryContentSemantic(h, ojson.Parse("["+strings.Join(blkRaw[:prefixLen], ",")+"]"))
			return hex.EncodeToString(h.Sum(nil))
		}
		if got, want := cands[0].ParentRequestHash, expectPrefix(15); got != want {
			t.Fatalf("deepest candidate prefix hash mismatch: got=%q want=%q", got, want)
		}
		if got, want := cands[len(cands)-1].ParentRequestHash, expectPrefix(4); got != want {
			t.Fatalf("shallowest candidate prefix hash mismatch: got=%q want=%q", got, want)
		}
	})

	t.Run("openai_responses_skips_only_empty_synthesized_web_search_result", func(t *testing.T) {
		respJSON := []byte(`{"content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":" examples "}}]}`)
		respSSE := []byte(
			"event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_ws","content":[]}}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"examples\"}"}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
				"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
		)
		echoEmpty := ojson.Parse(`[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"examples"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}]`)
		echoNonEmpty := ojson.Parse(`[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"examples"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com","encrypted_content":"enc"}]}]`)

		jsonHash, _ := ClaudeContinuityResponseHashesFromJSONForFormat(respJSON, nil, sdktranslator.FormatOpenAIResponse)
		sseHash, _ := ClaudeContinuityResponseHashesFromSSEForFormat(respSSE, nil, sdktranslator.FormatOpenAIResponse)
		emptyHash, _ := ClaudeContinuityAssistantContentHashesForFormat(echoEmpty, nil, sdktranslator.FormatOpenAIResponse)
		nonEmptyHash, _ := ClaudeContinuityAssistantContentHashesForFormat(echoNonEmpty, nil, sdktranslator.FormatOpenAIResponse)
		if jsonHash == "" || jsonHash != sseHash || jsonHash != emptyHash {
			t.Fatalf("OpenAI Responses web_search hashes mismatch: json=%q sse=%q empty=%q", jsonHash, sseHash, emptyHash)
		}
		if nonEmptyHash == jsonHash {
			t.Fatalf("non-empty web_search_tool_result must remain distinct from empty result: %q", nonEmptyHash)
		}
	})

	t.Run("match_assistant_detail_gates_citation_matching", func(t *testing.T) {
		resetClaudeDiagnosticsForTest()
		defer resetClaudeDiagnosticsForTest()

		docA := ojson.Parse(`[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc A"}]}]`)
		docB := ojson.Parse(`[{"type":"text","text":"Fact","citations":[{"type":"char_location","document_index":0,"cited_text":"doc B"}]}]`)
		contentA, detailA := ClaudeContinuityAssistantContentHashes(docA, nil)
		contentB, detailB := ClaudeContinuityAssistantContentHashes(docB, nil)
		if contentA != contentB || detailA == "" || detailB == "" || detailA == detailB {
			t.Fatalf("unexpected hashes: contentA=%q contentB=%q detailA=%q detailB=%q", contentA, contentB, detailA, detailB)
		}

		const cred = "cred-detail-match"
		const sess = "sess-detail-match"
		b1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  cred,
			SessionID:           sess,
			IsNewPromptTurn:     true,
			RequestHash:         "h1",
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                 b1.Key,
			Sequence:            b1.Sequence,
			MessageID:           "msg_A",
			RequestID:           "req_A",
			CommitMessageID:     true,
			RequestHash:         "h1",
			ResponseContentHash: contentA,
			ResponseDetailHash:  detailA,
			MatchHistoryLineage: true,
			PromptID:            b1.PromptID,
			PromptIndex:         1,
			TurnIndex:           1,
			CommitCounters:      true,
		})

		// MatchAssistantDetail=true rejects doc B and accepts doc A.
		bDiff := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:        cred,
			SessionID:                 sess,
			IsNewPromptTurn:           true,
			RequestHash:               "h2_b",
			ParentRequestHash:         "h1",
			ParentAssistantHash:       contentB,
			ParentAssistantDetailHash: detailB,
			MatchAssistantDetail:      true,
			MatchHistoryLineage:       true,
		})
		if bDiff.PreviousRequestID != "" || bDiff.PreviousMessageID != "" || !bDiff.AmbiguousParent {
			t.Fatalf("detail mismatch should fail closed: got %+v", bDiff)
		}

		bSame := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:        cred,
			SessionID:                 sess,
			IsNewPromptTurn:           true,
			RequestHash:               "h2_a",
			ParentRequestHash:         "h1",
			ParentAssistantHash:       contentA,
			ParentAssistantDetailHash: detailA,
			MatchAssistantDetail:      true,
			MatchHistoryLineage:       true,
		})
		if bSame.PreviousRequestID != "req_A" || bSame.PreviousMessageID != "msg_A" {
			t.Fatalf("matching detail should link to A: got %+v", bSame)
		}

		// MatchAssistantDetail=false (translated clients) still matches on content hash.
		bTranslated := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:   cred,
			SessionID:            sess,
			IsNewPromptTurn:      true,
			RequestHash:          "h2_plain",
			ParentRequestHash:    "h1",
			ParentAssistantHash:  contentA,
			MatchAssistantDetail: false,
			MatchHistoryLineage:  true,
		})
		if bTranslated.PreviousRequestID != "req_A" || bTranslated.PreviousMessageID != "msg_A" {
			t.Fatalf("translated client without detail matching should link to A: got %+v", bTranslated)
		}
	})

	t.Run("replaced_ids_preserve_child_replay_across_parent_retries", func(t *testing.T) {
		resetClaudeDiagnosticsForTest()
		defer resetClaudeDiagnosticsForTest()

		const cred = "cred-replaced-ids"
		const sess = "sess-replaced-ids"

		// Turn 1 -> Turn 2 -> Turn 3.
		b1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h1", MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key: b1.Key, Sequence: b1.Sequence, MessageID: "msg_1", RequestID: "req_1",
			CommitMessageID: true, RequestHash: "h1", ResponseContentHash: "resp_ok",
			MatchHistoryLineage: true,
			PromptID:            b1.PromptID, PromptIndex: 1, TurnIndex: 1, CommitCounters: true,
		})

		b2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h2", ParentRequestHash: "h1", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key: b2.Key, Sequence: b2.Sequence, MessageID: "msg_2", RequestID: "req_2",
			CommitMessageID: true, RequestHash: "h2", ResponseContentHash: "resp_ok",
			MatchHistoryLineage:   true,
			SentPreviousMessageID: b2.PreviousMessageID, SentPreviousRequestID: b2.PreviousRequestID,
			PromptID: b2.PromptID, PromptIndex: 2, TurnIndex: 2, CommitCounters: true,
		})

		b3 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h3", ParentRequestHash: "h2", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key: b3.Key, Sequence: b3.Sequence, MessageID: "msg_3", RequestID: "req_3",
			CommitMessageID: true, RequestHash: "h3", ResponseContentHash: "resp_ok",
			MatchHistoryLineage:   true,
			SentPreviousMessageID: b3.PreviousMessageID, SentPreviousRequestID: b3.PreviousRequestID,
			PromptID: b3.PromptID, PromptIndex: 3, TurnIndex: 3, CommitCounters: true,
		})

		// Two concurrent/out-of-order identical retries on Turn 2.
		b2r1 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h2", ParentRequestHash: "h1", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		b2r2 := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h2", ParentRequestHash: "h1", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		// Commit higher sequence first, then lower sequence out of order.
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key: b2r2.Key, Sequence: b2r2.Sequence, MessageID: "msg_2r2", RequestID: "req_2r2",
			CommitMessageID: true, RequestHash: "h2", ResponseContentHash: "resp_ok",
			MatchHistoryLineage: true, IsReplay: b2r2.IsReplay, ReplayBaseSequence: b2r2.ReplayBaseSequence,
			SentPreviousMessageID: b2r2.PreviousMessageID, SentPreviousRequestID: b2r2.PreviousRequestID,
			PromptID: b2r2.PromptID, PromptIndex: 2, TurnIndex: 2, CommitCounters: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key: b2r1.Key, Sequence: b2r1.Sequence, MessageID: "msg_2r1", RequestID: "req_2r1",
			CommitMessageID: true, RequestHash: "h2", ResponseContentHash: "resp_ok",
			MatchHistoryLineage: true, IsReplay: b2r1.IsReplay, ReplayBaseSequence: b2r1.ReplayBaseSequence,
			SentPreviousMessageID: b2r1.PreviousMessageID, SentPreviousRequestID: b2r1.PreviousRequestID,
			PromptID: b2r1.PromptID, PromptIndex: 2, TurnIndex: 2, CommitCounters: true,
		})

		// Turn 3 replay still preserves its original predecessor (req_2 / msg_2).
		b3Retry := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h3", ParentRequestHash: "h2", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		if b3Retry.PreviousRequestID != "req_2" || b3Retry.PreviousMessageID != "msg_2" {
			t.Fatalf("Turn 3 replay lost predecessor after parent retry: got %+v", b3Retry)
		}

		// A new child of h2 uses the latest primary IDs (req_2r2 / msg_2r2).
		b3Fresh := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h3_fresh", ParentRequestHash: "h2", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		if b3Fresh.PreviousRequestID != "req_2r2" || b3Fresh.PreviousMessageID != "msg_2r2" {
			t.Fatalf("fresh child should use latest parent retry IDs: got %+v", b3Fresh)
		}

		// 20 additional identical retries (>16) on Turn 2 must still preserve Turn 3's
		// original predecessor (req_2 / msg_2) via stable response group identity.
		for retryIdx := 3; retryIdx <= 22; retryIdx++ {
			b2rN := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
				CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
				RequestHash: "h2", ParentRequestHash: "h1", ParentAssistantHash: "resp_ok",
				MatchHistoryLineage: true,
			})
			CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
				Key: b2rN.Key, Sequence: b2rN.Sequence,
				MessageID: fmt.Sprintf("msg_2r%d", retryIdx), RequestID: fmt.Sprintf("req_2r%d", retryIdx),
				CommitMessageID: true, RequestHash: "h2", ResponseContentHash: "resp_ok",
				MatchHistoryLineage: true, IsReplay: b2rN.IsReplay, ReplayBaseSequence: b2rN.ReplayBaseSequence,
				SentPreviousMessageID: b2rN.PreviousMessageID, SentPreviousRequestID: b2rN.PreviousRequestID,
				SentPreviousGroupID: b2rN.ParentGroupID,
				PromptID:            b2rN.PromptID, PromptIndex: 2, TurnIndex: 2, CommitCounters: true,
			})
		}
		b3RetryMany := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h3", ParentRequestHash: "h2", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		if b3RetryMany.PreviousRequestID != "req_2" || b3RetryMany.PreviousMessageID != "msg_2" {
			t.Fatalf("Turn 3 replay lost predecessor after 22 parent retries: got %+v", b3RetryMany)
		}
		b3FreshMany := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity: cred, SessionID: sess, IsNewPromptTurn: true,
			RequestHash: "h3_fresh_many", ParentRequestHash: "h2", ParentAssistantHash: "resp_ok",
			MatchHistoryLineage: true,
		})
		if b3FreshMany.PreviousRequestID != "req_2r22" || b3FreshMany.PreviousMessageID != "msg_2r22" {
			t.Fatalf("fresh child after 22 parent retries should use req_2r22/msg_2r22: got %+v", b3FreshMany)
		}
	})

	t.Run("translate_request_pair_isolates_baseline_from_working_recorders", func(t *testing.T) {
		cc := &ClaudeContinuityContext{}
		ctx := WithClaudeContinuityContext(context.Background(), cc)
		baseline := []byte(`{"model":"claude-opus-5-6","input":[{"role":"user","content":"Search."},{"type":"web_search_call","id":"ws_srvtoolu_iso","status":"in_progress","action":{"type":"search","query":"go"}},{"role":"user","content":"Next."}]}`)
		working := []byte(`{"model":"claude-opus-5-6","input":[{"role":"user","content":"Search."},{"type":"web_search_call","id":"ws_srvtoolu_iso","status":"completed","action":{"type":"search","query":"go"}},{"role":"user","content":"Next."}]}`)
		_, _, errPair := TranslateRequestPairReturningError(ctx, nil, nil, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, "claude-opus-5-6", baseline, working, false, false)
		if errPair != nil {
			t.Fatalf("TranslateRequestPairReturningError error = %v", errPair)
		}
		if len(cc.SynthesizedWebSearchIDs) != 0 {
			t.Fatalf("baseline synthesized web_search leaked into working continuity context: %+v", cc.SynthesizedWebSearchIDs)
		}
	})
}

func testStringSharesBackingBytes(s string, buf []byte) bool {
	if len(s) == 0 || len(buf) == 0 {
		return false
	}
	strPtr := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	bufStart := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
	bufEnd := bufStart + uintptr(len(buf))
	runtime.KeepAlive(buf)
	runtime.KeepAlive(s)
	return strPtr >= bufStart && strPtr < bufEnd
}

func TestCommitClaudeContinuityDetachesBackingBuffers(t *testing.T) {
	resetClaudeDiagnosticsForTest()
	defer resetClaudeDiagnosticsForTest()

	padding := strings.Repeat("x", 1<<20)
	promptUUID := "11111111-2222-4333-8444-555555555555"
	buf := []byte(`{"pad":"` + padding + `","msg":"msg_019478curr","req":"req_019478curr","prev_msg":"msg_019478prev","prev_req":"req_019478prev","prompt":"` + promptUUID + `","req_hash":"hash_9478_req","resp_content":"hash_resp_content","resp_openai":"hash_resp_openai","resp_responses":"hash_resp_responses","resp_detail":"hash_resp_detail","resp_responses_detail":"hash_resp_responses_detail"}`)

	msgID := ojson.GetBytesNoCopy(buf, "msg").String()
	reqID := ojson.GetBytesNoCopy(buf, "req").String()
	prevMsgID := ojson.GetBytesNoCopy(buf, "prev_msg").String()
	prevReqID := ojson.GetBytesNoCopy(buf, "prev_req").String()
	promptID := ojson.GetBytesNoCopy(buf, "prompt").String()
	reqHash := ojson.GetBytesNoCopy(buf, "req_hash").String()
	respContentHash := ojson.GetBytesNoCopy(buf, "resp_content").String()
	respOpenAIHash := ojson.GetBytesNoCopy(buf, "resp_openai").String()
	respResponsesHash := ojson.GetBytesNoCopy(buf, "resp_responses").String()
	respDetailHash := ojson.GetBytesNoCopy(buf, "resp_detail").String()
	respResponsesDetailHash := ojson.GetBytesNoCopy(buf, "resp_responses_detail").String()

	if !testStringSharesBackingBytes(prevMsgID, buf) {
		t.Fatal("test setup: expected ojson.GetBytesNoCopy string to alias buf")
	}

	assertDetached := func(t *testing.T, label, got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %q, want %q", label, got, want)
		}
		if testStringSharesBackingBytes(got, buf) {
			t.Fatalf("%s aliases the %d-byte source buffer", label, len(buf))
		}
	}

	t.Run("history_lineage", func(t *testing.T) {
		res := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  "cred-9478-lineage",
			SessionID:           "sess-9478-lineage",
			IsNewPromptTurn:     true,
			RequestHash:         reqHash,
			MatchHistoryLineage: true,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                         res.Key,
			Sequence:                    res.Sequence,
			MessageID:                   msgID,
			RequestID:                   reqID,
			PromptID:                    promptID,
			PromptIndex:                 1,
			TurnIndex:                   1,
			CommitCounters:              true,
			CommitMessageID:             true,
			RequestHash:                 reqHash,
			ResponseContentHash:         respContentHash,
			ResponseOpenAIHash:          respOpenAIHash,
			ResponseResponsesHash:       respResponsesHash,
			ResponseDetailHash:          respDetailHash,
			ResponseResponsesDetailHash: respResponsesDetailHash,
			MatchHistoryLineage:         true,
			SentPreviousMessageID:       prevMsgID,
			SentPreviousRequestID:       prevReqID,
		})

		claudeDiagnosticsState.Lock()
		entry := claudeDiagnosticsState.entries[res.Key]
		claudeDiagnosticsState.Unlock()

		if len(entry.historyNodes) != 1 || len(entry.historyNodes[0].responses) != 1 {
			t.Fatalf("unexpected history nodes: %+v", entry.historyNodes)
		}
		node := entry.historyNodes[0]
		resp := node.responses[0]
		assertDetached(t, "node.requestHash", node.requestHash, "hash_9478_req")
		assertDetached(t, "node.promptID", node.promptID, promptUUID)
		assertDetached(t, "node.sentPrevMessageID", node.sentPrevMessageID, "msg_019478prev")
		assertDetached(t, "node.sentPrevRequestID", node.sentPrevRequestID, "req_019478prev")
		assertDetached(t, "resp.messageID", resp.messageID, "msg_019478curr")
		assertDetached(t, "resp.requestID", resp.requestID, "req_019478curr")
		assertDetached(t, "resp.sentPrevMessageID", resp.sentPrevMessageID, "msg_019478prev")
		assertDetached(t, "resp.sentPrevRequestID", resp.sentPrevRequestID, "req_019478prev")
		assertDetached(t, "resp.promptID", resp.promptID, promptUUID)
		assertDetached(t, "resp.responseContentHash", resp.responseContentHash, "hash_resp_content")
		assertDetached(t, "resp.responseOpenAIHash", resp.responseOpenAIHash, "hash_resp_openai")
		assertDetached(t, "resp.responseResponsesHash", resp.responseResponsesHash, "hash_resp_responses")
		assertDetached(t, "resp.responseDetailHash", resp.responseDetailHash, "hash_resp_detail")
		assertDetached(t, "resp.responseResponsesDetailHash", resp.responseResponsesDetailHash, "hash_resp_responses_detail")
		assertDetached(t, "entry.previousMessageID", entry.previousMessageID, "msg_019478curr")
		assertDetached(t, "entry.previousRequestID", entry.previousRequestID, "req_019478curr")
		assertDetached(t, "entry.promptID", entry.promptID, promptUUID)
		assertDetached(t, "entry.lastRequestHash", entry.lastRequestHash, "hash_9478_req")
		assertDetached(t, "entry.lastTurnPrevMessageID", entry.lastTurnPrevMessageID, "msg_019478prev")
		assertDetached(t, "entry.lastTurnPrevRequestID", entry.lastTurnPrevRequestID, "req_019478prev")
		if len(entry.recentMsgs) != 1 {
			t.Fatalf("unexpected recentMsgs: %+v", entry.recentMsgs)
		}
		assertDetached(t, "recentMsgs[0].messageID", entry.recentMsgs[0].messageID, "msg_019478curr")
		assertDetached(t, "recentMsgs[0].requestID", entry.recentMsgs[0].requestID, "req_019478curr")
	})

	t.Run("explicit_session", func(t *testing.T) {
		res := BeginClaudeContinuityForRequest(ClaudeContinuityBeginOptions{
			CredentialIdentity:  "cred-9478-session",
			SessionID:           "sess-9478-session",
			IsNewPromptTurn:     true,
			RequestHash:         reqHash,
			MatchHistoryLineage: false,
		})
		CommitClaudeContinuityWithRequest(ClaudeContinuityCommitOptions{
			Key:                   res.Key,
			Sequence:              res.Sequence,
			MessageID:             msgID,
			RequestID:             reqID,
			PromptID:              promptID,
			PromptIndex:           1,
			TurnIndex:             1,
			CommitCounters:        true,
			CommitMessageID:       true,
			RequestHash:           reqHash,
			MatchHistoryLineage:   false,
			SentPreviousMessageID: prevMsgID,
			SentPreviousRequestID: prevReqID,
		})

		claudeDiagnosticsState.Lock()
		entry := claudeDiagnosticsState.entries[res.Key]
		claudeDiagnosticsState.Unlock()

		assertDetached(t, "entry.previousMessageID", entry.previousMessageID, "msg_019478curr")
		assertDetached(t, "entry.previousRequestID", entry.previousRequestID, "req_019478curr")
		assertDetached(t, "entry.promptID", entry.promptID, promptUUID)
		assertDetached(t, "entry.lastRequestHash", entry.lastRequestHash, "hash_9478_req")
		assertDetached(t, "entry.lastTurnPrevMessageID", entry.lastTurnPrevMessageID, "msg_019478prev")
		assertDetached(t, "entry.lastTurnPrevRequestID", entry.lastTurnPrevRequestID, "req_019478prev")
		if len(entry.recentMsgs) != 1 {
			t.Fatalf("unexpected recentMsgs: %+v", entry.recentMsgs)
		}
		assertDetached(t, "recentMsgs[0].messageID", entry.recentMsgs[0].messageID, "msg_019478curr")
		assertDetached(t, "recentMsgs[0].requestID", entry.recentMsgs[0].requestID, "req_019478curr")
	})
}
