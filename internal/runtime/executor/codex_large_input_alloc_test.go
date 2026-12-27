package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func makeCodexLargeResponsesReasoningAndImagePayload(imageBytes int, store bool) []byte {
	overlongInvalidReasoningID := "rs_" + strings.Repeat("x", 80)
	overlongValidReasoningID := "rs_" + strings.Repeat("y", 80)
	overlongMsgID := "msg_" + strings.Repeat("m", 80)
	validEncrypted := validCodexReasoningEncryptedContentForTest()
	storeJSON := "false"
	if store {
		storeJSON = "true"
	}

	var b strings.Builder
	b.Grow(imageBytes + 1024)
	b.WriteString("{\"model\":\"gpt-5.4\",\"stream\":true,\"store\":")
	b.WriteString(storeJSON)
	b.WriteString(",\"parallel_tool_calls\":true,\"include\":[\"reasoning.encrypted_content\"],\"input\":[{\"type\":\"message\",\"role\":\"system\",\"content\":[{\"type\":\"input_text\",\"text\":\"Be concise.\"}]},{\"type\":\"reasoning\",\"id\":\"")
	b.WriteString(overlongInvalidReasoningID)
	b.WriteString("\",\"encrypted_content\":\"invalid-foreign-signature\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"keep me\"}]},{\"type\":\"reasoning\",\"id\":\"")
	b.WriteString(overlongValidReasoningID)
	b.WriteString("\",\"encrypted_content\":\"")
	b.WriteString(validEncrypted)
	b.WriteString("\",\"summary\":[]},{\"type\":\"message\",\"id\":\"")
	b.WriteString(overlongMsgID)
	b.WriteString("\",\"role\":\"user\",\"content\":[{\"type\":\"input_image\",\"image_url\":\"data:image/png;base64,")
	b.WriteString(strings.Repeat("Q", imageBytes))
	b.WriteString("\"}]}]}")
	return []byte(b.String())
}

