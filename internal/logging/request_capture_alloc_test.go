package logging

import (
	"bytes"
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
