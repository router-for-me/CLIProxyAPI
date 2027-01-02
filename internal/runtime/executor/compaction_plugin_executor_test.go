package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestClaudeExecutor_CompactionPluginPromptOverrideSealAndReplay(t *testing.T) {
	var seen []byte
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read body: %v", errRead)
		}
		seen = append([]byte(nil), body...)
		if ojson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":15,"output_tokens":0}}}`,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Continuing after replay."}}`,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"Plugin-prompted summary."}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":20}}`))
	}))
	defer server.Close()

	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	customPrompt := `Summarize file edits and "exact" test failures.`
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			if req.Alt != "responses/compact" || req.Provider != "claude" {
				t.Errorf("unexpected Compact req: %+v", req)
			}
			return cliproxyexecutor.CompactionHookResponse{
				Handled:       true,
				SummaryPrompt: customPrompt,
				Headers:       http.Header{"X-Compaction-Mode": []string{"override"}},
			}
		},
		Seal: func(_ context.Context, req cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
			if req.Summary != "Plugin-prompted summary." {
				t.Errorf("Seal summary = %q, want Plugin-prompted summary.", req.Summary)
			}
			return cliproxyexecutor.CompactionSealHookResponse{
				Handled:          true,
				EncryptedContent: "plugin-sealed-v1:claude-1",
				ItemID:           "cmp_plugin_claude_1",
				ResponseID:       "resp_plugin_claude_1",
			}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == "plugin-sealed-v1:claude-1" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "Recovered plugin summary for Claude replay.",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}

	payload := []byte(`{"model":"claude-haiku-4-5-20251001","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix bug in app.go"}]}]}`)
	resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstreamCalls = %d, want 1", upstreamCalls.Load())
	}
	if !strings.Contains(string(seen), "Summarize file edits") || strings.Contains(string(seen), helps.DefaultCompactionSummaryPrompt) {
		t.Fatalf("upstream request did not use overridden summary prompt: %s", string(seen))
	}
	if gotID := ojson.GetBytesNoCopy(resp.Payload, "id").String(); gotID != "resp_plugin_claude_1" {
		t.Fatalf("response id = %q, want resp_plugin_claude_1", gotID)
	}
	if gotItemID := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String(); gotItemID != "cmp_plugin_claude_1" {
		t.Fatalf("item id = %q, want cmp_plugin_claude_1", gotItemID)
	}
	if gotCapsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String(); gotCapsule != "plugin-sealed-v1:claude-1" {
		t.Fatalf("encrypted_content = %q, want plugin-sealed-v1:claude-1", gotCapsule)
	}
	if resp.Headers.Get("X-Compaction-Mode") != "override" {
		t.Fatalf("X-Compaction-Mode header = %q, want override", resp.Headers.Get("X-Compaction-Mode"))
	}

	// Follow-up turn replaying the plugin capsule must expand it before calling Claude upstream.
	replayPayload := []byte(`{"model":"claude-haiku-4-5-20251001","input":[{"type":"compaction","id":"cmp_plugin_claude_1","encrypted_content":"plugin-sealed-v1:claude-1"},{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue"}]}]}`)
	_, errReplay := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: replayPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: replayPayload,
		CompactionHooks: hooks,
	})
	if errReplay != nil {
		t.Fatalf("replay Execute() error = %v", errReplay)
	}
	if !strings.Contains(string(seen), "Recovered plugin summary for Claude replay.") {
		t.Fatalf("replay upstream payload did not contain expanded plugin summary: %s", string(seen))
	}
}

