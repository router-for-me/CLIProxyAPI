package helps

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func largeClaudeCodeBodyWithEffortAnd1h(roundTrips int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"claude-opus-5-6","messages":[`)
	output := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwC", 40)
	for i := 0; i < roundTrips; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"ls %d"}}]},`, i, i)
		fmt.Fprintf(&b, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"%s"}]}`, i, output)
	}
	b.WriteString(`],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351; cc_entrypoint=cli; cc_prompt_id=11111111-2222-4333-8444-555555555555;"},`)
	b.WriteString(`{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral","ttl":"1h"}}],`)
	b.WriteString(`"tools":[{"name":"Bash","input_schema":{"type":"object"}}],`)
	b.WriteString(`"metadata":{"user_id":"{\"device_id\":\"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\"account_uuid\":\"11111111-2222-4333-8444-555555555555\",\"session_id\":\"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee\"}"},`)
	b.WriteString(`"max_tokens":64000,"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"high"},"stream":true}`)
	return []byte(b.String())
}

func assertValidIssue9306HelpsFixture(tb testing.TB, body []byte) {
	tb.Helper()
	if !ojson.ValidBytes(body) {
		tb.Fatal("fixture body is not valid JSON")
	}
	userID := ojson.GetBytesNoCopy(body, "metadata.user_id").String()
	if !isValidUserID(userID) {
		tb.Fatalf("fixture metadata.user_id is not a valid Claude Code user_id: %q", userID)
	}
	if !ClaudePayloadHas1hTTL(body) {
		tb.Fatal("fixture expected ClaudePayloadHas1hTTL == true")
	}
}

func TestClaudeIssue9306_TitleHelperPrefilterSkipsOutputConfigEffort(t *testing.T) {
	body := largeClaudeCodeBodyWithEffortAnd1h(200)
	assertValidIssue9306HelpsFixture(t, body)
	var isProbeOrHelper bool
	allocs := testing.AllocsPerRun(5, func() {
		isProbeOrHelper = IsClaudeProbeOrHelperRequest(body)
	})
	if isProbeOrHelper {
		t.Fatal("ordinary effort request classified as probe or helper")
	}
	if allocs > 0 {
		t.Fatalf("IsClaudeProbeOrHelperRequest with output_config.effort walked JSON and allocated: got %.1f allocs/op, want 0", allocs)
	}
}

