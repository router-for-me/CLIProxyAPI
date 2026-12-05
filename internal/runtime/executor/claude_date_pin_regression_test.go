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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeDatePinDoesNotShareImplicitSession(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := kvstore.ShutdownLocal(); err != nil {
			t.Error(err)
		}
		helps.ResetClaudeDiagnosticsForTest()
	})
	now := time.Date(2026, 11, 6, 23, 59, 0, 0, time.UTC)
	claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time { return now }
	t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })
	days := 30
	cfg := &config.Config{Claude: config.ClaudeConfig{SessionDatePinDays: &days}}
	auth := &cliproxyauth.Auth{ID: "date-pin-collision", Metadata: map[string]any{"cloak_mode": "always"}}
	payload := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start the task."}]}`)
	turnTwo := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start the task."},{"role":"assistant","content":"Ready."},{"role":"user","content":"Continue."}]}`)
	legacyIdentity, rootIdentity := cliproxyauth.ExtractSessionIDs(nil, turnTwo, nil)
	if !strings.HasPrefix(legacyIdentity, "msg:") || legacyIdentity == rootIdentity {
		t.Fatalf("want distinct legacy turn-two and root hashes, got %q and %q", legacyIdentity, rootIdentity)
	}

	send := func(headers http.Header, payload []byte, confirmed bool) []byte {
		t.Helper()
		ctx := helps.WithIncomingHeaders(context.Background(), headers)
		out, _, err := applyCloaking(ctx, cfg, auth, payload, "sk-ant-oat-test", confirmed, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := extractClaudeCloakDate(t, send(nil, payload, false)); got != "2026-11-06" {
		t.Fatalf("first request date = %q", got)
	}
	now = now.Add(2 * time.Minute)
	if got := extractClaudeCloakDate(t, send(nil, turnTwo, false)); got != "2026-11-06" {
		t.Errorf("active session lost its date across midnight: %q", got)
	}

	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active {
		t.Fatalf("local KV active = %t, error = %v", active, errClient)
	}
	for _, identity := range []string{rootIdentity, legacyIdentity} {
		legacyID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00"+identity))
		key := "cpa:claude:session-date-pin:" + helps.ClaudeSessionDatePinKey(legacyID.String())
		if written, err := client.KVSetNX(context.Background(), key, []byte("2026-11-06"), 0); err != nil || !written {
			t.Fatalf("seed legacy hash pin: written = %t, error = %v", written, err)
		}
	}
	helps.ExpireClaudeDiagnosticsForTest(true, nil)
	if got := extractClaudeCloakDate(t, send(nil, payload, false)); got != "2026-11-07" {
		t.Errorf("fresh session with identical opening inherited date %q", got)
	}
	if got := extractClaudeCloakDate(t, send(nil, turnTwo, false)); got != "2026-11-07" {
		t.Errorf("fresh session with identical history inherited date %q on turn two", got)
	}
	headers := http.Header{"X-Session-Id": {"explicit-date-pin-session"}}
	send(headers, payload, false)
	doc := ojson.NewDoc(payload)
	reminder := claudeCodeCurrentDateReminder("2026-11-08") + "Additional caller context."
	if err := doc.Set("messages.0.content", []map[string]string{
		{"type": "text", "text": reminder},
		{"type": "text", "text": "Start the task."},
	}); err != nil {
		t.Fatal(err)
	}
	out := send(headers, doc.Bytes(), false)
	if got := ojson.GetBytes(out, "messages.0.content.0.text").String(); got != reminder {
		t.Errorf("existing pin rewrote caller reminder to %q", got)
	}
	out = send(headers, doc.Bytes(), true)
	if got := ojson.GetBytes(out, "messages.0").Raw; got != doc.Get("messages.0").Raw {
		t.Errorf("confirmed native caller message changed to %s", got)
	}
}

func TestClaudeDatePinDoesNotPersistImplicitIdentities(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
		helps.ResetClaudeDiagnosticsForTest()
	})
	ctx := context.Background()
	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active {
		t.Fatalf("local KV active = %t, error = %v", active, errClient)
	}
	auth := &cliproxyauth.Auth{ID: "date-pin-implicit", Metadata: map[string]any{"cloak_mode": "always"}}
	for _, payload := range []string{
		`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start."}]}`,
		`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start."},{"role":"assistant","content":"Ready."},{"role":"user","content":"Continue."}]}`,
		`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start."}],"prompt_cache_key":"shared-prefix"}`,
	} {
		raw := []byte(payload)
		if _, _, errCloak := applyCloaking(ctx, nil, auth, raw, "sk-ant-oat-test", false, false); errCloak != nil {
			t.Fatal(errCloak)
		}
		identity := cliproxyauth.ExtractSessionID(nil, raw, nil)
		legacyID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00"+identity))
		key := "cpa:claude:session-date-pin:" + helps.ClaudeSessionDatePinKey(legacyID.String())
		if _, found, errGet := client.KVGet(ctx, key); found || errGet != nil {
			t.Errorf("implicit identity %q persisted a date pin: found = %t, error = %v", identity, found, errGet)
		}
	}
}