func TestClaudeExecutor_CompactionPluginFullTakeoverAndReject(t *testing.T) {
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":true,"input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)

	// Stream takeover bypasses upstream completely and preserves custom IDs in SSE frames.
	takeoverHooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			if !req.Stream {
				t.Errorf("req.Stream = false, want true")
			}
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: "plugin-takeover:stream-1",
				ItemID:           "cmp_takeover_stream_1",
				ResponseID:       "resp_takeover_stream_1",
				Headers:          http.Header{"X-Takeover": []string{"yes"}},
				Usage:            &cliproxyexecutor.CompactionUsage{InputTokens: 80, OutputTokens: 20, TotalTokens: 100},
			}
		},
	}
	streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: takeoverHooks,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var buf bytes.Buffer
	for ch := range streamRes.Chunks {
		if ch.Err != nil {
			t.Fatalf("stream chunk error = %v", ch.Err)
		}
		buf.Write(ch.Payload)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstreamCalls = %d, want 0 for full plugin takeover", upstreamCalls.Load())
	}
	if streamRes.Headers.Get("X-Takeover") != "yes" {
		t.Fatalf("X-Takeover header = %q, want yes", streamRes.Headers.Get("X-Takeover"))
	}
	if !strings.Contains(buf.String(), "cmp_takeover_stream_1") || !strings.Contains(buf.String(), "resp_takeover_stream_1") || !strings.Contains(buf.String(), "plugin-takeover:stream-1") {
		t.Fatalf("stream output missing plugin IDs/capsule: %s", buf.String())
	}

	// Explicit rejection returns request-scoped + request-stop error without touching upstream.
	rejectHooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				Reject:           true,
				RejectStatusCode: http.StatusUnprocessableEntity,
				RejectMessage:    "policy denied compaction",
			}
		},
	}
	_, errReject := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: rejectHooks,
	})
	if errReject == nil {
		t.Fatal("Execute(reject) error = nil, want rejection error")
	}
	var hookErr *helps.CompactionHookError
	if !errors.As(errReject, &hookErr) || hookErr.StatusCode() != http.StatusUnprocessableEntity || !hookErr.IsRequestScoped() || !hookErr.IsRequestStop() {
		t.Fatalf("errReject = %T (%v), want 422 *helps.CompactionHookError", errReject, errReject)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstreamCalls = %d, want 0 after rejection", upstreamCalls.Load())
	}
}

