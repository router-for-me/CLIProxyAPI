package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
)

func TestMain(m *testing.M) {
	ReadClaudeSystemState = func(context.Context) ([]byte, error) {
		return []byte("Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"), nil
	}
	os.Exit(m.Run())
}

func TestClaudeRefreshDefersDuringMaintenanceWakeThenRenews(t *testing.T) {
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
			resetClaudeRefreshState()
			t.Cleanup(resetClaudeRefreshState)

			previous := ReadClaudeSystemState
			t.Cleanup(func() { ReadClaudeSystemState = previous })
			currentState := tc.state
			currentErr := tc.probeErr
			checks := 0
			ReadClaudeSystemState = func(context.Context) ([]byte, error) {
				checks++
				if currentErr != nil {
					return nil, currentErr
				}
				return []byte(currentState), nil
			}

			calls := 0
			auth := &ClaudeAuth{
				httpClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						switch req.URL.String() {
						case RefreshTokenURL:
							calls++
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-new-access","refresh_token":"claude-new-refresh","expires_in":28800}`)),
								Request:    req,
							}, nil
						case ProfileURL:
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
								Request:    req,
							}, nil
						default:
							t.Fatalf("unexpected OAuth request URL %s", req.URL)
							return nil, nil
						}
					}),
				},
			}

			token, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "claude-sleep-refresh", 3)
			if token != nil || errRefresh == nil || calls != 0 || checks != 1 {
				t.Fatalf("maintenance wake: token=%v, err=%v, calls=%d, checks=%d; want deferral without HTTP calls or retries", token, errRefresh, calls, checks)
			}
			if errors.Is(errRefresh, context.Canceled) {
				t.Fatalf("maintenance wake returned context.Canceled; want dedicated deferral error: %v", errRefresh)
			}
			if !errors.Is(errRefresh, ErrClaudeRefreshDeferred) {
				t.Fatalf("maintenance wake error %v did not wrap ErrClaudeRefreshDeferred", errRefresh)
			}
			if strings.TrimSpace(tc.state) == "Graphics Network" && !strings.Contains(errRefresh.Error(), "unexpected pmset output") {
				t.Fatalf("maintenance wake: error = %v; want parse diagnostics for unexpected pmset output", errRefresh)
			}
			if tc.probeErr != nil && !errors.Is(errRefresh, tc.probeErr) {
				t.Fatalf("power probe error lost: %v", errRefresh)
			}

			currentErr = nil
			currentState = "Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"
			token, errRefresh = auth.RefreshTokensWithRetry(context.Background(), "claude-sleep-refresh", 3)
			if errRefresh != nil || token == nil || token.AccessToken != "claude-new-access" || token.RefreshToken != "claude-new-refresh" || calls != 1 {
				t.Fatalf("interactive wake renewal failed: token=%+v, err=%v, calls=%d", token, errRefresh, calls)
			}
		})
	}
}

func TestClaudeRefreshWithSkipReadinessBypassesMacOSMaintenanceWake(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)

	previous := ReadClaudeSystemState
	t.Cleanup(func() { ReadClaudeSystemState = previous })

	checks := 0
	ReadClaudeSystemState = func(context.Context) ([]byte, error) {
		checks++
		return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
	}

	calls := 0
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					calls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-forced-access","refresh_token":"claude-forced-refresh","expires_in":28800}`)),
						Request:    req,
					}, nil
				case ProfileURL:
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
						Request:    req,
					}, nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	token, errRefresh := auth.RefreshTokensWithRetry(baseauth.WithSkipRefreshReadiness(context.Background()), "claude-forced-sleep-refresh", 3)
	if errRefresh != nil || token == nil || token.AccessToken != "claude-forced-access" || calls != 1 || checks != 0 {
		t.Fatalf("forced refresh: token=%+v, err=%v, calls=%d, checks=%d; want renewal bypassing readiness probe", token, errRefresh, calls, checks)
	}
}

