package logging

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

const fileBodySourceFlushThreshold = 64 << 10

// FileBodySource stores large log sections as ordered temp-file parts with
// a bounded in-memory write-back buffer and zero resident file descriptors.
type FileBodySource struct {
	mu                sync.Mutex
	cond              *sync.Cond
	baseDir           string
	prefix            string
	dir               string
	paths             []string
	appendBuf         bytes.Buffer
	appendPath        string
	appendFlushedSize int64
	diskFlushCount    int64
	activeOps         int
	cleaned           bool
	flushWriteFn      func(*os.File, []byte) (int, error)
	flushTruncateFn   func(string, int64) error
}

// NewFileBodySourceInDir creates a temp-backed source under baseDir.
// Temp directory creation is deferred until the first disk flush or explicit part creation.
func NewFileBodySourceInDir(baseDir string, prefix string) (*FileBodySource, error) {
	prefix = sanitizeTempPrefix(prefix)
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("base directory is required")
	}
	source := &FileBodySource{
		baseDir: baseDir,
		prefix:  prefix,
	}
	source.cond = sync.NewCond(&source.mu)
	return source, nil
}

func sanitizeTempPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "log"
	}
	var builder strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r == '-' || r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := strings.Trim(builder.String(), "-_")
	if out == "" {
		return "log"
	}
	return out
}

func (s *FileBodySource) ensureDirLocked() error {
	if s.dir != "" {
		return os.MkdirAll(s.dir, 0755)
	}
	if s.baseDir == "" {
		return fmt.Errorf("base directory is required")
	}
	if errMkdir := os.MkdirAll(s.baseDir, 0755); errMkdir != nil {
		return errMkdir
	}
	prefix := s.prefix
	if prefix == "" {
		prefix = "log"
	}
	dir, errCreate := os.MkdirTemp(s.baseDir, "request-log-parts-"+prefix+"-*")
	if errCreate != nil {
		return errCreate
	}
	s.dir = dir
	return nil
}

func (s *FileBodySource) writeFlushFile(file *os.File, payload []byte) (int, error) {
	if s.flushWriteFn != nil {
		return s.flushWriteFn(file, payload)
	}
	return file.Write(payload)
}

func (s *FileBodySource) truncateFlushFile(path string, size int64) error {
	if s.flushTruncateFn != nil {
		return s.flushTruncateFn(path, size)
	}
	return os.Truncate(path, size)
}

func (s *FileBodySource) flushAppendBufLocked(prevLen int) error {
	if s.appendBuf.Len() == 0 {
		return nil
	}
	if errDir := s.ensureDirLocked(); errDir != nil {
		s.rollbackAppendBufLocked(prevLen, 0)
		return errDir
	}

	var (
		file       *os.File
		errOpen    error
		created    bool
		targetPath string
	)
	if s.appendPath == "" {
		file, errOpen = os.CreateTemp(s.dir, "part-*.tmp")
		if errOpen == nil {
			created = true
			targetPath = file.Name()
		}
	} else {
		targetPath = s.appendPath
		file, errOpen = os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	if errOpen != nil {
		s.rollbackAppendBufLocked(prevLen, 0)
		return errOpen
	}

	var origSize int64
	if !created {
		if info, errStat := file.Stat(); errStat == nil {
			origSize = info.Size()
		} else {
			origSize = s.appendFlushedSize
		}
	}

	payload := s.appendBuf.Bytes()
	written, writeErr := s.writeFlushFile(file, payload)
	if written < 0 {
		written = 0
	}
	if writeErr == nil && written != len(payload) {
		writeErr = io.ErrShortWrite
	}

	var (
		flushedSize     int64
		hasFlushedSize  bool
		removedNewEmpty bool
		needsTruncate   bool
		truncateTarget  int64
	)
	if writeErr != nil && written > prevLen {
		truncateTarget = origSize + int64(prevLen)
		if created && truncateTarget == 0 {
			removedNewEmpty = true
		} else {
			needsTruncate = true
		}
	}
	if !removedNewEmpty && !needsTruncate && !created {
		if info, errStat := file.Stat(); errStat == nil {
			flushedSize = info.Size()
			hasFlushedSize = true
		}
	}
	if errClose := file.Close(); errClose != nil && writeErr == nil {
		writeErr = errClose
	}
	s.diskFlushCount++

	if removedNewEmpty {
		_ = os.Remove(targetPath)
	} else if needsTruncate {
		if errTrunc := s.truncateFlushFile(targetPath, truncateTarget); errTrunc == nil {
			flushedSize = truncateTarget
			hasFlushedSize = true
		} else if !created {
			if info, errStat := os.Stat(targetPath); errStat == nil {
				flushedSize = info.Size()
				hasFlushedSize = true
			}
		}
	}

	if removedNewEmpty {
		// Nothing registered; empty temp file was removed above.
	} else if created {
		if hasFlushedSize {
			s.appendPath = targetPath
			s.appendFlushedSize = flushedSize
			s.paths = append(s.paths, targetPath)
		} else if written > 0 || writeErr == nil {
			s.appendPath = targetPath
			s.appendFlushedSize = int64(written)
			s.paths = append(s.paths, targetPath)
		} else {
			_ = os.Remove(targetPath)
		}
	} else if hasFlushedSize {
		s.appendFlushedSize = flushedSize
	} else if written > 0 {
		s.appendFlushedSize += int64(written)
	}

	if writeErr != nil {
		if written > 0 {
			s.appendBuf.Next(written)
		}
		s.rollbackAppendBufLocked(prevLen, written)
		return writeErr
	}

	if s.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
		s.appendBuf = bytes.Buffer{}
	} else {
		s.appendBuf.Reset()
	}
	return nil
}