func TestCodexExecutor_NativeCompactPassthroughUntouchedAndCompatPluginTakeover(t *testing.T) {
	var seenPath string
	var seenBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		seenBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_native_1","object":"response.compaction","output":[{"type":"compaction","id":"cmp_native_1","encrypted_content":"openai-native-capsule"}]}`))
	}))
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{
		CodexKey: []config.CodexKey{{
			APIKey:  "codex-key",
			BaseURL: server.URL,
			Models:  []config.CodexModel{{Name: "deepseek-v4.1-flash", IsCompat: true}},
		}},
	})
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "codex-key",
			"base_url": server.URL,
		},
	}

	compactHookCalled := false
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			compactHookCalled = true
			return cliproxyexecutor.CompactionHookResponse{
				Handled:          true,
				EncryptedContent: "plugin-compat-capsule",
				ItemID:           "cmp_compat_plugin_1",
			}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == "plugin-compat-capsule" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "Plugin summary carried into native Codex compact",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}

	// 1. Native /responses/compact passthrough MUST NOT invoke plugin Compact hook,
	//    MUST still forward to /responses/compact, MUST expand plugin capsules,
	//    and MUST preserve unrecognized native OpenAI capsules intact.
	nativePayload := []byte(`{"model":"gpt-5.4","input":[{"type":"compaction","id":"cmp_compat_plugin_1","encrypted_content":"plugin-compat-capsule"},{"type":"compaction","id":"cmp_openai_1","encrypted_content":"openai-native-prev"},{"type":"message","role":"user","content":"continue"}]}`)
	resp, errNative := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: nativePayload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: nativePayload,
		CompactionHooks: hooks,
	})
	if errNative != nil {
		t.Fatalf("native Execute(responses/compact) error = %v", errNative)
	}
	if compactHookCalled {
		t.Fatal("plugin Compact hook was called on native Codex /responses/compact passthrough")
	}
	if seenPath != "/responses/compact" {
		t.Fatalf("upstream path = %q, want /responses/compact", seenPath)
	}
	if !strings.Contains(string(seenBody), "Plugin summary carried into native Codex compact") {
		t.Fatalf("native /responses/compact did not expand plugin capsule: %s", string(seenBody))
	}
	if !strings.Contains(string(seenBody), "openai-native-prev") {
		t.Fatalf("native /responses/compact dropped native OpenAI capsule: %s", string(seenBody))
	}
	if ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String() != "openai-native-capsule" {
		t.Fatalf("native response payload = %s", string(resp.Payload))
	}

	// 2. Codex compat model with compaction_trigger invokes plugin takeover locally.
	compatPayload := []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"message","role":"user","content":"hello"},{"type":"compaction_trigger"}]}`)
	compatReq := cliproxyexecutor.Request{
		Model:    "deepseek-v4.1-flash",
		Payload:  compatPayload,
		Metadata: map[string]any{"is_compat": true},
	}
	compatResp, errCompat := exec.Execute(context.Background(), auth, compatReq, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: compatPayload,
		CompactionHooks: hooks,
	})
	if errCompat != nil {
		t.Fatalf("compat Execute(compaction_trigger) error = %v", errCompat)
	}
	if !compactHookCalled {
		t.Fatal("plugin Compact hook was not called on Codex compat compaction_trigger")
	}
	if got := ojson.GetBytesNoCopy(compatResp.Payload, "output.0.encrypted_content").String(); got != "plugin-compat-capsule" {
		t.Fatalf("compat encrypted_content = %q, want plugin-compat-capsule", got)
	}
}

func TestKimiAndMetaAndOpenAICompat_PluginCompactionOptInAndPassthrough(t *testing.T) {
	payload := []byte(`{"model":"kimi-k3","input":[{"type":"message","role":"user","content":"hello"}]}`)

	// Kimi /responses/compact without plugin -> still 501.
	kimiExec := NewKimiExecutor(&config.Config{})
	_, errKimiDefault := kimiExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "kimi-k3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
	})
	var statusHolder interface{ StatusCode() int }
	if !errors.As(errKimiDefault, &statusHolder) || statusHolder.StatusCode() != http.StatusNotImplemented {
		t.Fatalf("Kimi default /responses/compact err = %v, want 501", errKimiDefault)
	}

	// Kimi /responses/compact with plugin takeover -> succeeds cleanly.
	kimiResp, errKimiPlugin := kimiExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "kimi-k3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				if req.Provider != "kimi" || req.Alt != "responses/compact" {
					t.Errorf("unexpected Kimi Compact req: %+v", req)
				}
				return cliproxyexecutor.CompactionHookResponse{
					Handled:          true,
					EncryptedContent: "kimi-plugin-capsule",
					ItemID:           "cmp_kimi_plugin_1",
				}
			},
		},
	})
	if errKimiPlugin != nil {
		t.Fatalf("Kimi plugin /responses/compact err = %v", errKimiPlugin)
	}
	if got := ojson.GetBytesNoCopy(kimiResp.Payload, "output.0.encrypted_content").String(); got != "kimi-plugin-capsule" {
		t.Fatalf("Kimi encrypted_content = %q, want kimi-plugin-capsule", got)
	}

	// Meta /responses/compact with plugin takeover -> succeeds cleanly; unhandled -> still 501.
	metaExec := NewMetaExecutor(&config.Config{})
	_, errMetaUnhandled := metaExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "muse-spark-1.2",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{Handled: false}
			},
		},
	})
	if !errors.As(errMetaUnhandled, &statusHolder) || statusHolder.StatusCode() != http.StatusNotImplemented {
		t.Fatalf("Meta unhandled /responses/compact err = %v, want 501", errMetaUnhandled)
	}

	metaResp, errMetaPlugin := metaExec.Execute(context.Background(), &cliproxyauth.Auth{}, cliproxyexecutor.Request{
		Model:   "muse-spark-1.2",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:          "responses/compact",
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{
					Handled: true,
					Summary: "Meta summary sealed by core AES-GCM",
				}
			},
		},
	})
	if errMetaPlugin != nil {
		t.Fatalf("Meta plugin /responses/compact err = %v", errMetaPlugin)
	}
	metaCapsule := ojson.GetBytesNoCopy(metaResp.Payload, "output.0.encrypted_content").String()
	unsealed, errUnseal := helps.UnsealAntigravityCompaction(metaCapsule)
	if errUnseal != nil || unsealed != "Meta summary sealed by core AES-GCM" {
		t.Fatalf("UnsealAntigravityCompaction() = (%q, %v), want Meta summary", unsealed, errUnseal)
	}

	// OpenAICompat compaction_trigger invokes plugin takeover cleanly.
	oaiExec := NewOpenAICompatExecutor("openai-compat", &config.Config{})
	triggerPayload := []byte(`{"model":"gpt-compat","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`)
	oaiResp, errOAI := oaiExec.Execute(context.Background(), &cliproxyauth.Auth{
		Attributes: map[string]string{"base_url": "http://127.0.0.1:1/v1", "api_key": "k"},
	}, cliproxyexecutor.Request{
		Model:   "gpt-compat",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: triggerPayload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{
					Handled:          true,
					EncryptedContent: "oai-plugin-capsule",
					ItemID:           "cmp_oai_plugin_1",
				}
			},
		},
	})
	if errOAI != nil {
		t.Fatalf("OpenAICompat plugin compaction_trigger err = %v", errOAI)
	}
	if got := ojson.GetBytesNoCopy(oaiResp.Payload, "output.0.encrypted_content").String(); got != "oai-plugin-capsule" {
		t.Fatalf("OpenAICompat encrypted_content = %q, want oai-plugin-capsule", got)
	}
}

