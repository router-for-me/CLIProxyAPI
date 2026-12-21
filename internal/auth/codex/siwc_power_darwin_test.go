package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

func TestMain(m *testing.M) {
	ReadSIWCSystemState = func(context.Context) ([]byte, error) {
		return []byte("Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"), nil
	}
	os.Exit(m.Run())
}

func TestSIWCRefreshDefersDuringMaintenanceWakeThenRenews(t *testing.T) {
	for _, state := range []string{
		"Current System Capabilities are: CPU Network\nCurrent Power State: 2\n",
		"Current System Capabilities are: CPU Graphics Audio\n",
		"Graphics Network",
	} {
		t.Run(strings.TrimSpace(state), func(t *testing.T) {
			previous := ReadSIWCSystemState
			t.Cleanup(func() { ReadSIWCSystemState = previous })
			currentState := state
			checks := 0
			ReadSIWCSystemState = func(context.Context) ([]byte, error) {
				checks++
				return []byte(currentState), nil
			}
			calls := 0
			auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600,"scope":"chatgpt.tokens.use.direct"}`))}, nil
			})}}
			auth.SetRefreshJournal(&memoryRefreshJournal{})
			token, errRefresh := auth.RefreshSIWCTokensWithRetry(context.Background(), "sleep-refresh", "oaiapp_sleep", "", 3)
			if token != nil || errRefresh == nil || calls != 0 || checks != 1 {
				t.Fatalf("maintenance wake: token returned = %t, error = %v, requests = %d, checks = %d; want deferral without token requests or retries", token != nil, errRefresh, calls, checks)
			}
			if errors.Is(errRefresh, context.Canceled) {
				t.Fatalf("maintenance wake: refresh returned context.Canceled; want a dedicated deferral error: %v", errRefresh)
			}
			if strings.TrimSpace(state) == "Graphics Network" && !strings.Contains(errRefresh.Error(), "unexpected pmset output") {
				t.Fatalf("maintenance wake: error = %v; want parse diagnostics for unexpected pmset output", errRefresh)
			}
			var partition *SIWCRefreshError
			if !errors.As(errRefresh, &partition) {
				t.Fatalf("deferral lost the SIWC error partition: %v", errRefresh)
			}
			currentState = "Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"
			token, errRefresh = auth.RefreshSIWCTokensWithRetry(context.Background(), "sleep-refresh", "oaiapp_sleep", "", 3)
			if errRefresh != nil || token == nil || token.RefreshToken != "new-refresh" || calls != 1 {
				t.Fatalf("interactive wake: token returned = %t, error = %v, requests = %d; want successful renewal", token != nil, errRefresh, calls)
			}
		})
	}
}

func TestSIWCRefreshDoesNotConsumeGrantWhenPowerStateUnavailable(t *testing.T) {
	previous := ReadSIWCSystemState
	t.Cleanup(func() { ReadSIWCSystemState = previous })
	errProbe := errors.New("power-state probe unavailable")
	ReadSIWCSystemState = func(context.Context) ([]byte, error) { return nil, errProbe }
	auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("token request sent without a known power state")
		return nil, nil
	})}}
	_, errRefresh := auth.RefreshSIWCTokens(context.Background(), "refresh", "oaiapp_probe", "")
	if !errors.Is(errRefresh, errProbe) {
		t.Fatalf("power-state error was lost: %v", errRefresh)
	}
}

func TestOrdinaryCodexRefreshDefersDuringMaintenanceWakeThenRenews(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    string
		probeErr error
	}{
		{name: "darkwake_missing_graphics", state: "Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"},
		{name: "missing_network", state: "Current System Capabilities are: CPU Graphics Audio\n"},
		{name: "unexpected_pmset_output", state: "Graphics Network"},
		{name: "power_probe_unavailable", probeErr: errors.New("pmset unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCodexRefreshGroupForTest()
			t.Cleanup(resetCodexRefreshGroupForTest)

			previous := ReadSIWCSystemState
			t.Cleanup(func() { ReadSIWCSystemState = previous })
			currentState := tc.state
			currentErr := tc.probeErr
			checks := 0
			ReadSIWCSystemState = func(context.Context) ([]byte, error) {
				checks++
				if currentErr != nil {
					return nil, currentErr
				}
				return []byte(currentState), nil
			}

			calls := 0
			auth := NewCodexAuth(nil)
			auth.SetRefreshJournal(&FileRefreshJournal{Dir: t.TempDir()})
			auth.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"ordinary-new-access","refresh_token":"ordinary-new-refresh","expires_in":3600}`)),
					Request:    req,
				}, nil
			})}

			token, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "ordinary-sleep-refresh", 3)
			if token != nil || errRefresh == nil || calls != 0 || checks != 1 {
				t.Fatalf("maintenance wake: token=%v, err=%v, calls=%d, checks=%d; want deferral without HTTP calls or retries", token, errRefresh, calls, checks)
			}
			if !errors.Is(errRefresh, ErrSIWCRefreshDeferred) {
				t.Fatalf("maintenance wake error %v did not wrap ErrSIWCRefreshDeferred", errRefresh)
			}
			if tc.probeErr != nil && !errors.Is(errRefresh, tc.probeErr) {
				t.Fatalf("power probe error lost: %v", errRefresh)
			}

			currentErr = nil
			currentState = "Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"
			token, errRefresh = auth.RefreshTokensWithRetry(context.Background(), "ordinary-sleep-refresh", 3)
			if errRefresh != nil || token == nil || token.AccessToken != "ordinary-new-access" || token.RefreshToken != "ordinary-new-refresh" || calls != 1 {
				t.Fatalf("interactive wake renewal failed: token=%+v, err=%v, calls=%d", token, errRefresh, calls)
			}
		})
	}
}

