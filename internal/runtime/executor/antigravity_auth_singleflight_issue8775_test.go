package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestIssue8775EnsureAICodeAccessTokenCancelDoesNotHangOrAbortPeer(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }

		var calls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://oauth2.googleapis.com/token" {
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			}
			calls.Add(1)
			select {
			case started <- req.Context():
			default:
			}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-release:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-shared-8775","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					Request:    req,
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:                "cred-issue8775-aicode",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"refresh_token": "rt-issue8775-aicode",
				"access_token":  "broad-issue8775-aicode",
			},
		}

		ctxA, cancelA := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
		defer cancelA()
		ctxB := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

		type callResult struct {
			token string
			err   error
		}
		resACh := make(chan callResult, 1)
		resBCh := make(chan callResult, 1)
		var wg sync.WaitGroup
		defer func() {
			unblock()
			wg.Wait()
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, errTok := exec.ensureAICodeAccessToken(ctxA, auth)
			resACh <- callResult{token: tok, err: errTok}
		}()

		flightCtx := <-started

		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, errTok := exec.ensureAICodeAccessToken(ctxB, auth)
			resBCh <- callResult{token: tok, err: errTok}
		}()
		synctest.Wait()

		if got := calls.Load(); got != 1 {
			t.Errorf("singleflight /token calls before cancel = %d, want 1", got)
		}

		cancelA()
		synctest.Wait()

		select {
		case resA := <-resACh:
			if !errors.Is(resA.err, context.Canceled) {
				t.Errorf("canceled caller err = %v, want context.Canceled", resA.err)
			}
		default:
			t.Errorf("canceled caller remained blocked on aicodeRefreshGroup instead of returning context.Canceled immediately")
		}

		if errFlight := flightCtx.Err(); errFlight != nil {
			t.Errorf("shared aicode /token flight context canceled after single caller cancel: %v", errFlight)
		}

		unblock()
		synctest.Wait()

		resB := <-resBCh
		if resB.err != nil || resB.token != "aicode-shared-8775" {
			t.Errorf("peer caller = (%q, %v), want (aicode-shared-8775, nil)", resB.token, resB.err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("total /token calls = %d, want 1", got)
		}
	})
}

func TestIssue8775EnsureAICodeAccessTokenRespectsShorterCallerDeadline(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }

		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			select {
			case started <- req.Context():
			default:
			}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-release:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-late-8775","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					Request:    req,
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:                "cred-issue8775-deadline",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"refresh_token": "rt-issue8775-deadline",
				"access_token":  "broad-issue8775-deadline",
			},
		}

		baseCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		shortCtx, cancelShort := context.WithTimeout(baseCtx, antigravityCreditsHintRefreshTimeout)
		defer cancelShort()

		errCh := make(chan error, 1)
		var wg sync.WaitGroup
		defer func() {
			unblock()
			wg.Wait()
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errTok := exec.ensureAICodeAccessToken(shortCtx, auth)
			errCh <- errTok
		}()

		flightCtx := <-started
		time.Sleep(antigravityCreditsHintRefreshTimeout)
		synctest.Wait()

		select {
		case errGot := <-errCh:
			if !errors.Is(errGot, context.DeadlineExceeded) {
				t.Errorf("caller error at 5s deadline = %v, want context.DeadlineExceeded", errGot)
			}
		default:
			t.Errorf("caller with %s deadline remained blocked waiting on 30s detached aicode flight", antigravityCreditsHintRefreshTimeout)
		}

		if errFlight := flightCtx.Err(); errFlight != nil {
			t.Errorf("detached shared aicode flight expired at caller 5s deadline: %v", errFlight)
		}
	})
}

func TestIssue8775EnsureAICodeAccessTokenPreCanceledSkipsFlight(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	origHook := antigravityAICodeFlightRegisteredHook
	t.Cleanup(func() { antigravityAICodeFlightRegisteredHook = origHook })
	var registered atomic.Int32
	antigravityAICodeFlightRegisteredHook = func(_ string) {
		registered.Add(1)
	}

	var calls atomic.Int32
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"unexpected-8775","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			Request:    req,
		}, nil
	})

	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:                "cred-issue8775-precancel",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"refresh_token": "rt-issue8775-precancel",
			"access_token":  "broad-issue8775-precancel",
		},
	}

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
	cancel()

	tok, errTok := exec.ensureAICodeAccessToken(ctx, auth)
	if !errors.Is(errTok, context.Canceled) || tok != "" {
		t.Fatalf("ensureAICodeAccessToken(pre-canceled) = (%q, %v), want (empty, context.Canceled)", tok, errTok)
	}
	if got := registered.Load(); got != 0 {
		t.Fatalf("pre-canceled caller registered %d singleflight calls, want 0", got)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("pre-canceled caller triggered %d /token calls, want 0", got)
	}
}

