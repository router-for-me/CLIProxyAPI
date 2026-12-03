package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestFileBodySource_SmallStreamStaysInMemory(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "deferred-logs")
	source, errSource := NewFileBodySourceInDir(baseDir, "small-stream")
	if errSource != nil {
		t.Fatalf("NewFileBodySourceInDir: %v", errSource)
	}

	var expected bytes.Buffer
	for i := range 100 {
		chunk := []byte(fmt.Sprintf("data: {\"index\":%04d,\"payload\":\"small-stream-line-padding-0000\"}\n", i))
		expected.Write(chunk)
		if errAppend := source.AppendBytes(chunk); errAppend != nil {
			t.Fatalf("AppendBytes(%d): %v", i, errAppend)
		}
	}
	if expected.Len() >= fileBodySourceFlushThreshold {
		t.Fatalf("test setup expected < %d bytes, got %d", fileBodySourceFlushThreshold, expected.Len())
	}

	if !source.HasPayload() {
		t.Fatal("HasPayload() = false, want true")
	}
	if paths := source.Paths(); len(paths) != 0 {
		t.Fatalf("len(Paths()) = %d, want 0 (%v)", len(paths), paths)
	}
	if source.diskFlushCount != 0 {
		t.Fatalf("diskFlushCount = %d, want 0", source.diskFlushCount)
	}
	if _, errStat := os.Stat(baseDir); !os.IsNotExist(errStat) {
		t.Fatalf("expected baseDir %s not to be created for small stream, stat err=%v", baseDir, errStat)
	}

	gotBytes, errBytes := source.Bytes()
	if errBytes != nil {
		t.Fatalf("Bytes(): %v", errBytes)
	}
	if !bytes.Equal(gotBytes, expected.Bytes()) {
		t.Fatalf("Bytes() mismatch: got %d bytes, want %d bytes", len(gotBytes), expected.Len())
	}

	var writeBuf bytes.Buffer
	written, errWriteTo := source.WriteTo(&writeBuf)
	if errWriteTo != nil {
		t.Fatalf("WriteTo(): %v", errWriteTo)
	}
	if written != int64(expected.Len()) {
		t.Fatalf("WriteTo() written = %d, want %d", written, expected.Len())
	}
	if !bytes.Equal(writeBuf.Bytes(), expected.Bytes()) {
		t.Fatalf("WriteTo() content mismatch")
	}

	if errCleanup := source.Cleanup(); errCleanup != nil {
		t.Fatalf("Cleanup(): %v", errCleanup)
	}
	if source.HasPayload() {
		t.Fatal("HasPayload() = true after Cleanup, want false")
	}
	if _, errStat := os.Stat(baseDir); !os.IsNotExist(errStat) {
		t.Fatalf("expected baseDir %s still absent after Cleanup, stat err=%v", baseDir, errStat)
	}
}

func TestFileBodySource_LargeStreamFlushesInBatches(t *testing.T) {
	logsDir := t.TempDir()
	source, errSource := NewFileBodySourceInDir(logsDir, "large-stream")
	if errSource != nil {
		t.Fatalf("NewFileBodySourceInDir: %v", errSource)
	}

	var expected bytes.Buffer
	for i := range 5000 {
		line := []byte(fmt.Sprintf("line=%05d payload=abcdefghijklmnopqrstuvwxyz012345678901234567\n", i))
		if len(line) != 64 {
			t.Fatalf("expected 64-byte line, got %d", len(line))
		}
		expected.Write(line)
		if errAppend := source.AppendBytes(line); errAppend != nil {
			t.Fatalf("AppendBytes(%d): %v", i, errAppend)
		}
	}

	if !source.HasPayload() {
		t.Fatal("HasPayload() = false, want true")
	}
	paths := source.Paths()
	if len(paths) != 1 {
		t.Fatalf("len(Paths()) = %d, want 1", len(paths))
	}
	if source.diskFlushCount == 0 || source.diskFlushCount > 10 {
		t.Fatalf("diskFlushCount = %d, want 1..10", source.diskFlushCount)
	}

	gotBytes, errBytes := source.Bytes()
	if errBytes != nil {
		t.Fatalf("Bytes(): %v", errBytes)
	}
	if !bytes.Equal(gotBytes, expected.Bytes()) {
		t.Fatalf("Bytes() mismatch: got %d bytes, want %d bytes", len(gotBytes), expected.Len())
	}

	// Verify oversized single write releases the oversized buffer backing array after flush.
	oversized := bytes.Repeat([]byte("Z"), 2*fileBodySourceFlushThreshold+1024)
	expected.Write(oversized)
	if errAppend := source.AppendBytes(oversized); errAppend != nil {
		t.Fatalf("AppendBytes(oversized): %v", errAppend)
	}
	if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
		t.Fatalf("appendBuf.Cap() = %d after oversized flush, want <= %d", source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
	}

	gotAfterOversized, errAfter := source.Bytes()
	if errAfter != nil {
		t.Fatalf("Bytes() after oversized: %v", errAfter)
	}
	if !bytes.Equal(gotAfterOversized, expected.Bytes()) {
		t.Fatalf("Bytes() mismatch after oversized write: got %d bytes, want %d bytes", len(gotAfterOversized), expected.Len())
	}

	if errCleanup := source.Cleanup(); errCleanup != nil {
		t.Fatalf("Cleanup(): %v", errCleanup)
	}
	assertFileBodySourceCleaned(t, paths)
	entries, errRead := os.ReadDir(logsDir)
	if errRead != nil {
		t.Fatalf("ReadDir: %v", errRead)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty logsDir after Cleanup, got %d entries", len(entries))
	}
}