func TestCodexWebsocketsExecutor_CompactionHookClearsWebsocketTransportAndAvoidsDeadlock(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade error: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Errorf("read message error: %v", errRead)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_ws_nested","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_ws_nested","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"nested ws summary"}]}],"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10}}}`))
	}))
	defer server.Close()

	exec := NewCodexWebsocketsExecutor(&config.Config{
		CodexKey: []config.CodexKey{{
			APIKey:  "test-key",
			BaseURL: server.URL,
			Models:  []config.CodexModel{{Name: "deepseek-v4.1-flash", IsCompat: true}},
		}},
	})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{
		ID:       "codex-ws-f1-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":    "test-key",
			"base_url":   server.URL,
			"websockets": "true",
		},
	}

	payload := []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"compact me"}]},{"type":"compaction_trigger"}]}`)
	var compactDownstreamWS bool
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)

	result, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:    "deepseek-v4.1-flash",
		Payload:  payload,
		Metadata: map[string]any{"is_compat": true},
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Stream:          true,
		Metadata:        map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "codex-ws-f1-session"},
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(hookCtx context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				compactDownstreamWS = cliproxyexecutor.DownstreamWebsocket(hookCtx)
				// Simulate nested host.model.execute targeting the SAME CodexWebsocketsExecutor + SAME model
				// on a detached ephemeral session while the outer ExecuteStream holds sess.reqMu.
				nestedResp, errNested := exec.Execute(hookCtx, auth, cliproxyexecutor.Request{
					Model:    "deepseek-v4.1-flash",
					Payload:  []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"summarize"}]}]}`),
					Metadata: map[string]any{"is_compat": true},
				}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
				})
				if errNested != nil {
					t.Errorf("nested CodexWebsocketsExecutor.Execute error = %v", errNested)
					return cliproxyexecutor.CompactionHookResponse{}
				}
				summary := ojson.GetBytesNoCopy(nestedResp.Payload, "output.0.content.0.text").String()
				return cliproxyexecutor.CompactionHookResponse{
					Handled: true,
					Summary: summary,
				}
			},
		},
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	if compactDownstreamWS {
		t.Fatal("CompactionHooks.Compact received DownstreamWebsocket=true, want detached false")
	}
	var joined bytes.Buffer
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
		joined.Write(chunk.Payload)
	}
	if !strings.Contains(joined.String(), "cpa-ag-compact-v1:") {
		t.Fatalf("expected compacted stream output, got: %s", joined.String())
	}
}