func TestCodexResponsesReasoningAndIDSanitizePreservesOrderAndAvoidsImageCopy(t *testing.T) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(4<<20, false)

	// 1. Verify end-to-end semantics via CodexExecutor.Execute:
	// - system role becomes developer
	// - reasoning item with overlong ID AND invalid encrypted_content is NOT dropped
	//   (invalid encrypted_content is stripped before ID sanitization runs)
	// - reasoning item with overlong ID AND valid encrypted_content IS dropped
	// - overlong message ID is shortened and 4 MiB image is preserved
	gotBodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
		}
		select {
		case gotBodyCh <- body:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}\n\n"))
	}))
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	_, errExec := exec.Execute(context.Background(), newCodexSignatureTestAuth(server.URL), cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9180"}},
	})
	if errExec != nil {
		t.Fatalf("Execute: %v", errExec)
	}

	gotBody := <-gotBodyCh
	items := ojson.GetBytesNoCopy(gotBody, "input").Array()
	if len(items) != 3 {
		t.Fatalf("len(input) = %d, want 3 (system->developer, reasoning with invalid sig kept, valid overlong reasoning dropped, image kept)", len(items))
	}
	if items[0].Get("role").String() != "developer" {
		t.Fatalf("input[0].role = %q, want developer", items[0].Get("role").String())
	}
	if items[1].Get("type").String() != "reasoning" {
		t.Fatalf("input[1].type = %q, want reasoning (overlong reasoning item with invalid encrypted_content must be kept)", items[1].Get("type").String())
	}
	if items[1].Get("encrypted_content").Exists() || items[1].Get("id").Exists() {
		t.Fatalf("expected invalid encrypted_content and orphan id stripped from kept reasoning item, got %s", items[1].Raw)
	}
	if items[2].Get("type").String() != "message" || len([]rune(items[2].Get("id").String())) > 64 {
		t.Fatalf("expected shortened message item at input[2], got type=%q id_len=%d", items[2].Get("type").String(), len([]rune(items[2].Get("id").String())))
	}
	if gotLen := len(items[2].Get("content.0.image_url").String()); gotLen != len("data:image/png;base64,")+(4<<20) {
		t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+(4<<20))
	}

	// 2. Verify reasoning sanitization itself edits affected items in place without rebuilding the 4 MiB input array.
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			doc := ojson.NewDoc(payload)
			if !sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(context.Background(), "codex executor", doc, false, "gpt-5.4", server.URL) {
				b.Fatal("expected reasoning sanitizer to mutate doc")
			}
		}
	})
	if res.AllocedBytesPerOp() > 512<<10 {
		t.Fatalf("sanitizeOpenAIResponsesReasoningEncryptedContent... allocated %d B/op for 4 MiB image payload, want <= %d", res.AllocedBytesPerOp(), 512<<10)
	}

	// 3. Verify store=true keeps overlong reasoning item after stripping invalid encrypted_content and shortens its id.
	storeTruePayload := makeCodexLargeResponsesReasoningAndImagePayload(1024, true)
	docStoreTrue := ojson.NewDoc(storeTruePayload)
	sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(context.Background(), "codex executor", docStoreTrue, false, "gpt-5.4", server.URL)
	helps.SanitizeCodexInputItemIDsDoc(docStoreTrue)
	storeTrueOut := docStoreTrue.Bytes()
	storeTrueItems := ojson.GetBytesNoCopy(storeTrueOut, "input").Array()
	if len(storeTrueItems) != 3 {
		t.Fatalf("store=true len(input) = %d, want 3", len(storeTrueItems))
	}
	if storeTrueItems[1].Get("type").String() != "reasoning" || storeTrueItems[1].Get("encrypted_content").Exists() {
		t.Fatalf("store=true input[1] should remain reasoning without encrypted_content: %s", storeTrueItems[1].Raw)
	}
	if gotID := storeTrueItems[1].Get("id").String(); gotID == "" || len([]rune(gotID)) > 64 {
		t.Fatalf("store=true input[1].id should be shortened to <=64 chars, got %q (len=%d)", gotID, len([]rune(gotID)))
	}

	// 4. Verify shared inputItems across reasoning + ID sanitization avoids re-materializing the 4 MiB input array.
	sharedRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			doc := ojson.NewDoc(payload)
			sharedItems, _ := sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDoc(context.Background(), "codex executor", doc, false, "gpt-5.4", server.URL)
			if !helps.SanitizeCodexInputItemIDsDocWithItems(doc, sharedItems) {
				b.Fatal("expected ID sanitizer to mutate doc")
			}
		}
	})
	if sharedRes.AllocedBytesPerOp() > 512<<10 {
		t.Fatalf("shared-items reasoning+ID sanitization allocated %d B/op for 4 MiB image payload, want <= %d", sharedRes.AllocedBytesPerOp(), 512<<10)
	}

	// 5. Verify unicode-escaped and whitespace-padded reasoning types are still sanitized
	// before ID sanitization so overlong IDs with invalid encrypted_content are not dropped.
	for _, tc := range []struct {
		name    string
		rawType string
	}{
		{name: "unicode_escaped", rawType: `reas\u006fning`},
		{name: "whitespace_padded", rawType: " reasoning "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overlong := "rs_" + strings.Repeat("z", 80)
			raw := []byte(`{"model":"gpt-5.4","store":false,"input":[{"type":"` + tc.rawType + `","id":"` + overlong + `","summary":[{"type":"summary_text","text":"keep me"}],"encrypted_content":"invalid-sig"}]}`)
			doc := ojson.NewDoc(raw)
			sharedItems, changed := sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDoc(context.Background(), "codex executor", doc, false, "gpt-5.4", server.URL)
			if !changed {
				t.Fatalf("expected reasoning sanitizer to mutate %s item", tc.name)
			}
			helps.SanitizeCodexInputItemIDsDocWithItems(doc, sharedItems)
			out := doc.Bytes()
			if ojson.GetBytesNoCopy(out, "input.#").Int() != 1 {
				t.Fatalf("expected %s reasoning item to be preserved after stripping invalid encrypted_content, got: %s", tc.name, out)
			}
			if ojson.GetBytesNoCopy(out, "input.0.encrypted_content").Exists() {
				t.Fatalf("expected invalid encrypted_content to be stripped for %s: %s", tc.name, out)
			}
		})
	}

	// 6. Verify unicode-escaped input_audio and escaped/whitespace additional_tools still normalize.
	t.Run("escaped_input_audio_and_additional_tools", func(t *testing.T) {
		audioDoc := ojson.NewDoc([]byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input\u005faudio","data":"YQ==","format":"wav"}]}]}`))
		if !helps.NormalizeCodexInputAudioDoc(audioDoc) {
			t.Fatal("expected escaped input_audio to be normalized")
		}
		if gotURL := ojson.GetBytesNoCopy(audioDoc.Bytes(), "input.0.content.0.audio_url").String(); !strings.HasPrefix(gotURL, "data:audio/wav;base64,") {
			t.Fatalf("expected data URL in audio_url, got: %s", audioDoc.Bytes())
		}

		for _, rawType := range []string{`additional\u005ftools`, " additional_tools "} {
			toolsDoc := ojson.NewDoc([]byte(`{"input":[{"type":"` + rawType + `","tools":[{"type":"image_generation","complexity":"high"}]}]}`))
			normalizeCodexImageGenerationToolsDoc(toolsDoc)
			if ojson.GetBytesNoCopy(toolsDoc.Bytes(), "input.0.tools.0.complexity").Exists() {
				t.Fatalf("expected complexity to be stripped for %q, got: %s", rawType, toolsDoc.Bytes())
			}
		}
	})

	// 7. Verify compact path refreshes inputItems after multi-agent v2 rewrites agent_message -> message.
	t.Run("compact_compat_multi_agent_v2_refreshes_input_items", func(t *testing.T) {
		compactBodyCh := make(chan []byte, 1)
		compactServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read compact request body: %v", errRead)
			}
			select {
			case compactBodyCh <- b:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"object":"response.compaction","output":[]}`))
		}))
		defer compactServer.Close()

		compactCfg := &config.Config{
			CodexKey: []config.CodexKey{{
				APIKey:  "sk-compact",
				BaseURL: compactServer.URL,
				Models:  []config.CodexModel{{Name: "gpt-5.4", IsCompat: true}},
			}},
		}
		compactCfg.Client.Codex.OptimizeMultiAgentV2 = true
		compactAuth := &cliproxyauth.Auth{
			ID:       "codex-compact-v2-test",
			Provider: "codex",
			Attributes: map[string]string{
				"api_key":  "sk-compact",
				"base_url": compactServer.URL,
			},
		}
		compactExec := NewCodexExecutor(compactCfg)
		compactPayload := []byte(`{"model":"gpt-5.4","instructions":"sys","input":[{"type":"agent_message","id":"abc","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
		_, errCompact := compactExec.Execute(context.Background(), compactAuth, cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: compactPayload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
			Alt:          "responses/compact",
			Headers:      http.Header{"User-Agent": {"codex-cli/0.1"}},
		})
		if errCompact != nil {
			t.Fatalf("compact Execute failed: %v", errCompact)
		}
		compactBody := <-compactBodyCh
		if gotType := ojson.GetBytesNoCopy(compactBody, "input.0.type").String(); gotType != "message" {
			t.Fatalf("compact input[0].type = %q, want message; body=%s", gotType, compactBody)
		}
		if gotID := ojson.GetBytesNoCopy(compactBody, "input.0.id").String(); gotID != "msg_abc" {
			t.Fatalf("compact input[0].id = %q, want msg_abc; body=%s", gotID, compactBody)
		}
	})
}

func BenchmarkCodexResponsesSharedItemsReasoningAndIDSanitize_8MiBImage(b *testing.B) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(8<<20, false)
	ctx := context.Background()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc := ojson.NewDoc(payload)
		sharedItems, _ := sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLItemsDoc(ctx, "codex executor", doc, false, "gpt-5.4", "https://api.openai.com/v1")
		helps.SanitizeCodexInputItemIDsDocWithItems(doc, sharedItems)
	}
}

