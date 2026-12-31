package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func makeCodexMultiImageResponsesPayload(imageCount, bytesPerImage int) []byte {
	var b strings.Builder
	b.Grow(imageCount*(bytesPerImage+96) + 512)
	b.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":[`)
	img := strings.Repeat("Q", bytesPerImage)
	for i := 0; i < imageCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"input_image","image_url":"data:image/png;base64,`)
		b.WriteString(img)
		b.WriteString(`"}`)
	}
	b.WriteString(`]}]}`)
	return []byte(b.String())
}

func TestCodexExecutorStreamUploadAvoidsCoexistingSerializedBody(t *testing.T) {
	const (
		imageCount    = 16
		bytesPerImage = 1 << 20
		totalImages   = imageCount * bytesPerImage
	)

	cases := []struct {
		name    string
		payload func() []byte
	}{
		{
			name: "normalized_multi_image",
			payload: func() []byte {
				return makeCodexMultiImageResponsesPayload(imageCount, bytesPerImage)
			},
		},
		{
			name: "mutated_system_reasoning_and_id",
			payload: func() []byte {
				return makeCodexLargeResponsesReasoningAndImagePayload(totalImages, false)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := tc.payload()

			// Capture the exact outbound bytes and Content-Length in a reference pass.
			var (
				gotContentLength int64
				gotEncoding      string
				gotHash          [32]byte
				gotByteCount     int64
				heapAfterDrain   uint64
			)
			probeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotContentLength = r.ContentLength
				gotEncoding = r.Header.Get("Content-Encoding")
				hasher := sha256.New()
				n, errCopy := io.Copy(hasher, r.Body)
				if errCopy != nil {
					t.Errorf("drain request body: %v", errCopy)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				gotByteCount = n
				copy(gotHash[:], hasher.Sum(nil))

				// Measure live heap after the upstream drained the upload and before
				// sending any response headers, while the caller retains payload.
				runtime.GC()
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				heapAfterDrain = ms.HeapAlloc

				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_9243\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
			}))
			defer probeServer.Close()

			exec := NewCodexExecutor(&config.Config{})
			auth := newCodexSignatureTestAuth(probeServer.URL)
			req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
			opts := cliproxyexecutor.Options{
				Stream:          true,
				SourceFormat:    sdktranslator.FormatOpenAIResponse,
				OriginalRequest: payload,
				Headers:         http.Header{"Session-Id": {"sess-9243-" + tc.name}},
			}

			runtime.GC()
			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			streamRes, errStream := exec.ExecuteStream(t.Context(), auth, req, opts)
			if errStream != nil {
				t.Fatalf("ExecuteStream: %v", errStream)
			}
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error: %v", chunk.Err)
				}
			}
			runtime.KeepAlive(payload)

			if gotEncoding != "" {
				t.Fatalf("Content-Encoding = %q, want empty on uncompressed path", gotEncoding)
			}
			if gotContentLength <= totalImages || gotContentLength != gotByteCount {
				t.Fatalf("Content-Length = %d, drained = %d (want exact > %d)", gotContentLength, gotByteCount, totalImages)
			}

			// Verify exact wire byte parity independently: capture full uploaded bytes,
			// confirm valid JSON + exact Content-Length + preserved payload content, and
			// compare cacheHelperDoc's materialized doc.Bytes() against streamed httpReq.Body.
			var capturedWire []byte
			verifyServer := newCodexMockSSEServer(func(b []byte) { capturedWire = b })
			defer verifyServer.Close()
			verifyRes, errVerify := exec.ExecuteStream(t.Context(), newCodexSignatureTestAuth(verifyServer.URL), req, opts)
			if errVerify != nil {
				t.Fatalf("verify ExecuteStream: %v", errVerify)
			}
			for chunk := range verifyRes.Chunks {
				if chunk.Err != nil {
					t.Fatalf("verify chunk error: %v", chunk.Err)
				}
			}
			if !ojson.ValidBytes(capturedWire) {
				t.Fatal("captured wire body is not valid JSON")
			}
			if int64(len(capturedWire)) != gotContentLength || sha256.Sum256(capturedWire) != gotHash {
				t.Fatalf("wire length/hash mismatch: len=%d Content-Length=%d", len(capturedWire), gotContentLength)
			}
			if ojson.GetBytesNoCopy(capturedWire, "model").String() != "gpt-5.4" ||
				ojson.GetBytesNoCopy(capturedWire, "store").Type != ojson.False ||
				ojson.GetBytesNoCopy(capturedWire, "stream").Type != ojson.True ||
				!ojson.GetBytesNoCopy(capturedWire, "input.0").Exists() {
				t.Fatalf("unexpected finalized wire fields: model=%q store=%s stream=%s", ojson.GetBytesNoCopy(capturedWire, "model").String(), ojson.GetBytesNoCopy(capturedWire, "store").Raw, ojson.GetBytesNoCopy(capturedWire, "stream").Raw)
			}
			refDoc := ojson.NewDoc(payload)
			if errSet := refDoc.Set("instructions", ""); errSet != nil {
				t.Fatalf("refDoc.Set instructions: %v", errSet)
			}
			if errSet := refDoc.Set("store", false); errSet != nil {
				t.Fatalf("refDoc.Set store: %v", errSet)
			}
			refReq, refRawBytes, errRef := exec.cacheHelperDoc(t.Context(), opts.SourceFormat, probeServer.URL+"/responses", req, refDoc, auth, opts.Headers)
			if errRef != nil {
				t.Fatalf("cacheHelperDoc: %v", errRef)
			}
			streamedRef, errStreamRef := io.ReadAll(refReq.Body)
			if errClose := refReq.Body.Close(); errClose != nil {
				t.Fatalf("refReq.Body.Close: %v", errClose)
			}
			if errStreamRef != nil {
				t.Fatalf("io.ReadAll(refReq.Body): %v", errStreamRef)
			}
			if refReq.ContentLength != int64(len(refRawBytes)) || !bytes.Equal(streamedRef, refRawBytes) {
				t.Fatalf("streamed doc body diverged from doc.Bytes(): ContentLength=%d streamed=%d raw=%d", refReq.ContentLength, len(streamedRef), len(refRawBytes))
			}

			var liveDelta uint64
			if heapAfterDrain > before.HeapAlloc {
				liveDelta = heapAfterDrain - before.HeapAlloc
			}
			t.Logf("%s: before=%d afterDrain=%d liveDelta=%d (input=%d)", tc.name, before.HeapAlloc, heapAfterDrain, liveDelta, len(payload))
			if liveDelta > totalImages/4 {
				t.Fatalf("live heap grew by %d bytes while draining %d-byte upload (want <= %d): original and serialized bodies coexisted", liveDelta, len(payload), totalImages/4)
			}

			// Deterministic allocation check via benchmark on a discard upstream.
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
					for chunk := range sr.Chunks {
						if chunk.Err != nil {
							b.Fatalf("chunk: %v", chunk.Err)
						}
					}
				}
			})
			if res.N == 0 {
				t.Fatal("benchmark did not execute any iterations")
			}
			const maxAllowedAlloc = 2 << 20
			t.Logf("%s: benchmark allocs = %d B/op (%d allocs/op)", tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp())
			if res.AllocedBytesPerOp() > maxAllowedAlloc {
				t.Fatalf("ExecuteStream allocated %d B/op for %d-byte payload, want <= %d B/op", res.AllocedBytesPerOp(), len(payload), maxAllowedAlloc)
			}
		})
	}
}

