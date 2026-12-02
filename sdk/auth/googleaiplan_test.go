package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	googleaiplan "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleaiplan"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestGoogleAIPlanLoginRequiresClientID(t *testing.T) {
	authenticator := NewGoogleAIPlanAuthenticator()
	_, err := authenticator.Login(context.Background(), &config.Config{}, nil)
	if err == nil || !strings.Contains(err.Error(), "client-id") {
		t.Fatalf("expected client-id error, got %v", err)
	}
}

func TestGoogleAIPlanLoginNoBrowserExchange(t *testing.T) {
	var gotForm url.Values
	var gotDPoPHeader string
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		gotForm = r.PostForm
		gotDPoPHeader = r.Header.Get("DPoP")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("DPoP-Nonce", "server-nonce")
		_ = json.NewEncoder(w).Encode(googleaiplan.TokenResponse{
			AccessToken:  "at",
			RefreshToken: "rt",
			ExpiresIn:    3600,
		})
	}))
	defer tokenServer.Close()

	cfg := &config.Config{}
	cfg.GoogleAIPlan.ClientID = "cid"
	cfg.GoogleAIPlan.ClientSecret = "secret"
	cfg.GoogleAIPlan.TokenEndpoint = tokenServer.URL

	authenticator := NewGoogleAIPlanAuthenticator()
	record, err := authenticator.Login(context.Background(), cfg, &LoginOptions{
		NoBrowser: true,
		Prompt: func(string) (string, error) {
			return "pasted-code", nil
		},
	})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if gotForm.Get("grant_type") != "authorization_code" || gotForm.Get("code") != "pasted-code" {
		t.Errorf("exchange form = %v", gotForm)
	}
	if gotForm.Get("code_verifier") == "" {
		t.Error("PKCE verifier missing from exchange")
	}
	if gotForm.Get("client_id") != "cid" {
		t.Errorf("client_id = %q", gotForm.Get("client_id"))
	}
	if !strings.HasPrefix(gotDPoPHeader, "eyJ") {
		t.Errorf("DPoP proof missing: %q", gotDPoPHeader)
	}
	if record.Provider != "google-ai-plan" || record.Metadata["access_token"] != "at" {
		t.Errorf("record = %+v", record)
	}
	if record.Metadata["dpop_nonce"] != "server-nonce" {
		t.Errorf("dpop_nonce = %v", record.Metadata["dpop_nonce"])
	}
	if record.Metadata["refresh_token"] != "rt" {
		t.Errorf("refresh_token = %v", record.Metadata["refresh_token"])
	}
}

func TestGoogleAIPlanLoginRedirectOverrides(t *testing.T) {
	cfg := &config.Config{}
	cfg.GoogleAIPlan.ClientID = "cid"
	cfg.GoogleAIPlan.RedirectPath = "oauth2callback"
	cfg.GoogleAIPlan.RedirectPort = 8787

	_, clientSecret, _, _, _, redirectPath, redirectPort, err := planClientCredentials(cfg)
	if err != nil || clientSecret != "" {
		t.Fatalf("planClientCredentials: %v", err)
	}
	if redirectPath != "/oauth2callback" {
		t.Errorf("redirectPath = %q", redirectPath)
	}
	if redirectPort != 8787 {
		t.Errorf("redirectPort = %d", redirectPort)
	}

	// The loopback server must serve the configured path on the pinned port.
	server := googleaiplan.NewOAuthServerWithPath(redirectPort, redirectPath)
	port, errStart := server.Start()
	if errStart != nil {
		t.Fatal(errStart)
	}
	defer server.Stop()
	if port != 8787 {
		t.Errorf("port = %d, want pinned 8787", port)
	}
	go func() { _, _ = server.WaitForCallback(2 * time.Second) }()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/oauth2callback?code=c&state=s", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("custom path callback status = %d", resp.StatusCode)
	}
}
