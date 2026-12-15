package codexvideo

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

const (
	// DefaultMaxFileBytes bounds a single uploaded video.
	DefaultMaxFileBytes int64 = 32 << 20
	// DefaultMaxTotalBytes bounds stored plus in-flight upload memory.
	DefaultMaxTotalBytes int64 = 128 << 20
	// DefaultMaxFiles bounds the number of stored files.
	DefaultMaxFiles = 1024
	// DefaultMaxOwnerBytes bounds one caller's stored plus in-flight bytes so
	// a single caller cannot exhaust the shared budget.
	DefaultMaxOwnerBytes int64 = 64 << 20
	// DefaultMaxOwnerFiles bounds one caller's stored plus in-flight uploads.
	DefaultMaxOwnerFiles = 64
	// DefaultTTL is how long an uploaded video stays readable.
	DefaultTTL = 15 * time.Minute

	filePurpose        = "user_data"
	fileIDPrefix       = "file-"
	fileIDRandomBytes  = 16
	multipartOverhead  = 1 << 20
	maxPurposeBytes    = 64
	maxFilenameBytes   = 255
	defaultFilename    = "video.mp4"
	sweepTimerSlack    = time.Second
	maxMultipartFields = 8
)

var errTooLarge = errors.New("file too large")

// Store keeps short-lived uploaded MP4 videos in memory only. Bytes never touch
// disk, are addressed by an opaque random ID, and are visible only to the
// caller identity that uploaded them. Global and per-caller limits both count
// in-flight reservations as well as stored files.
type Store struct {
	mu            sync.Mutex
	files         map[string]*storedFile
	owners        map[[sha256.Size]byte]*ownerUsage
	used          int64 // stored bytes plus in-flight reservations
	pending       int   // in-flight upload reservations
	maxFile       int64
	maxTotal      int64
	maxFiles      int
	maxOwnerBytes int64
	maxOwnerFiles int
	ttl           time.Duration
	now           func() time.Time
	timer         *time.Timer
}

// ownerUsage counts one caller's stored files plus in-flight reservations.
type ownerUsage struct {
	bytes int64
	files int
}

type storedFile struct {
	owner    [sha256.Size]byte
	data     []byte
	size     int64 // accounted bytes (buffer capacity)
	filename string
	created  time.Time
	expires  time.Time
}

// NewStore returns a Store with the default limits.
func NewStore() *Store {
	return newStore(DefaultMaxFileBytes, DefaultMaxTotalBytes, DefaultMaxFiles, DefaultTTL)
}

func newStore(maxFile, maxTotal int64, maxFiles int, ttl time.Duration) *Store {
	return &Store{
		files:         make(map[string]*storedFile),
		owners:        make(map[[sha256.Size]byte]*ownerUsage),
		maxFile:       maxFile,
		maxTotal:      maxTotal,
		maxFiles:      maxFiles,
		maxOwnerBytes: DefaultMaxOwnerBytes,
		maxOwnerFiles: DefaultMaxOwnerFiles,
		ttl:           ttl,
		now:           time.Now,
	}
}

// callerOwner derives a stable owner hash from the authenticated identity.
// It fails closed when either part of the identity is missing.
func callerOwner(c *gin.Context) ([sha256.Size]byte, bool) {
	var owner [sha256.Size]byte
	if c == nil {
		return owner, false
	}
	key := c.GetString("userApiKey")
	provider := c.GetString("accessProvider")
	if key == "" || provider == "" {
		return owner, false
	}
	h := sha256.New()
	var n [8]byte
	for _, part := range []string{"codexvideo-owner-v1", provider, key} {
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(part))
	}
	copy(owner[:], h.Sum(nil))
	return owner, true
}

