package kiro

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// redirectTransport sends every request to target while recording the original URL.
type redirectTransport struct {
	target *url.URL
	seen   []string
}

func (rt *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.seen = append(rt.seen, req.URL.String())
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func newRedirectClient(t *testing.T, handler http.HandlerFunc) (*http.Client, *redirectTransport) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := &redirectTransport{target: target}
	return &http.Client{Transport: rt}, rt
}

func TestRefreshSocial(t *testing.T) {
	var gotBody []byte
	client, rt := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accessToken":"new-access","refreshToken":"new-refresh","expiresIn":600,"profileArn":"arn:aws:codewhisperer:eu-central-1:1:profile/X"}`))
	})
	before := time.Now()
	out, err := Refresh(context.Background(), client, Token{AccessToken: "old", RefreshToken: "old-refresh", AuthMethod: AuthMethodSocial})
	if err != nil {
		t.Fatal(err)
	}
	if rt.seen[0] != "https://prod.us-east-1.auth.desktop.kiro.dev/refreshToken" {
		t.Fatalf("refresh URL = %s", rt.seen[0])
	}
	if got := ojson.GetBytes(gotBody, "refreshToken").String(); got != "old-refresh" {
		t.Fatalf("request refreshToken = %q", got)
	}
	if out.AccessToken != "new-access" || out.RefreshToken != "new-refresh" {
		t.Fatalf("tokens not updated: %+v", out)
	}
	if out.RuntimeRegion() != "eu-central-1" {
		t.Fatalf("profile ARN not updated: %q", out.ProfileArn)
	}
	if out.ExpiresAt.Before(before.Add(590*time.Second)) || out.ExpiresAt.After(before.Add(610*time.Second)) {
		t.Fatalf("expiry %v not ~600s after %v", out.ExpiresAt, before)
	}
}

func TestRefreshIdC(t *testing.T) {
	var gotBody []byte
	client, rt := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"accessToken":"idc-access","expiresIn":3600}`))
	})
	in := Token{AccessToken: "old", RefreshToken: "keep-refresh", AuthMethod: AuthMethodIdC, Region: "eu-west-1", ClientID: "cid", ClientSecret: "csecret"}
	out, err := Refresh(context.Background(), client, in)
	if err != nil {
		t.Fatal(err)
	}
	if rt.seen[0] != "https://oidc.eu-west-1.amazonaws.com/token" {
		t.Fatalf("refresh URL = %s", rt.seen[0])
	}
	for path, want := range map[string]string{"clientId": "cid", "clientSecret": "csecret", "grantType": "refresh_token", "refreshToken": "keep-refresh"} {
		if got := ojson.GetBytes(gotBody, path).String(); got != want {
			t.Fatalf("request %s = %q, want %q", path, got, want)
		}
	}
	if out.AccessToken != "idc-access" || out.RefreshToken != "keep-refresh" {
		t.Fatalf("unexpected refreshed token: %+v", out)
	}
}

func TestRefreshRejected(t *testing.T) {
	client, _ := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	_, err := Refresh(context.Background(), client, Token{RefreshToken: "r", AuthMethod: AuthMethodSocial})
	refreshErr, ok := err.(*RefreshError)
	if !ok || refreshErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("err = %v, want RefreshError 400", err)
	}
}

func TestLoadLocalIdCResolvesRegistrationAndProfile(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "kiro-auth-token.json")
	writeFile(t, tokenFile, `{"accessToken":"a","refreshToken":"r","expiresAt":"2030-01-02T03:04:05Z","authMethod":"IdC","provider":"Enterprise","region":"us-west-2","clientIdHash":"abc123"}`)
	writeFile(t, filepath.Join(dir, "abc123.json"), `{"clientId":"cid","clientSecret":"secret","expiresAt":"2030-01-01T00:00:00Z"}`)
	profile := filepath.Join(dir, "profile.json")
	writeFile(t, profile, `{"arn":"arn:aws:codewhisperer:us-east-1:123:profile/P","name":"p"}`)

	tok, err := LoadLocal(LocalPaths{TokenFile: tokenFile, ProfileFiles: []string{filepath.Join(dir, "missing.json"), profile}})
	if err != nil {
		t.Fatal(err)
	}
	want := Token{AccessToken: "a", RefreshToken: "r", ExpiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), AuthMethod: AuthMethodIdC, Provider: "Enterprise", ProfileArn: "arn:aws:codewhisperer:us-east-1:123:profile/P", Region: "us-west-2", ClientID: "cid", ClientSecret: "secret"}
	if tok != want {
		t.Fatalf("token = %+v\nwant  %+v", tok, want)
	}
	if tok.TokenType() != "SSO_OIDC" {
		t.Fatalf("TokenType = %q", tok.TokenType())
	}

	meta := map[string]any{"label": "keep"}
	tok.ApplyTo(meta)
	back, err := TokenFromMetadata(meta)
	if err != nil {
		t.Fatal(err)
	}
	if back != want || meta["label"] != "keep" || meta[MetaType] != "kiro" {
		t.Fatalf("metadata round trip = %+v (meta %v)", back, meta)
	}
}

func TestLoadLocalSocialNeedsNoRegistration(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "kiro-auth-token.json")
	writeFile(t, tokenFile, `{"accessToken":"a","refreshToken":"r","expiresAt":"2030-01-02T03:04:05Z","authMethod":"social","provider":"Github","profileArn":"arn:aws:codewhisperer:us-east-1:1:profile/S"}`)
	tok, err := LoadLocal(LocalPaths{TokenFile: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	if tok.AuthMethod != AuthMethodSocial || tok.ClientID != "" || tok.TokenType() != "" {
		t.Fatalf("unexpected social token: %+v", tok)
	}
}

func TestListModelsPaginates(t *testing.T) {
	var targets []string
	client, _ := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		targets = append(targets, r.Header.Get("x-amz-target")+" "+r.URL.Query().Get("nextToken"))
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		if r.URL.Query().Get("nextToken") == "" {
			_, _ = w.Write([]byte(`{"models":[{"modelId":"claude-sonnet-5","modelName":"Sonnet 5"}],"nextToken":"p2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"modelId":"auto"}]}`))
	})
	models, err := ListModels(context.Background(), client, Token{AccessToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "claude-sonnet-5" || models[1].ID != "auto" {
		t.Fatalf("models = %+v", models)
	}
	if len(targets) != 2 || targets[0] != "KiroControlPlaneBearerService.ListAvailableModels " {
		t.Fatalf("requests = %q", targets)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