func BenchmarkCodexResponsesReasoningAndIDSanitize_8MiBImage(b *testing.B) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(8<<20, false)
	ctx := context.Background()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc := ojson.NewDoc(payload)
		sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "codex executor", doc, false, "gpt-5.4", "https://api.openai.com/v1")
		helps.SanitizeCodexInputItemIDsDoc(doc)
	}
}

func BenchmarkCodexResponsesEndToEndPrep_8MiBImage(b *testing.B) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(8<<20, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}\n\n"))
	}))
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(server.URL)
	req := cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9180"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			b.Fatalf("Execute: %v", errExec)
		}
	}
}

func makeCodexNormalizedLargeImagePayload(imageBytes int) []byte {
	var b strings.Builder
	b.Grow(imageBytes + 512)
	b.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	b.WriteString(strings.Repeat("Q", imageBytes))
	b.WriteString(`"}]}]}`)
	return []byte(b.String())
}

func makeCodexMinimalLargeImagePayload(imageBytes int) []byte {
	var b strings.Builder
	b.Grow(imageBytes + 512)
	b.WriteString(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	b.WriteString(strings.Repeat("Q", imageBytes))
	b.WriteString(`"}]}]}`)
	return []byte(b.String())
}

func makeCodexSystemAndUnsupportedFieldsLargeImagePayload(imageBytes int) []byte {
	var b strings.Builder
	b.Grow(imageBytes + 1024)
	b.WriteString(`{"model":"gpt-5.4","user":"legacy-user","temperature":0.7,"top_p":0.9,"input":[{"type":"message","role":"system","content":[{"type":"input_text","text":"Be concise."}]},{"type":"function_call","call_id":"call_1","name":"ping","arguments":""},{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	b.WriteString(strings.Repeat("Q", imageBytes))
	b.WriteString(`"}]}]}`)
	return []byte(b.String())
}

func newCodexMockSSEServer(captureBody func([]byte)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if captureBody != nil {
			body, _ := io.ReadAll(r.Body)
			captureBody(body)
		} else {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":0,\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}\n\n"))
	}))
}