func TestFileBodySource_AppendEntryMatchesAppendPart(t *testing.T) {
	t.Run("1000 frames byte-for-byte equivalent with at most one part file", func(t *testing.T) {
		entryDir := t.TempDir()
		partDir := t.TempDir()

		entrySource, errEntrySource := NewFileBodySourceInDir(entryDir, "ws-entry")
		if errEntrySource != nil {
			t.Fatalf("NewFileBodySourceInDir(entry): %v", errEntrySource)
		}
		partSource, errPartSource := NewFileBodySourceInDir(partDir, "ws-part")
		if errPartSource != nil {
			t.Fatalf("NewFileBodySourceInDir(part): %v", errPartSource)
		}

		for i := range 1000 {
			var frame []byte
			switch i % 4 {
			case 0:
				frame = []byte(fmt.Sprintf("  Timestamp: 2026-12-03T12:00:%02dZ\nEvent: api.websocket.response\n{\"seq\":%04d,\"delta\":\"hello-world-chunk\"}\n  ", i%60, i))
			case 1:
				frame = []byte(fmt.Sprintf("Timestamp: 2026-12-03T12:00:%02dZ\nEvent: api.websocket.response\n{\"seq\":%04d,\"delta\":\"no-trailing-newline\"}", i%60, i))
			case 2:
				// Whitespace-only input must be skipped identically by both methods.
				if errEntry := entrySource.AppendEntry([]byte("   \n\t  ")); errEntry != nil {
					t.Fatalf("AppendEntry(whitespace): %v", errEntry)
				}
				if errPart := partSource.AppendPart([]byte("   \n\t  ")); errPart != nil {
					t.Fatalf("AppendPart(whitespace): %v", errPart)
				}
				frame = []byte(fmt.Sprintf("Timestamp: 2026-12-03T12:00:%02dZ\nEvent: api.websocket.request\n{\"seq\":%04d,\"body\":\"payload-data-0123456789\"}\n", i%60, i))
			default:
				frame = []byte(fmt.Sprintf("Timestamp: 2026-12-03T12:00:%02dZ\nEvent: api.websocket.response\n{\"seq\":%04d,\"ok\":true}\n\n", i%60, i))
			}

			if errEntry := entrySource.AppendEntry(frame); errEntry != nil {
				t.Fatalf("AppendEntry(%d): %v", i, errEntry)
			}
			if errPart := partSource.AppendPart(frame); errPart != nil {
				t.Fatalf("AppendPart(%d): %v", i, errPart)
			}
		}

		if paths := entrySource.Paths(); len(paths) > 1 {
			t.Fatalf("entrySource len(Paths()) = %d, want <= 1", len(paths))
		}
		if partPaths := partSource.Paths(); len(partPaths) != 1000 {
			t.Fatalf("partSource len(Paths()) = %d, want 1000", len(partPaths))
		}

		gotEntry, errGotEntry := entrySource.Bytes()
		if errGotEntry != nil {
			t.Fatalf("entrySource.Bytes(): %v", errGotEntry)
		}
		gotPart, errGotPart := partSource.Bytes()
		if errGotPart != nil {
			t.Fatalf("partSource.Bytes(): %v", errGotPart)
		}
		if !bytes.Equal(gotEntry, gotPart) {
			t.Fatalf("AppendEntry output differs from AppendPart output (entry len=%d, part len=%d)", len(gotEntry), len(gotPart))
		}

		if errCleanup := entrySource.Cleanup(); errCleanup != nil {
			t.Fatalf("entrySource.Cleanup(): %v", errCleanup)
		}
		if errCleanup := partSource.Cleanup(); errCleanup != nil {
			t.Fatalf("partSource.Cleanup(): %v", errCleanup)
		}
	})

	t.Run("small entry stream stays in memory without creating temp dir", func(t *testing.T) {
		baseDir := filepath.Join(t.TempDir(), "ws-small")
		source, errSource := NewFileBodySourceInDir(baseDir, "ws-entry-small")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		if errAppend := source.AppendEntry([]byte("entry1\n")); errAppend != nil {
			t.Fatalf("AppendEntry 1: %v", errAppend)
		}
		if errAppend := source.AppendEntry([]byte("  entry2  ")); errAppend != nil {
			t.Fatalf("AppendEntry 2: %v", errAppend)
		}
		if len(source.Paths()) != 0 {
			t.Fatalf("len(Paths()) = %d, want 0", len(source.Paths()))
		}
		if source.diskFlushCount != 0 {
			t.Fatalf("diskFlushCount = %d, want 0", source.diskFlushCount)
		}
		if _, errStat := os.Stat(baseDir); !os.IsNotExist(errStat) {
			t.Fatalf("expected baseDir %s not to exist, stat err=%v", baseDir, errStat)
		}
		got, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		want := "entry1\n\nentry2\n"
		if string(got) != want {
			t.Fatalf("Bytes() = %q, want %q", string(got), want)
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			t.Fatalf("Cleanup(): %v", errCleanup)
		}
	})
}

func TestFileBodySource_MixedOperationOrder(t *testing.T) {
	tests := []struct {
		name      string
		midChunk1 string
	}{
		{
			name:      "buffered tail after AppendPart",
			midChunk1: "bytes-3-",
		},
		{
			name:      "flushed tail after AppendPart",
			midChunk1: strings.Repeat("M", fileBodySourceFlushThreshold+32),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logsDir := t.TempDir()
			source, errSource := NewFileBodySourceInDir(logsDir, "mixed-order")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}

			if err := source.AppendBytes([]byte("bytes-1-")); err != nil {
				t.Fatalf("AppendBytes 1: %v", err)
			}
			if err := source.AppendBytes([]byte("bytes-2")); err != nil {
				t.Fatalf("AppendBytes 2: %v", err)
			}
			if err := source.AppendPart([]byte("part-1")); err != nil {
				t.Fatalf("AppendPart 1: %v", err)
			}
			if err := source.AppendBytes([]byte(tc.midChunk1)); err != nil {
				t.Fatalf("AppendBytes 3: %v", err)
			}
			if err := source.AppendBytes([]byte("bytes-4")); err != nil {
				t.Fatalf("AppendBytes 4: %v", err)
			}
			if err := source.AppendEntry([]byte("entry-1")); err != nil {
				t.Fatalf("AppendEntry 1: %v", err)
			}
			if err := source.AppendEntry([]byte("entry-2")); err != nil {
				t.Fatalf("AppendEntry 2: %v", err)
			}

			var out bytes.Buffer
			n, errWrite := source.WriteTo(&out)
			if errWrite != nil {
				t.Fatalf("WriteTo(): %v", errWrite)
			}
			want := "bytes-1-bytes-2\npart-1\n\n" + tc.midChunk1 + "bytes-4\nentry-1\n\nentry-2\n"
			if n != int64(len(want)) {
				t.Fatalf("WriteTo() count = %d, want %d", n, len(want))
			}
			if out.String() != want {
				t.Fatalf("WriteTo() mismatch:\ngot len=%d tail=%q\nwant len=%d tail=%q",
					out.Len(), tailPreview(out.String(), 80), len(want), tailPreview(want, 80))
			}

			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup(): %v", errCleanup)
			}
		})
	}
}

func tailPreview(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[len(s)-maxLen:]
}

type blockingWriter struct {
	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.enteredOnce.Do(func() {
		close(w.entered)
		<-w.release
	})
	return len(p), nil
}

func TestFileBodySource_CleanupWaitsForInFlightWriteTo(t *testing.T) {
	logsDir := t.TempDir()
	source, errSource := NewFileBodySourceInDir(logsDir, "cleanup-wait")
	if errSource != nil {
		t.Fatalf("NewFileBodySourceInDir: %v", errSource)
	}
	payload := bytes.Repeat([]byte("A"), fileBodySourceFlushThreshold+128)
	if errAppend := source.AppendBytes(payload); errAppend != nil {
		t.Fatalf("AppendBytes: %v", errAppend)
	}
	paths := source.Paths()
	if len(paths) != 1 {
		t.Fatalf("len(Paths()) = %d, want 1", len(paths))
	}

	bw := &blockingWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	writeDone := make(chan error, 1)
	go func() {
		_, errWrite := source.WriteTo(bw)
		writeDone <- errWrite
	}()

	<-bw.entered

	cleanupDone := make(chan error, 1)
	go func() {
		cleanupDone <- source.Cleanup()
	}()

	// Wait deterministically until Cleanup has acquired the lock and marked cleaned.
	for source.HasPayload() {
		runtime.Gosched()
	}

	select {
	case errCleanup := <-cleanupDone:
		t.Fatalf("Cleanup returned prematurely while WriteTo held file open: err=%v", errCleanup)
	default:
	}

	// File must still exist while WriteTo is active.
	if _, errStat := os.Stat(paths[0]); errStat != nil {
		t.Fatalf("expected part file to remain until WriteTo completes, stat err=%v", errStat)
	}

	close(bw.release)

	if errWrite := <-writeDone; errWrite != nil {
		t.Fatalf("WriteTo error: %v", errWrite)
	}
	if errCleanup := <-cleanupDone; errCleanup != nil {
		t.Fatalf("Cleanup error: %v", errCleanup)
	}
	assertFileBodySourceCleaned(t, paths)
	entries, errRead := os.ReadDir(logsDir)
	if errRead != nil {
		t.Fatalf("ReadDir: %v", errRead)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no leftover dirs in logsDir, got %d", len(entries))
	}
}

