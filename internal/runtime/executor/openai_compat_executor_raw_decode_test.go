package executor

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func gzipBytesForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A decoder chain bounds only the final plaintext. Padding the middle layer with empty gzip
// members, which the next layer decodes away, hides a large intermediate behind a tiny request.
func TestOpenAICompatDecodeRawBodyBoundsEveryLayer(t *testing.T) {
	plain := []byte(`{"model":"m"}`)
	var middle bytes.Buffer
	middle.Write(gzipBytesForTest(t, plain))
	empty := gzipBytesForTest(t, nil)
	for middle.Len() < 256<<10 {
		middle.Write(empty)
	}
	outer := gzipBytesForTest(t, middle.Bytes())

	if _, err := openAICompatDecodeRawBody(outer, "gzip, gzip", 64<<10); !errors.Is(err, errRawBodyTooLarge) {
		t.Fatalf("err = %v, want errRawBodyTooLarge: the middle layer holds %d bytes against a 64 KiB limit", err, middle.Len())
	}
	out, err := openAICompatDecodeRawBody(outer, "gzip, gzip", int64(middle.Len()))
	if err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("decode with a limit that fits every layer: out = %q, err = %v", out, err)
	}
}

func TestOpenAICompatRawPath_HonoursConfiguredRequestBodyLimit(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)
	exec.cfg.MaxRequestBodyBytes = 1 << 20

	var payload bytes.Buffer
	payload.WriteString(`{"model":"client-alias","input":"`)
	payload.Write(bytes.Repeat([]byte("a"), 2<<20))
	payload.WriteString(`"}`)
	compressed := gzipBytesForTest(t, payload.Bytes())
	if int64(len(compressed)) >= exec.cfg.MaxRequestBodyBytes {
		t.Fatalf("the test body must pass the wire limit: %d bytes", len(compressed))
	}

	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"gzip"},
	}
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: compressed,
	}, opts)
	var authErr *cliproxyauth.Error
	if !errors.As(err, &authErr) || authErr.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("error = %v, want a 413 for a body that decodes past max-request-body-bytes", err)
	}
	if !authErr.IsRequestScoped() || capture.hits != 0 {
		t.Fatalf("oversized decoded payload must be request-scoped and never reach upstream (hits = %d)", capture.hits)
	}
}

func TestOpenAICompatRawPath_OversizedDecodedOriginalIs413(t *testing.T) {
	status := http.StatusOK
	respond := `{}`
	server, capture := newRawPathServer(t, &status, &respond)
	exec, auth := newRawPathExecutor(server.URL)
	exec.cfg.MaxRequestBodyBytes = 1 << 20

	small := gzipBytesForTest(t, []byte(`{"model":"client-alias","input":"x"}`))
	var big bytes.Buffer
	big.WriteString(`{"model":"client-alias","input":"`)
	big.Write(bytes.Repeat([]byte("a"), 2<<20))
	big.WriteString(`"}`)
	opts := rawPathOpts("/embeddings")
	opts.Headers = http.Header{
		"Content-Type":     []string{"application/json"},
		"Content-Encoding": []string{"gzip"},
	}
	opts.OriginalRequest = gzipBytesForTest(t, big.Bytes())
	_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "upstream-model",
		Payload: small,
	}, opts)
	var authErr *cliproxyauth.Error
	if !errors.As(err, &authErr) || authErr.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("error = %v, want a 413 for an original-body snapshot that decodes past max-request-body-bytes", err)
	}
	if !authErr.IsRequestScoped() || capture.hits != 0 {
		t.Fatalf("oversized original body must be request-scoped and never reach upstream (hits = %d)", capture.hits)
	}
}
