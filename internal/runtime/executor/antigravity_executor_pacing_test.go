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

func newPacingFixture(t *testing.T, handler func(hit int32, w http.ResponseWriter)) *pacingFixture {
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
	f.exec = NewAntigravityExecutor(f.cfg)
	f.exec.paceAcquire = func(ctx context.Context, authID string) error {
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

func pacingRequest() cliproxyexecutor.Request {
	return cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}
}

func pacingOptions(stream bool) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: stream}
}

func TestAntigravityPacingExecuteTakesOnePermitPerRequest(t *testing.T) {
	f := newPacingFixture(t, pacingOK)
	auth := newIssue7882Auth("pacing-execute", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	if _, errExec := f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false)); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if f.hits.Load() != 1 || f.tokens.Load() != 1 {
		t.Fatalf("hits=%d permits=%d, want 1 and 1", f.hits.Load(), f.tokens.Load())
	}
}

func TestAntigravityPacingRetriesInsideOneRequestShareItsPermit(t *testing.T) {
	installFakeTPUSleeper(t, nil)
	f := newPacingFixture(t, func(hit int32, w http.ResponseWriter) {
		if hit == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("prefill_queue_overloaded"))
			return
		}
		pacingOK(hit, w)
	})
	auth := newIssue7882Auth("pacing-retry", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	_, _ = f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false))
	if f.hits.Load() < 2 {
		t.Fatalf("upstream hits = %d, want a same-auth retry", f.hits.Load())
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("permits = %d, want 1: the unit is one client request", f.tokens.Load())
	}
}

func TestAntigravityPacingExecuteStreamTakesOnePermit(t *testing.T) {
	f := newPacingFixture(t, func(_ int32, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n")
	})
	auth := newIssue7882Auth("pacing-stream", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	result, errStream := f.exec.ExecuteStream(context.Background(), auth, pacingRequest(), pacingOptions(true))
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for range result.Chunks {
	}
	if f.tokens.Load() != 1 {
		t.Fatalf("permits = %d, want 1", f.tokens.Load())
	}
}

func TestAntigravityPacingTOSPausedRequestNeitherWaitsNorConsumes(t *testing.T) {
	f := newPacingFixture(t, pacingOK)
	auth := newIssue7882Auth("pacing-tos", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	markAntigravityTOSPause(f.cfg, auth)

	if _, errExec := f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false)); errExec == nil {
		t.Fatal("Execute() error = nil, want TOS pause error")
	}
	if f.hits.Load() != 0 || f.tokens.Load() != 0 {
		t.Fatalf("hits=%d permits=%d, want 0 and 0", f.hits.Load(), f.tokens.Load())
	}
}

func TestAntigravityPacingStopsRequestWhenTOSPauseArmsDuringWait(t *testing.T) {
	f := newPacingFixture(t, pacingOK)
	auth := newIssue7882Auth("pacing-tos-during-wait", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	f.exec.paceAcquire = func(ctx context.Context, authID string) error {
		markAntigravityTOSPause(f.cfg, auth)
		return nil
	}
	if _, errExec := f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false)); errExec == nil {
		t.Fatal("Execute() error = nil, want TOS pause error")
	}
	if f.hits.Load() != 0 {
		t.Fatalf("hits = %d, want 0: a paused pool must not be contacted after the wait", f.hits.Load())
	}
}

func TestAntigravityPacingPreparesTokenAfterTheWait(t *testing.T) {
	var sawAuth atomic.Value
	f := newPacingFixture(t, pacingOK)
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		_, _ = io.ReadAll(r.Body)
		pacingOK(f.hits.Add(1), w)
	})
	auth := newIssue7882Auth("pacing-token-after-wait", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	// The credential gets a newer token while the request waits: because the
	// permit is taken before preparation, the request is built with it.
	f.exec.paceAcquire = func(ctx context.Context, authID string) error {
		auth.Metadata["access_token"] = "token-after-wait"
		return nil
	}
	if _, errExec := f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false)); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer token-after-wait" {
		t.Fatalf("Authorization = %q, want the token prepared after the wait", got)
	}
}

func TestAntigravityPacingCountTokensAndHttpRequestArePaced(t *testing.T) {
	f := newPacingFixture(t, func(_ int32, w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"totalTokens":3}`))
	})
	auth := newIssue7882Auth("pacing-count-http", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	if _, errCount := f.exec.CountTokens(context.Background(), auth, issue7992CountTokensRequest(sdktranslator.FormatGemini), pacingOptions(false)); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}
	req, errReq := http.NewRequest(http.MethodPost, f.server.URL+"/v1internal:fetchUserInfo", nil)
	if errReq != nil {
		t.Fatalf("NewRequest() error = %v", errReq)
	}
	resp, errDo := f.exec.HttpRequest(context.Background(), auth, req)
	if errDo != nil {
		t.Fatalf("HttpRequest() error = %v", errDo)
	}
	_ = resp.Body.Close()
	if f.tokens.Load() != 2 {
		t.Fatalf("permits = %d, want one each for CountTokens and HttpRequest", f.tokens.Load())
	}
}

func TestAntigravityPacingWithoutRegistryIsDisabled(t *testing.T) {
	cfg := newIssue7882PooledConfig("1h", false)
	cfg.Antigravity.RateLimit.RPM = 1
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth("pacing-no-registry", "https://example.invalid")
	for i := 0; i < 3; i++ {
		if err := exec.paceAntigravityRequest(context.Background(), auth); err != nil {
			t.Fatalf("an executor without a service registry must not pace, got %v", err)
		}
	}
	registry := helps.NewAntigravityPacerRegistry()
	registry.SetRPM(1)
	exec.WithPacing(registry)
	if err := exec.paceAntigravityRequest(context.Background(), auth); err != nil {
		t.Fatalf("first permit (burst of one) must be immediate, got %v", err)
	}
}

func TestAntigravityPacingRefundsPermitWhenTOSPauseArmsDuringWait(t *testing.T) {
	f := newPacingFixture(t, pacingOK)
	auth := newIssue7882Auth("pacing-tos-refund", f.server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
	registry := helps.NewAntigravityPacerRegistry()
	registry.SetRPM(1) // burst of one permit, then one per minute
	f.exec.WithPacing(registry)
	f.exec.paceAcquire = func(ctx context.Context, authID string) error {
		errAcquire := registry.Acquire(ctx, authID)
		markAntigravityTOSPause(f.cfg, auth)
		return errAcquire
	}
	if _, errExec := f.exec.Execute(context.Background(), auth, pacingRequest(), pacingOptions(false)); errExec == nil {
		t.Fatal("Execute() error = nil, want TOS pause error")
	}
	// The unused permit must be back: without the refund the next acquire would
	// wait a full minute at rpm=1, so a short deadline proves it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if errAcquire := registry.Acquire(ctx, auth.ID); errAcquire != nil {
		t.Fatalf("permit was not refunded: %v", errAcquire)
	}
}