func TestClaudeRefreshConcurrentForcedAndNormalShareSingleFlight(t *testing.T) {
	t.Run("passing_probe_dedupes_to_single_http_call", func(t *testing.T) {
		resetClaudeRefreshState()
		t.Cleanup(resetClaudeRefreshState)

		previous := ReadClaudeSystemState
		t.Cleanup(func() { ReadClaudeSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 1)
		claudeRefreshGroup.SetTestHooks(func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			}
		}, nil)

		var probeCalls atomic.Int32
		ReadClaudeSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Graphics Audio Network\nCurrent Power State: 4\n"), nil
		}

		var httpCalls atomic.Int32
		auth := &ClaudeAuth{
			httpClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case RefreshTokenURL:
						httpCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-shared-access","refresh_token":"claude-shared-refresh","expires_in":28800}`)),
							Request:    req,
						}, nil
					case ProfileURL:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
							Request:    req,
						}, nil
					default:
						return nil, fmt.Errorf("unexpected OAuth request URL %s", req.URL)
					}
				}),
			},
		}

		type refreshOutcome struct {
			token *ClaudeTokenData
			err   error
		}
		normalDone := make(chan refreshOutcome, 1)
		forcedDone := make(chan refreshOutcome, 1)

		go func() {
			tok, err := auth.RefreshTokens(context.Background(), "claude-concurrent-pass")
			normalDone <- refreshOutcome{token: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "claude-concurrent-pass")
			forcedDone <- refreshOutcome{token: tok, err: err}
		}()
		<-forcedJoined

		if httpCalls.Load() != 0 {
			close(probeRelease)
			t.Fatalf("HTTP calls before probe release = %d, want 0", httpCalls.Load())
		}

		close(probeRelease)
		normalOut := <-normalDone
		forcedOut := <-forcedDone

		if normalOut.err != nil || normalOut.token == nil || normalOut.token.AccessToken != "claude-shared-access" {
			t.Fatalf("normal outcome = %+v, want claude-shared-access", normalOut)
		}
		if forcedOut.err != nil || forcedOut.token == nil || forcedOut.token.AccessToken != "claude-shared-access" {
			t.Fatalf("forced outcome = %+v, want claude-shared-access", forcedOut)
		}
		if got := httpCalls.Load(); got != 1 {
			t.Fatalf("HTTP token exchange calls = %d, want 1", got)
		}
	})

	t.Run("deferred_probe_allows_forced_caller_to_retry_once", func(t *testing.T) {
		resetClaudeRefreshState()
		t.Cleanup(resetClaudeRefreshState)

		previous := ReadClaudeSystemState
		t.Cleanup(func() { ReadClaudeSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 1)
		claudeRefreshGroup.SetTestHooks(func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			}
		}, nil)

		var probeCalls atomic.Int32
		ReadClaudeSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
		}

		var httpCalls atomic.Int32
		auth := &ClaudeAuth{
			httpClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case RefreshTokenURL:
						httpCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-forced-retry-access","refresh_token":"claude-forced-retry-refresh","expires_in":28800}`)),
							Request:    req,
						}, nil
					case ProfileURL:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
							Request:    req,
						}, nil
					default:
						return nil, fmt.Errorf("unexpected OAuth request URL %s", req.URL)
					}
				}),
			},
		}

		type refreshOutcome struct {
			token *ClaudeTokenData
			err   error
		}
		normalDone := make(chan refreshOutcome, 1)
		forcedDone := make(chan refreshOutcome, 1)

		go func() {
			tok, err := auth.RefreshTokens(context.Background(), "claude-concurrent-defer")
			normalDone <- refreshOutcome{token: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "claude-concurrent-defer")
			forcedDone <- refreshOutcome{token: tok, err: err}
		}()
		<-forcedJoined

		close(probeRelease)
		normalOut := <-normalDone
		forcedOut := <-forcedDone

		if !errors.Is(normalOut.err, ErrClaudeRefreshDeferred) {
			t.Fatalf("normal outcome err = %v, want ErrClaudeRefreshDeferred", normalOut.err)
		}
		if forcedOut.err != nil || forcedOut.token == nil || forcedOut.token.AccessToken != "claude-forced-retry-access" {
			t.Fatalf("forced outcome = %+v, want claude-forced-retry-access", forcedOut)
		}
		if got := httpCalls.Load(); got != 1 {
			t.Fatalf("HTTP token exchange calls = %d, want 1", got)
		}
		if got := probeCalls.Load(); got != 1 {
			t.Fatalf("readiness probe calls = %d, want 1", got)
		}
	})

	t.Run("staggered_forced_waiters_after_deferred_probe_share_single_http_call", func(t *testing.T) {
		resetClaudeRefreshState()
		t.Cleanup(resetClaudeRefreshState)

		previous := ReadClaudeSystemState
		t.Cleanup(func() { ReadClaudeSystemState = previous })

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		forcedJoined := make(chan struct{}, 2)
		secondPaused := make(chan struct{})
		secondRelease := make(chan struct{})

		var wakeCount atomic.Int32
		claudeRefreshGroup.SetTestHooks(
			func(_ string, skipReadiness bool) {
				if skipReadiness {
					forcedJoined <- struct{}{}
				}
			},
			func(_ string, skipReadiness bool) {
				if skipReadiness && wakeCount.Add(1) == 2 {
					close(secondPaused)
					<-secondRelease
				}
			},
		)

		var probeCalls atomic.Int32
		ReadClaudeSystemState = func(context.Context) ([]byte, error) {
			if probeCalls.Add(1) == 1 {
				close(probeEntered)
				<-probeRelease
			}
			return []byte("Current System Capabilities are: CPU Network\nCurrent Power State: 2\n"), nil
		}

		var httpCalls atomic.Int32
		auth := &ClaudeAuth{
			httpClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case RefreshTokenURL:
						httpCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"claude-forced-staggered-access","refresh_token":"claude-forced-staggered-refresh","expires_in":28800}`)),
							Request:    req,
						}, nil
					case ProfileURL:
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`)),
							Request:    req,
						}, nil
					default:
						return nil, fmt.Errorf("unexpected OAuth request URL %s", req.URL)
					}
				}),
			},
		}

		type refreshOutcome struct {
			token *ClaudeTokenData
			err   error
		}
		normalDone := make(chan refreshOutcome, 1)
		forced1Done := make(chan refreshOutcome, 1)
		forced2Done := make(chan refreshOutcome, 1)

		go func() {
			tok, err := auth.RefreshTokens(context.Background(), "claude-concurrent-staggered")
			normalDone <- refreshOutcome{token: tok, err: err}
		}()
		<-probeEntered

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "claude-concurrent-staggered")
			forced1Done <- refreshOutcome{token: tok, err: err}
		}()
		<-forcedJoined

		go func() {
			tok, err := auth.RefreshTokens(baseauth.WithSkipRefreshReadiness(context.Background()), "claude-concurrent-staggered")
			forced2Done <- refreshOutcome{token: tok, err: err}
		}()
		<-forcedJoined

		close(probeRelease)
		normalOut := <-normalDone
		if !errors.Is(normalOut.err, ErrClaudeRefreshDeferred) {
			close(secondRelease)
			t.Fatalf("normal outcome err = %v, want ErrClaudeRefreshDeferred", normalOut.err)
		}

		<-secondPaused
		var firstOut refreshOutcome
		var secondChan chan refreshOutcome
		select {
		case firstOut = <-forced1Done:
			secondChan = forced2Done
		case firstOut = <-forced2Done:
			secondChan = forced1Done
		}
		if firstOut.err != nil || firstOut.token == nil || firstOut.token.AccessToken != "claude-forced-staggered-access" {
			close(secondRelease)
			t.Fatalf("first forced outcome = %+v, want claude-forced-staggered-access", firstOut)
		}
		if got := claudeRefreshGroup.InFlightCount(); got != 0 {
			close(secondRelease)
			t.Fatalf("InFlightCount after first forced completion = %d, want 0", got)
		}

		close(secondRelease)
		secondOut := <-secondChan
		if secondOut.err != nil || secondOut.token == nil || secondOut.token.AccessToken != "claude-forced-staggered-access" {
			t.Fatalf("second forced outcome = %+v, want claude-forced-staggered-access", secondOut)
		}
		if got := httpCalls.Load(); got != 1 {
			t.Fatalf("HTTP token exchange calls = %d, want 1", got)
		}
		if got := probeCalls.Load(); got != 1 {
			t.Fatalf("readiness probe calls = %d, want 1", got)
		}
	})
}