func TestFileBodySource_ConcurrentReadWriteAndCleanupSafe(t *testing.T) {
	logsDir := t.TempDir()
	seedChunk := bytes.Repeat([]byte("S"), fileBodySourceFlushThreshold+64)
	smallChunk := bytes.Repeat([]byte("x"), 2048)

	for round := range 16 {
		source, errSource := NewFileBodySourceInDir(logsDir, fmt.Sprintf("concurrent-%d", round))
		if errSource != nil {
			t.Fatalf("round %d NewFileBodySourceInDir: %v", round, errSource)
		}
		if errSeed := source.AppendBytes(seedChunk); errSeed != nil {
			t.Fatalf("round %d seed AppendBytes: %v", round, errSeed)
		}

		const workerCount = 6
		started := make(chan struct{}, workerCount)
		errCh := make(chan error, workerCount+1)
		var wg sync.WaitGroup

		// Writers: AppendBytes, AppendEntry, and AppendPart.
		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			for i := range 64 {
				if err := source.AppendBytes(smallChunk); err != nil {
					if !strings.Contains(err.Error(), "has been cleaned") {
						errCh <- fmt.Errorf("AppendBytes(%d): %w", i, err)
					}
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			for i := range 64 {
				if err := source.AppendEntry([]byte(fmt.Sprintf("frame-%d-%s", i, string(smallChunk[:128])))); err != nil {
					if !strings.Contains(err.Error(), "has been cleaned") {
						errCh <- fmt.Errorf("AppendEntry(%d): %w", i, err)
					}
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			for i := range 8 {
				if err := source.AppendPart([]byte(fmt.Sprintf("part-%d", i))); err != nil {
					if !strings.Contains(err.Error(), "has been cleaned") {
						errCh <- fmt.Errorf("AppendPart(%d): %w", i, err)
					}
					return
				}
			}
		}()

		// Readers: concurrent WriteTo calls opening and streaming part files.
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				started <- struct{}{}
				for i := range 24 {
					if _, err := source.WriteTo(io.Discard); err != nil {
						errCh <- fmt.Errorf("WriteTo(%d): %w", i, err)
						return
					}
				}
			}()
		}

		for range workerCount {
			<-started
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			errCh <- fmt.Errorf("Cleanup: %w", errCleanup)
		}

		wg.Wait()
		close(errCh)

		var errs []error
		for err := range errCh {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			t.Fatalf("round %d concurrent errors: %v", round, errors.Join(errs...))
		}
	}

	entries, errRead := os.ReadDir(logsDir)
	if errRead != nil {
		t.Fatalf("ReadDir: %v", errRead)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero leftover temp directories after concurrent cleanup, got %d", len(entries))
	}
}

type captureBlockingWriter struct {
	buf         bytes.Buffer
	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
}

func (w *captureBlockingWriter) Write(p []byte) (int, error) {
	w.enteredOnce.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.buf.Write(p)
}

func TestFileBodySource_WriteToSnapshotDoesNotDuplicateConcurrentFlush(t *testing.T) {
	t.Run("concurrent AppendBytes flush during last-file read", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := NewFileBodySourceInDir(logsDir, "snapshot-mid-read")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		flushedPrefix := bytes.Repeat([]byte("F"), fileBodySourceFlushThreshold+1024)
		pendingTail := []byte("PENDING-TAIL-SNAPSHOT-MARKER\n")
		concurrentChunk := bytes.Repeat([]byte("N"), fileBodySourceFlushThreshold+512)

		if err := source.AppendBytes(flushedPrefix); err != nil {
			t.Fatalf("AppendBytes(flushedPrefix): %v", err)
		}
		if err := source.AppendBytes(pendingTail); err != nil {
			t.Fatalf("AppendBytes(pendingTail): %v", err)
		}
		if source.diskFlushCount != 1 {
			t.Fatalf("diskFlushCount before WriteTo = %d, want 1", source.diskFlushCount)
		}

		wantSnapshot := append(bytes.Clone(flushedPrefix), pendingTail...)
		bw := &captureBlockingWriter{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		type writeResult struct {
			n   int64
			err error
		}
		done := make(chan writeResult, 1)
		go func() {
			n, errWrite := source.WriteTo(bw)
			done <- writeResult{n: n, err: errWrite}
		}()

		// Wait until WriteTo has snapshotted state and started streaming the last part file.
		<-bw.entered

		// Trigger a flush onto the same appendPath while WriteTo is mid-read.
		if err := source.AppendBytes(concurrentChunk); err != nil {
			close(bw.release)
			t.Fatalf("concurrent AppendBytes: %v", err)
		}
		if source.diskFlushCount != 2 {
			close(bw.release)
			t.Fatalf("diskFlushCount after concurrent flush = %d, want 2", source.diskFlushCount)
		}

		close(bw.release)
		res := <-done
		if res.err != nil {
			t.Fatalf("WriteTo error: %v", res.err)
		}
		if res.n != int64(len(wantSnapshot)) {
			t.Fatalf("WriteTo count = %d, want %d", res.n, len(wantSnapshot))
		}
		if !bytes.Equal(bw.buf.Bytes(), wantSnapshot) {
			t.Fatalf("WriteTo output mismatch (got %d bytes, want %d bytes, pending occurrences=%d)",
				bw.buf.Len(), len(wantSnapshot), bytes.Count(bw.buf.Bytes(), pendingTail))
		}

		gotAfter, errAfter := source.Bytes()
		if errAfter != nil {
			t.Fatalf("Bytes() after concurrent flush: %v", errAfter)
		}
		wantAfter := append(bytes.Clone(wantSnapshot), concurrentChunk...)
		if !bytes.Equal(gotAfter, wantAfter) {
			t.Fatalf("Bytes() after concurrent flush mismatch (got %d bytes, want %d bytes)", len(gotAfter), len(wantAfter))
		}
	})

	t.Run("concurrent AppendBytes flush before opening last part file", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := NewFileBodySourceInDir(logsDir, "snapshot-before-last")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		if err := source.AppendPart([]byte("head-part")); err != nil {
			t.Fatalf("AppendPart: %v", err)
		}
		flushedPrefix := bytes.Repeat([]byte("A"), fileBodySourceFlushThreshold+64)
		pendingTail := []byte("TAIL-BEFORE-LAST-OPEN\n")
		concurrentChunk := bytes.Repeat([]byte("B"), fileBodySourceFlushThreshold+64)

		if err := source.AppendBytes(flushedPrefix); err != nil {
			t.Fatalf("AppendBytes(flushedPrefix): %v", err)
		}
		if err := source.AppendBytes(pendingTail); err != nil {
			t.Fatalf("AppendBytes(pendingTail): %v", err)
		}

		var wantSnapshot bytes.Buffer
		wantSnapshot.WriteString("head-part\n\n")
		wantSnapshot.Write(flushedPrefix)
		wantSnapshot.Write(pendingTail)

		bw := &captureBlockingWriter{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, errWrite := source.WriteTo(bw)
			done <- errWrite
		}()

		// Blocks during write of "head-part", before WriteTo opens paths[len(paths)-1].
		<-bw.entered
		if err := source.AppendBytes(concurrentChunk); err != nil {
			close(bw.release)
			t.Fatalf("concurrent AppendBytes: %v", err)
		}
		close(bw.release)

		if errWrite := <-done; errWrite != nil {
			t.Fatalf("WriteTo error: %v", errWrite)
		}
		if !bytes.Equal(bw.buf.Bytes(), wantSnapshot.Bytes()) {
			t.Fatalf("WriteTo mismatch (got %d bytes, want %d bytes, pending occurrences=%d)",
				bw.buf.Len(), wantSnapshot.Len(), bytes.Count(bw.buf.Bytes(), pendingTail))
		}
	})

	t.Run("concurrent AppendPart flush seals appendPath during WriteTo", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := NewFileBodySourceInDir(logsDir, "snapshot-append-part")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		flushedPrefix := bytes.Repeat([]byte("P"), fileBodySourceFlushThreshold+256)
		pendingTail := []byte("PENDING-BEFORE-PART\n")
		if err := source.AppendBytes(flushedPrefix); err != nil {
			t.Fatalf("AppendBytes(flushedPrefix): %v", err)
		}
		if err := source.AppendBytes(pendingTail); err != nil {
			t.Fatalf("AppendBytes(pendingTail): %v", err)
		}

		wantSnapshot := append(bytes.Clone(flushedPrefix), pendingTail...)
		bw := &captureBlockingWriter{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, errWrite := source.WriteTo(bw)
			done <- errWrite
		}()

		<-bw.entered
		if err := source.AppendPart([]byte("concurrent-part")); err != nil {
			close(bw.release)
			t.Fatalf("concurrent AppendPart: %v", err)
		}
		close(bw.release)

		if errWrite := <-done; errWrite != nil {
			t.Fatalf("WriteTo error: %v", errWrite)
		}
		if !bytes.Equal(bw.buf.Bytes(), wantSnapshot) {
			t.Fatalf("WriteTo mismatch (got %d bytes, want %d bytes)", bw.buf.Len(), len(wantSnapshot))
		}

		gotAfter, errAfter := source.Bytes()
		if errAfter != nil {
			t.Fatalf("Bytes() after concurrent AppendPart: %v", errAfter)
		}
		wantAfter := append(bytes.Clone(wantSnapshot), []byte("\nconcurrent-part\n")...)
		if !bytes.Equal(gotAfter, wantAfter) {
			t.Fatalf("Bytes() after concurrent AppendPart mismatch (got %d bytes, want %d bytes)", len(gotAfter), len(wantAfter))
		}
	})

	t.Run("concurrent flush after external directory removal and rebuild", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := NewFileBodySourceInDir(logsDir, "snapshot-after-remove")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		chunk1 := bytes.Repeat([]byte("1"), fileBodySourceFlushThreshold+128)
		chunk2 := bytes.Repeat([]byte("2"), fileBodySourceFlushThreshold+256)
		pendingTail := []byte("TAIL-AFTER-REBUILD\n")
		chunk3 := bytes.Repeat([]byte("3"), fileBodySourceFlushThreshold+128)

		if err := source.AppendBytes(chunk1); err != nil {
			t.Fatalf("AppendBytes(chunk1): %v", err)
		}
		if err := os.RemoveAll(logsDir); err != nil {
			t.Fatalf("RemoveAll(logsDir): %v", err)
		}
		if err := source.AppendBytes(chunk2); err != nil {
			t.Fatalf("AppendBytes(chunk2): %v", err)
		}
		if err := source.AppendBytes(pendingTail); err != nil {
			t.Fatalf("AppendBytes(pendingTail): %v", err)
		}

		wantSnapshot := append(bytes.Clone(chunk2), pendingTail...)
		bw := &captureBlockingWriter{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		done := make(chan error, 1)
		go func() {
			_, errWrite := source.WriteTo(bw)
			done <- errWrite
		}()

		<-bw.entered
		if err := source.AppendBytes(chunk3); err != nil {
			close(bw.release)
			t.Fatalf("concurrent AppendBytes(chunk3): %v", err)
		}
		close(bw.release)

		if errWrite := <-done; errWrite != nil {
			t.Fatalf("WriteTo error: %v", errWrite)
		}
		if !bytes.Equal(bw.buf.Bytes(), wantSnapshot) {
			t.Fatalf("WriteTo mismatch after rebuild (got %d bytes, want %d bytes, pending occurrences=%d)",
				bw.buf.Len(), len(wantSnapshot), bytes.Count(bw.buf.Bytes(), pendingTail))
		}
	})
}