func TestCodexExecutor_SealCompactionNestedCodexHTTPExecuteDoesNotRecurse(t *testing.T) {
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum := upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		text := "codex summary text"
		if callNum == 2 {
			text = "nested codex helper reply"
		}
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_upstream_" + string(rune('0'+callNum)) + "\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"" + text + "\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n"))
	}))
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{
		CodexKey: []config.CodexKey{{
			APIKey:  "test-key",
			BaseURL: server.URL,
			Models:  []config.CodexModel{{Name: "deepseek-v4.1-flash", IsCompat: true}},
		}},
	})
	auth := &cliproxyauth.Auth{
		ID:       "codex-f2-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	var sealCalls atomic.Int32
	var nestedReply string
	payload := []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"compaction_trigger"}]}`)

	resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:    "deepseek-v4.1-flash",
		Payload:  payload,
		Metadata: map[string]any{"is_compat": true},
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{
					Handled:       true,
					SummaryPrompt: "Summarize for F2 test.",
					ResponseID:    "resp_codex_override_f7",
					ItemID:        "cmp_codex_override_f7",
				}
			},
			Seal: func(sealCtx context.Context, sealReq cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
				if sealCalls.Add(1) > 1 {
					t.Error("SealCompaction was re-entered recursively via nested Codex HTTP Execute")
					return cliproxyexecutor.CompactionSealHookResponse{}
				}
				// Call CodexExecutor.Execute using sealCtx (matching host.model.execute inside SealCompaction).
				nestedResp, errNested := exec.Execute(sealCtx, auth, cliproxyexecutor.Request{
					Model:    "deepseek-v4.1-flash",
					Payload:  []byte(`{"model":"deepseek-v4.1-flash","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"helper"}]}]}`),
					Metadata: map[string]any{"is_compat": true},
				}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAIResponse,
				})
				if errNested != nil {
					t.Errorf("nested Codex Execute inside SealCompaction error = %v", errNested)
					return cliproxyexecutor.CompactionSealHookResponse{}
				}
				if obj := ojson.GetBytesNoCopy(nestedResp.Payload, "object").String(); obj != "response" {
					t.Errorf("nested Codex response object = %q, want normal response (not response.compaction)", obj)
				}
				nestedReply = ojson.GetBytesNoCopy(nestedResp.Payload, "output.0.content.0.text").String()
				return cliproxyexecutor.CompactionSealHookResponse{
					Handled:          true,
					EncryptedContent: "sealed-f2:" + sealReq.Summary,
				}
			},
		},
	})
	if errExec != nil {
		t.Fatalf("Codex Execute error = %v", errExec)
	}
	if sealCalls.Load() != 1 {
		t.Fatalf("sealCalls = %d, want 1", sealCalls.Load())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
	}
	if nestedReply != "nested codex helper reply" {
		t.Fatalf("nestedReply = %q, want nested codex helper reply", nestedReply)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String(); got != "sealed-f2:codex summary text" {
		t.Fatalf("outer encrypted_content = %q, want sealed-f2:codex summary text", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "id").String(); got != "resp_codex_override_f7" {
		t.Fatalf("outer response id = %q, want resp_codex_override_f7", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String(); got != "cmp_codex_override_f7" {
		t.Fatalf("outer item id = %q, want cmp_codex_override_f7", got)
	}
}

func TestXAIExecutor_ExpandsPluginCapsulePreservesNativeCapsuleAndCompactPassthrough(t *testing.T) {
	var capturedCompactBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read xai body: %v", errRead)
		}
		capturedCompactBody = append([]byte(nil), body...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_xai_compact","object":"response.compaction","output":[{"type":"compaction","id":"cmp_xai_out","encrypted_content":"xai-out"}]}`))
	}))
	defer server.Close()

	exec := NewXAIExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "xai-f3-auth",
		Provider: "xai",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "xai-key",
		},
	}

	nativeCapsule := testValidGrokEncryptedContentForSeed(41)
	payload := []byte(`{"model":"grok-4.3","input":[{"type":"compaction","id":"cmp_plugin_xai","encrypted_content":"plugin-v1:xai-state"},{"type":"compaction","id":"cmp_native_xai","encrypted_content":""},{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]}`)
	payload, _ = ojson.SetBytes(payload, "input.1.encrypted_content", nativeCapsule)

	var compactCalls, expandCalls atomic.Int32
	hooks := &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			compactCalls.Add(1)
			return cliproxyexecutor.CompactionHookResponse{Handled: true, Summary: "should-not-run"}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			expandCalls.Add(1)
			if req.EncryptedContent == "plugin-v1:xai-state" {
				return cliproxyexecutor.CompactionExpandHookResponse{
					Handled: true,
					Summary: "expanded plugin summary for xai",
				}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{Handled: false}
		},
	}

	// 1. Native /responses/compact passthrough expands plugin capsule, preserves native Grok capsule, and does NOT call plugin Compact.
	_, errCompact := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	})
	if errCompact != nil {
		t.Fatalf("XAI Execute(/responses/compact) error = %v", errCompact)
	}
	if compactCalls.Load() != 0 {
		t.Fatalf("XAI native /responses/compact called plugin Compact %d times, want 0", compactCalls.Load())
	}
	if expandCalls.Load() == 0 {
		t.Fatal("XAI did not call plugin Expand")
	}
	compactInputs := ojson.GetBytesNoCopy(capturedCompactBody, "input").Array()
	if len(compactInputs) != 3 {
		t.Fatalf("XAI upstream compact input len = %d, want 3: %s", len(compactInputs), string(capturedCompactBody))
	}
	if compactInputs[0].Get("type").String() != "message" || !strings.Contains(compactInputs[0].Get("content.0.text").String(), "expanded plugin summary for xai") {
		t.Fatalf("input[0] was not expanded plugin summary: %s", compactInputs[0].Raw)
	}
	if compactInputs[1].Get("type").String() != "compaction" || compactInputs[1].Get("encrypted_content").String() != nativeCapsule {
		t.Fatalf("input[1] native Grok compaction item was altered or dropped: %s", compactInputs[1].Raw)
	}

	// 2. Normal XAI Responses preparation also expands plugin capsule and preserves native Grok capsule.
	prepared, errPrep := exec.prepareResponsesRequest(context.Background(), cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: hooks,
	}, false)
	if errPrep != nil {
		t.Fatalf("XAI prepareResponsesRequest error = %v", errPrep)
	}
	prepInputs := ojson.GetBytesNoCopy(prepared.body, "input").Array()
	if len(prepInputs) != 3 ||
		!strings.Contains(prepInputs[0].Get("content.0.text").String(), "expanded plugin summary for xai") ||
		prepInputs[1].Get("encrypted_content").String() != nativeCapsule {
		t.Fatalf("XAI prepared input = %s", string(prepared.body))
	}

	// 3. Expand rejection returns plugin status code cleanly.
	_, errRejected := exec.prepareResponsesRequest(context.Background(), cliproxyexecutor.Request{
		Model:   "grok-4.3",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
				if req.EncryptedContent == "plugin-v1:xai-state" {
					return cliproxyexecutor.CompactionExpandHookResponse{
						Handled:          true,
						Reject:           true,
						RejectStatusCode: http.StatusUnprocessableEntity,
						RejectMessage:    "expired xai plugin capsule",
					}
				}
				return cliproxyexecutor.CompactionExpandHookResponse{}
			},
		},
	}, false)
	var statusHolder interface{ StatusCode() int }
	if !errors.As(errRejected, &statusHolder) || statusHolder.StatusCode() != http.StatusUnprocessableEntity {
		t.Fatalf("XAI Expand reject err = %v, want 422", errRejected)
	}
}