func TestCodexExecutorNonStreamUploadAvoidsFullBodyCopy(t *testing.T) {
	const totalImages = 8 << 20
	payload := makeCodexMultiImageResponsesPayload(8, 1<<20)

	benchServer := newCodexMockSSEServer(nil)
	defer benchServer.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(benchServer.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9243-nonstream"}},
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
				b.Fatalf("Execute: %v", errExec)
			}
		}
	})
	if res.N == 0 {
		t.Fatal("benchmark did not execute any iterations")
	}
	const maxAllowedAlloc = 2 << 20
	t.Logf("nonstream 8 MiB Execute allocs = %d B/op (%d allocs/op)", res.AllocedBytesPerOp(), res.AllocsPerOp())
	if res.AllocedBytesPerOp() > maxAllowedAlloc {
		t.Fatalf("Execute allocated %d B/op for %d-byte payload, want <= %d B/op", res.AllocedBytesPerOp(), totalImages, maxAllowedAlloc)
	}
}

func TestCodexExecutorStreamDeferredCaptureAvoidsExtraFullBodyCopy(t *testing.T) {
	const totalImages = 34 << 20 // exceeds 32 MiB MaxDeferredAPIRequestBodyBytes
	payload := makeCodexMultiImageResponsesPayload(34, 1<<20)

	benchServer := newCodexMockSSEServer(nil)
	defer benchServer.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(benchServer.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Headers:         http.Header{"Session-Id": {"sess-9243-deferred"}},
	}

	// Verify deferred capture still records exact bounded prefix and truncation marker.
	capture := logging.NewDeferredAPICapture()
	defer capture.Close()
	ctx := logging.WithDeferredAPICapture(t.Context(), capture)
	sr, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream: %v", errStream)
	}
	for chunk := range sr.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk: %v", chunk.Err)
		}
	}
	rendered := capture.RenderAPIRequests()
	wantMarker := fmt.Sprintf("[API REQUEST BODY TRUNCATED: captured first %d bytes]", logging.MaxDeferredAPIRequestBodyBytes)
	if !bytes.Contains(rendered, []byte(wantMarker)) {
		t.Fatalf("deferred capture missing truncation marker %q", wantMarker)
	}

	// Benchmark allocations with deferred capture active: should only allocate the
	// bounded 32 MiB capture slice, not an additional 34 MiB doc.Bytes() copy.
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			capIter := logging.NewDeferredAPICapture()
			iterCtx := logging.WithDeferredAPICapture(context.Background(), capIter)
			streamRes, errIter := exec.ExecuteStream(iterCtx, auth, req, opts)
			if errIter != nil {
				capIter.Close()
				b.Fatalf("ExecuteStream: %v", errIter)
			}
			for chunk := range streamRes.Chunks {
				if chunk.Err != nil {
					capIter.Close()
					b.Fatalf("chunk: %v", chunk.Err)
				}
			}
			capIter.Close()
		}
	})
	if res.N == 0 {
		t.Fatal("benchmark did not execute any iterations")
	}
	// Bounded 32 MiB capture + <= 4 MiB overhead (previously ~66+ MiB due to doc.Bytes() + 32 MiB capture).
	const maxAllowedAlloc = logging.MaxDeferredAPIRequestBodyBytes + (4 << 20)
	t.Logf("deferred capture 34 MiB ExecuteStream allocs = %d B/op (%d allocs/op)", res.AllocedBytesPerOp(), res.AllocsPerOp())
	if res.AllocedBytesPerOp() > maxAllowedAlloc {
		t.Fatalf("ExecuteStream with deferred capture allocated %d B/op, want <= %d B/op (extra full-body serialization still present)", res.AllocedBytesPerOp(), maxAllowedAlloc)
	}
}

