package claude

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewAnthropicHttpClientDoesNotSetRequestTimeout(t *testing.T) {
	if got := NewAnthropicHttpClient(nil).Timeout; got != 0 {
		t.Fatalf("HTTP client timeout = %s, want zero", got)
	}
}

func TestRefreshTokenExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, raw := range []string{`3600`, `"3600"`} {
		if got := refreshTokenExpiry([]byte(`{"refresh_token_expires_in":`+raw+`}`), now); got != "2026-01-01T01:00:00Z" {
			t.Fatalf("expiry for %s = %q", raw, got)
		}
	}
	for _, raw := range []string{`null`, `0`, `-1`, `"bad"`, `9223372036854775807`} {
		if got := refreshTokenExpiry([]byte(`{"refresh_token_expires_in":`+raw+`}`), now); got != "" {
			t.Fatalf("unexpected expiry for %s: %q", raw, got)
		}
	}
}

func TestRefreshTokens_UsesIndependentTimeout(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	cancelCaller()
	var requestDeadline time.Time
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var ok bool
				requestDeadline, ok = req.Context().Deadline()
				if !ok {
					t.Fatal("refresh request has no deadline")
				}
				if errContext := req.Context().Err(); errContext != nil {
					t.Fatalf("refresh request context is already done: %v", errContext)
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":"probe"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokens(callerCtx, "independent-timeout-token")
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if requestDeadline.IsZero() || !requestDeadline.After(time.Now()) {
		t.Fatalf("refresh deadline = %v, want a future deadline", requestDeadline)
	}
}

// jsonResponse builds a canned control-plane response for the fake transport.
func jsonResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
		Request:    req,
	}
}

func TestExchangeCodeForTokensPersistsUpstreamAccountAndDevicePool(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case TokenURL:
					if req.Method != http.MethodPost {
						t.Fatalf("token request = %s %s, want POST %s", req.Method, req.URL, TokenURL)
					}
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"token_type":"Bearer",
						"expires_in":3600,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"user@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
					}`), nil
				case ProfileURL:
					return jsonResponse(req, `{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
					}`), nil
				case RolesURL:
					return jsonResponse(req, `{"roles":[]}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}
	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want OAuth response account", bundle.TokenData.AccountUUID)
	}
	if bundle.TokenData.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || bundle.TokenData.OrganizationName != "Example Org" {
		t.Fatalf("organization = %q/%q, want OAuth response organization", bundle.TokenData.OrganizationUUID, bundle.TokenData.OrganizationName)
	}
	if len(bundle.DeviceIDs) != ClaudeDevicePoolSize {
		t.Fatalf("device pool length = %d, want %d", len(bundle.DeviceIDs), ClaudeDevicePoolSize)
	}
	storage := auth.CreateTokenStorage(bundle)
	if storage.AccountUUID != bundle.TokenData.AccountUUID || storage.OrganizationUUID != bundle.TokenData.OrganizationUUID {
		t.Fatalf("storage account identity = %#v, want bundle identity", storage)
	}
	if len(storage.DeviceIDs) != ClaudeDevicePoolSize {
		t.Fatalf("storage device pool length = %d, want %d", len(storage.DeviceIDs), ClaudeDevicePoolSize)
	}
}

