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
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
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
		"client_id":     antigravity.ClientID,
		"client_secret": antigravity.ClientSecret,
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
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 1 || tr.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("aicode OAuth transport must advertise ALPN [http/1.1]: %#v", tr.TLSClientConfig)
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
			name:   "rpc_400_unstructured_message_not_scope_error",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   false,
		},
		{
			name:   "rpc_400_structured_errorinfo_scope_insufficient",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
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
	if antigravityAICodeScopeCooldownDuration != antigravity.AICodeScopeMissingCooldown {
		t.Fatalf("antigravityAICodeScopeCooldownDuration = %v, want %v", antigravityAICodeScopeCooldownDuration, antigravity.AICodeScopeMissingCooldown)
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
			wantAnyError: true,
		},
		{
			name:         "negative_expires_in_rejected",
			respBody:     `{"access_token":"neg-exp-tok","expires_in":-60,"scope":"https://www.googleapis.com/auth/aicode"}`,
			wantAnyError: true,
		},
		{
			name:         "empty_access_token_rejected",
			respBody:     `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`,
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

type boundedTestBodyReader struct {
	remaining int
	readTotal int
}

func (r *boundedTestBodyReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.readTotal += n
	return n, nil
}

func (r *boundedTestBodyReader) Close() error {
	return nil
}

func TestRefreshTokenSingleFlightBounded1MiBAndPreRTTExpiry(t *testing.T) {
	t.Run("rejects_over_1MiB_oauth_refresh_response_without_unbounded_read", func(t *testing.T) {
		reader := &boundedTestBodyReader{remaining: (2 << 20)}
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       reader,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "cred-refresh-oversize",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-oversize"},
		}

		_, errRefresh := exec.refreshTokenSingleFlight(ctx, auth, "rt-oversize")
		if errRefresh == nil {
			t.Fatal("refreshTokenSingleFlight(>1MiB) error = nil, want error")
		}
		var sErr statusErr
		if !errors.As(errRefresh, &sErr) || sErr.code != http.StatusBadGateway || !sErr.credentialScoped {
			t.Fatalf("refreshTokenSingleFlight(>1MiB) err = %#v, want credentialScoped 502 statusErr", errRefresh)
		}
		if reader.readTotal > antigravityOAuthTokenMaxResponseBytes+1 {
			t.Fatalf("reader.readTotal = %d, want <= %d", reader.readTotal, antigravityOAuthTokenMaxResponseBytes+1)
		}
	})

	t.Run("accepts_exact_1MiB_oauth_refresh_response", func(t *testing.T) {
		prefix := `{"access_token":"exact-1mib-tok","expires_in":3600,"token_type":"Bearer"`
		payload := prefix + strings.Repeat(" ", antigravityOAuthTokenMaxResponseBytes-len(prefix)-1) + "}"
		if len(payload) != antigravityOAuthTokenMaxResponseBytes {
			t.Fatalf("payload len = %d, want %d", len(payload), antigravityOAuthTokenMaxResponseBytes)
		}
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(payload)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "cred-refresh-exact-1mib",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-exact-1mib"},
		}

		tokenResp, errRefresh := exec.refreshTokenSingleFlight(ctx, auth, "rt-exact-1mib")
		if errRefresh != nil {
			t.Fatalf("refreshTokenSingleFlight(exact 1MiB) error = %v, want nil", errRefresh)
		}
		if tokenResp == nil || tokenResp.AccessToken != "exact-1mib-tok" || tokenResp.ExpiresIn != 3600 {
			t.Fatalf("refreshTokenSingleFlight(exact 1MiB) = %#v, want access_token=exact-1mib-tok expires_in=3600", tokenResp)
		}
	})

	t.Run("computes_expiry_from_pre_RTT_antigravityNow_on_both_oauth_paths", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		baseTime := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		currentNow := baseTime
		origNow := antigravityNow
		antigravityNow = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		t.Cleanup(func() { antigravityNow = origNow })

		const rtt = 45 * time.Second
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			// Advance the injected clock during RTT so post-RTT timestamps differ visibly.
			clockMu.Lock()
			currentNow = currentNow.Add(rtt)
			clockMu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"pre-rtt-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(&config.Config{})

		// 1) Standard OAuth refreshTokenWithOptions stamps pre-RTT timestamp & expired.
		authBroad := &cliproxyauth.Auth{
			ID:       "cred-pre-rtt-broad",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-pre-rtt-broad"},
		}
		updated, errBroad := exec.refreshTokenWithOptions(ctx, authBroad, ctx, false)
		if errBroad != nil {
			t.Fatalf("refreshTokenWithOptions() error = %v", errBroad)
		}
		if gotTS, _ := updated.Metadata["timestamp"].(int64); gotTS != baseTime.UnixMilli() {
			t.Fatalf("timestamp = %d, want pre-RTT %d", gotTS, baseTime.UnixMilli())
		}
		wantExpired := baseTime.Add(time.Hour).Format(time.RFC3339)
		if gotExp, _ := updated.Metadata["expired"].(string); gotExp != wantExpired {
			t.Fatalf("expired = %q, want pre-RTT %q", gotExp, wantExpired)
		}

		// 2) Downscoped ensureAICodeAccessToken caches pre-RTT expiry.
		clockMu.Lock()
		secondStart := currentNow
		clockMu.Unlock()
		authAI := &cliproxyauth.Auth{
			ID:       "cred-pre-rtt-aicode",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-pre-rtt-aicode"},
		}
		tok, errAI := exec.ensureAICodeAccessToken(ctx, authAI)
		if errAI != nil || tok != "pre-rtt-tok" {
			t.Fatalf("ensureAICodeAccessToken() = (%q, %v), want (pre-rtt-tok, nil)", tok, errAI)
		}
		cacheKey := antigravityAICodeCacheKey(authAI)
		aicodeTokenCacheMu.Lock()
		entry, ok := aicodeAccessTokenCache.Get(cacheKey)
		aicodeTokenCacheMu.Unlock()
		if !ok {
			t.Fatal("expected cached aicode token entry")
		}
		wantAIExpiry := secondStart.Add(time.Hour)
		if !entry.expiresAt.Equal(wantAIExpiry) {
			t.Fatalf("cached aicode expiresAt = %v, want pre-RTT %v", entry.expiresAt, wantAIExpiry)
		}
	})
}

