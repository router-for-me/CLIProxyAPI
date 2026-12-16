package codexvideo

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func init() { gin.SetMode(gin.TestMode) }

type identity struct{ key, provider string }

var alice = identity{"sk-alice", "config-inline"}
var bob = identity{"sk-bob", "config-inline"}

var (
	fixtureOnce sync.Once
	fixtures    map[string][]byte
	fixtureErr  error
)

func mp4TestBox(typ string, body ...[]byte) []byte {
	out := make([]byte, 8, 8+len(bytes.Join(body, nil)))
	out = append(out, bytes.Join(body, nil)...)
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:8], typ)
	return out
}

// mp4Fixtures returns minimal in-memory ISO BMFF files so store tests never
// depend on ffmpeg. Real encoder output is covered by
// TestFFmpegFixturesValidate when ffmpeg is installed.
func mp4Fixtures(t *testing.T) map[string][]byte {
	t.Helper()
	ftyp := mp4TestBox("ftyp", []byte("isom\x00\x00\x02\x00isommp42"))
	track := func(handler string) []byte {
		hdlr := mp4TestBox("hdlr", make([]byte, 8), []byte(handler), make([]byte, 13))
		return mp4TestBox("moov", mp4TestBox("trak", mp4TestBox("mdia", hdlr)))
	}
	mdat := mp4TestBox("mdat", bytes.Repeat([]byte{0xA5}, 4096))
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	return map[string][]byte{
		"faststart":    join(ftyp, track("vide"), mdat),
		"nonfaststart": join(ftyp, mdat, track("vide")),
		"audio":        join(ftyp, track("soun"), mdat),
	}
}

// ffmpegFixtures builds real MP4s once per test binary; callers skip without
// ffmpeg.
func ffmpegFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	fixtureOnce.Do(func() {
		dir, err := os.MkdirTemp("", "codexvideo-fixtures-")
		if err != nil {
			fixtureErr = err
			return
		}
		defer func() { _ = os.RemoveAll(dir) }()
		video := []string{"-f", "lavfi", "-i", "testsrc=size=64x48:rate=10:duration=1", "-pix_fmt", "yuv420p", "-c:v", "mpeg4"}
		runs := map[string][]string{
			"faststart":    append(append([]string{}, video...), "-movflags", "+faststart"),
			"nonfaststart": append([]string{}, video...),
			"audio":        {"-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac"},
		}
		fixtures = map[string][]byte{}
		for name, args := range runs {
			out := filepath.Join(dir, name+".mp4")
			full := append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)
			full = append(full, "-f", "mp4", out)
			if output, errRun := exec.Command("ffmpeg", full...).CombinedOutput(); errRun != nil {
				fixtureErr = fmt.Errorf("ffmpeg %s: %v: %s", name, errRun, output)
				return
			}
			data, errRead := os.ReadFile(out)
			if errRead != nil {
				fixtureErr = errRead
				return
			}
			fixtures[name] = data
		}
	})
	if fixtureErr != nil {
		t.Fatalf("build fixtures: %v", fixtureErr)
	}
	return fixtures
}

func topLevelTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	if err := childBoxes(data, func(b mp4Box) error { types = append(types, b.typ); return nil }); err != nil {
		t.Fatalf("parse boxes: %v", err)
	}
	return types
}

func indexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return -1
}

type part struct {
	field, filename string
	data            []byte
}

