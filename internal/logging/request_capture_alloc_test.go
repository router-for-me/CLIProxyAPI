package logging

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func TestFileBodySourceBytesPreallocatesFromPartSizes(t *testing.T) {
	dir := t.TempDir()
	src, errNew := NewFileBodySourceInDir(dir, "body")
	if errNew != nil {
		t.Fatalf("NewFileBodySourceInDir: %v", errNew)
	}
	defer func() {
		if errCleanup := src.Cleanup(); errCleanup != nil {
			t.Errorf("Cleanup: %v", errCleanup)
		}
	}()

	payload := bytes.Repeat([]byte("M"), 8<<20)
	if errAppend := src.AppendBytes(payload); errAppend != nil {
		t.Fatalf("AppendBytes: %v", errAppend)
	}

	got, errBytes := src.Bytes()
	if errBytes != nil {
		t.Fatalf("Bytes: %v", errBytes)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("Bytes len = %d, want %d", len(got), len(payload))
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out, errBench := src.Bytes()
			if errBench != nil || len(out) != len(payload) {
				b.Fatalf("Bytes failed: len=%d err=%v", len(out), errBench)
			}
		}
	})
	if res.AllocedBytesPerOp() > 10<<20 {
		t.Fatalf("FileBodySource.Bytes allocated %d B/op for 8 MiB file, want <= %d", res.AllocedBytesPerOp(), 10<<20)
	}

	t.Run("multi-part preserves newline separator", func(t *testing.T) {
		multi, errMulti := NewFileBodySourceInDir(t.TempDir(), "multi")
		if errMulti != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errMulti)
		}
		defer func() {
			if errCleanup := multi.Cleanup(); errCleanup != nil {
				t.Errorf("Cleanup: %v", errCleanup)
			}
		}()
		if errPart1 := multi.AppendPart([]byte("part-one")); errPart1 != nil {
			t.Fatalf("AppendPart 1: %v", errPart1)
		}
		if errPart2 := multi.AppendPart([]byte("part-two")); errPart2 != nil {
			t.Fatalf("AppendPart 2: %v", errPart2)
		}
		joined, errRead := multi.Bytes()
		if errRead != nil {
			t.Fatalf("multi.Bytes: %v", errRead)
		}
		var viaWriteTo bytes.Buffer
		if _, errWT := multi.WriteTo(&viaWriteTo); errWT != nil {
			t.Fatalf("WriteTo failed: %v", errWT)
		}
		if !bytes.Equal(joined, viaWriteTo.Bytes()) || string(joined) != "part-one\n\npart-two\n" {
			t.Fatalf("multi.Bytes = %q, want %q", string(joined), viaWriteTo.String())
		}
	})
}

func TestDeferredAPICaptureRenderAPIRequestsSingleAttemptZeroCopy(t *testing.T) {
	entry := bytes.Repeat([]byte("R"), 4<<20)
	capture := NewDeferredAPICapture()
	capture.RecordRequest([]byte("x"), func(_ int, _ time.Time, _ []byte, _, _ bool) DeferredAPIRequest {
		return func() []byte {
			return entry
		}
	})

	rendered := capture.RenderAPIRequests()
	if !bytes.Equal(rendered, entry) {
		t.Fatalf("rendered len = %d, want %d", len(rendered), len(entry))
	}
	if &rendered[0] != &entry[0] {
		t.Fatal("single-attempt RenderAPIRequests copied entry instead of returning it directly")
	}

	t.Run("multi-attempt and omitted marker preserved", func(t *testing.T) {
		multi := NewDeferredAPICapture()
		for i := 0; i < MaxDeferredAPIResponseAttempts+2; i++ {
			multi.RecordRequest([]byte("ab"), func(_ int, _ time.Time, body []byte, _, _ bool) DeferredAPIRequest {
				return func() []byte {
					return append([]byte("req:"), body...)
				}
			})
		}
		out := string(multi.RenderAPIRequests())
		if strings.Count(out, "req:ab") != MaxDeferredAPIResponseAttempts {
			t.Fatalf("rendered attempt count = %d, want %d", strings.Count(out, "req:ab"), MaxDeferredAPIResponseAttempts)
		}
		if !strings.Contains(out, "[API REQUEST ATTEMPTS TRUNCATED: omitted 2 additional attempt(s)]") {
			t.Fatalf("missing omitted marker in %q", out)
		}
	})
}

