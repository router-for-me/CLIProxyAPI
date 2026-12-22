package logging

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestResponseSectionLayout(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		headers     map[string][]string
		body        string
		diagnostics []string
		want        string
	}{
		{
			name:        "local error",
			status:      http.StatusBadGateway,
			headers:     map[string][]string{"Content-Type": {"application/json; charset=utf-8"}},
			body:        `{"error":"Failed to read Codex search response"}`,
			diagnostics: []string{"unexpected EOF"},
			want: "=== RESPONSE ===\nStatus: 502\nError: unexpected EOF\n\n" +
				"Headers:\nContent-Type: application/json; charset=utf-8\n\n" +
				"Body:\n{\"error\":\"Failed to read Codex search response\"}\n",
		},
		{
			name:   "successful response without headers",
			status: http.StatusOK,
			body:   `{"ok":true}`,
			want:   "=== RESPONSE ===\nStatus: 200\n\nHeaders:\n<none>\n\nBody:\n{\"ok\":true}\n",
		},
		{
			name:    "body leading newline is preserved",
			status:  http.StatusOK,
			headers: map[string][]string{"Content-Type": {"text/event-stream"}},
			body:    "\r\ndata: [DONE]\n\n",
			want:    "=== RESPONSE ===\nStatus: 200\n\nHeaders:\nContent-Type: text/event-stream\n\nBody:\n\r\ndata: [DONE]\n\n\n",
		},
		{
			name:   "empty response",
			status: http.StatusNoContent,
			want:   "=== RESPONSE ===\nStatus: 204\n\nHeaders:\n<none>\n\nBody:\n\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			if errWrite := writeResponseSection(&output, tt.status, true, tt.headers, strings.NewReader(tt.body), nil, true, tt.diagnostics); errWrite != nil {
				t.Fatal(errWrite)
			}
			if got := output.String(); got != tt.want {
				t.Fatalf("response layout = %q, want %q", got, tt.want)
			}

			var entries []*interfaces.ErrorMessage
			for _, diagnostic := range tt.diagnostics {
				entries = append(entries, &interfaces.ErrorMessage{Error: responseDiagnostic(diagnostic)})
			}
			logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
			formatted := logger.formatLogContent("/v1/responses", http.MethodPost, nil, nil, nil, nil, nil, nil, []byte(tt.body), tt.status, tt.headers, entries)
			_, section, found := strings.Cut(formatted, "=== RESPONSE ===\n")
			if !found || "=== RESPONSE ===\n"+section != tt.want {
				t.Fatalf("buffered response layout = %q, want %q", section, tt.want)
			}
		})
	}
}

func TestLogHeadersRenderedInDeterministicOrder(t *testing.T) {
	const rawAuth = "Bearer super-secret-client-token"
	maskedAuth := util.MaskSensitiveHeaderValue("Authorization", rawAuth)
	if maskedAuth == rawAuth {
		t.Fatalf("expected Authorization header value to be masked, got %q", maskedAuth)
	}

	reqHeaders := map[string][]string{
		"Z-Header":      {"z-val"},
		"Content-Type":  {"application/json"},
		"Authorization": {rawAuth},
		"X-Custom":      {"first", "second"},
		"Accept":        {"application/json"},
		"X-Trace-Id":    {"trace-123"},
	}
	respHeaders := map[string][]string{
		"Z-Resp":        {"z-resp"},
		"Content-Type":  {"application/json"},
		"Set-Cookie":    {"a=1", "b=2"},
		"Cache-Control": {"no-store"},
		"X-Request-Id":  {"req-123"},
		"Age":           {"0"},
	}

	wantReqHeadersBlock := "=== HEADERS ===\n" +
		"Accept: application/json\n" +
		"Authorization: " + maskedAuth + "\n" +
		"Content-Type: application/json\n" +
		"X-Custom: first\n" +
		"X-Custom: second\n" +
		"X-Trace-Id: trace-123\n" +
		"Z-Header: z-val\n"

	wantRespHeadersBlock := "\nHeaders:\n" +
		"Age: 0\n" +
		"Cache-Control: no-store\n" +
		"Content-Type: application/json\n" +
		"Set-Cookie: a=1\n" +
		"Set-Cookie: b=2\n" +
		"X-Request-Id: req-123\n" +
		"Z-Resp: z-resp\n"

	ts := time.Date(2026, 12, 21, 5, 37, 14, 0, time.UTC)
	logger := NewFileRequestLogger(true, t.TempDir(), "", 0)

	for i := 0; i < 20; i++ {
		var reqOut bytes.Buffer
		if errWrite := writeRequestInfoWithBodyWriter(&reqOut, "/v1/responses", http.MethodPost, reqHeaders, []byte("{}"), "", nil, ts, "http", "http", true); errWrite != nil {
			t.Fatalf("iteration %d: writeRequestInfoWithBodyWriter: %v", i, errWrite)
		}
		if !strings.Contains(reqOut.String(), wantReqHeadersBlock) {
			t.Fatalf("iteration %d: writeRequestInfoWithBodyWriter header order mismatch:\ngot:\n%s\nwant substring:\n%s", i, reqOut.String(), wantReqHeadersBlock)
		}

		var respOut bytes.Buffer
		if errWrite := writeResponseSection(&respOut, http.StatusBadRequest, true, respHeaders, strings.NewReader("{}"), nil, true, nil); errWrite != nil {
			t.Fatalf("iteration %d: writeResponseSection: %v", i, errWrite)
		}
		if !strings.Contains(respOut.String(), wantRespHeadersBlock) {
			t.Fatalf("iteration %d: writeResponseSection header order mismatch:\ngot:\n%s\nwant substring:\n%s", i, respOut.String(), wantRespHeadersBlock)
		}

		formattedReq := logger.formatRequestInfo("/v1/responses", http.MethodPost, reqHeaders, []byte("{}"), "http", "http", true)
		if !strings.Contains(formattedReq, wantReqHeadersBlock) {
			t.Fatalf("iteration %d: formatRequestInfo header order mismatch:\ngot:\n%s\nwant substring:\n%s", i, formattedReq, wantReqHeadersBlock)
		}

		formattedLog := logger.formatLogContent("/v1/responses", http.MethodPost, reqHeaders, []byte("{}"), nil, nil, nil, nil, []byte("{}"), http.StatusBadRequest, respHeaders, nil)
		if !strings.Contains(formattedLog, wantReqHeadersBlock) {
			t.Fatalf("iteration %d: formatLogContent request header order mismatch:\ngot:\n%s\nwant substring:\n%s", i, formattedLog, wantReqHeadersBlock)
		}
		if !strings.Contains(formattedLog, wantRespHeadersBlock) {
			t.Fatalf("iteration %d: formatLogContent response header order mismatch:\ngot:\n%s\nwant substring:\n%s", i, formattedLog, wantRespHeadersBlock)
		}
	}
}
