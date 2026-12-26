package logging

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRequestInfoHeaderOrderIsDeterministic(t *testing.T) {
	headers := map[string][]string{
		"X-Zeta":       {"last"},
		"Accept":       {"*/*"},
		"Content-Type": {"application/json"},
		"X-Alpha":      {"first"},
	}
	want := "=== HEADERS ===\nAccept: */*\nContent-Type: application/json\nX-Alpha: first\nX-Zeta: last\n"
	logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
	for i := 0; i < 20; i++ {
		var out bytes.Buffer
		if errWrite := writeRequestInfoWithBody(&out, "/v1/responses", http.MethodPost, headers, nil, "", time.Time{}, "", "", false); errWrite != nil {
			t.Fatal(errWrite)
		}
		if got := out.String(); !strings.Contains(got, want) {
			t.Fatalf("streaming request headers = %q, want sorted block %q", got, want)
		}
		formatted := logger.formatRequestInfo("/v1/responses", http.MethodPost, headers, nil, "", "", false)
		if !strings.Contains(formatted, want) {
			t.Fatalf("buffered request headers = %q, want sorted block %q", formatted, want)
		}
	}
}

func TestResponseHeaderOrderIsDeterministic(t *testing.T) {
	headers := map[string][]string{
		"X-Zeta":       {"last"},
		"Content-Type": {"application/json"},
		"X-Alpha":      {"first"},
	}
	want := "Headers:\nContent-Type: application/json\nX-Alpha: first\nX-Zeta: last\n"
	logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
	for i := 0; i < 20; i++ {
		var out bytes.Buffer
		if errWrite := writeResponseSection(&out, http.StatusOK, true, headers, strings.NewReader(""), nil, true, nil); errWrite != nil {
			t.Fatal(errWrite)
		}
		if got := out.String(); !strings.Contains(got, want) {
			t.Fatalf("streaming response headers = %q, want sorted block %q", got, want)
		}
		formatted := logger.formatLogContent("/v1/responses", http.MethodPost, nil, nil, nil, nil, nil, nil, []byte(""), http.StatusOK, headers, nil)
		if !strings.Contains(formatted, want) {
			t.Fatalf("buffered response headers = %q, want sorted block %q", formatted, want)
		}
	}
}
