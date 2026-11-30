package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestMintAICodeAccessTokenDownscopedFormAndCache(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	baseTime := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	currentNow := baseTime
	origNow := antigravityNow
	antigravityNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	t.Cleanup(func() { antigravityNow = origNow })
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		currentNow = currentNow.Add(d)
		clockMu.Unlock()
	}

	var calls atomic.Int32
	var formsMu sync.Mutex
	var capturedForms []url.Values

	inFlightStarted := make(chan struct{}, 1)
	releaseFirstFlight := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", req.Method)
		}
		if req.URL.String() != "https://oauth2.googleapis.com/token" {
			t.Errorf("URL = %q, want https://oauth2.googleapis.com/token", req.URL.String())
		}
		if got := req.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", got)
		}
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		form, errParse := url.ParseQuery(string(body))
		if errParse != nil {
			return nil, errParse
		}
		formsMu.Lock()
		capturedForms = append(capturedForms, form)
		formsMu.Unlock()

		n := calls.Add(1)
		if n == 1 && blockFirst.Load() {
			select {
			case inFlightStarted <- struct{}{}:
			default:
			}
			<-releaseFirstFlight
		}

		tokenVal := "aicode-tok-" + form.Get("refresh_token") + "-" + string(rune('0'+n))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tokenVal + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	exec := NewAntigravityExecutor(&config.Config{})

	authA := &cliproxyauth.Auth{
		ID:                "cred-a",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"refresh_token": "rt-a",
			"access_token":  "broad-a",
		},
	}

	// 1. Singleflight deduplication across concurrent callers for authA.
	const callers = 8
	var wg sync.WaitGroup
	results := make([]string, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = exec.ensureAICodeAccessToken(ctx, authA)
		}()
	}
	<-inFlightStarted
	close(releaseFirstFlight)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("singleflight /token calls = %d, want 1", got)
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i] != "aicode-tok-rt-a-1" {
			t.Fatalf("caller %d token = %q, want aicode-tok-rt-a-1", i, results[i])
		}
	}

	// Verify exact 5 form parameters on the first request.
	formsMu.Lock()
	firstForm := capturedForms[0]
	formsMu.Unlock()
	if len(firstForm) != 5 {
		t.Fatalf("form param count = %d (%v), want exact 5", len(firstForm), firstForm)
	}
	wantParams := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": "rt-a",
		"client_id":     antigravityClientID,
		"client_secret": antigravityClientSecret,
		"scope":         antigravity.AICodeScope,
	}
	for k, want := range wantParams {
		if got := firstForm.Get(k); got != want {
			t.Fatalf("form[%q] = %q, want %q", k, got, want)
		}
	}

	// 2. Subsequent call before safety window uses cache (0 extra /token hits).
	advanceClock(30 * time.Minute)
	tokCached, errCached := exec.ensureAICodeAccessToken(ctx, authA)
	if errCached != nil {
		t.Fatalf("cached ensureAICodeAccessToken error: %v", errCached)
	}
	if tokCached != "aicode-tok-rt-a-1" || calls.Load() != 1 {
		t.Fatalf("expected cache hit (tok=%q calls=%d)", tokCached, calls.Load())
	}

	// 3. Advancing into antigravityRequestTokenSafetyWindow triggers a refresh.
	advanceClock(26 * time.Minute) // total 56m elapsed out of 60m -> within 5m safety window
	tokRefreshed, errRefreshed := exec.ensureAICodeAccessToken(ctx, authA)
	if errRefreshed != nil {
		t.Fatalf("refreshed ensureAICodeAccessToken error: %v", errRefreshed)
	}
	if calls.Load() != 2 || tokRefreshed != "aicode-tok-rt-a-2" {
		t.Fatalf("expected refresh on expiry window (tok=%q calls=%d)", tokRefreshed, calls.Load())
	}

	// 4. Strict isolation across distinct credential authB.
	authB := &cliproxyauth.Auth{
		ID:                "cred-b",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"refresh_token": "rt-b",
			"access_token":  "broad-b",
		},
	}
	tokB, errB := exec.ensureAICodeAccessToken(ctx, authB)
	if errB != nil {
		t.Fatalf("authB ensureAICodeAccessToken error: %v", errB)
	}
	if calls.Load() != 3 || tokB != "aicode-tok-rt-b-3" {
		t.Fatalf("expected isolated mint for authB (tok=%q calls=%d)", tokB, calls.Load())
	}

	// 5. In-place replacement via RegistrationEpoch increment invalidates cached entry.
	authAReplacedEpoch := authA.Clone()
	authAReplacedEpoch.RegistrationEpoch = 2
	tokEpoch2, errEpoch2 := exec.ensureAICodeAccessToken(ctx, authAReplacedEpoch)
	if errEpoch2 != nil {
		t.Fatalf("epoch-2 ensureAICodeAccessToken error: %v", errEpoch2)
	}
	if calls.Load() != 4 || tokEpoch2 != "aicode-tok-rt-a-4" {
		t.Fatalf("expected fresh mint after RegistrationEpoch bump (tok=%q calls=%d)", tokEpoch2, calls.Load())
	}

	// 6. Verify isolated HTTP/1.1 no-ALPN transport configuration for downscoped token minting.
	aicodeClient, cleanup := newAntigravityAICodeOAuthHTTPClient(context.Background(), &config.Config{}, authA)
	defer cleanup()
	tr, ok := aicodeClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("aicodeClient.Transport = %T, want *http.Transport", aicodeClient.Transport)
	}
	if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("aicode OAuth transport must be HTTP/1.1 only: ForceAttemptHTTP2=%v TLSNextProto=%#v", tr.ForceAttemptHTTP2, tr.TLSNextProto)
	}
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 0 {
		t.Fatalf("aicode OAuth transport must omit ALPN NextProtos: %#v", tr.TLSClientConfig)
	}
	if tr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("aicode OAuth transport MaxIdleConnsPerHost = %d, want -1", tr.MaxIdleConnsPerHost)
	}
}