type testStreamingDeferredRenderer struct {
	header string
	body   []byte
}

func (r *testStreamingDeferredRenderer) WriteTo(w io.Writer) (int64, error) {
	var total int64
	n1, err1 := io.WriteString(w, r.header)
	total += int64(n1)
	if err1 != nil {
		return total, err1
	}
	n2, err2 := w.Write(r.body)
	total += int64(n2)
	if err2 != nil {
		return total, err2
	}
	n3, err3 := io.WriteString(w, "\n\n")
	total += int64(n3)
	return total, err3
}

func (r *testStreamingDeferredRenderer) Render() []byte {
	var buf bytes.Buffer
	_, _ = r.WriteTo(&buf)
	return buf.Bytes()
}

func TestDeferredAPICaptureWriteAPIRequestsToAvoidsLargeAllocationsAndMatchesRender(t *testing.T) {
	capture := NewDeferredAPICapture()
	defer capture.Close()

	largeBody := bytes.Repeat([]byte("R"), 8<<20)
	capture.RecordRequestRenderer(largeBody, func(index int, _ time.Time, body []byte, _, _ bool) DeferredAPIRequestRenderer {
		return &testStreamingDeferredRenderer{
			header: fmt.Sprintf("=== API REQUEST %d ===\nBody:\n", index),
			body:   body,
		}
	})
	capture.RecordRequestRenderer([]byte("second"), func(index int, _ time.Time, body []byte, _, _ bool) DeferredAPIRequestRenderer {
		return &testStreamingDeferredRenderer{
			header: fmt.Sprintf("=== API REQUEST %d ===\nBody:\n", index),
			body:   body,
		}
	})
	// Exercise replace-pending path on the second attempt.
	_, _, replaced, ok := capture.RecordOrReplacePendingRequestRenderer([]byte("second-replaced"), func(index int, _ time.Time, body []byte, _, _ bool) DeferredAPIRequestRenderer {
		return &testStreamingDeferredRenderer{
			header: fmt.Sprintf("=== API REQUEST %d ===\nBody:\n", index),
			body:   body,
		}
	})
	if !ok || !replaced {
		t.Fatalf("RecordOrReplacePendingRequestRenderer ok=%v replaced=%v, want true/true", ok, replaced)
	}

	var streamed bytes.Buffer
	if _, errWrite := capture.WriteAPIRequestsTo(&streamed); errWrite != nil {
		t.Fatalf("WriteAPIRequestsTo: %v", errWrite)
	}
	rendered := capture.RenderAPIRequests()
	if !bytes.Equal(streamed.Bytes(), rendered) {
		t.Fatalf("WriteAPIRequestsTo output differs from RenderAPIRequests (stream=%d render=%d)", streamed.Len(), len(rendered))
	}
	if !bytes.Contains(streamed.Bytes(), []byte("second-replaced")) || bytes.Contains(streamed.Bytes(), []byte("Body:\nsecond\n\n")) {
		t.Fatal("pending renderer replacement did not take effect")
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, errW := capture.WriteAPIRequestsTo(io.Discard); errW != nil {
				b.Fatalf("WriteAPIRequestsTo: %v", errW)
			}
		}
	})
	if res.AllocedBytesPerOp() > 64<<10 {
		t.Fatalf("WriteAPIRequestsTo allocated %d B/op for 8 MiB multi-attempt capture, want <= %d", res.AllocedBytesPerOp(), 64<<10)
	}
}

