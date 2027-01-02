package codex

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type partialErrorReadCloser struct {
	chunks [][]byte
	err    error
	index  int
}

func (r *partialErrorReadCloser) Read(p []byte) (int, error) {
	if r.index < len(r.chunks) {
		n := copy(p, r.chunks[r.index])
		if n < len(r.chunks[r.index]) {
			r.chunks[r.index] = r.chunks[r.index][n:]
		} else {
			r.index++
		}
		return n, nil
	}
	return 0, r.err
}

func (r *partialErrorReadCloser) Close() error { return nil }

type storedRefreshFailureReceipt struct {
	Stage    string                    `json:"stage"`
	Rejected string                    `json:"rejected"`
	Failure  *RefreshFailureDiagnostic `json:"failure"`
}

func readStoredRefreshFailureReceipt(t *testing.T, authDir, clientID, grant string) (string, storedRefreshFailureReceipt) {
	t.Helper()
	key := refreshGrantKey(clientID, grant)
	receiptPath := filepath.Join(authDir, ".codex-refresh", key, "receipt")
	raw, errRead := os.ReadFile(receiptPath)
	if errRead != nil {
		t.Fatalf("read receipt %s: %v", receiptPath, errRead)
	}
	var parsed storedRefreshFailureReceipt
	if errUnmarshal := json.Unmarshal(raw, &parsed); errUnmarshal != nil {
		t.Fatalf("unmarshal receipt %q: %v", string(raw), errUnmarshal)
	}
	return receiptPath, parsed
}

func TestRefreshFailureReceiptPreservesPartialResponseAndCause(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)

	authDir := t.TempDir()
	const grant = "grant-partial-read-failure"
	const partialBody = `{"access_token":"partial-at-secret","refresh_token":"rotated-rt-recoverable"`
	readErr := io.ErrUnexpectedEOF

	var calls atomic.Int32
	auth := NewCodexAuth(&config.Config{AuthDir: authDir})
	auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		headers := http.Header{
			"Content-Type": []string{"application/json"},
			"X-Request-Id": []string{"req-partial-9377"},
			"Cf-Ray":       []string{"ray-9377-hkg"},
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     headers,
			Body: &partialErrorReadCloser{
				chunks: [][]byte{[]byte(partialBody[:28]), []byte(partialBody[28:])},
				err:    readErr,
			},
			Request: req,
		}, nil
	})

	before := time.Now().UTC().Add(-time.Second)
	_, errFirst := auth.RefreshTokens(context.Background(), grant)
	after := time.Now().UTC().Add(time.Second)

	var outcome *RefreshOutcomeUnknownError
	if !errors.As(errFirst, &outcome) || outcome.Stage != "response-read" {
		t.Fatalf("errFirst = %v, want RefreshOutcomeUnknownError(response-read)", errFirst)
	}
	if !errors.Is(errFirst, readErr) {
		t.Fatalf("errFirst does not unwrap %v: %v", readErr, errFirst)
	}
	// Public error text must stay brief and never leak raw body, headers, or tokens.
	if errMsg := errFirst.Error(); strings.Contains(errMsg, "partial-at-secret") || strings.Contains(errMsg, "rotated-rt-recoverable") || strings.Contains(errMsg, "req-partial-9377") || strings.Contains(errMsg, "unexpected EOF") {
		t.Fatalf("public error leaked sensitive or verbose details: %q", errMsg)
	}

	receiptPath, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
	if runtime.GOOS != "windows" {
		info, errStat := os.Stat(receiptPath)
		if errStat != nil {
			t.Fatalf("stat receipt: %v", errStat)
		}
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			t.Fatalf("receipt permissions = %o, want owner-only (0600)", mode)
		}
	}

	if rec.Stage != "response-read" {
		t.Fatalf("receipt stage = %q, want response-read", rec.Stage)
	}
	if rec.Failure == nil {
		t.Fatal("receipt missing failure diagnostic object")
	}
	occurredAt, errParseTime := time.Parse(time.RFC3339Nano, rec.Failure.OccurredAt)
	if errParseTime != nil || occurredAt.Before(before) || occurredAt.After(after) {
		t.Fatalf("occurred_at = %q (err=%v), want UTC timestamp within [%v, %v]", rec.Failure.OccurredAt, errParseTime, before, after)
	}
	if rec.Failure.GrantSHA256 != refreshGrantKey(ClientID, grant) {
		t.Fatalf("grant_sha256 = %q, want %q", rec.Failure.GrantSHA256, refreshGrantKey(ClientID, grant))
	}
	if rec.Failure.ClientID != ClientID {
		t.Fatalf("client_id = %q, want %q", rec.Failure.ClientID, ClientID)
	}
	if rec.Failure.Error != readErr.Error() {
		t.Fatalf("error = %q, want %q", rec.Failure.Error, readErr.Error())
	}
	if rec.Failure.StatusCode != http.StatusOK {
		t.Fatalf("status_code = %d, want 200", rec.Failure.StatusCode)
	}
	if rec.Failure.RequestID != "req-partial-9377" {
		t.Fatalf("request_id = %q, want req-partial-9377", rec.Failure.RequestID)
	}
	if got := rec.Failure.Headers.Get("Cf-Ray"); got != "ray-9377-hkg" {
		t.Fatalf("headers[Cf-Ray] = %q, want ray-9377-hkg", got)
	}
	if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(partialBody)) {
		t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(partialBody))
	}
	if rec.Failure.Body != partialBody {
		t.Fatalf("body = %q, want %q", rec.Failure.Body, partialBody)
	}
	if rec.Failure.BodyBase64 != "" || rec.Failure.BodyTruncated {
		t.Fatalf("unexpected base64=%q truncated=%v", rec.Failure.BodyBase64, rec.Failure.BodyTruncated)
	}

	// Anti-replay invariant must still block re-sending the grant on a fresh client.
	secondAuth := NewCodexAuth(&config.Config{AuthDir: authDir})
	secondAuth.httpClient.Transport = auth.httpClient.Transport
	_, errSecond := secondAuth.RefreshTokens(context.Background(), grant)
	if !errors.As(errSecond, &outcome) || outcome.Stage != "response-read" {
		t.Fatalf("second call error = %v, want cached response-read unknown outcome", errSecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("transport calls = %d, want 1 (must not replay unresolved grant)", calls.Load())
	}
}

