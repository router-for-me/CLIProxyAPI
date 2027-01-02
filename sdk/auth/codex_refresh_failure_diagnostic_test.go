package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type sdkPartialErrorBody struct {
	chunks [][]byte
	err    error
	index  int
}

func (r *sdkPartialErrorBody) Read(p []byte) (int, error) {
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

func (r *sdkPartialErrorBody) Close() error { return nil }

type recordingCodexRefreshJournal struct {
	base CodexRefreshJournal

	mu        sync.Mutex
	completed map[string][]byte
}

func newRecordingCodexRefreshJournal(t *testing.T, authRecord *coreauth.Auth) *recordingCodexRefreshJournal {
	t.Helper()
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	base, errJournal := store.RefreshJournalFor(authRecord)
	if errJournal != nil {
		t.Fatalf("RefreshJournalFor: %v", errJournal)
	}
	return &recordingCodexRefreshJournal{
		base:      base,
		completed: make(map[string][]byte),
	}
}

func (j *recordingCodexRefreshJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	return j.base.RefreshClaim(ctx, key)
}

func (j *recordingCodexRefreshJournal) RefreshRead(ctx context.Context, key string) ([]byte, error) {
	return j.base.RefreshRead(ctx, key)
}

func (j *recordingCodexRefreshJournal) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	if errComplete := j.base.RefreshComplete(ctx, key, receipt); errComplete != nil {
		return errComplete
	}
	j.mu.Lock()
	j.completed[key] = append([]byte(nil), receipt...)
	j.mu.Unlock()
	return nil
}

func (j *recordingCodexRefreshJournal) RefreshRelease(ctx context.Context, key string) error {
	return j.base.RefreshRelease(ctx, key)
}

type sdkFailureReceipt struct {
	Stage    string                         `json:"stage"`
	Rejected string                         `json:"rejected"`
	Failure  *CodexRefreshFailureDiagnostic `json:"failure"`
}

func sdkGrantKey(clientID, refreshToken string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(clientID+"\x00"+refreshToken)))
}

func readSDKFailureReceipt(t *testing.T, journal CodexRefreshJournal, key string) sdkFailureReceipt {
	t.Helper()
	raw, errRead := journal.RefreshRead(t.Context(), key)
	if errRead != nil {
		t.Fatalf("RefreshRead(%s): %v", key, errRead)
	}
	if len(raw) == 0 {
		t.Fatalf("RefreshRead(%s) returned empty receipt", key)
	}
	var parsed sdkFailureReceipt
	if errUnmarshal := json.Unmarshal(raw, &parsed); errUnmarshal != nil {
		t.Fatalf("unmarshal receipt %q: %v", string(raw), errUnmarshal)
	}
	return parsed
}