func TestCodexExecutorStreamUploadCompressionAndFallbackParity(t *testing.T) {
	cfg := &config.Config{
		Codex: config.CodexConfig{UpstreamRequestCompression: true},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*"}},
				Params: map[string]any{"audit.-1": "once"},
			}},
		},
	}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "test-oauth-token"}}
	payload := []byte(`{"model":"gpt-5.4","stream":true,"store":false,"input":[{"type":"message","role":"user","content":"` + strings.Repeat("compressible codex payload ", 400) + `"}]}`)

	var (
		attempt        int
		firstDecoded   []byte
		firstEncoding  string
		secondRaw      []byte
		secondEncoding string
		secondCL       int64
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempt++
		wire, errRead := io.ReadAll(r.Body)
		if errClose := r.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
		if errRead != nil {
			return nil, errRead
		}
		if attempt == 1 {
			firstEncoding = r.Header.Get("Content-Encoding")
			dec, errDec := zstd.NewReader(nil)
			if errDec != nil {
				return nil, errDec
			}
			defer dec.Close()
			var errDecode error
			firstDecoded, errDecode = dec.DecodeAll(wire, nil)
			if errDecode != nil {
				return nil, errDecode
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unsupported encoding"}}`)),
				Request:    r,
			}, nil
		}
		secondEncoding = r.Header.Get("Content-Encoding")
		secondCL = r.ContentLength
		secondRaw = wire
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_zstd_fb\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[]}}\n\n")),
			Request:    r,
		}, nil
	})

	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	}
	res, errStream := NewCodexExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream: %v", errStream)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk: %v", chunk.Err)
		}
	}
	if attempt != 2 {
		t.Fatalf("attempt = %d, want 2 (zstd + plain retry)", attempt)
	}
	if firstEncoding != "zstd" {
		t.Fatalf("first Content-Encoding = %q, want zstd", firstEncoding)
	}
	if secondEncoding != "" {
		t.Fatalf("second Content-Encoding = %q, want empty", secondEncoding)
	}
	if secondCL != int64(len(secondRaw)) {
		t.Fatalf("second Content-Length = %d, want %d", secondCL, len(secondRaw))
	}
	if !bytes.Equal(firstDecoded, secondRaw) {
		t.Fatalf("zstd decoded body (%d B) != uncompressed retry body (%d B)", len(firstDecoded), len(secondRaw))
	}
	if gotAudit := ojson.GetBytesNoCopy(secondRaw, "audit").Raw; gotAudit != `["once"]` {
		t.Fatalf("payload override rule ran wrong number of times: audit=%s", gotAudit)
	}
}