func TestFileBodySource_BoundaryAndCompatibility(t *testing.T) {
	t.Run("nil receiver", func(t *testing.T) {
		var source *FileBodySource
		if _, err := source.CreatePart("p"); err == nil {
			t.Fatal("CreatePart on nil receiver = nil, want error")
		}
		if err := source.AppendPart([]byte("data")); err == nil {
			t.Fatal("AppendPart(non-empty) on nil receiver = nil, want error")
		}
		if err := source.AppendPart([]byte("  \n\t ")); err != nil {
			t.Fatalf("AppendPart(whitespace) on nil receiver = %v, want nil", err)
		}
		if err := source.AppendBytes([]byte("data")); err == nil {
			t.Fatal("AppendBytes on nil receiver = nil, want error")
		}
		if err := source.AppendEntry([]byte("entry")); err == nil {
			t.Fatal("AppendEntry on nil receiver = nil, want error")
		}
		if source.HasPayload() {
			t.Fatal("HasPayload on nil receiver = true, want false")
		}
		if paths := source.Paths(); paths != nil {
			t.Fatalf("Paths on nil receiver = %v, want nil", paths)
		}
		var out bytes.Buffer
		if n, err := source.WriteTo(&out); err != nil || n != 0 || out.Len() != 0 {
			t.Fatalf("WriteTo on nil receiver = (%d, %v, len=%d), want (0, nil, 0)", n, err, out.Len())
		}
		if raw, err := source.Bytes(); err != nil || len(raw) != 0 {
			t.Fatalf("Bytes on nil receiver = (%q, %v), want empty, nil", raw, err)
		}
		if err := source.Cleanup(); err != nil {
			t.Fatalf("Cleanup on nil receiver = %v, want nil", err)
		}
	})

	t.Run("zero value source", func(t *testing.T) {
		zero := &FileBodySource{}
		if err := zero.Cleanup(); err != nil {
			t.Fatalf("Cleanup on zero value = %v, want nil", err)
		}
		if err := zero.Cleanup(); err != nil {
			t.Fatalf("second Cleanup on zero value = %v, want nil", err)
		}

		inMem := &FileBodySource{}
		if err := inMem.AppendBytes([]byte("small-in-memory")); err != nil {
			t.Fatalf("AppendBytes on zero value = %v, want nil", err)
		}
		if !inMem.HasPayload() {
			t.Fatal("HasPayload on zero value after AppendBytes = false, want true")
		}
		got, errBytes := inMem.Bytes()
		if errBytes != nil || string(got) != "small-in-memory" {
			t.Fatalf("Bytes on zero value = (%q, %v), want (%q, nil)", string(got), errBytes, "small-in-memory")
		}
		if err := inMem.AppendBytes(bytes.Repeat([]byte("X"), fileBodySourceFlushThreshold)); err == nil {
			t.Fatal("AppendBytes flush on zero value without baseDir = nil, want error")
		}
		if err := inMem.Cleanup(); err != nil {
			t.Fatalf("Cleanup on inMem zero value = %v, want nil", err)
		}
	})

	t.Run("calls after Cleanup return error or empty", func(t *testing.T) {
		source, errSource := NewFileBodySourceInDir(t.TempDir(), "post-cleanup")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		if err := source.AppendBytes([]byte("before-clean")); err != nil {
			t.Fatalf("AppendBytes: %v", err)
		}
		if err := source.Cleanup(); err != nil {
			t.Fatalf("Cleanup: %v", err)
		}
		if err := source.Cleanup(); err != nil {
			t.Fatalf("second Cleanup: %v", err)
		}
		if _, err := source.CreatePart("p"); err == nil {
			t.Fatal("CreatePart after Cleanup = nil, want error")
		}
		if err := source.AppendPart([]byte("p")); err == nil {
			t.Fatal("AppendPart after Cleanup = nil, want error")
		}
		if err := source.AppendBytes([]byte("b")); err == nil {
			t.Fatal("AppendBytes after Cleanup = nil, want error")
		}
		if err := source.AppendEntry([]byte("e")); err == nil {
			t.Fatal("AppendEntry after Cleanup = nil, want error")
		}
		if source.HasPayload() {
			t.Fatal("HasPayload after Cleanup = true, want false")
		}
		if paths := source.Paths(); len(paths) != 0 {
			t.Fatalf("Paths after Cleanup = %v, want empty", paths)
		}
		var out bytes.Buffer
		if n, err := source.WriteTo(&out); err != nil || n != 0 || out.Len() != 0 {
			t.Fatalf("WriteTo after Cleanup = (%d, %v, len=%d), want (0, nil, 0)", n, err, out.Len())
		}
		if raw, err := source.Bytes(); err != nil || len(raw) != 0 {
			t.Fatalf("Bytes after Cleanup = (%q, %v), want empty, nil", raw, err)
		}
	})

	t.Run("CreatePart external write followed by AppendBytes and AppendEntry", func(t *testing.T) {
		tests := []struct {
			name   string
			middle string
		}{
			{
				name:   "buffered after CreatePart",
				middle: "after-create-bytes",
			},
			{
				name:   "flushed after CreatePart",
				middle: strings.Repeat("C", fileBodySourceFlushThreshold+16),
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				source, errSource := NewFileBodySourceInDir(t.TempDir(), "create-part-mix")
				if errSource != nil {
					t.Fatalf("NewFileBodySourceInDir: %v", errSource)
				}
				defer func() {
					if errCleanup := source.Cleanup(); errCleanup != nil {
						t.Fatalf("Cleanup: %v", errCleanup)
					}
				}()

				file, errCreate := source.CreatePart("req")
				if errCreate != nil {
					t.Fatalf("CreatePart: %v", errCreate)
				}
				if _, errWrite := file.WriteString("external-part\n"); errWrite != nil {
					_ = file.Close()
					t.Fatalf("WriteString: %v", errWrite)
				}
				if errClose := file.Close(); errClose != nil {
					t.Fatalf("Close: %v", errClose)
				}

				if err := source.AppendBytes([]byte(tc.middle)); err != nil {
					t.Fatalf("AppendBytes: %v", err)
				}
				if err := source.AppendEntry([]byte("entry-after")); err != nil {
					t.Fatalf("AppendEntry: %v", err)
				}

				got, errBytes := source.Bytes()
				if errBytes != nil {
					t.Fatalf("Bytes(): %v", errBytes)
				}
				want := "external-part\n\n" + tc.middle + "\nentry-after\n"
				if string(got) != want {
					t.Fatalf("Bytes() mismatch: got len=%d tail=%q, want len=%d tail=%q",
						len(got), tailPreview(string(got), 80), len(want), tailPreview(want, 80))
				}
			})
		}
	})

	t.Run("AppendBytes rebuilds directory after external removal", func(t *testing.T) {
		logsDir := t.TempDir()
		source, errSource := NewFileBodySourceInDir(logsDir, "rebuild-bytes")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}

		first := bytes.Repeat([]byte("A"), fileBodySourceFlushThreshold+32)
		if err := source.AppendBytes(first); err != nil {
			t.Fatalf("AppendBytes(first): %v", err)
		}
		if err := os.RemoveAll(logsDir); err != nil {
			t.Fatalf("RemoveAll(logsDir): %v", err)
		}
		second := bytes.Repeat([]byte("B"), fileBodySourceFlushThreshold+32)
		if err := source.AppendBytes(second); err != nil {
			t.Fatalf("AppendBytes(second): %v", err)
		}

		got, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		if !bytes.Equal(got, second) {
			t.Fatalf("Bytes() after external removal = %d bytes, want %d bytes matching second write", len(got), len(second))
		}
		partPaths := source.Paths()
		if err := source.Cleanup(); err != nil {
			t.Fatalf("Cleanup(): %v", err)
		}
		assertFileBodySourceCleaned(t, partPaths)
	})

	t.Run("WriteTo handles externally deleted appendPath with and without prior part", func(t *testing.T) {
		t.Run("with prior part preserves separator before pending tail", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "missing-last-with-prior")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			if err := source.AppendPart([]byte("prior-part")); err != nil {
				t.Fatalf("AppendPart: %v", err)
			}
			if err := source.AppendBytes(bytes.Repeat([]byte("L"), fileBodySourceFlushThreshold+32)); err != nil {
				t.Fatalf("AppendBytes(flush): %v", err)
			}
			if err := source.AppendBytes([]byte("pending-tail")); err != nil {
				t.Fatalf("AppendBytes(pending): %v", err)
			}

			paths := source.Paths()
			if len(paths) != 2 {
				t.Fatalf("len(Paths()) = %d, want 2", len(paths))
			}
			if err := os.Remove(paths[1]); err != nil {
				t.Fatalf("Remove(last part): %v", err)
			}

			got, errBytes := source.Bytes()
			if errBytes != nil {
				t.Fatalf("Bytes(): %v", errBytes)
			}
			want := "prior-part\n\npending-tail"
			if string(got) != want {
				t.Fatalf("Bytes() = %q, want %q", string(got), want)
			}
		})

		t.Run("without prior part writes pending tail with no leading newline", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "missing-last-only")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			if err := source.AppendBytes(bytes.Repeat([]byte("L"), fileBodySourceFlushThreshold+32)); err != nil {
				t.Fatalf("AppendBytes(flush): %v", err)
			}
			if err := source.AppendBytes([]byte("pending-only")); err != nil {
				t.Fatalf("AppendBytes(pending): %v", err)
			}

			paths := source.Paths()
			if len(paths) != 1 {
				t.Fatalf("len(Paths()) = %d, want 1", len(paths))
			}
			if err := os.Remove(paths[0]); err != nil {
				t.Fatalf("Remove(only part): %v", err)
			}

			got, errBytes := source.Bytes()
			if errBytes != nil {
				t.Fatalf("Bytes(): %v", errBytes)
			}
			want := "pending-only"
			if string(got) != want {
				t.Fatalf("Bytes() = %q, want %q", string(got), want)
			}
		})
	})

	t.Run("failed flush rolls back failed write and keeps buffer bounded", func(t *testing.T) {
		blockerFile := filepath.Join(t.TempDir(), "not-a-directory")
		if errWrite := os.WriteFile(blockerFile, []byte("file"), 0644); errWrite != nil {
			t.Fatalf("WriteFile: %v", errWrite)
		}

		for _, mode := range []string{"AppendBytes", "AppendEntry"} {
			t.Run(mode, func(t *testing.T) {
				source, errSource := NewFileBodySourceInDir(blockerFile, "flush-rollback")
				if errSource != nil {
					t.Fatalf("NewFileBodySourceInDir: %v", errSource)
				}
				defer func() {
					_ = source.Cleanup()
				}()

				initial := []byte("accepted-prefix")
				var wantPrefix string
				if mode == "AppendBytes" {
					if err := source.AppendBytes(initial); err != nil {
						t.Fatalf("AppendBytes(initial): %v", err)
					}
					wantPrefix = string(initial)
				} else {
					if err := source.AppendEntry(initial); err != nil {
						t.Fatalf("AppendEntry(initial): %v", err)
					}
					wantPrefix = string(initial) + "\n"
				}

				oversized := bytes.Repeat([]byte("X"), 2*fileBodySourceFlushThreshold+1024)
				for attempt := range 3 {
					var err error
					if mode == "AppendBytes" {
						err = source.AppendBytes(oversized)
					} else {
						err = source.AppendEntry(oversized)
					}
					if err == nil {
						t.Fatalf("attempt %d: expected flush error when baseDir is a regular file", attempt)
					}
					if source.appendBuf.Len() != len(wantPrefix) {
						t.Fatalf("attempt %d: appendBuf.Len() = %d, want %d", attempt, source.appendBuf.Len(), len(wantPrefix))
					}
					if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
						t.Fatalf("attempt %d: appendBuf.Cap() = %d, want <= %d", attempt, source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
					}
				}

				got, errBytes := source.Bytes()
				if errBytes != nil {
					t.Fatalf("Bytes(): %v", errBytes)
				}
				if string(got) != wantPrefix {
					t.Fatalf("Bytes() = %q, want %q", string(got), wantPrefix)
				}
			})
		}
	})
}

