package auth

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityDualClientGrantAndRefresh(t *testing.T) {
	t.Run("AICode grant form selects client by metadata", func(t *testing.T) {
		consumerForm := AntigravityAICodeGrantFormForMetadata("rt-consumer", nil)
		if consumerForm.Get("client_id") != antigravity.ClientID || consumerForm.Get("client_secret") != antigravity.ClientSecret || consumerForm.Get("scope") != antigravity.AICodeScope {
			t.Fatalf("unexpected consumer AICode form: %v", consumerForm)
		}

		unifiedForm := AntigravityAICodeGrantFormForMetadata("rt-unified", map[string]any{"oauth_client": "unified"})
		if unifiedForm.Get("client_id") != antigravity.UnifiedClientID || unifiedForm.Get("client_secret") != antigravity.UnifiedClientSecret || unifiedForm.Get("scope") != antigravity.AICodeScope {
			t.Fatalf("unexpected unified AICode form: %v", unifiedForm)
		}
	})

	t.Run("RefreshCredential uses Unified client for unified metadata and Consumer for legacy", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			metadata   map[string]any
			wantID     string
			wantSecret string
			wantScope  string
		}{
			{
				name:       "legacy_consumer",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-old"},
				wantID:     antigravity.ClientID,
				wantSecret: antigravity.ClientSecret,
				wantScope:  "",
			},
			{
				name:       "unified_oauth_client",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-uni", "oauth_client": "unified"},
				wantID:     antigravity.UnifiedClientID,
				wantSecret: antigravity.UnifiedClientSecret,
				wantScope:  strings.Join(antigravity.Scopes, " "),
			},
			{
				name:       "unified_without_aicode_uses_business_scopes",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-biz", "oauth_client": "unified", "aicode_scope_granted": false},
				wantID:     antigravity.UnifiedClientID,
				wantSecret: antigravity.UnifiedClientSecret,
				wantScope:  strings.Join(antigravity.UnifiedBusinessScopes, " "),
			},
			{
				name:       "agy_unified_bool",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-agy", "unified": true},
				wantID:     antigravity.UnifiedClientID,
				wantSecret: antigravity.UnifiedClientSecret,
				wantScope:  strings.Join(antigravity.Scopes, " "),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotForm url.Values
				client := &http.Client{
					Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
						body, _ := io.ReadAll(r.Body)
						gotForm, _ = url.ParseQuery(string(body))
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-at","expires_in":3600,"token_type":"Bearer"}`)),
						}, nil
					}),
				}
				record := &coreauth.Auth{
					ID:       "ag-" + tc.name + ".json",
					Provider: "antigravity",
					Metadata: tc.metadata,
				}
				res, err := RefreshCredential(context.Background(), nil, record, client)
				if err != nil || !res.Acquired || res.Auth == nil {
					t.Fatalf("RefreshCredential() = (%+v, %v), want acquired", res, err)
				}
				if gotForm.Get("client_id") != tc.wantID || gotForm.Get("client_secret") != tc.wantSecret || gotForm.Get("scope") != tc.wantScope {
					t.Fatalf("refresh form = (id=%q, sec=%q, scope=%q), want (%q, %q, %q)", gotForm.Get("client_id"), gotForm.Get("client_secret"), gotForm.Get("scope"), tc.wantID, tc.wantSecret, tc.wantScope)
				}
			})
		}

		t.Run("Unified RefreshCredential falls back to business scopes on invalid_scope", func(t *testing.T) {
			var seenScopes []string
			client := &http.Client{
				Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(r.Body)
					form, _ := url.ParseQuery(string(body))
					seenScopes = append(seenScopes, form.Get("scope"))
					if len(seenScopes) == 1 {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_scope"}`)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"biz-refreshed-at","expires_in":3600,"token_type":"Bearer"}`)),
					}, nil
				}),
			}
			record := &coreauth.Auth{
				ID:       "ag-uni-fallback.json",
				Provider: "antigravity",
				Metadata: map[string]any{"type": "antigravity", "refresh_token": "rt-uni", "oauth_client": "unified"},
			}
			res, err := RefreshCredential(context.Background(), nil, record, client)
			if err != nil || !res.Acquired || res.Auth == nil || len(seenScopes) != 2 {
				t.Fatalf("RefreshCredential fallback = (%+v, %v, scopes=%v)", res, err, seenScopes)
			}
			if seenScopes[0] != strings.Join(antigravity.Scopes, " ") || seenScopes[1] != strings.Join(antigravity.UnifiedBusinessScopes, " ") {
				t.Fatalf("unexpected fallback scopes: %v", seenScopes)
			}

			// Verify ExchangeAntigravityGrantForMetadata populates omitted response scope from the winning request.
			seenScopes = nil
			grant, errGrant := ExchangeAntigravityGrantForMetadata(context.Background(), client, "rt-uni", map[string]any{"oauth_client": "unified"}, time.Now)
			if errGrant != nil || grant == nil || grant.Scope != strings.Join(antigravity.UnifiedBusinessScopes, " ") {
				t.Fatalf("ExchangeAntigravityGrantForMetadata fallback grant = (%+v, %v), want business scopes", grant, errGrant)
			}
		})
	})
}

