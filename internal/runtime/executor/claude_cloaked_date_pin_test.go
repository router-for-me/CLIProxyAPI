package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/gin-gonic/gin"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

var claudeDateReminderPattern = regexp.MustCompile(`Today's date is (\d{4}-\d{2}-\d{2})`)

// extractClaudeCloakDate pulls the calendar date out of the currentDate
// reminder injected into the first user message of a cloaked payload.
func extractClaudeCloakDate(t *testing.T, payload []byte) string {
	t.Helper()
	content := ojson.GetBytes(payload, "messages.0.content")
	if content.IsArray() {
		for _, block := range content.Array() {
			if match := claudeDateReminderPattern.FindStringSubmatch(block.Get("text").String()); match != nil {
				return match[1]
			}
		}
	} else if match := claudeDateReminderPattern.FindStringSubmatch(content.String()); match != nil {
		return match[1]
	}
	t.Fatalf("no currentDate reminder found in first user message: %s", payload)
	return ""
}

// TestClaudeCloakedDateReminderPinnedToSessionAcrossMidnight verifies that the
// cloaked currentDate reminder stays identical for one session even when the
// local calendar date flips between two requests. Rewriting the date on every
// request would invalidate the prompt-cache prefix in front of the entire
// conversation, including in-flight turns.
func TestClaudeCloakedDateReminderPinnedToSessionAcrossMidnight(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-cred",
		Attributes: map[string]string{"timezone": "Asia/Shanghai"},
	}
	headers := http.Header{}
	ctx := helps.WithClaudeSessionID(context.Background(), "sess-midnight")

	payload1 := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"turn one"}]}`)
	prevReq1, promptID1, cCtx1, ok1 := resolveClaudeContinuityTags(ctx, nil, auth, headers, payload1, true, "", "")
	if !ok1 {
		t.Fatal("continuity context not resolved for session request 1")
	}
	if cCtx1.PinnedDate == "" {
		t.Fatal("first request must establish a pinned session date")
	}
	out1 := checkSystemInstructionsWithSigningModeAt(payload1, false, false, "2.1.280", "cli", "", cCtx1.PinnedDate, false, prevReq1, promptID1, false)
	date1 := extractClaudeCloakDate(t, out1)
	if date1 != cCtx1.PinnedDate {
		t.Fatalf("first request date = %q, want pinned anchor %q", date1, cCtx1.PinnedDate)
	}

	// Second request after local midnight: the per-request candidate would be
	// the flipped date, but the session pin must win. Compute the next calendar day
	// dynamically from the pinned anchor date rather than hardcoding.
	parsedAnchor, errParse := time.Parse("2006-01-02", cCtx1.PinnedDate)
	if errParse != nil {
		t.Fatalf("parse anchor date: %v", errParse)
	}
	nextDay := parsedAnchor.AddDate(0, 0, 1).Format("2006-01-02")
	if nextDay == cCtx1.PinnedDate {
		t.Fatalf("test setup: anchor %q must differ from the simulated next day", cCtx1.PinnedDate)
	}
	resolved := helps.PinClaudeSessionDate(cCtx1.Key, "sess-midnight", nextDay, 0)
	if resolved != cCtx1.PinnedDate {
		t.Fatalf("second request resolved date = %q, want session-pinned %q (local midnight flip busts the cached prefix)", resolved, cCtx1.PinnedDate)
	}

	payload2 := []byte(`{"model":"claude-opus-5","messages":[` +
		`{"role":"user","content":"turn one"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":"turn two"}]}`)
	prevReq2, promptID2, cCtx2, ok2 := resolveClaudeContinuityTags(ctx, nil, auth, headers, payload2, true, "", "")
	if !ok2 {
		t.Fatal("continuity context not resolved for session request 2")
	}
	if cCtx2.PinnedDate != cCtx1.PinnedDate {
		t.Fatalf("second request continuity pin = %q, want anchor %q", cCtx2.PinnedDate, cCtx1.PinnedDate)
	}
	out2 := checkSystemInstructionsWithSigningModeAt(payload2, false, false, "2.1.280", "cli", "", cCtx2.PinnedDate, false, prevReq2, promptID2, false)
	date2 := extractClaudeCloakDate(t, out2)
	if date2 != date1 {
		t.Fatalf("date reminder changed within one session: %q -> %q (busts prompt cache prefix)", date1, date2)
	}
}

// roundTripperFunc mirrors the helper used by the cache repro tests.
type datePinRoundTripperFunc func(req *http.Request) (*http.Response, error)

func (f datePinRoundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestClaudeCloakedDateReminderSessionByteStability locks the executor-level
// behaviour: two requests of the same pinned session produce an identical
// messages[0] (which carries the currentDate reminder) even across simulated
// local midnight, and a fresh session re-anchors to the new date.
func TestClaudeCloakedDateReminderSessionByteStability(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	call := 0
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := make([]byte, 0)
		if req.Body != nil {
			buf, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			body = buf
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	cfg := &config.Config{}
	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-exec-oauth",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-date-pin", "cloak_mode": "always", "timezone": "Asia/Shanghai"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	exec := NewClaudeExecutor(cfg)

	payload := `{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": "You are an expert software engineer.", "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"date-pin-session-1"}},
	}

	// Request 1: before midnight
	mockTime = time.Date(2026, 8, 1, 23, 59, 0, 0, time.UTC)
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload)}
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Request 2: after midnight in the same session
	mockTime = time.Date(2026, 8, 2, 0, 1, 0, 0, time.UTC)
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("request 2 failed: %v", err)
	}

	// Request 2b: after midnight in the same session via ExecuteStream
	if _, err := exec.ExecuteStream(ctx, auth, req, options); err != nil {
		t.Fatalf("request 2b (stream) failed: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}

	msg0First := ojson.GetBytes(capturedBodies[0], "messages.0").Raw
	msg0Second := ojson.GetBytes(capturedBodies[1], "messages.0").Raw
	msg0SecondStream := ojson.GetBytes(capturedBodies[2], "messages.0").Raw
	if msg0First != msg0Second {
		t.Fatalf("messages[0] changed between requests of one session:\nfirst:  %s\nsecond: %s", msg0First, msg0Second)
	}
	if msg0First != msg0SecondStream {
		t.Fatalf("messages[0] changed between requests of one session in stream:\nfirst:  %s\nstream: %s", msg0First, msg0SecondStream)
	}

	if got := extractClaudeCloakDate(t, capturedBodies[0]); got != "2026-08-01" {
		t.Fatalf("first session date = %q, want anchored 2026-08-01", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[1]); got != "2026-08-01" {
		t.Fatalf("second session date across midnight = %q, want pinned 2026-08-01", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[2]); got != "2026-08-01" {
		t.Fatalf("stream session date across midnight = %q, want pinned 2026-08-01", got)
	}

	// Request 3: a fresh session re-anchors to the new date
	options.Headers = http.Header{"X-Session-ID": []string{"date-pin-session-2"}}
	if _, err := exec.Execute(ctx, auth, req, options); err != nil {
		t.Fatalf("fresh session request failed: %v", err)
	}
	if len(capturedBodies) != 4 {
		t.Fatalf("expected 4 captured bodies, got %d", len(capturedBodies))
	}
	if got := extractClaudeCloakDate(t, capturedBodies[3]); got != "2026-08-02" {
		t.Fatalf("fresh session date = %q, want current date 2026-08-02", got)
	}
}

// Explicit max_tokens overrides must not rerun the built-in probe date policy.
func TestClaudeCloakedDateReminderProbeOverrideDoesNotReinitializeSessionDate(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	call := 0
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := make([]byte, 0)
		if req.Body != nil {
			buf, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			body = buf
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	// Override max_tokens without reclassifying the original probe.
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "claude-opus-5", Protocol: "claude"}},
					Params: map[string]any{"max_tokens": 100},
				},
			},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:         "test-date-pin-exec-oauth-declass",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-date-pin", "cloak_mode": "always", "timezone": "Asia/Shanghai"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	exec := NewClaudeExecutor(cfg)

	// Normal request establishing the session on day 1
	mockTime = time.Date(2026, 8, 1, 23, 59, 0, 0, time.UTC)
	normalPayload := `{
		"model": "claude-opus-5",
		"messages": [{"role": "user", "content": "normal request"}],
		"max_tokens": 100
	}`
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"declass-session-1"}},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req1 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(normalPayload)}
	if _, err := exec.Execute(ctx, auth, req1, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// Request 2: Across midnight, request initially has max_tokens: 1 and content: "probe",
	// and PayloadOverride changes only the final max_tokens field.
	mockTime = time.Date(2026, 8, 2, 0, 1, 0, 0, time.UTC)
	probePayload := `{
		"model": "claude-opus-5",
		"messages": [{"role": "user", "content": "probe"}],
		"max_tokens": 1
	}`
	req2 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(probePayload)}
	if _, err := exec.Execute(ctx, auth, req2, options); err != nil {
		t.Fatalf("request 2 (Execute) failed: %v", err)
	}

	// Request 3: Same thing for ExecuteStream
	req3 := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(probePayload)}
	if _, err := exec.ExecuteStream(ctx, auth, req3, options); err != nil {
		t.Fatalf("request 3 (ExecuteStream) failed: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}

	// Payload does not reclassify probes or replay the prior session date.
	if got := extractClaudeCloakDate(t, capturedBodies[1]); got != "2026-08-02" {
		t.Fatalf("configured Execute request date = %q, want original probe date 2026-08-02", got)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[2]); got != "2026-08-02" {
		t.Fatalf("configured ExecuteStream request date = %q, want original probe date 2026-08-02", got)
	}
}

func TestClaudeCloakedDateReminderPersistsAcrossRestartWithLocalBBoltKV(t *testing.T) {
	homekv.ClearCurrent()
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() setup error = %v", errShutdown)
	}
	helps.ResetClaudeDiagnosticsForTest()

	// Cleanups run in LIFO order: close bbolt before TempDir removes its files.
	dbPath := filepath.Join(t.TempDir(), "kv.db")
	t.Cleanup(func() {
		homekv.ClearCurrent()
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Errorf("kvstore.ShutdownLocal() cleanup error = %v", errShutdown)
		}
		helps.ResetClaudeDiagnosticsForTest()
	})

	if errCfg := kvstore.ConfigureLocal(true, dbPath); errCfg != nil {
		t.Fatalf("kvstore.ConfigureLocal(true, %q) error = %v", dbPath, errCfg)
	}

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})

	var capturedBodies [][]byte
	call := 0
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body := make([]byte, 0)
		if req.Body != nil {
			buf, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				t.Fatal(errRead)
			}
			body = buf
		}
		capturedBodies = append(capturedBodies, body)
		call++
		response := fmt.Sprintf(`{"id":"msg_%d","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`, call)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		header.Set("request-id", fmt.Sprintf("req_upstream_%d", call))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    req,
		}, nil
	})

	// Explicitly configure session-date-pin-days: 0 to verify KV mode ignores it
	// and persists the session date pin permanently.
	zero := 0
	cfg := &config.Config{
		Claude: config.ClaudeConfig{SessionDatePinDays: &zero},
	}
	authA := &cliproxyauth.Auth{
		ID:         "test-date-pin-bbolt-oauth-a",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-a", "cloak_mode": "always", "timezone": "UTC"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	authB := &cliproxyauth.Auth{
		ID:         "test-date-pin-bbolt-oauth-b",
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-oauth-key-b", "cloak_mode": "always", "timezone": "UTC"},
		Metadata: map[string]any{
			"account_uuid": "22222222-3333-4444-8555-666666666666",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d2",
			},
		},
	}

	exec1 := NewClaudeExecutor(cfg)
	payload := `{
		"model": "claude-opus-5",
		"system": [{"type": "text", "text": "You are an expert software engineer.", "cache_control": {"type": "ephemeral"}}],
		"messages": [{"role": "user", "content": "Say OK."}],
		"max_tokens": 100
	}`
	options := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"bbolt-restart-session-1"}},
	}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(payload)}

	// 1. Send request 1 on day 1 (2026-08-01).
	mockTime = time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	if _, err := exec1.Execute(ctx, authA, req, options); err != nil {
		t.Fatalf("request 1 failed: %v", err)
	}

	// 2. Simulate a full CPA restart: close and reopen local bbolt at the same
	// dbPath and wipe all in-memory continuity/date-pin state.
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() error = %v", errShutdown)
	}
	helps.ResetClaudeDiagnosticsForTest()
	if errReopen := kvstore.ConfigureLocal(true, dbPath); errReopen != nil {
		t.Fatalf("kvstore.ConfigureLocal(true, %q) reopen error = %v", dbPath, errReopen)
	}
	exec2 := NewClaudeExecutor(cfg)

	// 3. Advance mockTime to 2026-09-15 (45 days later, well past the 7-day
	// in-memory default and with session-date-pin-days: 0).
	mockTime = time.Date(2026, 9, 15, 14, 30, 0, 0, time.UTC)

	// 4. Send request 2 for the same session with a different credential.
	if _, err := exec2.Execute(ctx, authB, req, options); err != nil {
		t.Fatalf("request 2 after restart failed: %v", err)
	}
	if _, err := exec2.ExecuteStream(ctx, authB, req, options); err != nil {
		t.Fatalf("request 2b (stream) after restart failed: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("expected 3 captured bodies, got %d", len(capturedBodies))
	}

	msg0First := ojson.GetBytes(capturedBodies[0], "messages.0").Raw
	msg0AfterRestart := ojson.GetBytes(capturedBodies[1], "messages.0").Raw
	msg0AfterRestartStream := ojson.GetBytes(capturedBodies[2], "messages.0").Raw
	if msg0First != msg0AfterRestart {
		t.Fatalf("messages[0] changed across CPA restart:\nbefore: %s\nafter:  %s", msg0First, msg0AfterRestart)
	}
	if msg0First != msg0AfterRestartStream {
		t.Fatalf("messages[0] changed across CPA restart in stream:\nbefore: %s\nstream: %s", msg0First, msg0AfterRestartStream)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[1]); got != "2026-08-01" {
		t.Fatalf("session date after restart = %q, want anchored 2026-08-01", got)
	}

	// 5. Verify that a caller-supplied string-form currentDate reminder seeds the
	// permanent KV anchor, strips the duplicate string reminder while preserving
	// user text, and survives a restart + 45-day clock jump with session-date-pin-days: 0.
	callerOptions := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"X-Session-ID": []string{"bbolt-restart-caller-session-2"}},
	}
	callerDoc1 := ojson.NewDocString(`{"model":"claude-opus-5","messages":[{"role":"user","content":""}],"max_tokens":100}`)
	_ = callerDoc1.Set("messages.0.content", claudeCodeCurrentDateReminder("2026-07-20")+"Say OK.")
	mockTime = time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	if _, err := exec2.Execute(ctx, authA, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: callerDoc1.Bytes()}, callerOptions); err != nil {
		t.Fatalf("caller reminder request 1 failed: %v", err)
	}

	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() second error = %v", errShutdown)
	}
	helps.ResetClaudeDiagnosticsForTest()
	if errReopen := kvstore.ConfigureLocal(true, dbPath); errReopen != nil {
		t.Fatalf("kvstore.ConfigureLocal(true, %q) second reopen error = %v", dbPath, errReopen)
	}
	exec3 := NewClaudeExecutor(cfg)

	mockTime = time.Date(2026, 9, 15, 18, 0, 0, 0, time.UTC)
	callerDoc2 := ojson.NewDocString(`{"model":"claude-opus-5","messages":[{"role":"user","content":""}],"max_tokens":100}`)
	_ = callerDoc2.Set("messages.0.content", claudeCodeCurrentDateReminder("2026-09-15")+"Say OK.")
	if _, err := exec3.Execute(ctx, authB, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: callerDoc2.Bytes()}, callerOptions); err != nil {
		t.Fatalf("caller reminder request 2 after restart failed: %v", err)
	}

	if len(capturedBodies) != 5 {
		t.Fatalf("expected 5 captured bodies, got %d", len(capturedBodies))
	}
	callerMsg0Before := ojson.GetBytes(capturedBodies[3], "messages.0").Raw
	callerMsg0After := ojson.GetBytes(capturedBodies[4], "messages.0").Raw
	if callerMsg0Before != callerMsg0After {
		t.Fatalf("caller-seeded messages[0] changed across restart:\nbefore: %s\nafter:  %s", callerMsg0Before, callerMsg0After)
	}
	if got := extractClaudeCloakDate(t, capturedBodies[4]); got != "2026-07-20" {
		t.Fatalf("caller-seeded session date after restart = %q, want 2026-07-20", got)
	}
	if got := strings.Count(callerMsg0After, "Today's date is"); got != 1 {
		t.Fatalf("caller-seeded messages[0] has %d date reminders, want 1: %s", got, callerMsg0After)
	}
	if !strings.Contains(callerMsg0After, "Say OK.") {
		t.Fatalf("caller-seeded messages[0] lost user text 'Say OK.': %s", callerMsg0After)
	}
}

