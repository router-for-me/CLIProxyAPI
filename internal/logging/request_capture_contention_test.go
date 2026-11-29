package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

type instrumentedCaptureJournal struct {
	captureJournal
	writeDelay time.Duration
	updates    atomic.Int64
	inUpdate   chan struct{}
	once       sync.Once
}

func (j *instrumentedCaptureJournal) Update(fn func(*bolt.Tx) error) error {
	j.updates.Add(1)
	if j.inUpdate != nil {
		j.once.Do(func() { close(j.inUpdate) })
	}
	if j.writeDelay > 0 {
		time.Sleep(j.writeDelay)
	}
	return j.captureJournal.Update(fn)
}

func TestCapturePageAndLeaseDoNotBlockOnSlowWrites(t *testing.T) {
	s := testCaptureSpool(t)
	streams := make([]*CaptureStream, 4)
	for i := range streams {
		streams[i] = s.StartCapture(captureBase("slow-" + string(rune('a'+i))))
	}
	inst := &instrumentedCaptureJournal{
		captureJournal: s.db,
		writeDelay:     250 * time.Millisecond,
		inUpdate:       make(chan struct{}),
	}
	s.db = inst

	payload := bytes.Repeat([]byte("x"), CaptureChunkBytes)
	var wg sync.WaitGroup
	for _, stream := range streams {
		wg.Add(1)
		go func(st *CaptureStream) {
			defer wg.Done()
			st.Write("response", payload)
			st.Flush()
		}(stream)
	}
	<-inst.inUpdate

	pageStart := time.Now()
	page := s.Page(0)
	pageElapsed := time.Since(pageStart)
	if page.Error != "" {
		t.Fatalf("unexpected page error: %s", page.Error)
	}

	leaseStart := time.Now()
	if err := s.Lease(true); err != nil {
		t.Fatalf("unexpected lease error: %v", err)
	}
	leaseElapsed := time.Since(leaseStart)

	wg.Wait()
	t.Logf("Page=%v Lease(true)=%v updates=%d", pageElapsed, leaseElapsed, inst.updates.Load())
	const maxAllowed = 100 * time.Millisecond
	if pageElapsed > maxAllowed {
		t.Errorf("Page blocked on slow writes: took %v (want <= %v)", pageElapsed, maxAllowed)
	}
	if leaseElapsed > maxAllowed {
		t.Errorf("Lease(true) blocked on slow writes: took %v (want <= %v)", leaseElapsed, maxAllowed)
	}
}

func TestCaptureIdleAcknowledgeSkipsWriteTransaction(t *testing.T) {
	s := testCaptureSpool(t)
	r := captureBase("idle-ack")
	st := s.StartCapture(r)
	st.Write("request", []byte("hello"))
	st.Finish(r)
	events := captureEventsAfter(t, s, 0)
	last := events[len(events)-1]
	if err := s.Acknowledge(last.Epoch, last.Sequence); err != nil {
		t.Fatal(err)
	}

	inst := &instrumentedCaptureJournal{captureJournal: s.db}
	s.db = inst
	if err := s.Acknowledge(last.Epoch, last.Sequence); err != nil {
		t.Fatal(err)
	}
	if got := inst.updates.Load(); got != 0 {
		t.Fatalf("redundant idle Acknowledge executed %d write transactions, want 0", got)
	}
}

func TestCaptureConcurrentWritesGroupCommit(t *testing.T) {
	s := testCaptureSpool(t)
	const workers = 12
	streams := make([]*CaptureStream, workers)
	for i := range streams {
		streams[i] = s.StartCapture(captureBase("batch-" + string(rune('a'+i))))
	}
	inst := &instrumentedCaptureJournal{
		captureJournal: s.db,
		writeDelay:     40 * time.Millisecond,
	}
	s.db = inst

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, stream := range streams {
		wg.Add(1)
		go func(idx int, st *CaptureStream) {
			defer wg.Done()
			<-start
			st.Write("response", []byte{byte(idx), 'o', 'k'})
			st.Finish(captureBase("batch-" + string(rune('a'+idx))))
		}(i, stream)
	}
	close(start)
	wg.Wait()

	if got := inst.updates.Load(); got > 4 {
		t.Fatalf("expected concurrent flushes to group-commit into <= 4 transactions, got %d", got)
	}
	events := captureEventsAfter(t, s, 0)
	if len(events) != workers*3 {
		t.Fatalf("got %d events, want %d", len(events), workers*3)
	}
}