func newPartialWriteHook(limit int, injectErr error) func(*os.File, []byte) (int, error) {
	remaining := limit
	return func(file *os.File, payload []byte) (int, error) {
		if remaining <= 0 {
			return 0, injectErr
		}
		if len(payload) <= remaining {
			n, err := file.Write(payload)
			remaining -= n
			return n, err
		}
		n, err := file.Write(payload[:remaining])
		remaining -= n
		if err != nil {
			return n, err
		}
		return n, injectErr
	}
}

func TestFileBodySource_OversizedAppendDoesNotStageInBuffer(t *testing.T) {
	oversized := bytes.Repeat([]byte("M"), 2<<20) // 2 MiB

	for _, mode := range []string{"AppendBytes", "AppendEntry"} {
		t.Run(mode+"/empty buffer direct-writes caller slice without staging", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "direct-empty")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			sawDirectSlice := false
			source.flushWriteFn = func(file *os.File, payload []byte) (int, error) {
				if len(payload) == len(oversized) && &payload[0] == &oversized[0] {
					sawDirectSlice = true
				}
				return file.Write(payload)
			}

			if mode == "AppendBytes" {
				if err := source.AppendBytes(oversized); err != nil {
					t.Fatalf("AppendBytes(oversized): %v", err)
				}
			} else {
				if err := source.AppendEntry(oversized); err != nil {
					t.Fatalf("AppendEntry(oversized): %v", err)
				}
			}

			if !sawDirectSlice {
				t.Fatal("expected oversized input slice to be written directly without copying into appendBuf")
			}
			if source.appendBuf.Cap() != 0 {
				t.Fatalf("appendBuf.Cap() = %d, want 0 when empty buffer receives oversized input", source.appendBuf.Cap())
			}

			got, errBytes := source.Bytes()
			if errBytes != nil {
				t.Fatalf("Bytes(): %v", errBytes)
			}
			want := oversized
			if mode == "AppendEntry" {
				want = append(bytes.Clone(oversized), '\n')
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("Bytes() len=%d, want len=%d", len(got), len(want))
			}
		})

		t.Run(mode+"/buffered prefix flushes with oversized input without growing appendBuf", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "direct-prefixed")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			prefix := []byte("small-buffered-prefix")
			if mode == "AppendBytes" {
				if err := source.AppendBytes(prefix); err != nil {
					t.Fatalf("AppendBytes(prefix): %v", err)
				}
			} else {
				if err := source.AppendEntry(prefix); err != nil {
					t.Fatalf("AppendEntry(prefix): %v", err)
				}
			}
			capBefore := source.appendBuf.Cap()
			if capBefore == 0 || capBefore >= fileBodySourceFlushThreshold {
				t.Fatalf("unexpected initial appendBuf.Cap() = %d", capBefore)
			}

			sawDirectSlice := false
			source.flushWriteFn = func(file *os.File, payload []byte) (int, error) {
				if len(payload) == len(oversized) && &payload[0] == &oversized[0] {
					sawDirectSlice = true
				}
				return file.Write(payload)
			}

			if mode == "AppendBytes" {
				if err := source.AppendBytes(oversized); err != nil {
					t.Fatalf("AppendBytes(oversized): %v", err)
				}
			} else {
				if err := source.AppendEntry(oversized); err != nil {
					t.Fatalf("AppendEntry(oversized): %v", err)
				}
			}

			if !sawDirectSlice {
				t.Fatal("expected oversized input slice to be written directly without staging")
			}
			if source.appendBuf.Cap() != capBefore {
				t.Fatalf("appendBuf.Cap() grew from %d to %d during oversized append", capBefore, source.appendBuf.Cap())
			}

			got, errBytes := source.Bytes()
			if errBytes != nil {
				t.Fatalf("Bytes(): %v", errBytes)
			}
			var want []byte
			if mode == "AppendBytes" {
				want = append(bytes.Clone(prefix), oversized...)
			} else {
				want = append(append(bytes.Clone(prefix), '\n', '\n'), oversized...)
				want = append(want, '\n')
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("Bytes() len=%d, want len=%d", len(got), len(want))
			}
		})
	}
}