func TestClaudeIssue9306_SummaryMatchesStandaloneAndEdgeCases(t *testing.T) {
	tests := []struct {
		name             string
		body             string
		headers          http.Header
		wantModel        string
		wantThinkingType string
		wantDisplay      string
		wantDisplayOK    bool
		wantBlockBinding bool
		wantAdvisor      bool
		wantAdvanced     bool
		wantMsgTiming    bool
		wantInlineTools  bool
		wantMsgClearAt   bool
		wantValidCache   bool
		wantEvict        bool
		wantDiagnostics  bool
		wantDiagObj      bool
		wantThreadObj    bool
		wantThreadPrev   string
		wantSpeed        string
		wantSpeedOK      bool
		wantSafeguards   bool
		wantFallbacks    bool
		wantFallbackCred bool
		wantOutCfgTiming bool
		wantPromptID     string
		wantPrevReq      string
	}{
		{
			name:             "ordinary effort and 1h ttl",
			body:             string(largeClaudeCodeBodyWithEffortAnd1h(2)),
			wantModel:        "claude-opus-5-6",
			wantThinkingType: "adaptive",
			wantDisplay:      "updates",
			wantDisplayOK:    true,
			wantValidCache:   true,
			wantPromptID:     "11111111-2222-4333-8444-555555555555",
		},
		{
			name:            "duplicate top-level keys keep first value including null",
			body:            `{"model":"claude-opus-5-6","model":"claude-haiku-4-5","thinking":null,"thinking":{"type":"disabled","display":"updates","block_binding":{}},"diagnostics":true,"diagnostics":{},"speed":"fast","speed":"standard","tools":[],"tools":[{"type":"advisor_20260301","defer_loading":true}]}`,
			wantModel:       "claude-opus-5-6",
			wantDiagnostics: true,
			wantDiagObj:     false,
			wantSpeed:       "fast",
			wantSpeedOK:     true,
		},
		{
			name:             "all dynamic beta flags and nested message features",
			body:             `{"model":"claude-sonnet-5-6","thinking":{"type":"enabled","display":"summarized","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"safeguards":{},"fallbacks":["claude-haiku-5-5"],"fallback_credit_token":"tok","speed":"fast","diagnostics":{"mode":"full"},"thread":{"previous_message_id":"msg_123"},"output_config":{"timing":{"budget":10}},"tools":[{"type":"advisor_20260301"},{"type":"tool_search_tool_regex_20251119"}],"messages":[{"role":"user","clear_at":1,"output_config":{"timing":{"x":1}},"content":[{"type":"TOOL_ADDITION","tool":{"definition":{"name":"x"}}},{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"5m","evict_on_complete":true}}]}],"system":"x-anthropic-billing-header: cc_prev_req=req_abc123; cc_prompt_id=AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE;"}`,
			wantModel:        "claude-sonnet-5-6",
			wantThinkingType: "enabled",
			wantDisplay:      "summarized",
			wantDisplayOK:    true,
			wantBlockBinding: true,
			wantAdvisor:      true,
			wantAdvanced:     true,
			wantMsgTiming:    true,
			wantInlineTools:  true,
			wantMsgClearAt:   true,
			wantValidCache:   true,
			wantEvict:        true,
			wantDiagnostics:  true,
			wantDiagObj:      true,
			wantThreadObj:    true,
			wantThreadPrev:   "msg_123",
			wantSpeed:        "fast",
			wantSpeedOK:      true,
			wantSafeguards:   true,
			wantFallbacks:    true,
			wantFallbackCred: true,
			wantOutCfgTiming: true,
			wantPrevReq:      "req_abc123",
			wantPromptID:     "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		},
		{
			name:            "unicode escaped message features fall back accurately",
			body:            `{"model":"claude-opus-5-6","messages":[{"role":"user","cl\u0065ar_at":1,"output_\u0063onfig":{"t\u0069ming":true},"content":[{"type":"tool_\u0061ddition","tool":{"d\u0065finition":{}}},{"type":"text","text":"hi","cache_\u0063ontrol":{"type":"ephemeral","ttl":"\u0031h"}}]}]}`,
			wantModel:       "claude-opus-5-6",
			wantMsgTiming:   true,
			wantInlineTools: true,
			wantMsgClearAt:  true,
			wantValidCache:  true,
		},
		{
			name:           "invalid json with 1h ttl reports false for 1h ttl",
			body:           `{"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"truncated":`,
			wantValidCache: true,
		},
		{
			name: "non-object json and empty body",
			body: `[1,2,3]`,
		},
		{
			name:      "subagent header overrides body",
			body:      `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}`,
			headers:   http.Header{"X-Claude-Code-Agent-Id": {"agent-1"}, "Anthropic-Beta": {"extended-cache-ttl-2025-04-11"}},
			wantModel: "claude-opus-5-6",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.body)
			s := ParseClaudeRequestBodySummary(raw)

			if got := s.Model(); got != tc.wantModel {
				t.Errorf("Model() = %q, want %q", got, tc.wantModel)
			}
			if got := s.ThinkingType(); got != tc.wantThinkingType {
				t.Errorf("ThinkingType() = %q, want %q", got, tc.wantThinkingType)
			}
			if got, ok := s.ThinkingDisplay(); got != tc.wantDisplay || ok != tc.wantDisplayOK {
				t.Errorf("ThinkingDisplay() = (%q, %v), want (%q, %v)", got, ok, tc.wantDisplay, tc.wantDisplayOK)
			}
			if got := s.HasThinkingBlockBinding(); got != tc.wantBlockBinding {
				t.Errorf("HasThinkingBlockBinding() = %v, want %v", got, tc.wantBlockBinding)
			}
			if got := s.HasAdvisorTool(); got != tc.wantAdvisor {
				t.Errorf("HasAdvisorTool() = %v, want %v", got, tc.wantAdvisor)
			}
			if got := s.UsesAdvancedToolUse(); got != tc.wantAdvanced {
				t.Errorf("UsesAdvancedToolUse() = %v, want %v", got, tc.wantAdvanced)
			}
			if got := s.HasMessagePerTurnTiming(); got != tc.wantMsgTiming {
				t.Errorf("HasMessagePerTurnTiming() = %v, want %v", got, tc.wantMsgTiming)
			}
			if got := s.HasInlineToolAddition(); got != tc.wantInlineTools {
				t.Errorf("HasInlineToolAddition() = %v, want %v", got, tc.wantInlineTools)
			}
			if got := s.HasMessageClearAt(); got != tc.wantMsgClearAt {
				t.Errorf("HasMessageClearAt() = %v, want %v", got, tc.wantMsgClearAt)
			}
			if got := s.HasValidCacheControl(); got != tc.wantValidCache {
				t.Errorf("HasValidCacheControl() = %v, want %v", got, tc.wantValidCache)
			}
			if got := s.HasEvictOnComplete(); got != tc.wantEvict {
				t.Errorf("HasEvictOnComplete() = %v, want %v", got, tc.wantEvict)
			}
			if got := s.HasDiagnostics(); got != tc.wantDiagnostics {
				t.Errorf("HasDiagnostics() = %v, want %v", got, tc.wantDiagnostics)
			}
			if got := s.HasDiagnosticsObject(); got != tc.wantDiagObj {
				t.Errorf("HasDiagnosticsObject() = %v, want %v", got, tc.wantDiagObj)
			}
			if got := s.HasThreadObject(); got != tc.wantThreadObj {
				t.Errorf("HasThreadObject() = %v, want %v", got, tc.wantThreadObj)
			}
			if got := s.ThreadPreviousMessageID(); got != tc.wantThreadPrev {
				t.Errorf("ThreadPreviousMessageID() = %q, want %q", got, tc.wantThreadPrev)
			}
			if got, ok := s.Speed(); got != tc.wantSpeed || ok != tc.wantSpeedOK {
				t.Errorf("Speed() = (%q, %v), want (%q, %v)", got, ok, tc.wantSpeed, tc.wantSpeedOK)
			}
			if got := s.HasSafeguards(); got != tc.wantSafeguards {
				t.Errorf("HasSafeguards() = %v, want %v", got, tc.wantSafeguards)
			}
			if got := s.HasFallbacks(); got != tc.wantFallbacks {
				t.Errorf("HasFallbacks() = %v, want %v", got, tc.wantFallbacks)
			}
			if got := s.HasFallbackCreditToken(); got != tc.wantFallbackCred {
				t.Errorf("HasFallbackCreditToken() = %v, want %v", got, tc.wantFallbackCred)
			}
			if got := s.HasOutputConfigTiming(); got != tc.wantOutCfgTiming {
				t.Errorf("HasOutputConfigTiming() = %v, want %v", got, tc.wantOutCfgTiming)
			}

			// Cross-check every derived classifier against the standalone helpers.
			if got, want := s.IsQuotaProbe(), IsClaudeQuotaProbeRequest(raw); got != want {
				t.Errorf("IsQuotaProbe() = %v, standalone = %v", got, want)
			}
			if got, want := s.IsTitleHelper(), isClaudeTitleHelperRequest(raw); got != want {
				t.Errorf("IsTitleHelper() = %v, standalone = %v", got, want)
			}
			if got, want := s.IsProbeOrHelper(), IsClaudeProbeOrHelperRequest(raw); got != want {
				t.Errorf("IsProbeOrHelper() = %v, standalone = %v", got, want)
			}
			if got, want := s.IsSubagentBody(), IsClaudeSubagentRequest(nil, raw); got != want {
				t.Errorf("IsSubagentBody() = %v, standalone = %v", got, want)
			}
			if got, want := s.IsSubagent(tc.headers), IsClaudeSubagentRequest(tc.headers, raw); got != want {
				t.Errorf("IsSubagent() = %v, standalone = %v", got, want)
			}
			if got, want := s.Has1hTTL(), ClaudePayloadHas1hTTL(raw); got != want {
				t.Errorf("Has1hTTL() = %v, standalone = %v", got, want)
			}
			if got, want := s.SubagentRequests1h(tc.headers), ClaudeSubagentRequests1h(tc.headers, raw); got != want {
				t.Errorf("SubagentRequests1h() = %v, standalone = %v", got, want)
			}
			gotPrev, gotPrompt := s.ExtractBillingTags()
			wantPrev, wantPrompt := ExtractClaudeBillingTags(raw)
			if gotPrev != wantPrev || gotPrompt != wantPrompt || gotPrev != tc.wantPrevReq || gotPrompt != tc.wantPromptID {
				t.Errorf("ExtractBillingTags() = (%q, %q), standalone = (%q, %q), want = (%q, %q)",
					gotPrev, gotPrompt, wantPrev, wantPrompt, tc.wantPrevReq, tc.wantPromptID)
			}
		})
	}
}