func TestCodexAndSIWCRefreshWithSkipReadinessBypassesMacOSMaintenanceWake(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)

	previous := ReadSIWCSystemState
	t.Cleanup(func() { ReadSIWCSystemState = previous })

	checks := 0
	ReadSIWCSystemState = func(context.Context) ([]byte, error) {
		checks++
		return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
	}

	outerCalls := 0
	outerAuth := NewCodexAuth(nil)
	outerAuth.SetRefreshJournal(&FileRefreshJournal{Dir: t.TempDir()})
	outerAuth.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		outerCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"ordinary-forced-access","refresh_token":"ordinary-forced-refresh","expires_in":3600}`)),
			Request:    req,
		}, nil
	})}

	forcedCtx := baseauth.WithSkipRefreshReadiness(context.Background())
	outerToken, errOuter := outerAuth.RefreshTokensWithRetry(forcedCtx, "ordinary-forced-sleep-refresh", 3)
	if errOuter != nil || outerToken == nil || outerToken.AccessToken != "ordinary-forced-access" || outerCalls != 1 || checks != 0 {
		t.Fatalf("forced outer refresh: token=%+v, err=%v, calls=%d, checks=%d", outerToken, errOuter, outerCalls, checks)
	}

	siwcCalls := 0
	siwcAuth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		siwcCalls++
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"siwc-forced-access","refresh_token":"siwc-forced-refresh","expires_in":3600,"scope":"chatgpt.tokens.use.direct"}`))}, nil
	})}}
	siwcAuth.SetRefreshJournal(&memoryRefreshJournal{})

	siwcToken, errSIWC := siwcAuth.RefreshSIWCTokensWithRetry(forcedCtx, "siwc-forced-sleep-refresh", "oaiapp_forced", "", 3)
	if errSIWC != nil || siwcToken == nil || siwcToken.RefreshToken != "siwc-forced-refresh" || siwcCalls != 1 || checks != 0 {
		t.Fatalf("forced SIWC refresh: token=%+v, err=%v, calls=%d, checks=%d", siwcToken, errSIWC, siwcCalls, checks)
	}
}