func TestBrowserLoginAntigravityUsesUnifiedClientWithDefaultCallback(t *testing.T) {
	login, err := BeginBrowserLogin(t.Context(), nil, "antigravity", "state-ag-unified", false)
	if err != nil {
		t.Fatalf("BeginBrowserLogin(antigravity) error: %v", err)
	}
	parsed, errParse := url.Parse(login.URL)
	if errParse != nil {
		t.Fatalf("parse login URL: %v", errParse)
	}
	q := parsed.Query()
	if q.Get("client_id") != antigravity.UnifiedClientID {
		t.Fatalf("client_id = %q, want %q", q.Get("client_id"), antigravity.UnifiedClientID)
	}
	if q.Get("redirect_uri") != AntigravityDefaultCallbackURI() {
		t.Fatalf("redirect_uri = %q, want %q", q.Get("redirect_uri"), AntigravityDefaultCallbackURI())
	}
	if q.Get("scope") != antigravity.FlexibleAPIScope {
		t.Fatalf("scope = %q, want %q", q.Get("scope"), antigravity.FlexibleAPIScope)
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("missing PKCE S256 in URL: %q", login.URL)
	}

	tokenCalls := 0
	client := &http.Client{
		Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasPrefix(r.URL.String(), antigravity.TokenEndpoint):
				tokenCalls++
				body, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(body))
				if form.Get("client_id") != antigravity.UnifiedClientID || form.Get("client_secret") != antigravity.UnifiedClientSecret {
					t.Fatalf("token call %d used wrong client: %v", tokenCalls, form)
				}
				if tokenCalls == 1 {
					if form.Get("redirect_uri") != AntigravityDefaultCallbackURI() || form.Get("code") != "4/0UnifiedCode" {
						t.Fatalf("unexpected code exchange form: %v", form)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(`{"access_token":"narrow-at","refresh_token":"unified-rt","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/flexible-api"}`)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"access_token":"broad-at","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/aicode openid"}`)),
				}, nil
			case strings.HasPrefix(r.URL.String(), "https://www.googleapis.com/oauth2/v2/userinfo"):
				if r.Header.Get("Authorization") != "Bearer broad-at" {
					t.Fatalf("userinfo used wrong token: %q", r.Header.Get("Authorization"))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"email":"user@example.com","id":"10001","verified_email":true}`)),
				}, nil
			case strings.Contains(r.URL.String(), "loadCodeAssist"):
				if got := r.Header.Get(antigravity.AccountTrackHeader); got != antigravity.AccountTrackConsumer {
					t.Fatalf("loadCodeAssist %s = %q, want %q", antigravity.AccountTrackHeader, got, antigravity.AccountTrackConsumer)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"cloudaicompanionProject":"aicode-consumers","paidTier":{"id":"ws-gemini-teams-premium-tier"},"currentTier":{"id":"standard-tier"}}`)),
				}, nil
			default:
				t.Fatalf("unexpected request URL: %s", r.URL.String())
				return nil, nil
			}
		}),
	}

	record, errComplete := CompleteBrowserLogin(t.Context(), nil, login.SessionProvider, "state-ag-unified", "4/0UnifiedCode", login.SessionData, client)
	if errComplete != nil || record == nil {
		t.Fatalf("CompleteBrowserLogin() = (%v, %v)", record, errComplete)
	}
	if tokenCalls != 2 {
		t.Fatalf("expected 2 token calls, got %d", tokenCalls)
	}
	if record.Metadata[antigravity.OAuthClientMetadataKey] != antigravity.OAuthClientUnified {
		t.Fatalf("oauth_client = %v, want %q", record.Metadata[antigravity.OAuthClientMetadataKey], antigravity.OAuthClientUnified)
	}
	if record.Metadata["paid_tier"] != "ws-gemini-teams-premium-tier" || record.Metadata["project_id"] != "aicode-consumers" {
		t.Fatalf("unexpected workspace metadata: %#v", record.Metadata)
	}
	if record.Metadata["aicode_scope_granted"] != true {
		t.Fatalf("aicode_scope_granted = %v, want true", record.Metadata["aicode_scope_granted"])
	}
}

func TestAntigravityModelProbeAccountTrack(t *testing.T) {
	const daily = "https://daily-cloudcode-pa.googleapis.com"
	business := map[string]any{"oauth_client": "unified", "account_track": "business"}
	for _, tc := range []struct {
		base     string
		metadata map[string]any
		want     string
	}{
		{daily, nil, ""},
		{daily, map[string]any{"oauth_client": "unified"}, "consumer"},
		{daily, business, "business"},
		{"https://proxy.example.com", business, ""},
		{"https://cloudcode-pa.sandbox.googleapis.com", business, ""},
		{"https://cloudcode-pa-eu.googleapis.com", business, ""},
	} {
		req, errReq := (AntigravityModelProbeRequest{
			BaseURLs: []string{tc.base}, AccessToken: "token", AccountTrack: AntigravityAccountTrack(tc.metadata),
		}).NewRequest(t.Context())
		if errReq != nil {
			t.Fatal(errReq)
		}
		if got := req.Header.Get(antigravity.AccountTrackHeader); got != tc.want {
			t.Errorf("%s: track = %q, want %q", tc.base, got, tc.want)
		}
	}
}

func TestAntigravityDynamicOnboardingAccountTrack(t *testing.T) {
	const sandbox = "https://cloudcode-pa.sandbox.googleapis.com"
	const regional = "https://cloudcode-pa-eu.googleapis.com"
	unified := map[string]any{"oauth_client": "unified"}
	for _, tc := range []struct {
		name, endpoint, wantOrigin string
		metadata                   map[string]any
		wantTrack                  string
	}{
		{"sandbox", sandbox, sandbox, unified, "consumer"},
		{"regional", regional, regional, unified, "consumer"},
		{"business", sandbox + ":443/", sandbox, map[string]any{"oauth_client": "unified", "account_track": "business"}, "business"},
		{"legacy", regional, regional, nil, ""},
		{"invalid endpoint", sandbox + ".example.com", antigravity.DailyAPIEndpoint, unified, "consumer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				load := ojson.NewDocString(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`)
				if errSet := load.Set("endpointUrl", tc.endpoint); errSet != nil {
					t.Fatal(errSet)
				}
				steps := []struct{ method, url, body string }{
					{http.MethodPost, antigravity.DailyAPIEndpoint + "/v1internal:loadCodeAssist", load.String()},
					{http.MethodPost, tc.wantOrigin + "/v1internal:onboardUser", `{"done":false,"name":"operations/onboard"}`},
					{http.MethodGet, tc.wantOrigin + "/v1internal/operations/onboard", `{"done":true,"response":{"cloudaicompanionProject":"test-project"}}`},
				}
				client := &http.Client{Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
					if len(steps) == 0 || r.Method != steps[0].method || r.URL.String() != steps[0].url {
						t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
					}
					if got := r.Header.Get(antigravity.AccountTrackHeader); got != tc.wantTrack {
						t.Errorf("%s %s: track = %q, want %q", r.Method, r.URL, got, tc.wantTrack)
					}
					body := steps[0].body
					steps = steps[1:]
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				project, _, errFetch := FetchAntigravityProjectIDWithTierForMetadata(t.Context(), "token", tc.metadata, client)
				if errFetch != nil || project != "test-project" || len(steps) != 0 {
					t.Fatalf("project = %q, err = %v, remaining steps = %d", project, errFetch, len(steps))
				}
			})
		})
	}
}

