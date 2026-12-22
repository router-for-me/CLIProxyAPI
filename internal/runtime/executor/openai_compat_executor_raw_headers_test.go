package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type rawHeaderCapture struct {
	mu       sync.Mutex
	encoding []string
	keep     []string
	bodies   [][]byte
}

func (c *rawHeaderCapture) snapshot() ([]string, []string, [][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.encoding...), append([]string(nil), c.keep...), append([][]byte(nil), c.bodies...)
}

// The raw path decodes the request body before it reaches the provider. A provider header that
// echoes the client's Content-Encoding must not put the consumed encoding back on the plaintext
// body, and the client header map must stay intact because a retry decodes the same payload again.
func TestOpenAICompatRawPath_ConsumedEncodingIsNotResolvedBackIntoCustomHeaders(t *testing.T) {
	for _, tc := range []struct{ name, headerKey string }{
		{name: "canonical key", headerKey: "Content-Encoding"},
		{name: "lowercase key", headerKey: "content-encoding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &rawHeaderCapture{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := make([]byte, 0, 1024)
				buf := make([]byte, 4096)
				for {
					n, err := r.Body.Read(buf)
					body = append(body, buf[:n]...)
					if err != nil {
						break
					}
				}
				capture.mu.Lock()
				capture.encoding = append(capture.encoding, r.Header.Values("Content-Encoding")...)
				capture.keep = append(capture.keep, r.Header.Values("X-Keep")...)
				capture.bodies = append(capture.bodies, body)
				capture.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()

			exec, auth := newRawPathExecutor(server.URL)
			auth.Attributes["header:Content-Encoding"] = "$Content-Encoding"
			auth.Attributes["header:X-Keep"] = "$X-Keep"

			opts := rawPathOpts("/embeddings")
			opts.Headers = http.Header{
				"Content-Type": []string{"application/json"},
				tc.headerKey:   []string{"gzip"},
				"X-Keep":       []string{"yes"},
			}
			req := cliproxyexecutor.Request{Model: "upstream-model", Payload: gzipBytesForTest(t, []byte(`{"model":"client-alias","input":"x"}`))}

			// A retry with another credential runs the same request and options again.
			for attempt := 1; attempt <= 2; attempt++ {
				if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
					t.Fatalf("attempt %d: Execute error: %v", attempt, err)
				}
				encoding, keep, bodies := capture.snapshot()
				if len(encoding) != 0 {
					t.Fatalf("attempt %d: upstream Content-Encoding = %q, want none on a decoded body", attempt, encoding)
				}
				if len(keep) != attempt || keep[attempt-1] != "yes" {
					t.Fatalf("attempt %d: upstream X-Keep = %q, want the resolved client header on every attempt", attempt, keep)
				}
				if len(bodies) != attempt || !strings.Contains(string(bodies[attempt-1]), "upstream-model") {
					t.Fatalf("attempt %d: the body was not decoded and rewritten: %q", attempt, bodies)
				}
			}
			// The caller's map is shared with a retry and must stay as it was (the key case varies per subtest).
			if got := openAICompatContentEncoding(opts.Headers); got != "gzip" {
				t.Fatalf("the caller's header map was modified: Content-Encoding = %q, want gzip", got)
			}
		})
	}
}
