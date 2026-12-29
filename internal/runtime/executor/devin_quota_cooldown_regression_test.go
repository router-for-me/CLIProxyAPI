package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Tests in this file cover issue #6690: Devin daily/weekly usage quota
// exhaustion must cool down the whole credential until the quota reset
// (when a valid reset timestamp is known), instead of the short
// per-model exponential backoff.

func TestDevinQuotaExhaustedError_StreamWeeklyIsCredentialScopedWithResetRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	auth := devinTestAuthWithQuotaResets(now.Add(24*time.Hour), now.Add(6*24*time.Hour))

	err := devinStreamTrailerError(t, auth, "failed_precondition", "Your weekly usage quota has been exhausted.")

	se, ok := err.(statusErr)
	if !ok {
		t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
	}
	if se.code != http.StatusTooManyRequests {
		t.Fatalf("code = %d, want 429", se.code)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("weekly quota exhaustion must be credential-scoped (issue #6690), got model-scoped: %+v", se)
	}
	if se.RetryAfter() == nil {
		t.Fatalf("weekly quota exhaustion must carry reset-based RetryAfter, got nil")
	}
	want := 6 * 24 * time.Hour
	if got := *se.RetryAfter(); got < want-time.Minute || got > want+time.Minute {
		t.Fatalf("RetryAfter = %v, want ~%v (weekly reset)", got, want)
	}
}

func TestDevinQuotaExhaustedError_StreamDailyUsesDailyReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	auth := devinTestAuthWithQuotaResets(now.Add(3*time.Hour), now.Add(6*24*time.Hour))

	err := devinStreamTrailerError(t, auth, "failed_precondition", "Your daily usage quota has been exhausted.")

	se, ok := err.(statusErr)
	if !ok {
		t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("daily quota exhaustion must be credential-scoped (issue #6690), got model-scoped")
	}
	if se.RetryAfter() == nil {
		t.Fatalf("daily quota exhaustion must carry daily-reset-based RetryAfter, got nil")
	}
	if got := *se.RetryAfter(); got < 2*time.Hour || got > 4*time.Hour {
		t.Fatalf("RetryAfter = %v, want ~3h (daily reset, not weekly)", got)
	}
}

func TestDevinQuotaExhaustedError_StreamWithoutSignalsStillCredentialScoped(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: "devin-quota-no-signals", Provider: "devin"}

	err := devinStreamTrailerError(t, auth, "failed_precondition", "Your weekly usage quota has been exhausted.")

	se, ok := err.(statusErr)
	if !ok {
		t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("weekly quota exhaustion without known reset must still be credential-scoped (issue #6690)")
	}
	if se.RetryAfter() != nil {
		t.Fatalf("RetryAfter = %v, want nil (no valid reset signal; conductor credential backoff applies)", *se.RetryAfter())
	}
}

func TestDevinQuotaExhaustedError_StreamPastResetYieldsNoRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	auth := devinTestAuthWithQuotaResets(now.Add(-time.Hour), now.Add(-time.Hour))

	err := devinStreamTrailerError(t, auth, "failed_precondition", "Your weekly usage quota has been exhausted.")

	se, ok := err.(statusErr)
	if !ok {
		t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("weekly quota exhaustion must be credential-scoped even with a stale reset (issue #6690)")
	}
	if se.RetryAfter() != nil {
		t.Fatalf("RetryAfter = %v, want nil for past reset timestamp", *se.RetryAfter())
	}
}

func TestDevinQuotaExhaustedError_StreamFarFutureResetIsRejected(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// A reset further out than any weekly window (plus slack) is bogus data
	// and must not pin the credential for months.
	auth := devinTestAuthWithQuotaResets(now.Add(90*24*time.Hour), now.Add(90*24*time.Hour))

	err := devinStreamTrailerError(t, auth, "failed_precondition", "Your weekly usage quota has been exhausted.")

	se, ok := err.(statusErr)
	if !ok {
		t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("weekly quota exhaustion must be credential-scoped (issue #6690)")
	}
	if se.RetryAfter() != nil {
		t.Fatalf("RetryAfter = %v, want nil for implausibly far reset", *se.RetryAfter())
	}
}