const unconfirmedClaudePreamble = "<system-reminder>\nAs you answer the user's questions, you can use the following context.\n</system-reminder>\n"

// unconfirmedClaudePayload builds a request from a caller that copies Claude
// Code's attribution block without being confirmed as Claude Code. Its first
// user message starts with a fixed preamble, like Claude Code's own.
func unconfirmedClaudePayload(cch, firstUser string, withReply bool) []byte {
	messages := `{"role": "user", "content": "` + strings.ReplaceAll(unconfirmedClaudePreamble, "\n", `\n`) + firstUser + `"}`
	if withReply {
		messages += `, {"role": "assistant", "content": [{"type": "text", "text": "Done."}]}, {"role": "user", "content": "Next."}`
	}
	return []byte(`{
		"model": "claude-opus-5",
		"system": [
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.280.abc; cc_entrypoint=cli; cch=` + cch + `;"},
			{"type": "text", "text": "You are an expert software engineer."}
		],
		"messages": [` + messages + `],
		"max_tokens": 100
	}`)
}

// sendUnconfirmedClaude sends payload through Execute as the downstream caller
// authenticated by callerAPIKey, with sessionUUID as X-Claude-Code-Session-Id
// when it is not empty, and returns the upstream body.
func sendUnconfirmedClaude(t *testing.T, exec *ClaudeExecutor, callerAPIKey, authID, sessionUUID string, payload []byte) []byte {
	t.Helper()
	var body []byte
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		buf, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		body = buf
		header := http.Header{"Content-Type": []string{"application/json"}, "Request-Id": []string{"req_upstream_1"}}
		response := `{"id":"msg_1","type":"message","model":"claude-opus-5","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":10,"output_tokens":2}}`
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(response)), Request: req}, nil
	})
	gin.SetMode(gin.TestMode)
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Set("userApiKey", callerAPIKey)
	ctx := context.WithValue(context.WithValue(context.Background(), "gin", ginCtx), "cliproxy.roundtripper", http.RoundTripper(transport))

	auth := &cliproxyauth.Auth{
		ID:         authID,
		Attributes: map[string]string{"api_key": "sk-ant-oat-test-" + authID, "cloak_mode": "always", "timezone": "UTC"},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	headers := http.Header{"User-Agent": []string{"external-agent/1.0"}}
	if sessionUUID != "" {
		headers.Set(helps.ClaudeCodeSessionHeader, sessionUUID)
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers}
	if _, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "claude-opus-5", Payload: payload}, opts); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	return body
}

