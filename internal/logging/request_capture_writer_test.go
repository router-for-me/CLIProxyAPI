package logging

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

type countingChunkWriterTo struct {
	chunk      []byte
	chunks     int
	writtenOps int
}

func (c *countingChunkWriterTo) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for i := 0; i < c.chunks; i++ {
		c.writtenOps++
		n, errWrite := w.Write(c.chunk)
		total += int64(n)
		if errWrite != nil {
			return total, errWrite
		}
	}
	return total, nil
}

type staticDeferredRenderer struct {
	payload []byte
}

func (r staticDeferredRenderer) Render() []byte { return r.payload }

func (r staticDeferredRenderer) WriteTo(w io.Writer) (int64, error) {
	n, errWrite := w.Write(r.payload)
	return int64(n), errWrite
}

func TestDeferredAPICaptureRecordRequestRendererFromWriterTo(t *testing.T) {
	t.Run("exact_capture_within_limit", func(t *testing.T) {
		capture := NewDeferredAPICapture()
		defer capture.Close()

		src := bytes.NewReader([]byte("hello streaming request"))
		var gotBody []byte
		var gotEmpty, gotTruncated bool
		_, bytesUsed, ok := capture.RecordRequestRendererFromWriterTo(src.Len(), src, func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer {
			gotBody = capturedBody
			gotEmpty = bodyEmpty
			gotTruncated = bodyTruncated
			return staticDeferredRenderer{payload: capturedBody}
		})
		if !ok || bytesUsed != len("hello streaming request") || gotEmpty || gotTruncated || string(gotBody) != "hello streaming request" {
			t.Fatalf("ok=%v bytesUsed=%d empty=%v truncated=%v body=%q", ok, bytesUsed, gotEmpty, gotTruncated, gotBody)
		}
	})

	t.Run("empty_and_nil_writer", func(t *testing.T) {
		capture := NewDeferredAPICapture()
		defer capture.Close()

		var gotEmpty, gotTruncated bool
		_, bytesUsed, ok := capture.RecordRequestRendererFromWriterTo(0, nil, func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer {
			gotEmpty = bodyEmpty
			gotTruncated = bodyTruncated
			return staticDeferredRenderer{payload: capturedBody}
		})
		if !ok || bytesUsed != 0 || !gotEmpty || gotTruncated {
			t.Fatalf("ok=%v bytesUsed=%d empty=%v truncated=%v", ok, bytesUsed, gotEmpty, gotTruncated)
		}
	})

	t.Run("oversized_stops_early_at_limit_and_exhausted_budget_truncates", func(t *testing.T) {
		capture := NewDeferredAPICapture()
		defer capture.Close()

		chunk := bytes.Repeat([]byte("M"), 1<<20)
		// 64 MiB logical stream; capture must stop right after exceeding 32 MiB.
		src := &countingChunkWriterTo{chunk: chunk, chunks: 64}
		var gotLen int
		var gotEmpty, gotTruncated bool
		_, bytesUsed, ok := capture.RecordRequestRendererFromWriterTo(64<<20, src, func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer {
			gotLen = len(capturedBody)
			gotEmpty = bodyEmpty
			gotTruncated = bodyTruncated
			return staticDeferredRenderer{payload: capturedBody}
		})
		if !ok || bytesUsed != MaxDeferredAPIRequestBodyBytes || gotLen != MaxDeferredAPIRequestBodyBytes || gotEmpty || !gotTruncated {
			t.Fatalf("ok=%v bytesUsed=%d gotLen=%d empty=%v truncated=%v", ok, bytesUsed, gotLen, gotEmpty, gotTruncated)
		}
		// Must stop on the chunk immediately after 32 MiB (33 writes), never streaming all 64 chunks.
		if src.writtenOps > 33 {
			t.Fatalf("writer streamed %d chunks, want <= 33", src.writtenOps)
		}

		// Subsequent request when budget is 0 should mark truncated without invoking WriteTo when bodyLen > 0.
		src2 := &countingChunkWriterTo{chunk: chunk, chunks: 2}
		_, bytesUsed2, ok2 := capture.RecordRequestRendererFromWriterTo(2<<20, src2, func(_ int, _ time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer {
			gotLen = len(capturedBody)
			gotEmpty = bodyEmpty
			gotTruncated = bodyTruncated
			return staticDeferredRenderer{payload: capturedBody}
		})
		if !ok2 || bytesUsed2 != MaxDeferredAPIRequestBodyBytes || gotLen != 0 || gotEmpty || !gotTruncated || src2.writtenOps != 0 {
			t.Fatalf("second request: ok=%v bytesUsed=%d gotLen=%d empty=%v truncated=%v ops=%d", ok2, bytesUsed2, gotLen, gotEmpty, gotTruncated, src2.writtenOps)
		}
	})
}

func TestFileBodySourceAppendWriterTo(t *testing.T) {
	src, errSrc := NewFileBodySourceInDir(t.TempDir(), "test")
	if errSrc != nil {
		t.Fatalf("NewFileBodySourceInDir: %v", errSrc)
	}
	defer func() {
		if errCleanup := src.Cleanup(); errCleanup != nil {
			t.Errorf("src.Cleanup: %v", errCleanup)
		}
	}()

	if errAppend := src.AppendBytes([]byte("header\n")); errAppend != nil {
		t.Fatalf("AppendBytes: %v", errAppend)
	}
	payload := strings.Repeat("payload-chunk-", 1024)
	n, errWT := src.AppendWriterTo(strings.NewReader(payload))
	if errWT != nil || n != int64(len(payload)) {
		t.Fatalf("AppendWriterTo = (%d, %v), want (%d, nil)", n, errWT, len(payload))
	}
	got, errRead := src.Bytes()
	if errRead != nil {
		t.Fatalf("src.Bytes: %v", errRead)
	}
	if string(got) != "header\n"+payload {
		t.Fatalf("FileBodySource mismatch: got %d bytes, want %d", len(got), len("header\n")+len(payload))
	}

	var nilSrc *FileBodySource
	if _, errNil := nilSrc.AppendWriterTo(strings.NewReader("x")); errNil == nil {
		t.Fatal("expected error for nil FileBodySource")
	}
	if errCleanup := src.Cleanup(); errCleanup != nil {
		t.Fatalf("src.Cleanup: %v", errCleanup)
	}
	if _, errCleaned := src.AppendWriterTo(strings.NewReader("x")); errCleaned == nil {
		t.Fatal("expected error for cleaned FileBodySource")
	}
}