func TestFetchAntigravityProjectIDWithTierForMetadataAccountTrack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		metadata  map[string]any
		wantTrack string
	}{
		{
			name:      "unified_sets_consumer_track",
			metadata:  map[string]any{"oauth_client": "unified"},
			wantTrack: antigravity.AccountTrackConsumer,
		},
		{
			name:      "legacy_omits_track",
			metadata:  nil,
			wantTrack: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seenTrack string
			client := &http.Client{
				Transport: browserGrantTransport(func(r *http.Request) (*http.Response, error) {
					seenTrack = r.Header.Get(antigravity.AccountTrackHeader)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"aicode-consumers","paidTier":{"id":"ws-gemini-teams-premium-tier"}}`)),
					}, nil
				}),
			}
			projectID, paidTier, errFetch := FetchAntigravityProjectIDWithTierForMetadata(t.Context(), "tok", tc.metadata, client)
			if errFetch != nil || projectID != "aicode-consumers" || paidTier != "ws-gemini-teams-premium-tier" {
				t.Fatalf("FetchAntigravityProjectIDWithTierForMetadata() = (%q, %q, %v)", projectID, paidTier, errFetch)
			}
			if seenTrack != tc.wantTrack {
				t.Fatalf("%s = %q, want %q", antigravity.AccountTrackHeader, seenTrack, tc.wantTrack)
			}
		})
	}
}
