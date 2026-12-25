package executor

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func buildIssue9306ClaudeBody(roundTrips int, screenshotChunkRepeat int) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"claude-opus-5-6","messages":[`)
	imgData := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwC", screenshotChunkRepeat)
	for i := 0; i < roundTrips; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"ls %d"}}]},`, i, i)
		fmt.Fprintf(&b, `{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"%s"}}]}`, imgData)
	}
	b.WriteString(`],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.351; cc_entrypoint=cli; cc_prompt_id=11111111-2222-4333-8444-555555555555;"},`)
	b.WriteString(`{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral","ttl":"1h"}}],`)
	b.WriteString(`"tools":[{"name":"Bash","input_schema":{"type":"object"}},{"name":"Read","input_schema":{"type":"object"}}],`)
	b.WriteString(`"metadata":{"user_id":"{\"device_id\":\"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\",\"account_uuid\":\"11111111-2222-4333-8444-555555555555\",\"session_id\":\"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee\"}"},`)
	b.WriteString(`"max_tokens":64000,"thinking":{"type":"adaptive","display":"updates"},"output_config":{"effort":"high"},"stream":true}`)
	return []byte(b.String())
}

func measureMinAllocBytes(runs int, fn func()) uint64 {
	// Warm up once before measuring.
	fn()
	var best uint64
	for i := 0; i < runs; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		delta := after.TotalAlloc - before.TotalAlloc
		if i == 0 || delta < best {
			best = delta
		}
	}
	return best
}

func assertValidIssue9306ExecutorFixture(tb testing.TB, body []byte) {
	tb.Helper()
	if !ojson.ValidBytes(body) {
		tb.Fatal("fixture body is not valid JSON")
	}
	userID := ojson.GetBytesNoCopy(body, "metadata.user_id").String()
	if !ojson.Valid(userID) || !ojson.Get(userID, "session_id").Exists() {
		tb.Fatalf("fixture metadata.user_id is not a valid Claude Code identity JSON string: %q", userID)
	}
	if !helps.ClaudePayloadHas1hTTL(body) {
		tb.Fatal("fixture expected helps.ClaudePayloadHas1hTTL == true")
	}
}

func TestClaudeIssue9306_ApplyClaudeHeadersAvoidsMessageCountScaling(t *testing.T) {
	smallBody := buildIssue9306ClaudeBody(2, 4)
	largeBody := buildIssue9306ClaudeBody(200, 4)
	assertValidIssue9306ExecutorFixture(t, smallBody)
	assertValidIssue9306ExecutorFixture(t, largeBody)

	auth := &cliproxyauth.Auth{
		ID:       "claude-oauth-issue-9306",
		Provider: "claude",
	}
	cfg := &config.Config{}
	profile := helps.ClaudeDeviceProfile{
		UserAgent:      "claude-cli/2.1.351 (external, cli)",
		PackageVersion: "0.128.0",
		OS:             "Linux",
		Arch:           "arm64",
		RuntimeVersion: "v26.12.1",
	}
	nativeIncoming := http.Header{
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24,thinking-display-updates-2026-08-18"},
		"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
	}

	cases := []struct {
		name      string
		confirmed bool
		incoming  http.Header
	}{
		{name: "native_passthrough", confirmed: true, incoming: nativeIncoming},
		{name: "cloaked", confirmed: false, incoming: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := func(body []byte) (http.Header, uint64) {
				var lastHeader http.Header
				allocBytes := measureMinAllocBytes(5, func() {
					req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
					if errReq != nil {
						t.Fatalf("new request: %v", errReq)
					}
					if errHdr := applyClaudeHeadersWithDeviceProfile(
						req,
						auth,
						"sk-ant-oat01-issue-9306",
						true,
						nil,
						body,
						cfg,
						tc.incoming,
						tc.confirmed,
						false,
						&profile,
						"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
					); errHdr != nil {
						t.Fatalf("applyClaudeHeadersWithDeviceProfile: %v", errHdr)
					}
					lastHeader = req.Header
				})
				return lastHeader, allocBytes
			}

			smallHdr, smallBytes := run(smallBody)
			largeHdr, largeBytes := run(largeBody)

			if got, want := largeHdr.Get("Anthropic-Beta"), smallHdr.Get("Anthropic-Beta"); got != want {
				t.Fatalf("Anthropic-Beta mismatch between small and large body: got=%q want=%q", got, want)
			}
			// Building headers must not allocate per-message slices across the body.
			if largeBytes > smallBytes+4096 {
				t.Fatalf("applyClaudeHeadersWithDeviceProfile allocated bytes scaled with message count: small=%d B large=%d B (want delta <= 4096 B)", smallBytes, largeBytes)
			}
		})
	}
}

func withMessageEscape(tb testing.TB, body []byte) []byte {
	tb.Helper()
	const needle = `"messages":[`
	idx := strings.Index(string(body), needle)
	if idx < 0 {
		tb.Fatal("fixture missing messages array")
	}
	insertAt := idx + len(needle)
	prefix := `{"role":"user","content":[{"type":"text","text":"escape \u003c fallback"}]},`
	out := make([]byte, 0, len(body)+len(prefix))
	out = append(out, body[:insertAt]...)
	out = append(out, prefix...)
	out = append(out, body[insertAt:]...)
	return out
}