func TestFileBodySource_PartialWriteFlushRollback(t *testing.T) {
	errDiskFull := errors.New("simulated ENOSPC")
	oversizedFailed := bytes.Repeat([]byte("F"), 2*fileBodySourceFlushThreshold+4096)

	for _, mode := range []string{"AppendBytes", "AppendEntry"} {
		t.Run(mode+"/partial write past prevLen on new file rolls back disk and buffer", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "partial-new")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			prefix := []byte("accepted-before-enospc")
			var wantPrefix string
			if mode == "AppendBytes" {
				if err := source.AppendBytes(prefix); err != nil {
					t.Fatalf("AppendBytes(prefix): %v", err)
				}
				wantPrefix = string(prefix)
			} else {
				if err := source.AppendEntry(prefix); err != nil {
					t.Fatalf("AppendEntry(prefix): %v", err)
				}
				wantPrefix = string(prefix) + "\n"
			}

			// Simulate ENOSPC after writing past prevLen into the newly appended chunk.
			partialBytes := len(wantPrefix) + 4096
			source.flushWriteFn = newPartialWriteHook(partialBytes, errDiskFull)

			var errAppend error
			if mode == "AppendBytes" {
				errAppend = source.AppendBytes(oversizedFailed)
			} else {
				errAppend = source.AppendEntry(oversizedFailed)
			}
			if !errors.Is(errAppend, errDiskFull) {
				t.Fatalf("expected %v, got %v", errDiskFull, errAppend)
			}
			if source.appendBuf.Len() != 0 {
				t.Fatalf("appendBuf.Len() = %d after partial write past prevLen, want 0", source.appendBuf.Len())
			}
			if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
				t.Fatalf("appendBuf.Cap() = %d, want <= %d", source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
			}

			got, errBytes := source.Bytes()
			if errBytes != nil {
				t.Fatalf("Bytes(): %v", errBytes)
			}
			if string(got) != wantPrefix {
				t.Fatalf("Bytes() after rollback = %q (len=%d), want %q (len=%d)", tailPreview(string(got), 80), len(got), wantPrefix, len(wantPrefix))
			}

			// Recovery write after transient ENOSPC must append cleanly without duplicating failed data.
			source.flushWriteFn = nil
			recovery := []byte("recovered-after-enospc")
			if mode == "AppendBytes" {
				if err := source.AppendBytes(recovery); err != nil {
					t.Fatalf("AppendBytes(recovery): %v", err)
				}
			} else {
				if err := source.AppendEntry(recovery); err != nil {
					t.Fatalf("AppendEntry(recovery): %v", err)
				}
			}
			gotAfter, errAfter := source.Bytes()
			if errAfter != nil {
				t.Fatalf("Bytes() after recovery: %v", errAfter)
			}
			var wantAfter string
			if mode == "AppendBytes" {
				wantAfter = wantPrefix + string(recovery)
			} else {
				wantAfter = wantPrefix + "\n" + string(recovery) + "\n"
			}
			if string(gotAfter) != wantAfter {
				t.Fatalf("Bytes() after recovery = %q, want %q", string(gotAfter), wantAfter)
			}
		})

		t.Run(mode+"/partial write with empty prevLen removes empty temp file", func(t *testing.T) {
			source, errSource := NewFileBodySourceInDir(t.TempDir(), "partial-empty-prev")
			if errSource != nil {
				t.Fatalf("NewFileBodySourceInDir: %v", errSource)
			}
			defer func() {
				if errCleanup := source.Cleanup(); errCleanup != nil {
					t.Fatalf("Cleanup: %v", errCleanup)
				}
			}()

			source.flushWriteFn = newPartialWriteHook(4096, errDiskFull)

			var errAppend error
			if mode == "AppendBytes" {
				errAppend = source.AppendBytes(oversizedFailed)
			} else {
				errAppend = source.AppendEntry(oversizedFailed)
			}
			if !errors.Is(errAppend, errDiskFull) {
				t.Fatalf("expected %v, got %v", errDiskFull, errAppend)
			}
			if source.HasPayload() {
				t.Fatal("HasPayload() = true after rolling back initial failed append, want false")
			}
			if paths := source.Paths(); len(paths) != 0 {
				t.Fatalf("len(Paths()) = %d, want 0", len(paths))
			}
			if source.appendBuf.Len() != 0 {
				t.Fatalf("appendBuf.Len() = %d, want 0", source.appendBuf.Len())
			}
			if source.appendBuf.Cap() != 0 {
				t.Fatalf("appendBuf.Cap() = %d, want 0", source.appendBuf.Cap())
			}
		})
	}

	t.Run("partial write past prevLen on existing appendPath truncates back to origSize+prevLen", func(t *testing.T) {
		source, errSource := NewFileBodySourceInDir(t.TempDir(), "partial-existing")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		initialFlushed := bytes.Repeat([]byte("A"), fileBodySourceFlushThreshold+64)
		if err := source.AppendBytes(initialFlushed); err != nil {
			t.Fatalf("AppendBytes(initialFlushed): %v", err)
		}
		bufferedPrefix := []byte("buffered-prior-chunk")
		if err := source.AppendBytes(bufferedPrefix); err != nil {
			t.Fatalf("AppendBytes(bufferedPrefix): %v", err)
		}

		partialBytes := len(bufferedPrefix) + 8192
		source.flushWriteFn = newPartialWriteHook(partialBytes, errDiskFull)

		if err := source.AppendBytes(oversizedFailed); !errors.Is(err, errDiskFull) {
			t.Fatalf("AppendBytes(oversizedFailed) err = %v, want %v", err, errDiskFull)
		}
		if source.appendBuf.Len() != 0 {
			t.Fatalf("appendBuf.Len() = %d, want 0", source.appendBuf.Len())
		}
		if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
			t.Fatalf("appendBuf.Cap() = %d, want <= %d", source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
		}

		want := append(bytes.Clone(initialFlushed), bufferedPrefix...)
		got, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Bytes() len=%d, want len=%d (tail=%q)", len(got), len(want), tailPreview(string(got), 64))
		}
	})

	t.Run("partial write past prevLen still drops unwritten tail and keeps buffer capped if truncate fails", func(t *testing.T) {
		source, errSource := NewFileBodySourceInDir(t.TempDir(), "partial-trunc-fail")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		prefix := []byte("prior-bytes")
		if err := source.AppendBytes(prefix); err != nil {
			t.Fatalf("AppendBytes(prefix): %v", err)
		}

		partialBytes := len(prefix) + 2048
		source.flushWriteFn = newPartialWriteHook(partialBytes, errDiskFull)
		source.flushTruncateFn = func(string, int64) error {
			return errors.New("simulated truncate failure")
		}

		if err := source.AppendBytes(oversizedFailed); !errors.Is(err, errDiskFull) {
			t.Fatalf("AppendBytes(oversizedFailed) err = %v, want %v", err, errDiskFull)
		}
		if source.appendBuf.Len() != 0 {
			t.Fatalf("appendBuf.Len() = %d when truncate fails, want 0 (unwritten tail must be dropped)", source.appendBuf.Len())
		}
		if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
			t.Fatalf("appendBuf.Cap() = %d when truncate fails, want <= %d", source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
		}
		got, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		if len(got) != partialBytes {
			t.Fatalf("Bytes() len = %d, want %d (only already-flushed prefix, no unwritten tail)", len(got), partialBytes)
		}
	})

	t.Run("partial write within prevLen preserves remaining prevLen bytes and keeps buffer capped", func(t *testing.T) {
		source, errSource := NewFileBodySourceInDir(t.TempDir(), "partial-within-prev")
		if errSource != nil {
			t.Fatalf("NewFileBodySourceInDir: %v", errSource)
		}
		defer func() {
			if errCleanup := source.Cleanup(); errCleanup != nil {
				t.Fatalf("Cleanup: %v", errCleanup)
			}
		}()

		prefix := []byte("0123456789abcdefghij")
		if err := source.AppendBytes(prefix); err != nil {
			t.Fatalf("AppendBytes(prefix): %v", err)
		}

		const writtenWithinPrefix = 8
		source.flushWriteFn = newPartialWriteHook(writtenWithinPrefix, errDiskFull)

		if err := source.AppendBytes(oversizedFailed); !errors.Is(err, errDiskFull) {
			t.Fatalf("AppendBytes(oversizedFailed) err = %v, want %v", err, errDiskFull)
		}
		if source.appendBuf.Len() != len(prefix)-writtenWithinPrefix {
			t.Fatalf("appendBuf.Len() = %d, want %d", source.appendBuf.Len(), len(prefix)-writtenWithinPrefix)
		}
		if source.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
			t.Fatalf("appendBuf.Cap() = %d, want <= %d", source.appendBuf.Cap(), 2*fileBodySourceFlushThreshold)
		}
		got, errBytes := source.Bytes()
		if errBytes != nil {
			t.Fatalf("Bytes(): %v", errBytes)
		}
		if !bytes.Equal(got, prefix) {
			t.Fatalf("Bytes() = %q, want %q", string(got), string(prefix))
		}
	})
}