func TestCodexWebsocketsDuplex_ExpandRejectionEmitsPerTurnErrorAndKeepsConnectionOpen(t *testing.T) {
	t.Run("native_to_plugin", func(t *testing.T) { testDuplexExpandRejection(t, true) })
	t.Run("plugin_to_native", func(t *testing.T) { testDuplexExpandRejection(t, false) })
}

func testDuplexExpandRejection(t *testing.T, initialNative bool) {
	allowTurn2Complete := make(chan struct{})
	var turn2Closed atomic.Bool
	closeTurn2 := func() {
		if turn2Closed.CompareAndSwap(false, true) {
			close(allowTurn2Complete)
		}
	}
	var handlerStarted atomic.Bool
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerStarted.Store(true)
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		// Turn 1: initial healthy create to establish the duplex connection.
		_, first, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		if ojson.GetBytes(first, "type").String() != "response.create" {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r_init","output":[]}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r_init","output":[]}}`))

		// Turn 3 (after rejected Turn 2 response.create was handled locally without touching upstream):
		_, second, errRead2 := conn.ReadMessage()
		if errRead2 != nil {
			return
		}
		if ojson.GetBytes(second, "type").String() != "response.create" {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r_after_reject","output":[]}}`))
		<-allowTurn2Complete
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"r_after_reject","output":[]}}`))
		_, _, _ = conn.ReadMessage()
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	input := make(chan cliproxyexecutor.WebsocketInput, 8)
	var inputClosed atomic.Bool
	closeInput := func() {
		if inputClosed.CompareAndSwap(false, true) {
			close(input)
		}
	}
	t.Cleanup(func() {
		// Release any blocked server wait first, cancel context, close input, then shut down server with a bounded wait.
		closeTurn2()
		cancel()
		closeInput()
		server.CloseClientConnections()
		server.Close()
		if handlerStarted.Load() {
			select {
			case <-serverDone:
			case <-time.After(2 * time.Second):
			}
		}
	})
	ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
	ctx = coreusage.WithCapturedIdentity(ctx, "client", "plugin:test:policy", initialNative)
	ctx = cliproxyexecutor.WithWebsocketTurnUsageAuthorizer(ctx, func(payload []byte) (*bool, []byte, error) {
		native := initialNative
		if strings.HasPrefix(ojson.GetBytes(payload, "event_id").String(), "evt_bad_") {
			native = !initialNative
		}
		return &native, nil, nil
	})
	checkNative := func(ctx context.Context, stage string, want bool) {
		if got, ok := coreusage.IsNativeKeyFromContext(ctx); !ok || got != want {
			t.Errorf("%s native key = %v (present %v), want %v", stage, got, ok, want)
		}
	}
	var before, after atomic.Int32
	intercept := func(stage string, calls *atomic.Int32) func(context.Context, cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
		return func(ctx context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			eventID := ojson.GetBytes(req.Body, "event_id").String()
			if eventID != "" {
				calls.Add(1)
				want := !initialNative
				if eventID == "evt_good_after" {
					want = initialNative
				}
				checkNative(ctx, stage+" "+eventID, want)
			}
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
		}
	}

	exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	auth := &cliproxyauth.Auth{
		ID:       "codex-duplex-f4-auth",
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":    "test-key",
			"base_url":   server.URL,
			"websockets": "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-6-astra",
		Payload: []byte(`{"model":"gpt-6-astra","input":[],"instructions":"base"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:                 sdktranslator.FromString("codex"),
		Metadata:                     map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "duplex-f4-session"},
		RequestBeforeAuthInterceptor: intercept("before", &before),
		RequestAfterAuthInterceptor:  intercept("after", &after),
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Expand: func(ctx context.Context, expandReq cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
				if expandReq.EncryptedContent == "bad-capsule-f4" {
					checkNative(ctx, "expand "+expandReq.ItemID, !initialNative)
					return cliproxyexecutor.CompactionExpandHookResponse{
						Handled:          true,
						Reject:           true,
						RejectStatusCode: http.StatusUnprocessableEntity,
						RejectMessage:    "bad capsule f4",
					}
				}
				return cliproxyexecutor.CompactionExpandHookResponse{}
			},
		},
	}
	result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	readEvent := func() []byte {
		t.Helper()
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("duplex stream closed unexpectedly")
			}
			if chunk.Err != nil {
				t.Fatalf("duplex stream emitted fatal chunk.Err: %v", chunk.Err)
			}
			if ojson.GetBytes(chunk.Payload, "type").String() == "error" && (chunk.NativeKeyUsage == nil || *chunk.NativeKeyUsage == initialNative) {
				t.Error("local rejection lost the follow-up turn's native key attribution")
			}
			return chunk.Payload
		case <-ctx.Done():
			t.Fatal("timed out waiting for duplex event")
			return nil
		}
	}
	waitEventType := func(wantType string) []byte {
		t.Helper()
		for {
			evt := readEvent()
			if ojson.GetBytes(evt, "type").String() == wantType {
				return evt
			}
		}
	}

	// Wait for initial turn to complete.
	waitEventType("response.completed")

	// Send subsequent response.create carrying a rejected plugin capsule.
	badCreate := []byte(`{"type":"response.create","event_id":"evt_bad_create","model":"gpt-6-astra","input":[{"type":"compaction","id":"cmp_bad","encrypted_content":"bad-capsule-f4"}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: badCreate}

	errEvt := waitEventType("error")
	if ojson.GetBytes(errEvt, "status").Int() != http.StatusUnprocessableEntity ||
		ojson.GetBytes(errEvt, "error.event_id").String() != "evt_bad_create" ||
		!strings.Contains(ojson.GetBytes(errEvt, "error.message").String(), "bad capsule f4") {
		t.Fatalf("bad create error event = %s", string(errEvt))
	}

	// Connection must remain open: send a valid response.create next.
	goodCreate := []byte(`{"type":"response.create","event_id":"evt_good_after","model":"gpt-6-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"still alive"}]}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: goodCreate}
	waitEventType("response.created")

	// While turn is in-flight, send a response.steer carrying a rejected plugin capsule.
	badSteer := []byte(`{"type":"response.steer","event_id":"evt_bad_steer","previous_response_id":"r_after_reject","input":[{"type":"compaction","id":"cmp_bad_steer","encrypted_content":"bad-capsule-f4"}]}`)
	input <- cliproxyexecutor.WebsocketInput{Payload: badSteer}

	steerErrEvt := waitEventType("error")
	if ojson.GetBytes(steerErrEvt, "status").Int() != http.StatusUnprocessableEntity ||
		ojson.GetBytes(steerErrEvt, "error.event_id").String() != "evt_bad_steer" ||
		!strings.Contains(ojson.GetBytes(steerErrEvt, "error.message").String(), "bad capsule f4") {
		t.Fatalf("bad steer error event = %s", string(steerErrEvt))
	}

	// Let the in-flight turn finish cleanly and verify response.completed arrives on the same connection.
	closeTurn2()
	completedEvt := waitEventType("response.completed")
	if ojson.GetBytes(completedEvt, "response.id").String() != "r_after_reject" {
		t.Fatalf("final completed event = %s", string(completedEvt))
	}
	if before.Load() != 3 || after.Load() != 3 {
		t.Errorf("interceptor calls before=%d after=%d, want 3 each", before.Load(), after.Load())
	}
	closeInput()
}

func TestClaudeExecutor_CompactionOverridePreservesCompactIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_f7","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"claude override summary"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":4}}`))
	}))
	defer server.Close()

	exec := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "claude-f7-auth",
		Provider: "claude",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				return cliproxyexecutor.CompactionHookResponse{
					Handled:       true,
					SummaryPrompt: "custom claude prompt",
					ResponseID:    "resp_claude_f7",
					ItemID:        "cmp_claude_f7",
				}
			},
		},
	})
	if errExec != nil {
		t.Fatalf("Claude Execute error = %v", errExec)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "id").String(); got != "resp_claude_f7" {
		t.Fatalf("Claude response id = %q, want resp_claude_f7", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.id").String(); got != "cmp_claude_f7" {
		t.Fatalf("Claude item id = %q, want cmp_claude_f7", got)
	}
}