// Upload handles POST /v1/files (multipart: file + purpose=user_data).
func (s *Store) Upload(c *gin.Context) {
	owner, ok := callerOwner(c)
	if !ok {
		rejectUnread(c)
		writeError(c, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "", "Authenticated caller identity is required")
		return
	}
	mediaType, params, errMedia := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if errMedia != nil || mediaType != "multipart/form-data" || params["boundary"] == "" || c.Request.Body == nil {
		rejectUnread(c)
		writeError(c, http.StatusBadRequest, "invalid_request_error", "invalid_multipart", "", "Request must be multipart/form-data with file and purpose fields")
		return
	}
	reserved := s.maxFile
	if cl := c.Request.ContentLength; cl > 0 && cl < reserved {
		reserved = cl
	}
	switch s.reserve(owner, reserved) {
	case reserveOK:
	case reserveOwnerLimit:
		rejectUnread(c)
		writeError(c, http.StatusTooManyRequests, "rate_limit_error", "video_storage_quota_exceeded", "", "Too much temporary video storage in use by this caller; delete files or retry later")
		return
	default:
		rejectUnread(c)
		writeError(c, http.StatusServiceUnavailable, "server_error", "video_storage_full", "", "Temporary video storage is full; retry later")
		return
	}
	committed := false
	defer func() {
		if !committed {
			s.release(owner, reserved)
		}
	}()

	body := http.MaxBytesReader(c.Writer, c.Request.Body, s.maxFile+multipartOverhead)
	mr := multipart.NewReader(body, params["boundary"])
	data, filename, purpose, status, message := readUpload(mr, reserved, s.maxFile)
	if status != 0 {
		// The body may be only partially read; never reuse the connection.
		c.Header("Connection", "close")
		code := "invalid_multipart"
		errType := "invalid_request_error"
		if status == http.StatusRequestEntityTooLarge {
			code = "file_too_large"
		}
		writeError(c, status, errType, code, "", message)
		return
	}
	if purpose != filePurpose {
		writeError(c, http.StatusBadRequest, "invalid_request_error", "invalid_purpose", "purpose", "purpose must be user_data")
		return
	}
	if len(data) == 0 {
		writeError(c, http.StatusBadRequest, "invalid_request_error", "missing_file", "file", "file is required")
		return
	}
	if errMP4 := validateMP4(data); errMP4 != nil {
		writeError(c, http.StatusBadRequest, "invalid_request_error", "invalid_file_format", "file", "file must be an MP4 video: "+errMP4.Error())
		return
	}
	// Trim the read buffer to its exact size when the transient copy fits the
	// budget; otherwise keep it and account its full capacity.
	if cap(data) > len(data) && s.reserveExtra(owner, int64(len(data))) {
		exact := make([]byte, len(data))
		copy(exact, data)
		data = exact
		s.releaseExtra(owner, int64(len(data)))
	}

	id, entry, ok := s.commit(owner, data, sanitizeFilename(filename), reserved)
	if !ok {
		writeError(c, http.StatusServiceUnavailable, "server_error", "video_storage_full", "", "Temporary video storage is full; retry later")
		return
	}
	committed = true

	doc := ojson.NewDocString(`{}`)
	for _, kv := range []struct {
		k string
		v any
	}{
		{"id", id},
		{"object", "file"},
		{"bytes", int64(len(entry.data))},
		{"created_at", entry.created.Unix()},
		{"expires_at", entry.expires.Unix()},
		{"filename", entry.filename},
		{"purpose", filePurpose},
		{"status", "processed"},
	} {
		if errSet := doc.Set(kv.k, kv.v); errSet != nil {
			log.Errorf("codexvideo: build upload response: %v", errSet)
			writeError(c, http.StatusInternalServerError, "server_error", "", "", "Failed to build response")
			return
		}
	}
	if errSet := doc.SetRaw("status_details", "null"); errSet != nil {
		log.Errorf("codexvideo: build upload response: %v", errSet)
	}
	c.Data(http.StatusOK, "application/json", doc.Bytes())
}

// readUpload streams multipart parts into memory without ever spooling to
// disk. A non-zero status reports a request failure.
func readUpload(mr *multipart.Reader, reserved, maxFile int64) (data []byte, filename, purpose string, status int, message string) {
	var sawFile, sawPurpose bool
	for fields := 0; ; fields++ {
		part, errPart := mr.NextPart()
		if errors.Is(errPart, io.EOF) {
			break
		}
		if errPart != nil {
			return nil, "", "", bodyErrorStatus(errPart), bodyErrorMessage(errPart, maxFile)
		}
		if fields >= maxMultipartFields {
			return nil, "", "", http.StatusBadRequest, "too many multipart fields"
		}
		switch part.FormName() {
		case "file":
			if sawFile {
				return nil, "", "", http.StatusBadRequest, "exactly one file is required"
			}
			sawFile = true
			filename = part.FileName()
			buf, errRead := readPartLimited(part, reserved)
			if errRead != nil {
				return nil, "", "", bodyErrorStatus(errRead), bodyErrorMessage(errRead, maxFile)
			}
			data = buf
		case "purpose":
			if sawPurpose {
				return nil, "", "", http.StatusBadRequest, "purpose must be provided once"
			}
			sawPurpose = true
			raw, errRead := readPartLimited(part, maxPurposeBytes)
			if errors.Is(errRead, errTooLarge) {
				return nil, "", "", http.StatusBadRequest, "purpose must be user_data"
			}
			if errRead != nil {
				return nil, "", "", bodyErrorStatus(errRead), bodyErrorMessage(errRead, maxFile)
			}
			purpose = string(raw)
		default:
			return nil, "", "", http.StatusBadRequest, "unsupported multipart field"
		}
		if errClose := part.Close(); errClose != nil {
			return nil, "", "", bodyErrorStatus(errClose), bodyErrorMessage(errClose, maxFile)
		}
	}
	if !sawFile {
		return nil, "", "", http.StatusBadRequest, "file is required"
	}
	if !sawPurpose {
		return nil, "", "", http.StatusBadRequest, "purpose must be user_data"
	}
	return data, filename, purpose, 0, ""
}

