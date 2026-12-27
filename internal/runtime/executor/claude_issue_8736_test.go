package executor

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func assertRFC4122UUIDv4(t *testing.T, label, value string) {
	t.Helper()
	parsed, errParse := uuid.Parse(value)
	if errParse != nil {
		t.Fatalf("%s = %q: invalid UUID: %v", label, value, errParse)
	}
	if parsed.Version() != 4 {
		t.Errorf("%s = %q: UUID version = %d, want 4", label, value, parsed.Version())
	}
	if parsed.Variant() != uuid.RFC4122 {
		t.Errorf("%s = %q: UUID variant = %v, want RFC4122", label, value, parsed.Variant())
	}
}

func makeIssue8736OAuthAuth(id, token, accountUUID, deviceID string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: id,
		Attributes: map[string]string{
			"api_key":          token,
			"base_url":         "https://api.anthropic.com",
			"cloak_entrypoint": "sdk-cli",
		},
		Metadata: map[string]any{
			"account_uuid":                        accountUUID,
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{deviceID},
		},
	}
}

func TestClaudeIssue8736_CloakedSessionIDIsUUIDv4AndScopedPerCredential(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)

	var seenHeaders http.Header
	var seenBody []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenBody, _ = io.ReadAll(req.Body)
		seenHeaders = req.Header.Clone()
		if strings.Contains(req.URL.Path, "count_tokens") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"input_tokens":12}`)),
				Request:    req,
			}, nil
		}
		if ojson.GetBytes(seenBody, "stream").Bool() {
			sse := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	execCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := &config.Config{
		Claude: config.ClaudeConfig{
			Cloak: config.ClaudeCloakDefaults{
				Entrypoint: "sdk-cli",
			},
		},
	}
	executor := NewClaudeExecutor(cfg)

	authA := makeIssue8736OAuthAuth(
		"oauth-hesapA.json",
		"sk-ant-oat-hesapA",
		"11111111-1111-4111-8111-111111111111",
		strings.Repeat("a", 64),
	)
	authB := makeIssue8736OAuthAuth(
		"oauth-hesapB.json",
		"sk-ant-oat-hesapB",
		"22222222-2222-4222-8222-222222222222",
		strings.Repeat("b", 64),
	)

	sendExecute := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header, metadata map[string]any) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		_, errExec := executor.Execute(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
			Metadata:     metadata,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		rawUserID := ojson.GetBytes(seenBody, "metadata.user_id").String()
		bodySID := ojson.Get(rawUserID, "session_id").String()
		if headerSID == "" || headerSID != bodySID {
			t.Fatalf("session mismatch: header=%q body=%q", headerSID, bodySID)
		}
		return headerSID
	}

	sendStream := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		res, errStream := executor.ExecuteStream(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range res.Chunks {
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		rawUserID := ojson.GetBytes(seenBody, "metadata.user_id").String()
		bodySID := ojson.Get(rawUserID, "session_id").String()
		if headerSID == "" || headerSID != bodySID {
			t.Fatalf("stream session mismatch: header=%q body=%q", headerSID, bodySID)
		}
		return headerSID
	}

	sendCountTokens := func(auth *cliproxyauth.Auth, payload []byte, headers http.Header) string {
		t.Helper()
		seenHeaders = nil
		seenBody = nil
		_, errCount := executor.CountTokens(execCtx, auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatClaude,
			Headers:      headers,
		})
		if errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		headerSID := seenHeaders.Get("X-Claude-Code-Session-Id")
		if headerSID == "" {
			t.Fatal("count_tokens missing X-Claude-Code-Session-Id")
		}
		return headerSID
	}

	plainHeaders := http.Header{"User-Agent": {"curl/8.7.1"}}
	convXTurn1 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"}]}`)
	convXTurn2 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"},{"role":"assistant","content":"reply 1"},{"role":"user","content":"conversation X turn 2"}]}`)
	convXTurn3 := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation X turn 1"},{"role":"assistant","content":"reply 1"},{"role":"user","content":"conversation X turn 2"},{"role":"assistant","content":"reply 2"},{"role":"user","content":"conversation X turn 3"}]}`)
	convY := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"conversation Y"}]}`)
	convZFixedUser := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"metadata":{"user_id":"fixed-123"},"messages":[{"role":"user","content":"conversation Z"}]}`)
	derivedMeta := map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:conv-x-root"}

	// 1. Same conversation across credentials A and B must produce distinct RFC 4122 UUIDv4 values.
	sidATurn1 := sendExecute(authA, convXTurn1, plainHeaders, nil)
	sidBTurn1 := sendExecute(authB, convXTurn1, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convX turn1 authA", sidATurn1)
	assertRFC4122UUIDv4(t, "convX turn1 authB", sidBTurn1)
	if sidATurn1 == sidBTurn1 {
		t.Errorf("derived session_id is identical across credentials: authA=%q authB=%q", sidATurn1, sidBTurn1)
	}

	// 2. Multi-turn (including turn 1 -> turn 2 -> turn 3 without metadata), stream,
	// and count_tokens continuity must remain stable within each credential.
	sidATurn2 := sendExecute(authA, convXTurn2, plainHeaders, nil)
	sidBTurn2 := sendExecute(authB, convXTurn2, plainHeaders, nil)
	sidATurn3 := sendExecute(authA, convXTurn3, plainHeaders, nil)
	if sidATurn2 != sidATurn1 {
		t.Errorf("authA session_id drifted between turn 1 and turn 2 without metadata: turn1=%q turn2=%q", sidATurn1, sidATurn2)
	}
	if sidBTurn2 != sidBTurn1 {
		t.Errorf("authB session_id drifted between turn 1 and turn 2 without metadata: turn1=%q turn2=%q", sidBTurn1, sidBTurn2)
	}
	if sidATurn3 != sidATurn1 {
		t.Errorf("authA session_id drifted across multi-turn history: turn1=%q turn3=%q", sidATurn1, sidATurn3)
	}
	sidADerived1 := sendExecute(authA, convXTurn1, plainHeaders, derivedMeta)
	sidADerived2 := sendExecute(authA, convXTurn2, plainHeaders, derivedMeta)
	sidBDerived1 := sendExecute(authB, convXTurn1, plainHeaders, derivedMeta)
	sidBDerived2 := sendExecute(authB, convXTurn2, plainHeaders, derivedMeta)
	assertRFC4122UUIDv4(t, "derived convX authA", sidADerived1)
	assertRFC4122UUIDv4(t, "derived convX authB", sidBDerived1)
	if sidADerived2 != sidADerived1 {
		t.Errorf("authA derived session_id drifted across turns: turn1=%q turn2=%q", sidADerived1, sidADerived2)
	}
	if sidBDerived2 != sidBDerived1 {
		t.Errorf("authB derived session_id drifted across turns: turn1=%q turn2=%q", sidBDerived1, sidBDerived2)
	}
	if sidADerived1 == sidBDerived1 {
		t.Errorf("derived-meta session_id is identical across credentials: authA=%q authB=%q", sidADerived1, sidBDerived1)
	}
	sidAStream := sendStream(authA, convXTurn1, plainHeaders)
	sidBStream := sendStream(authB, convXTurn1, plainHeaders)
	if sidAStream != sidATurn1 {
		t.Errorf("authA stream session_id = %q, want %q", sidAStream, sidATurn1)
	}
	if sidBStream != sidBTurn1 {
		t.Errorf("authB stream session_id = %q, want %q", sidBStream, sidBTurn1)
	}
	sidACount := sendCountTokens(authA, convXTurn1, plainHeaders)
	sidBCount := sendCountTokens(authB, convXTurn1, plainHeaders)
	if sidACount != sidATurn1 {
		t.Errorf("authA count_tokens session_id = %q, want %q", sidACount, sidATurn1)
	}
	if sidBCount != sidBTurn1 {
		t.Errorf("authB count_tokens session_id = %q, want %q", sidBCount, sidBTurn1)
	}

	// 3. Different conversation on the same credential produces a different UUIDv4.
	sidAConvY := sendExecute(authA, convY, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convY authA", sidAConvY)
	if sidAConvY == sidATurn1 {
		t.Errorf("different conversations collided on authA: convX=%q convY=%q", sidATurn1, sidAConvY)
	}

	// 4. Caller-supplied metadata.user_id on unconfirmed caller still yields per-credential UUIDv4.
	sidAConvZ := sendExecute(authA, convZFixedUser, plainHeaders, nil)
	sidBConvZ := sendExecute(authB, convZFixedUser, plainHeaders, nil)
	assertRFC4122UUIDv4(t, "convZ authA", sidAConvZ)
	assertRFC4122UUIDv4(t, "convZ authB", sidBConvZ)
	if sidAConvZ == sidBConvZ {
		t.Errorf("convZ session_id is identical across credentials: authA=%q authB=%q", sidAConvZ, sidBConvZ)
	}

	// 5. Unconfirmed caller passing an explicit UUID via X-Session-ID must also be scoped per credential as UUIDv4.
	uuidSessionHeaders := http.Header{
		"User-Agent":   {"curl/8.7.1"},
		"X-Session-ID": {"e4bf5289-31a2-55e5-8111-aaaaaaaaaaaa"},
	}
	sidAUUIDHeader := sendExecute(authA, convXTurn1, uuidSessionHeaders, nil)
	sidBUUIDHeader := sendExecute(authB, convXTurn1, uuidSessionHeaders, nil)
	assertRFC4122UUIDv4(t, "uuid header authA", sidAUUIDHeader)
	assertRFC4122UUIDv4(t, "uuid header authB", sidBUUIDHeader)
	if sidAUUIDHeader == sidBUUIDHeader {
		t.Errorf("explicit X-Session-ID UUID produced identical session_id across credentials: authA=%q authB=%q", sidAUUIDHeader, sidBUUIDHeader)
	}
}

func TestClaudeIssue8736_PreUpgradeDatePinKVKeyRemainsReadableAcrossCredentials(t *testing.T) {
	homekv.ClearCurrent()
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("kvstore.ShutdownLocal() setup error = %v", errShutdown)
	}
	helps.ResetClaudeDiagnosticsForTest()

	dbPath := filepath.Join(t.TempDir(), "kv.db")
	t.Cleanup(func() {
		homekv.ClearCurrent()
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Errorf("kvstore.ShutdownLocal() cleanup error = %v", errShutdown)
		}
		helps.ResetClaudeDiagnosticsForTest()
	})
	if errCfg := kvstore.ConfigureLocal(true, dbPath); errCfg != nil {
		t.Fatalf("kvstore.ConfigureLocal() error = %v", errCfg)
	}

	// Seed the exact legacy KV entry written before this fix (SHA-1 UUIDv5 over
	// "cli-proxy-api\x00claude\x00agent-conversation\x00header:<session>").
	const incomingSession = "legacy-upgrade-date-pin-session"
	legacySessionID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00header:"+incomingSession)).String()
	legacyKVKey := "cpa:claude:session-date-pin:" + helps.ClaudeSessionDatePinKey(legacySessionID)
	kvClient, kvActive, errKV := homekv.CurrentKVClient()
	if errKV != nil || !kvActive || kvClient == nil {
		t.Fatalf("CurrentKVClient() = (%v, %v, %v), want active local KV client", kvClient, kvActive, errKV)
	}
	if written, errSet := kvClient.KVSetNX(context.Background(), legacyKVKey, []byte("2026-08-01"), 0); errSet != nil || !written {
		t.Fatalf("seed legacy date pin KV failed: written=%v err=%v", written, errSet)
	}

	var mockTime time.Time
	claudeCodeCurrentTimeFunc = func(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
		return mockTime
	}
	t.Cleanup(func() {
		claudeCodeCurrentTimeFunc = nil
	})
	mockTime = time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC)

	var capturedBodies [][]byte
	var capturedSessions []string
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		capturedBodies = append(capturedBodies, body)
		capturedSessions = append(capturedSessions, req.Header.Get("X-Claude-Code-Session-Id"))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_legacy_pin","type":"message","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
			Request:    req,
		}, nil
	})

	authA := makeIssue8736OAuthAuth("oauth-pin-a.json", "sk-ant-oat-pin-a", "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64))
	authA.Attributes["timezone"] = "UTC"
	authB := makeIssue8736OAuthAuth("oauth-pin-b.json", "sk-ant-oat-pin-b", "22222222-2222-4222-8222-222222222222", strings.Repeat("b", 64))
	authB.Attributes["timezone"] = "UTC"

	executor := NewClaudeExecutor(&config.Config{})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	payload := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"continue pre-upgrade conversation"}]}`)
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers: http.Header{
			"User-Agent":   {"curl/8.7.1"},
			"X-Session-ID": {incomingSession},
		},
	}
	if _, errExecA := executor.Execute(ctx, authA, cliproxyexecutor.Request{Model: "claude-sonnet-5-5", Payload: payload}, opts); errExecA != nil {
		t.Fatalf("Execute(authA) error = %v", errExecA)
	}
	if _, errExecB := executor.Execute(ctx, authB, cliproxyexecutor.Request{Model: "claude-sonnet-5-5", Payload: payload}, opts); errExecB != nil {
		t.Fatalf("Execute(authB) error = %v", errExecB)
	}

	if len(capturedBodies) != 2 || len(capturedSessions) != 2 {
		t.Fatalf("captured %d bodies / %d sessions, want 2", len(capturedBodies), len(capturedSessions))
	}
	if gotA := extractClaudeCloakDate(t, capturedBodies[0]); gotA != "2026-08-01" {
		t.Fatalf("authA date = %q, want pre-upgrade pinned 2026-08-01", gotA)
	}
	if gotB := extractClaudeCloakDate(t, capturedBodies[1]); gotB != "2026-08-01" {
		t.Fatalf("authB date = %q, want pre-upgrade pinned 2026-08-01", gotB)
	}
	assertRFC4122UUIDv4(t, "pre-upgrade pin authA session", capturedSessions[0])
	assertRFC4122UUIDv4(t, "pre-upgrade pin authB session", capturedSessions[1])
	if capturedSessions[0] == capturedSessions[1] {
		t.Fatalf("outbound session_id collided across credentials: %q", capturedSessions[0])
	}

	// Also verify a pre-upgrade multi-turn conversation with no explicit header or
	// derived metadata whose legacy KV pin was stored under ExtractSessionID's fullHash.
	noMetaTurn2Payload := []byte(`{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[{"role":"user","content":"pre-upgrade no-meta turn 1"},{"role":"assistant","content":"pre-upgrade assistant reply"},{"role":"user","content":"pre-upgrade no-meta turn 2"}]}`)
	legacyFullHashIdentity := cliproxyauth.ExtractSessionID(nil, noMetaTurn2Payload, nil)
	legacyFullHashSessionID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00"+legacyFullHashIdentity)).String()
	legacyFullHashKVKey := "cpa:claude:session-date-pin:" + helps.ClaudeSessionDatePinKey(legacyFullHashSessionID)
	if written, errSet := kvClient.KVSetNX(context.Background(), legacyFullHashKVKey, []byte("2026-07-15"), 0); errSet != nil || !written {
		t.Fatalf("seed legacy fullHash date pin KV failed: written=%v err=%v", written, errSet)
	}
	noMetaOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatClaude,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
	}
	if _, errExecA := executor.Execute(ctx, authA, cliproxyexecutor.Request{Model: "claude-sonnet-5-5", Payload: noMetaTurn2Payload}, noMetaOpts); errExecA != nil {
		t.Fatalf("Execute(authA, noMetaTurn2) error = %v", errExecA)
	}
	if _, errExecB := executor.Execute(ctx, authB, cliproxyexecutor.Request{Model: "claude-sonnet-5-5", Payload: noMetaTurn2Payload}, noMetaOpts); errExecB != nil {
		t.Fatalf("Execute(authB, noMetaTurn2) error = %v", errExecB)
	}
	if len(capturedBodies) != 4 || len(capturedSessions) != 4 {
		t.Fatalf("captured %d bodies / %d sessions, want 4", len(capturedBodies), len(capturedSessions))
	}
	if gotA := extractClaudeCloakDate(t, capturedBodies[2]); gotA != "2026-07-15" {
		t.Fatalf("authA no-meta turn2 date = %q, want pre-upgrade fullHash pinned 2026-07-15", gotA)
	}
	if gotB := extractClaudeCloakDate(t, capturedBodies[3]); gotB != "2026-07-15" {
		t.Fatalf("authB no-meta turn2 date = %q, want pre-upgrade fullHash pinned 2026-07-15", gotB)
	}
	assertRFC4122UUIDv4(t, "no-meta turn2 authA session", capturedSessions[2])
	assertRFC4122UUIDv4(t, "no-meta turn2 authB session", capturedSessions[3])
	if capturedSessions[2] == capturedSessions[3] {
		t.Fatalf("no-meta turn2 outbound session_id collided across credentials: %q", capturedSessions[2])
	}
}