func TestRefreshFailureReceiptCoversStatusDecodeTransportAndRejected(t *testing.T) {
	t.Run("response-status", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-status-502"
		const body = `{"error":"bad_gateway","detail":"upstream overloaded"}`
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     http.Header{"X-Request-Id": []string{"req-502"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		if !IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("errRefresh = %v, want unknown outcome", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Stage != "response-status" || rec.Failure == nil {
			t.Fatalf("unexpected receipt: %+v", rec)
		}
		if rec.Failure.StatusCode != http.StatusBadGateway || rec.Failure.Body != body || rec.Failure.RequestID != "req-502" {
			t.Fatalf("unexpected failure diagnostic: %+v", rec.Failure)
		}
		if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(body)) {
			t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(body))
		}
		if strings.Contains(rec.Failure.Error, "upstream overloaded") {
			t.Fatalf("status error duplicated body payload: %q", rec.Failure.Error)
		}
	})

	t.Run("response-decode", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-bad-json"
		const body = `{"access_token":"only-access-missing-refresh"}`
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		var outcome *RefreshOutcomeUnknownError
		if !errors.As(errRefresh, &outcome) || outcome.Stage != "response-decode" {
			t.Fatalf("errRefresh = %v, want response-decode", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Stage != "response-decode" || rec.Failure == nil {
			t.Fatalf("unexpected receipt: %+v", rec)
		}
		if rec.Failure.StatusCode != http.StatusOK || rec.Failure.Body != body || rec.Failure.Error == "" {
			t.Fatalf("unexpected decode diagnostic: %+v", rec.Failure)
		}
	})

	t.Run("transport", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-transport-reset"
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection reset by peer after send")
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		if !IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("errRefresh = %v, want unknown outcome", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Stage != "transport" || rec.Failure == nil {
			t.Fatalf("unexpected receipt: %+v", rec)
		}
		if !strings.Contains(rec.Failure.Error, "connection reset by peer after send") {
			t.Fatalf("error = %q, want transport cause", rec.Failure.Error)
		}
		if rec.Failure.StatusCode != 0 || rec.Failure.BytesReceived != nil {
			t.Fatalf("unexpected HTTP metadata on transport failure: %+v", rec.Failure)
		}
	})

	t.Run("rejected", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-reused-400"
		const body = `{"error":"invalid_grant","code":"refresh_token_reused"}`
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"X-Request-Id": []string{"req-reused"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		if errRefresh == nil || IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("errRefresh = %v, want non-retryable rejection", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Rejected != "refresh_token_reused" || rec.Failure == nil {
			t.Fatalf("unexpected rejected receipt: %+v", rec)
		}
		if rec.Failure.StatusCode != http.StatusBadRequest || rec.Failure.Body != body || rec.Failure.RequestID != "req-reused" {
			t.Fatalf("unexpected rejected diagnostic: %+v", rec.Failure)
		}
	})
}

func TestRefreshFailureReceiptBinaryAndTruncatedBody(t *testing.T) {
	t.Run("non-utf8-uses-base64", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-binary-partial"
		rawBytes := []byte{0x1f, 0x8b, 0x08, 0xff, 0xfe, '{', '"', 'a'}
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": []string{"gzip"}},
				Body:       &partialErrorReadCloser{chunks: [][]byte{rawBytes}, err: io.ErrUnexpectedEOF},
				Request:    req,
			}, nil
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		if !IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("errRefresh = %v, want unknown outcome", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Failure == nil || rec.Failure.Body != "" {
			t.Fatalf("expected base64 encoding for binary partial body, got %+v", rec.Failure)
		}
		decoded, errDec := base64.StdEncoding.DecodeString(rec.Failure.BodyBase64)
		if errDec != nil || !bytes.Equal(decoded, rawBytes) {
			t.Fatalf("decoded base64 = %x (err=%v), want %x", decoded, errDec, rawBytes)
		}
		if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(rawBytes)) {
			t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(rawBytes))
		}
	})

	t.Run("oversized-body-is-truncated-with-full-byte-count", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		authDir := t.TempDir()
		const grant = "grant-oversized-body"
		oversized := bytes.Repeat([]byte("a"), maxRefreshFailureDiagnosticBodyBytes+128)
		auth := NewCodexAuth(&config.Config{AuthDir: authDir})
		auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     make(http.Header),
				Body:       &partialErrorReadCloser{chunks: [][]byte{oversized}, err: io.ErrUnexpectedEOF},
				Request:    req,
			}, nil
		})

		_, errRefresh := auth.RefreshTokens(context.Background(), grant)
		if !IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("errRefresh = %v, want unknown outcome", errRefresh)
		}
		_, rec := readStoredRefreshFailureReceipt(t, authDir, ClientID, grant)
		if rec.Failure == nil || !rec.Failure.BodyTruncated {
			t.Fatalf("expected body_truncated=true, got %+v", rec.Failure)
		}
		if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(oversized)) {
			t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(oversized))
		}
		if len(rec.Failure.Body) != maxRefreshFailureDiagnosticBodyBytes {
			t.Fatalf("len(body) = %d, want %d", len(rec.Failure.Body), maxRefreshFailureDiagnosticBodyBytes)
		}
	})
}

