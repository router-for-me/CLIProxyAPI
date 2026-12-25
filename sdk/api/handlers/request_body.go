package handlers

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	log "github.com/sirupsen/logrus"
)

// MaxRequestBodyBytesContextKey stores the configured request body size limit (in bytes) on the Gin context.
const MaxRequestBodyBytesContextKey = "maxRequestBodyBytes"

// maxRequestBodyPreallocBytes caps initial buffer preallocation from Content-Length
// to prevent unbounded memory allocation from spoofed headers while covering typical
// multi-megabyte base64 payloads in a single allocation.
const maxRequestBodyPreallocBytes = 4 << 20

// maxZstdDecoderWindowBytes caps the zstd decoder sliding window to 8 MiB per RFC 9659
// to prevent excessive memory consumption from crafted frames.
const maxZstdDecoderWindowBytes = 8 << 20

// maxContentEncodingLayers caps the number of nested Content-Encoding layers decoded
// for a single request body.
const maxContentEncodingLayers = 4

// UnsupportedContentEncodingError reports an unsupported or excessively layered
// Content-Encoding header value. It maps to HTTP 415 Unsupported Media Type.
type UnsupportedContentEncodingError struct {
	Encoding string
	Reason   string
}

func (e *UnsupportedContentEncodingError) Error() string {
	if e == nil {
		return "unsupported request content encoding"
	}
	if e.Reason != "" {
		return fmt.Sprintf("unsupported request content encoding: %s", e.Reason)
	}
	return fmt.Sprintf("unsupported request content encoding: %s", e.Encoding)
}

// StatusCode returns http.StatusUnsupportedMediaType (415) so clienterror maps this error accurately.
func (e *UnsupportedContentEncodingError) StatusCode() int {
	return http.StatusUnsupportedMediaType
}

// InvalidCompressedBodyError reports malformed or disallowed compressed request data,
// including zstd frames whose window size exceeds maxZstdDecoderWindowBytes.
// It maps to HTTP 400 Bad Request.
type InvalidCompressedBodyError struct {
	Encoding string
	Err      error
}

func (e *InvalidCompressedBodyError) Error() string {
	if e == nil {
		return "invalid compressed request body"
	}
	if e.Err != nil {
		return fmt.Sprintf("failed to decode %s request body: %v", e.Encoding, e.Err)
	}
	return fmt.Sprintf("failed to decode %s request body", e.Encoding)
}

func (e *InvalidCompressedBodyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StatusCode returns http.StatusBadRequest (400) so clienterror maps this error accurately.
func (e *InvalidCompressedBodyError) StatusCode() int {
	return http.StatusBadRequest
}

// HTTPStatusForRequestBodyError maps errors returned by ReadRequestBody to
// HTTP status codes: 413 for *http.MaxBytesError, 415 for UnsupportedContentEncodingError,
// and 400 for InvalidCompressedBodyError or other errors.
func HTTPStatusForRequestBodyError(err error) int {
	if err == nil {
		return 0
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return http.StatusRequestEntityTooLarge
	}
	var unsupportedErr *UnsupportedContentEncodingError
	if errors.As(err, &unsupportedErr) {
		return http.StatusUnsupportedMediaType
	}
	var invalidErr *InvalidCompressedBodyError
	if errors.As(err, &invalidErr) {
		return http.StatusBadRequest
	}
	return http.StatusBadRequest
}

// ReadRawRequestBody reads the raw HTTP request body without Content-Encoding decoding,
// preallocating from Content-Length when available to avoid io.ReadAll slice-doubling copies.
func ReadRawRequestBody(c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil, errors.New("cannot read nil body")
	}
	maxBytes := c.GetInt64(MaxRequestBodyBytesContextKey)
	return readAllWithContentLengthHint(c.Request.Body, c.Request.ContentLength, maxBytes)
}

func readAllWithContentLengthHint(r io.Reader, contentLength, maxBytes int64) ([]byte, error) {
	if contentLength <= 0 || contentLength > maxRequestBodyPreallocBytes || (maxBytes > 0 && contentLength > maxBytes) {
		return io.ReadAll(r)
	}
	// Allocate one extra byte so an exact Content-Length body hits EOF without triggering slice growth.
	buf := make([]byte, 0, int(contentLength)+1)
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return buf, err
		}
	}
}