func TestDevinQuotaExhaustedError_NonStreamConsumeWeeklyIsCredentialScoped(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	auth := devinTestAuthWithQuotaResets(now.Add(24*time.Hour), now.Add(72*time.Hour))

	var buf bytes.Buffer
	buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(`{"error":{"code":"failed_precondition","message":"Your weekly usage quota has been exhausted."}}`)))

	_, _, errConsume := consumeDevinFramesToInteractionsForAuth(&buf, "devin/claude-opus-5-5", "claude-opus-5-5", auth)
	if errConsume == nil {
		t.Fatal("expected trailer error, got nil")
	}
	se, ok := errConsume.(statusErr)
	if !ok {
		t.Fatalf("consume error type = %T, want statusErr (err=%v)", errConsume, errConsume)
	}
	if se.code != http.StatusTooManyRequests {
		t.Fatalf("code = %d, want 429", se.code)
	}
	if !se.IsCredentialScoped() {
		t.Fatalf("non-stream weekly quota exhaustion must be credential-scoped (issue #6690), err=%+v", se)
	}
	if se.RetryAfter() == nil {
		t.Fatalf("non-stream weekly quota exhaustion must carry reset-based RetryAfter, got nil")
	}
	want := 72 * time.Hour
	if got := *se.RetryAfter(); got < want-time.Minute || got > want+time.Minute {
		t.Fatalf("RetryAfter = %v, want ~%v (weekly reset)", got, want)
	}
}

func TestDevinTransientErrors_StayModelScoped(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		message string
	}{
		{name: "high demand", code: "permission_denied", message: "We are experiencing high demand. Please try again later."},
		{name: "resource exhausted", code: "resource_exhausted", message: "Resource exhausted, please retry shortly."},
		{name: "monthly ACU out of scope", code: "failed_precondition", message: "User monthly ACU quota exhausted (trace ID: 12345)"},
		{name: "generic rate limit", code: "failed_precondition", message: "Rate limit exceeded. Please slow down."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{ID: "devin-transient", Provider: "devin"}
			err := devinStreamTrailerError(t, auth, tc.code, tc.message)
			se, ok := err.(statusErr)
			if !ok {
				t.Fatalf("stream error type = %T, want statusErr (err=%v)", err, err)
			}
			if se.code != http.StatusTooManyRequests {
				t.Fatalf("code = %d, want 429", se.code)
			}
			if se.IsCredentialScoped() {
				t.Fatalf("%s must stay model-scoped, got credential-scoped", tc.name)
			}
			if se.RetryAfter() != nil {
				t.Fatalf("%s RetryAfter = %v, want nil (short backoff path)", tc.name, *se.RetryAfter())
			}
		})
	}
}

func TestDevinStatusError_HTTP429WeeklyQuotaUsesResetWhenAuthKnown(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	auth := devinTestAuthWithQuotaResets(now.Add(24*time.Hour), now.Add(48*time.Hour))

	se := newDevinStatusErrorForAuth(http.StatusTooManyRequests, http.Header{}, []byte("Your weekly usage quota has been exhausted."), auth)
	if !se.IsCredentialScoped() {
		t.Fatalf("HTTP 429 weekly quota exhaustion must be credential-scoped (issue #6690), got %+v", se)
	}
	if se.RetryAfter() == nil {
		t.Fatal("HTTP 429 weekly quota exhaustion must use the known weekly reset when auth is available")
	}
	want := 48 * time.Hour
	if got := *se.RetryAfter(); got < want-time.Minute || got > want+time.Minute {
		t.Fatalf("RetryAfter = %v, want ~%v", got, want)
	}

	// The auth-less helper still guarantees credential scope (nil delay).
	plain := newDevinStatusError(http.StatusTooManyRequests, http.Header{}, []byte("Your weekly usage quota has been exhausted."))
	if !plain.IsCredentialScoped() || plain.RetryAfter() != nil {
		t.Fatalf("auth-less HTTP 429 = %+v, want credential-scoped with nil RetryAfter", plain)
	}

	// An explicit Retry-After header keeps precedence over signal data.
	hdr := http.Header{}
	hdr.Set("Retry-After", "30")
	withHeader := newDevinStatusErrorForAuth(http.StatusTooManyRequests, hdr, []byte("Your weekly usage quota has been exhausted."), auth)
	if withHeader.RetryAfter() == nil || *withHeader.RetryAfter() != 30*time.Second {
		t.Fatalf("explicit Retry-After must win, got %v", withHeader.RetryAfter())
	}
}

func devinTestAuthWithQuotaResets(daily, weekly time.Time) *cliproxyauth.Auth {
	auth := &cliproxyauth.Auth{ID: "devin-quota-auth", Provider: "devin"}
	auth.Quota.Signals = map[string]string{
		"daily_quota_remaining_percent":  "0%",
		"weekly_quota_remaining_percent": "0%",
	}
	if !daily.IsZero() {
		auth.Quota.Signals["daily_quota_reset_at"] = daily.Format(time.RFC3339)
	}
	if !weekly.IsZero() {
		auth.Quota.Signals["weekly_quota_reset_at"] = weekly.Format(time.RFC3339)
	}
	return auth
}

