package kvstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
	"go.etcd.io/bbolt"
	bbolterrors "go.etcd.io/bbolt/errors"
)

const (
	envelopeVersionV1      byte = 0x01
	envelopeHeaderSize          = 9
	defaultSweepInterval        = 5 * time.Minute
	defaultSweepBatchSize       = 256
	defaultBoltOpenTimeout      = 5 * time.Second
	maxCorruptBackups           = 2
)

var (
	boltKVBucket   = []byte("cpa_kv")
	errStoreClosed = errors.New("kvstore: bolt store is not open")
	errNoMutation  = errors.New("kvstore: no mutation")

	_ KVClient = (*BoltStore)(nil)
)

func encodeEnvelope(value []byte, expiresAtUnixNano int64) []byte {
	buf := make([]byte, envelopeHeaderSize+len(value))
	buf[0] = envelopeVersionV1
	binary.BigEndian.PutUint64(buf[1:envelopeHeaderSize], uint64(expiresAtUnixNano))
	copy(buf[envelopeHeaderSize:], value)
	return buf
}

func decodeEnvelope(raw []byte, nowUnixNano int64) (payload []byte, expiresAt int64, expired bool, err error) {
	if len(raw) < envelopeHeaderSize {
		return nil, 0, false, fmt.Errorf("kvstore: corrupted entry (len=%d)", len(raw))
	}
	if raw[0] != envelopeVersionV1 {
		return nil, 0, false, fmt.Errorf("kvstore: unsupported envelope version %d", raw[0])
	}
	exp := int64(binary.BigEndian.Uint64(raw[1:envelopeHeaderSize]))
	if exp > 0 && nowUnixNano >= exp {
		return nil, exp, true, nil
	}
	return raw[envelopeHeaderSize:], exp, false, nil
}

// BoltStoreOption configures optional behavior on BoltStore.
type BoltStoreOption func(*BoltStore)

// WithNowFunc overrides the clock function used for TTL evaluation.
func WithNowFunc(fn func() time.Time) BoltStoreOption {
	return func(s *BoltStore) {
		if fn != nil {
			s.nowFunc = fn
		}
	}
}

// WithSweepInterval sets the background expired-key sweep interval.
// A non-positive interval disables the background sweeper goroutine.
func WithSweepInterval(interval time.Duration) BoltStoreOption {
	return func(s *BoltStore) {
		s.sweepInterval = interval
	}
}

// WithSweepBatchSize sets the maximum number of expired keys deleted per sweep batch.
func WithSweepBatchSize(batchSize int) BoltStoreOption {
	return func(s *BoltStore) {
		if batchSize > 0 {
			s.sweepBatchSize = batchSize
		}
	}
}

// WithSyncMode configures how local bbolt write transactions synchronize to disk
// ("sync", "batch", or "periodic"). Empty or unrecognized values default to config.DefaultKVStoreSyncMode ("periodic").
func WithSyncMode(mode string) BoltStoreOption {
	return func(s *BoltStore) {
		s.syncMode = normalizeSyncMode(mode)
	}
}

// WithSyncInterval sets the background sync interval used when sync mode is "periodic".
// A non-positive interval disables the background periodic sync goroutine (Close still syncs).
func WithSyncInterval(interval time.Duration) BoltStoreOption {
	return func(s *BoltStore) {
		s.syncInterval = interval
	}
}

// WithTTLRefreshThreshold configures lazy sliding-TTL refresh throttling in (0, 1).
// Values outside (0, 1) (including 0) disable throttling so every TTL refresh writes.
func WithTTLRefreshThreshold(threshold float64) BoltStoreOption {
	return func(s *BoltStore) {
		s.ttlRefreshThreshold = normalizeTTLRefreshThreshold(threshold)
	}
}

func normalizeSyncMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.KVStoreSyncModeSync:
		return config.KVStoreSyncModeSync
	case config.KVStoreSyncModeBatch:
		return config.KVStoreSyncModeBatch
	case config.KVStoreSyncModePeriodic:
		return config.KVStoreSyncModePeriodic
	default:
		return config.DefaultKVStoreSyncMode
	}
}

func normalizeTTLRefreshThreshold(threshold float64) float64 {
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold >= 1 {
		return 0
	}
	return threshold
}

func shouldSkipTTLRefresh(remaining, requestedTTL time.Duration, threshold float64) bool {
	if threshold <= 0 || threshold >= 1 || requestedTTL <= 0 || remaining <= 0 {
		return false
	}
	if remaining > requestedTTL {
		return false
	}
	return float64(remaining) >= float64(requestedTTL)*threshold
}

type boltStoreConfig struct {
	syncMode            string
	syncInterval        time.Duration
	ttlRefreshThreshold float64
}