func TestCodexResponsesSingleSerializationAvoidsDoubleImageCopy(t *testing.T) {
	const imageBytes = 4 << 20
	const maxSingleSerializationBytes = 6 << 20

	drainStream := func(t *testing.T, res *cliproxyexecutor.StreamResult) {
		t.Helper()
		if res == nil || res.Chunks == nil {
			return
		}
		for range res.Chunks {
		}
	}

	t.Run("execute_minimal_payload", func(t *testing.T) {
		payload := makeCodexMinimalLargeImagePayload(imageBytes)
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()

		exec := NewCodexExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth(captureServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-min"}},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute: %v", errExec)
		}
		if ojson.GetBytesNoCopy(gotBody, "stream").Type != ojson.True {
			t.Fatalf("expected stream=true, got %s", ojson.GetBytesNoCopy(gotBody, "stream").Raw)
		}
		if ojson.GetBytesNoCopy(gotBody, "store").Type != ojson.False {
			t.Fatalf("expected store=false, got %s", ojson.GetBytesNoCopy(gotBody, "store").Raw)
		}
		if ojson.GetBytesNoCopy(gotBody, "include.0").String() != "reasoning.encrypted_content" {
			t.Fatalf("expected reasoning.encrypted_content include, got %s", ojson.GetBytesNoCopy(gotBody, "include").Raw)
		}
		if gotLen := len(ojson.GetBytesNoCopy(gotBody, "input.0.content.0.image_url").String()); gotLen != len("data:image/png;base64,")+imageBytes {
			t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+imageBytes)
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := exec.Execute(context.Background(), benchAuth, req, opts); errBench != nil {
					b.Fatalf("Execute: %v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("minimal 4 MiB Execute allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("execute_system_and_unsupported_fields", func(t *testing.T) {
		payload := makeCodexSystemAndUnsupportedFieldsLargeImagePayload(imageBytes)
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()

		exec := NewCodexExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth(captureServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-sys"}},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute: %v", errExec)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "input.0.role").String(); got != "developer" {
			t.Fatalf("input.0.role = %q, want developer", got)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "input.1.arguments").String(); got != "{}" {
			t.Fatalf("input.1.arguments = %q, want {}", got)
		}
		for _, removed := range []string{"user", "temperature", "top_p"} {
			if ojson.GetBytesNoCopy(gotBody, removed).Exists() {
				t.Fatalf("expected unsupported field %q to be deleted", removed)
			}
		}
		if gotLen := len(ojson.GetBytesNoCopy(gotBody, "input.2.content.0.image_url").String()); gotLen != len("data:image/png;base64,")+imageBytes {
			t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+imageBytes)
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := exec.Execute(context.Background(), benchAuth, req, opts); errBench != nil {
					b.Fatalf("Execute: %v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("system + unsupported fields 4 MiB Execute allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("stream_system_and_reasoning", func(t *testing.T) {
		payload := makeCodexLargeResponsesReasoningAndImagePayload(imageBytes, false)
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()

		exec := NewCodexExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth(captureServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-stream"}},
		}
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream: %v", errStream)
		}
		drainStream(t, streamRes)

		items := ojson.GetBytesNoCopy(gotBody, "input").Array()
		if len(items) != 3 {
			t.Fatalf("len(input) = %d, want 3", len(items))
		}
		if items[0].Get("role").String() != "developer" {
			t.Fatalf("input[0].role = %q, want developer", items[0].Get("role").String())
		}
		if items[1].Get("type").String() != "reasoning" || items[1].Get("encrypted_content").Exists() || items[1].Get("id").Exists() {
			t.Fatalf("unexpected reasoning item at input[1]: %s", items[1].Raw)
		}
		if len([]rune(items[2].Get("id").String())) > 64 {
			t.Fatalf("expected shortened id on input[2], got len=%d", len([]rune(items[2].Get("id").String())))
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				sr, errBench := exec.ExecuteStream(context.Background(), benchAuth, req, opts)
				if errBench != nil {
					b.Fatalf("ExecuteStream: %v", errBench)
				}
				if sr != nil && sr.Chunks != nil {
					for range sr.Chunks {
					}
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("system + reasoning 4 MiB ExecuteStream allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("websocket_prep_system_message", func(t *testing.T) {
		payload := makeCodexLargeResponsesReasoningAndImagePayload(imageBytes, false)
		wsExec := NewCodexWebsocketsExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth("https://api.openai.com/v1")
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-ws"}},
		}
		prepared, errPrep := wsExec.prepareCodexWebsocketStream(context.Background(), auth, req, opts)
		if errPrep != nil {
			t.Fatalf("prepareCodexWebsocketStream: %v", errPrep)
		}
		items := ojson.GetBytesNoCopy(prepared.clientBody, "input").Array()
		if len(items) != 3 || items[0].Get("role").String() != "developer" {
			t.Fatalf("unexpected prepared websocket input: len=%d role0=%q", len(items), items[0].Get("role").String())
		}

		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := wsExec.prepareCodexWebsocketStream(context.Background(), auth, req, opts); errBench != nil {
					b.Fatalf("prepareCodexWebsocketStream: %v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("system + reasoning 4 MiB prepareCodexWebsocketStream allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("payload_rules_preserve_final_barrier_semantics", func(t *testing.T) {
		payload := makeCodexSystemAndUnsupportedFieldsLargeImagePayload(2048)
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4", Protocol: "codex"}},
					Params: map[string]any{"service_tier": "priority"},
				}},
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4", Protocol: "codex"}},
					Params: map[string]any{"reasoning.effort": "medium"},
				}},
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4", Protocol: "codex"}},
					Params: []string{"parallel_tool_calls"},
				}},
			},
		}
		exec := NewCodexExecutor(cfg)
		auth := newCodexSignatureTestAuth(captureServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-rules"}},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute with payload rules: %v", errExec)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "input.0.role").String(); got != "developer" {
			t.Fatalf("input.0.role = %q, want developer", got)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "input.1.arguments").String(); got != "{}" {
			t.Fatalf("input.1.arguments = %q, want {}", got)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "service_tier").String(); got != "priority" {
			t.Fatalf("service_tier = %q, want priority", got)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "reasoning.effort").String(); got != "medium" {
			t.Fatalf("reasoning.effort = %q, want medium", got)
		}
		if ojson.GetBytesNoCopy(gotBody, "parallel_tool_calls").Exists() {
			t.Fatalf("expected filtered parallel_tool_calls to remain deleted: %s", gotBody)
		}
	})

	t.Run("default_empty_plugin_host_keeps_single_serialization", func(t *testing.T) {
		// Reproduce normal server startup where pluginhost.New() is installed unconditionally.
		host := pluginhost.New()
		sdktranslator.SetPluginHooks(host)
		t.Cleanup(func() { sdktranslator.SetPluginHooks(nil) })

		payload := makeCodexSystemAndUnsupportedFieldsLargeImagePayload(imageBytes)
		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()

		exec := NewCodexExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth(benchServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-empty-host"}},
		}
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := exec.Execute(context.Background(), auth, req, opts); errBench != nil {
					b.Fatalf("Execute: %v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("4 MiB Execute with empty plugin host allocated %d B/op, want <= %d", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("dual_input_audio_parts_refresh_input_items", func(t *testing.T) {
		raw := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_audio","data":"YQ==","format":"wav"},{"type":"input_audio","data":"Yg==","format":"mp3"}]}]}`)
		doc := ojson.NewDoc(raw)
		initialItems := ojson.GetBytesNoCopy(raw, "input").Array()
		updatedItems, changed := helps.NormalizeCodexInputAudioDocWithItems(doc, initialItems)
		if !changed {
			t.Fatal("expected dual input_audio normalization to mutate doc")
		}
		wantRaw := doc.Get("input.0").Raw
		if updatedItems[0].Raw != wantRaw {
			t.Fatalf("cached inputItems[0] stale after dual audio rewrite:\n got: %s\nwant: %s", updatedItems[0].Raw, wantRaw)
		}
		if !strings.HasPrefix(updatedItems[0].Get("content.0.audio_url").String(), "data:audio/wav;base64,") ||
			!strings.HasPrefix(updatedItems[0].Get("content.1.audio_url").String(), "data:audio/mpeg;base64,") {
			t.Fatalf("expected both audio parts normalized in cached item: %s", updatedItems[0].Raw)
		}
	})

	t.Run("multi_agent_v2_enabled_large_image_single_serialization", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			prefix        string
			suffix        string
			namespacePath string
			encryptedPath string
		}{
			{
				name:          "top_level_tools_namespace",
				prefix:        `{"model":"gpt-5.4","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true}}}}]}],"input":[{"type":"message","role":"system","content":[{"type":"input_text","text":"Be concise."}]},{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`,
				suffix:        `"}]}]}`,
				namespacePath: "tools.0.name",
				encryptedPath: "tools.0.tools.0.parameters.properties.message.encrypted",
			},
			{
				name:          "nested_additional_tools_namespace_with_nil_initial_cache",
				prefix:        `{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true}}}}]}]},{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`,
				suffix:        `"}]}]}`,
				namespacePath: "input.0.tools.0.name",
				encryptedPath: "input.0.tools.0.tools.0.parameters.properties.message.encrypted",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var b strings.Builder
				b.Grow(imageBytes + len(tc.prefix) + len(tc.suffix))
				b.WriteString(tc.prefix)
				b.WriteString(strings.Repeat("Q", imageBytes))
				b.WriteString(tc.suffix)
				payload := []byte(b.String())

				var gotBody []byte
				captureServer := newCodexMockSSEServer(func(body []byte) { gotBody = body })
				defer captureServer.Close()

				cfg := &config.Config{}
				cfg.Client.Codex.OptimizeMultiAgentV2 = true
				exec := NewCodexExecutor(cfg)
				auth := newCodexSignatureTestAuth(captureServer.URL)
				req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
				opts := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAIResponse,
					OriginalRequest: payload,
					Headers: http.Header{
						"Session-Id": {"sess-9190-ma2-" + tc.name},
						"User-Agent": {codexUserAgent},
					},
				}
				if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
					t.Fatalf("Execute with OptimizeMultiAgentV2: %v", errExec)
				}
				if gotNS := ojson.GetBytesNoCopy(gotBody, tc.namespacePath).String(); gotNS != "collaboration-optimize" {
					t.Fatalf("%s = %q, want collaboration-optimize", tc.namespacePath, gotNS)
				}
				if ojson.GetBytesNoCopy(gotBody, tc.encryptedPath).Exists() {
					t.Fatalf("expected %s to be stripped", tc.encryptedPath)
				}

				benchServer := newCodexMockSSEServer(nil)
				defer benchServer.Close()
				benchAuth := newCodexSignatureTestAuth(benchServer.URL)
				res := testing.Benchmark(func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						if _, errBench := exec.Execute(context.Background(), benchAuth, req, opts); errBench != nil {
							b.Fatalf("Execute: %v", errBench)
						}
					}
				})
				if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
					t.Fatalf("%s 4 MiB Execute with OptimizeMultiAgentV2 allocated %d B/op, want <= %d", tc.name, res.AllocedBytesPerOp(), maxSingleSerializationBytes)
				}
			})
		}
	})

	t.Run("nil_initial_cache_configuration_update_strip_single_serialization", func(t *testing.T) {
		// No system role or empty arguments, so translator returns nil inputItems,
		// while thinking strips unsupported configuration_update from input.
		var b strings.Builder
		b.Grow(imageBytes + 1024)
		b.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
		b.WriteString(strings.Repeat("Q", imageBytes))
		b.WriteString(`"}]}]}`)
		payload := []byte(b.String())

		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(body []byte) { gotBody = body })
		defer captureServer.Close()

		exec := NewCodexExecutor(&config.Config{})
		auth := newCodexSignatureTestAuth(captureServer.URL)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9190-cfgupd"}},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute: %v", errExec)
		}
		if ojson.GetBytesNoCopy(gotBody, "input.#").Int() != 1 {
			t.Fatalf("expected configuration_update stripped, got input count %d", ojson.GetBytesNoCopy(gotBody, "input.#").Int())
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := exec.Execute(context.Background(), benchAuth, req, opts); errBench != nil {
					b.Fatalf("Execute: %v", errBench)
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("4 MiB Execute stripping configuration_update with nil initial cache allocated %d B/op, want <= %d", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("escaped_web_search_call_matches_uncached_path", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			raw         []byte
			wantChanged bool
		}{
			{
				name:        "literal_in_other_item_with_escaped_type",
				raw:         []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"mention web_search_call in text"}]},{"type":"web_search_\u0063all","id":"ws_1"}]}`),
				wantChanged: true,
			},
			{
				name:        "escaped_only_preserves_legacy_prescreen",
				raw:         []byte(`{"model":"gpt-5.4","input":[{"type":"web_search_\u0063all","id":"ws_1"}]}`),
				wantChanged: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				docUncached := ojson.NewDoc(tc.raw)
				changedUncached := ensureWebSearchToolForHistoryDoc(docUncached, nil)

				docCached := ojson.NewDoc(tc.raw)
				items := ojson.GetBytesNoCopy(tc.raw, "input").Array()
				_, changedCached := ensureWebSearchToolForHistoryDocWithItems(docCached, items, nil)

				if changedUncached != tc.wantChanged || changedCached != tc.wantChanged {
					t.Fatalf("wantChanged=%v, got uncached=%v cached=%v", tc.wantChanged, changedUncached, changedCached)
				}
				if string(docCached.Bytes()) != string(docUncached.Bytes()) {
					t.Fatalf("cached vs uncached web_search_call mismatch:\ncached:   %s\nuncached: %s", docCached.Bytes(), docUncached.Bytes())
				}
			})
		}
	})
}

func BenchmarkCodexResponsesEndToEndPrep_AlreadyNormalized_8MiBImage(b *testing.B) {
	payload := makeCodexNormalizedLargeImagePayload(8 << 20)
	server := newCodexMockSSEServer(nil)
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(server.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9190-norm"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			b.Fatalf("Execute: %v", errExec)
		}
	}
}

func TestCodexResponsesPayloadRulesAvoidExtraFullBodyAllocations(t *testing.T) {
	const imageBytes = 4 << 20
	const maxSingleSerializationBytes = 6 << 20

	drainStream := func(t *testing.T, res *cliproxyexecutor.StreamResult) {
		t.Helper()
		if res == nil || res.Chunks == nil {
			return
		}
		for range res.Chunks {
		}
	}

	t.Run("stream_unrelated_override_matches_baseline_and_single_serialization", func(t *testing.T) {
		payload := makeCodexNormalizedLargeImagePayload(imageBytes)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9242-unrelated"}},
		}

		var baselineBody []byte
		baselineServer := newCodexMockSSEServer(func(b []byte) { baselineBody = b })
		defer baselineServer.Close()
		baselineExec := NewCodexExecutor(&config.Config{})
		srBase, errBase := baselineExec.ExecuteStream(context.Background(), newCodexSignatureTestAuth(baselineServer.URL), req, opts)
		if errBase != nil {
			t.Fatalf("baseline ExecuteStream: %v", errBase)
		}
		drainStream(t, srBase)

		cfgUnrelated := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "not-this-model"}},
					Params: map[string]any{"audit_flag": true},
				}},
			},
		}
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()
		execUnrelated := NewCodexExecutor(cfgUnrelated)
		srUnrelated, errUnrelated := execUnrelated.ExecuteStream(context.Background(), newCodexSignatureTestAuth(captureServer.URL), req, opts)
		if errUnrelated != nil {
			t.Fatalf("unrelated override ExecuteStream: %v", errUnrelated)
		}
		drainStream(t, srUnrelated)

		if !bytes.Equal(gotBody, baselineBody) {
			t.Fatalf("unrelated override upstream body differed from baseline (got %d bytes, want %d bytes)", len(gotBody), len(baselineBody))
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				sr, errBench := execUnrelated.ExecuteStream(context.Background(), benchAuth, req, opts)
				if errBench != nil {
					b.Fatalf("ExecuteStream: %v", errBench)
				}
				if sr != nil && sr.Chunks != nil {
					for range sr.Chunks {
					}
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("unrelated override 4 MiB ExecuteStream allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("stream_matching_override_applies_rule_and_single_serialization", func(t *testing.T) {
		payload := makeCodexNormalizedLargeImagePayload(imageBytes)
		cfgMatching := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4"}},
					Params: map[string]any{"audit_flag": true},
				}},
			},
		}
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()
		execMatching := NewCodexExecutor(cfgMatching)
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9242-matching"}},
		}
		srMatch, errMatch := execMatching.ExecuteStream(context.Background(), newCodexSignatureTestAuth(captureServer.URL), req, opts)
		if errMatch != nil {
			t.Fatalf("matching override ExecuteStream: %v", errMatch)
		}
		drainStream(t, srMatch)

		if !ojson.GetBytesNoCopy(gotBody, "audit_flag").Bool() {
			t.Fatalf("expected audit_flag=true in upstream body")
		}
		if gotLen := len(ojson.GetBytesNoCopy(gotBody, "input.0.content.0.image_url").String()); gotLen != len("data:image/png;base64,")+imageBytes {
			t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+imageBytes)
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				sr, errBench := execMatching.ExecuteStream(context.Background(), benchAuth, req, opts)
				if errBench != nil {
					b.Fatalf("ExecuteStream: %v", errBench)
				}
				if sr != nil && sr.Chunks != nil {
					for range sr.Chunks {
					}
				}
			}
		})
		if res.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("matching override 4 MiB ExecuteStream allocated %d B/op, want <= %d (single full-body serialization)", res.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("stream_matching_override_preserves_auto_image_gen_retraction", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-6-astra"}},
					Params: map[string]any{"reasoning.effort": "medium"},
				}},
			},
		}

		// Auto-injected image_generation must be retracted when reasoning.effort override makes it incompatible.
		var gotAutoBody []byte
		autoServer := newCodexMockSSEServer(func(b []byte) { gotAutoBody = b })
		defer autoServer.Close()
		payloadNoTools := []byte(`{"model":"gpt-6-astra","stream":true,"store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		exec := NewCodexExecutor(cfg)
		srAuto, errAuto := exec.ExecuteStream(context.Background(), newCodexSignatureTestAuth(autoServer.URL), cliproxyexecutor.Request{
			Model:   "gpt-6-astra",
			Payload: payloadNoTools,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payloadNoTools,
			Headers:         http.Header{"Session-Id": {"sess-9242-retract"}},
		})
		if errAuto != nil {
			t.Fatalf("ExecuteStream auto retraction: %v", errAuto)
		}
		drainStream(t, srAuto)
		if ojson.GetBytesNoCopy(gotAutoBody, "tools").Exists() {
			t.Fatalf("expected auto-injected image_generation tool to be retracted, got tools=%s", ojson.GetBytesNoCopy(gotAutoBody, "tools").Raw)
		}
		if got := ojson.GetBytesNoCopy(gotAutoBody, "reasoning.effort").String(); got != "medium" {
			t.Fatalf("reasoning.effort = %q, want medium", got)
		}

		// Caller-provided image_generation tool must stay intact under the same override.
		var gotCallerBody []byte
		callerServer := newCodexMockSSEServer(func(b []byte) { gotCallerBody = b })
		defer callerServer.Close()
		payloadWithTool := []byte(`{"model":"gpt-6-astra","stream":true,"store":false,"tools":[{"type":"image_generation"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		srCaller, errCaller := exec.ExecuteStream(context.Background(), newCodexSignatureTestAuth(callerServer.URL), cliproxyexecutor.Request{
			Model:   "gpt-6-astra",
			Payload: payloadWithTool,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payloadWithTool,
			Headers:         http.Header{"Session-Id": {"sess-9242-keep"}},
		})
		if errCaller != nil {
			t.Fatalf("ExecuteStream caller tool keep: %v", errCaller)
		}
		drainStream(t, srCaller)
		if gotType := ojson.GetBytesNoCopy(gotCallerBody, "tools.0.type").String(); gotType != "image_generation" {
			t.Fatalf("expected caller image_generation tool to remain, got tools=%s", ojson.GetBytesNoCopy(gotCallerBody, "tools").Raw)
		}

		// When OriginalRequest differs from Payload and carries an empty tools array,
		// retracting the auto-injected tool must still preserve tools:[].
		var gotDiffOrigBody []byte
		diffOrigServer := newCodexMockSSEServer(func(b []byte) { gotDiffOrigBody = b })
		defer diffOrigServer.Close()
		origEmptyTools := []byte(`{"model":"gpt-6-astra","stream":true,"store":false,"tools":[],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		srDiffOrig, errDiffOrig := exec.ExecuteStream(context.Background(), newCodexSignatureTestAuth(diffOrigServer.URL), cliproxyexecutor.Request{
			Model:   "gpt-6-astra",
			Payload: payloadNoTools,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: origEmptyTools,
			Headers:         http.Header{"Session-Id": {"sess-9242-diff-orig"}},
		})
		if errDiffOrig != nil {
			t.Fatalf("ExecuteStream differing OriginalRequest: %v", errDiffOrig)
		}
		drainStream(t, srDiffOrig)
		if tools := ojson.GetBytesNoCopy(gotDiffOrigBody, "tools"); !tools.Exists() || !tools.IsArray() || len(tools.Array()) != 0 {
			t.Fatalf("expected empty tools array from OriginalRequest to remain after retraction, got tools=%s", tools.Raw)
		}
	})

	t.Run("execute_and_websocket_unrelated_override_single_serialization", func(t *testing.T) {
		payload := makeCodexNormalizedLargeImagePayload(imageBytes)
		cfgUnrelated := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "not-this-model"}},
					Params: map[string]any{"audit_flag": true},
				}},
			},
		}
		req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9242-paths"}},
		}

		benchServer := newCodexMockSSEServer(nil)
		defer benchServer.Close()
		benchAuth := newCodexSignatureTestAuth(benchServer.URL)
		exec := NewCodexExecutor(cfgUnrelated)
		resExec := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := exec.Execute(context.Background(), benchAuth, req, opts); errBench != nil {
					b.Fatalf("Execute: %v", errBench)
				}
			}
		})
		if resExec.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("unrelated override 4 MiB Execute allocated %d B/op, want <= %d", resExec.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}

		wsExec := NewCodexWebsocketsExecutor(cfgUnrelated)
		wsAuth := newCodexSignatureTestAuth("https://api.openai.com/v1")
		resWS := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, errBench := wsExec.prepareCodexWebsocketStream(context.Background(), wsAuth, req, opts); errBench != nil {
					b.Fatalf("prepareCodexWebsocketStream: %v", errBench)
				}
			}
		})
		if resWS.AllocedBytesPerOp() > maxSingleSerializationBytes {
			t.Fatalf("unrelated override 4 MiB prepareCodexWebsocketStream allocated %d B/op, want <= %d", resWS.AllocedBytesPerOp(), maxSingleSerializationBytes)
		}
	})

	t.Run("stream_matching_default_preserves_original_value_semantics", func(t *testing.T) {
		cfgDefault := &config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.4"}},
					Params: map[string]any{"service_tier": "priority", "parallel_tool_calls": false},
				}},
			},
		}
		var gotBody []byte
		captureServer := newCodexMockSSEServer(func(b []byte) { gotBody = b })
		defer captureServer.Close()
		payload := []byte(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
		exec := NewCodexExecutor(cfgDefault)
		sr, errStream := exec.ExecuteStream(context.Background(), newCodexSignatureTestAuth(captureServer.URL), cliproxyexecutor.Request{
			Model:   "gpt-5.4",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			Headers:         http.Header{"Session-Id": {"sess-9242-default"}},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream matching default: %v", errStream)
		}
		drainStream(t, sr)
		if got := ojson.GetBytesNoCopy(gotBody, "service_tier").String(); got != "priority" {
			t.Fatalf("service_tier = %q, want priority", got)
		}
		if !ojson.GetBytesNoCopy(gotBody, "parallel_tool_calls").Bool() {
			t.Fatalf("expected original parallel_tool_calls=true to be preserved over default")
		}
	})
}