func TestDevinExecutor_CompactAltWithTriggerCallsPluginCompactOnce(t *testing.T) {
	var seenBodies [][]byte
	ctx := devinCompactionContext(devinCompactionTextFrames("devin builtin summary"), &seenBodies)

	exec := NewDevinExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "devin-f9-auth",
		Provider: "devin",
		Attributes: map[string]string{
			"api_key": "test-key",
		},
	}
	var compactCalls atomic.Int32
	triggerPayload := []byte(`{"model":"devin/swe-2","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"compaction_trigger"}]}`)
	resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model:   "devin/swe-2",
		Payload: triggerPayload,
	}, cliproxyexecutor.Options{
		Alt:             "responses/compact",
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: triggerPayload,
		CompactionHooks: &cliproxyexecutor.CompactionHooks{
			Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
				compactCalls.Add(1)
				return cliproxyexecutor.CompactionHookResponse{Handled: false}
			},
		},
	})
	if errExec != nil {
		t.Fatalf("Devin Execute error = %v", errExec)
	}
	if compactCalls.Load() != 1 {
		t.Fatalf("Devin Compact calls = %d, want 1", compactCalls.Load())
	}
	capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
	unsealed, errUnseal := helps.UnsealAntigravityCompaction(capsule)
	if errUnseal != nil || unsealed != "devin builtin summary" {
		t.Fatalf("UnsealAntigravityCompaction() = (%q, %v), want devin builtin summary", unsealed, errUnseal)
	}
}
