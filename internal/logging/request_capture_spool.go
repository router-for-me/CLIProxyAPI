package logging

import (
	"context"
	"crypto/cipher"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"

	bolt "go.etcd.io/bbolt"
)

// CaptureRecord describes the downstream exchange; legacy text fields remain readable in old archives.
type CaptureRecord struct {
	ID               string           `json:"id"`
	TraceID          string           `json:"traceId"`
	Epoch            string           `json:"epoch"`
	Sequence         uint64           `json:"sequence"`
	StartedAt        string           `json:"startedAt"`
	Method           string           `json:"method"`
	Path             string           `json:"path"`
	Status           int              `json:"status"`
	State            string           `json:"state"`
	Reason           string           `json:"reason"`
	Request          string           `json:"request"`
	Response         string           `json:"response"`
	RequestType      string           `json:"requestType"`
	ResponseType     string           `json:"responseType"`
	RequestEncoding  string           `json:"requestEncoding"`
	ResponseEncoding string           `json:"responseEncoding"`
	Format           string           `json:"format"`
	RequestDecoded   bool             `json:"requestDecoded"`
	ResponseDecoded  bool             `json:"responseDecoded"`
	Frames           []CaptureFrame   `json:"frames,omitempty"`
	RequestCut       *CaptureCut      `json:"requestCut"`
	ResponseCut      *CaptureCut      `json:"responseCut"`
	RawRequest       []byte           `json:"-"`
	RawResponse      []byte           `json:"-"`
	Messages         *CaptureMessages `json:"-"`
}

// This bound applies only to legacy text previews, never journal storage.
const CaptureBodyLimit = 8 << 20

// Chunks bound journal, management-page and archive-worker memory independently of body size.
const CaptureChunkBytes = 64 << 10
const CapturePageRecords = 4

type CaptureChunk struct {
	Direction string `json:"direction"`
	Offset    uint64 `json:"offset"`
	Data      []byte `json:"data"`
	Frame     uint64 `json:"frame"`
	Type      string `json:"type"`
	At        string `json:"at"`
	End       bool   `json:"end"`
}
type CaptureEvent struct {
	CaptureRecord
	Event          string        `json:"event"`
	Chunk          *CaptureChunk `json:"chunk,omitempty"`
	RequestBytes   uint64        `json:"requestBytes"`
	ResponseBytes  uint64        `json:"responseBytes"`
	FrameCount     uint64        `json:"frameCount"`
	RequestSHA256  string        `json:"requestSha256"`
	ResponseSHA256 string        `json:"responseSha256"`
}
type CapturePage struct {
	Version int            `json:"version"`
	Epoch   string         `json:"epoch"`
	Dropped uint64         `json:"dropped"`
	Error   string         `json:"error,omitempty"`
	Records []CaptureEvent `json:"records"`
}

// CaptureSpool synchronously commits encrypted chunks. It never evicts unacknowledged events.
type captureJournal interface {
	Update(func(*bolt.Tx) error) error
	View(func(*bolt.Tx) error) error
	Close() error
}
type captureWriteReq struct {
	events     []CaptureEvent
	generation uint64
	claimed    bool
	done       chan error
}

type CaptureSpool struct {
	policyOnce sync.Once
	policySem  chan struct{}
	dbMu       sync.RWMutex
	writeMu    sync.Mutex
	writeCond  *sync.Cond
	writing    bool
	writeQueue []*captureWriteReq
	mu         sync.Mutex
	streams    map[string]*CaptureStream
	retries    map[string]*CaptureStream
	dir        string
	key        []byte
	db         captureJournal
	aead       cipher.AEAD
	epoch      string
	enabled    bool
	generation uint64
	error      string
	compactMin int64
}

func NewCaptureSpool() *CaptureSpool {
	key, _ := hex.DecodeString(os.Getenv("SPILLWAY_CAPTURE_KEY"))
	_ = os.Unsetenv("SPILLWAY_CAPTURE_KEY")
	return NewDurableCaptureSpool(os.Getenv("SPILLWAY_CAPTURE_DIR"), key)
}
func NewDurableCaptureSpool(dir string, key []byte) *CaptureSpool {
	s := &CaptureSpool{
		dir:     dir,
		key:     append([]byte(nil), key...),
		streams: make(map[string]*CaptureStream),
		retries: make(map[string]*CaptureStream),
	}
	s.writeCond = sync.NewCond(&s.writeMu)
	return s
}

var DesktopCaptures = NewCaptureSpool()

func (s *CaptureSpool) acquirePolicy(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.policyOnce.Do(func() { s.policySem = make(chan struct{}, 1) })
	select {
	case s.policySem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *CaptureSpool) releasePolicy() {
	<-s.policySem
}

// Recording stays enabled until explicitly disabled; consumer stalls cannot silently stop capture.
func (s *CaptureSpool) Lease(enabled bool) error {
	return s.LeaseContext(context.Background(), enabled)
}
func (s *CaptureSpool) LeaseContext(ctx context.Context, enabled bool) error {
	if err := s.acquirePolicy(ctx); err != nil {
		return err
	}
	if enabled {
		s.mu.Lock()
		if s.db != nil {
			s.enabled = true
			s.mu.Unlock()
			s.releasePolicy()
			s.retryFinalizations()
			return nil
		}
		s.mu.Unlock()

		s.dbMu.Lock()
		err := s.open()
		if err == nil {
			s.mu.Lock()
			s.enabled = true
			s.mu.Unlock()
		}
		s.dbMu.Unlock()
		s.releasePolicy()
		if err != nil {
			return err
		}
		s.retryFinalizations()
		return nil
	}

	s.mu.Lock()
	s.enabled = false
	needOpen := s.db == nil
	s.mu.Unlock()
	if needOpen {
		if _, err := os.Stat(filepath.Join(s.dir, "captures.db")); err == nil {
			s.dbMu.Lock()
			errOpen := s.open()
			s.dbMu.Unlock()
			if errOpen != nil {
				s.releasePolicy()
				return errOpen
			}
		}
	}
	s.mu.Lock()
	streams := make([]*CaptureStream, 0, len(s.streams))
	for _, stream := range s.streams {
		streams = append(streams, stream)
	}
	s.mu.Unlock()
	for _, stream := range streams {
		stream.stop("capture-disabled")
	}
	s.releasePolicy()
	return nil
}
func (s *CaptureSpool) Close() error {
	_ = s.acquirePolicy(context.Background())
	defer s.releasePolicy()
	s.mu.Lock()
	s.enabled = false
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
	defer s.dbMu.Unlock()
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.mu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}
