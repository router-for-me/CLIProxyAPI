package handlers

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// zstdFrameWithLargeWindow returns a minimal zstd frame header declaring a 16 MiB
// window (> maxZstdDecoderWindowBytes of 8 MiB) without allocating 16 MiB in the test.
func zstdFrameWithLargeWindow() []byte {
	// Magic: 0xFD2FB528 (little-endian)
	// FHD:   0x00 (single-segment flag clear, Window_Descriptor present)
	// WD:    0x70 (exponent = 14, mantissa = 0 => window = 1 << (10 + 14) = 16 MiB)
	// Block: 0x01, 0x00, 0x00 (last block, raw, size 0)
	return []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x70, 0x01, 0x00, 0x00}
}

func TestReadRequestBodyZstdOverCap(t *testing.T) {
	plain := bytes.Repeat([]byte("a"), 2048)
	c, _ := newBodyRequest(t, zstdBody(t, plain), "zstd")
	c.Set(MaxRequestBodyBytesContextKey, int64(64))

	_, err := ReadRequestBody(c)
	if err == nil {
		t.Fatal("expected *http.MaxBytesError for oversized zstd body")
	}
	var maxErr *http.MaxBytesError
	if !errors.As(err, &maxErr) {
		t.Fatalf("error = %v (%T), want *http.MaxBytesError", err, err)
	}
	if got := HTTPStatusForRequestBodyError(err); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", got, http.StatusRequestEntityTooLarge)
	}
}

func TestReadRequestBodyZstdWindowLimit(t *testing.T) {
	c, _ := newBodyRequest(t, zstdFrameWithLargeWindow(), "zstd")

	_, err := ReadRequestBody(c)
	if err == nil {
		t.Fatal("expected error for zstd frame exceeding 8 MiB window")
	}
	var invalidErr *InvalidCompressedBodyError
	if !errors.As(err, &invalidErr) {
		t.Fatalf("error = %v (%T), want *InvalidCompressedBodyError", err, err)
	}
	if !errors.Is(err, zstd.ErrWindowSizeExceeded) {
		t.Fatalf("error = %v, want wrapped zstd.ErrWindowSizeExceeded", err)
	}
	if got := invalidErr.StatusCode(); got != http.StatusBadRequest {
		t.Fatalf("StatusCode() = %d, want %d", got, http.StatusBadRequest)
	}
	if got := HTTPStatusForRequestBodyError(err); got != http.StatusBadRequest {
		t.Fatalf("HTTPStatusForRequestBodyError() = %d, want %d", got, http.StatusBadRequest)
	}
}

func TestReadRequestBodyUnsupportedContentEncoding(t *testing.T) {
	c, _ := newBodyRequest(t, []byte("not-json-compressed-bytes"), "br-unknown")

	_, err := ReadRequestBody(c)
	if err == nil {
		t.Fatal("expected UnsupportedContentEncodingError for br-unknown")
	}
	var unsupportedErr *UnsupportedContentEncodingError
	if !errors.As(err, &unsupportedErr) {
		t.Fatalf("error = %v (%T), want *UnsupportedContentEncodingError", err, err)
	}
	if got := unsupportedErr.StatusCode(); got != http.StatusUnsupportedMediaType {
		t.Fatalf("StatusCode() = %d, want %d", got, http.StatusUnsupportedMediaType)
	}
	if got := HTTPStatusForRequestBodyError(err); got != http.StatusUnsupportedMediaType {
		t.Fatalf("HTTPStatusForRequestBodyError() = %d, want %d", got, http.StatusUnsupportedMediaType)
	}
}

func TestReadRequestBodyTooManyEncodingLayers(t *testing.T) {
	raw := []byte(`not-json`)
	c, _ := newBodyRequest(t, raw, "gzip, gzip, gzip, gzip, gzip")

	_, err := ReadRequestBody(c)
	if err == nil {
		t.Fatal("expected error for >4 Content-Encoding layers")
	}
	var unsupportedErr *UnsupportedContentEncodingError
	if !errors.As(err, &unsupportedErr) {
		t.Fatalf("error = %v (%T), want *UnsupportedContentEncodingError", err, err)
	}
	if got := HTTPStatusForRequestBodyError(err); got != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want %d", got, http.StatusUnsupportedMediaType)
	}
}

func TestReadRequestBodyCorruptCompressedPayloads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		encoding string
		body     []byte
	}{
		{name: "corrupt_gzip", encoding: "gzip", body: []byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad}},
		{name: "corrupt_zstd", encoding: "zstd", body: []byte{0x28, 0xb5, 0x2f, 0xfd, 0xff, 0xff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newBodyRequest(t, tc.body, tc.encoding)
			_, err := ReadRequestBody(c)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			var invalidErr *InvalidCompressedBodyError
			if !errors.As(err, &invalidErr) {
				t.Fatalf("error = %v (%T), want *InvalidCompressedBodyError", err, err)
			}
			if got := invalidErr.StatusCode(); got != http.StatusBadRequest {
				t.Fatalf("StatusCode() = %d, want %d", got, http.StatusBadRequest)
			}
			if got := HTTPStatusForRequestBodyError(err); got != http.StatusBadRequest {
				t.Fatalf("HTTPStatusForRequestBodyError() = %d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

func TestReadRequestBodyValidAndMislabelledJSONFallback(t *testing.T) {
	plain := []byte(`{"model":"m","messages":[{"role":"user","content":"ok"}]}`)

	t.Run("valid_nested_within_limit", func(t *testing.T) {
		doubleCompressed := gzipBody(t, zstdBody(t, plain))
		c, _ := newBodyRequest(t, doubleCompressed, "zstd, gzip")
		c.Set(MaxRequestBodyBytesContextKey, int64(4096))

		got, err := ReadRequestBody(c)
		if err != nil {
			t.Fatalf("ReadRequestBody: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("decoded = %q, want %q", got, plain)
		}
	})

	t.Run("mislabelled_raw_json_gzip", func(t *testing.T) {
		c, _ := newBodyRequest(t, plain, "gzip")
		got, err := ReadRequestBody(c)
		if err != nil {
			t.Fatalf("ReadRequestBody fallback failed: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("got = %q, want %q", got, plain)
		}
	})

	t.Run("mislabelled_raw_json_unsupported_encoding", func(t *testing.T) {
		c, _ := newBodyRequest(t, plain, "br-unknown")
		got, err := ReadRequestBody(c)
		if err != nil {
			t.Fatalf("ReadRequestBody fallback failed: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("got = %q, want %q", got, plain)
		}
	})
}

func TestHTTPStatusForRequestBodyErrorNil(t *testing.T) {
	if got := HTTPStatusForRequestBodyError(nil); got != 0 {
		t.Fatalf("HTTPStatusForRequestBodyError(nil) = %d, want 0", got)
	}
}