func resolveBoltStoreConfig(opts ...BoltStoreOption) boltStoreConfig {
	probe := &BoltStore{
		syncMode:            config.DefaultKVStoreSyncMode,
		syncInterval:        config.DefaultKVStoreSyncInterval,
		ttlRefreshThreshold: config.DefaultKVStoreTTLRefreshThreshold,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(probe)
		}
	}
	syncMode := normalizeSyncMode(probe.syncMode)
	syncInterval := probe.syncInterval
	if syncMode != config.KVStoreSyncModePeriodic || syncInterval < 0 {
		syncInterval = 0
	}
	return boltStoreConfig{
		syncMode:            syncMode,
		syncInterval:        syncInterval,
		ttlRefreshThreshold: normalizeTTLRefreshThreshold(probe.ttlRefreshThreshold),
	}
}

// BoltStore implements KVClient backed by a local bbolt database file.
type BoltStore struct {
	db                  *bbolt.DB
	path                string
	nowFunc             func() time.Time
	sweepInterval       time.Duration
	sweepBatchSize      int
	syncMode            string
	syncInterval        time.Duration
	ttlRefreshThreshold float64
	openTimeout         time.Duration
	noSync              bool
	batchWrites         bool
	dirty               atomic.Bool
	writeMu             sync.RWMutex
	closing             bool
	stopCh              chan struct{}
	doneCh              chan struct{}
	syncDoneCh          chan struct{}
	closeOnce           sync.Once
	closeErr            error
	runUpdate           func(func(*bbolt.Tx) error) error
	runSync             func() error
	syncTickCh          <-chan time.Time
	beforeSweepDelete   func(batch [][]byte)
}

func isBoltCorruptionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, bbolterrors.ErrTimeout) || errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
		return false
	}
	if errors.Is(err, bbolterrors.ErrInvalid) ||
		errors.Is(err, bbolterrors.ErrChecksum) ||
		errors.Is(err, bbolterrors.ErrVersionMismatch) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// bbolt returns an unexported formatted error ("file size too small <N>")
	// when a non-empty database file was truncated below two meta pages.
	return strings.HasPrefix(err.Error(), "file size too small ")
}

func quarantineCorruptBoltFile(resolvedPath string, now time.Time) (string, error) {
	info, errStat := os.Lstat(resolvedPath)
	if errStat != nil {
		return "", errStat
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("kvstore: refuse to quarantine non-regular file %q (mode %s)", resolvedPath, info.Mode())
	}
	if now.IsZero() {
		now = time.Now()
	}
	ts := now.UTC().Format("20060102T150405Z")
	basePrefix := resolvedPath + ".corrupt."
	backupPath := basePrefix + ts
	for suffix := 1; ; suffix++ {
		_, errExists := os.Lstat(backupPath)
		if errors.Is(errExists, os.ErrNotExist) {
			break
		}
		if errExists != nil {
			return "", fmt.Errorf("kvstore: stat corrupt backup path %q: %w", backupPath, errExists)
		}
		backupPath = fmt.Sprintf("%s%s.%d", basePrefix, ts, suffix)
	}
	if errRename := os.Rename(resolvedPath, backupPath); errRename != nil {
		return "", fmt.Errorf("kvstore: rename corrupt db %q -> %q: %w", resolvedPath, backupPath, errRename)
	}
	if runtime.GOOS != "windows" {
		if errChmod := os.Chmod(backupPath, 0o600); errChmod != nil {
			log.Warnf("kvstore: chmod 0600 on quarantined db %s failed: %v", backupPath, errChmod)
		}
	}
	pruneCorruptBoltBackups(resolvedPath, filepath.Base(backupPath), maxCorruptBackups)
	return backupPath, nil
}

func pruneCorruptBoltBackups(resolvedPath, keepName string, maxKeep int) {
	if maxKeep < 1 {
		maxKeep = 1
	}
	dir := filepath.Dir(resolvedPath)
	prefix := filepath.Base(resolvedPath) + ".corrupt."
	entries, errReadDir := os.ReadDir(dir)
	if errReadDir != nil {
		log.Warnf("kvstore: read dir %s for corrupt backup pruning failed: %v", dir, errReadDir)
		return
	}
	type backupEntry struct {
		name    string
		path    string
		modTime time.Time
		pinned  bool
	}
	var backups []backupEntry
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		info, errLstat := os.Lstat(fullPath)
		if errLstat != nil || !info.Mode().IsRegular() {
			continue
		}
		backups = append(backups, backupEntry{
			name:    name,
			path:    fullPath,
			modTime: info.ModTime(),
			pinned:  name == keepName,
		})
	}
	if len(backups) <= maxKeep {
		return
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].pinned != backups[j].pinned {
			return backups[i].pinned
		}
		if !backups[i].modTime.Equal(backups[j].modTime) {
			return backups[i].modTime.After(backups[j].modTime)
		}
		return backups[i].name > backups[j].name
	})
	for _, stale := range backups[maxKeep:] {
		if errRemove := os.Remove(stale.path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			log.Warnf("kvstore: remove stale corrupt backup %s failed: %v", stale.path, errRemove)
		}
	}
}