func TestCodexExecutorStreamPayloadRulesFinalBarrier(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Default: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*"}},
				Params: map[string]any{"service_tier": "priority"},
			}},
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*"}},
				Params: map[string]any{
					"input.-1": map[string]any{
						"type":      "configuration_update",
						"reasoning": map[string]any{"effort": "xhigh"},
					},
				},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "*"}},
				Params: []string{"metadata.drop_me"},
			}},
		},
	}

	usageCapture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 2)}
	coreusage.RegisterNamedPlugin(t.Name(), usageCapture)
	defer coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{})

	var (
		capturedWire        []byte
		capturedRoutingHint string
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var errRead error
		capturedWire, errRead = io.ReadAll(r.Body)
		if errClose := r.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
		if errRead != nil {
			return nil, errRead
		}
		capturedRoutingHint = r.Header.Get(codexRoutingHintHeader)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_rules\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-5.4\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")),
			Request:    r,
		}, nil
	})

	ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", rt)
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "test-oauth-token"}}
	payload := []byte(`{"model":"gpt-5.4","stream":true,"store":false,"metadata":{"drop_me":"secret","keep":"yes"},"input":[{"type":"message","role":"user","content":"hi"}]}`)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	}

	res, errStream := NewCodexExecutor(cfg).ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream: %v", errStream)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk: %v", chunk.Err)
		}
	}

	if ojson.GetBytesNoCopy(capturedWire, "metadata.drop_me").Exists() {
		t.Fatalf("filtered field metadata.drop_me leaked into wire payload: %s", capturedWire)
	}
	if ojson.GetBytesNoCopy(capturedWire, "metadata.keep").String() != "yes" {
		t.Fatalf("expected metadata.keep preserved: %s", capturedWire)
	}
	if ojson.GetBytesNoCopy(capturedWire, "service_tier").String() != "priority" {
		t.Fatalf("expected default service_tier=priority: %s", capturedWire)
	}
	if !strings.Contains(capturedRoutingHint, ";tier=priority") {
		t.Fatalf("routing hint %q missing post-finalization tier=priority", capturedRoutingHint)
	}
	rec := usageCapture.await(t)
	if rec.ReasoningEffort != "xhigh" {
		t.Fatalf("usage reasoning_effort = %q, want xhigh from payload-mutated configuration_update", rec.ReasoningEffort)
	}
	if rec.EffectiveServiceTier != "priority" {
		t.Fatalf("usage effective_service_tier = %q, want priority", rec.EffectiveServiceTier)
	}
}

func TestCodexExecutorCompactUploadAvoidsFullBodyCopy(t *testing.T) {
	const totalImages = 8 << 20
	payload := makeCodexMultiImageResponsesPayload(8, 1<<20)

	compactServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, errCopy := io.Copy(io.Discard, r.Body); errCopy != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_compact","object":"response.compaction","output":[]}`)
	}))
	defer compactServer.Close()

	exec := NewCodexExecutor(&config.Config{})
	auth := newCodexSignatureTestAuth(compactServer.URL)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Alt:             "responses/compact",
		Headers:         http.Header{"Session-Id": {"sess-9243-compact"}},
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
				b.Fatalf("compact Execute: %v", errExec)
			}
		}
	})
	if res.N == 0 {
		t.Fatal("benchmark did not execute any iterations")
	}
	const maxAllowedAlloc = 2 << 20
	t.Logf("compact 8 MiB Execute allocs = %d B/op (%d allocs/op)", res.AllocedBytesPerOp(), res.AllocsPerOp())
	if res.AllocedBytesPerOp() > maxAllowedAlloc {
		t.Fatalf("compact Execute allocated %d B/op for %d-byte payload, want <= %d B/op", res.AllocedBytesPerOp(), totalImages, maxAllowedAlloc)
	}
}

func TestCodexExecutorCompactRetainsOpenAIReasoningEffortFallback(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*"}},
				Params: map[string]any{"reasoning_effort": "high"},
			}},
		},
	}
	usageCapture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 2)}
	coreusage.RegisterNamedPlugin(t.Name(), usageCapture)
	defer coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{})

	compactServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, errCopy := io.Copy(io.Discard, r.Body); errCopy != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_compact_effort","object":"response.compaction","output":[],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}`)
	}))
	defer compactServer.Close()

	ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":"compact me"}]}`)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Alt:             "responses/compact",
	}
	if _, errExec := NewCodexExecutor(cfg).Execute(ctx, newCodexSignatureTestAuth(compactServer.URL), req, opts); errExec != nil {
		t.Fatalf("compact Execute: %v", errExec)
	}
	rec := usageCapture.await(t)
	if rec.ReasoningEffort != "high" {
		t.Fatalf("compact usage reasoning_effort = %q, want high", rec.ReasoningEffort)
	}
}