func devinStreamTrailerError(t *testing.T, auth *cliproxyauth.Auth, code, message string) error {
	t.Helper()
	trailer := fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, message)
	var buf bytes.Buffer
	buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(trailer)))

	e := &DevinExecutor{}
	out := make(chan cliproxyexecutor.StreamChunk, 16)
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: []byte(`{"model":"devin/claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	go func() {
		defer close(out)
		e.streamDevinFramesForAuth(
			context.Background(),
			&buf,
			cliproxyexecutor.Request{Model: "devin/claude-opus-5-5", Payload: opts.OriginalRequest},
			opts,
			"claude-opus-5-5",
			sdktranslator.FormatOpenAI,
			nil,
			out,
			auth,
		)
	}()

	var streamErr error
	for chunk := range out {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	if streamErr == nil {
		t.Fatal("expected stream trailer error chunk, got none")
	}
	return streamErr
}

func TestDevinQuotaExhaustedError_ModelLevelCoolingStaysModelScopedWithResetRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	dailyReset := now.Add(3 * time.Hour)
	weeklyReset := now.Add(6 * 24 * time.Hour)

	cfgEnabled := &config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}}
	execEnabled := NewDevinExecutor(cfgEnabled)

	t.Run("stream_trailer_weekly_and_daily", func(t *testing.T) {
		cases := []struct {
			name    string
			message string
			want    time.Duration
		}{
			{name: "weekly", message: "Your weekly usage quota has been exhausted.", want: 6 * 24 * time.Hour},
			{name: "daily", message: "Your daily usage quota has been exhausted.", want: 3 * time.Hour},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				auth := devinTestAuthWithQuotaResets(dailyReset, weeklyReset)
				trailer := fmt.Sprintf(`{"error":{"code":"failed_precondition","message":%q}}`, tc.message)
				var buf bytes.Buffer
				buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte(trailer)))

				out := make(chan cliproxyexecutor.StreamChunk, 16)
				opts := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatOpenAI,
					OriginalRequest: []byte(`{"model":"devin/swe-2","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
				}
				go func() {
					defer close(out)
					execEnabled.streamDevinFramesForAuth(
						context.Background(),
						&buf,
						cliproxyexecutor.Request{Model: "devin/swe-2", Payload: opts.OriginalRequest},
						opts,
						"swe-2-high",
						sdktranslator.FormatOpenAI,
						nil,
						out,
						auth,
					)
				}()

				var streamErr error
				for chunk := range out {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				var se statusErr
				if !errors.As(streamErr, &se) {
					t.Fatalf("stream error = %T (%v), want statusErr", streamErr, streamErr)
				}
				if se.code != http.StatusTooManyRequests {
					t.Fatalf("code = %d, want 429", se.code)
				}
				if se.IsCredentialScoped() {
					t.Fatalf("IsCredentialScoped() = true, want false when devin.model-level-cooling is enabled")
				}
				if se.RetryAfter() == nil {
					t.Fatal("RetryAfter() = nil, want reset-based RetryAfter preserved")
				}
				if got := *se.RetryAfter(); got < tc.want-time.Minute || got > tc.want+time.Minute {
					t.Fatalf("RetryAfter = %v, want ~%v", got, tc.want)
				}
			})
		}
	})

	t.Run("execute_and_execute_stream_http429_and_nonstream_trailer", func(t *testing.T) {
		mode := "http429"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if mode == "http429" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("Your weekly usage quota has been exhausted."))
				return
			}
			w.WriteHeader(http.StatusOK)
			trailer := []byte(`{"error":{"code":"failed_precondition","message":"Your weekly usage quota has been exhausted."}}`)
			_, _ = w.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, trailer))
		}))
		defer srv.Close()

		auth := devinTestAuthWithQuotaResets(dailyReset, weeklyReset)
		auth.Attributes = map[string]string{"api_key": "test-session-token", "base_url": srv.URL}
		reqPayload := []byte(`{"model":"devin/swe-2","messages":[{"role":"user","content":"hi"}]}`)
		req := cliproxyexecutor.Request{Model: "devin/swe-2", Payload: reqPayload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: reqPayload}

		assertModelScopedWeekly := func(t *testing.T, err error) {
			t.Helper()
			var se statusErr
			if !errors.As(err, &se) {
				t.Fatalf("err = %T (%v), want statusErr", err, err)
			}
			if se.code != http.StatusTooManyRequests {
				t.Fatalf("code = %d, want 429", se.code)
			}
			if se.IsCredentialScoped() {
				t.Fatalf("IsCredentialScoped() = true, want false when devin.model-level-cooling is enabled")
			}
			if se.RetryAfter() == nil {
				t.Fatal("RetryAfter() = nil, want weekly reset preserved")
			}
			want := 6 * 24 * time.Hour
			if got := *se.RetryAfter(); got < want-time.Minute || got > want+time.Minute {
				t.Fatalf("RetryAfter = %v, want ~%v", got, want)
			}
		}

		mode = "http429"
		_, errExecHTTP := execEnabled.Execute(context.Background(), auth, req, opts)
		assertModelScopedWeekly(t, errExecHTTP)

		_, errStreamHTTP := execEnabled.ExecuteStream(context.Background(), auth, req, opts)
		assertModelScopedWeekly(t, errStreamHTTP)

		mode = "trailer"
		_, errExecTrailer := execEnabled.Execute(context.Background(), auth, req, opts)
		assertModelScopedWeekly(t, errExecTrailer)
	})
}