func TestRefreshCodexOuterFailureReceiptThroughSDK(t *testing.T) {
	t.Run("partial-response-read", func(t *testing.T) {
		const grant = "sdk-outer-partial-read-grant-9377"
		const partialBody = `{"access_token":"sdk-outer-at-secret","refresh_token":"sdk-outer-rt-rotated"`
		readErr := io.ErrUnexpectedEOF

		authRecord := &coreauth.Auth{
			ID:       "codex-sdk-outer.json",
			Provider: "codex",
			Metadata: map[string]any{
				"type":          "codex",
				"refresh_token": grant,
			},
		}
		journal := newRecordingCodexRefreshJournal(t, authRecord)
		ctx := WithCodexRefreshJournal(t.Context(), journal)

		var calls atomic.Int32
		transport := stubRoundTripper(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
					"X-Request-Id": []string{"req-sdk-outer-9377"},
					"Cf-Ray":       []string{"ray-sdk-outer"},
				},
				Body: &sdkPartialErrorBody{
					chunks: [][]byte{[]byte(partialBody[:24]), []byte(partialBody[24:])},
					err:    readErr,
				},
				Request: req,
			}, nil
		})

		before := time.Now().UTC().Add(-time.Second)
		svc := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
		refreshed, errFirst := RefreshCodexOuter(ctx, svc, authRecord, grant)
		after := time.Now().UTC().Add(time.Second)

		if refreshed {
			t.Fatal("RefreshCodexOuter returned refreshed=true on partial response read failure")
		}
		var outcome *CodexRefreshOutcomeUnknown
		if !errors.As(errFirst, &outcome) || outcome.Stage != "response-read" {
			t.Fatalf("errFirst = %v, want CodexRefreshOutcomeUnknown(response-read)", errFirst)
		}
		if !errors.Is(errFirst, readErr) {
			t.Fatalf("errFirst does not unwrap %v: %v", readErr, errFirst)
		}
		if msg := errFirst.Error(); strings.Contains(msg, "sdk-outer-at-secret") || strings.Contains(msg, "sdk-outer-rt-rotated") || strings.Contains(msg, "req-sdk-outer-9377") || strings.Contains(msg, "unexpected EOF") {
			t.Fatalf("sanitized SDK error leaked details: %q", msg)
		}
		if calls.Load() != 1 {
			t.Fatalf("first RefreshCodexOuter transport calls = %d, want 1", calls.Load())
		}

		key := sdkGrantKey(CodexClientID, grant)
		rec := readSDKFailureReceipt(t, journal, key)
		if rec.Stage != "response-read" || rec.Failure == nil {
			t.Fatalf("receipt = %+v, want stage=response-read with failure diagnostic", rec)
		}
		occurredAt, errParse := time.Parse(time.RFC3339Nano, rec.Failure.OccurredAt)
		if errParse != nil || occurredAt.Before(before) || occurredAt.After(after) {
			t.Fatalf("occurred_at = %q (err=%v), want UTC timestamp within [%v, %v]", rec.Failure.OccurredAt, errParse, before, after)
		}
		if rec.Failure.GrantSHA256 != key || rec.Failure.ClientID != CodexClientID {
			t.Fatalf("correlation fields = (grant=%q client=%q), want (%q, %q)", rec.Failure.GrantSHA256, rec.Failure.ClientID, key, CodexClientID)
		}
		if rec.Failure.Error != readErr.Error() || rec.Failure.StatusCode != http.StatusOK || rec.Failure.RequestID != "req-sdk-outer-9377" {
			t.Fatalf("failure metadata = %+v", rec.Failure)
		}
		if got := rec.Failure.Headers.Get("Cf-Ray"); got != "ray-sdk-outer" {
			t.Fatalf("headers[Cf-Ray] = %q, want ray-sdk-outer", got)
		}
		if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(partialBody)) {
			t.Fatalf("bytes_received = %v, want %d", rec.Failure.BytesReceived, len(partialBody))
		}
		if rec.Failure.Body != partialBody {
			t.Fatalf("body = %q, want %q", rec.Failure.Body, partialBody)
		}

		// Anti-replay through a fresh SDK client bound to the same supplied journal.
		secondClient := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
		refreshedSecond, errSecond := RefreshCodexOuter(ctx, secondClient, authRecord, grant)
		if refreshedSecond {
			t.Fatal("second RefreshCodexOuter returned refreshed=true for unresolved grant")
		}
		if !errors.As(errSecond, &outcome) || outcome.Stage != "response-read" {
			t.Fatalf("errSecond = %v, want cached CodexRefreshOutcomeUnknown(response-read)", errSecond)
		}
		if calls.Load() != 1 {
			t.Fatalf("unresolved grant replayed through SDK: calls = %d, want 1", calls.Load())
		}
	})

	t.Run("rejected-400", func(t *testing.T) {
		const grant = "sdk-outer-rejected-grant-9377"
		const body = `{"error":"invalid_grant","code":"refresh_token_reused"}`

		authRecord := &coreauth.Auth{
			ID:       "codex-sdk-outer-rejected.json",
			Provider: "codex",
			Metadata: map[string]any{
				"type":          "codex",
				"refresh_token": grant,
			},
		}
		journal := newRecordingCodexRefreshJournal(t, authRecord)
		ctx := WithCodexRefreshJournal(t.Context(), journal)

		var calls atomic.Int32
		transport := stubRoundTripper(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"X-Request-Id": []string{"req-sdk-rejected-9377"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})

		svc := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
		refreshed, errFirst := RefreshCodexOuter(ctx, svc, authRecord, grant)
		if refreshed || errFirst == nil {
			t.Fatalf("RefreshCodexOuter() = (%t, %v), want (false, error)", refreshed, errFirst)
		}
		key := sdkGrantKey(CodexClientID, grant)
		rec := readSDKFailureReceipt(t, journal, key)
		if rec.Rejected != "refresh_token_reused" || rec.Failure == nil {
			t.Fatalf("rejected receipt = %+v, want rejected=refresh_token_reused with failure", rec)
		}
		if rec.Failure.StatusCode != http.StatusBadRequest || rec.Failure.Body != body || rec.Failure.RequestID != "req-sdk-rejected-9377" {
			t.Fatalf("rejected diagnostic = %+v", rec.Failure)
		}

		// Anti-replay for rejected grant via fresh SDK client.
		secondClient := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
		refreshedSecond, errSecond := RefreshCodexOuter(ctx, secondClient, authRecord, grant)
		if refreshedSecond || errSecond == nil || !strings.Contains(errSecond.Error(), "refresh_token_reused") {
			t.Fatalf("second RefreshCodexOuter() = (%t, %v), want cached rejection", refreshedSecond, errSecond)
		}
		if calls.Load() != 1 {
			t.Fatalf("rejected grant replayed through SDK: calls = %d, want 1", calls.Load())
		}
	})
}