func TestClaudeIssue9306_EscapeFallbackStillAvoidsMessageSliceScaling(t *testing.T) {
	smallBody := withMessageEscape(t, buildIssue9306ClaudeBody(2, 4))
	largeBody := withMessageEscape(t, buildIssue9306ClaudeBody(200, 4))
	assertValidIssue9306ExecutorFixture(t, smallBody)
	assertValidIssue9306ExecutorFixture(t, largeBody)

	auth := &cliproxyauth.Auth{ID: "claude-oauth-escape-9306", Provider: "claude"}
	cfg := &config.Config{}
	profile := helps.ClaudeDeviceProfile{
		UserAgent:      "claude-cli/2.1.351 (external, cli)",
		PackageVersion: "0.128.0",
		OS:             "Linux",
		Arch:           "arm64",
		RuntimeVersion: "v26.12.1",
	}
	incoming := http.Header{
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24,thinking-display-updates-2026-08-18"},
		"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
	}

	run := func(body []byte) (string, uint64) {
		var beta string
		allocBytes := measureMinAllocBytes(5, func() {
			req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
			if errReq != nil {
				t.Fatalf("new request: %v", errReq)
			}
			if errHdr := applyClaudeHeadersWithDeviceProfile(
				req, auth, "sk-ant-oat01-escape-9306", true, nil, body, cfg, incoming, true, false, &profile, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
			); errHdr != nil {
				t.Fatalf("applyClaudeHeadersWithDeviceProfile: %v", errHdr)
			}
			beta = req.Header.Get("Anthropic-Beta")
		})
		return beta, allocBytes
	}

	smallBeta, smallBytes := run(smallBody)
	largeBeta, largeBytes := run(largeBody)
	if largeBeta != smallBeta {
		t.Fatalf("Anthropic-Beta mismatch: got=%q want=%q", largeBeta, smallBeta)
	}
	if largeBytes > smallBytes+4096 {
		t.Fatalf("escape-fallback allocations scaled with message count: small=%d B large=%d B", smallBytes, largeBytes)
	}
	// Also verify cloaked mode (which checks per-turn timing, inline tools, and
	// title helper over messages) stays O(1) in allocations when messages contain
	// a printable ASCII Unicode escape forcing the single-pass messages walk.
	runCloaked := func(body []byte) (string, uint64) {
		var beta string
		allocBytes := measureMinAllocBytes(5, func() {
			req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
			if errReq != nil {
				t.Fatalf("new request: %v", errReq)
			}
			if errHdr := applyClaudeHeadersWithDeviceProfile(
				req, auth, "sk-ant-oat01-escape-cloaked-9306", true, nil, body, cfg, nil, false, false, nil, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
			); errHdr != nil {
				t.Fatalf("applyClaudeHeadersWithDeviceProfile(cloaked): %v", errHdr)
			}
			beta = req.Header.Get("Anthropic-Beta")
		})
		return beta, allocBytes
	}
	smallCloakedBeta, smallCloakedBytes := runCloaked(smallBody)
	largeCloakedBeta, largeCloakedBytes := runCloaked(largeBody)
	if largeCloakedBeta != smallCloakedBeta {
		t.Fatalf("cloaked Anthropic-Beta mismatch: got=%q want=%q", largeCloakedBeta, smallCloakedBeta)
	}
	if largeCloakedBytes > smallCloakedBytes+4096 {
		t.Fatalf("cloaked escape-fallback allocations scaled with message count: small=%d B large=%d B", smallCloakedBytes, largeCloakedBytes)
	}
}

