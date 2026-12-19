package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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