func TestAICodeInsufficientScopeEntersCooldownAndFallsBackToCCPA(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	// Sub-check: IsAICodeInsufficientScopeError detector (including array-wrapped RPC errors).
	scopeCases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "oauth_invalid_scope_400",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_scope","error_description":"Some requested scopes were invalid."}`,
			want:   true,
		},
		{
			name:   "rpc_403_access_token_scope_insufficient",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}`,
			want:   true,
		},
		{
			name:   "array_wrapped_403_access_token_scope_insufficient",
			status: http.StatusForbidden,
			body:   `[{"error":{"code":403,"message":"Request had insufficient authentication scopes.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"googleapis.com"}]}}]`,
			want:   true,
		},
		{
			name:   "rpc_400_access_token_scope_insufficient",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   true,
		},
		{
			name:   "tos_violation_403_not_scope_error",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "500_not_scope_error",
			status: http.StatusInternalServerError,
			body:   `{"error":{"code":500,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   false,
		},
	}
	for _, tc := range scopeCases {
		if got := helps.IsAICodeInsufficientScopeError(tc.status, []byte(tc.body)); got != tc.want {
			t.Fatalf("IsAICodeInsufficientScopeError(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	baseTime := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	currentNow := baseTime
	origNow := antigravityNow
	antigravityNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	t.Cleanup(func() { antigravityNow = origNow })
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		currentNow = currentNow.Add(d)
		clockMu.Unlock()
	}

	var tokenHits atomic.Int32
	var returnScopeErr atomic.Bool
	returnScopeErr.Store(true)

	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		n := tokenHits.Add(1)
		if returnScopeErr.Load() {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_scope","error_description":"scope not granted"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"recovered-aicode-tok-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
		}, nil
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	exec := NewAntigravityExecutor(&config.Config{})

	authA := &cliproxyauth.Auth{
		ID:                "legacy-cred-a",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"refresh_token": "rt-legacy-a",
		},
	}

	// First attempt hits /token, gets invalid_scope -> enters cooldown & returns errAICodeScopeMissing.
	_, errFirst := exec.ensureAICodeAccessToken(ctx, authA)
	if !errors.Is(errFirst, errAICodeScopeMissing) {
		t.Fatalf("first ensureAICodeAccessToken err = %v, want errAICodeScopeMissing", errFirst)
	}
	if got := tokenHits.Load(); got != 1 {
		t.Fatalf("tokenHits = %d, want 1", got)
	}

	// Second attempt during cooldown MUST return errAICodeScopeMissing with ZERO network calls.
	advanceClock(antigravityAICodeScopeCooldownDuration / 2)
	_, errDuringCooldown := exec.ensureAICodeAccessToken(ctx, authA)
	if !errors.Is(errDuringCooldown, errAICodeScopeMissing) {
		t.Fatalf("during-cooldown err = %v, want errAICodeScopeMissing", errDuringCooldown)
	}
	if got := tokenHits.Load(); got != 1 {
		t.Fatalf("tokenHits during cooldown = %d, want 1 (zero extra /token hits)", got)
	}

	// Another credential authB is completely isolated from authA's cooldown.
	returnScopeErr.Store(false)
	authB := &cliproxyauth.Auth{
		ID:                "fresh-cred-b",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"refresh_token": "rt-fresh-b",
		},
	}
	tokB, errB := exec.ensureAICodeAccessToken(ctx, authB)
	if errB != nil || tokB == "" {
		t.Fatalf("authB ensureAICodeAccessToken = (%q, %v), want valid token", tokB, errB)
	}
	if got := tokenHits.Load(); got != 2 {
		t.Fatalf("tokenHits after authB = %d, want 2", got)
	}

	// Advancing clock past cooldown lets authA re-probe and recover.
	advanceClock(antigravityAICodeScopeCooldownDuration)
	tokRecovered, errRecovered := exec.ensureAICodeAccessToken(ctx, authA)
	if errRecovered != nil || tokRecovered == "" {
		t.Fatalf("recovered ensureAICodeAccessToken = (%q, %v), want valid token", tokRecovered, errRecovered)
	}
	if got := tokenHits.Load(); got != 3 {
		t.Fatalf("tokenHits after cooldown recovery = %d, want 3", got)
	}

	// Explicit markAICodeScopeMissing (simulating downstream 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT)
	// must evict the cached token and enter cooldown immediately.
	exec.markAICodeScopeMissing(authA, antigravityNow())
	_, errAfterMark := exec.ensureAICodeAccessToken(ctx, authA)
	if !errors.Is(errAfterMark, errAICodeScopeMissing) {
		t.Fatalf("after markAICodeScopeMissing err = %v, want errAICodeScopeMissing", errAfterMark)
	}
	if got := tokenHits.Load(); got != 3 {
		t.Fatalf("tokenHits after markAICodeScopeMissing = %d, want 3", got)
	}

	// After cooldown expires again, evicted cached token must NOT be returned; fresh mint occurs.
	advanceClock(antigravityAICodeScopeCooldownDuration + time.Second)
	tokReMinted, errReMinted := exec.ensureAICodeAccessToken(ctx, authA)
	if errReMinted != nil || tokReMinted == "" || tokReMinted == tokRecovered {
		t.Fatalf("re-minted token = (%q, %v), want fresh token distinct from %q", tokReMinted, errReMinted, tokRecovered)
	}
	if got := tokenHits.Load(); got != 4 {
		t.Fatalf("tokenHits after re-mint = %d, want 4", got)
	}
}

func TestAntigravityAICodeStrictSingleScopeAndOneHourCooldown(t *testing.T) {
	if antigravity.AICodeScopeMissingCooldown != time.Hour {
		t.Fatalf("antigravity.AICodeScopeMissingCooldown = %v, want 1h", antigravity.AICodeScopeMissingCooldown)
	}
	if antigravityAICodeScopeCooldownDuration != time.Hour {
		t.Fatalf("antigravityAICodeScopeCooldownDuration = %v, want 1h", antigravityAICodeScopeCooldownDuration)
	}

	cases := []struct {
		name         string
		respBody     string
		wantScopeErr bool
		wantCooldown bool
		wantAnyError bool
	}{
		{
			name:         "multi_scope_rejected_as_missing_scope",
			respBody:     `{"access_token":"broad-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/aicode"}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "missing_scope_rejected_as_missing_scope",
			respBody:     `{"access_token":"no-scope-tok","expires_in":3600}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "wrong_single_scope_rejected_as_missing_scope",
			respBody:     `{"access_token":"wrong-scope-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform"}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "zero_expires_in_rejected",
			respBody:     `{"access_token":"zero-exp-tok","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode"}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "negative_expires_in_rejected",
			respBody:     `{"access_token":"neg-exp-tok","expires_in":-60,"scope":"https://www.googleapis.com/auth/aicode"}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "empty_access_token_rejected",
			respBody:     `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`,
			wantScopeErr: true,
			wantCooldown: true,
			wantAnyError: true,
		},
		{
			name:         "exact_single_aicode_scope_accepted",
			respBody:     `{"access_token":"valid-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`,
			wantScopeErr: false,
			wantCooldown: false,
			wantAnyError: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)

			baseTime := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
			var clockMu sync.Mutex
			currentNow := baseTime
			origNow := antigravityNow
			antigravityNow = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return currentNow
			}
			t.Cleanup(func() { antigravityNow = origNow })

			var tokenHits atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				tokenHits.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.respBody)),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{
				ID:                "scope-gate-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata:          map[string]any{"refresh_token": "rt-" + tc.name},
			}

			tok, errMint := exec.ensureAICodeAccessToken(ctx, auth)
			if tc.wantAnyError {
				if errMint == nil {
					t.Fatalf("ensureAICodeAccessToken() = (%q, nil), want error", tok)
				}
				if tc.wantScopeErr && !errors.Is(errMint, errAICodeScopeMissing) {
					t.Fatalf("ensureAICodeAccessToken() err = %v, want errAICodeScopeMissing", errMint)
				}
				if !tc.wantScopeErr && errors.Is(errMint, errAICodeScopeMissing) {
					t.Fatalf("ensureAICodeAccessToken() err = %v, must NOT be errAICodeScopeMissing", errMint)
				}
			} else {
				if errMint != nil || tok != "valid-aicode-tok" {
					t.Fatalf("ensureAICodeAccessToken() = (%q, %v), want (valid-aicode-tok, nil)", tok, errMint)
				}
			}

			if tc.wantCooldown {
				if !exec.isInAICodeScopeCooldown(auth, baseTime.Add(59*time.Minute+59*time.Second)) {
					t.Fatal("expected cooldown active at 59m59s (< 1h)")
				}
				clockMu.Lock()
				currentNow = baseTime.Add(59*time.Minute + 59*time.Second)
				clockMu.Unlock()
				if _, errDuring := exec.ensureAICodeAccessToken(ctx, auth); !errors.Is(errDuring, errAICodeScopeMissing) {
					t.Fatalf("at 59m59s err = %v, want errAICodeScopeMissing", errDuring)
				}
				if tokenHits.Load() != 1 {
					t.Fatalf("tokenHits at 59m59s = %d, want 1", tokenHits.Load())
				}
				if exec.isInAICodeScopeCooldown(auth, baseTime.Add(time.Hour+time.Second)) {
					t.Fatal("expected cooldown expired at 1h+1s")
				}
			} else if exec.isInAICodeScopeCooldown(auth, baseTime) {
				t.Fatal("unexpected scope cooldown armed")
			}
		})
	}
}
