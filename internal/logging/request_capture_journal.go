package logging

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

var captureEvents = []byte("events")
var captureActive = []byte("active")
var captureMeta = []byte("meta")

const (
	// Bound bolt.Open lock wait so another process holding captures.db cannot stall requests.
	captureDBOpenTimeout = 2 * time.Second
	// Max concurrent stream write requests coalesced into one bbolt commit.
	captureWriteBatchMax = 64
	// Max event keys deleted per bbolt update during Acknowledge to bound write-tx pause.
	captureAckDeleteChunk = 512
	// Reclaim an empty captures.db file once past this size to prevent unbounded freelist bloat.
	defaultCaptureCompactMinBytes int64 = 64 << 20
	// Explicit Clear compacts any non-trivial file immediately to return disk space.
	clearCaptureCompactMinBytes int64 = 1 << 20
	captureCompactTempName            = "captures.db.compact"
)

func openCaptureBolt(path string) (*bolt.DB, error) {
	// Skip per-commit freelist sync and use hashmap freelist: FIFO capture queues fragment arrays
	// and otherwise force every write transaction to fsync a multi-megabyte freelist.
	return bolt.Open(path, 0600, &bolt.Options{
		Timeout:        captureDBOpenTimeout,
		NoFreelistSync: true,
		FreelistType:   bolt.FreelistMapType,
	})
}

func (s *CaptureSpool) open() error {
	s.mu.Lock()
	alreadyOpen := s.db != nil
	s.mu.Unlock()
	if alreadyOpen {
		return nil
	}
	if s.dir == "" || len(s.key) != 32 {
		return errors.New("encrypted capture storage is not configured")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return errors.New("invalid capture encryption key")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(s.dir, 0700); err != nil {
		return errors.New("capture storage unavailable")
	}
	_ = os.Remove(filepath.Join(s.dir, captureCompactTempName))
	db, err := openCaptureBolt(filepath.Join(s.dir, "captures.db"))
	if err != nil {
		return errors.New("capture storage unavailable")
	}
	var epoch string
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{captureEvents, captureActive, captureMeta} {
			if _, errBucket := tx.CreateBucketIfNotExists(name); errBucket != nil {
				return errBucket
			}
		}
		meta := tx.Bucket(captureMeta)
		if meta.Get([]byte("epoch")) == nil {
			if errEpoch := meta.Put([]byte("epoch"), []byte(uuid.NewString())); errEpoch != nil {
				return errEpoch
			}
		}
		epoch = string(meta.Get([]byte("epoch")))
		// A changed profile key must never replace queued data.
		if check := meta.Get([]byte("key-check")); check != nil {
			if _, errKey := decryptCapture(aead, check, []byte("key-check")); errKey != nil {
				return errKey
			}
		} else {
			sealed, errSeal := encryptCapture(aead, []byte(epoch), []byte("key-check"))
			if errSeal != nil {
				return errSeal
			}
			if errPut := meta.Put([]byte("key-check"), sealed); errPut != nil {
				return errPut
			}
		}
		return nil
	})
	if err == nil {
		err = recoverActiveBolt(db, aead, epoch, "proxy-restarted-before-finalization")
	}
	if err != nil {
		_ = db.Close()
		return errors.New("capture journal could not be recovered")
	}
	s.mu.Lock()
	s.db = db
	s.aead = aead
	s.epoch = epoch
	if s.streams == nil {
		s.streams = make(map[string]*CaptureStream)
	}
	if s.retries == nil {
		s.retries = make(map[string]*CaptureStream)
	}
	s.mu.Unlock()
	return nil
}

func encryptCapture(aead cipher.AEAD, data, aad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, data, aad), nil
}
func decryptCapture(aead cipher.AEAD, data, aad []byte) ([]byte, error) {
	n := aead.NonceSize()
	if len(data) < n {
		return nil, errors.New("invalid capture ciphertext")
	}
	return aead.Open(nil, data[:n], data[n:], aad)
}
func captureSequence(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func publishCapture(tx *bolt.Tx, aead cipher.AEAD, epoch string, e CaptureEvent) error {
	b := tx.Bucket(captureEvents)
	seq, err := b.NextSequence()
	if err != nil {
		return err
	}
	e.Sequence, e.Epoch = seq, epoch
	data, err := encodeCaptureEvent(e)
	if err != nil {
		return err
	}
	sealed, err := encryptCapture(aead, data, captureSequence(seq))
	if err != nil {
		return err
	}
	return b.Put(captureSequence(seq), sealed)
}

func recoverActiveBolt(db captureJournal, aead cipher.AEAD, epoch, reason string) error {
	return db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(captureActive)
		cursor := bucket.Cursor()
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			data, err := decryptCapture(aead, value, key)
			if err != nil {
				return err
			}
			var e CaptureEvent
			if err = decodeCaptureEvent(data, &e); err != nil {
				return err
			}
			e.Event, e.State, e.Reason = "end", "partial", reason
			if err = publishCapture(tx, aead, epoch, e); err != nil {
				return err
			}
			if err = cursor.Delete(); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *CaptureSpool) appendBatch(events []CaptureEvent, generation uint64) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	return s.appendBatchUnderDBRLock(events, generation)
}

