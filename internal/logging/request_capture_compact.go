package logging

import (
	"os"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

func (s *CaptureSpool) compactThreshold() int64 {
	if s.compactMin > 0 {
		return s.compactMin
	}
	return defaultCaptureCompactMinBytes
}

func (s *CaptureSpool) compactIfDrained(minBytes int64) {
	if s.dir == "" || minBytes <= 0 {
		return
	}
	dbPath := filepath.Join(s.dir, "captures.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.Size() < minBytes {
		return
	}
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.compactDrainedLocked(minBytes)
}

// Rewrites an empty-events journal to reclaim bbolt's non-shrinking file space while preserving epoch,
// key-check, sequence counter and active-stream recovery entries. Caller must hold s.dbMu.Lock().
func (s *CaptureSpool) compactDrainedLocked(minBytes int64) {
	if s.dir == "" || minBytes <= 0 {
		return
	}
	s.mu.Lock()
	rawDB, ok := s.db.(*bolt.DB)
	s.mu.Unlock()
	if !ok || rawDB == nil {
		return
	}
	dbPath := filepath.Join(s.dir, "captures.db")
	info, err := os.Stat(dbPath)
	if err != nil || info.Size() < minBytes {
		return
	}

	type kv struct{ k, v []byte }
	var (
		seq    uint64
		meta   []kv
		active []kv
		empty  bool
	)
	if err = rawDB.View(func(tx *bolt.Tx) error {
		events := tx.Bucket(captureEvents)
		if k, _ := events.Cursor().First(); k != nil {
			return nil
		}
		empty = true
		seq = events.Sequence()
		if mb := tx.Bucket(captureMeta); mb != nil {
			_ = mb.ForEach(func(k, v []byte) error {
				meta = append(meta, kv{append([]byte(nil), k...), append([]byte(nil), v...)})
				return nil
			})
		}
		if ab := tx.Bucket(captureActive); ab != nil {
			_ = ab.ForEach(func(k, v []byte) error {
				active = append(active, kv{append([]byte(nil), k...), append([]byte(nil), v...)})
				return nil
			})
		}
		return nil
	}); err != nil || !empty {
		return
	}

	compactPath := filepath.Join(s.dir, captureCompactTempName)
	_ = os.Remove(compactPath)
	fresh, err := openCaptureBolt(compactPath)
	if err != nil {
		return
	}
	err = fresh.Update(func(tx *bolt.Tx) error {
		eb, errCreate := tx.CreateBucketIfNotExists(captureEvents)
		if errCreate != nil {
			return errCreate
		}
		if errSeq := eb.SetSequence(seq); errSeq != nil {
			return errSeq
		}
		ab, errCreate := tx.CreateBucketIfNotExists(captureActive)
		if errCreate != nil {
			return errCreate
		}
		for _, item := range active {
			if errPut := ab.Put(item.k, item.v); errPut != nil {
				return errPut
			}
		}
		mb, errCreate := tx.CreateBucketIfNotExists(captureMeta)
		if errCreate != nil {
			return errCreate
		}
		for _, item := range meta {
			if errPut := mb.Put(item.k, item.v); errPut != nil {
				return errPut
			}
		}
		return nil
	})
	closeErr := fresh.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(compactPath)
		return
	}

	// Swap requires closing the open bbolt handle first on Windows; reopen original on rename error.
	s.mu.Lock()
	s.db = nil
	s.mu.Unlock()
	if err = rawDB.Close(); err != nil {
		_ = os.Remove(compactPath)
		if reopened, errReopen := openCaptureBolt(dbPath); errReopen == nil {
			s.mu.Lock()
			s.db = reopened
			s.mu.Unlock()
		}
		return
	}
	if err = os.Rename(compactPath, dbPath); err != nil {
		_ = os.Remove(compactPath)
	}
	if reopened, errReopen := openCaptureBolt(dbPath); errReopen == nil {
		s.mu.Lock()
		s.db = reopened
		s.mu.Unlock()
	}
}