// OpenBoltStore resolves path, creates parent directories, opens the bbolt file,
// ensures the KV bucket exists, and starts background maintenance goroutines.
func OpenBoltStore(path string, opts ...BoltStoreOption) (*BoltStore, error) {
	resolvedPath, errResolve := ResolvePath(path)
	if errResolve != nil {
		return nil, errResolve
	}
	if errMkdir := os.MkdirAll(filepath.Dir(resolvedPath), 0o755); errMkdir != nil {
		return nil, fmt.Errorf("kvstore: create parent directory: %w", errMkdir)
	}

	store := &BoltStore{
		path:                resolvedPath,
		nowFunc:             time.Now,
		sweepInterval:       defaultSweepInterval,
		sweepBatchSize:      defaultSweepBatchSize,
		syncMode:            config.DefaultKVStoreSyncMode,
		syncInterval:        config.DefaultKVStoreSyncInterval,
		ttlRefreshThreshold: config.DefaultKVStoreTTLRefreshThreshold,
		openTimeout:         defaultBoltOpenTimeout,
		stopCh:              make(chan struct{}),
		doneCh:              make(chan struct{}),
		syncDoneCh:          make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(store)
		}
	}
	if store.nowFunc == nil {
		store.nowFunc = time.Now
	}
	if store.sweepBatchSize <= 0 {
		store.sweepBatchSize = defaultSweepBatchSize
	}
	if store.openTimeout <= 0 {
		store.openTimeout = defaultBoltOpenTimeout
	}
	store.syncMode = normalizeSyncMode(store.syncMode)
	store.ttlRefreshThreshold = normalizeTTLRefreshThreshold(store.ttlRefreshThreshold)
	store.noSync = store.syncMode == config.KVStoreSyncModePeriodic
	store.batchWrites = store.syncMode == config.KVStoreSyncModeBatch
	if !store.noSync || store.syncInterval < 0 {
		store.syncInterval = 0
	}

	boltOpts := &bbolt.Options{
		Timeout:        store.openTimeout,
		NoSync:         store.noSync,
		NoFreelistSync: store.noSync,
	}
	db, errOpen := bbolt.Open(resolvedPath, 0o600, boltOpts)
	if errOpen != nil && isBoltCorruptionError(errOpen) {
		backupPath, errQuarantine := quarantineCorruptBoltFile(resolvedPath, store.now())
		if errQuarantine != nil {
			return nil, fmt.Errorf("kvstore: open bolt db: %w (quarantine failed: %v)", errOpen, errQuarantine)
		}
		log.Warnf("kvstore: quarantined corrupt bolt database %s -> %s (%v); reopening fresh database", resolvedPath, backupPath, errOpen)
		db, errOpen = bbolt.Open(resolvedPath, 0o600, boltOpts)
		if errOpen != nil {
			return nil, fmt.Errorf("kvstore: open bolt db after quarantine %s: %w", backupPath, errOpen)
		}
	} else if errOpen != nil {
		return nil, fmt.Errorf("kvstore: open bolt db: %w", errOpen)
	}
	if errInit := db.Update(func(tx *bbolt.Tx) error {
		_, errBucket := tx.CreateBucketIfNotExists(boltKVBucket)
		return errBucket
	}); errInit != nil {
		_ = db.Close()
		return nil, fmt.Errorf("kvstore: initialize bucket: %w", errInit)
	}
	store.db = db
	if store.runSync == nil {
		store.runSync = db.Sync
	}
	if store.noSync {
		if errInitSync := store.syncDB(); errInitSync != nil {
			_ = db.Close()
			return nil, fmt.Errorf("kvstore: initial sync: %w", errInitSync)
		}
	}
	if store.runUpdate == nil {
		if store.batchWrites {
			store.runUpdate = db.Batch
		} else {
			store.runUpdate = db.Update
		}
	}
	if store.sweepInterval > 0 {
		go store.runSweeper()
	} else {
		close(store.doneCh)
	}
	if store.noSync && (store.syncInterval > 0 || store.syncTickCh != nil) {
		go store.runSyncer()
	} else {
		close(store.syncDoneCh)
	}
	return store, nil
}