func TestInvalidateAICodeAccessTokenCompareAndDeleteAndRefreshClear(t *testing.T) {
	t.Run("compare_and_delete_preserves_newer_and_empty_evicts_unconditionally", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "cred-inv-cas",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-inv-cas"},
		}
		key := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(key, "tok-new", antigravityNow().Add(time.Hour))

		// Stale token mismatch must NOT evict concurrently minted fresher token.
		exec.invalidateAICodeAccessToken(auth, "tok-old")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "tok-new" {
			t.Fatalf("stale invalidation clobbered fresher token: (%q, %v)", got, ok)
		}

		// Exact match evicts cached entry.
		exec.invalidateAICodeAccessToken(auth, "tok-new")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); ok || got != "" {
			t.Fatalf("exact invalidation failed to evict entry: (%q, %v)", got, ok)
		}

		// Empty failedToken unconditionally evicts cached entry.
		setAICodeCachedToken(key, "tok-unconditional", antigravityNow().Add(time.Hour))
		exec.invalidateAICodeAccessToken(auth, "")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); ok || got != "" {
			t.Fatalf("unconditional invalidation failed to evict entry: (%q, %v)", got, ok)
		}
	})

	t.Run("applyAntigravityUpstreamError_401_evicts_aicode_cache_and_prevents_stale_replay", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var tokenCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			n := tokenCalls.Add(1)
			body := `{"access_token":"fresh-after-401-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "cred-inv-401",
			Provider: "antigravity",
			Metadata: map[string]any{"refresh_token": "rt-inv-401"},
		}
		key := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(key, "poisoned-aicode-tok", antigravityNow().Add(time.Hour))

		// Request-only policy error on 401 must not evict healthy cached token.
		policyBody := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`)
		_ = exec.applyAntigravityUpstreamError(ctx, auth, "gemini-4-carbon-high", false, antigravityReasoningReplayScope{}, http.StatusUnauthorized, nil, policyBody, "poisoned-aicode-tok")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "poisoned-aicode-tok" {
			t.Fatalf("request-only 401 policy error evicted cached token: (%q, %v)", got, ok)
		}

		// Broad-token 401 (no failedAICodeToken) must NOT evict the cached aicode token.
		_ = exec.applyAntigravityUpstreamError(ctx, auth, "gemini-4-carbon-high", false, antigravityReasoningReplayScope{}, http.StatusUnauthorized, nil, []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "poisoned-aicode-tok" {
			t.Fatalf("broad-token 401 unexpectedly evicted aicode token: (%q, %v)", got, ok)
		}

		// Stale aicode token 401 must NOT clobber a different fresher cached aicode token.
		_ = exec.applyAntigravityUpstreamError(ctx, auth, "gemini-4-carbon-high", false, antigravityReasoningReplayScope{}, http.StatusUnauthorized, nil, []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), "older-stale-aicode-tok")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "poisoned-aicode-tok" {
			t.Fatalf("mismatched 401 failedAICodeToken clobbered fresher token: (%q, %v)", got, ok)
		}

		// Matching aicode 401 MUST evict cached aicode token so the next request mints fresh.
		_ = exec.applyAntigravityUpstreamError(ctx, auth, "gemini-4-carbon-high", false, antigravityReasoningReplayScope{}, http.StatusUnauthorized, nil, []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`), "poisoned-aicode-tok")
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); ok || got != "" {
			t.Fatalf("401 upstream error left stale aicode token cached: (%q, %v)", got, ok)
		}
		freshTok, errMint := exec.ensureAICodeAccessToken(ctx, auth)
		if errMint != nil || freshTok != "fresh-after-401-1" || tokenCalls.Load() != 1 {
			t.Fatalf("post-401 ensureAICodeAccessToken = (%q, %v) calls=%d, want (fresh-after-401-1, nil) calls=1", freshTok, errMint, tokenCalls.Load())
		}
	})

	t.Run("execute_v1alpha_final_401_preserves_concurrent_fresh_mint_and_evicts_matching", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newAntigravity401TestAuth("auth-aicode-exec-cas", "", "outer-broad-tok", "rt-aicode-exec-cas")
		key := antigravityAICodeCacheKey(auth)

		// Subcase 1: Request retries once after 401; while attempt 2 (carrying aicode-mid-T2)
		// is in flight, a peer caches aicode-fresh-T3. Attempt 2's final 401 must NOT
		// clobber aicode-fresh-T3 during applyAntigravityUpstreamError.
		setAICodeCachedToken(key, "aicode-old-T1", antigravityNow().Add(time.Hour))
		var upstreamCalls atomic.Int32
		var injectPeerMint atomic.Bool
		injectPeerMint.Store(true)
		var mintSeq atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				n := mintSeq.Add(1)
				tok := "aicode-mid-T2"
				if n >= 2 {
					tok = "aicode-match-T4"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tok + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:generateContent":
				n := upstreamCalls.Add(1)
				if n == 2 && injectPeerMint.Load() {
					setAICodeCachedToken(key, "aicode-fresh-T3", antigravityNow().Add(time.Hour))
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"invalid token"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		_, errExec1 := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec1 == nil {
			t.Fatal("Execute() error = nil, want 401 failure")
		}
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "aicode-fresh-T3" {
			t.Fatalf("stale final 401 clobbered concurrently cached token: got=(%q, %v), want (aicode-fresh-T3, true)", got, ok)
		}

		// Subcase 2: When no newer token is cached, final 401 carrying the currently
		// cached token (aicode-match-T4) MUST evict it from aicodeAccessTokenCache.
		injectPeerMint.Store(false)
		upstreamCalls.Store(0)
		_, errExec2 := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec2 == nil {
			t.Fatal("second Execute() error = nil, want 401 failure")
		}
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); ok || got != "" {
			t.Fatalf("matching final 401 left rejected token cached: got=(%q, %v)", got, ok)
		}
	})

	t.Run("countTokens_broad_401_does_not_evict_aicode_cache", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("auth-count-401", "https://ag-count-401.test", "broad-oauth-tok", "rt-count-401")
		key := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(key, "healthy-aicode-tok", antigravityNow().Add(time.Hour))

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				// Simulate refresh failure so CountTokens finishes on the broad 401 error path
				// without a successful broad refresh intentionally clearing stale aicode cache.
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"temporarily_unavailable"}`)),
				}, nil
			case "https://ag-count-401.test/v1internal:countTokens":
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected CountTokens URL: %s", req.URL.String())
				return nil, nil
			}
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		_, errCount := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"count me"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount == nil {
			t.Fatal("CountTokens() error = nil, want 401 failure")
		}
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); !ok || got != "healthy-aicode-tok" {
			t.Fatalf("broad-token CountTokens 401 evicted healthy aicode token: got=(%q, %v)", got, ok)
		}
	})

	t.Run("broad_Refresh_clears_stale_aicode_token_under_unchanged_refresh_token", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		var broadCalls, aicodeCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			form, errParse := url.ParseQuery(string(body))
			if errParse != nil {
				return nil, errParse
			}
			if form.Get("scope") == antigravity.AICodeScope {
				n := aicodeCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-aicode-after-refresh-` + string(rune('0'+n)) + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			broadCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-broad-tok","expires_in":3600}`)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "cred-inv-refresh",
			Provider: "antigravity",
			Metadata: map[string]any{
				"refresh_token": "rt-inv-refresh-unchanged",
				"project_id":    "proj-inv-refresh",
			},
		}
		key := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(key, "dead-aicode-tok", antigravityNow().Add(time.Hour))

		refreshed, errRefresh := exec.Refresh(ctx, auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if broadCalls.Load() != 1 {
			t.Fatalf("broadCalls = %d, want 1", broadCalls.Load())
		}
		if got, ok := getFreshAICodeCachedToken(key, "", antigravityNow()); ok || got != "" {
			t.Fatalf("broad Refresh left stale aicode token cached: (%q, %v)", got, ok)
		}

		freshAI, errAI := exec.ensureAICodeAccessToken(ctx, refreshed)
		if errAI != nil || freshAI != "fresh-aicode-after-refresh-1" || aicodeCalls.Load() != 1 {
			t.Fatalf("post-Refresh ensureAICodeAccessToken = (%q, %v) aicodeCalls=%d, want (fresh-aicode-after-refresh-1, nil) aicodeCalls=1", freshAI, errAI, aicodeCalls.Load())
		}
	})
}