func TestClaudeDatePinSurvivesFirstAssistantText(t *testing.T) {
	// Compatibility traffic can carry a native session UUID during a tool-only
	// turn, before it satisfies the upstream native fingerprint checks.
	const sessionID = "10000000-0000-4000-8000-000000000001"
	const toolOnly = `{"model":"claude-opus-5","messages":[
		{"role":"user","content":"Start the task."},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"data"}]}
	]}`
	for _, test := range []struct {
		name            string
		header          string
		userID          string
		rotateRequestID bool
		retentionDays   int
	}{
		{name: "valid header", header: sessionID, retentionDays: 30},
		{name: "malformed header", header: "invalid-uuid", userID: `{"session_id":"` + sessionID + `"}`, retentionDays: 30},
		{name: "rotating request ID with one-hour retention", header: sessionID, rotateRequestID: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
			now := time.Date(2026, 11, 7, 23, 59, 0, 0, time.UTC)
			claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time { return now }
			t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })
			days := test.retentionDays
			cfg := &config.Config{Claude: config.ClaudeConfig{SessionDatePinDays: &days}}
			auth := &cliproxyauth.Auth{ID: "date-pin-assistant-text", Metadata: map[string]any{"cloak_mode": "always"}}
			headers := http.Header{"X-Claude-Code-Session-Id": {test.header}}
			if test.rotateRequestID {
				headers.Set("X-Client-Request-Id", "request-one")
			}
			ctx := helps.WithIncomingHeaders(context.Background(), headers)
			textTurn := ojson.NewDocString(toolOnly)
			if test.userID != "" {
				if err := textTurn.Set("metadata.user_id", test.userID); err != nil {
					t.Fatal(err)
				}
			}
			firstPayload := textTurn.Bytes()
			if err := textTurn.Set("messages.3", map[string]string{"role": "assistant", "content": "Here is the result."}); err != nil {
				t.Fatal(err)
			}
			if err := textTurn.Set("messages.4", map[string]string{"role": "user", "content": "Continue."}); err != nil {
				t.Fatal(err)
			}
			secondPayload := textTurn.Bytes()
			if helps.DetectClaudeCodeRequest(headers, firstPayload, false).Confirmed {
				t.Fatal("fixture unexpectedly satisfies the native fingerprint checks")
			}
			first, _, err := applyCloaking(ctx, cfg, auth, firstPayload, "sk-ant-oat-test", false, false)
			if err != nil {
				t.Fatal(err)
			}
			now = now.Add(2 * time.Minute)
			nextHeaders := headers.Clone()
			if test.rotateRequestID {
				nextHeaders.Set("X-Client-Request-Id", "request-two")
			}
			second, _, err := applyCloaking(helps.WithIncomingHeaders(context.Background(), nextHeaders), cfg, auth, secondPayload, "sk-ant-oat-test", false, false)
			if err != nil {
				t.Fatal(err)
			}
			if before, after := ojson.GetBytes(first, "messages.0").Raw, ojson.GetBytes(second, "messages.0").Raw; before != after {
				t.Errorf("first assistant text changed the cached prefix across midnight:\n%s\n%s", before, after)
			}
			other := http.Header{"X-Claude-Code-Session-Id": {"10000000-0000-4000-8000-000000000002"}}
			other.Set("X-Client-Request-Id", "request-three")
			fresh, _, err := applyCloaking(helps.WithIncomingHeaders(context.Background(), other), cfg, auth, firstPayload, "sk-ant-oat-test", false, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := extractClaudeCloakDate(t, fresh); got != "2026-11-08" {
				t.Errorf("date pin crossed explicit sessions: %q", got)
			}
			beforeID := helps.ClaudeAgentSessionUUIDForRequest(headers, firstPayload, nil, false)
			afterID := helps.ClaudeAgentSessionUUIDForRequest(nextHeaders, secondPayload, nil, false)
			if beforeID != afterID || beforeID == sessionID {
				t.Errorf("compatible session UUIDs must be stable and proxy-owned: %q, %q", beforeID, afterID)
			}
		})
	}
}