func TestClaudeIssue9306_SummaryReusesMessagesScanAfterFirstWalk(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":[{"type":"text","text":"a\u003cb"}]}],"output_config":{"effort":"high"}}`)
	if !ojson.ValidBytes(body) {
		t.Fatal("body must be valid JSON")
	}
	s := ParseClaudeRequestBodySummary(body)
	if !s.hasMessagesEscape() {
		t.Fatal("expected messages escape to be detected")
	}
	if s.IsTitleHelper() {
		t.Fatal("ordinary message with escape misclassified as title helper")
	}
	if !s.messagesScanned {
		t.Fatal("expected IsTitleHelper with message escape to trigger single-pass messages scan")
	}
	// Resetting messagesEscapeChecked lets us prove subsequent accessors reuse
	// messagesScanned directly without re-checking raw message bytes.
	s.messagesEscapeChecked = false
	s.messagesHasEscape = false
	if s.HasMessagePerTurnTiming() || s.HasInlineToolAddition() || s.HasMessageClearAt() || s.Has1hTTL() || s.HasValidCacheControl() {
		t.Fatal("unexpected true flag on ordinary body")
	}
	if s.messagesEscapeChecked {
		t.Fatal("subsequent accessors re-scanned raw message bytes after messagesScanned was already true")
	}
}

func BenchmarkIsClaudeProbeOrHelperRequestLargeWithEffort(b *testing.B) {
	body := largeClaudeCodeBodyWithEffortAnd1h(1000)
	assertValidIssue9306HelpsFixture(b, body)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if IsClaudeProbeOrHelperRequest(body) {
			b.Fatal("ordinary effort request classified as probe or helper")
		}
	}
}