// Path returns the resolved absolute file path of the underlying bbolt database.
func (s *BoltStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// SyncMode returns the active synchronization mode ("sync", "batch", or "periodic").
func (s *BoltStore) SyncMode() string {
	if s == nil {
		return ""
	}
	return s.syncMode
}

// SyncInterval returns the configured periodic sync interval (0 when not using periodic syncing).
func (s *BoltStore) SyncInterval() time.Duration {
	if s == nil {
		return 0
	}
	return s.syncInterval
}

// TTLRefreshThreshold returns the active sliding-TTL refresh threshold in [0, 1).
func (s *BoltStore) TTLRefreshThreshold() float64 {
	if s == nil {
		return 0
	}
	return s.ttlRefreshThreshold
}

// Close stops background goroutines, flushes pending writes in periodic mode,
// and closes the underlying bbolt database. Calling Close multiple times is safe and idempotent.
func (s *BoltStore) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
		<-s.syncDoneCh
		if s.db != nil {
			var errSync error
			if s.noSync {
				s.writeMu.Lock()
				s.closing = true
				errSync = s.syncDB()
				if errSync == nil {
					s.dirty.Store(false)
				}
				s.writeMu.Unlock()
			}
			errClose := s.db.Close()
			if errSync != nil && errClose != nil {
				s.closeErr = errors.Join(errSync, errClose)
			} else if errSync != nil {
				s.closeErr = errSync
			} else {
				s.closeErr = errClose
			}
		}
	})
	return s.closeErr
}

func (s *BoltStore) now() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *BoltStore) syncDB() error {
	if s == nil || s.db == nil {
		return errStoreClosed
	}
	runner := s.db.Sync
	if s.runSync != nil {
		runner = s.runSync
	}
	return runner()
}

func (s *BoltStore) syncIfDirty() error {
	if !s.dirty.Swap(false) {
		return nil
	}
	if errSync := s.syncDB(); errSync != nil {
		s.dirty.Store(true)
		return errSync
	}
	return nil
}

func (s *BoltStore) view(fn func(tx *bbolt.Tx, now time.Time) error) error {
	return s.db.View(func(tx *bbolt.Tx) error {
		return fn(tx, s.now())
	})
}

func (s *BoltStore) update(fn func(tx *bbolt.Tx, now time.Time) error) error {
	if s.noSync {
		s.writeMu.RLock()
		if s.closing {
			s.writeMu.RUnlock()
			return bbolterrors.ErrDatabaseNotOpen
		}
		defer s.writeMu.RUnlock()
	}
	runner := s.db.Update
	if s.runUpdate != nil {
		runner = s.runUpdate
	}
	errUpdate := runner(func(tx *bbolt.Tx) error {
		return fn(tx, s.now())
	})
	if errors.Is(errUpdate, errNoMutation) {
		return nil
	}
	if errUpdate == nil && s.noSync {
		s.dirty.Store(true)
	}
	return errUpdate
}

func checkContext(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func ceilDurationTTL(value time.Duration, unit time.Duration) (time.Duration, error) {
	if value <= 0 || unit <= 0 {
		return 0, nil
	}
	units := DurationCeil(value, unit)
	if units > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("kvstore: ttl duration overflows int64 nanoseconds")
	}
	return time.Duration(units * int64(unit)), nil
}

func computeExpiresAtUnixNano(now time.Time, ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, nil
	}
	if now.IsZero() {
		return 0, fmt.Errorf("kvstore: current time is zero")
	}
	sec := now.Unix()
	nsec := int64(now.Nanosecond())
	const nsPerSec = int64(time.Second)
	if sec > math.MaxInt64/nsPerSec || sec < math.MinInt64/nsPerSec {
		return 0, fmt.Errorf("kvstore: current time overflows unix nanoseconds")
	}
	secNano := sec * nsPerSec
	if (nsec > 0 && secNano > math.MaxInt64-nsec) || (nsec < 0 && secNano < math.MinInt64-nsec) {
		return 0, fmt.Errorf("kvstore: current time overflows unix nanoseconds")
	}
	nowNano := secNano + nsec
	ttlNano := int64(ttl)
	if nowNano > 0 && ttlNano > math.MaxInt64-nowNano {
		return 0, fmt.Errorf("kvstore: expiration time overflows int64 nanoseconds")
	}
	expiresAt := nowNano + ttlNano
	if expiresAt <= 0 {
		return 0, fmt.Errorf("kvstore: expiration time must be positive unix nanoseconds")
	}
	return expiresAt, nil
}

// KVGet retrieves the value for key if it exists and has not expired.
func (s *BoltStore) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return nil, false, errCtx
	}
	if s == nil || s.db == nil {
		return nil, false, errStoreClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, false, fmt.Errorf("home kv: key is empty")
	}
	var value []byte
	var found bool
	errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(key))
		if raw == nil {
			return nil
		}
		payload, _, expired, errDecode := decodeEnvelope(raw, nowNano)
		if errDecode != nil {
			return errDecode
		}
		if expired {
			return nil
		}
		value = bytes.Clone(payload)
		if value == nil {
			value = []byte{}
		}
		found = true
		return nil
	})
	if errView != nil {
		return nil, false, errView
	}
	return value, found, nil
}