// readPartLimited reads at most limit bytes into a single pre-sized buffer, so
// memory never exceeds the reservation made for it.
func readPartLimited(r io.Reader, limit int64) ([]byte, error) {
	buf := make([]byte, 0, limit)
	for {
		if int64(len(buf)) == limit {
			// Probe for one more byte without growing the buffer.
			var probe [1]byte
			n, err := io.ReadFull(r, probe[:])
			if n > 0 {
				return nil, errTooLarge
			}
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if errors.Is(err, io.EOF) {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func bodyErrorStatus(err error) int {
	var maxErr *http.MaxBytesError
	if errors.Is(err, errTooLarge) || errors.As(err, &maxErr) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func bodyErrorMessage(err error, maxFile int64) string {
	if bodyErrorStatus(err) == http.StatusRequestEntityTooLarge {
		return "file exceeds the maximum size of " + formatMiB(maxFile)
	}
	return "malformed multipart request"
}

func formatMiB(n int64) string {
	if n%(1<<20) == 0 {
		return itoa(n>>20) + " MiB"
	}
	return itoa(n) + " bytes"
}

func itoa(n int64) string {
	var b [20]byte
	i := len(b)
	if n == 0 {
		return "0"
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// rejectUnread asks the server to close a connection whose body was not read.
func rejectUnread(c *gin.Context) {
	if c.Request != nil && (c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) > 0) {
		c.Header("Connection", "close")
	}
}

type reserveResult int

const (
	reserveOK reserveResult = iota
	reserveOwnerLimit
	reserveStoreFull
)

// reserve admits one in-flight upload of n bytes against both the caller's
// quota and the shared budget.
func (s *Store) reserve(owner [sha256.Size]byte, n int64) reserveResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	if n <= 0 {
		return reserveStoreFull
	}
	var mine ownerUsage
	if u := s.owners[owner]; u != nil {
		mine = *u
	}
	if mine.files >= s.maxOwnerFiles || n > s.maxOwnerBytes-mine.bytes {
		return reserveOwnerLimit
	}
	if n > s.maxTotal-s.used || len(s.files)+s.pending >= s.maxFiles {
		return reserveStoreFull
	}
	s.pending++
	s.chargeLocked(owner, n, 1)
	return reserveOK
}

// release returns an in-flight reservation that was not committed.
func (s *Store) release(owner [sha256.Size]byte, n int64) {
	s.mu.Lock()
	s.pending--
	s.chargeLocked(owner, -n, -1)
	s.mu.Unlock()
}

// reserveExtra reserves transient memory without the file-count checks.
func (s *Store) reserveExtra(owner [sha256.Size]byte, n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.owners[owner]
	if n <= 0 || n > s.maxTotal-s.used || u == nil || n > s.maxOwnerBytes-u.bytes {
		return false
	}
	s.chargeLocked(owner, n, 0)
	return true
}

func (s *Store) releaseExtra(owner [sha256.Size]byte, n int64) {
	s.mu.Lock()
	s.chargeLocked(owner, -n, 0)
	s.mu.Unlock()
}

// chargeLocked adjusts global and per-owner usage together so they never
// diverge; idle owners are dropped to keep the map bounded by live callers.
func (s *Store) chargeLocked(owner [sha256.Size]byte, bytes int64, files int) {
	s.used += bytes
	u := s.owners[owner]
	if u == nil {
		u = &ownerUsage{}
		s.owners[owner] = u
	}
	u.bytes += bytes
	u.files += files
	if u.bytes == 0 && u.files == 0 {
		delete(s.owners, owner)
	}
}

// commit converts a reservation into a stored file of the exact size.
func (s *Store) commit(owner [sha256.Size]byte, data []byte, filename string, reserved int64) (string, *storedFile, bool) {
	id, errID := newFileID()
	if errID != nil {
		log.Errorf("codexvideo: generate file id: %v", errID)
		return "", nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepLocked(now)
	if len(s.files) >= s.maxFiles {
		return "", nil, false
	}
	if _, exists := s.files[id]; exists {
		return "", nil, false
	}
	entry := &storedFile{owner: owner, data: data, size: int64(cap(data)), filename: filename, created: now, expires: now.Add(s.ttl)}
	s.files[id] = entry
	// The reservation's file slot becomes the stored file's slot.
	s.pending--
	s.chargeLocked(owner, entry.size-reserved, 0)
	s.scheduleLocked()
	return id, entry, true
}

// Lookup returns the bytes of a live file owned by the caller. The returned
// slice is shared and must be treated as read-only.
func (s *Store) Lookup(c *gin.Context, id string) ([]byte, bool) {
	owner, ok := callerOwner(c)
	if !ok || !validStoreFileID(id) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.files[id]
	if entry == nil || subtle.ConstantTimeCompare(entry.owner[:], owner[:]) != 1 {
		return nil, false
	}
	if !s.now().Before(entry.expires) {
		s.removeLocked(id)
		return nil, false
	}
	return entry.data, true
}

// Delete handles DELETE /v1/files/:file_id. Files owned by another caller are
// reported as not found.
func (s *Store) Delete(c *gin.Context) {
	owner, ok := callerOwner(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "", "Authenticated caller identity is required")
		return
	}
	id := c.Param("file_id")
	deleted := false
	if validStoreFileID(id) {
		s.mu.Lock()
		s.sweepLocked(s.now())
		if entry := s.files[id]; entry != nil && subtle.ConstantTimeCompare(entry.owner[:], owner[:]) == 1 {
			s.removeLocked(id)
			deleted = true
		}
		s.mu.Unlock()
	}
	if !deleted {
		writeError(c, http.StatusNotFound, "invalid_request_error", "file_not_found", "file_id", "No such File object")
		return
	}
	doc := ojson.NewDocString(`{"id":"","object":"file","deleted":true}`)
	if errSet := doc.Set("id", id); errSet != nil {
		log.Errorf("codexvideo: build delete response: %v", errSet)
		writeError(c, http.StatusInternalServerError, "server_error", "", "", "Failed to build response")
		return
	}
	c.Data(http.StatusOK, "application/json", doc.Bytes())
}

func (s *Store) removeLocked(id string) {
	if entry := s.files[id]; entry != nil {
		delete(s.files, id)
		s.chargeLocked(entry.owner, -entry.size, -1)
	}
}

func (s *Store) sweepLocked(now time.Time) {
	for id, entry := range s.files {
		if !now.Before(entry.expires) {
			s.removeLocked(id)
		}
	}
}

// scheduleLocked arms a single wall-clock timer so expired bytes are freed
// even without further traffic. No timer runs while the store is empty.
func (s *Store) scheduleLocked() {
	if s.timer != nil || len(s.files) == 0 {
		return
	}
	var next time.Time
	for _, entry := range s.files {
		if next.IsZero() || entry.expires.Before(next) {
			next = entry.expires
		}
	}
	s.timer = time.AfterFunc(next.Sub(s.now())+sweepTimerSlack, s.onTimer)
}

func (s *Store) onTimer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timer = nil
	s.sweepLocked(s.now())
	s.scheduleLocked()
}

func newFileID() (string, error) {
	var b [fileIDRandomBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fileIDPrefix + hex.EncodeToString(b[:]), nil
}

func validStoreFileID(id string) bool {
	if len(id) != len(fileIDPrefix)+2*fileIDRandomBytes || !strings.HasPrefix(id, fileIDPrefix) {
		return false
	}
	for _, ch := range id[len(fileIDPrefix):] {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// sanitizeFilename keeps a display-only base name; it is never used as a path.
func sanitizeFilename(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	for len(name) > maxFilenameBytes {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return defaultFilename
	}
	return name
}

func writeError(c *gin.Context, status int, errType, code, param, message string) {
	doc := ojson.NewDocString(`{"error":{"message":"","type":"","param":null,"code":null}}`)
	errs := []error{doc.Set("error.message", message), doc.Set("error.type", errType)}
	if param != "" {
		errs = append(errs, doc.Set("error.param", param))
	}
	if code != "" {
		errs = append(errs, doc.Set("error.code", code))
	}
	if errJoined := errors.Join(errs...); errJoined != nil {
		log.Errorf("codexvideo: build error response: %v", errJoined)
	}
	c.Data(status, "application/json", doc.Bytes())
	c.Abort()
}

// MP4 validation walks ISO BMFF boxes. It accepts both faststart (moov before
// mdat) and non-faststart layouts and requires a video track.

var mp4Brands = map[string]bool{
	"isom": true, "iso2": true, "iso3": true, "iso4": true, "iso5": true, "iso6": true,
	"iso7": true, "iso8": true, "iso9": true, "mp41": true, "mp42": true, "avc1": true,
	"M4V ": true, "dash": true,
}

type mp4Box struct {
	typ  string
	body []byte
}

// nextBox parses one box at the start of b.
func nextBox(b []byte) (mp4Box, int, error) {
	if len(b) < 8 {
		return mp4Box{}, 0, errors.New("truncated box header")
	}
	size := uint64(binary.BigEndian.Uint32(b[0:4]))
	typ := string(b[4:8])
	for i := 0; i < 4; i++ {
		if typ[i] < 0x20 || typ[i] > 0x7e {
			return mp4Box{}, 0, errors.New("invalid box type")
		}
	}
	header := uint64(8)
	switch size {
	case 0:
		size = uint64(len(b))
	case 1:
		if len(b) < 16 {
			return mp4Box{}, 0, errors.New("truncated box header")
		}
		size = binary.BigEndian.Uint64(b[8:16])
		header = 16
	}
	if size < header || size > uint64(len(b)) {
		return mp4Box{}, 0, errors.New("invalid or truncated box size")
	}
	return mp4Box{typ: typ, body: b[header:size]}, int(size), nil
}

func childBoxes(b []byte, visit func(mp4Box) error) error {
	for len(b) > 0 {
		box, n, err := nextBox(b)
		if err != nil {
			return err
		}
		if errVisit := visit(box); errVisit != nil {
			return errVisit
		}
		b = b[n:]
	}
	return nil
}

func validateMP4(data []byte) error {
	var boxes []mp4Box
	if err := childBoxes(data, func(box mp4Box) error {
		// Bound metadata allocations even for a file made of tiny empty boxes.
		if len(boxes) >= 4096 {
			return errors.New("too many top-level MP4 boxes")
		}
		boxes = append(boxes, box)
		return nil
	}); err != nil {
		return err
	}
	if len(boxes) == 0 || boxes[0].typ != "ftyp" {
		return errors.New("missing ftyp box")
	}
	ftyp := boxes[0].body
	if len(ftyp) < 8 || (len(ftyp)-8)%4 != 0 {
		return errors.New("invalid ftyp box")
	}
	branded := mp4Brands[string(ftyp[0:4])]
	for i := 8; i+4 <= len(ftyp) && !branded; i += 4 {
		branded = mp4Brands[string(ftyp[i:i+4])]
	}
	if !branded {
		return errors.New("unsupported brand")
	}
	var moov []byte
	moovCount, mdatCount := 0, 0
	for _, box := range boxes[1:] {
		switch box.typ {
		case "ftyp":
			return errors.New("duplicate ftyp box")
		case "moov":
			moovCount++
			moov = box.body
		case "mdat":
			mdatCount++
		}
	}
	if moovCount != 1 {
		return errors.New("expected exactly one moov box")
	}
	if mdatCount == 0 {
		return errors.New("missing mdat box")
	}
	hasVideo := false
	errVideo := childBoxes(moov, func(trak mp4Box) error {
		if trak.typ != "trak" {
			return nil
		}
		return childBoxes(trak.body, func(mdia mp4Box) error {
			if mdia.typ != "mdia" {
				return nil
			}
			return childBoxes(mdia.body, func(hdlr mp4Box) error {
				// FullBox header (4) + pre_defined (4) + handler_type (4).
				if hdlr.typ == "hdlr" && len(hdlr.body) >= 12 && string(hdlr.body[8:12]) == "vide" {
					hasVideo = true
				}
				return nil
			})
		})
	})
	if errVideo != nil {
		return errVideo
	}
	if !hasVideo {
		return errors.New("missing video track")
	}
	return nil
}