// ReadRequestBody reads the incoming request body and decodes supported
// Content-Encoding values before handlers inspect JSON fields.
func ReadRequestBody(c *gin.Context) ([]byte, error) {
	maxBytes := int64(0)
	if c != nil {
		maxBytes = c.GetInt64(MaxRequestBodyBytesContextKey)
	}
	raw, err := ReadRawRequestBody(c)
	if err != nil {
		return nil, err
	}

	encoding := ""
	if c != nil && c.Request != nil {
		encoding = strings.TrimSpace(c.Request.Header.Get("Content-Encoding"))
	}
	if encoding == "" || strings.EqualFold(encoding, "identity") {
		return raw, nil
	}

	decoded, err := decodeRequestBody(raw, encoding, maxBytes)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, err
		}
		if json.Valid(raw) {
			return raw, nil
		}
		return nil, err
	}
	// The body is now plaintext: drop Content-Encoding so nothing downstream
	// (executors, plugins, header passthrough) decodes or forwards it again.
	c.Request.Header.Del("Content-Encoding")
	return decoded, nil
}

func decodeRequestBody(raw []byte, encoding string, maxBytes int64) ([]byte, error) {
	parts := strings.Split(encoding, ",")
	layers := 0
	for _, part := range parts {
		enc := strings.ToLower(strings.TrimSpace(part))
		if enc == "" || enc == "identity" {
			continue
		}
		layers++
		if layers > maxContentEncodingLayers {
			return nil, &UnsupportedContentEncodingError{
				Encoding: encoding,
				Reason:   fmt.Sprintf("too many encoding layers (%d max)", maxContentEncodingLayers),
			}
		}
	}

	body := raw
	for i := len(parts) - 1; i >= 0; i-- {
		enc := strings.ToLower(strings.TrimSpace(parts[i]))
		switch enc {
		case "", "identity":
			continue
		case "zstd":
			decoded, err := decodeZstdRequestBody(body, maxBytes)
			if err != nil {
				return nil, err
			}
			body = decoded
		case "gzip", "x-gzip":
			decoded, err := decodeGzipRequestBody(body, maxBytes)
			if err != nil {
				return nil, err
			}
			body = decoded
		default:
			return nil, &UnsupportedContentEncodingError{Encoding: enc}
		}
	}
	return body, nil
}

func decodeGzipRequestBody(raw []byte, maxBytes int64) ([]byte, error) {
	gzReader, errNewReader := gzip.NewReader(bytes.NewReader(raw))
	if errNewReader != nil {
		return nil, &InvalidCompressedBodyError{Encoding: "gzip", Err: errNewReader}
	}
	defer func() {
		if errClose := gzReader.Close(); errClose != nil {
			log.Warnf("failed to close gzip request decoder: %v", errClose)
		}
	}()

	var reader io.Reader = gzReader
	if maxBytes > 0 && maxBytes < math.MaxInt64 {
		reader = io.LimitReader(gzReader, maxBytes+1)
	}
	decoded, errReadAll := io.ReadAll(reader)
	if errReadAll != nil {
		return nil, &InvalidCompressedBodyError{Encoding: "gzip", Err: errReadAll}
	}
	if maxBytes > 0 && int64(len(decoded)) > maxBytes {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	return decoded, nil
}

func decodeZstdRequestBody(raw []byte, maxBytes int64) ([]byte, error) {
	decoder, errNewReader := zstd.NewReader(
		bytes.NewReader(raw),
		zstd.WithDecoderMaxWindow(maxZstdDecoderWindowBytes),
		zstd.WithDecoderConcurrency(1),
	)
	if errNewReader != nil {
		return nil, &InvalidCompressedBodyError{Encoding: "zstd", Err: errNewReader}
	}
	defer decoder.Close()

	var reader io.Reader = decoder
	if maxBytes > 0 && maxBytes < math.MaxInt64 {
		reader = io.LimitReader(decoder, maxBytes+1)
	}
	decoded, errReadAll := io.ReadAll(reader)
	if errReadAll != nil {
		return nil, &InvalidCompressedBodyError{Encoding: "zstd", Err: errReadAll}
	}
	if maxBytes > 0 && int64(len(decoded)) > maxBytes {
		return nil, &http.MaxBytesError{Limit: maxBytes}
	}
	return decoded, nil
}