func TestAntigravityOAuthTokenNon2xxAllowlistsErrorFields(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	const oauthErrBody = `{"error":"invalid_grant","error_description":"Token has been revoked ya29.a0AfB_tokSecret","refresh_token":"unprefixed-refresh-secret-value","debug_secret":"sensitive-extra"}`
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(oauthErrBody)),
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "cred-oauth-allowlist",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "rt-allowlist-check",
		},
	}

	t.Run("exchangeAICodeAccessToken preserves error code and excludes extra JSON fields", func(t *testing.T) {
		_, errEx := exec.exchangeAICodeAccessToken(ctx, auth, "rt-allowlist-check")
		if errEx == nil {
			t.Fatal("exchangeAICodeAccessToken() error = nil, want non-nil")
		}
		msg := errEx.Error()
		if !strings.Contains(msg, "invalid_grant") || !strings.Contains(msg, "Token has been revoked") {
			t.Fatalf("exchangeAICodeAccessToken() error missing allowlisted fields: %q", msg)
		}
		for _, leaked := range []string{"unprefixed-refresh-secret-value", "sensitive-extra", "ya29.a0AfB_tokSecret"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("exchangeAICodeAccessToken() error leaked %q: %q", leaked, msg)
			}
		}
	})

	t.Run("refreshTokenSingleFlight preserves error code and excludes extra JSON fields", func(t *testing.T) {
		_, errRef := exec.refreshTokenSingleFlight(ctx, auth, "rt-allowlist-check")
		if errRef == nil {
			t.Fatal("refreshTokenSingleFlight() error = nil, want non-nil")
		}
		msg := errRef.Error()
		if !strings.Contains(msg, "invalid_grant") || !strings.Contains(msg, "Token has been revoked") {
			t.Fatalf("refreshTokenSingleFlight() error missing allowlisted fields: %q", msg)
		}
		for _, leaked := range []string{"unprefixed-refresh-secret-value", "sensitive-extra", "ya29.a0AfB_tokSecret"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("refreshTokenSingleFlight() error leaked %q: %q", leaked, msg)
			}
		}
	})
}