func TestClaudeDatePinClientRequestIDPrecedence(t *testing.T) {
	const claudeSessionID = "10000000-0000-4000-8000-000000000001"
	for _, test := range []struct {
		name        string
		sessionID   string
		nextRequest string
		executionID string
	}{
		{name: "Claude session with rotating request ID", sessionID: claudeSessionID, nextRequest: "request-two"},
		{name: "standalone Pi request ID", nextRequest: "request-one"},
		{name: "Pi request ID preserves existing KV pin with execution metadata", nextRequest: "request-one", executionID: "execution-session"},
	} {
		t.Run(test.name, func(t *testing.T) {
			helps.ResetClaudeDiagnosticsForTest()
			t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
			now := time.Date(2026, 11, 7, 23, 59, 0, 0, time.UTC)
			claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time { return now }
			t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })
			var metadata map[string]any
			if test.executionID != "" {
				metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: test.executionID}
				if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := kvstore.ShutdownLocal(); err != nil {
						t.Error(err)
					}
				})
				client, active, err := kvstore.CurrentKVClient()
				if err != nil || !active {
					t.Fatalf("local KV active = %t, error = %v", active, err)
				}
				legacyID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00clientreq:request-one"))
				key := "cpa:claude:session-date-pin:" + helps.ClaudeSessionDatePinKey(legacyID.String())
				if written, err := client.KVSetNX(context.Background(), key, []byte("2026-11-07"), 0); err != nil || !written {
					t.Fatalf("seed existing Pi pin: written = %t, error = %v", written, err)
				}
				now = now.Add(2 * time.Minute)
			}

			var upstreamUUID, upstreamDate string
			transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				upstreamUUID = req.Header.Get("X-Claude-Code-Session-Id")
				upstreamDate = extractClaudeCloakDate(t, body)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}]}`)),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			executor := NewClaudeExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID: "date-pin-client-request",
				Attributes: map[string]string{
					"api_key":             "test-api-key",
					"cloak_mode":          "always",
					"fingerprint_profile": "claude-code-cli",
				},
			}
			payload := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"Start the task."}]}`)
			send := func(requestID string) string {
				t.Helper()
				headers := http.Header{}
				headers.Set("X-Client-Request-Id", requestID)
				if test.sessionID != "" {
					headers.Set("X-Claude-Code-Session-Id", test.sessionID)
				}
				if helps.DetectClaudeCodeRequest(headers, payload, false).Confirmed {
					t.Fatal("fixture unexpectedly satisfies the native fingerprint checks")
				}
				_, err := executor.Execute(ctx, auth,
					cliproxyexecutor.Request{Model: "claude-opus-5", Payload: payload},
					cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers, Metadata: metadata},
				)
				if err != nil {
					t.Fatal(err)
				}
				if upstreamDate != "2026-11-07" {
					t.Errorf("upstream date = %q, want pinned 2026-11-07", upstreamDate)
				}
				return upstreamUUID
			}
			firstUUID := send("request-one")
			now = now.Add(2 * time.Minute)
			secondUUID := send(test.nextRequest)
			if firstUUID == "" || firstUUID == claudeSessionID || firstUUID != secondUUID {
				t.Errorf("upstream UUIDs = %q and %q, want the same proxy-derived UUID", firstUUID, secondUUID)
			}
		})
	}
}