// KVSet stores key and value with optional TTL and NX/XX conditions.
func (s *BoltStore) KVSet(ctx context.Context, key string, value []byte, opts KVSetOptions) (bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return false, errCtx
	}
	if s == nil || s.db == nil {
		return false, errStoreClosed
	}
	if _, errArgs := BuildSetArgs(key, value, opts); errArgs != nil {
		return false, errArgs
	}
	key = strings.TrimSpace(key)

	var ttl time.Duration
	if opts.EX > 0 {
		var errTTL error
		ttl, errTTL = ceilDurationTTL(opts.EX, time.Second)
		if errTTL != nil {
			return false, errTTL
		}
	} else if opts.PX > 0 {
		var errTTL error
		ttl, errTTL = ceilDurationTTL(opts.PX, time.Millisecond)
		if errTTL != nil {
			return false, errTTL
		}
	}

	keyBytes := []byte(key)
	canThrottleSameValue := s.ttlRefreshThreshold > 0 && !opts.NX && ttl > 0
	if opts.NX || opts.XX || canThrottleSameValue {
		var fastReturn bool
		var fastResult bool
		errView := s.db.View(func(tx *bbolt.Tx) error {
			b := tx.Bucket(boltKVBucket)
			if b == nil {
				if opts.XX {
					if _, errExp := computeExpiresAtUnixNano(s.now(), ttl); errExp != nil {
						return errExp
					}
					fastReturn = true
					fastResult = false
				}
				return nil
			}
			raw := b.Get(keyBytes)
			if raw == nil {
				if opts.XX {
					if _, errExp := computeExpiresAtUnixNano(s.now(), ttl); errExp != nil {
						return errExp
					}
					fastReturn = true
					fastResult = false
				}
				return nil
			}
			if !opts.NX && !opts.XX && len(raw) >= envelopeHeaderSize && raw[0] == envelopeVersionV1 && !bytes.Equal(raw[envelopeHeaderSize:], value) {
				// Payload differs; fall through directly to s.update without sampling clock outside the write lock.
				return nil
			}
			now := s.now()
			nowNano := now.UnixNano()
			payload, currentExpiresAt, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode != nil {
				return errDecode
			}
			if expired {
				return nil
			}
			if opts.NX {
				if _, errExp := computeExpiresAtUnixNano(now, ttl); errExp != nil {
					return errExp
				}
				fastReturn = true
				fastResult = false
				return nil
			}
			if canThrottleSameValue && bytes.Equal(payload, value) && currentExpiresAt > 0 &&
				shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), ttl, s.ttlRefreshThreshold) {
				if _, errExp := computeExpiresAtUnixNano(now, ttl); errExp != nil {
					return errExp
				}
				fastReturn = true
				fastResult = true
				return nil
			}
			return nil
		})
		if errView != nil {
			return false, errView
		}
		if fastReturn {
			return fastResult, nil
		}
	}

	var written bool
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		written = false
		mutated := false
		nowNano := now.UnixNano()
		expiresAt, errExp := computeExpiresAtUnixNano(now, ttl)
		if errExp != nil {
			return errExp
		}
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return fmt.Errorf("kvstore: bucket not found")
		}
		var exists bool
		var currentPayload []byte
		var currentExpiresAt int64
		if raw := b.Get(keyBytes); raw != nil {
			payload, exp, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode != nil {
				return errDecode
			}
			if expired {
				if errDel := b.Delete(keyBytes); errDel != nil {
					return errDel
				}
				mutated = true
				exists = false
			} else {
				exists = true
				currentPayload = payload
				currentExpiresAt = exp
			}
		}
		if opts.NX && exists {
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if opts.XX && !exists {
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if exists && canThrottleSameValue && bytes.Equal(currentPayload, value) && currentExpiresAt > 0 &&
			shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), ttl, s.ttlRefreshThreshold) {
			written = true
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if errPut := b.Put(keyBytes, encodeEnvelope(value, expiresAt)); errPut != nil {
			return errPut
		}
		written = true
		return nil
	})
	if errUpdate != nil {
		return false, errUpdate
	}
	return written, nil
}

// KVSetNX stores value only when key does not currently exist (or has expired).
func (s *BoltStore) KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return false, errCtx
	}
	return s.KVSet(ctx, key, value, KVSetOptions{NX: true, EX: ttl})
}

