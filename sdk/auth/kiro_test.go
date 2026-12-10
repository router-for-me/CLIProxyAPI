package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type kiroRewriteTransport struct{ target *url.URL }

func (rt kiroRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func TestKiroLoginImportsLocalTokenAndRefreshesExpired(t *testing.T) {
	var refreshCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/refreshToken":
			refreshCalls++
			_, _ = w.Write([]byte(`{"accessToken":"fresh","expiresIn":3600}`))
		case strings.HasPrefix(r.URL.Path, "/List-Available-Models"):
			if r.Header.Get("Authorization") != "Bearer fresh" {
				t.Errorf("list models used %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"models":[{"modelId":"claude-sonnet-5","modelName":"Claude Sonnet 5"}]}`))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)

	tokenFile := filepath.Join(t.TempDir(), "kiro-auth-token.json")
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if err := os.WriteFile(tokenFile, []byte(`{"accessToken":"stale","refreshToken":"r","expiresAt":"`+expired+`","authMethod":"social","provider":"Github","profileArn":"arn:aws:codewhisperer:us-east-1:1:profile/A"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	authenticator := &KiroAuthenticator{HTTPClient: &http.Client{Transport: kiroRewriteTransport{target: target}}}
	record, err := authenticator.Login(context.Background(), &config.Config{}, &LoginOptions{Metadata: map[string]string{KiroTokenFileMetadataKey: tokenFile}})
	if err != nil {
		t.Fatal(err)
	}
	if refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls)
	}
	if record.Provider != "kiro" || !strings.HasPrefix(record.FileName, "kiro-github-") {
		t.Fatalf("record = %+v", record)
	}
	tok, err := kiroauth.TokenFromMetadata(record.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "fresh" || tok.RefreshToken != "r" || time.Until(tok.ExpiresAt) < 50*time.Minute {
		t.Fatalf("token = %+v", tok)
	}
	models, _ := record.Metadata[kiroauth.MetaModels].([]any)
	if len(models) != 1 {
		t.Fatalf("models metadata = %v", record.Metadata[kiroauth.MetaModels])
	}
	if exp, ok := record.ExpirationTime(); !ok || !exp.Equal(tok.ExpiresAt) {
		t.Fatalf("conductor expiration = %v %v, want %v", exp, ok, tok.ExpiresAt)
	}
}