func TestExchangeCodeForTokensUsesNative220ControlPlaneShape(t *testing.T) {
	var order []string
	headers := make(map[string]http.Header)
	var tokenBody []byte
	state := strings.Repeat("Ab9-_", 8) + "AbA"

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				order = append(order, req.URL.String())
				headers[req.URL.String()] = req.Header.Clone()
				if !req.Close {
					t.Fatalf("%s request Close = false, want true", req.URL)
				}
				switch req.URL.String() {
				case TokenURL:
					if req.URL.Host != "platform.claude.com" {
						t.Fatalf("exchange host = %q, want platform.claude.com", req.URL.Host)
					}
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						t.Fatal(errRead)
					}
					tokenBody = body
					return jsonResponse(req, `{"access_token":"access","refresh_token":"refresh","expires_in":28800}`), nil
				case ProfileURL, RolesURL:
					if req.Method != http.MethodGet {
						t.Fatalf("%s method = %s, want GET", req.URL, req.Method)
					}
					if req.URL.String() == ProfileURL {
						return jsonResponse(req, `{
							"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
							"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}
						}`), nil
					}
					return jsonResponse(req, `{"roles":["claude_code_user"]}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(t.Context(), "auth-code", state, &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}

	wantOrder := []string{TokenURL, ProfileURL, RolesURL}
	if len(order) != len(wantOrder) {
		t.Fatalf("request order = %v, want %v", order, wantOrder)
	}
	for i, want := range wantOrder {
		if order[i] != want {
			t.Fatalf("request order = %v, want %v", order, wantOrder)
		}
	}

	// Key order mirrors the captured native exchange body.
	wantBody := `{"grant_type":"authorization_code","code":"auth-code","redirect_uri":"` + RedirectURI + `","client_id":"` + ClientID + `","code_verifier":"verifier","state":"` + state + `"}`
	if got := string(tokenBody); got != wantBody {
		t.Fatalf("exchange body = %q, want %q", got, wantBody)
	}

	wantAxios := map[string]string{
		"Accept":          "application/json, text/plain, */*",
		"Content-Type":    "application/json",
		"User-Agent":      "axios/1.15.2",
		"Accept-Encoding": "gzip, compress, deflate, br",
		"Connection":      "close",
	}
	for _, endpoint := range wantOrder {
		for name, want := range wantAxios {
			if got := headers[endpoint].Get(name); got != want {
				t.Fatalf("%s %s = %q, want %q", endpoint, name, got, want)
			}
		}
	}
	if got := headers[TokenURL].Get("Authorization"); got != "" {
		t.Fatalf("exchange Authorization = %q, want unset", got)
	}
	for _, endpoint := range []string{ProfileURL, RolesURL} {
		if got := headers[endpoint].Get("Authorization"); got != "Bearer access" {
			t.Fatalf("%s Authorization = %q, want the freshly exchanged bearer token", endpoint, got)
		}
		if got := headers[endpoint].Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("%s Cache-Control = %q, want no-cache", endpoint, got)
		}
	}

	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want the companion profile account", bundle.TokenData.AccountUUID)
	}
	if bundle.TokenData.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || bundle.TokenData.OrganizationName != "Example Org" {
		t.Fatalf("organization = %q/%q, want the companion profile organization", bundle.TokenData.OrganizationUUID, bundle.TokenData.OrganizationName)
	}
	if bundle.TokenData.Email != "user@example.com" {
		t.Fatalf("email = %q, want the companion profile email", bundle.TokenData.Email)
	}
}

func TestExchangeCodeForTokensSurvivesCompanionLookupFailure(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == TokenURL {
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"expires_in":28800,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"token@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Token Org"}
					}`), nil
				}
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader(`{"error":"unavailable"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(t.Context(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("companion lookup failure must not fail login, got %v", errExchange)
	}
	if bundle.TokenData.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || bundle.TokenData.Email != "token@example.com" {
		t.Fatalf("token-response identity must survive companion failure, got %#v", bundle.TokenData)
	}
	if bundle.TokenData.OrganizationName != "Token Org" {
		t.Fatalf("organization = %q, want token-response organization", bundle.TokenData.OrganizationName)
	}
}

type errorReader struct {
	err error
}

func (r *errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func (r *errorReader) Close() error {
	return nil
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterResponseReadError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       &errorReader{err: io.ErrUnexpectedEOF},
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after a response decode/read error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterJSONDecodeError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`invalid json payload`)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after a JSON decode error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_DoesNotReplayAfterTransportError(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return nil, errors.New("connection reset by peer")
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "single-use-refresh-token", 3)
	if err == nil {
		t.Fatal("expected refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected one refresh attempt after an ambiguous transport error, got %d", got)
	}
}

func TestRefreshTokensWithRetry_429BlocksImmediateReplay(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var calls int32
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"error":"rate_limited"}`)),
					Header:     http.Header{"Retry-After": []string{"60"}},
					Request:    req,
				}, nil
			}),
		},
	}

	_, err := auth.RefreshTokensWithRetry(context.Background(), "dummy_refresh_token", 3)
	if err == nil {
		t.Fatalf("expected 429 refresh error")
	}
	if !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("expected status 429 in error, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 refresh attempt after 429, got %d", got)
	}

	_, err = auth.RefreshTokensWithRetry(context.Background(), "dummy_refresh_token", 3)
	if err == nil {
		t.Fatalf("expected immediate blocked refresh error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected blocked retry to avoid a second refresh call, got %d attempts", got)
	}
	if blockedUntil := claudeRefreshBlockedUntil("dummy_refresh_token"); !blockedUntil.After(time.Now()) {
		t.Fatalf("expected blocked-until timestamp to be set, got %v", blockedUntil)
	}
}