func multipartBody(t *testing.T, parts ...part) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		var dst io.Writer
		var err error
		if p.filename != "" {
			dst, err = w.CreateFormFile(p.field, p.filename)
		} else {
			dst, err = w.CreateFormField(p.field)
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err = dst.Write(p.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}

func ctxFor(id identity, req *http.Request) (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	if req == nil {
		req = httptest.NewRequest(http.MethodGet, "/", nil)
	}
	c.Request = req
	if id.key != "" {
		c.Set("userApiKey", id.key)
	}
	if id.provider != "" {
		c.Set("accessProvider", id.provider)
	}
	return c, rec
}

func doUpload(t *testing.T, s *Store, id identity, parts ...part) *httptest.ResponseRecorder {
	t.Helper()
	body, ctype := multipartBody(t, parts...)
	req := httptest.NewRequest(http.MethodPost, "/v1/files", body)
	req.Header.Set("Content-Type", ctype)
	c, rec := ctxFor(id, req)
	s.Upload(c)
	return rec
}

func doDelete(s *Store, id identity, fileID string) *httptest.ResponseRecorder {
	c, rec := ctxFor(id, httptest.NewRequest(http.MethodDelete, "/v1/files/"+fileID, nil))
	c.Params = gin.Params{{Key: "file_id", Value: fileID}}
	s.Delete(c)
	return rec
}

func lookup(s *Store, id identity, fileID string) ([]byte, bool) {
	c, _ := ctxFor(id, nil)
	return s.Lookup(c, fileID)
}

func videoParts(data []byte) []part {
	return []part{{field: "purpose", data: []byte("user_data")}, {field: "file", filename: "clip.mp4", data: data}}
}

func uploadOK(t *testing.T, s *Store, id identity, data []byte) string {
	t.Helper()
	rec := doUpload(t, s, id, videoParts(data)...)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status %d: %s", rec.Code, rec.Body.String())
	}
	fileID := ojson.GetBytes(rec.Body.Bytes(), "id").String()
	if !validStoreFileID(fileID) {
		t.Fatalf("invalid id %q", fileID)
	}
	return fileID
}

func expectError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
	body := rec.Body.Bytes()
	if !ojson.ValidBytes(body) {
		t.Fatalf("invalid JSON error body: %s", body)
	}
	if got := ojson.GetBytes(body, "error.code").String(); got != code {
		t.Fatalf("error.code = %q, want %q: %s", got, code, body)
	}
	if ojson.GetBytes(body, "error.message").String() == "" || ojson.GetBytes(body, "error.type").String() == "" {
		t.Fatalf("error body missing message/type: %s", body)
	}
}

func usedBytes(s *Store) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) add(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func withClock(s *Store) *fakeClock {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s.now = clk.now
	return clk
}

func stopTimer(s *Store) {
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
}

func TestFixturesHaveExpectedLayouts(t *testing.T) {
	fx := mp4Fixtures(t)
	fast, slow := topLevelTypes(t, fx["faststart"]), topLevelTypes(t, fx["nonfaststart"])
	if indexOf(fast, "moov") > indexOf(fast, "mdat") {
		t.Fatalf("faststart fixture has moov after mdat: %v", fast)
	}
	if indexOf(slow, "moov") < indexOf(slow, "mdat") {
		t.Fatalf("non-faststart fixture has moov before mdat: %v", slow)
	}
}

// Real encoder output in both layouts must pass validation; audio-only must not.
func TestFFmpegFixturesValidate(t *testing.T) {
	fx := ffmpegFixtures(t)
	fast, slow := topLevelTypes(t, fx["faststart"]), topLevelTypes(t, fx["nonfaststart"])
	if indexOf(fast, "moov") > indexOf(fast, "mdat") || indexOf(slow, "moov") < indexOf(slow, "mdat") {
		t.Fatalf("unexpected ffmpeg layouts: faststart=%v nonfaststart=%v", fast, slow)
	}
	for _, layout := range []string{"faststart", "nonfaststart"} {
		if err := validateMP4(fx[layout]); err != nil {
			t.Fatalf("%s: %v", layout, err)
		}
	}
	if err := validateMP4(fx["audio"]); err == nil {
		t.Fatal("audio-only ffmpeg output accepted")
	}
	s := NewStore()
	defer stopTimer(s)
	if got, ok := lookup(s, alice, uploadOK(t, s, alice, fx["nonfaststart"])); !ok || !bytes.Equal(got, fx["nonfaststart"]) {
		t.Fatal("ffmpeg upload round trip failed")
	}
}

func TestUploadLookupDeleteRoundTrip(t *testing.T) {
	fx := mp4Fixtures(t)
	for _, layout := range []string{"faststart", "nonfaststart"} {
		t.Run(layout, func(t *testing.T) {
			s := NewStore()
			clk := withClock(s)
			defer stopTimer(s)
			data := fx[layout]
			rec := doUpload(t, s, alice, part{field: "file", filename: "../../etc/clip.mp4", data: data}, part{field: "purpose", data: []byte("user_data")})
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.Bytes()
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("content-type %q", ct)
			}
			get := func(path string) ojson.Result { return ojson.GetBytes(body, path) }
			id := get("id").String()
			if !validStoreFileID(id) || get("object").String() != "file" || get("purpose").String() != "user_data" ||
				get("bytes").Int() != int64(len(data)) || get("filename").String() != "clip.mp4" ||
				get("created_at").Int() != clk.now().Unix() || get("expires_at").Int() != clk.now().Add(DefaultTTL).Unix() ||
				get("status").String() != "processed" {
				t.Fatalf("unexpected response: %s", body)
			}
			if strings.Contains(string(body), "/") {
				t.Fatalf("response must not expose paths or URLs: %s", body)
			}
			got, ok := lookup(s, alice, id)
			if !ok || !bytes.Equal(got, data) {
				t.Fatalf("lookup mismatch ok=%v len=%d want %d", ok, len(got), len(data))
			}
			del := doDelete(s, alice, id)
			if del.Code != http.StatusOK || ojson.GetBytes(del.Body.Bytes(), "id").String() != id ||
				ojson.GetBytes(del.Body.Bytes(), "object").String() != "file" || !ojson.GetBytes(del.Body.Bytes(), "deleted").Bool() {
				t.Fatalf("delete response %d: %s", del.Code, del.Body.String())
			}
			if _, ok = lookup(s, alice, id); ok {
				t.Fatal("lookup succeeded after delete")
			}
			expectError(t, doDelete(s, alice, id), http.StatusNotFound, "file_not_found")
			if u := usedBytes(s); u != 0 {
				t.Fatalf("used = %d after delete", u)
			}
		})
	}
}

