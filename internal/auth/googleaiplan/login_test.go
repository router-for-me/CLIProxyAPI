package googleaiplan

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
)

func TestBuildAuthorizationURL(t *testing.T) {
	raw := BuildAuthorizationURL("cid", "", "http://127.0.0.1:1234/callback", "chal", "st")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if u.Scheme != "https" || u.Host != "accounts.google.com" || u.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("unexpected endpoint: %s", raw)
	}
	q := u.Query()
	want := map[string]string{
		"client_id":             "cid",
		"redirect_uri":          "http://127.0.0.1:1234/callback",
		"response_type":         "code",
		"scope":                 Scopes,
		"state":                 "st",
		"code_challenge":        "chal",
		"code_challenge_method": "S256",
		"access_type":           "offline",
		"prompt":                "consent",
	}
	for key, value := range want {
		if got := q.Get(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	if !strings.Contains(q.Get("scope"), QuotaScope) {
		t.Errorf("scope missing plan quota scope: %q", q.Get("scope"))
	}
	if got := BuildAuthorizationURL("cid", "https://sandbox.example/auth", "http://127.0.0.1:1/callback", "c", "s"); !strings.HasPrefix(got, "https://sandbox.example/auth?") {
		t.Errorf("endpoint override not honored: %s", got)
	}
}

func testIDToken(t *testing.T, claims string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(claims))
	return header + "." + payload + ".sig"
}

func TestCreateAuthRecord(t *testing.T) {
	dpopKey, errKey := GenerateDPoPKey()
	if errKey != nil {
		t.Fatal(errKey)
	}
	record, err := CreateAuthRecord(RecordRequest{
		Token: &RefreshResult{TokenResponse: TokenResponse{
			AccessToken:  "at",
			RefreshToken: "rt",
			ExpiresIn:    3600,
			IDToken:      testIDToken(t, `{"email":"hank@example.com","sub":"12345"}`),
		}},
		IDToken:       testIDToken(t, `{"email":"hank@example.com","sub":"12345"}`),
		DPoPKey:       dpopKey,
		ClientID:      "cid",
		ClientSecret:  "secret",
		TokenEndpoint: "https://oauth2.googleapis.com/token",
		BaseURL:       "https://sandbox.example",
	})
	if err != nil {
		t.Fatalf("CreateAuthRecord: %v", err)
	}
	if record.Provider != "google-ai-plan" {
		t.Errorf("provider = %q", record.Provider)
	}
	if record.ID != "google-ai-plan-hank@example.com.json" || record.FileName != record.ID {
		t.Errorf("file name = %q", record.ID)
	}
	if record.Label != "Google AI Plan (hank@example.com)" {
		t.Errorf("label = %q", record.Label)
	}
	if record.Attributes["client_id"] != "cid" || record.Attributes["token_endpoint"] != "https://oauth2.googleapis.com/token" || record.Attributes["base_url"] != "https://sandbox.example" {
		t.Errorf("attributes = %v", record.Attributes)
	}
	var storedKey DPoPKey
	if err := json.Unmarshal([]byte(record.Metadata["dpop_key"].(string)), &storedKey); err != nil {
		t.Fatalf("stored DPoP key: %v", err)
	}
	if storedKey.D != dpopKey.D || storedKey.X != dpopKey.X || storedKey.Y != dpopKey.Y {
		t.Error("stored DPoP key does not round-trip")
	}
	if record.Metadata["access_token"] != "at" || record.Metadata["refresh_token"] != "rt" {
		t.Errorf("tokens not stored: %v", record.Metadata)
	}
	if _, err := time.Parse(time.RFC3339, record.Metadata["expires"].(string)); err != nil {
		t.Errorf("expires not RFC3339: %v", err)
	}

	if _, err := CreateAuthRecord(RecordRequest{Token: nil, DPoPKey: dpopKey}); err == nil {
		t.Error("missing token must fail")
	}
	if _, err := CreateAuthRecord(RecordRequest{
		Token:   &RefreshResult{TokenResponse: TokenResponse{AccessToken: "at", ExpiresIn: 60}},
		DPoPKey: nil,
	}); err == nil {
		t.Error("missing DPoP key must fail")
	}

	// No email and no subject: the identifier falls back to a token digest,
	// and the sanitized filename must not carry path characters.
	record, err = CreateAuthRecord(RecordRequest{
		Token:   &RefreshResult{TokenResponse: TokenResponse{AccessToken: "at", ExpiresIn: 60}},
		IDToken: testIDToken(t, `{"email":"h/a n k@ex.com","sub":"u/1"}`),
		DPoPKey: dpopKey,
	})
	if err != nil {
		t.Fatalf("CreateAuthRecord: %v", err)
	}
	if strings.ContainsAny(record.ID, "/ ") {
		t.Errorf("file name has path characters: %q", record.ID)
	}
}

func TestOAuthServerCallback(t *testing.T) {
	server := NewOAuthServer(0)
	port, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()

	go func() {
		res, errWait := server.WaitForCallback(2 * time.Second)
		if errWait != nil || res.Code != "the-code" || res.State != "the-state" {
			t.Errorf("callback result = %+v, err = %v", res, errWait)
		}
	}()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/callback?code=the-code&state=the-state&error=", port))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("callback status = %d", resp.StatusCode)
	}

	// A second callback lands only in the buffered channel; no panic, no block.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/callback?code=again&state=the-state", nil)
	server.server.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("second callback status = %d", w.Code)
	}
}