func TestAntigravityOAuth403PreservesInternalPolicyClassificationWhileAllowlistingMessage(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	const appealURL = "https://accounts.google.com/appeal?plt=PRIVATE_APPEAL_PLT_999"
	const appealText = "Submit appeal"

	callPaths := []struct {
		name string
		call func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error
	}{
		{
			name: "refreshTokenSingleFlight",
			call: func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error {
				_, errRef := exec.refreshTokenSingleFlight(ctx, auth, "rt-policy-check")
				return errRef
			},
		},
		{
			name: "exchangeAICodeAccessToken",
			call: func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error {
				_, errEx := exec.exchangeAICodeAccessToken(ctx, auth, "rt-policy-check")
				return errEx
			},
		},
	}

	for _, cp := range callPaths {
		t.Run(cp.name+"/403 TOS_VIOLATION only in error.details preserves typed flags and appeal metadata without leaking secrets", func(t *testing.T) {
			for _, tc := range []struct {
				name string
				body string
			}{
				{
					name: "standard_403_rpc",
					body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Access denied ya29.a0AfB_tosSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]},"refresh_token":"opaque-tos-refresh-secret"}`,
				},
				{
					name: "details_only_without_code_or_status",
					body: `{"error":{"message":"Access denied ya29.a0AfB_tosSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]},"refresh_token":"opaque-tos-refresh-secret"}`,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					})
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
					exec := NewAntigravityExecutor(&config.Config{})
					auth := &cliproxyauth.Auth{ID: "cred-oauth-tos", Provider: "antigravity"}

					errCall := cp.call(exec, ctx, auth)
					if errCall == nil {
						t.Fatal("expected error, got nil")
					}
					var sErr statusErr
					if !errors.As(errCall, &sErr) {
						t.Fatalf("error type = %T (%v), want statusErr", errCall, errCall)
					}
					if !sErr.IsTerminalTOSViolation() || !sErr.IsCredentialScoped() || !sErr.IsRequestStop() {
						t.Fatalf("TOS statusErr flags = (tos=%v cred=%v stop=%v), want (true, true, true)",
							sErr.IsTerminalTOSViolation(), sErr.IsCredentialScoped(), sErr.IsRequestStop())
					}
					if sErr.ErrorCode() != "tos_violation" {
						t.Fatalf("ErrorCode() = %q, want tos_violation", sErr.ErrorCode())
					}
					meta := sErr.TOSAppealMetadata()
					if meta["tos_appeal_url"] != appealURL || meta["tos_appeal_url_text"] != appealText {
						t.Fatalf("TOSAppealMetadata() = %+v, want url=%q text=%q", meta, appealURL, appealText)
					}
					if !cliproxyauth.IsTOSViolationError(errCall) {
						t.Fatal("cliproxyauth.IsTOSViolationError(err) = false, want true")
					}
					resErr := cliproxyauth.ResultErrorFromError(errCall)
					if resErr == nil || resErr.Code != "tos_violation" || resErr.Metadata["tos_appeal_url"] != appealURL {
						t.Fatalf("ResultErrorFromError() = %+v, want tos_violation + appeal metadata", resErr)
					}
					pubMsg := errCall.Error()
					for _, leaked := range []string{"ya29.a0AfB_tosSecret", "PRIVATE_APPEAL_PLT_999", "opaque-tos-refresh-secret", "refresh_token"} {
						if strings.Contains(pubMsg, leaked) {
							t.Fatalf("public Error() leaked %q: %q", leaked, pubMsg)
						}
					}
				})
			}
		})

		t.Run(cp.name+"/403 VALIDATION_REQUIRED only in error.details preserves classification without leaking secrets", func(t *testing.T) {
			body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify account ya29.a0AfB_valSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]},"refresh_token":"opaque-val-refresh-secret"}`
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "cred-oauth-val", Provider: "antigravity"}

			errCall := cp.call(exec, ctx, auth)
			if errCall == nil {
				t.Fatal("expected error, got nil")
			}
			var sErr statusErr
			if !errors.As(errCall, &sErr) {
				t.Fatalf("error type = %T (%v), want statusErr", errCall, errCall)
			}
			if sErr.IsTerminalTOSViolation() {
				t.Fatal("VALIDATION_REQUIRED unexpectedly marked IsTerminalTOSViolation() = true")
			}
			if !sErr.IsCredentialScoped() || sErr.ErrorCode() != "validation_required" {
				t.Fatalf("VALIDATION_REQUIRED statusErr = (cred=%v code=%q), want (true, validation_required)",
					sErr.IsCredentialScoped(), sErr.ErrorCode())
			}
			if !cliproxyauth.IsAntigravityValidationRequiredError(errCall) {
				t.Fatal("cliproxyauth.IsAntigravityValidationRequiredError(err) = false, want true")
			}
			resErr := cliproxyauth.ResultErrorFromError(errCall)
			if resErr == nil || !cliproxyauth.IsAntigravityValidationRequiredError(resErr) {
				t.Fatalf("ResultErrorFromError() = %+v, want IsAntigravityValidationRequiredError == true", resErr)
			}
			pubMsg := errCall.Error()
			for _, leaked := range []string{"ya29.a0AfB_valSecret", "opaque-val-refresh-secret", "refresh_token"} {
				if strings.Contains(pubMsg, leaked) {
					t.Fatalf("public Error() leaked %q: %q", leaked, pubMsg)
				}
			}
		})

		t.Run(cp.name+"/403 AI_POLICY_REQUIRED only in error.details preserves request-terminal classification without leaking secrets", func(t *testing.T) {
			body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Policy required ya29.a0AfB_polSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]},"refresh_token":"opaque-pol-refresh-secret"}`
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "cred-oauth-pol", Provider: "antigravity"}

			errCall := cp.call(exec, ctx, auth)
			if errCall == nil {
				t.Fatal("expected error, got nil")
			}
			var sErr statusErr
			if !errors.As(errCall, &sErr) {
				t.Fatalf("error type = %T (%v), want statusErr", errCall, errCall)
			}
			if !sErr.IsRequestStop() || !sErr.IsRequestScoped() || sErr.IsCredentialScoped() {
				t.Fatalf("AI_POLICY_REQUIRED statusErr = (stop=%v reqScoped=%v credScoped=%v), want (true, true, false)",
					sErr.IsRequestStop(), sErr.IsRequestScoped(), sErr.IsCredentialScoped())
			}
			pubMsg := errCall.Error()
			for _, leaked := range []string{"ya29.a0AfB_polSecret", "opaque-pol-refresh-secret", "refresh_token"} {
				if strings.Contains(pubMsg, leaked) {
					t.Fatalf("public Error() leaked %q: %q", leaked, pubMsg)
				}
			}
		})
	}
}