func BenchmarkFileBodySourceAppendBytes(b *testing.B) {
	line := []byte("data: {\"id\":\"chatcmpl-123\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n")

	b.Run("SmallStream_32KiB", func(b *testing.B) {
		const chunks = 512
		logsDir := b.TempDir()
		b.ReportAllocs()
		b.SetBytes(int64(len(line) * chunks))
		b.ResetTimer()
		for b.Loop() {
			source, err := NewFileBodySourceInDir(logsDir, "bench-bytes-small")
			if err != nil {
				b.Fatalf("NewFileBodySourceInDir: %v", err)
			}
			for range chunks {
				if errAppend := source.AppendBytes(line); errAppend != nil {
					b.Fatalf("AppendBytes: %v", errAppend)
				}
			}
			if _, errWrite := source.WriteTo(io.Discard); errWrite != nil {
				b.Fatalf("WriteTo: %v", errWrite)
			}
			if errCleanup := source.Cleanup(); errCleanup != nil {
				b.Fatalf("Cleanup: %v", errCleanup)
			}
		}
	})

	b.Run("LargeStream_256KiB", func(b *testing.B) {
		const chunks = 4096
		logsDir := b.TempDir()
		b.ReportAllocs()
		b.SetBytes(int64(len(line) * chunks))
		b.ResetTimer()
		for b.Loop() {
			source, err := NewFileBodySourceInDir(logsDir, "bench-bytes-large")
			if err != nil {
				b.Fatalf("NewFileBodySourceInDir: %v", err)
			}
			for range chunks {
				if errAppend := source.AppendBytes(line); errAppend != nil {
					b.Fatalf("AppendBytes: %v", errAppend)
				}
			}
			if _, errWrite := source.WriteTo(io.Discard); errWrite != nil {
				b.Fatalf("WriteTo: %v", errWrite)
			}
			if errCleanup := source.Cleanup(); errCleanup != nil {
				b.Fatalf("Cleanup: %v", errCleanup)
			}
		}
	})
}