// Coalesces concurrent stream flushes into one bbolt commit without stalling an uncontended writer.
func (s *CaptureSpool) appendBatchUnderDBRLock(events []CaptureEvent, generation uint64) error {
	req := &captureWriteReq{events: events, generation: generation, done: make(chan error, 1)}
	s.writeMu.Lock()
	if s.writeCond == nil {
		s.writeCond = sync.NewCond(&s.writeMu)
	}
	s.writeQueue = append(s.writeQueue, req)
	for !req.claimed && (s.writing || s.writeQueue[0] != req) {
		s.writeCond.Wait()
	}
	if req.claimed {
		s.writeMu.Unlock()
		return <-req.done
	}
	s.writing = true
	n := min(len(s.writeQueue), captureWriteBatchMax)
	batch := make([]*captureWriteReq, n)
	copy(batch, s.writeQueue[:n])
	for _, item := range batch {
		item.claimed = true
	}
	s.writeQueue = s.writeQueue[n:]
	if len(s.writeQueue) == 0 {
		s.writeQueue = nil
	}
	s.writeMu.Unlock()

	err := s.commitWriteBatch(batch)
	for _, item := range batch {
		item.done <- err
	}

	s.writeMu.Lock()
	s.writing = false
	s.writeCond.Broadcast()
	s.writeMu.Unlock()
	return err
}

func (s *CaptureSpool) commitWriteBatch(batch []*captureWriteReq) error {
	s.mu.Lock()
	db, aead, epoch, gen := s.db, s.aead, s.epoch, s.generation
	s.mu.Unlock()
	if db == nil {
		return errors.New("capture storage unavailable")
	}
	activeBatch := batch[:0:0]
	for _, req := range batch {
		if req.generation == gen && len(req.events) > 0 {
			activeBatch = append(activeBatch, req)
		}
	}
	if len(activeBatch) == 0 {
		return nil
	}
	err := db.Update(func(tx *bolt.Tx) error {
		active := tx.Bucket(captureActive)
		for _, req := range activeBatch {
			for _, event := range req.events {
				if errPublish := publishCapture(tx, aead, epoch, event); errPublish != nil {
					return errPublish
				}
			}
			last := req.events[len(req.events)-1]
			if last.Event == "end" {
				if errDel := active.Delete([]byte(last.ID)); errDel != nil {
					return errDel
				}
				continue
			}
			last.Chunk = nil
			data, errMarshal := encodeCaptureEvent(last)
			if errMarshal != nil {
				return errMarshal
			}
			sealed, errSeal := encryptCapture(aead, data, []byte(last.ID))
			if errSeal != nil {
				return errSeal
			}
			if errPut := active.Put([]byte(last.ID), sealed); errPut != nil {
				return errPut
			}
		}
		return nil
	})
	s.mu.Lock()
	if err != nil {
		s.error = "Capture storage write failed; a transaction may be incomplete"
	} else {
		for _, req := range activeBatch {
			last := req.events[len(req.events)-1]
			if last.Event == "end" {
				delete(s.streams, last.ID)
				delete(s.retries, last.ID)
			}
		}
	}
	s.mu.Unlock()
	return err
}

func (s *CaptureSpool) markRetryFinalization(stream *CaptureStream) {
	s.mu.Lock()
	if s.retries == nil {
		s.retries = make(map[string]*CaptureStream)
	}
	if _, exists := s.streams[stream.event.ID]; exists {
		s.retries[stream.event.ID] = stream
	}
	s.mu.Unlock()
}

func (s *CaptureSpool) retryFinalizations() {
	s.mu.Lock()
	if len(s.retries) == 0 {
		s.mu.Unlock()
		return
	}
	streams := make([]*CaptureStream, 0, len(s.retries))
	for _, stream := range s.retries {
		streams = append(streams, stream)
	}
	s.mu.Unlock()
	healthy, retried := true, false
	for _, stream := range streams {
		ok, attempted := stream.retryFinalization()
		healthy = healthy && ok
		retried = retried || attempted
	}
	if healthy && retried {
		s.mu.Lock()
		if len(s.retries) == 0 {
			s.error = ""
		}
		s.mu.Unlock()
	}
}