// KVCompareAndSwap atomically updates key to value if its current state matches expectedExists and expected.
func (s *BoltStore) KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return false, errCtx
	}
	if s == nil || s.db == nil {
		return false, errStoreClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return false, fmt.Errorf("home kv: key is empty")
	}
	if ttl < 0 {
		return false, fmt.Errorf("home kv: ttl must not be negative")
	}

	var roundedTTL time.Duration
	if ttl > 0 {
		var errTTL error
		roundedTTL, errTTL = ceilDurationTTL(ttl, time.Millisecond)
		if errTTL != nil {
			return false, errTTL
		}
	}

	keyBytes := []byte(key)
	sameValueTTLRefresh := s.ttlRefreshThreshold > 0 && expectedExists && roundedTTL > 0 && bytes.Equal(expected, value)
	var fastReturn bool
	var fastResult bool
	errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
		if _, errExp := computeExpiresAtUnixNano(now, roundedTTL); errExp != nil {
			return errExp
		}
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			if expectedExists {
				fastReturn = true
				fastResult = false
			}
			return nil
		}
		raw := b.Get(keyBytes)
		if raw == nil {
			if expectedExists {
				fastReturn = true
				fastResult = false
			}
			return nil
		}
		payload, currentExpiresAt, expired, errDecode := decodeEnvelope(raw, nowNano)
		if errDecode != nil {
			return errDecode
		}
		if expired {
			return nil
		}
		if !expectedExists || !bytes.Equal(payload, expected) {
			fastReturn = true
			fastResult = false
			return nil
		}
		if sameValueTTLRefresh && currentExpiresAt > 0 &&
			shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), roundedTTL, s.ttlRefreshThreshold) {
			fastReturn = true
			fastResult = true
		}
		return nil
	})
	if errView != nil {
		return false, errView
	}
	if fastReturn {
		return fastResult, nil
	}

	var swapped bool
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		swapped = false
		mutated := false
		nowNano := now.UnixNano()
		expiresAt, errExp := computeExpiresAtUnixNano(now, roundedTTL)
		if errExp != nil {
			return errExp
		}
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return fmt.Errorf("kvstore: bucket not found")
		}
		var currentExists bool
		var currentPayload []byte
		var currentExpiresAt int64
		if raw := b.Get(keyBytes); raw != nil {
			payload, exp, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode != nil {
				return errDecode
			}
			if expired {
				if errDel := b.Delete(keyBytes); errDel != nil {
					return errDel
				}
				mutated = true
			} else {
				currentExists = true
				currentPayload = payload
				currentExpiresAt = exp
			}
		}
		if currentExists != expectedExists || (expectedExists && !bytes.Equal(currentPayload, expected)) {
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if sameValueTTLRefresh && currentExpiresAt > 0 &&
			shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), roundedTTL, s.ttlRefreshThreshold) {
			swapped = true
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if errPut := b.Put(keyBytes, encodeEnvelope(value, expiresAt)); errPut != nil {
			return errPut
		}
		swapped = true
		return nil
	})
	if errUpdate != nil {
		return false, errUpdate
	}
	return swapped, nil
}

// KVDel deletes one or more keys and returns the number of unexpired keys removed.
func (s *BoltStore) KVDel(ctx context.Context, keys ...string) (int64, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return 0, errCtx
	}
	if s == nil || s.db == nil {
		return 0, errStoreClosed
	}
	if len(keys) == 0 {
		return 0, nil
	}
	var anyPresent bool
	errView := s.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return nil
		}
		for _, rawKey := range keys {
			key := strings.TrimSpace(rawKey)
			if key == "" {
				continue
			}
			if b.Get([]byte(key)) != nil {
				anyPresent = true
				return nil
			}
		}
		return nil
	})
	if errView != nil {
		return 0, errView
	}
	if !anyPresent {
		return 0, nil
	}
	var deleted int64
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		deleted = 0
		mutated := false
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			if !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		for _, rawKey := range keys {
			key := strings.TrimSpace(rawKey)
			if key == "" {
				continue
			}
			keyBytes := []byte(key)
			raw := b.Get(keyBytes)
			if raw == nil {
				continue
			}
			_, _, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode == nil && !expired {
				deleted++
			}
			if errDel := b.Delete(keyBytes); errDel != nil {
				return errDel
			}
			mutated = true
		}
		if !mutated && !s.batchWrites {
			return errNoMutation
		}
		return nil
	})
	if errUpdate != nil {
		return 0, errUpdate
	}
	return deleted, nil
}

