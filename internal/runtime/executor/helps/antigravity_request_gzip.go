package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

// AntigravityGzipTransport compresses replayable generation requests only. The original
// request is never mutated, so a 415 can replay exactly the original payload and headers.
type AntigravityGzipTransport struct {
	Base     http.RoundTripper
	MinBytes int
}

// UnwrapRoundTripper exposes the wrapped transport for cloning.
func (rt AntigravityGzipTransport) UnwrapRoundTripper() http.RoundTripper {
	return rt.Base
}

// CloneWithRoundTripper returns a copy using next as its base transport.
func (rt AntigravityGzipTransport) CloneWithRoundTripper(next http.RoundTripper) http.RoundTripper {
	rt.Base = next
	return rt
}

func (rt AntigravityGzipTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.Base
	if base == nil {
		base = http.DefaultTransport
	}
	const maxBytes = 128 << 20
	path := req.URL.Path
	if rt.MinBytes < 0 || req.Method != http.MethodPost || !(strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent")) || req.Header.Get("Content-Encoding") != "" || req.GetBody == nil || req.ContentLength <= 0 || req.ContentLength > maxBytes || req.ContentLength < int64(rt.MinBytes) {
		return base.RoundTrip(req)
	}
	reader, err := req.GetBody()
	if err != nil {
		return base.RoundTrip(req)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	n, errCopy := io.Copy(zw, io.LimitReader(reader, maxBytes+1))
	errClose := zw.Close()
	errBodyClose := reader.Close()
	if errCopy != nil || errClose != nil || errBodyClose != nil || n != req.ContentLength || int64(buf.Len())*16 > n*15 {
		return base.RoundTrip(req)
	}
	compressed := req.Clone(req.Context())
	compressed.Header.Set("Content-Encoding", "gzip")
	compressed.Header.Del("Content-Length")
	compressed.ContentLength = int64(buf.Len())
	compressed.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil }
	compressed.Body, _ = compressed.GetBody()
	resp, err := base.RoundTrip(compressed)
	if err == nil && resp.StatusCode == http.StatusUnsupportedMediaType && req.Context().Err() == nil {
		_ = resp.Body.Close()
		return base.RoundTrip(req)
	}
	_ = req.Body.Close()
	return resp, err
}