func BenchmarkCodexResponsesEndToEndPrep_Minimal_8MiBImage(b *testing.B) {
	payload := makeCodexMinimalLargeImagePayload(8 << 20)
	server := newCodexMockSSEServer(nil)
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(server.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9190-min"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			b.Fatalf("Execute: %v", errExec)
		}
	}
}

func BenchmarkCodexResponsesEndToEndPrep_SystemMessage_8MiBImage(b *testing.B) {
	payload := makeCodexSystemAndUnsupportedFieldsLargeImagePayload(8 << 20)
	server := newCodexMockSSEServer(nil)
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(server.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9190-sys"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			b.Fatalf("Execute: %v", errExec)
		}
	}
}

func BenchmarkCodexResponsesStreamPrep_SystemMessage_8MiBImage(b *testing.B) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(8<<20, false)
	server := newCodexMockSSEServer(nil)
	defer server.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(server.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9190-stream"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sr, errExec := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errExec != nil {
			b.Fatalf("ExecuteStream: %v", errExec)
		}
		if sr != nil && sr.Chunks != nil {
			for range sr.Chunks {
			}
		}
	}
}

func BenchmarkCodexResponsesWebsocketPrep_SystemMessage_8MiBImage(b *testing.B) {
	payload := makeCodexLargeResponsesReasoningAndImagePayload(8<<20, false)
	wsExec := NewCodexWebsocketsExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth("https://api.openai.com/v1")
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9190-ws"}},
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, errPrep := wsExec.prepareCodexWebsocketStream(context.Background(), auth, req, opts); errPrep != nil {
			b.Fatalf("prepareCodexWebsocketStream: %v", errPrep)
		}
	}
}