func TestIdentityFailsClosed(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	defer stopTimer(s)
	id := uploadOK(t, s, alice, fx["faststart"])
	for _, who := range []identity{{}, {key: alice.key}, {provider: alice.provider}} {
		expectError(t, doUpload(t, s, who, videoParts(fx["faststart"])...), http.StatusUnauthorized, "invalid_api_key")
		if _, ok := lookup(s, who, id); ok {
			t.Fatalf("lookup succeeded for %+v", who)
		}
		expectError(t, doDelete(s, who, id), http.StatusUnauthorized, "invalid_api_key")
	}
	if _, ok := lookup(s, alice, id); !ok {
		t.Fatal("owner lost access")
	}
	if u := usedBytes(s); u != int64(len(fx["faststart"])) {
		t.Fatalf("used = %d", u)
	}
}

func TestOwnerIsolation(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	defer stopTimer(s)
	id := uploadOK(t, s, alice, fx["faststart"])
	others := []identity{
		{"sk-bob", alice.provider},
		{alice.key, "other-provider"},
		// Length-prefixed hashing must not collide on concatenation.
		{"alice", "sk-" + alice.provider},
	}
	for _, who := range others {
		if _, ok := lookup(s, who, id); ok {
			t.Fatalf("lookup leaked to %+v", who)
		}
		expectError(t, doDelete(s, who, id), http.StatusNotFound, "file_not_found")
	}
	if _, ok := lookup(s, alice, id); !ok {
		t.Fatal("owner lost access after foreign delete attempts")
	}
}

