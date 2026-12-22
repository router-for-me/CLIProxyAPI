package auth

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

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
		}{
			{
				name:       "legacy_consumer",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-old"},
				wantID:     antigravity.ClientID,
				wantSecret: antigravity.ClientSecret,
			},
			{
				name:       "unified_oauth_client",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-uni", "oauth_client": "unified"},
				wantID:     antigravity.UnifiedClientID,
				wantSecret: antigravity.UnifiedClientSecret,
			},
			{
				name:       "agy_unified_bool",
				metadata:   map[string]any{"type": "antigravity", "refresh_token": "rt-agy", "unified": true},
				wantID:     antigravity.UnifiedClientID,
				wantSecret: antigravity.UnifiedClientSecret,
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
				if gotForm.Get("client_id") != tc.wantID || gotForm.Get("client_secret") != tc.wantSecret {
					t.Fatalf("refresh form client = (%q, %q), want (%q, %q)", gotForm.Get("client_id"), gotForm.Get("client_secret"), tc.wantID, tc.wantSecret)
				}
			})
		}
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