func setUnconfirmedClaudeDatePinClock(t *testing.T) *time.Time {
	t.Helper()
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
	now := new(time.Time)
	claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time { return *now }
	t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })
	return now
}

// TestClaudeCloakedDatePinFollowsUnconfirmedSessionHeaderAcrossCCH covers
// issue #6963: an unconfirmed caller whose attribution block carries a new cch
// on every request keeps one date across local midnight when it sends
// X-Claude-Code-Session-Id, also after a switch to another credential.
func TestClaudeCloakedDatePinFollowsUnconfirmedSessionHeaderAcrossCCH(t *testing.T) {
	now := setUnconfirmedClaudeDatePinClock(t)
	exec := NewClaudeExecutor(&config.Config{})
	const session = "aaaaaaaa-1111-4111-8111-111111111111"

	*now = time.Date(2026, 10, 24, 23, 59, 30, 0, time.UTC)
	first := sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", session, unconfirmedClaudePayload("aaaa1", "Fix the bug.", false))
	if got := extractClaudeCloakDate(t, first); got != "2026-10-24" {
		t.Fatalf("before-midnight date = %q, want 2026-10-24", got)
	}
	*now = time.Date(2026, 10, 25, 0, 0, 30, 0, time.UTC)
	second := sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-2", session, unconfirmedClaudePayload("bbbb2", "Fix the bug.", true))
	if got := extractClaudeCloakDate(t, second); got != "2026-10-24" {
		t.Fatalf("after-midnight date = %q, want pinned 2026-10-24", got)
	}
	if a, b := ojson.GetBytes(first, "messages.0").Raw, ojson.GetBytes(second, "messages.0").Raw; a != b {
		t.Fatalf("messages[0] changed across midnight:\nfirst:  %s\nsecond: %s", a, b)
	}
}