func TestAntigravityOAuthNumericStatusDoesNotLeakInPublicError(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	const numericStatusBody = `{"error":{"status":123456789}}`

	for _, tc := range []struct {
		name       string
		httpStatus int
		call       func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error
	}{
		{
			name:       "exchangeAICodeAccessToken_http200_inband",
			httpStatus: http.StatusOK,
			call: func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error {
				_, errEx := exec.exchangeAICodeAccessToken(ctx, auth, "rt-num-200")
				return errEx
			},
		},
		{
			name:       "exchangeAICodeAccessToken_http400_non2xx",
			httpStatus: http.StatusBadRequest,
			call: func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error {
				_, errEx := exec.exchangeAICodeAccessToken(ctx, auth, "rt-num-400")
				return errEx
			},
		},
		{
			name:       "refreshTokenSingleFlight_http400_non2xx",
			httpStatus: http.StatusBadRequest,
			call: func(exec *AntigravityExecutor, ctx context.Context, auth *cliproxyauth.Auth) error {
				_, errRef := exec.refreshTokenSingleFlight(ctx, auth, "rt-num-refresh")
				return errRef
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.httpStatus,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(numericStatusBody)),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec := NewAntigravityExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "cred-num-status-" + tc.name, Provider: "antigravity"}

			errCall := tc.call(exec, ctx, auth)
			if errCall == nil {
				t.Fatal("expected error, got nil")
			}
			pubMsg := errCall.Error()
			if strings.TrimSpace(pubMsg) == "" {
				t.Fatal("expected non-empty generic fallback diagnostic")
			}
			if strings.Contains(pubMsg, "123456789") || strings.Contains(pubMsg, "status=123456789") {
				t.Fatalf("public Error() leaked numeric status: %q", pubMsg)
			}
		})
	}
}