func TestClaudeDatePinUsesResponsesConversationWithPromptCacheKey(t *testing.T) {
	helps.ResetClaudeDiagnosticsForTest()
	t.Cleanup(helps.ResetClaudeDiagnosticsForTest)
	now := time.Date(2026, 11, 7, 23, 59, 0, 0, time.UTC)
	claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time { return now }
	t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })

	var upstreamBody []byte
	transport := datePinRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		upstreamBody = body
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"msg_test","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}]}`)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID: "responses-date-pin",
		Attributes: map[string]string{
			"api_key":    "sk-ant-oat-test",
			"cloak_mode": "always",
		},
		Metadata: map[string]any{
			"account_uuid": "11111111-2222-4333-8444-555555555555",
			claudeauth.ClaudeDeviceIDsMetadataKey: []string{
				"00000000000000000000000000000000000000000000000000000000000000d1",
			},
		},
	}
	send := func(conversationID string) string {
		t.Helper()
		payload := ojson.NewDocString(`{"model":"claude-opus-5","input":"Start the task.","prompt_cache_key":"shared-prefix","conversation":{}}`)
		if err := payload.Set("conversation.id", conversationID); err != nil {
			t.Fatal(err)
		}
		raw := payload.Bytes()
		if got := cliproxyauth.ExtractSessionID(nil, raw, nil); got != "pck:shared-prefix" {
			t.Fatalf("affinity identity = %q, want pck:shared-prefix", got)
		}
		_, err := executor.Execute(ctx, auth,
			cliproxyexecutor.Request{Model: "claude-opus-5", Payload: raw},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatClaude, OriginalRequest: raw},
		)
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		return extractClaudeCloakDate(t, upstreamBody)
	}

	if got := send("conversation-one"); got != "2026-11-07" {
		t.Fatalf("first conversation date = %q, want 2026-11-07", got)
	}
	now = now.Add(2 * time.Minute)
	if got := send("conversation-one"); got != "2026-11-07" {
		t.Errorf("resumed conversation date = %q, want 2026-11-07", got)
	}
	if got := send("conversation-two"); got != "2026-11-08" {
		t.Errorf("new conversation date with the same cache key = %q, want 2026-11-08", got)
	}
}

func TestClaudeDateReminderBillingFingerprintMatchesAcrossContentForms(t *testing.T) {
	reminder := claudeCodeCurrentDateReminder("2026-11-07")
	newPayload := func(content any) *ojson.Doc {
		t.Helper()
		doc := ojson.NewDocString(`{"model":"claude-opus-5","messages":[{"role":"user","content":""}]}`)
		if errSet := doc.Set("messages.0.content", content); errSet != nil {
			t.Fatal(errSet)
		}
		return doc
	}
	for _, test := range []struct {
		name   string
		prefix string
	}{
		{name: "plain prompt"},
		{name: "leading newline", prefix: "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			userText := test.prefix + "Explain how the prefix cache works."
			stringDoc := newPayload(reminder + userText)
			blockDoc := newPayload([]map[string]string{
				{"type": "text", "text": reminder},
				{"type": "text", "text": userText},
			})
			ctx := context.Background()
			stringPayload, blockPayload := stringDoc.Bytes(), blockDoc.Bytes()
			if got, want := claudeCCHFallbackBillingHeader(ctx, nil, stringPayload, "cli"), claudeCCHFallbackBillingHeader(ctx, nil, blockPayload, "cli"); got != want {
				t.Errorf("byte payload billing headers differ:\nstring: %s\nblocks: %s", got, want)
			}
			if got, want := claudeCCHFallbackBillingHeaderDoc(ctx, nil, nil, stringDoc, "cli"), claudeCCHFallbackBillingHeaderDoc(ctx, nil, nil, blockDoc, "cli"); got != want {
				t.Errorf("document billing headers differ:\nstring: %s\nblocks: %s", got, want)
			}
			if got := stringDoc.Get("messages.0.content").String(); got != reminder+userText {
				t.Errorf("billing fingerprint changed the caller's string content to %q", got)
			}
			if got := blockDoc.Get("messages.0.content.1.text").String(); got != userText {
				t.Errorf("billing fingerprint changed the caller's text block to %q", got)
			}
		})
	}
}