func TestRefreshTokens_DeduplicatesConcurrentRefresh(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	var tokenCalls int32
	var profileCalls int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					atomic.AddInt32(&tokenCalls, 1)
					once.Do(func() { close(started) })
					<-release
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(`{
							"access_token":"new-access",
							"refresh_token":"new-refresh",
							"token_type":"Bearer",
							"expires_in":3600,
							"scope":"user:profile user:inference"
						}`)),
						Header:  make(http.Header),
						Request: req,
					}, nil
				case ProfileURL:
					atomic.AddInt32(&profileCalls, 1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(`{
							"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"shared@example.com"},
							"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Shared Org"}
						}`)),
						Header:  make(http.Header),
						Request: req,
					}, nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	results := make(chan *ClaudeTokenData, 2)
	errs := make(chan error, 2)
	runRefresh := func() {
		td, err := auth.RefreshTokens(context.Background(), "shared-refresh-token")
		results <- td
		errs <- err
	}

	go runRefresh()
	go runRefresh()

	<-started
	time.Sleep(20 * time.Millisecond)
	if got := atomic.LoadInt32(&tokenCalls); got != 1 {
		t.Fatalf("expected concurrent refresh to share a single upstream call, got %d", got)
	}
	close(release)

	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("expected refresh to succeed, got %v", err)
		}
		td := <-results
		if td == nil || td.AccessToken != "new-access" {
			t.Fatalf("expected refreshed access token, got %#v", td)
		}
		if td.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
			t.Fatalf("account UUID = %q, want OAuth response account", td.AccountUUID)
		}
		if td.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || td.OrganizationName != "Shared Org" {
			t.Fatalf("organization = %q/%q, want OAuth response organization", td.OrganizationUUID, td.OrganizationName)
		}
	}
	if got := atomic.LoadInt32(&tokenCalls); got != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call, got %d", got)
	}
	if got := atomic.LoadInt32(&profileCalls); got != 1 {
		t.Fatalf("expected exactly 1 OAuth profile call, got %d", got)
	}
}