func TestUploadRejectsInvalidRequests(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["faststart"]
	truncated := mp4[:len(mp4)/2]
	noMoov := append([]byte{}, mp4[:binary.BigEndian.Uint32(mp4[:4])]...)
	noMoov = append(noMoov, 0, 0, 0, 8, 'm', 'd', 'a', 't')
	cases := []struct {
		name   string
		parts  []part
		status int
		code   string
	}{
		{"wrong purpose", []part{{field: "purpose", data: []byte("assistants")}, {field: "file", filename: "a.mp4", data: mp4}}, 400, "invalid_purpose"},
		{"oversized purpose", []part{{field: "purpose", data: bytes.Repeat([]byte("x"), 1000)}, {field: "file", filename: "a.mp4", data: mp4}}, 400, "invalid_multipart"},
		{"missing purpose", []part{{field: "file", filename: "a.mp4", data: mp4}}, 400, "invalid_multipart"},
		{"missing file", []part{{field: "purpose", data: []byte("user_data")}}, 400, "invalid_multipart"},
		{"empty file", videoParts(nil), 400, "missing_file"},
		{"duplicate file", append(videoParts(mp4), part{field: "file", filename: "b.mp4", data: mp4}), 400, "invalid_multipart"},
		{"duplicate purpose", append(videoParts(mp4), part{field: "purpose", data: []byte("user_data")}), 400, "invalid_multipart"},
		{"extra field", append(videoParts(mp4), part{field: "expires_after", data: []byte("1")}), 400, "invalid_multipart"},
		{"not mp4", videoParts([]byte("definitely not a video file at all")), 400, "invalid_file_format"},
		{"truncated mp4", videoParts(truncated), 400, "invalid_file_format"},
		{"audio only mp4", videoParts(fx["audio"]), 400, "invalid_file_format"},
		{"missing moov", videoParts(noMoov), 400, "invalid_file_format"},
	}
	s := NewStore()
	defer stopTimer(s)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectError(t, doUpload(t, s, alice, tc.parts...), tc.status, tc.code)
			if u := usedBytes(s); u != 0 {
				t.Fatalf("reservation leaked: used = %d", u)
			}
		})
	}
	t.Run("not multipart", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/files", strings.NewReader(`{"purpose":"user_data"}`))
		req.Header.Set("Content-Type", "application/json")
		c, rec := ctxFor(alice, req)
		s.Upload(c)
		expectError(t, rec, http.StatusBadRequest, "invalid_multipart")
		if rec.Header().Get("Connection") != "close" {
			t.Fatal("expected Connection: close for unread body")
		}
	})
	t.Run("malformed multipart", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/files", strings.NewReader("--x\r\ngarbage"))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		c, rec := ctxFor(alice, req)
		s.Upload(c)
		expectError(t, rec, http.StatusBadRequest, "invalid_multipart")
	})
	if len(s.files) != 0 {
		t.Fatalf("rejected uploads stored files: %d", len(s.files))
	}
}

func TestUploadSizeLimits(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["faststart"]
	s := newStore(int64(len(mp4)), 1<<30, 16, time.Minute)
	defer stopTimer(s)
	uploadOK(t, s, alice, mp4) // exactly at the limit
	padded := append(append([]byte{}, mp4...), 0, 0, 0, 8, 'f', 'r', 'e', 'e')
	rec := doUpload(t, s, alice, videoParts(padded)...)
	expectError(t, rec, http.StatusRequestEntityTooLarge, "file_too_large")
	if rec.Header().Get("Connection") != "close" {
		t.Fatal("expected Connection: close on oversized upload")
	}
	if u := usedBytes(s); u != int64(len(mp4)) {
		t.Fatalf("used = %d, want %d", u, len(mp4))
	}
}

