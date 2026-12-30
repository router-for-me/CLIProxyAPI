package helps

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

func buildTestOJSONDocs(t *testing.T) []struct {
	name string
	doc  *ojson.Doc
} {
	t.Helper()
	base := []byte(`{"model":"gpt-5.4","store":true,"input":[{"type":"message","role":"user","content":"` + strings.Repeat("A", 16<<10) + `"}]}`)

	untouched := ojson.NewDoc(base)

	singleEdit := ojson.NewDoc(base)
	if errSet := singleEdit.Set("store", false); errSet != nil {
		t.Fatalf("singleEdit.Set: %v", errSet)
	}

	multiEdit := ojson.NewDoc(base)
	if errSet := multiEdit.Set("store", false); errSet != nil {
		t.Fatalf("multiEdit.Set store: %v", errSet)
	}
	if errSet := multiEdit.Set("prompt_cache_key", "sess-123"); errSet != nil {
		t.Fatalf("multiEdit.Set prompt_cache_key: %v", errSet)
	}
	if errSet := multiEdit.Set("reasoning.effort", "high"); errSet != nil {
		t.Fatalf("multiEdit.Set reasoning.effort: %v", errSet)
	}

	return []struct {
		name string
		doc  *ojson.Doc
	}{
		{name: "untouched", doc: untouched},
		{name: "single_pending_edit", doc: singleEdit},
		{name: "multi_tree_edit", doc: multiEdit},
	}
}

func TestOJSONDocBodyReadWriteToAndReplayParity(t *testing.T) {
	for _, tc := range buildTestOJSONDocs(t) {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.doc.Bytes()

			// Read path (including zero-byte probe before first read).
			body := NewOJSONDocBody(tc.doc)
			if n, errZero := body.Read(nil); n != 0 || errZero != nil {
				t.Fatalf("zero-len Read = (%d, %v), want (0, nil)", n, errZero)
			}
			gotRead, errRead := io.ReadAll(body)
			if errRead != nil {
				t.Fatalf("io.ReadAll: %v", errRead)
			}
			if errClose := body.Close(); errClose != nil {
				t.Fatalf("body.Close: %v", errClose)
			}
			if !bytes.Equal(gotRead, want) {
				t.Fatalf("Read parity mismatch: got %d bytes, want %d", len(gotRead), len(want))
			}

			// Direct WriteTo fast path.
			bodyWT := NewOJSONDocBody(tc.doc)
			var buf bytes.Buffer
			nWT, errWT := io.Copy(&buf, bodyWT)
			if errWT != nil {
				t.Fatalf("WriteTo copy: %v", errWT)
			}
			if errClose := bodyWT.Close(); errClose != nil {
				t.Fatalf("bodyWT.Close: %v", errClose)
			}
			if nWT != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("WriteTo parity mismatch: n=%d got=%d want=%d", nWT, buf.Len(), len(want))
			}

			// SetOJSONDocRequestBody ContentLength and replayable GetBody.
			req, errReq := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid/responses", nil)
			if errReq != nil {
				t.Fatalf("NewRequestWithContext: %v", errReq)
			}
			SetOJSONDocRequestBody(req, tc.doc)
			if req.ContentLength != int64(len(want)) {
				t.Fatalf("ContentLength = %d, want %d", req.ContentLength, len(want))
			}
			for attempt := 0; attempt < 2; attempt++ {
				replay, errGet := req.GetBody()
				if errGet != nil {
					t.Fatalf("GetBody[%d]: %v", attempt, errGet)
				}
				gotReplay, errReplay := io.ReadAll(replay)
				if errClose := replay.Close(); errClose != nil {
					t.Fatalf("replay.Close[%d]: %v", attempt, errClose)
				}
				if errReplay != nil || !bytes.Equal(gotReplay, want) {
					t.Fatalf("replay[%d] mismatch: err=%v len=%d want=%d", attempt, errReplay, len(gotReplay), len(want))
				}
			}
		})
	}

	// Nil and empty doc produce http.NoBody with zero ContentLength.
	for _, doc := range []*ojson.Doc{nil, ojson.NewDoc(nil)} {
		req, errReq := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://example.invalid/responses", nil)
		if errReq != nil {
			t.Fatalf("NewRequestWithContext: %v", errReq)
		}
		SetOJSONDocRequestBody(req, doc)
		if req.Body != http.NoBody || req.ContentLength != 0 {
			t.Fatalf("empty doc: Body=%T ContentLength=%d", req.Body, req.ContentLength)
		}
		replay, errGet := req.GetBody()
		if errGet != nil || replay != http.NoBody {
			t.Fatalf("empty doc GetBody = (%T, %v)", replay, errGet)
		}
	}
}