func TestRefreshTokensUsesNative220ControlPlaneShape(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	const refreshToken = "placeholder-refresh"
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					if req.Method != http.MethodPost {
						t.Fatalf("refresh method = %s, want POST", req.Method)
					}
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						t.Fatal(errRead)
					}
					wantBody := `{"client_id":"` + ClientID + `","grant_type":"refresh_token","refresh_token":"` + refreshToken + `","scope":"user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"}`
					if got := string(body); got != wantBody {
						t.Fatalf("refresh body = %q, want %q", got, wantBody)
					}
					wantHeaders := map[string]string{
						"Accept":          "application/json, text/plain, */*",
						"Content-Type":    "application/json",
						"User-Agent":      "axios/1.15.2",
						"Accept-Encoding": "gzip, compress, deflate, br",
						"Connection":      "close",
					}
					for name, want := range wantHeaders {
						if got := req.Header.Get(name); got != want {
							t.Fatalf("%s = %q, want %q", name, got, want)
						}
					}
					if !req.Close {
						t.Fatal("refresh request Close = false, want true")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"new-access","expires_in":3600}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				case ProfileURL:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: io.NopCloser(strings.NewReader(`{
							"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"shared@example.com"},
							"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Shared Org"}
						}`)),
						Header:  make(http.Header),
						Request: req,
					}, nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	tokenData, errRefresh := auth.RefreshTokens(t.Context(), refreshToken)
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if tokenData.RefreshToken != refreshToken {
		t.Fatalf("refresh token fallback = %q, want original placeholder", tokenData.RefreshToken)
	}
	if tokenData.AccountUUID == "" || tokenData.Email == "" || tokenData.OrganizationUUID == "" {
		t.Fatalf("profile identity was not populated: %#v", tokenData)
	}
}

func TestFetchOAuthProfile(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != ProfileURL {
					t.Fatalf("profile request = %s %s, want GET %s", req.Method, req.URL, ProfileURL)
				}
				if got := req.Header.Get("Authorization"); got != "Bearer test-access" {
					t.Fatalf("Authorization = %q, want bearer token", got)
				}
				wantHeaders := map[string]string{
					"Accept":          "application/json, text/plain, */*",
					"Content-Type":    "application/json",
					"Cache-Control":   "no-cache",
					"User-Agent":      "axios/1.15.2",
					"Accept-Encoding": "gzip, compress, deflate, br",
					"Connection":      "close",
				}
				for name, want := range wantHeaders {
					if got := req.Header.Get(name); got != want {
						t.Fatalf("%s = %q, want %q", name, got, want)
					}
				}
				if !req.Close {
					t.Fatal("profile request Close = false, want true")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(strings.NewReader(`{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Example Org",
							"organization_type":"claude_pro",
							"rate_limit_tier":"default_claude_pro"
						}
					}`)),
					Header:  make(http.Header),
					Request: req,
				}, nil
			}),
		},
	}

	profile, errProfile := auth.FetchOAuthProfile(context.Background(), "test-access")
	if errProfile != nil {
		t.Fatalf("FetchOAuthProfile() error = %v", errProfile)
	}
	if profile.Account.UUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || profile.Account.Email != "user@example.com" {
		t.Fatalf("account = %#v, want upstream profile account", profile.Account)
	}
	if profile.Organization.UUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || profile.Organization.Name != "Example Org" {
		t.Fatalf("organization = %#v, want upstream profile organization", profile.Organization)
	}
	if profile.Organization.OrganizationType != "claude_pro" || profile.Organization.RateLimitTier != "default_claude_pro" {
		t.Fatalf("organization plan = %q/%q, want claude_pro/default_claude_pro", profile.Organization.OrganizationType, profile.Organization.RateLimitTier)
	}
}

func TestUpdateTokenStoragePreservesAccountWhenRefreshOmitsIt(t *testing.T) {
	storage := &ClaudeTokenStorage{
		Email:            "user@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Example Org",
		OrganizationType: "claude_pro",
		RateLimitTier:    "default_claude_pro",
	}
	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{
		AccessToken:  "new-access",
		RefreshToken: "new-refresh",
		Expire:       "2099-01-01T00:00:00Z",
	})

	if storage.Email != "user@example.com" {
		t.Fatalf("email = %q, want preserved", storage.Email)
	}
	if storage.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account UUID = %q, want preserved", storage.AccountUUID)
	}
	if storage.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || storage.OrganizationName != "Example Org" {
		t.Fatalf("organization = %q/%q, want preserved", storage.OrganizationUUID, storage.OrganizationName)
	}
	if storage.OrganizationType != "claude_pro" || storage.RateLimitTier != "default_claude_pro" {
		t.Fatalf("plan metadata = %q/%q, want preserved", storage.OrganizationType, storage.RateLimitTier)
	}

	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{
		AccessToken:      "upgraded-access",
		RefreshToken:     "upgraded-refresh",
		OrganizationType: " claude_max ",
		RateLimitTier:    " default_claude_max_20x ",
		Expire:           "2099-01-02T00:00:00Z",
	})
	if storage.OrganizationType != "claude_max" || storage.RateLimitTier != "default_claude_max_20x" {
		t.Fatalf("upgraded plan metadata = %q/%q, want claude_max/default_claude_max_20x", storage.OrganizationType, storage.RateLimitTier)
	}
}