func TestDevinInFlightStreamStartedBeforeHotReloadDoesNotRelockFreeModels(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	dailyReset := now.Add(3 * time.Hour)
	weeklyReset := now.Add(6 * 24 * time.Hour)

	streamStarted := make(chan struct{})
	releaseTrailer := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 8192)
		n, _ := r.Body.Read(body)
		body = body[:n]
		if bytes.Contains(body, []byte("swe-2-1")) {
			// Unmetered model succeeds with a minimal valid Connect stream response.
			w.Header().Set("Content-Type", "application/connect+proto")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(devinContentTestFrame(3, "OK"))
			_, _ = w.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}")))
			return
		}
		w.Header().Set("Content-Type", "application/connect+proto")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		startOnce.Do(func() { close(streamStarted) })
		select {
		case <-releaseTrailer:
		case <-r.Context().Done():
			return
		}
		trailer := []byte(`{"error":{"code":"failed_precondition","message":"Your weekly usage quota has been exhausted."}}`)
		_, _ = w.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, trailer))
	}))
	defer srv.Close()

	mgr := cliproxyauth.NewManager(nil, nil, nil)
	// Executor initially holds pre-reload config (ModelLevelCooling = false).
	execBeforeReload := NewDevinExecutor(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: false}})
	mgr.RegisterExecutor(execBeforeReload)

	auth := devinTestAuthWithQuotaResets(dailyReset, weeklyReset)
	auth.ID = "devin-inflight-stream-8682"
	auth.Status = cliproxyauth.StatusActive
	auth.Attributes = map[string]string{"api_key": "test-session-token", "base_url": srv.URL}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "devin", []*registry.ModelInfo{
		{ID: "devin/swe-2"},
		{ID: "devin/swe-2-1"},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, err := mgr.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Start stream on metered model swe-2 BEFORE enabling model-level-cooling.
	streamDone := make(chan error, 1)
	go func() {
		reqPayload := []byte(`{"model":"devin/swe-2","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		chunks, errStream := mgr.ExecuteStream(
			ctx,
			[]string{"devin"},
			cliproxyexecutor.Request{Model: "devin/swe-2", Payload: reqPayload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: reqPayload, Stream: true},
		)
		if errStream != nil {
			streamDone <- errStream
			return
		}
		var gotErr error
		for chunk := range chunks.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		streamDone <- gotErr
	}()

	select {
	case <-streamStarted:
	case errEarly := <-streamDone:
		t.Fatalf("stream exited before reaching upstream: %v", errEarly)
	case <-ctx.Done():
		t.Fatal("timed out waiting for in-flight stream to reach upstream")
	}

	// 2. Hot-reload devin.model-level-cooling = true while stream is still in flight.
	mgr.SetConfig(&config.Config{Devin: config.DevinConfig{ModelLevelCooling: true}})

	// 3. Release the weekly quota error from the pre-reload stream.
	close(releaseTrailer)
	select {
	case errStream := <-streamDone:
		if errStream == nil {
			t.Fatal("expected weekly quota error from in-flight stream, got nil")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for in-flight stream to finish")
	}

	// 4. Verify credential was NOT locked credential-wide and free model swe-2-1 remains usable.
	stored, ok := mgr.GetByID(auth.ID)
	if !ok || stored == nil {
		t.Fatal("stored auth missing")
	}
	if stored.Quota.Reason == "credential_quota" {
		t.Fatalf("in-flight pre-reload stream must not re-lock credential_quota after hot-reload, got %+v", stored.Quota)
	}
	freePayload := []byte(`{"model":"devin/swe-2-1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	freeChunks, errFree := mgr.ExecuteStream(
		ctx,
		[]string{"devin"},
		cliproxyexecutor.Request{Model: "devin/swe-2-1", Payload: freePayload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: freePayload, Stream: true},
	)
	if errFree != nil {
		t.Fatalf("free model swe-2-1 must remain callable after in-flight pre-reload quota error, got: %v", errFree)
	}
	for chunk := range freeChunks.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected error on free model stream: %v", chunk.Err)
		}
	}
}