// KVExpire updates the TTL of an existing unexpired key, or immediately deletes it if ttl <= 0.
func (s *BoltStore) KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return false, errCtx
	}
	if s == nil || s.db == nil {
		return false, errStoreClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return false, fmt.Errorf("home kv: key is empty")
	}
	keyBytes := []byte(key)
	var skip bool
	var missing bool
	errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			missing = true
			return nil
		}
		raw := b.Get(keyBytes)
		if raw == nil {
			missing = true
			return nil
		}
		_, currentExpiresAt, expired, errDecode := decodeEnvelope(raw, nowNano)
		if errDecode != nil {
			return errDecode
		}
		if expired {
			return nil
		}
		if ttl > 0 {
			if _, errExp := computeExpiresAtUnixNano(now, ttl); errExp != nil {
				return errExp
			}
			if s.ttlRefreshThreshold > 0 && currentExpiresAt > 0 &&
				shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), ttl, s.ttlRefreshThreshold) {
				skip = true
			}
		}
		return nil
	})
	if errView != nil {
		return false, errView
	}
	if missing {
		return false, nil
	}
	if skip {
		return true, nil
	}

	var updated bool
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		updated = false
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			if !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		raw := b.Get(keyBytes)
		if raw == nil {
			if !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		payload, currentExpiresAt, expired, errDecode := decodeEnvelope(raw, nowNano)
		if errDecode != nil {
			return errDecode
		}
		if expired {
			return b.Delete(keyBytes)
		}
		if ttl <= 0 {
			if errDel := b.Delete(keyBytes); errDel != nil {
				return errDel
			}
			updated = true
			return nil
		}
		expiresAt, errExp := computeExpiresAtUnixNano(now, ttl)
		if errExp != nil {
			return errExp
		}
		if s.ttlRefreshThreshold > 0 && currentExpiresAt > 0 &&
			shouldSkipTTLRefresh(time.Duration(currentExpiresAt-nowNano), ttl, s.ttlRefreshThreshold) {
			updated = true
			if !s.batchWrites {
				return errNoMutation
			}
			return nil
		}
		if errPut := b.Put(keyBytes, encodeEnvelope(payload, expiresAt)); errPut != nil {
			return errPut
		}
		updated = true
		return nil
	})
	if errUpdate != nil {
		return false, errUpdate
	}
	return updated, nil
}

// KVTTL returns the remaining time-to-live of key.
// If key does not exist or has expired, it returns (0, false, nil).
// If key exists and has no expiration, it returns (0, true, nil).
func (s *BoltStore) KVTTL(ctx context.Context, key string) (time.Duration, bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return 0, false, errCtx
	}
	if s == nil || s.db == nil {
		return 0, false, errStoreClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return 0, false, fmt.Errorf("home kv: key is empty")
	}
	var remaining time.Duration
	var found bool
	errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(key))
		if raw == nil {
			return nil
		}
		_, expiresAt, expired, errDecode := decodeEnvelope(raw, nowNano)
		if errDecode != nil {
			return errDecode
		}
		if expired {
			return nil
		}
		found = true
		if expiresAt > 0 {
			remaining = time.Duration(expiresAt - nowNano)
		}
		return nil
	})
	if errView != nil {
		return 0, false, errView
	}
	return remaining, found, nil
}

// KVIncrBy atomically increments the base-10 integer value of key by delta.
func (s *BoltStore) KVIncrBy(ctx context.Context, key string, delta int64) (int64, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return 0, errCtx
	}
	if s == nil || s.db == nil {
		return 0, errStoreClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return 0, fmt.Errorf("home kv: key is empty")
	}
	keyBytes := []byte(key)
	var next int64
	errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
		next = 0
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return fmt.Errorf("kvstore: bucket not found")
		}
		var current int64
		var expiresAt int64
		if raw := b.Get(keyBytes); raw != nil {
			payload, exp, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode != nil {
				return errDecode
			}
			if expired {
				if errDel := b.Delete(keyBytes); errDel != nil {
					return errDel
				}
			} else {
				parsed, errParse := strconv.ParseInt(string(payload), 10, 64)
				if errParse != nil {
					return fmt.Errorf("kvstore: value is not an integer or out of range: %w", errParse)
				}
				current = parsed
				expiresAt = exp
			}
		}
		if (delta > 0 && current > math.MaxInt64-delta) || (delta < 0 && current < math.MinInt64-delta) {
			return fmt.Errorf("kvstore: increment or decrement would overflow")
		}
		next = current + delta
		encoded := encodeEnvelope([]byte(strconv.FormatInt(next, 10)), expiresAt)
		return b.Put(keyBytes, encoded)
	})
	if errUpdate != nil {
		return 0, errUpdate
	}
	return next, nil
}