func TestExchangeCodeForTokensPersistsPlanMetadataToFile(t *testing.T) {
	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case TokenURL:
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"token_type":"Bearer",
						"expires_in":3600,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"max@example.com"},
						"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Max Org"}
					}`), nil
				case ProfileURL:
					return jsonResponse(req, `{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"max@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Max Org",
							"organization_type":"claude_max",
							"rate_limit_tier":"default_claude_max_20x"
						}
					}`), nil
				case RolesURL:
					return jsonResponse(req, `{"roles":[]}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}
	storage := auth.CreateTokenStorage(bundle)
	outPath := t.TempDir() + "/claude-max.json"
	if errSave := storage.SaveTokenToFile(outPath); errSave != nil {
		t.Fatalf("SaveTokenToFile() error = %v", errSave)
	}
	raw, errRead := os.ReadFile(outPath)
	if errRead != nil {
		t.Fatalf("ReadFile() error = %v", errRead)
	}
	var persisted map[string]any
	if errUnmarshal := json.Unmarshal(raw, &persisted); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if got := persisted["organization_type"]; got != "claude_max" {
		t.Fatalf("persisted organization_type = %#v, want claude_max", got)
	}
	if got := persisted["rate_limit_tier"]; got != "default_claude_max_20x" {
		t.Fatalf("persisted rate_limit_tier = %#v, want default_claude_max_20x", got)
	}

	// Verify optional plan fields are omitted from the saved JSON when absent upstream.
	plainStorage := &ClaudeTokenStorage{
		AccessToken:      "access",
		RefreshToken:     "refresh",
		Email:            "plain@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Plain Org",
		Expire:           "2099-01-01T00:00:00Z",
	}
	plainPath := t.TempDir() + "/claude-plain.json"
	if errSave := plainStorage.SaveTokenToFile(plainPath); errSave != nil {
		t.Fatalf("SaveTokenToFile(plain) error = %v", errSave)
	}
	plainRaw, errReadPlain := os.ReadFile(plainPath)
	if errReadPlain != nil {
		t.Fatalf("ReadFile(plain) error = %v", errReadPlain)
	}
	var plainPersisted map[string]any
	if errUnmarshal := json.Unmarshal(plainRaw, &plainPersisted); errUnmarshal != nil {
		t.Fatalf("Unmarshal(plain) error = %v", errUnmarshal)
	}
	if _, exists := plainPersisted["organization_type"]; exists {
		t.Fatalf("plain storage unexpectedly persisted organization_type: %#v", plainPersisted["organization_type"])
	}
	if _, exists := plainPersisted["rate_limit_tier"]; exists {
		t.Fatalf("plain storage unexpectedly persisted rate_limit_tier: %#v", plainPersisted["rate_limit_tier"])
	}
}