func TestCaptureBoltOptionsUseNoFreelistSyncAndMapFreelist(t *testing.T) {
	s := testCaptureSpool(t)
	db, ok := s.db.(*bolt.DB)
	if !ok {
		t.Fatalf("expected *bolt.DB, got %T", s.db)
	}
	if !db.NoFreelistSync {
		t.Fatal("expected NoFreelistSync=true")
	}
	if db.FreelistType != bolt.FreelistMapType {
		t.Fatalf("expected FreelistMapType, got %q", db.FreelistType)
	}
}

func TestCaptureLeaseContextCancelsWhilePolicyBusy(t *testing.T) {
	s := testCaptureSpool(t)
	if err := s.acquirePolicy(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer s.releasePolicy()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := s.LeaseContext(ctx, true)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("LeaseContext waited %v after cancellation", elapsed)
	}
}

func TestCaptureDrainedAcknowledgeCompactsAndPreservesState(t *testing.T) {
	s := testCaptureSpool(t)
	s.compactMin = 512 << 10 // 512 KiB threshold for fast test verification

	activeStream := s.StartCapture(captureBase("still-open"))
	activeStream.Write("request", []byte("in-flight"))
	activeStream.Flush()

	chunk := bytes.Repeat([]byte("a"), CaptureChunkBytes)
	for i := 0; i < 6; i++ {
		r := captureBase(fmt.Sprintf("bulk-%d", i))
		st := s.StartCapture(r)
		for j := 0; j < 4; j++ {
			st.Write("response", chunk)
		}
		st.Finish(r)
	}

	dbPath := filepath.Join(s.dir, "captures.db")
	beforeInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if beforeInfo.Size() < s.compactMin {
		t.Fatalf("expected captures.db >= %d before compaction, got %d", s.compactMin, beforeInfo.Size())
	}

	events := captureEventsAfter(t, s, 0)
	last := events[len(events)-1]
	if err := s.Acknowledge(last.Epoch, last.Sequence); err != nil {
		t.Fatal(err)
	}

	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if afterInfo.Size() >= beforeInfo.Size()/2 {
		t.Fatalf("expected compaction to shrink captures.db: before=%d after=%d", beforeInfo.Size(), afterInfo.Size())
	}

	// Sequence must remain strictly monotonic and epoch unchanged after compaction.
	next := s.StartCapture(captureBase("post-compact"))
	next.Finish(captureBase("post-compact"))
	post := captureEventsAfter(t, s, last.Sequence)
	if len(post) != 2 || post[0].Epoch != last.Epoch || post[0].Sequence != last.Sequence+1 {
		t.Fatalf("post-compaction continuity broken: got %+v after seq=%d epoch=%s", post, last.Sequence, last.Epoch)
	}

	// Restart recovery must still find the active stream preserved across compaction.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Lease(true); err != nil {
		t.Fatal(err)
	}
	recovered := captureEventsAfter(t, s, post[len(post)-1].Sequence)
	if len(recovered) != 1 || recovered[0].ID != "still-open" || recovered[0].Reason != "proxy-restarted-before-finalization" {
		t.Fatalf("active stream lost across compaction: %+v", recovered)
	}
}

func TestCaptureChunkedAcknowledgeDeletesAcrossMultipleChunks(t *testing.T) {
	s := testCaptureSpool(t)
	r := captureBase("many-frames")
	r.Format = "websocket"
	st := s.StartCapture(r)
	for i := 0; i < captureAckDeleteChunk+50; i++ {
		st.Message("response", 1, []byte("m"))
	}
	st.Finish(r)
	events := captureEventsAfter(t, s, 0)
	if len(events) <= captureAckDeleteChunk {
		t.Fatalf("expected > %d events, got %d", captureAckDeleteChunk, len(events))
	}
	last := events[len(events)-1]
	if err := s.Acknowledge(last.Epoch, last.Sequence); err != nil {
		t.Fatal(err)
	}
	if remaining := s.Page(0).Records; len(remaining) != 0 {
		t.Fatalf("expected 0 remaining records after chunked ack, got %d", len(remaining))
	}
}