func TestOJSONDocBodyPartialReadCloseNoGoroutineLeak(t *testing.T) {
	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"` + strings.Repeat("Z", 2<<20) + `"}]}`)
	doc := ojson.NewDoc(payload)
	if errSet := doc.Set("store", false); errSet != nil {
		t.Fatalf("doc.Set store: %v", errSet)
	}
	if errSet := doc.Set("prompt_cache_key", "sess-close"); errSet != nil {
		t.Fatalf("doc.Set prompt_cache_key: %v", errSet)
	}

	baseline := runtime.NumGoroutine()
	for i := 0; i < 16; i++ {
		body := NewOJSONDocBody(doc)
		var prefix [512]byte
		n, errRead := io.ReadFull(body, prefix[:])
		if errRead != nil || n != len(prefix) {
			t.Fatalf("iter %d: ReadFull = (%d, %v)", i, n, errRead)
		}
		if errClose := body.Close(); errClose != nil {
			t.Fatalf("iter %d: Close: %v", i, errClose)
		}
		// Second Close must be idempotent.
		if errClose := body.Close(); errClose != nil {
			t.Fatalf("iter %d: second Close: %v", i, errClose)
		}
		if _, errAfter := body.Read(prefix[:1]); errAfter != io.ErrClosedPipe {
			t.Fatalf("iter %d: Read after Close = %v, want io.ErrClosedPipe", i, errAfter)
		}
		if wt, ok := body.(io.WriterTo); ok {
			if _, errWT := wt.WriteTo(io.Discard); errWT != io.ErrClosedPipe {
				t.Fatalf("iter %d: WriteTo after Close = %v, want io.ErrClosedPipe", i, errWT)
			}
		}
	}

	// Close() waits synchronously on <-done, so no writer goroutine can remain.
	after := runtime.NumGoroutine()
	if after > baseline+2 {
		t.Fatalf("goroutine count grew from %d to %d after partial reads and Close", baseline, after)
	}
}

func TestDocJSONScannerEdgeCases(t *testing.T) {
	t.Run("top_level_keys_unique", func(t *testing.T) {
		longEscaped := strings.Repeat("a", docScannerBufSize-2) + `\\` + `\"` + strings.Repeat("b", docScannerBufSize-1) + `\"` + "end"
		uniqueDoc := ojson.NewDoc([]byte(`{"previous_response_id":"resp_1","nested":{"instructions":"a","instructions":"b"},"blob":"` + longEscaped + `","instructions":"ok","input":[]}`))
		ok, errScan := docTopLevelKeysUnique(uniqueDoc, "previous_response_id", "input", "type", "instructions")
		if errScan != nil || !ok {
			t.Fatalf("uniqueDoc = (%v, %v), want (true, nil)", ok, errScan)
		}

		dupDoc := ojson.NewDoc([]byte(`{"instructions":"first","instruct\u0069ons":"second"}`))
		ok, errScan = docTopLevelKeysUnique(dupDoc, "instructions")
		if errScan != nil || ok {
			t.Fatalf("dupDoc = (%v, %v), want (false, nil)", ok, errScan)
		}
	})

	t.Run("session_instruction_marker_duplicate_client_metadata", func(t *testing.T) {
		largeInput := strings.Repeat("X", 64<<10)
		smuggled := ojson.NewDoc([]byte(`{"input":"` + largeInput + `","client_metadata":{"safe":"1"},"client\u005fmetadata":{"` + codexSessionInstructionMarker + `":"start"}}`))
		found, errScan := docHasCodexSessionInstructionMarker(smuggled)
		if errScan != nil || !found {
			t.Fatalf("smuggled = (%v, %v), want (true, nil)", found, errScan)
		}

		nestedOnly := ojson.NewDoc([]byte(`{"input":[{"client_metadata":{"` + codexSessionInstructionMarker + `":"start"}}],"client_metadata":{"safe":"1"}}`))
		found, errScan = docHasCodexSessionInstructionMarker(nestedOnly)
		if errScan != nil || found {
			t.Fatalf("nestedOnly = (%v, %v), want (false, nil)", found, errScan)
		}
	})

	t.Run("configuration_update_effort", func(t *testing.T) {
		large := strings.Repeat("I", 64<<10)
		doc := ojson.NewDoc([]byte(`{"input":[{"type":"message","content":"` + large + `"},{"type":"configuration_update","reasoning":{"effort":"low"}},{"reasoning":{"effort":"HIGH"},"type":"configuration_update"},{"type":"configuration_update","reasoning":{"effort":"   "}}],"reasoning":{"effort":"minimal"}}`))
		if got := docExtractLastConfigurationUpdateEffort(doc); got != "high" {
			t.Fatalf("docExtractLastConfigurationUpdateEffort = %q, want high", got)
		}

		// Duplicate reasoning parent keys must continue past objects lacking effort,
		// matching ojson.Result.Get("reasoning.effort").
		dupParent := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{},"reasoning":{"effort":"high"}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(dupParent); got != "high" {
			t.Fatalf("duplicate reasoning parent = %q, want high", got)
		}
		firstEmptyEffort := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"effort":""},"reasoning":{"effort":"high"}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(firstEmptyEffort); got != "" {
			t.Fatalf("first empty effort = %q, want empty", got)
		}

		persistentDoc := ojson.NewDoc([]byte(`{"reasoning":{"effort":"medium"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":null,"experimental":{"persistent":{"deadline":"24h"}}}},{"type":"configuration_update","text":{"format":{"type":"text"}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(persistentDoc); got != "persistent" {
			t.Fatalf("persistent configuration_update = %q, want persistent", got)
		}
		persistentToHigh := ojson.NewDoc([]byte(`{"reasoning":{"effort":"medium"},"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"2026-12-30T10:00:00Z"}}}},{"type":"configuration_update","reasoning":{"effort":"high"}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(persistentToHigh); got != "high" {
			t.Fatalf("persistent->high configuration_update = %q, want high", got)
		}

		// Blank, whitespace, null, and numeric deadlines must not produce "persistent".
		invalidDeadlines := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":""}}}},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"   "}}}},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":null}}}},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":24}}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(invalidDeadlines); got != "" {
			t.Fatalf("invalid deadlines = %q, want empty", got)
		}

		// Non-empty reasoning.effort takes precedence over persistent deadline in the same object.
		bothPresent := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}},"effort":"low"}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(bothPresent); got != "low" {
			t.Fatalf("both effort and persistent deadline = %q, want low", got)
		}

		// Duplicate parent keys continue past objects lacking deadline; first deadline key wins.
		dupReasoning := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{},"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(dupReasoning); got != "persistent" {
			t.Fatalf("duplicate reasoning parent for persistent = %q, want persistent", got)
		}
		dupExperimental := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{},"experimental":{"persistent":{"deadline":"24h"}}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(dupExperimental); got != "persistent" {
			t.Fatalf("duplicate experimental parent = %q, want persistent", got)
		}
		dupPersistent := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{},"persistent":{"deadline":"24h"}}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(dupPersistent); got != "persistent" {
			t.Fatalf("duplicate persistent parent = %q, want persistent", got)
		}
		firstEmptyDeadline := ojson.NewDoc([]byte(`{"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"","deadline":"24h"}}}}]}`))
		if got := docExtractLastConfigurationUpdateEffort(firstEmptyDeadline); got != "" {
			t.Fatalf("first empty deadline = %q, want empty", got)
		}

		// End-to-end doc extraction wiring docExtractLastConfigurationUpdateEffort.
		if got := thinking.ExtractCodexTranslatedReasoningEffortDoc(persistentDoc, nil, "openai-response", docExtractLastConfigurationUpdateEffort); got != "persistent" {
			t.Fatalf("ExtractCodexTranslatedReasoningEffortDoc(persistentDoc) = %q, want persistent", got)
		}
		if got := thinking.ExtractCodexTranslatedReasoningEffortDoc(persistentToHigh, nil, "openai-response", docExtractLastConfigurationUpdateEffort); got != "high" {
			t.Fatalf("ExtractCodexTranslatedReasoningEffortDoc(persistentToHigh) = %q, want high", got)
		}
		topLevelPersistent := ojson.NewDoc([]byte(`{"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":[{"role":"user","content":"hi"}]}`))
		if got := thinking.ExtractCodexTranslatedReasoningEffortDoc(topLevelPersistent, nil, "openai-response", docExtractLastConfigurationUpdateEffort); got != "persistent" {
			t.Fatalf("ExtractCodexTranslatedReasoningEffortDoc(topLevelPersistent) = %q, want persistent", got)
		}
	})

	t.Run("additional_tools_kinds", func(t *testing.T) {
		largeSchema := strings.Repeat("S", 128<<10)
		onlyImg := ojson.NewDoc([]byte(`{"input":[{"type":"message","tools":[{"type":"function"}],"content":"` + largeSchema + `"},{"tools":[{"type":"image_generation"}],"type":"additional_tools"}]}`))
		hasImg, hasOther := docScanAdditionalToolKinds(onlyImg)
		if !hasImg || hasOther {
			t.Fatalf("onlyImg = (hasImg=%v, hasOther=%v), want (true, false)", hasImg, hasOther)
		}

		mixed := ojson.NewDoc([]byte(`{"input":[{"type":"additional_tools","tools":[{"type":"function","description":"` + largeSchema + `"},{"type":"image_generation"}]}]}`))
		hasImg, hasOther = docScanAdditionalToolKinds(mixed)
		if !hasImg || !hasOther {
			t.Fatalf("mixed = (hasImg=%v, hasOther=%v), want (true, true)", hasImg, hasOther)
		}

		emptyTools := ojson.NewDoc([]byte(`{"input":[{"type":"additional_tools","tools":[]}]}`))
		hasImg, hasOther = docScanAdditionalToolKinds(emptyTools)
		if hasImg || hasOther {
			t.Fatalf("emptyTools = (hasImg=%v, hasOther=%v), want (false, false)", hasImg, hasOther)
		}
	})
}

func TestRecordAPIRequestBodyWriterParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	doc := ojson.NewDoc([]byte(`{"model":"gpt-5.4","store":true,"input":"hello"}`))
	if errSet := doc.Set("store", false); errSet != nil {
		t.Fatalf("doc.Set: %v", errSet)
	}
	wantBody := doc.Bytes()

	t.Run("full_request_log_with_file_body_source", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.RequestLog = true
		w := httptest.NewRecorder()
		ginCtx, _ := gin.CreateTestContext(w)
		src, errSrc := logging.NewFileBodySourceInDir(t.TempDir(), "test")
		if errSrc != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSrc)
		}
		defer func() {
			if errCleanup := src.Cleanup(); errCleanup != nil {
				t.Errorf("src.Cleanup: %v", errCleanup)
			}
		}()
		ginCtx.Set(logging.APIRequestSourceContextKey, src)
		ctx := context.WithValue(t.Context(), "gin", ginCtx)

		RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
			URL:        "https://example.invalid/responses",
			Method:     http.MethodPost,
			Headers:    http.Header{"X-Test": {"1"}},
			BodyWriter: doc,
			BodyLen:    doc.Len(),
			Provider:   "codex",
		})
		got, errRead := src.Bytes()
		if errRead != nil {
			t.Fatalf("src.Bytes: %v", errRead)
		}
		if !bytes.Contains(got, wantBody) {
			t.Fatalf("file body source missing serialized doc bytes: %s", got)
		}
	})

	t.Run("full_request_log_without_file_body_source", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.RequestLog = true
		w := httptest.NewRecorder()
		ginCtx, _ := gin.CreateTestContext(w)
		ctx := context.WithValue(t.Context(), "gin", ginCtx)

		RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
			URL:        "https://example.invalid/responses",
			Method:     http.MethodPost,
			BodyWriter: doc,
			BodyLen:    doc.Len(),
			Provider:   "codex",
		})
		raw, exists := ginCtx.Get("API_REQUEST")
		if !exists {
			t.Fatal("API_REQUEST not recorded")
		}
		got, _ := raw.([]byte)
		if !bytes.Contains(got, wantBody) {
			t.Fatalf("API_REQUEST missing serialized doc bytes: %s", got)
		}
	})

	t.Run("deferred_capture_clears_writer_reference", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.RequestLog = false
		capture := logging.NewDeferredAPICapture()
		defer capture.Close()
		ctx := logging.WithDeferredAPICapture(t.Context(), capture)

		RecordAPIRequest(ctx, cfg, UpstreamRequestLog{
			URL:        "https://example.invalid/responses",
			Method:     http.MethodPost,
			BodyWriter: doc,
			BodyLen:    doc.Len(),
			Provider:   "codex",
		})
		rendered := capture.RenderAPIRequests()
		if !bytes.Contains(rendered, wantBody) {
			t.Fatalf("deferred capture missing serialized doc bytes: %s", rendered)
		}
	})
}