func TestRefreshTokensPopulatesPlanMetadataFromProfile(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					return jsonResponse(req, `{
						"access_token":"refreshed-access",
						"refresh_token":"refreshed-refresh",
						"token_type":"Bearer",
						"expires_in":3600
					}`), nil
				case ProfileURL:
					return jsonResponse(req, `{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"pro@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Pro Org",
							"organization_type":" claude_pro ",
							"rate_limit_tier":" default_claude_pro "
						}
					}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	td, errRefresh := auth.RefreshTokens(context.Background(), "refresh-token-plan-test")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if !td.ProfileResolved {
		t.Fatal("ProfileResolved = false, want true when profile lookup succeeded")
	}
	if td.OrganizationType != "claude_pro" || td.RateLimitTier != "default_claude_pro" {
		t.Fatalf("refreshed plan metadata = %q/%q, want claude_pro/default_claude_pro", td.OrganizationType, td.RateLimitTier)
	}
}

func TestRefreshTokensFallsBackToTokenResponsePlanWhenProfileFails(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case RefreshTokenURL:
					return jsonResponse(req, `{
						"access_token":"refreshed-access",
						"refresh_token":"refreshed-refresh",
						"token_type":"Bearer",
						"expires_in":3600,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"max@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Max Org",
							"organization_type":" claude_max ",
							"rate_limit_tier":" default_claude_max_5x "
						}
					}`), nil
				case ProfileURL:
					return &http.Response{
						StatusCode: http.StatusInternalServerError,
						Body:       io.NopCloser(strings.NewReader(`{"error":"upstream unavailable"}`)),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	td, errRefresh := auth.RefreshTokens(context.Background(), "refresh-token-fallback-plan-test")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if td.ProfileResolved {
		t.Fatal("ProfileResolved = true, want false when profile lookup failed")
	}
	if td.OrganizationType != "claude_max" || td.RateLimitTier != "default_claude_max_5x" {
		t.Fatalf("fallback plan metadata = %q/%q, want claude_max/default_claude_max_5x", td.OrganizationType, td.RateLimitTier)
	}
	if td.Email != "max@example.com" || td.AccountUUID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || td.OrganizationUUID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" {
		t.Fatalf("fallback token response identity was not preserved: %#v", td)
	}
}

func TestUpdateTokenStorageClearsOmittedPlanWhenProfileResolved(t *testing.T) {
	storage := &ClaudeTokenStorage{
		Email:            "user@example.com",
		AccountUUID:      "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		OrganizationUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		OrganizationName: "Example Org",
		OrganizationType: "claude_max",
		RateLimitTier:    "default_claude_max_20x",
	}

	// Authoritative profile response returns claude_pro without rate_limit_tier:
	// stale rate_limit_tier must be cleared instead of mixed with the new plan.
	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{
		AccessToken:      "downgraded-access",
		RefreshToken:     "downgraded-refresh",
		OrganizationType: "claude_pro",
		RateLimitTier:    "",
		ProfileResolved:  true,
		Expire:           "2099-01-03T00:00:00Z",
	})
	if storage.OrganizationType != "claude_pro" {
		t.Fatalf("OrganizationType = %q, want claude_pro", storage.OrganizationType)
	}
	if storage.RateLimitTier != "" {
		t.Fatalf("RateLimitTier = %q, want cleared empty string", storage.RateLimitTier)
	}
}

func TestRefreshAndExchangeProfileReplacesBothPlanFieldsAuthoritatively(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case TokenURL:
					return jsonResponse(req, `{
						"access_token":"access",
						"refresh_token":"refresh",
						"token_type":"Bearer",
						"expires_in":3600,
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email_address":"pro@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Org",
							"organization_type":"claude_max",
							"rate_limit_tier":"default_claude_max_20x"
						}
					}`), nil
				case ProfileURL:
					return jsonResponse(req, `{
						"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"pro@example.com"},
						"organization":{
							"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
							"name":"Org",
							"organization_type":"claude_pro"
						}
					}`), nil
				case RolesURL:
					return jsonResponse(req, `{"roles":[]}`), nil
				default:
					t.Fatalf("unexpected OAuth request URL %s", req.URL)
					return nil, nil
				}
			}),
		},
	}

	// Token response claims Max 20x, but authoritative profile reports Pro with no rate_limit_tier.
	td, errRefresh := auth.RefreshTokens(context.Background(), "refresh-authoritative-replace")
	if errRefresh != nil {
		t.Fatalf("RefreshTokens() error = %v", errRefresh)
	}
	if !td.ProfileResolved {
		t.Fatal("RefreshTokens() ProfileResolved = false, want true")
	}
	if td.OrganizationType != "claude_pro" || td.RateLimitTier != "" {
		t.Fatalf("RefreshTokens() plan = %q/%q, want claude_pro/empty", td.OrganizationType, td.RateLimitTier)
	}

	bundle, errExchange := auth.ExchangeCodeForTokens(context.Background(), "code", "state", &PKCECodes{CodeVerifier: "verifier"})
	if errExchange != nil {
		t.Fatalf("ExchangeCodeForTokens() error = %v", errExchange)
	}
	if !bundle.TokenData.ProfileResolved {
		t.Fatal("ExchangeCodeForTokens() ProfileResolved = false, want true")
	}
	if bundle.TokenData.OrganizationType != "claude_pro" || bundle.TokenData.RateLimitTier != "" {
		t.Fatalf("ExchangeCodeForTokens() plan = %q/%q, want claude_pro/empty", bundle.TokenData.OrganizationType, bundle.TokenData.RateLimitTier)
	}
}

func TestRefreshTokens_AccountOnHoldExposesStatusAndCode(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()

	tests := []struct {
		name       string
		statusCode int
		body       string
		wantStatus int
		wantCode   string
	}{
		{
			name:       "account_on_hold_with_restricted_uri",
			statusCode: http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_description": "account_on_hold", "error_uri": "https://claude.ai/restricted?ref=TS-12345"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "account_on_hold",
		},
		{
			name:       "restricted_uri_without_account_on_hold_description",
			statusCode: http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_description": "restricted", "error_uri": "https://claude.ai/restricted"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "account_on_hold",
		},
		{
			name:       "generic_invalid_grant_not_account_on_hold",
			statusCode: http.StatusBadRequest,
			body:       `{"error": "invalid_grant", "error_description": "Bad Request"}`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "",
		},
		{
			name:       "unstructured_plaintext_negation_not_account_on_hold",
			statusCode: http.StatusBadRequest,
			body:       "invalid_grant: token expired; not account_on_hold",
			wantStatus: http.StatusBadRequest,
			wantCode:   "",
		},
		{
			name:       "server_500_not_account_on_hold",
			statusCode: http.StatusInternalServerError,
			body:       `{"error": "invalid_grant", "error_description": "account_on_hold"}`,
			wantStatus: http.StatusInternalServerError,
			wantCode:   "",
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			auth := &ClaudeAuth{
				httpClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						attempts.Add(1)
						return &http.Response{
							StatusCode: tc.statusCode,
							Body:       io.NopCloser(strings.NewReader(tc.body)),
							Header:     make(http.Header),
							Request:    req,
						}, nil
					}),
				},
			}

			maxRetries := 3
			if tc.statusCode >= http.StatusInternalServerError {
				maxRetries = 1
			}
			_, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "rt-on-hold-"+string(rune('a'+i)), maxRetries)
			if errRefresh == nil {
				t.Fatal("RefreshTokensWithRetry() error = nil, want non-nil")
			}
			if tc.statusCode == http.StatusBadRequest && attempts.Load() != 1 {
				t.Fatalf("HTTP 400 refresh attempts = %d, want 1", attempts.Load())
			}

			var sc interface{ StatusCode() int }
			if !errors.As(errRefresh, &sc) || sc.StatusCode() != tc.wantStatus {
				t.Fatalf("StatusCode() = %v (present=%v), want %d", func() int {
					if sc == nil {
						return 0
					}
					return sc.StatusCode()
				}(), sc != nil, tc.wantStatus)
			}

			var ec interface{ ErrorCode() string }
			gotCode := ""
			if errors.As(errRefresh, &ec) && ec != nil {
				gotCode = ec.ErrorCode()
			}
			if gotCode != tc.wantCode {
				t.Fatalf("ErrorCode() = %q, want %q", gotCode, tc.wantCode)
			}
		})
	}
}
