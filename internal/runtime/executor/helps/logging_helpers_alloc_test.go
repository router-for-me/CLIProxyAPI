package helps

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestBuildDeferredAPIRequestCallbackSingleAllocation(t *testing.T) {
	body := bytes.Repeat([]byte("D"), 4<<20)
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	info := UpstreamRequestLog{
		URL:       "https://api.openai.com/v1/responses",
		Method:    http.MethodPost,
		Headers:   http.Header{"Authorization": {"Bearer sk-secret-value-1234567890"}, "Content-Type": {"application/json"}},
		Provider:  "codex",
		AuthID:    "auth-1",
		AuthType:  "api_key",
		AuthValue: "sk-secret-value-1234567890",
	}

	cb := buildDeferredAPIRequestCallback(info, 1, ts, body, false, true)
	got := cb()
	gotStr := string(got[:512])
	if !strings.Contains(gotStr, "=== API REQUEST 1 ===\n") {
		t.Fatalf("missing request header: %q", gotStr)
	}
	if strings.Contains(gotStr, "sk-secret-value-1234567890") {
		t.Fatalf("authorization secret leaked in deferred request header: %q", gotStr)
	}
	tail := string(got[len(got)-128:])
	if !strings.Contains(tail, "[API REQUEST BODY TRUNCATED: captured first 4194304 bytes]\n\n") {
		t.Fatalf("missing truncation marker in tail: %q", tail)
	}

	emptyCB := buildDeferredAPIRequestCallback(info, 2, ts, nil, true, false)
	if !strings.Contains(string(emptyCB()), "\nBody:\n<empty>\n\n") {
		t.Fatalf("unexpected empty body rendering: %q", string(emptyCB()))
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out := cb()
			if len(out) <= len(body) {
				b.Fatalf("unexpected rendered len=%d", len(out))
			}
		}
	})
	if res.AllocedBytesPerOp() > 5<<20 {
		t.Fatalf("buildDeferredAPIRequestCallback allocated %d B/op for 4 MiB body, want <= %d", res.AllocedBytesPerOp(), 5<<20)
	}
}

var benchmarkDeferredAPIRequestSink []byte

func BenchmarkBuildDeferredAPIRequestCallback_8MiB(b *testing.B) {
	body := bytes.Repeat([]byte("D"), 8<<20)
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	info := UpstreamRequestLog{
		URL:      "https://api.openai.com/v1/responses",
		Method:   http.MethodPost,
		Headers:  http.Header{"Authorization": {"Bearer sk-secret-value-1234567890"}, "Content-Type": {"application/json"}},
		Provider: "codex",
	}
	cb := buildDeferredAPIRequestCallback(info, 1, ts, body, false, false)

	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := cb()
		if len(out) <= len(body) {
			b.Fatalf("unexpected rendered len=%d", len(out))
		}
		benchmarkDeferredAPIRequestSink = out
	}
}