// KVMGet retrieves multiple keys in a single read transaction.
func (s *BoltStore) KVMGet(ctx context.Context, keys ...string) ([][]byte, []bool, error) {
	if errCtx := checkContext(ctx); errCtx != nil {
		return nil, nil, errCtx
	}
	if s == nil || s.db == nil {
		return nil, nil, errStoreClosed
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	values := make([][]byte, len(keys))
	found := make([]bool, len(keys))
	errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
		nowNano := now.UnixNano()
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return nil
		}
		for i, rawKey := range keys {
			key := strings.TrimSpace(rawKey)
			if key == "" {
				continue
			}
			raw := b.Get([]byte(key))
			if raw == nil {
				continue
			}
			payload, _, expired, errDecode := decodeEnvelope(raw, nowNano)
			if errDecode != nil {
				return errDecode
			}
			if expired {
				continue
			}
			val := bytes.Clone(payload)
			if val == nil {
				val = []byte{}
			}
			values[i] = val
			found[i] = true
		}
		return nil
	})
	if errView != nil {
		return nil, nil, errView
	}
	return values, found, nil
}

// KVMSet writes multiple non-expiring key-value pairs in a single write transaction.
func (s *BoltStore) KVMSet(ctx context.Context, pairs map[string][]byte) error {
	if errCtx := checkContext(ctx); errCtx != nil {
		return errCtx
	}
	if s == nil || s.db == nil {
		return errStoreClosed
	}
	if len(pairs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(pairs))
	for k := range pairs {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("home kv: key is empty")
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return s.update(func(tx *bbolt.Tx, _ time.Time) error {
		b := tx.Bucket(boltKVBucket)
		if b == nil {
			return fmt.Errorf("kvstore: bucket not found")
		}
		for _, rawKey := range keys {
			key := strings.TrimSpace(rawKey)
			if errPut := b.Put([]byte(key), encodeEnvelope(pairs[rawKey], 0)); errPut != nil {
				return errPut
			}
		}
		return nil
	})
}

func (s *BoltStore) isStopped() bool {
	select {
	case <-s.stopCh:
		return true
	default:
		return false
	}
}

func (s *BoltStore) runSweeper() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			if errSweep := s.sweepExpired(); errSweep != nil {
				log.Warnf("kvstore: background sweep failed: %v", errSweep)
			}
		}
	}
}

func (s *BoltStore) runSyncer() {
	defer close(s.syncDoneCh)
	tickCh := s.syncTickCh
	if tickCh == nil {
		ticker := time.NewTicker(s.syncInterval)
		defer ticker.Stop()
		tickCh = ticker.C
	}
	for {
		select {
		case <-s.stopCh:
			return
		case <-tickCh:
			if errSync := s.syncIfDirty(); errSync != nil {
				log.Warnf("kvstore: periodic sync failed: %v", errSync)
			}
		}
	}
}

func (s *BoltStore) sweepExpired() error {
	if s == nil || s.db == nil {
		return errStoreClosed
	}
	batchSize := s.sweepBatchSize
	if batchSize <= 0 {
		batchSize = defaultSweepBatchSize
	}

	var lastKey []byte
	for !s.isStopped() {
		var expiredKeys [][]byte
		errView := s.view(func(tx *bbolt.Tx, now time.Time) error {
			nowNano := now.UnixNano()
			b := tx.Bucket(boltKVBucket)
			if b == nil {
				return nil
			}
			c := b.Cursor()
			var k, v []byte
			if lastKey == nil {
				k, v = c.First()
			} else {
				k, v = c.Seek(lastKey)
				if k != nil && bytes.Equal(k, lastKey) {
					k, v = c.Next()
				}
			}
			for ; k != nil; k, v = c.Next() {
				_, _, expired, errDecode := decodeEnvelope(v, nowNano)
				if errDecode == nil && expired {
					keyCopy := bytes.Clone(k)
					expiredKeys = append(expiredKeys, keyCopy)
					if len(expiredKeys) >= batchSize {
						lastKey = keyCopy
						break
					}
				}
			}
			return nil
		})
		if errView != nil {
			return errView
		}
		if len(expiredKeys) == 0 {
			return nil
		}

		if s.beforeSweepDelete != nil {
			s.beforeSweepDelete(expiredKeys)
		}

		errUpdate := s.update(func(tx *bbolt.Tx, now time.Time) error {
			mutated := false
			deleteNowNano := now.UnixNano()
			b := tx.Bucket(boltKVBucket)
			if b == nil {
				if !s.batchWrites {
					return errNoMutation
				}
				return nil
			}
			for _, keyBytes := range expiredKeys {
				raw := b.Get(keyBytes)
				if raw == nil {
					continue
				}
				_, _, expired, errDecode := decodeEnvelope(raw, deleteNowNano)
				if errDecode == nil && expired {
					if errDel := b.Delete(keyBytes); errDel != nil {
						return errDel
					}
					mutated = true
				}
			}
			if !mutated && !s.batchWrites {
				return errNoMutation
			}
			return nil
		})
		if errUpdate != nil {
			return errUpdate
		}
		if len(expiredKeys) < batchSize {
			return nil
		}
	}
	return nil
}