func TestWritePreformattedAPISectionWithWriterMatchesWriteAPISection(t *testing.T) {
	ts := time.Date(2026, 12, 21, 5, 37, 14, 0, time.UTC)
	cases := []struct {
		name      string
		payload   []byte
		timestamp time.Time
		chunkSize int
	}{
		{name: "prefixed single chunk", payload: []byte("=== API REQUEST 1 ===\nBody:\nhello\n\n"), chunkSize: 1024},
		{name: "prefixed byte by byte", payload: []byte("=== API REQUEST 1 ===\nBody:\nhello\n"), chunkSize: 1},
		{name: "unprefixed single chunk", payload: []byte("plain body"), timestamp: ts, chunkSize: 1024},
		{name: "unprefixed byte by byte", payload: []byte("=== API OTHER\nbody"), timestamp: ts, chunkSize: 1},
		{name: "short payload under prefix len", payload: []byte("=== API"), timestamp: ts, chunkSize: 2},
		{name: "empty payload", payload: nil, chunkSize: 1},
		{name: "only newline payload", payload: []byte("\n"), chunkSize: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var want bytes.Buffer
			if errWant := writeAPISection(&want, "=== API REQUEST ===\n", "=== API REQUEST", tc.payload, tc.timestamp); errWant != nil {
				t.Fatalf("writeAPISection: %v", errWant)
			}
			var got bytes.Buffer
			writer := writerToFunc(func(w io.Writer) (int64, error) {
				var total int64
				for off := 0; off < len(tc.payload); off += tc.chunkSize {
					end := off + tc.chunkSize
					if end > len(tc.payload) {
						end = len(tc.payload)
					}
					n, errW := w.Write(tc.payload[off:end])
					total += int64(n)
					if errW != nil {
						return total, errW
					}
				}
				return total, nil
			})
			if errGot := writePreformattedAPISectionWithWriter(&got, "=== API REQUEST ===\n", "=== API REQUEST", nil, writer, nil, tc.timestamp); errGot != nil {
				t.Fatalf("writePreformattedAPISectionWithWriter: %v", errGot)
			}
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Fatalf("got %q, want %q", got.String(), want.String())
			}
		})
	}
}

type writerToFunc func(io.Writer) (int64, error)

func (f writerToFunc) WriteTo(w io.Writer) (int64, error) {
	return f(w)
}

func BenchmarkFileBodySourceBytes_8MiB(b *testing.B) {
	src, errNew := NewFileBodySourceInDir(b.TempDir(), "bench")
	if errNew != nil {
		b.Fatalf("NewFileBodySourceInDir: %v", errNew)
	}
	defer func() {
		if errCleanup := src.Cleanup(); errCleanup != nil {
			b.Errorf("Cleanup: %v", errCleanup)
		}
	}()
	payload := bytes.Repeat([]byte("M"), 8<<20)
	if errAppend := src.AppendBytes(payload); errAppend != nil {
		b.Fatalf("AppendBytes: %v", errAppend)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, errBytes := src.Bytes()
		if errBytes != nil || len(out) != len(payload) {
			b.Fatalf("Bytes failed: len=%d err=%v", len(out), errBytes)
		}
	}
}

func BenchmarkDeferredAPICaptureRenderAPIRequests_Single8MiB(b *testing.B) {
	entry := bytes.Repeat([]byte("R"), 8<<20)
	capture := NewDeferredAPICapture()
	capture.RecordRequest([]byte("x"), func(_ int, _ time.Time, _ []byte, _, _ bool) DeferredAPIRequest {
		return func() []byte {
			return entry
		}
	})
	b.ReportAllocs()
	b.SetBytes(int64(len(entry)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := capture.RenderAPIRequests()
		if len(out) != len(entry) {
			b.Fatalf("len = %d, want %d", len(out), len(entry))
		}
	}
}