// When the trimming copy does not fit, the store keeps the read buffer and
// accounts its full capacity rather than exceeding the memory budget.
func TestCommitAccountsBufferWhenTrimDoesNotFit(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["faststart"]
	s := newStore(1<<20, 1<<20, 16, time.Minute)
	defer stopTimer(s)
	body, ctype := multipartBody(t, videoParts(mp4)...)
	req := httptest.NewRequest(http.MethodPost, "/v1/files", io.NopCloser(body))
	req.ContentLength = -1 // unknown length reserves the full per-file budget
	req.Header.Set("Content-Type", ctype)
	c, rec := ctxFor(alice, req)
	s.Upload(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if u := usedBytes(s); u != 1<<20 {
		t.Fatalf("used = %d, want full buffer %d", u, 1<<20)
	}
	if rec := doDelete(s, alice, ojson.GetBytes(rec.Body.Bytes(), "id").String()); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if u := usedBytes(s); u != 0 {
		t.Fatalf("used after delete = %d", u)
	}
}

func TestDefaultLimits(t *testing.T) {
	s := NewStore()
	if s.maxFile != 32<<20 || s.maxTotal != 128<<20 || s.ttl != 15*time.Minute || s.maxFiles <= 0 ||
		s.maxOwnerBytes != 64<<20 || s.maxOwnerFiles != 64 {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	// One caller must never be able to take the whole shared budget.
	if s.maxOwnerBytes >= s.maxTotal || s.maxOwnerFiles >= s.maxFiles || s.maxOwnerBytes < s.maxFile {
		t.Fatalf("owner limits do not leave room for other callers: %+v", s)
	}
}

func ownerUsageOf(s *Store, id identity) ownerUsage {
	c, _ := ctxFor(id, nil)
	owner, _ := callerOwner(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.owners[owner]; u != nil {
		return *u
	}
	return ownerUsage{}
}

// startStreamingUpload begins a chunked upload that holds its reservation
// until finish is called.
func startStreamingUpload(t *testing.T, s *Store, id identity, data []byte) (finish func() *httptest.ResponseRecorder) {
	t.Helper()
	body, ctype := multipartBody(t, videoParts(data)...)
	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, "/v1/files", pr)
	req.ContentLength = -1
	req.Header.Set("Content-Type", ctype)
	c, rec := ctxFor(id, req)
	done := make(chan struct{})
	go func() { s.Upload(c); close(done) }()
	raw := body.Bytes()
	// A returned Write proves the handler is reading, so it has reserved.
	if _, err := pw.Write(raw[:10]); err != nil {
		t.Fatal(err)
	}
	return func() *httptest.ResponseRecorder {
		if _, err := pw.Write(raw[10:]); err != nil {
			t.Fatal(err)
		}
		if err := pw.Close(); err != nil {
			t.Fatal(err)
		}
		<-done
		return rec
	}
}

func TestOwnerFileLimitLeavesRoomForOthers(t *testing.T) {
	mp4 := mp4Fixtures(t)["faststart"]
	s := newStore(DefaultMaxFileBytes, DefaultMaxTotalBytes, 16, time.Minute)
	s.maxOwnerFiles = 2
	defer stopTimer(s)
	first := uploadOK(t, s, alice, mp4)
	uploadOK(t, s, alice, mp4)
	rec := doUpload(t, s, alice, videoParts(mp4)...)
	expectError(t, rec, http.StatusTooManyRequests, "video_storage_quota_exceeded")
	if rec.Header().Get("Connection") != "close" {
		t.Fatal("expected Connection: close for unread body")
	}
	uploadOK(t, s, bob, mp4)
	if u := ownerUsageOf(s, alice); u.files != 2 || u.bytes != int64(2*len(mp4)) {
		t.Fatalf("alice usage = %+v", u)
	}
	if rec := doDelete(s, alice, first); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	uploadOK(t, s, alice, mp4)
}

// In-flight reservations count against the caller's byte quota, so one caller
// cannot open many slow uploads to starve others.
func TestOwnerByteLimitCountsInFlight(t *testing.T) {
	mp4 := mp4Fixtures(t)["nonfaststart"]
	s := newStore(1<<20, 8<<20, 16, time.Minute)
	s.maxOwnerBytes = 1<<20 + 512
	defer stopTimer(s)
	finish := startStreamingUpload(t, s, alice, mp4)
	if u := ownerUsageOf(s, alice); u.files != 1 || u.bytes != 1<<20 {
		t.Fatalf("in-flight owner usage = %+v", u)
	}
	expectError(t, doUpload(t, s, alice, videoParts(mp4)...), http.StatusTooManyRequests, "video_storage_quota_exceeded")
	bobID := uploadOK(t, s, bob, mp4)
	if rec := finish(); rec.Code != http.StatusOK {
		t.Fatalf("streamed upload: %d %s", rec.Code, rec.Body.String())
	}
	// The quota leaves no room for the trimming copy, so the read buffer is
	// kept and its full capacity stays charged to the caller.
	if u := ownerUsageOf(s, alice); u.files != 1 || u.bytes != 1<<20 {
		t.Fatalf("committed owner usage = %+v, want full buffer", u)
	}
	expectError(t, doUpload(t, s, alice, videoParts(mp4)...), http.StatusTooManyRequests, "video_storage_quota_exceeded")
	s.maxOwnerBytes = 2 << 20
	aliceID := uploadOK(t, s, alice, mp4)
	if u := ownerUsageOf(s, alice); u.files != 2 || u.bytes != 1<<20+int64(len(mp4)) {
		t.Fatalf("owner usage after trimmed upload = %+v", u)
	}
	if rec := doDelete(s, alice, aliceID); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := doDelete(s, bob, bobID); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if u := ownerUsageOf(s, bob); u != (ownerUsage{}) {
		t.Fatalf("bob usage after delete = %+v", u)
	}
}

// In-flight uploads hold a global file slot, so maxFiles bounds stored plus
// pending uploads.
func TestMaxFilesCountsInFlight(t *testing.T) {
	mp4 := mp4Fixtures(t)["faststart"]
	s := newStore(1<<20, 8<<20, 1, time.Minute)
	defer stopTimer(s)
	finish := startStreamingUpload(t, s, alice, mp4)
	expectError(t, doUpload(t, s, bob, videoParts(mp4)...), http.StatusServiceUnavailable, "video_storage_full")
	if rec := finish(); rec.Code != http.StatusOK {
		t.Fatalf("streamed upload: %d %s", rec.Code, rec.Body.String())
	}
	expectError(t, doUpload(t, s, bob, videoParts(mp4)...), http.StatusServiceUnavailable, "video_storage_full")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != 0 || len(s.files) != 1 {
		t.Fatalf("pending=%d files=%d", s.pending, len(s.files))
	}
}

// Rejected uploads, deletes and expiry return both global and owner usage.
func TestOwnerAccountingDrains(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	clk := withClock(s)
	defer stopTimer(s)
	expectError(t, doUpload(t, s, alice, videoParts(fx["audio"])...), http.StatusBadRequest, "invalid_file_format")
	uploadOK(t, s, alice, fx["faststart"])
	id := uploadOK(t, s, bob, fx["faststart"])
	if rec := doDelete(s, bob, id); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	clk.add(DefaultTTL)
	stopTimer(s)
	s.onTimer()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used != 0 || s.pending != 0 || len(s.owners) != 0 || len(s.files) != 0 {
		t.Fatalf("not drained: used=%d pending=%d owners=%d files=%d", s.used, s.pending, len(s.owners), len(s.files))
	}
}

func TestParallelOwnersStayWithinQuota(t *testing.T) {
	mp4 := mp4Fixtures(t)["faststart"]
	body, _ := multipartBody(t, videoParts(mp4)...)
	s := newStore(int64(body.Len()), 1<<30, 1024, time.Minute)
	s.maxOwnerFiles = 3
	defer stopTimer(s)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := map[identity]int{}
	for i := 0; i < 24; i++ {
		who := alice
		if i%2 == 1 {
			who = bob
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doUpload(t, s, who, videoParts(mp4)...)
			if rec.Code != http.StatusOK && rec.Code != http.StatusTooManyRequests {
				t.Errorf("unexpected status %d", rec.Code)
			}
			mu.Lock()
			if rec.Code == http.StatusOK {
				ok[who]++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if ok[alice] != 3 || ok[bob] != 3 {
		t.Fatalf("each owner should store exactly its quota: %v", ok)
	}
}

func TestTotalMemoryBound(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["faststart"]
	body, _ := multipartBody(t, videoParts(mp4)...)
	// Room for two stored files but each upload reserves its Content-Length.
	s := newStore(int64(body.Len()), int64(2*body.Len()), 16, time.Minute)
	defer stopTimer(s)
	a := uploadOK(t, s, alice, mp4)
	uploadOK(t, s, alice, mp4)
	expectError(t, doUpload(t, s, alice, videoParts(mp4)...), http.StatusServiceUnavailable, "video_storage_full")
	if u := usedBytes(s); u > s.maxTotal {
		t.Fatalf("used %d exceeds total %d", u, s.maxTotal)
	}
	if rec := doDelete(s, alice, a); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	uploadOK(t, s, alice, mp4)
}

func TestMaxFilesBound(t *testing.T) {
	fx := mp4Fixtures(t)
	s := newStore(DefaultMaxFileBytes, DefaultMaxTotalBytes, 2, time.Minute)
	defer stopTimer(s)
	uploadOK(t, s, alice, fx["faststart"])
	uploadOK(t, s, alice, fx["faststart"])
	expectError(t, doUpload(t, s, alice, videoParts(fx["faststart"])...), http.StatusServiceUnavailable, "video_storage_full")
}

// An in-flight chunked upload reserves the full per-file budget, so concurrent
// uploads cannot exceed total memory before any bytes are stored.
func TestConcurrentUploadsReserveMemory(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["nonfaststart"]
	body, ctype := multipartBody(t, videoParts(mp4)...)
	// Headroom is one byte short of a second request but still fits the
	// exact-size trimming copy made at commit.
	s := newStore(1<<20, 1<<20+int64(body.Len())-1, 16, time.Minute)
	defer stopTimer(s)

	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, "/v1/files", pr)
	req.ContentLength = -1
	req.Header.Set("Content-Type", ctype)
	c, rec := ctxFor(alice, req)
	done := make(chan struct{})
	go func() { s.Upload(c); close(done) }()

	raw := body.Bytes()
	if _, err := pw.Write(raw[:10]); err != nil {
		t.Fatal(err)
	}
	// The first Write returning proves the handler is reading, so it has
	// already reserved its budget.
	if u := usedBytes(s); u != 1<<20 {
		t.Fatalf("in-flight reservation = %d, want %d", u, 1<<20)
	}
	expectError(t, doUpload(t, s, alice, videoParts(mp4)...), http.StatusServiceUnavailable, "video_storage_full")

	if _, err := pw.Write(raw[10:]); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if rec.Code != http.StatusOK {
		t.Fatalf("streamed upload: %d %s", rec.Code, rec.Body.String())
	}
	if u := usedBytes(s); u != int64(len(mp4)) {
		t.Fatalf("used after commit = %d, want exact %d", u, len(mp4))
	}
	uploadOK(t, s, alice, mp4)
}

func TestParallelUploadsStayWithinBudget(t *testing.T) {
	fx := mp4Fixtures(t)
	mp4 := fx["faststart"]
	body, _ := multipartBody(t, videoParts(mp4)...)
	s := newStore(int64(body.Len()), int64(3*body.Len()), 64, time.Minute)
	defer stopTimer(s)
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doUpload(t, s, alice, videoParts(mp4)...)
			mu.Lock()
			codes[rec.Code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[http.StatusOK] < 3 || codes[http.StatusOK]+codes[http.StatusServiceUnavailable] != 12 {
		t.Fatalf("unexpected status mix: %v", codes)
	}
	// Stored files account their exact size, or their read buffer when the
	// trimming copy did not fit the budget.
	if u := usedBytes(s); u < int64(codes[http.StatusOK]*len(mp4)) || u > int64(codes[http.StatusOK]*body.Len()) || u > s.maxTotal {
		t.Fatalf("used = %d for %d stored files (max %d)", u, codes[http.StatusOK], s.maxTotal)
	}
}

func TestTTLExpiry(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	clk := withClock(s)
	defer stopTimer(s)
	id := uploadOK(t, s, alice, fx["faststart"])
	clk.add(DefaultTTL - time.Second)
	if _, ok := lookup(s, alice, id); !ok {
		t.Fatal("file expired early")
	}
	clk.add(time.Second)
	if _, ok := lookup(s, alice, id); ok {
		t.Fatal("file readable at expiry")
	}
	if u := usedBytes(s); u != 0 || len(s.files) != 0 {
		t.Fatalf("expired file not freed: used=%d files=%d", u, len(s.files))
	}
	expectError(t, doDelete(s, alice, id), http.StatusNotFound, "file_not_found")
}

func TestTimerSweepFreesWithoutTraffic(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	clk := withClock(s)
	defer stopTimer(s)
	uploadOK(t, s, alice, fx["faststart"])
	clk.add(time.Minute)
	second := uploadOK(t, s, alice, fx["faststart"])
	s.mu.Lock()
	armed := s.timer != nil
	s.mu.Unlock()
	if !armed {
		t.Fatal("expected cleanup timer to be armed")
	}
	stopTimer(s)

	clk.add(DefaultTTL - time.Minute)
	s.onTimer() // deterministic stand-in for the wall-clock timer firing
	if len(s.files) != 1 || usedBytes(s) != int64(len(fx["faststart"])) {
		t.Fatalf("sweep should remove only the first file: files=%d", len(s.files))
	}
	if _, ok := lookup(s, alice, second); !ok {
		t.Fatal("unexpired file removed")
	}
	stopTimer(s)
	clk.add(time.Minute)
	s.onTimer()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.files) != 0 || s.used != 0 || s.timer != nil {
		t.Fatalf("store not empty/idle: files=%d used=%d timer=%v", len(s.files), s.used, s.timer != nil)
	}
}

func TestLookupRejectsMalformedIDs(t *testing.T) {
	fx := mp4Fixtures(t)
	s := NewStore()
	defer stopTimer(s)
	id := uploadOK(t, s, alice, fx["faststart"])
	for _, bad := range []string{"", id + "0", strings.ToUpper(id), "../" + id, "file-" + strings.Repeat("g", 32), id[:len(id)-1]} {
		if _, ok := lookup(s, alice, bad); ok {
			t.Fatalf("lookup accepted %q", bad)
		}
		expectError(t, doDelete(s, alice, bad), http.StatusNotFound, "file_not_found")
	}
}

func TestIDsAreOpaqueAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id, err := newFileID()
		if err != nil {
			t.Fatal(err)
		}
		if !validStoreFileID(id) || seen[id] {
			t.Fatalf("bad or duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestUploadDoesNotTouchDisk(t *testing.T) {
	fx := mp4Fixtures(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	s := NewStore()
	defer stopTimer(s)
	uploadOK(t, s, alice, fx["nonfaststart"])
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload wrote %d temp entries", len(entries))
	}
}

func TestSanitizeFilenameDetachesLongName(t *testing.T) {
	for _, prefix := range []string{"", "dir/"} {
		want := strings.Repeat("a", maxFilenameBytes-len("界")) + "界"
		input := prefix + want + strings.Repeat("界", 1024)
		got := sanitizeFilename(input)
		if got != want {
			t.Fatalf("sanitized filename = %q, want %q", got, want)
		}
		if reflect.ValueOf(got).Pointer() == reflect.ValueOf(input[len(prefix):]).Pointer() {
			t.Errorf("sanitized filename retained the original storage for prefix %q", prefix)
		}
	}
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"clip.mp4":               "clip.mp4",
		"../../etc/passwd":       "passwd",
		`C:\Users\x\v.mp4`:       "v.mp4",
		"a\x00b\nc.mp4":          "abc.mp4",
		"":                       defaultFilename,
		"..":                     defaultFilename,
		"dir/":                   defaultFilename,
		strings.Repeat("é", 200): strings.Repeat("é", 127),
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateMP4RejectsHostileBoxes(t *testing.T) {
	ftyp := []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0}
	huge := append(append([]byte{}, ftyp...), 0, 0, 0, 1, 'm', 'd', 'a', 't', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	tiny := append(append([]byte{}, ftyp...), 0, 0, 0, 4, 'm', 'o', 'o', 'v')
	badBrand := []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0, 0, 0, 0}
	random := make([]byte, 4096)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"empty": nil, "huge largesize": huge, "undersized box": tiny, "quicktime brand": badBrand, "random": random, "ftyp only": ftyp} {
		if err := validateMP4(data); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
