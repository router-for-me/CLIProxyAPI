package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const staleWriteObjectPath = "/test-bucket/auths/" + staleWriteAuthID

// conditionalObjectServer is an S3-compatible fake that honours If-Match and
// If-None-Match on PUT, with strong ETags derived from the content.
type conditionalObjectServer struct {
	mu      sync.Mutex
	objects map[string][]byte
	// rotateBeforePut simulates another instance writing between this store's
	// GET and its conditional PUT.
	rotateBeforePut []byte
	putHeaders      []http.Header
}

func objectETag(data []byte) string {
	return fmt.Sprintf(`"%x"`, sha256.Sum256(data))
}

func (s *conditionalObjectServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, exists := s.objects[r.URL.Path]
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", objectETag(current))
		w.Header().Set("Content-Length", strconv.Itoa(len(current)))
		w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
		_, _ = w.Write(current)
	case http.MethodPut:
		s.putHeaders = append(s.putHeaders, r.Header.Clone())
		if s.rotateBeforePut != nil {
			s.objects[r.URL.Path] = s.rotateBeforePut
			current, exists = s.rotateBeforePut, true
			s.rotateBeforePut = nil
		}
		if match := r.Header.Get("If-Match"); match != "" && (!exists || match != objectETag(current)) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if r.Header.Get("If-None-Match") == "*" && exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		data, errRead := io.ReadAll(r.Body)
		if errRead == nil && strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
			data, errRead = decodeAWSChunked(data)
		}
		if errRead != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s.objects[r.URL.Path] = data
		w.Header().Set("ETag", objectETag(data))
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		delete(s.objects, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// decodeAWSChunked strips the aws-chunked framing ("<hex size>;chunk-signature=...\r\n<data>\r\n")
// that the minio SDK uses for unconditional uploads.
func decodeAWSChunked(body []byte) ([]byte, error) {
	var decoded []byte
	for {
		header, rest, found := strings.Cut(string(body), "\r\n")
		if !found {
			return nil, fmt.Errorf("aws-chunked body lacks a chunk header")
		}
		sizeText, _, _ := strings.Cut(header, ";")
		size, errSize := strconv.ParseInt(sizeText, 16, 64)
		if errSize != nil || int64(len(rest)) < size+2 {
			return nil, fmt.Errorf("aws-chunked body has an invalid chunk")
		}
		if size == 0 {
			return decoded, nil
		}
		decoded = append(decoded, rest[:size]...)
		body = []byte(rest[size+2:])
	}
}

func (s *conditionalObjectServer) storedRefreshToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ojson.ParseBytes(s.objects[staleWriteObjectPath]).Get("refresh_token").String()
}

func newStaleWriteObjectStore(t *testing.T, server *conditionalObjectServer) *ObjectTokenStore {
	t.Helper()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	store, errNew := NewObjectTokenStore(ObjectStoreConfig{Endpoint: strings.TrimPrefix(httpServer.URL, "http://"), Bucket: "test-bucket", AccessKey: "synthetic", SecretKey: "synthetic", Region: "us-east-1", PathStyle: true, LocalRoot: t.TempDir()})
	if errNew != nil {
		t.Fatal(errNew)
	}
	return store
}

func storedObjectDocument(refreshToken string) []byte {
	return []byte(`{"type":"claude","email":"user@example.com","access_token":"access","refresh_token":"` + refreshToken + `"}`)
}