func TestManagerForceRefreshAntigravity_PreservesDetailsOnly403TOSAndValidationWithoutSecretLeak(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	const appealURL = "https://accounts.google.com/appeal?plt=PRIVATE_MGR_APPEAL_PLT_777"
	const appealText = "Submit appeal"

	t.Run("403 TOS_VIOLATION only in error.details updates Auth TOS state and metadata without leaking secrets", func(t *testing.T) {
		body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Access denied ya29.a0AfB_mgrTosSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + appealURL + `","appeal_url_link_text":"` + appealText + `"}}]},"refresh_token":"opaque-mgr-tos-refresh-secret"}`
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		manager := cliproxyauth.NewManager(nil, nil, nil)
		manager.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
		cred := &cliproxyauth.Auth{
			ID:       "cred-mgr-refresh-tos",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "initial-access-tok",
				"refresh_token": "rt-mgr-tos-details-only",
				"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		_, errRefresh := manager.ForceRefreshAuth(ctx, cred.ID)
		if errRefresh == nil {
			t.Fatal("ForceRefreshAuth() = nil, want 403 TOS error")
		}
		updated, ok := manager.GetByID(cred.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() missing credential after refresh failure")
		}
		if !updated.Disabled || updated.Status != cliproxyauth.StatusDisabled || !updated.Unavailable || updated.StatusMessage != "tos_violation" {
			t.Fatalf("auth TOS state = (disabled=%v status=%q unavail=%v statusMsg=%q), want disabled/tos_violation",
				updated.Disabled, updated.Status, updated.Unavailable, updated.StatusMessage)
		}
		if !cliproxyauth.HasAntigravityTOSViolation(updated) {
			t.Fatal("HasAntigravityTOSViolation() = false, want true")
		}
		if updated.LastError == nil || updated.LastError.HTTPStatus != http.StatusForbidden || updated.LastError.Code != "tos_violation" || !cliproxyauth.IsTOSViolationError(updated.LastError) {
			t.Fatalf("LastError = %+v, want 403 tos_violation", updated.LastError)
		}
		if updated.RefreshError == nil || updated.RefreshError.HTTPStatus != http.StatusForbidden || updated.RefreshError.Code != "tos_violation" || !cliproxyauth.IsTOSViolationError(updated.RefreshError) {
			t.Fatalf("RefreshError = %+v, want 403 tos_violation", updated.RefreshError)
		}
		if updated.LastError.Metadata["tos_appeal_url"] != appealURL || updated.LastError.Metadata["tos_appeal_url_text"] != appealText {
			t.Fatalf("LastError.Metadata = %+v, want appeal metadata preserved", updated.LastError.Metadata)
		}
		if updated.RefreshError.Metadata["tos_appeal_url"] != appealURL || updated.RefreshError.Metadata["tos_appeal_url_text"] != appealText {
			t.Fatalf("RefreshError.Metadata = %+v, want appeal metadata preserved", updated.RefreshError.Metadata)
		}
		if reason, _ := updated.Metadata["disabled_reason"].(string); reason != "TOS_VIOLATION" {
			t.Fatalf("Metadata[disabled_reason] = %q, want TOS_VIOLATION", reason)
		}
		if gotURL, _ := updated.Metadata["tos_appeal_url"].(string); gotURL != appealURL {
			t.Fatalf("Metadata[tos_appeal_url] = %q, want %q", gotURL, appealURL)
		}
		if gotText, _ := updated.Metadata["tos_appeal_url_text"].(string); gotText != appealText {
			t.Fatalf("Metadata[tos_appeal_url_text] = %q, want %q", gotText, appealText)
		}
		for _, pub := range []string{errRefresh.Error(), updated.LastError.Message, updated.RefreshError.Message} {
			for _, leaked := range []string{"ya29.a0AfB_mgrTosSecret", "PRIVATE_MGR_APPEAL_PLT_777", "opaque-mgr-tos-refresh-secret", "refresh_token"} {
				if strings.Contains(pub, leaked) {
					t.Fatalf("public message leaked %q: %q", leaked, pub)
				}
			}
		}
	})

	t.Run("403 VALIDATION_REQUIRED only in error.details preserves validation classification without leaking secrets", func(t *testing.T) {
		body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify account ya29.a0AfB_mgrValSecret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]},"refresh_token":"opaque-mgr-val-refresh-secret"}`
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		manager := cliproxyauth.NewManager(nil, nil, nil)
		manager.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
		cred := &cliproxyauth.Auth{
			ID:       "cred-mgr-refresh-val",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "initial-access-tok",
				"refresh_token": "rt-mgr-val-details-only",
				"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
		}
		if _, errReg := manager.Register(ctx, cred); errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}

		_, errRefresh := manager.ForceRefreshAuth(ctx, cred.ID)
		if errRefresh == nil {
			t.Fatal("ForceRefreshAuth() = nil, want 403 VALIDATION_REQUIRED error")
		}
		updated, ok := manager.GetByID(cred.ID)
		if !ok || updated == nil {
			t.Fatal("GetByID() missing credential after refresh failure")
		}
		if updated.Disabled || cliproxyauth.HasAntigravityTOSViolation(updated) {
			t.Fatalf("VALIDATION_REQUIRED unexpectedly marked credential as TOS disabled: disabled=%v", updated.Disabled)
		}
		if updated.LastError == nil || updated.LastError.HTTPStatus != http.StatusForbidden || updated.LastError.Code != "validation_required" || !cliproxyauth.IsAntigravityValidationRequiredError(updated.LastError) {
			t.Fatalf("LastError = %+v, want 403 validation_required", updated.LastError)
		}
		if updated.RefreshError == nil || updated.RefreshError.HTTPStatus != http.StatusForbidden || updated.RefreshError.Code != "validation_required" || !cliproxyauth.IsAntigravityValidationRequiredError(updated.RefreshError) {
			t.Fatalf("RefreshError = %+v, want 403 validation_required", updated.RefreshError)
		}
		for _, pub := range []string{errRefresh.Error(), updated.LastError.Message, updated.RefreshError.Message} {
			for _, leaked := range []string{"ya29.a0AfB_mgrValSecret", "opaque-mgr-val-refresh-secret", "refresh_token"} {
				if strings.Contains(pub, leaked) {
					t.Fatalf("public message leaked %q: %q", leaked, pub)
				}
			}
		}
	})
}