func TestRefreshCodexSIWCFailureReceiptThroughSDK(t *testing.T) {
	const clientID = "oaiapp_sdk_siwc_9377"
	const grant = "sdk-siwc-partial-read-grant-9377"
	const partialBody = `{"access_token":"sdk-siwc-at-secret","refresh_token":"sdk-siwc-rt-rotated"`
	readErr := io.ErrUnexpectedEOF

	authRecord := &coreauth.Auth{
		ID:       "codex-sdk-siwc.json",
		Provider: "codex",
	}
	journal := newRecordingCodexRefreshJournal(t, authRecord)
	ctx := WithCodexRefreshJournal(t.Context(), journal)

	var calls atomic.Int32
	transport := stubRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"application/json"},
				"X-Request-Id": []string{"req-sdk-siwc-9377"},
			},
			Body: &sdkPartialErrorBody{
				chunks: [][]byte{[]byte(partialBody)},
				err:    readErr,
			},
			Request: req,
		}, nil
	})

	fields := map[string]any{
		"refresh_token": grant,
		"client_id":     clientID,
		"device_id":     "device-sdk-9377",
	}

	svc := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
	updated, errFirst := RefreshCodexSIWC(ctx, svc, fields)
	if updated != nil {
		t.Fatalf("RefreshCodexSIWC returned non-nil fields on failure: %#v", updated)
	}
	var outcome *CodexRefreshOutcomeUnknown
	if !errors.As(errFirst, &outcome) || outcome.Stage != "response-read" {
		t.Fatalf("errFirst = %v, want CodexRefreshOutcomeUnknown(response-read)", errFirst)
	}
	if !errors.Is(errFirst, readErr) {
		t.Fatalf("errFirst does not unwrap %v: %v", readErr, errFirst)
	}
	if msg := errFirst.Error(); strings.Contains(msg, "sdk-siwc-at-secret") || strings.Contains(msg, "sdk-siwc-rt-rotated") || strings.Contains(msg, "req-sdk-siwc-9377") || strings.Contains(msg, "unexpected EOF") {
		t.Fatalf("sanitized SIWC SDK error leaked details: %q", msg)
	}
	if calls.Load() != 1 {
		t.Fatalf("first RefreshCodexSIWC transport calls = %d, want 1", calls.Load())
	}

	key := sdkGrantKey(clientID, grant)
	rec := readSDKFailureReceipt(t, journal, key)
	if rec.Stage != "response-read" || rec.Failure == nil {
		t.Fatalf("SIWC receipt = %+v, want stage=response-read with failure diagnostic", rec)
	}
	if rec.Failure.GrantSHA256 != key || rec.Failure.ClientID != clientID {
		t.Fatalf("SIWC correlation fields = (grant=%q client=%q), want (%q, %q)", rec.Failure.GrantSHA256, rec.Failure.ClientID, key, clientID)
	}
	if rec.Failure.StatusCode != http.StatusOK || rec.Failure.RequestID != "req-sdk-siwc-9377" || rec.Failure.Body != partialBody {
		t.Fatalf("SIWC failure diagnostic = %+v", rec.Failure)
	}
	if rec.Failure.BytesReceived == nil || *rec.Failure.BytesReceived != int64(len(partialBody)) {
		t.Fatalf("SIWC bytes_received = %v, want %d", rec.Failure.BytesReceived, len(partialBody))
	}

	// Anti-replay through a fresh SDK client bound to the same supplied journal.
	secondClient := NewCodexGrantClient(nil, "", &http.Client{Transport: transport})
	updatedSecond, errSecond := RefreshCodexSIWC(ctx, secondClient, fields)
	if updatedSecond != nil {
		t.Fatalf("second RefreshCodexSIWC returned non-nil fields: %#v", updatedSecond)
	}
	if !errors.As(errSecond, &outcome) || outcome.Stage != "response-read" {
		t.Fatalf("errSecond = %v, want cached CodexRefreshOutcomeUnknown(response-read)", errSecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("unresolved SIWC grant replayed through SDK: calls = %d, want 1", calls.Load())
	}
}
