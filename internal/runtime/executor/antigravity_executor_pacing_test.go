package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type pacingFixture struct {
	exec   *AntigravityExecutor
	cfg    *config.Config
	tokens atomic.Int32
	hits   atomic.Int32
	server *httptest.Server
}

func newPacingFixture(t *testing.T, rpm int, handler func(hit int32, w http.ResponseWriter)) *pacingFixture {
	t.Helper()
	resetAntigravityCreditsRetryState()
	t.Cleanup(resetAntigravityCreditsRetryState)
	f := &pacingFixture{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		handler(f.hits.Add(1), w)
	}))
	t.Cleanup(f.server.Close)
	f.cfg = newIssue7882PooledConfig("1h", false)
	f.cfg.Antigravity.RateLimit.RPM = rpm
	f.exec = NewAntigravityExecutor(f.cfg)
	f.exec.paceAcquire = func(ctx context.Context, authID string, gotRPM int) error {
		if gotRPM != rpm {
			t.Errorf("pace rpm = %d, want %d", gotRPM, rpm)
		}
		f.tokens.Add(1)
		return ctx.Err()
	}
	return f
}

func pacingOK(_ int32, w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
}

func TestAntigravityPacingExecuteConsumesOneTokenPerSend(t *testing.T) {
	f := newPacingFixture(t, 30, pacingOK)
	auth := newIssue7882Auth("pacing-execute", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	_, errExec := f.exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if f.hits.Load() != 1 || f.tokens.Load() != 1 {
		t.Fatalf("hits=%d tokens=%d, want 1 and 1", f.hits.Load(), f.tokens.Load())
	}
}

func TestAntigravityPacingRetryPacesAgain(t *testing.T) {
	installFakeTPUSleeper(t, nil)
	f := newPacingFixture(t, 30, func(hit int32, w http.ResponseWriter) {
		if hit == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("prefill_queue_overloaded"))
			return
		}
		pacingOK(hit, w)
	})
	auth := newIssue7882Auth("pacing-retry", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	_, _ = f.exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if f.hits.Load() < 2 {
		t.Fatalf("upstream hits = %d, want a same-auth retry", f.hits.Load())
	}
	if f.tokens.Load() != f.hits.Load() {
		t.Fatalf("tokens=%d hits=%d, want one token per physical send", f.tokens.Load(), f.hits.Load())
	}
}

func TestAntigravityPacingTOSPausedRequestNeitherWaitsNorConsumes(t *testing.T) {
	f := newPacingFixture(t, 30, pacingOK)
	auth := newIssue7882Auth("pacing-tos", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	markAntigravityTOSPause(f.cfg, auth)

	_, errExec := f.exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want TOS pause error")
	}
	if f.hits.Load() != 0 || f.tokens.Load() != 0 {
		t.Fatalf("hits=%d tokens=%d, want 0 and 0", f.hits.Load(), f.tokens.Load())
	}
}

func TestAntigravityPacingCountTokensIsPaced(t *testing.T) {
	f := newPacingFixture(t, 30, func(_ int32, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"totalTokens":3}`))
	})
	auth := newIssue7882Auth("pacing-count", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	_, errCount := f.exec.CountTokens(context.Background(), auth, issue7992CountTokensRequest(sdktranslator.FormatGemini), cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if f.hits.Load() != 1 || f.tokens.Load() != 1 {
		t.Fatalf("hits=%d tokens=%d, want 1 and 1", f.hits.Load(), f.tokens.Load())
	}
}

func TestAntigravityPacingHttpRequestIsPaced(t *testing.T) {
	f := newPacingFixture(t, 30, pacingOK)
	auth := newIssue7882Auth("pacing-http", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	req, errReq := http.NewRequest(http.MethodPost, f.server.URL+"/v1internal:fetchUserInfo", nil)
	if errReq != nil {
		t.Fatalf("NewRequest() error = %v", errReq)
	}
	resp, errDo := f.exec.HttpRequest(context.Background(), auth, req)
	if errDo != nil {
		t.Fatalf("HttpRequest() error = %v", errDo)
	}
	_ = resp.Body.Close()
	if f.hits.Load() != 1 || f.tokens.Load() != 1 {
		t.Fatalf("hits=%d tokens=%d, want 1 and 1", f.hits.Load(), f.tokens.Load())
	}
}