// TestClaudeCloakedDatePinSessionHeaderIsolatedPerDownstreamCaller makes sure
// two downstream callers sending the same X-Claude-Code-Session-Id never share
// a pinned date, even with identical openings.
func TestClaudeCloakedDatePinSessionHeaderIsolatedPerDownstreamCaller(t *testing.T) {
	now := setUnconfirmedClaudeDatePinClock(t)
	exec := NewClaudeExecutor(&config.Config{})
	const session = "aaaaaaaa-1111-4111-8111-111111111111"
	payload := unconfirmedClaudePayload("aaaa1", "Fix the bug.", false)

	*now = time.Date(2026, 8, 1, 4, 0, 0, 0, time.UTC)
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", session, payload)); got != "2026-08-01" {
		t.Fatalf("caller A date = %q, want 2026-08-01", got)
	}
	*now = time.Date(2026, 8, 3, 4, 0, 0, 0, time.UTC)
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-b", "cred-2", session, payload)); got != "2026-08-03" {
		t.Fatalf("caller B date = %q, want 2026-08-03 (inherited caller A's pin)", got)
	}
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-2", session, unconfirmedClaudePayload("cccc3", "Fix the bug.", true))); got != "2026-08-01" {
		t.Fatalf("caller A date after caller B = %q, want pinned 2026-08-01", got)
	}
}