func TestIssue8775DiscoverProjectIDCancelDoesNotHangOrAbortPeer(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }

		var calls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.Contains(req.URL.Path, "loadCodeAssist") {
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			}
			calls.Add(1)
			select {
			case started <- req.Context():
			default:
			}
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-release:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"discovered-proj-8775","paidTier":{"id":"tier-8775","availableCredits":[]}}`)),
					Request:    req,
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:                "cred-issue8775-proj",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"refresh_token": "rt-issue8775-proj",
				"access_token":  "broad-issue8775-proj",
			},
		}

		ctxA, cancelA := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
		defer cancelA()
		ctxB := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))

		type callResult struct {
			projectID string
			err       error
		}
		resACh := make(chan callResult, 1)
		resBCh := make(chan callResult, 1)
		var wg sync.WaitGroup
		defer func() {
			unblock()
			wg.Wait()
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			pid, errProj := exec.discoverProjectIDForV1Internal(ctxA, auth, "broad-issue8775-proj")
			resACh <- callResult{projectID: pid, err: errProj}
		}()

		flightCtx := <-started

		wg.Add(1)
		go func() {
			defer wg.Done()
			pid, errProj := exec.discoverProjectIDForV1Internal(ctxB, auth, "broad-issue8775-proj")
			resBCh <- callResult{projectID: pid, err: errProj}
		}()
		synctest.Wait()

		if got := calls.Load(); got != 1 {
			t.Errorf("singleflight loadCodeAssist calls before cancel = %d, want 1", got)
		}

		cancelA()
		synctest.Wait()

		select {
		case resA := <-resACh:
			if !errors.Is(resA.err, context.Canceled) {
				t.Errorf("canceled caller err = %v, want context.Canceled", resA.err)
			}
		default:
			t.Errorf("canceled caller remained blocked on aicodeProjectDiscoveryGroup instead of returning context.Canceled immediately")
		}

		if errFlight := flightCtx.Err(); errFlight != nil {
			t.Errorf("shared project discovery flight context canceled after single caller cancel: %v", errFlight)
		}

		unblock()
		synctest.Wait()

		resB := <-resBCh
		if resB.err != nil || resB.projectID != "discovered-proj-8775" {
			t.Errorf("peer caller = (%q, %v), want (discovered-proj-8775, nil)", resB.projectID, resB.err)
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("total loadCodeAssist calls = %d, want 1", got)
		}
	})
}

func TestIssue8775RefreshTokenWithOptionsPreCanceledSkipsOAuthFlight(t *testing.T) {
	t.Run("direct_refresh_pre_canceled_ctx", func(t *testing.T) {
		var calls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return issue6199AntigravityJSONResponse(req, `{"access_token":"unexpected-8775","expires_in":3600}`), nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := issue6199AntigravityAuth(t.Name(), "rt-issue8775-direct-precancel")
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
		cancel()

		_, errRefresh := exec.Refresh(ctx, auth)
		if !errors.Is(errRefresh, context.Canceled) {
			t.Fatalf("Refresh(pre-canceled) error = %v, want context.Canceled", errRefresh)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("pre-canceled Refresh triggered %d OAuth calls, want 0", got)
		}
	})

	t.Run("detached_ctx_with_pre_canceled_requestCtx", func(t *testing.T) {
		var calls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return issue6199AntigravityJSONResponse(req, `{"access_token":"unexpected-8775","expires_in":3600}`), nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		auth := issue6199AntigravityAuth(t.Name(), "rt-issue8775-req-precancel")
		reqCtx, cancelReq := context.WithCancel(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport)))
		cancelReq()
		detachedCtx := detachedAntigravityCredentialContext(reqCtx)

		_, errRefresh := exec.refreshTokenWithOptions(detachedCtx, auth, reqCtx, false)
		if !errors.Is(errRefresh, context.Canceled) {
			t.Fatalf("refreshTokenWithOptions(pre-canceled requestCtx) error = %v, want context.Canceled", errRefresh)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("pre-canceled requestCtx triggered %d OAuth calls, want 0", got)
		}
	})
}

func TestIssue8775ManagerLazyDiscoveryPreFlightDeadlineDoesNotRecordFailure(t *testing.T) {
	t.Run("pre_flight_deadline_exceeded_leaves_credential_healthy", func(t *testing.T) {
		var oauthCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://oauth2.googleapis.com/token" {
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			}
			oauthCalls.Add(1)
			return issue6199AntigravityJSONResponse(req, `{"access_token":"fresh-after-deadline-8775","expires_in":3600}`), nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{RefreshMode: "lazy"},
		}
		manager := cliproxyauth.NewManager(nil, nil, nil)
		manager.SetConfig(cfg)
		manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
		exec := NewAntigravityExecutor(cfg)
		manager.RegisterExecutor(exec)

		auth := issue6199AntigravityAuth("ag-issue8775-lazy-preflight", "rt-issue8775-lazy-preflight")
		registered, errReg := manager.Register(context.Background(), auth)
		if errReg != nil {
			t.Fatalf("Register auth: %v", errReg)
		}

		baseCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		expiredCtx, cancelExpired := context.WithDeadline(baseCtx, time.Now().Add(-time.Second))
		defer cancelExpired()

		updated, errRefresh := manager.RefreshExpiredAntigravityForDiscovery(expiredCtx, registered)
		if !errors.Is(errRefresh, context.DeadlineExceeded) || updated != nil {
			t.Fatalf("RefreshExpiredAntigravityForDiscovery(expired) = (%#v, %v), want (nil, context.DeadlineExceeded)", updated, errRefresh)
		}
		if got := oauthCalls.Load(); got != 0 {
			t.Fatalf("pre-flight expired discovery triggered %d OAuth calls, want 0", got)
		}

		gotAuth, exists := manager.GetByID(registered.ID)
		if !exists || gotAuth == nil {
			t.Fatalf("auth %s missing from manager after pre-flight deadline", registered.ID)
		}
		if gotAuth.Unavailable || gotAuth.Status != cliproxyauth.StatusActive {
			t.Fatalf("auth state after pre-flight deadline = (Unavailable=%v, Status=%q), want (false, active)", gotAuth.Unavailable, gotAuth.Status)
		}
		if gotAuth.LastError != nil || gotAuth.RefreshError != nil {
			t.Fatalf("auth errors after pre-flight deadline = (LastError=%#v, RefreshError=%#v), want (nil, nil)", gotAuth.LastError, gotAuth.RefreshError)
		}
		if !gotAuth.NextRefreshAfter.IsZero() {
			t.Fatalf("NextRefreshAfter after pre-flight deadline = %s, want zero (no failure backoff)", gotAuth.NextRefreshAfter)
		}

		// A subsequent non-expired discovery refresh must succeed immediately without hitting failure backoff.
		refreshed, errNext := manager.RefreshExpiredAntigravityForDiscovery(baseCtx, gotAuth)
		if errNext != nil || refreshed == nil {
			t.Fatalf("follow-up RefreshExpiredAntigravityForDiscovery() = (%#v, %v), want success", refreshed, errNext)
		}
		if got := metaStringValue(refreshed.Metadata, "access_token"); got != "fresh-after-deadline-8775" {
			t.Fatalf("follow-up access_token = %q, want fresh-after-deadline-8775", got)
		}
		if got := oauthCalls.Load(); got != 1 {
			t.Fatalf("total OAuth calls = %d, want 1", got)
		}
	})

	t.Run("in_flight_shared_oauth_timeout_records_failure_backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{}, 1)
			var oauthCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://oauth2.googleapis.com/token" {
					return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
				}
				oauthCalls.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{RefreshMode: "lazy"},
			}
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
			exec := NewAntigravityExecutor(cfg)
			manager.RegisterExecutor(exec)

			auth := issue6199AntigravityAuth("ag-issue8775-lazy-timeout", "rt-issue8775-lazy-timeout")
			registered, errReg := manager.Register(context.Background(), auth)
			if errReg != nil {
				t.Fatalf("Register auth: %v", errReg)
			}

			baseCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			errCh := make(chan error, 1)
			go func() {
				_, errRefresh := manager.RefreshExpiredAntigravityForDiscovery(baseCtx, registered)
				errCh <- errRefresh
			}()

			<-started
			time.Sleep(antigravityCredentialAcquisitionTimeout)
			synctest.Wait()

			errRefresh := <-errCh
			if !errors.Is(errRefresh, context.DeadlineExceeded) {
				t.Fatalf("in-flight OAuth timeout error = %v, want context.DeadlineExceeded", errRefresh)
			}
			if got := oauthCalls.Load(); got != 1 {
				t.Fatalf("in-flight OAuth timeout calls = %d, want 1", got)
			}

			gotAuth, exists := manager.GetByID(registered.ID)
			if !exists || gotAuth == nil {
				t.Fatalf("auth %s missing from manager after in-flight OAuth timeout", registered.ID)
			}
			if !gotAuth.Unavailable || gotAuth.RefreshError == nil || gotAuth.NextRefreshAfter.IsZero() {
				t.Fatalf("auth after real 30s OAuth timeout = (Unavailable=%v, RefreshError=%#v, NextRefreshAfter=%s), want recorded failure backoff", gotAuth.Unavailable, gotAuth.RefreshError, gotAuth.NextRefreshAfter)
			}
		})
	})
}