func (s *FileBodySource) rollbackAppendBufLocked(prevLen int, written int) {
	if written > prevLen {
		if s.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
			s.appendBuf = bytes.Buffer{}
		} else {
			s.appendBuf.Reset()
		}
		return
	}
	s.appendBuf.Truncate(prevLen - written)
	if s.appendBuf.Cap() > 2*fileBodySourceFlushThreshold {
		preserved := bytes.Clone(s.appendBuf.Bytes())
		s.appendBuf = bytes.Buffer{}
		if len(preserved) > 0 {
			_, _ = s.appendBuf.Write(preserved)
		}
	}
}

func (s *FileBodySource) createPartLocked(prefix string) (*os.File, error) {
	if s.cleaned {
		return nil, fmt.Errorf("file body source has been cleaned")
	}
	if errFlush := s.flushAppendBufLocked(s.appendBuf.Len()); errFlush != nil {
		return nil, errFlush
	}
	s.appendPath = ""
	s.appendFlushedSize = 0
	prefix = sanitizeTempPrefix(prefix)
	if errDir := s.ensureDirLocked(); errDir != nil {
		return nil, errDir
	}
	file, errCreate := os.CreateTemp(s.dir, prefix+"-*.tmp")
	if errCreate != nil {
		return nil, errCreate
	}
	s.paths = append(s.paths, file.Name())
	return file, nil
}

func (s *FileBodySource) finishActiveOp() {
	s.mu.Lock()
	s.activeOps--
	if s.activeOps == 0 && s.cond != nil {
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

// CreatePart creates one ordered detail log part.
func (s *FileBodySource) CreatePart(prefix string) (*os.File, error) {
	if s == nil {
		return nil, fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.createPartLocked(prefix)
}

// AppendPart appends one complete ordered part to the source.
func (s *FileBodySource) AppendPart(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	file, errCreate := s.createPartLocked("part")
	if errCreate != nil {
		s.mu.Unlock()
		return errCreate
	}
	s.activeOps++
	s.mu.Unlock()

	defer s.finishActiveOp()

	writeErr := writeLogPart(file, data, false)
	if errClose := file.Close(); errClose != nil {
		if writeErr == nil {
			writeErr = errClose
		}
	}
	return writeErr
}

// AppendBytes appends raw bytes to the buffered stream, flushing to disk once
// the buffer reaches fileBodySourceFlushThreshold.
func (s *FileBodySource) AppendBytes(data []byte) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	prevLen := s.appendBuf.Len()
	_, _ = s.appendBuf.Write(data)
	if s.appendBuf.Len() >= fileBodySourceFlushThreshold {
		return s.flushAppendBufLocked(prevLen)
	}
	return nil
}

// AppendEntry appends one trimmed logical entry to the buffered stream using
// the same newline framing as AppendPart followed by WriteTo.
func (s *FileBodySource) AppendEntry(data []byte) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	prevLen := s.appendBuf.Len()
	if prevLen > 0 || s.appendPath != "" {
		_ = s.appendBuf.WriteByte('\n')
	}
	_, _ = s.appendBuf.Write(data)
	if data[len(data)-1] != '\n' {
		_ = s.appendBuf.WriteByte('\n')
	}
	if s.appendBuf.Len() >= fileBodySourceFlushThreshold {
		return s.flushAppendBufLocked(prevLen)
	}
	return nil
}

// HasPayload reports whether any detail parts or buffered bytes were recorded.
func (s *FileBodySource) HasPayload() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.cleaned && (len(s.paths) > 0 || s.appendBuf.Len() > 0)
}

