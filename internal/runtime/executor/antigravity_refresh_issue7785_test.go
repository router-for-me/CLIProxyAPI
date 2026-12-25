package executor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func issue7785JSONResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestIssue7785RefreshSkipsLoadCodeAssistWhenCreditsDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		auth := &cliproxyauth.Auth{
			ID:       "issue7785-credits-disabled-active",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "expired-access",
				"refresh_token": "issue7785-refresh-credits-disabled",
				"project_id":    "existing-project",
				"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
			},
		}
		t.Cleanup(func() {
			cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
		})

		var tokenCalls atomic.Int32
		var loadCodeAssistCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				tokenCalls.Add(1)
				return issue7785JSONResponse(req, `{"access_token":"new-access","expires_in":3600}`), nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				loadCodeAssistCalls.Add(1)
				return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"1000","minimumCreditAmountForUsage":"50"}]}}`), nil
			default:
				return nil, fmt.Errorf("unexpected intercepted request: %s", req.URL)
			}
		})

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: false},
		})

		updated, errRefresh := exec.Refresh(ctx, auth)
		synctest.Wait()

		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v, want nil", errRefresh)
		}
		if updated == nil || metaStringValue(updated.Metadata, "access_token") != "new-access" {
			t.Fatalf("Refresh() updated = %#v, want access_token=new-access", updated)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("oauth2 token calls = %d, want 1", got)
		}
		if got := loadCodeAssistCalls.Load(); got != 0 {
			t.Fatalf("loadCodeAssist calls = %d, want 0 when antigravity-credits is false", got)
		}
		if _, loaded := antigravityCreditsHintRefreshByID.Load(auth.ID); loaded {
			t.Fatalf("expected no queued credits refresh state when antigravity-credits is false")
		}
	})
}

func TestIssue7785RefreshSkipsCloudCodePAForDisabledCredentials(t *testing.T) {
	cases := []struct {
		name      string
		disabled  bool
		status    cliproxyauth.Status
		projectID string
	}{
		{
			name:      "Disabled and StatusDisabled with project_id",
			disabled:  true,
			status:    cliproxyauth.StatusDisabled,
			projectID: "existing-project",
		},
		{
			name:      "Disabled flag only with project_id",
			disabled:  true,
			status:    cliproxyauth.StatusActive,
			projectID: "existing-project",
		},
		{
			name:      "StatusDisabled only with project_id",
			disabled:  false,
			status:    cliproxyauth.StatusDisabled,
			projectID: "existing-project",
		},
		{
			name:      "Disabled and StatusDisabled missing project_id",
			disabled:  true,
			status:    cliproxyauth.StatusDisabled,
			projectID: "",
		},
		{
			name:      "StatusDisabled only missing project_id",
			disabled:  false,
			status:    cliproxyauth.StatusDisabled,
			projectID: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)

				meta := map[string]any{
					"access_token":  "expired-access",
					"refresh_token": "issue7785-refresh-" + tc.name,
					"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
				}
				if tc.projectID != "" {
					meta["project_id"] = tc.projectID
				}
				auth := &cliproxyauth.Auth{
					ID:       "issue7785-disabled-" + tc.name,
					Provider: "antigravity",
					Disabled: tc.disabled,
					Status:   tc.status,
					Metadata: meta,
				}
				t.Cleanup(func() {
					cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
				})

				var tokenCalls atomic.Int32
				var loadCodeAssistCalls atomic.Int32
				var onboardUserCalls atomic.Int32
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch {
					case req.URL.String() == "https://oauth2.googleapis.com/token":
						tokenCalls.Add(1)
						return issue7785JSONResponse(req, `{"access_token":"new-access","expires_in":3600}`), nil
					case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
						loadCodeAssistCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(antigravityTOSBody)),
							Request:    req,
						}, nil
					case strings.HasSuffix(req.URL.Path, ":onboardUser"):
						onboardUserCalls.Add(1)
						return issue7785JSONResponse(req, `{"done":true,"response":{"cloudaicompanionProject":{"id":"onboarded-project"}}}`), nil
					default:
						return nil, fmt.Errorf("unexpected intercepted request: %s", req.URL)
					}
				})

				cfg := &config.Config{
					QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				}
				cfg.Antigravity.TOSPauseWindow = "1h"
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
				exec := NewAntigravityExecutor(cfg)

				updated, errRefresh := exec.Refresh(ctx, auth)
				synctest.Wait()

				if errRefresh != nil {
					t.Fatalf("Refresh() error = %v, want nil (OAuth /token refresh must remain active)", errRefresh)
				}
				if updated == nil || metaStringValue(updated.Metadata, "access_token") != "new-access" {
					t.Fatalf("Refresh() updated = %#v, want access_token=new-access", updated)
				}
				if got := tokenCalls.Load(); got != 1 {
					t.Fatalf("oauth2 token calls = %d, want 1", got)
				}
				if got := loadCodeAssistCalls.Load(); got != 0 {
					t.Fatalf("loadCodeAssist calls = %d, want 0 for disabled credential", got)
				}
				if got := onboardUserCalls.Load(); got != 0 {
					t.Fatalf("onboardUser calls = %d, want 0 for disabled credential", got)
				}
				if antigravityInTOSPause(cfg, auth) {
					t.Fatalf("antigravityInTOSPause() = true, want false (disabled credential must not hit loadCodeAssist and re-arm TOS pause)")
				}
			})
		})
	}
}

func TestIssue7785DirectCreditsAndPreparePathsRespectConfigAndDisabled(t *testing.T) {
	t.Run("queueAntigravityCreditsRefresh skips when credits disabled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var loadCodeAssistCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				loadCodeAssistCalls.Add(1)
				return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[]}}`), nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
			exec := NewAntigravityExecutor(&config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: false},
			})
			auth := &cliproxyauth.Auth{ID: "issue7785-queue-cfg-false", Status: cliproxyauth.StatusActive}

			exec.queueAntigravityCreditsRefresh(ctx, auth, "token", 0)
			synctest.Wait()

			if got := loadCodeAssistCalls.Load(); got != 0 {
				t.Fatalf("loadCodeAssist calls = %d, want 0", got)
			}
		})
	})

	t.Run("queueAntigravityCreditsRefresh skips when auth disabled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var loadCodeAssistCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				loadCodeAssistCalls.Add(1)
				return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[]}}`), nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
			exec := NewAntigravityExecutor(&config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			})
			auth := &cliproxyauth.Auth{ID: "issue7785-queue-disabled", Status: cliproxyauth.StatusDisabled}

			exec.queueAntigravityCreditsRefresh(ctx, auth, "token", 0)
			synctest.Wait()

			if got := loadCodeAssistCalls.Load(); got != 0 {
				t.Fatalf("loadCodeAssist calls = %d, want 0", got)
			}
		})
	})

	t.Run("updateAntigravityCreditsBalanceForTask skips when credits disabled", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		var loadCodeAssistCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			loadCodeAssistCalls.Add(1)
			return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[]}}`), nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: false},
		})
		auth := &cliproxyauth.Auth{ID: "issue7785-update-cfg-false", Status: cliproxyauth.StatusActive}

		exec.updateAntigravityCreditsBalanceForTask(ctx, auth, "token", nil)

		if got := loadCodeAssistCalls.Load(); got != 0 {
			t.Fatalf("loadCodeAssist calls = %d, want 0", got)
		}
	})

	t.Run("updateAntigravityCreditsBalanceForTask skips when auth disabled", func(t *testing.T) {
		resetAntigravityCreditsRetryState()
		t.Cleanup(resetAntigravityCreditsRetryState)

		var loadCodeAssistCalls atomic.Int32
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			loadCodeAssistCalls.Add(1)
			return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[]}}`), nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		exec := NewAntigravityExecutor(&config.Config{
			QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
		})
		auth := &cliproxyauth.Auth{ID: "issue7785-update-disabled", Disabled: true, Status: cliproxyauth.StatusDisabled}

		exec.updateAntigravityCreditsBalanceForTask(ctx, auth, "token", nil)

		if got := loadCodeAssistCalls.Load(); got != 0 {
			t.Fatalf("loadCodeAssist calls = %d, want 0", got)
		}
	})

	t.Run("PrepareRequestAuth skips post-refresh credits query when credits disabled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var tokenCalls atomic.Int32
			var loadCodeAssistCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.String() == "https://oauth2.googleapis.com/token":
					tokenCalls.Add(1)
					return issue7785JSONResponse(req, `{"access_token":"fresh-access","expires_in":3600}`), nil
				case strings.HasSuffix(req.URL.Path, ":loadCodeAssist"):
					loadCodeAssistCalls.Add(1)
					return issue7785JSONResponse(req, `{"cloudaicompanionProject":"discovered-project"}`), nil
				default:
					return nil, fmt.Errorf("unexpected intercepted request: %s", req.URL)
				}
			})

			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
			exec := NewAntigravityExecutor(&config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: false},
			})
			auth := &cliproxyauth.Auth{
				ID:       "issue7785-prepare-cfg-false",
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"access_token":  "expired-access",
					"refresh_token": "issue7785-prepare-refresh",
					"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
				},
			}
			t.Cleanup(func() {
				cliproxyauth.SetAntigravityCreditsHint(auth.ID, cliproxyauth.AntigravityCreditsHint{})
			})

			updated, errPrepare := exec.PrepareRequestAuth(ctx, auth)
			synctest.Wait()

			if errPrepare != nil {
				t.Fatalf("PrepareRequestAuth() error = %v, want nil", errPrepare)
			}
			if updated == nil || antigravityProjectIDFromAuth(updated) != "discovered-project" {
				t.Fatalf("PrepareRequestAuth() updated = %#v, want project_id=discovered-project", updated)
			}
			if got := tokenCalls.Load(); got != 1 {
				t.Fatalf("oauth2 token calls = %d, want 1", got)
			}
			// Hub 2.36.0 FetchProjectID runs 2-pass loadCodeAssist when pass 1 omits paidTier
			// (no 3rd call for credits query).
			if got := loadCodeAssistCalls.Load(); got != 2 {
				t.Fatalf("loadCodeAssist calls = %d, want 2 (2-pass project discovery only, no credits query)", got)
			}
		})
	})

	t.Run("maybeRefreshAntigravityCreditsHint skips disabled auth in home KV mode", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			kvClient := newFakeAntigravityKVClient()
			useFakeAntigravityKVClient(t, kvClient, true, nil)

			var loadCodeAssistCalls atomic.Int32
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				loadCodeAssistCalls.Add(1)
				return issue7785JSONResponse(req, `{"paidTier":{"id":"pro","availableCredits":[]}}`), nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
			exec := NewAntigravityExecutor(&config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			})
			auth := &cliproxyauth.Auth{
				ID:       "issue7785-home-disabled",
				Provider: "antigravity",
				Status:   cliproxyauth.StatusDisabled,
				Metadata: map[string]any{
					"access_token": "token",
					"project_id":   "existing-project",
				},
			}

			exec.maybeRefreshAntigravityCreditsHint(ctx, auth, "token")
			synctest.Wait()

			if kvClient.setNXCount != 0 {
				t.Fatalf("KVSetNX count = %d, want 0 for disabled auth", kvClient.setNXCount)
			}
			if got := loadCodeAssistCalls.Load(); got != 0 {
				t.Fatalf("loadCodeAssist calls = %d, want 0 for disabled auth", got)
			}
		})
	})
}

func TestAntigravityRefreshTokenSingleFlightValidationAndProxyScoping(t *testing.T) {
	t.Run("rejects_empty_and_whitespace_access_token_without_persisting", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "empty_object", body: `{}`},
			{name: "empty_access_token", body: `{"access_token":"","expires_in":3600}`},
			{name: "whitespace_access_token", body: `{"access_token":"  \t  ","expires_in":3600}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				initialExpired := time.Now().Add(-time.Hour).Format(time.RFC3339)
				auth := &cliproxyauth.Auth{
					ID:       "aud-new-2-" + tc.name,
					Provider: "antigravity",
					Status:   cliproxyauth.StatusActive,
					Metadata: map[string]any{
						"access_token":  "stale-access-token",
						"refresh_token": "rt-" + tc.name,
						"project_id":    "proj-1",
						"expired":       initialExpired,
					},
				}
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return issue7785JSONResponse(req, tc.body), nil
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
				exec := NewAntigravityExecutor(&config.Config{})

				// Exercise refreshTokenWithOptions directly on auth so any in-place mutation
				// before rejection is immediately caught.
				_, errRefresh := exec.refreshTokenWithOptions(ctx, auth, ctx, false)
				if errRefresh == nil {
					t.Fatalf("refreshTokenWithOptions() error = nil, want error for %s", tc.name)
				}
				var se statusErr
				if !errors.As(errRefresh, &se) || se.code != http.StatusBadGateway || !se.credentialScoped {
					t.Fatalf("refreshTokenWithOptions() error = %#v, want 502 credentialScoped statusErr", errRefresh)
				}
				if got := metaStringValue(auth.Metadata, "access_token"); got != "stale-access-token" {
					t.Fatalf("auth access_token mutated to %q, want stale-access-token", got)
				}
				if got := metaStringValue(auth.Metadata, "expired"); got != initialExpired {
					t.Fatalf("auth expired mutated to %q, want %q", got, initialExpired)
				}
			})
		}
	})

	t.Run("rejects_non_positive_expires_in", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "zero_expires_in", body: `{"access_token":"valid-tok","expires_in":0}`},
			{name: "negative_expires_in", body: `{"access_token":"valid-tok","expires_in":-60}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				initialExpired := time.Now().Add(-time.Hour).Format(time.RFC3339)
				auth := &cliproxyauth.Auth{
					ID:       "aud-new-2-" + tc.name,
					Provider: "antigravity",
					Status:   cliproxyauth.StatusActive,
					Metadata: map[string]any{
						"access_token":  "stale-access-token",
						"refresh_token": "rt-" + tc.name,
						"project_id":    "proj-1",
						"expired":       initialExpired,
					},
				}
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return issue7785JSONResponse(req, tc.body), nil
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
				exec := NewAntigravityExecutor(&config.Config{})

				_, errRefresh := exec.refreshTokenWithOptions(ctx, auth, ctx, false)
				if errRefresh == nil {
					t.Fatalf("refreshTokenWithOptions() error = nil, want error for %s", tc.name)
				}
				if got := metaStringValue(auth.Metadata, "access_token"); got != "stale-access-token" {
					t.Fatalf("auth access_token mutated to %q, want stale-access-token", got)
				}
				if got := metaStringValue(auth.Metadata, "expired"); got != initialExpired {
					t.Fatalf("auth expired mutated to %q, want %q", got, initialExpired)
				}
			})
		}
	})

	t.Run("trims_tokens_and_clamps_excessive_expires_in_to_24h", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			ID:       "aud-new-2-clamp-expires",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "old-tok",
				"refresh_token": "rt-clamp",
				"project_id":    "proj-1",
				"expired":       time.Now().Add(-time.Hour).Format(time.RFC3339),
			},
		}
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return issue7785JSONResponse(req, `{"access_token":"  fresh-tok  ","refresh_token":"  rotated-rt  ","expires_in":99999999}`), nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", transport)
		exec := NewAntigravityExecutor(&config.Config{})

		before := time.Now()
		updated, errRefresh := exec.Refresh(ctx, auth)
		if errRefresh != nil || updated == nil {
			t.Fatalf("Refresh() = (%#v, %v), want (updated, nil)", updated, errRefresh)
		}
		if got := metaStringValue(updated.Metadata, "access_token"); got != "fresh-tok" {
			t.Fatalf("access_token = %q, want fresh-tok", got)
		}
		if got := metaStringValue(updated.Metadata, "refresh_token"); got != "rotated-rt" {
			t.Fatalf("refresh_token = %q, want rotated-rt", got)
		}
		if gotExpIn, ok := updated.Metadata["expires_in"].(int64); !ok || gotExpIn != antigravityAICodeMaxExpiresInSeconds {
			t.Fatalf("expires_in = %#v, want %d", updated.Metadata["expires_in"], antigravityAICodeMaxExpiresInSeconds)
		}
		expiredStr := metaStringValue(updated.Metadata, "expired")
		parsedExp, errParse := time.Parse(time.RFC3339, expiredStr)
		if errParse != nil {
			t.Fatalf("parse expired %q: %v", expiredStr, errParse)
		}
		maxAllowed := before.Add(time.Duration(antigravityAICodeMaxExpiresInSeconds)*time.Second + 5*time.Second)
		if parsedExp.After(maxAllowed) {
			t.Fatalf("expired = %s, want <= %s", parsedExp, maxAllowed)
		}
	})

	t.Run("singleflight_separates_distinct_proxy_urls_for_same_auth_identity", func(t *testing.T) {
		var oauthCalls atomic.Int32
		bothEntered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() {
			releaseOnce.Do(func() { close(release) })
		}
		t.Cleanup(unblock)

		oauthSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := oauthCalls.Add(1)
			if n == 2 {
				close(bothEntered)
			}
			<-release
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"access_token":"tok-proxy-%d","expires_in":3600}`, n)
		}))
		oauthSrv.TLS = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
		oauthSrv.StartTLS()
		t.Cleanup(oauthSrv.Close)

		proxyA, targetsA, targetsAMu := startLocalHTTPConnectProxy(t, oauthSrv.Listener.Addr().String())
		proxyB, targetsB, targetsBMu := startLocalHTTPConnectProxy(t, oauthSrv.Listener.Addr().String())

		allowedProxyA := proxyA.Listener.Addr().String()
		allowedProxyB := proxyB.Listener.Addr().String()
		origDefault := http.DefaultTransport
		customDefault := origDefault.(*http.Transport).Clone()
		customDefault.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		customDefault.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != allowedProxyA && addr != allowedProxyB {
				return nil, fmt.Errorf("unexpected outbound dial to %q outside local test proxies", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		http.DefaultTransport = customDefault
		t.Cleanup(func() {
			http.DefaultTransport = origDefault
			customDefault.CloseIdleConnections()
			ResetAntigravityTransports()
		})

		newSameIdentityAuth := func(proxyURL string) *cliproxyauth.Auth {
			return &cliproxyauth.Auth{
				ID:       "aud-new-2-same-auth-proxy-iso",
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				ProxyURL: proxyURL,
				Metadata: map[string]any{
					"refresh_token": "shared-rt-proxy-test",
					"project_id":    "proj-1",
					antigravitySignatureGrantScopeMetadataKey:       "grant-scope-iso-1",
					antigravitySignatureGrantHomeBindingMetadataKey: "grant-binding-iso-1",
					"timestamp": int64(1700000000000),
				},
			}
		}
		authA := newSameIdentityAuth(proxyA.URL)
		authB := newSameIdentityAuth(proxyB.URL)

		if baseA, baseB := antigravityAICodeCacheKey(authA), antigravityAICodeCacheKey(authB); baseA == "" || baseA != baseB {
			t.Fatalf("expected identical base credential cache key, got (%q, %q)", baseA, baseB)
		}

		cfg := &config.Config{}
		keyA := antigravityRefreshSingleFlightKey(context.Background(), cfg, authA, "shared-rt-proxy-test")
		keyB := antigravityRefreshSingleFlightKey(context.Background(), cfg, authB, "shared-rt-proxy-test")
		if keyA == keyB {
			t.Fatalf("antigravityRefreshSingleFlightKey() matched across distinct proxies for same auth: %q", keyA)
		}
		if strings.Contains(keyA, "shared-rt-proxy-test") || strings.Contains(keyA, proxyA.URL) {
			t.Fatalf("singleflight key leaked raw secret or proxy URL: %q", keyA)
		}
		authOtherID := authA.Clone()
		authOtherID.ID = "aud-new-2-other-auth-id"
		if keyOtherID := antigravityRefreshSingleFlightKey(context.Background(), cfg, authOtherID, "shared-rt-proxy-test"); keyOtherID != keyA {
			t.Fatalf("antigravityRefreshSingleFlightKey() diverged for distinct auth IDs sharing refresh_token and proxy: %q != %q", keyOtherID, keyA)
		}
		authRotatedEpoch := authA.Clone()
		authRotatedEpoch.RegistrationEpoch = 2
		if keyRotatedEpoch := antigravityRefreshSingleFlightKey(context.Background(), cfg, authRotatedEpoch, "shared-rt-proxy-test"); keyRotatedEpoch == keyA {
			t.Fatalf("antigravityRefreshSingleFlightKey() matched across rotated RegistrationEpoch: %q", keyRotatedEpoch)
		}
		authUnifiedConsumer := authA.Clone()
		authUnifiedConsumer.Metadata["oauth_client"] = "unified"
		authUnifiedBusiness := authUnifiedConsumer.Clone()
		authUnifiedBusiness.Metadata["account_track"] = "business"
		keyUnifiedConsumer := antigravityRefreshSingleFlightKey(context.Background(), cfg, authUnifiedConsumer, "shared-rt-proxy-test")
		keyUnifiedBusiness := antigravityRefreshSingleFlightKey(context.Background(), cfg, authUnifiedBusiness, "shared-rt-proxy-test")
		if keyUnifiedConsumer == keyA {
			t.Fatalf("antigravityRefreshSingleFlightKey() matched across legacy and unified clients: %q", keyUnifiedConsumer)
		}
		if keyUnifiedConsumer == keyUnifiedBusiness {
			t.Fatalf("antigravityRefreshSingleFlightKey() matched across distinct unified refresh scopes: %q", keyUnifiedConsumer)
		}

		exec := NewAntigravityExecutor(cfg)
		var wg sync.WaitGroup
		wg.Add(2)
		var (
			resA, resB *cliproxyauth.Auth
			errA, errB error
		)
		go func() {
			defer wg.Done()
			resA, errA = exec.refreshTokenWithOptions(context.Background(), authA, context.Background(), false)
		}()
		go func() {
			defer wg.Done()
			resB, errB = exec.refreshTokenWithOptions(context.Background(), authB, context.Background(), false)
		}()

		select {
		case <-bothEntered:
			unblock()
		case <-time.After(5 * time.Second):
			unblock()
			wg.Wait()
			t.Fatal("timed out waiting for both distinct-proxy refreshes to overlap in flight")
		}
		wg.Wait()
		if errA != nil || errB != nil {
			t.Fatalf("refreshTokenWithOptions errors = (%v, %v), want (nil, nil)", errA, errB)
		}
		if got := oauthCalls.Load(); got != 2 {
			t.Fatalf("OAuth calls = %d, want 2 for distinct proxy URLs", got)
		}
		tokA := metaStringValue(resA.Metadata, "access_token")
		tokB := metaStringValue(resB.Metadata, "access_token")
		if tokA == "" || tokB == "" || tokA == tokB {
			t.Fatalf("expected distinct refreshed tokens across distinct proxies, got (%q, %q)", tokA, tokB)
		}

		targetsAMu.Lock()
		gotA := append([]string(nil), (*targetsA)...)
		targetsAMu.Unlock()
		targetsBMu.Lock()
		gotB := append([]string(nil), (*targetsB)...)
		targetsBMu.Unlock()
		if len(gotA) != 1 || gotA[0] != "oauth2.googleapis.com:443" {
			t.Fatalf("proxyA CONNECT targets = %v, want [oauth2.googleapis.com:443]", gotA)
		}
		if len(gotB) != 1 || gotB[0] != "oauth2.googleapis.com:443" {
			t.Fatalf("proxyB CONNECT targets = %v, want [oauth2.googleapis.com:443]", gotB)
		}
	})
}