func BenchmarkFileBodySourceAppendEntry(b *testing.B) {
	frame := []byte("Timestamp: 2026-12-03T12:00:00Z\nEvent: api.websocket.response\n{\"type\":\"response.output_text.delta\",\"delta\":\"token\"}\n")

	b.Run("SmallTimeline_200Frames", func(b *testing.B) {
		const frames = 200
		logsDir := b.TempDir()
		b.ReportAllocs()
		b.SetBytes(int64(len(frame) * frames))
		b.ResetTimer()
		for b.Loop() {
			source, err := NewFileBodySourceInDir(logsDir, "bench-entry-small")
			if err != nil {
				b.Fatalf("NewFileBodySourceInDir: %v", err)
			}
			for range frames {
				if errAppend := source.AppendEntry(frame); errAppend != nil {
					b.Fatalf("AppendEntry: %v", errAppend)
				}
			}
			if _, errWrite := source.WriteTo(io.Discard); errWrite != nil {
				b.Fatalf("WriteTo: %v", errWrite)
			}
			if errCleanup := source.Cleanup(); errCleanup != nil {
				b.Fatalf("Cleanup: %v", errCleanup)
			}
		}
	})

	b.Run("LargeTimeline_1000Frames", func(b *testing.B) {
		const frames = 1000
		logsDir := b.TempDir()
		b.ReportAllocs()
		b.SetBytes(int64(len(frame) * frames))
		b.ResetTimer()
		for b.Loop() {
			source, err := NewFileBodySourceInDir(logsDir, "bench-entry-large")
			if err != nil {
				b.Fatalf("NewFileBodySourceInDir: %v", err)
			}
			for range frames {
				if errAppend := source.AppendEntry(frame); errAppend != nil {
					b.Fatalf("AppendEntry: %v", errAppend)
				}
			}
			if _, errWrite := source.WriteTo(io.Discard); errWrite != nil {
				b.Fatalf("WriteTo: %v", errWrite)
			}
			if errCleanup := source.Cleanup(); errCleanup != nil {
				b.Fatalf("Cleanup: %v", errCleanup)
			}
		}
	})
}