// Paths returns a copy of the ordered flushed part paths.
func (s *FileBodySource) Paths() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.paths))
	copy(out, s.paths)
	return out
}

// WriteTo merges all ordered parts and any buffered tail into w.
func (s *FileBodySource) WriteTo(w io.Writer) (int64, error) {
	if s == nil || w == nil {
		return 0, nil
	}
	s.mu.Lock()
	if s.cleaned {
		s.mu.Unlock()
		return 0, nil
	}
	paths := make([]string, len(s.paths))
	copy(paths, s.paths)
	pending := bytes.Clone(s.appendBuf.Bytes())
	tailExtendsLast := s.appendPath != "" && len(s.paths) > 0 && s.paths[len(s.paths)-1] == s.appendPath
	lastAppendSize := s.appendFlushedSize
	s.activeOps++
	s.mu.Unlock()

	defer s.finishActiveOp()

	var totalWritten int64
	wrote := false
	lastPartWritten := false
	for idx, path := range paths {
		file, errOpen := os.Open(path)
		if errOpen != nil {
			if os.IsNotExist(errOpen) {
				continue
			}
			return totalWritten, errOpen
		}
		if wrote {
			n, errWrite := io.WriteString(w, "\n")
			totalWritten += int64(n)
			if errWrite != nil {
				if errClose := file.Close(); errClose != nil {
					log.WithError(errClose).Warn("failed to close log part file")
				}
				return totalWritten, errWrite
			}
		}
		var reader io.Reader = file
		if tailExtendsLast && idx == len(paths)-1 {
			reader = io.LimitReader(file, lastAppendSize)
		}
		n, errCopy := io.Copy(w, reader)
		totalWritten += n
		if errClose := file.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close log part file")
			if errCopy == nil {
				errCopy = errClose
			}
		}
		if errCopy != nil {
			return totalWritten, errCopy
		}
		wrote = true
		if idx == len(paths)-1 {
			lastPartWritten = true
		}
	}
	if len(pending) > 0 {
		if wrote && !(tailExtendsLast && lastPartWritten) {
			n, errWrite := io.WriteString(w, "\n")
			totalWritten += int64(n)
			if errWrite != nil {
				return totalWritten, errWrite
			}
		}
		n, errWrite := w.Write(pending)
		totalWritten += int64(n)
		if errWrite != nil {
			return totalWritten, errWrite
		}
	}
	return totalWritten, nil
}

// Bytes merges all ordered parts into memory.
func (s *FileBodySource) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	if _, errWrite := s.WriteTo(&buf); errWrite != nil {
		return nil, errWrite
	}
	return buf.Bytes(), nil
}

// Cleanup removes all temp detail parts and their directory after waiting
// for any in-flight internal file operations to close their handles.
func (s *FileBodySource) Cleanup() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.cleaned {
		s.mu.Unlock()
		return nil
	}
	s.cleaned = true
	s.appendBuf = bytes.Buffer{}
	s.appendPath = ""
	s.appendFlushedSize = 0
	paths := s.paths
	dir := s.dir
	s.paths = nil
	s.dir = ""
	if s.activeOps > 0 {
		if s.cond == nil {
			s.cond = sync.NewCond(&s.mu)
		}
		for s.activeOps > 0 {
			s.cond.Wait()
		}
	}
	s.mu.Unlock()

	var firstErr error
	for _, path := range paths {
		if errRemove := os.Remove(path); errRemove != nil && !os.IsNotExist(errRemove) && firstErr == nil {
			firstErr = errRemove
		}
	}
	if dir != "" {
		if errRemove := os.RemoveAll(dir); errRemove != nil && firstErr == nil {
			firstErr = errRemove
		}
	}
	return firstErr
}

func cleanupFileBodySources(sources ...*FileBodySource) {
	for _, source := range sources {
		if source == nil {
			continue
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up log part files")
		}
	}
}
