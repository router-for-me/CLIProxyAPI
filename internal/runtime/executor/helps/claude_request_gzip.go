package helps

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// claudeGzipMinBytes matches the threshold Claude Code uses for its own gzip request bodies.
const claudeGzipMinBytes = 4096

// CompressClaudeRequest returns a gzip copy of req, or nil when compression is off or not eligible.
// Anthropic accepts only gzip; it answers zstd with 400 and br with 415.
func CompressClaudeRequest(req *http.Request, body []byte, cfg *config.Config) *http.Request {
	if cfg == nil || !cfg.Claude.UpstreamRequestCompression || !IsAnthropicUpstreamURL(req.URL) ||
		len(body) < claudeGzipMinBytes || req.Header.Get("Content-Encoding") != "" {
		return nil
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, errWrite := writer.Write(body); errWrite != nil || writer.Close() != nil {
		return nil
	}
	compressedReq := req.Clone(req.Context())
	compressedReq.ContentLength = int64(compressed.Len())
	compressedReq.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(compressed.Bytes())), nil }
	compressedReq.Body, _ = compressedReq.GetBody()
	compressedReq.Header.Set("Content-Encoding", "gzip")
	return compressedReq
}

// errReader replays a read error after the bytes buffered before it.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// ClaudeRejectedRequestEncoding reports whether resp rejects the request body encoding.
// A 400 qualifies only when its error mentions the encoding, so ordinary invalid
// requests are not uploaded twice; resp.Body stays readable for the caller.
func ClaudeRejectedRequestEncoding(resp *http.Response) bool {
	if resp.StatusCode == http.StatusUnsupportedMediaType {
		return true
	}
	if resp.StatusCode != http.StatusBadRequest {
		return false
	}
	// Read beneath the usage tracker so this probe does not commit TTFT for a response the retry may discard.
	body := &resp.Body
	if tracked, ok := resp.Body.(*usageTTFTReadCloser); ok {
		body = &tracked.ReadCloser
	}
	raw, errRead := io.ReadAll(*body)
	_ = (*body).Close()
	if errRead != nil {
		*body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), errReader{errRead}))
		return false
	}
	*body = io.NopCloser(bytes.NewReader(raw))
	decoded, errDecode := DecodeResponseBody(io.NopCloser(bytes.NewReader(raw)), resp.Header)
	if errDecode != nil {
		return false
	}
	defer func() {
		if errClose := decoded.Close(); errClose != nil {
			log.Errorf("claude request gzip: close decoded rejection body error: %v", errClose)
		}
	}()
	message, _ := io.ReadAll(decoded)
	message = bytes.ToLower(message)
	return bytes.Contains(message, []byte("content-encoding")) || bytes.Contains(message, []byte("request_body_encoding"))
}