// TestClaudeCloakedDatePinNotInheritedAcrossSessionHeaders covers conversations
// of one caller whose first user messages share a fixed preamble: a new
// session must not inherit an older session's date, and its messages[0] must
// not change once the first assistant text joins the history.
func TestClaudeCloakedDatePinNotInheritedAcrossSessionHeaders(t *testing.T) {
	now := setUnconfirmedClaudeDatePinClock(t)
	exec := NewClaudeExecutor(&config.Config{})

	*now = time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC)
	sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", "aaaaaaaa-1111-4111-8111-111111111111", unconfirmedClaudePayload("aaaa1", "Fix the bug.", false))

	*now = time.Date(2026, 10, 3, 4, 0, 0, 0, time.UTC)
	const session = "bbbbbbbb-2222-4222-8222-222222222222"
	first := sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", session, unconfirmedClaudePayload("aaaa1", "Write the docs.", false))
	second := sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", session, unconfirmedClaudePayload("aaaa1", "Write the docs.", true))
	if got := extractClaudeCloakDate(t, first); got != "2026-10-03" {
		t.Fatalf("new session date = %q, want 2026-10-03 (inherited an older session's pin)", got)
	}
	if a, b := ojson.GetBytes(first, "messages.0").Raw, ojson.GetBytes(second, "messages.0").Raw; a != b {
		t.Fatalf("messages[0] changed after the first assistant text:\nfirst:  %s\nsecond: %s", a, b)
	}
}