func TestClaudeIssue9306_PassthroughFirstPartyBaselineParity(t *testing.T) {
	incomingHeaders := http.Header{
		"User-Agent": {"claude-cli/2.1.351 (external, sdk-cli)"},
	}
	incomingBetasList := []string{
		"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,effort-2025-11-24",
		"claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,message-threads-2026-08-12",
		"claude-code-20250219,prompt-caching-scope-2026-01-05,thinking-token-count-2026-05-13,extended-cache-ttl-2025-04-11",
	}
	bodies := []struct {
		name string
		body string
	}{
		{
			name: "opus_56_effort_1h",
			body: string(buildIssue9306ClaudeBody(2, 1)),
		},
		{
			name: "sonnet_5_diagnostics_and_disabled_thinking",
			body: `{"model":"claude-sonnet-5","thinking":{"type":"disabled","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"diagnostics":{},"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "legacy_model_with_clear_at_and_1h",
			body: `{"model":"claude-3-7-sonnet-20250219","messages":[{"role":"user","clear_at":1,"content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
		},
		{
			name: "non_progress_model_with_clear_at_and_inline_tool",
			body: `{"model":"claude-sonnet-4-6","output_config":{"timing":{"b":1}},"messages":[{"role":"user","clear_at":1,"content":[{"type":"tool_addition","tool":{"definition":{"name":"t"}}}]}],"tools":[{"type":"advisor_20260301","defer_loading":true}]}`,
		},
		{
			name: "subagent_body_5m",
			body: `{"model":"claude-haiku-5-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_entrypoint=sdk-cli; cc_is_subagent=true;"}],"messages":[{"role":"user","content":"hi"}]}`,
		},
	}

	for _, bcase := range bodies {
		raw := []byte(bcase.body)
		summary := helps.ParseClaudeRequestBodySummary(raw)
		entrypoint := claudePassthroughEntrypoint(raw, incomingHeaders)
		for _, incomingBetas := range incomingBetasList {
			requested := claudeRequestedBetas(incomingBetas, nil)
			for _, oauth := range []bool{false, true} {
				fullBaseline := claudeCodeCLIBetasForEntrypoint(raw, requested, oauth, entrypoint)
				narrowBaseline := claudePassthroughFirstPartyBaselineFromSummary(&summary, requested, oauth)
				for _, includeExt := range []bool{false, true} {
					want := mergeClaudePassthroughFirstPartyBetas(incomingBetas, fullBaseline, includeExt)
					got := mergeClaudePassthroughFirstPartyBetas(incomingBetas, narrowBaseline, includeExt)
					if got != want {
						t.Fatalf("body=%s oauth=%v includeExt=%v incoming=%q: got=%s want=%s",
							bcase.name, oauth, includeExt, incomingBetas, got, want)
					}
				}
			}
		}
	}
}

func TestClaudeIssue9306_CanonicalBetaShortCircuitParity(t *testing.T) {
	cases := []struct {
		betas string
		want  bool
	}{
		{"", false},
		{"claude-code-20250219", false},
		{"extended-cache-ttl-2025-04-11", true},
		{"claude-code-20250219,extended-cache-ttl-2025-04-11", true},
		{"claude-code-20250219,extended-cache-ttl-2025-04-11,", false},
		{"claude-code-20250219, extended-cache-ttl-2025-04-11", false},
		{"claude-code-20250219,claude-code-20250219,extended-cache-ttl-2025-04-11", false},
		{"my-extended-cache-ttl-2025-04-11", false},
	}
	for _, tc := range cases {
		got := claudeBetasAlreadyHasCanonical(tc.betas, claudeExtendedCacheTTLBeta)
		if got != tc.want {
			t.Errorf("claudeBetasAlreadyHasCanonical(%q) = %v, want %v", tc.betas, got, tc.want)
		}
		if got && withClaudeExtendedCacheTTLBeta(tc.betas) != tc.betas {
			t.Errorf("short-circuit claimed canonical for %q, but withClaudeExtendedCacheTTLBeta changed it to %q",
				tc.betas, withClaudeExtendedCacheTTLBeta(tc.betas))
		}
	}
}

func BenchmarkApplyClaudeHeadersLargeNative(b *testing.B) {
	// ~5 MB body with base64 screenshots and output_config.effort + 1h TTL.
	body := buildIssue9306ClaudeBody(250, 450)
	assertValidIssue9306ExecutorFixture(b, body)
	auth := &cliproxyauth.Auth{
		ID:       "claude-oauth-bench-9306",
		Provider: "claude",
	}
	cfg := &config.Config{}
	profile := helps.ClaudeDeviceProfile{
		UserAgent:      "claude-cli/2.1.351 (external, cli)",
		PackageVersion: "0.128.0",
		OS:             "Linux",
		Arch:           "arm64",
		RuntimeVersion: "v26.12.1",
	}
	incoming := http.Header{
		"Anthropic-Beta": {"claude-code-20250219,interleaved-thinking-2025-05-14,context-management-2025-06-27,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,thinking-token-count-2026-05-13,effort-2025-11-24,thinking-display-updates-2026-08-18"},
		"User-Agent":     {"claude-cli/2.1.351 (external, cli)"},
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
		if errReq != nil {
			b.Fatalf("new request: %v", errReq)
		}
		if errHdr := applyClaudeHeadersWithDeviceProfile(
			req,
			auth,
			"sk-ant-oat01-bench-9306",
			true,
			nil,
			body,
			cfg,
			incoming,
			true,
			false,
			&profile,
			"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		); errHdr != nil {
			b.Fatalf("applyClaudeHeadersWithDeviceProfile: %v", errHdr)
		}
	}
}

func BenchmarkApplyClaudeHeadersLargeCloaked(b *testing.B) {
	body := buildIssue9306ClaudeBody(250, 450)
	assertValidIssue9306ExecutorFixture(b, body)
	auth := &cliproxyauth.Auth{
		ID:       "claude-oauth-bench-cloaked-9306",
		Provider: "claude",
	}
	cfg := &config.Config{}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		req, errReq := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", nil)
		if errReq != nil {
			b.Fatalf("new request: %v", errReq)
		}
		if errHdr := applyClaudeHeadersWithDeviceProfile(
			req,
			auth,
			"sk-ant-oat01-bench-cloaked-9306",
			true,
			nil,
			body,
			cfg,
			nil,
			false,
			false,
			nil,
			"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		); errHdr != nil {
			b.Fatalf("applyClaudeHeadersWithDeviceProfile: %v", errHdr)
		}
	}
}