func (s *CaptureSpool) Page(after uint64) CapturePage {
	s.retryFinalizations()
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	s.mu.Lock()
	db, aead, epoch, errMsg := s.db, s.aead, s.epoch, s.error
	s.mu.Unlock()
	p := CapturePage{Version: 2, Epoch: epoch, Error: errMsg, Records: []CaptureEvent{}}
	if db == nil {
		return p
	}
	err := db.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(captureEvents).Cursor()
		for key, value := cursor.Seek(captureSequence(after)); key != nil; key, value = cursor.Next() {
			if binary.BigEndian.Uint64(key) <= after {
				continue
			}
			data, errDecrypt := decryptCapture(aead, value, key)
			if errDecrypt != nil {
				return errDecrypt
			}
			var e CaptureEvent
			if errDecode := decodeCaptureEvent(data, &e); errDecode != nil {
				return errDecode
			}
			p.Records = append(p.Records, e)
			if len(p.Records) == CapturePageRecords {
				break
			}
		}
		return nil
	})
	if err != nil {
		p.Error = "Capture journal read failed"
		p.Records = []CaptureEvent{}
	}
	return p
}

func (s *CaptureSpool) Acknowledge(epoch string, sequence uint64) error {
	return s.AcknowledgeContext(context.Background(), epoch, sequence)
}

func (s *CaptureSpool) AcknowledgeContext(ctx context.Context, epoch string, sequence uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.dbMu.RLock()
	s.mu.Lock()
	db, currentEpoch := s.db, s.epoch
	s.mu.Unlock()
	if db == nil || epoch != currentEpoch {
		s.dbMu.RUnlock()
		return errors.New("capture acknowledgement epoch mismatch")
	}

	var nothingToDelete, drained bool
	err := db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(captureEvents)
		if sequence > b.Sequence() {
			return errors.New("invalid capture acknowledgement")
		}
		firstKey, _ := b.Cursor().First()
		if firstKey == nil {
			nothingToDelete, drained = true, true
		} else if binary.BigEndian.Uint64(firstKey) > sequence {
			nothingToDelete = true
		}
		return nil
	})
	if err != nil {
		s.dbMu.RUnlock()
		return err
	}
	if nothingToDelete {
		s.dbMu.RUnlock()
		if drained {
			s.compactIfDrained(s.compactThreshold())
		}
		return nil
	}

	for {
		if err = ctx.Err(); err != nil {
			s.dbMu.RUnlock()
			return err
		}
		var more bool
		err = db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(captureEvents)
			if sequence > b.Sequence() {
				return errors.New("invalid capture acknowledgement")
			}
			cursor := b.Cursor()
			deleted := 0
			for key, _ := cursor.First(); key != nil && binary.BigEndian.Uint64(key) <= sequence; key, _ = cursor.Next() {
				if deleted >= captureAckDeleteChunk {
					more = true
					break
				}
				if errDel := cursor.Delete(); errDel != nil {
					return errDel
				}
				deleted++
			}
			if !more {
				firstKey, _ := cursor.First()
				drained = firstKey == nil
			}
			return nil
		})
		if err != nil {
			s.dbMu.RUnlock()
			return err
		}
		if !more {
			break
		}
	}
	s.dbMu.RUnlock()
	if drained {
		s.compactIfDrained(s.compactThreshold())
	}
	return nil
}

// Clear is explicit user deletion, distinct from stopping capture or acknowledging committed bytes.
func (s *CaptureSpool) Clear() error {
	return s.ClearContext(context.Background())
}

func (s *CaptureSpool) ClearContext(ctx context.Context) error {
	if err := s.acquirePolicy(ctx); err != nil {
		return err
	}
	defer s.releasePolicy()

	s.mu.Lock()
	s.enabled = false
	s.generation++
	streams := make([]*CaptureStream, 0, len(s.streams))
	for _, stream := range s.streams {
		streams = append(streams, stream)
	}
	s.streams = make(map[string]*CaptureStream)
	s.retries = make(map[string]*CaptureStream)
	s.mu.Unlock()
	for _, stream := range streams {
		stream.abandon()
	}

	s.dbMu.Lock()
	s.mu.Lock()
	dbNil := s.db == nil
	s.mu.Unlock()
	if dbNil {
		if s.dir == "" {
			s.dbMu.Unlock()
			return nil
		}
		if err := s.open(); err != nil {
			s.dbMu.Unlock()
			return err
		}
	}
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	epoch := uuid.NewString()
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{captureEvents, captureActive} {
			if err := tx.DeleteBucket(name); err != nil {
				return err
			}
			if _, err := tx.CreateBucket(name); err != nil {
				return err
			}
		}
		return tx.Bucket(captureMeta).Put([]byte("epoch"), []byte(epoch))
	}); err != nil {
		s.dbMu.Unlock()
		return errors.New("capture journal could not be cleared")
	}
	s.mu.Lock()
	s.epoch, s.error = epoch, ""
	s.mu.Unlock()
	s.compactDrainedLocked(clearCaptureCompactMinBytes)
	s.dbMu.Unlock()
	return nil
}