func TestObjectSkipsStaleRefreshWrite(t *testing.T) {
	for name, rotateBetween := range map[string]bool{"stored-token-differs": false, "rotated-between-read-and-write": true} {
		t.Run(name, func(t *testing.T) {
			server := &conditionalObjectServer{objects: map[string][]byte{}}
			if rotateBetween {
				server.objects[staleWriteObjectPath] = storedObjectDocument("refresh-0")
				server.rotateBeforePut = storedObjectDocument("refresh-1")
			} else {
				server.objects[staleWriteObjectPath] = storedObjectDocument("refresh-1")
			}
			store := newStaleWriteObjectStore(t, server)
			expecting := expectStoredTokens(context.Background(), "refresh-0")
			if _, errSave := store.Save(expecting, staleWriteClaudeAuth("refresh-0")); !errors.Is(errSave, cliproxyauth.ErrStaleCredentialWrite) {
				t.Fatalf("stale write: error=%v, want ErrStaleCredentialWrite", errSave)
			}
			if got := server.storedRefreshToken(); got != "refresh-1" {
				t.Fatalf("stale write replaced the stored refresh_token with %q", got)
			}
			mirror, errRead := os.ReadFile(filepath.Join(store.AuthDir(), staleWriteAuthID))
			if errRead != nil {
				t.Fatal(errRead)
			}
			if got := ojson.ParseBytes(mirror).Get("refresh_token").String(); got != "refresh-1" {
				t.Fatalf("local mirror after a skipped write holds %q, want the stored refresh-1", got)
			}
		})
	}
}

func TestObjectAppliesExpectedAbsentAndRotatedWrites(t *testing.T) {
	server := &conditionalObjectServer{objects: map[string][]byte{}}
	store := newStaleWriteObjectStore(t, server)
	ctx := context.Background()
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), staleWriteClaudeAuth("refresh-0")); errSave != nil {
		t.Fatalf("write expecting a token when no object exists: %v", errSave)
	}
	if got := server.putHeaders[len(server.putHeaders)-1].Get("If-None-Match"); got != "*" {
		t.Fatalf("creating the object sent If-None-Match %q, want *", got)
	}
	changed := staleWriteClaudeAuth("refresh-0")
	changed.Metadata["account_uuid"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), changed); errSave != nil {
		t.Fatalf("write expecting the stored token: %v", errSave)
	}
	if got := server.putHeaders[len(server.putHeaders)-1].Get("If-Match"); got == "" {
		t.Fatal("replacing the object sent no If-Match")
	}
	if _, errSave := store.Save(ctx, staleWriteClaudeAuth("refresh-1")); errSave != nil {
		t.Fatalf("rotated write: %v", errSave)
	}
	if got := server.storedRefreshToken(); got != "refresh-1" {
		t.Fatalf("rotated write stored %q, want refresh-1", got)
	}
}

func TestObjectAllowUnconditionalSkipsConditionalAuthSave(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var putCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			current, exists := objects[r.URL.Path]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			// Omit ETag to mirror backends that lack strong ETags in unconditional mode.
			w.Header().Set("Content-Length", strconv.Itoa(len(current)))
			w.Header().Set("Last-Modified", "Thu, 01 Jan 2026 00:00:00 GMT")
			_, _ = w.Write(current)
		case http.MethodPut:
			if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, errRead := io.ReadAll(r.Body)
			if errRead == nil && strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				data, errRead = decodeAWSChunked(data)
			}
			if errRead != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			objects[r.URL.Path] = data
			putCount++
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	store, errNew := NewObjectTokenStore(ObjectStoreConfig{
		Endpoint:           strings.TrimPrefix(server.URL, "http://"),
		Bucket:             "test-bucket",
		AccessKey:          "synthetic",
		SecretKey:          "synthetic",
		Region:             "us-east-1",
		PathStyle:          true,
		LocalRoot:          t.TempDir(),
		AllowUnconditional: true,
	})
	if errNew != nil {
		t.Fatal(errNew)
	}
	ctx := context.Background()
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), staleWriteClaudeAuth("refresh-0")); errSave != nil {
		t.Fatalf("unconditional save when absent: %v", errSave)
	}
	changed := staleWriteClaudeAuth("refresh-0")
	changed.Metadata["account_uuid"] = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	if _, errSave := store.Save(expectStoredTokens(ctx, "refresh-0"), changed); errSave != nil {
		t.Fatalf("unconditional save when existing: %v", errSave)
	}
	mu.Lock()
	defer mu.Unlock()
	if putCount != 2 {
		t.Fatalf("putCount = %d, want 2 unconditional PUTs", putCount)
	}
	if got := ojson.ParseBytes(objects[staleWriteObjectPath]).Get("account_uuid").String(); got != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" {
		t.Fatalf("stored account_uuid = %q, want updated value", got)
	}
}