// TestClaudeCloakedDatePinWithoutSessionHeaderUsesDerivedSession locks the
// behaviour for an unconfirmed caller without X-Claude-Code-Session-Id: the pin
// stays keyed on the derived cloaking session, so a stable opening keeps its
// date across local midnight.
func TestClaudeCloakedDatePinWithoutSessionHeaderUsesDerivedSession(t *testing.T) {
	now := setUnconfirmedClaudeDatePinClock(t)
	exec := NewClaudeExecutor(&config.Config{})
	payload := unconfirmedClaudePayload("aaaa1", "Fix the bug.", false)

	*now = time.Date(2026, 10, 24, 23, 59, 30, 0, time.UTC)
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", "", payload)); got != "2026-10-24" {
		t.Fatalf("before-midnight date = %q, want 2026-10-24", got)
	}
	*now = time.Date(2026, 10, 25, 0, 0, 30, 0, time.UTC)
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", "", payload)); got != "2026-10-24" {
		t.Fatalf("after-midnight date = %q, want pinned 2026-10-24", got)
	}
	if got := extractClaudeCloakDate(t, sendUnconfirmedClaude(t, exec, "downstream-key-a", "cred-1", "", unconfirmedClaudePayload("bbbb2", "Fix the bug.", false))); got != "2026-10-25" {
		t.Fatalf("new cch without session header date = %q, want 2026-10-25 (derived session changed)", got)
	}
}