func TestSIWCRefreshFailureReceiptPreservesPartialResponse(t *testing.T) {
	resetCodexRefreshGroupForTest()
	siwcRefreshGroup.Clear()
	t.Cleanup(func() {
		resetCodexRefreshGroupForTest()
		siwcRefreshGroup.Clear()
	})

	authDir := t.TempDir()
	const clientID = "oaiapp_siwc_diag"
	const grant = "siwc-grant-partial-read"
	const partialBody = `{"access_token":"siwc-at","refresh_token":"siwc-rt-rotated"`

	var calls atomic.Int32
	auth := NewCodexAuth(&config.Config{AuthDir: authDir})
	auth.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-Request-Id": []string{"req-siwc-9377"}},
			Body:       &partialErrorReadCloser{chunks: [][]byte{[]byte(partialBody)}, err: io.ErrUnexpectedEOF},
			Request:    req,
		}, nil
	})

	_, errFirst := auth.RefreshSIWCTokens(context.Background(), grant, clientID, "device-1")
	if !IsRefreshOutcomeUnknown(errFirst) {
		t.Fatalf("errFirst = %v, want RefreshOutcomeUnknownError", errFirst)
	}
	if strings.Contains(errFirst.Error(), "siwc-rt-rotated") {
		t.Fatalf("SIWC error leaked partial response token: %q", errFirst.Error())
	}

	_, rec := readStoredRefreshFailureReceipt(t, authDir, clientID, grant)
	if rec.Stage != "response-read" || rec.Failure == nil {
		t.Fatalf("unexpected SIWC receipt: %+v", rec)
	}
	if rec.Failure.ClientID != clientID || rec.Failure.GrantSHA256 != refreshGrantKey(clientID, grant) {
		t.Fatalf("unexpected SIWC correlation fields: %+v", rec.Failure)
	}
	if rec.Failure.Body != partialBody || rec.Failure.RequestID != "req-siwc-9377" || rec.Failure.StatusCode != http.StatusOK {
		t.Fatalf("unexpected SIWC failure diagnostic: %+v", rec.Failure)
	}
	if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(partialBody)) {
		t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(partialBody))
	}

	// Verify anti-replay stays intact on SIWC.
	_, errSecond := auth.RefreshSIWCTokens(context.Background(), grant, clientID, "device-1")
	if !IsRefreshOutcomeUnknown(errSecond) || calls.Load() != 1 {
		t.Fatalf("SIWC unresolved grant replayed: calls=%d, err=%v", calls.Load(), errSecond)
	}
}
