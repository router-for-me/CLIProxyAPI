package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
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

func TestAntigravityPacingRechecksTOSPauseAfterWaiting(t *testing.T) {
	f := newPacingFixture(t, 30, pacingOK)
	auth := newIssue7882Auth("pacing-tos-after-wait", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// A TOS pause armed while the request waited in the pacing queue must stop it
	// before the send.
	f.exec.paceAcquire = func(ctx context.Context, authID string, _ int) error {
		markAntigravityTOSPause(f.cfg, auth)
		return nil
	}
	_, errExec := f.exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want TOS pause error")
	}
	if f.hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0: a paused pool must not be contacted by queued requests", f.hits.Load())
	}
}

func TestAntigravityPacingHttpRequestPreparesTokenAfterWaiting(t *testing.T) {
	var sawAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	cfg := newIssue7882PooledConfig("1h", false)
	cfg.Antigravity.RateLimit.RPM = 30
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth("pacing-http-token", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// The credential gets a newer token while the request waits for its permit.
	exec.paceAcquire = func(ctx context.Context, authID string, _ int) error {
		auth.Metadata["access_token"] = "token-after-wait"
		return nil
	}
	req, errReq := http.NewRequest(http.MethodPost, server.URL+"/v1internal:fetchUserInfo", nil)
	if errReq != nil {
		t.Fatalf("NewRequest() error = %v", errReq)
	}
	resp, errDo := exec.HttpRequest(context.Background(), auth, req)
	if errDo != nil {
		t.Fatalf("HttpRequest() error = %v", errDo)
	}
	_ = resp.Body.Close()
	if got, _ := sawAuth.Load().(string); got != "Bearer token-after-wait" {
		t.Fatalf("Authorization = %q, want the token read after the pacing wait", got)
	}
}

func TestAntigravityPacingRechecksModelCooldownAfterWaiting(t *testing.T) {
	f := newPacingFixture(t, 30, pacingOK)
	auth := newIssue7882Auth("pacing-cooldown-after-wait", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// A concurrent 429 arms the model's short cooldown while this request waits.
	f.exec.paceAcquire = func(ctx context.Context, authID string, _ int) error {
		markAntigravityShortCooldown(auth, "gemini-3-flash", time.Now(), time.Minute)
		return nil
	}
	_, errExec := f.exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if errExec == nil {
		t.Fatal("Execute() error = nil, want short-cooldown 429 for failover")
	}
	if f.hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0: a queued request must not send during the new cooldown", f.hits.Load())
	}
}

func TestAntigravityPacingCountTokensRevalidatesTokenAfterWaiting(t *testing.T) {
	var sawAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"totalTokens":3}`))
	}))
	t.Cleanup(server.Close)
	cfg := newIssue7882PooledConfig("1h", false)
	cfg.Antigravity.RateLimit.RPM = 30
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth("pacing-count-token", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	exec.paceAcquire = func(ctx context.Context, authID string, _ int) error {
		auth.Metadata["access_token"] = "token-after-wait"
		return nil
	}
	_, errCount := exec.CountTokens(context.Background(), auth, issue7992CountTokensRequest(sdktranslator.FormatGemini), cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini,
	})
	if errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer token-after-wait" {
		t.Fatalf("Authorization = %q, want the token revalidated after the pacing wait", got)
	}
}

func TestAntigravityPacingHttpRequestRefundsPermitWhenTokenPreparationFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	cfg := newIssue7882PooledConfig("1h", false)
	cfg.Antigravity.RateLimit.RPM = 1 // burst of one permit
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth("pacing-http-refund", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// No usable token and nothing to refresh it with: preparation fails after the
	// permit was granted.
	delete(auth.Metadata, "access_token")
	delete(auth.Metadata, "refresh_token")
	req, errReq := http.NewRequest(http.MethodPost, server.URL+"/v1internal:fetchUserInfo", nil)
	if errReq != nil {
		t.Fatalf("NewRequest() error = %v", errReq)
	}
	if _, errDo := exec.HttpRequest(context.Background(), auth, req); errDo == nil {
		t.Fatal("HttpRequest() error = nil, want token preparation failure")
	}
	// The permit must be back: the next acquire returns without waiting a refill
	// interval (a minute at rpm=1), so a short deadline is enough to prove it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if errAcquire := helps.AcquireAntigravityPace(ctx, auth.ID, 1); errAcquire != nil {
		t.Fatalf("permit was not refunded after a pre-send failure: %v", errAcquire)
	}
}

func TestAntigravityPacingExecuteRevalidatesOAuthTokenAfterWaiting(t *testing.T) {
	var sawAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		pacingOK(0, w)
	}))
	t.Cleanup(server.Close)
	cfg := newIssue7882PooledConfig("1h", false)
	cfg.Antigravity.RateLimit.RPM = 30
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth("pacing-execute-token", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// The credential gets a newer access token while the request waits.
	exec.paceAcquire = func(ctx context.Context, authID string, _ int) error {
		auth.Metadata["access_token"] = "token-after-wait"
		return nil
	}
	_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer token-after-wait" {
		t.Fatalf("Authorization = %q, want the OAuth token revalidated after the pacing wait", got)
	}
}