func TestCodexAndSIWCRefreshConcurrentForcedAndNormalShareSingleFlight(t *testing.T) {
	t.Run("codex_outer_passing_probe_dedupes_to_single_http_call", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		previous := ReadSIWCSystemState
		t.Cleanup(func() { ReadSIWCSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 1)
		codexRefreshGroup.SetTestHooks(func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			}
		}, nil)

		var probeCalls atomic.Int32
		ReadSIWCSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"), nil
		}

		var httpCalls atomic.Int32
		auth := NewCodexAuth(nil)
		auth.SetRefreshJournal(&FileRefreshJournal{Dir: t.TempDir()})
		auth.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"codex-shared-access","refresh_token":"codex-shared-refresh","expires_in":3600}`)),
				Request:    req,
			}, nil
		})}

		type outcome struct {
			tok *CodexTokenData
			err error
		}
		normalDone := make(chan outcome, 1)
		forcedDone := make(chan outcome, 1)
		go func() {
			tok, err := auth.RefreshTokens(context.Background(), "codex-concurrent-pass")
			normalDone <- outcome{tok: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "codex-concurrent-pass")
			forcedDone <- outcome{tok: tok, err: err}
		}()
		<-forcedJoined
		if httpCalls.Load() != 0 {
			close(probeRelease)
			t.Fatalf("HTTP calls before probe release = %d, want 0", httpCalls.Load())
		}

		close(probeRelease)
		normalOut := <-normalDone
		forcedOut := <-forcedDone
		if normalOut.err != nil || forcedOut.err != nil || httpCalls.Load() != 1 {
			t.Fatalf("normal=%+v forced=%+v httpCalls=%d, want both success with 1 HTTP call", normalOut, forcedOut, httpCalls.Load())
		}
	})

	t.Run("codex_outer_deferred_probe_allows_forced_retry", func(t *testing.T) {
		resetCodexRefreshGroupForTest()
		t.Cleanup(resetCodexRefreshGroupForTest)

		previous := ReadSIWCSystemState
		t.Cleanup(func() { ReadSIWCSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 1)
		codexRefreshGroup.SetTestHooks(func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			}
		}, nil)

		var probeCalls atomic.Int32
		ReadSIWCSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
		}

		var httpCalls atomic.Int32
		auth := NewCodexAuth(nil)
		auth.SetRefreshJournal(&FileRefreshJournal{Dir: t.TempDir()})
		auth.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"codex-forced-retry-access","refresh_token":"codex-forced-retry-refresh","expires_in":3600}`)),
				Request:    req,
			}, nil
		})}

		type outcome struct {
			tok *CodexTokenData
			err error
		}
		normalDone := make(chan outcome, 1)
		forcedDone := make(chan outcome, 1)
		go func() {
			tok, err := auth.RefreshTokens(context.Background(), "codex-concurrent-defer")
			normalDone <- outcome{tok: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "codex-concurrent-defer")
			forcedDone <- outcome{tok: tok, err: err}
		}()
		<-forcedJoined

		close(probeRelease)
		normalOut := <-normalDone
		forcedOut := <-forcedDone
		if !errors.Is(normalOut.err, ErrSIWCRefreshDeferred) {
			t.Fatalf("normal err = %v, want ErrSIWCRefreshDeferred", normalOut.err)
		}
		if forcedOut.err != nil || forcedOut.tok == nil || forcedOut.tok.AccessToken != "codex-forced-retry-access" || httpCalls.Load() != 1 || probeCalls.Load() != 1 {
			t.Fatalf("forced=%+v httpCalls=%d probeCalls=%d", forcedOut, httpCalls.Load(), probeCalls.Load())
		}
	})

	t.Run("siwc_deferred_probe_allows_forced_retry", func(t *testing.T) {
		siwcRefreshGroup.Clear()
		t.Cleanup(siwcRefreshGroup.Clear)

		previous := ReadSIWCSystemState
		t.Cleanup(func() { ReadSIWCSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 1)
		siwcRefreshGroup.SetTestHooks(func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			}
		}, nil)

		var probeCalls atomic.Int32
		ReadSIWCSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
		}

		var httpCalls atomic.Int32
		auth := &CodexAuth{httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"siwc-forced-retry-access","refresh_token":"siwc-forced-retry-refresh","expires_in":3600,"scope":"chatgpt.tokens.use.direct"}`))}, nil
		})}}
		auth.SetRefreshJournal(&memoryRefreshJournal{})

		type outcome struct {
			tok *CodexSIWCTokenData
			err error
		}
		normalDone := make(chan outcome, 1)
		forcedDone := make(chan outcome, 1)
		go func() {
			tok, err := auth.RefreshSIWCTokens(context.Background(), "siwc-concurrent-defer", "oaiapp_conc", "")
			normalDone <- outcome{tok: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshSIWCTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "siwc-concurrent-defer", "oaiapp_conc", "")
			forcedDone <- outcome{tok: tok, err: err}
		}()
		<-forcedJoined

		close(probeRelease)
		normalOut := <-normalDone
		forcedOut := <-forcedDone
		if !errors.Is(normalOut.err, ErrSIWCRefreshDeferred) {
			t.Fatalf("normal SIWC err = %v, want ErrSIWCRefreshDeferred", normalOut.err)
		}
		if forcedOut.err != nil || forcedOut.tok == nil || forcedOut.tok.RefreshToken != "siwc-forced-retry-refresh" || httpCalls.Load() != 1 || probeCalls.Load() != 1 {
			t.Fatalf("forced=%+v httpCalls=%d probeCalls=%d", forcedOut, httpCalls.Load(), probeCalls.Load())
		}
	})
}
