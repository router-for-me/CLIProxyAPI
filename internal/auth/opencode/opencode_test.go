package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestDeviceFlowPendingSlowDownAndOrganizationSelection(t *testing.T) {
	var tokenCalls atomic.Int32
	var tokenRequests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/device/code":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("device code request headers = %s", r.Header.Get("Content-Type"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_code":"dev-1","user_code":"ABCD","verification_uri":"/device","verification_uri_complete":"/device?code=ABCD","expires_in":120,"interval":1}`))
		case "/auth/device/token":
			var body map[string]any
			if err := decodeJSONRequest(r, &body); err != nil {
				t.Errorf("decode token body: %v", err)
			}
			tokenRequests = append(tokenRequests, body)
			call := tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch call {
			case 1:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"slow_down"}`))
			default:
				_, _ = w.Write([]byte(`{"access_token":"access-new","refresh_token":"refresh-new","token_type":"Bearer","expires_in":3600}`))
			}
		case "/api/user":
			if r.Header.Get("Authorization") != "Bearer access-new" {
				t.Errorf("user auth = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"user-1","email":"user@example.com"}`))
		case "/api/orgs":
			if r.Header.Get("Authorization") != "Bearer access-new" {
				t.Errorf("orgs auth = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"org-z","name":"Zeta"},{"id":"org-a","name":"Alpha"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var waits []time.Duration
	auth := NewOpenCodeAuthWithHTTPClient(server.Client())
	auth.SetNowFunc(func() time.Time { return now })
	auth.SetPollWait(func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		now = now.Add(d)
		return nil
	})
	code, err := auth.StartDeviceFlow(context.Background(), server.URL+"/")
	if err != nil {
		t.Fatalf("StartDeviceFlow() error = %v", err)
	}
	if code.DeviceCode != "dev-1" || code.VerificationURIComplete != server.URL+"/device?code=ABCD" {
		t.Fatalf("device code = %+v", code)
	}
	bundle, err := auth.WaitForAuthorization(context.Background(), server.URL, code, "")
	if err != nil {
		t.Fatalf("WaitForAuthorization() error = %v", err)
	}
	if tokenCalls.Load() != 3 {
		t.Fatalf("token calls = %d, want 3", tokenCalls.Load())
	}
	if len(waits) != 3 || waits[0] != time.Second || waits[1] != time.Second || waits[2] != 6*time.Second {
		t.Fatalf("poll waits = %v, want [1s 1s 6s]", waits)
	}
	if bundle.Organization.ID != "org-a" || bundle.Organization.Name != "Alpha" {
		t.Fatalf("selected org = %+v, want Alpha", bundle.Organization)
	}
	if bundle.TokenData == nil || bundle.TokenData.ExpiresAt != now.Unix()+3600 {
		t.Fatalf("token expiry = %+v now=%d", bundle.TokenData, now.Unix())
	}
	if len(tokenRequests) < 1 {
		t.Fatal("no token requests captured")
	}
	first := tokenRequests[0]
	if first["client_id"] != ClientID || first["device_code"] != "dev-1" || first["grant_type"] != deviceCodeGrantType {
		t.Fatalf("device token payload = %#v", first)
	}
}

func TestDeviceFlowExpiryAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/device/code" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_code":"dev","user_code":"CODE","verification_uri_complete":"http://example.test/device","expires_in":2,"interval":1}`))
			return
		}
		if r.URL.Path == "/auth/device/token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	auth := NewOpenCodeAuthWithHTTPClient(server.Client())
	auth.SetNowFunc(func() time.Time { return now })
	auth.SetPollWait(func(_ context.Context, d time.Duration) error {
		now = now.Add(d)
		return nil
	})
	code := &DeviceCodeResponse{DeviceCode: "dev", UserCode: "CODE", ExpiresIn: 2, Interval: 1}
	if _, err := auth.PollForToken(context.Background(), server.URL, code); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("PollForToken() expired error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	auth.SetPollWait(func(ctx context.Context, _ time.Duration) error { return ctx.Err() })
	if _, err := auth.PollForToken(ctx, server.URL, code); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("PollForToken() cancel error = %v", err)
	}
}

func TestOrganizationSelectionRules(t *testing.T) {
	orgs := []Organization{{ID: "org-b", Name: "Beta"}, {ID: "org-a", Name: "Alpha"}}
	for _, tc := range []struct {
		name              string
		orgs              []Organization
		explicit, grantID string
		wantID            string
		wantErr           bool
	}{
		{"grant matches", orgs, "", "org-b", "org-b", false},
		{"grant missing", orgs, "", "org-x", "", true},
		{"grant conflicts explicit", orgs, "org-a", "org-b", "", true},
		{"explicit selected", orgs, "org-b", "", "org-b", false},
		{"explicit missing", orgs, "org-x", "", "", true},
		{"sorted first", orgs, "", "", "org-a", false},
		{"empty orgs", nil, "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, err := SelectOrganization(tc.orgs, tc.explicit, tc.grantID)
			if (err != nil) != tc.wantErr {
				t.Fatalf("SelectOrganization() err = %v, wantErr=%v", err, tc.wantErr)
			}
			if err == nil && org.ID != tc.wantID {
				t.Fatalf("org.ID = %q, want %q", org.ID, tc.wantID)
			}
		})
	}
}

func TestRefreshTokenPreservesSingleflightRotationAndMapsTerminalInvalidGrant(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/device/token" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		startedOnce.Do(func() { close(started) })
		<-release
		var body map[string]any
		_ = decodeJSONRequest(r, &body)
		if body["refresh_token"] == "bad-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":60}`))
	}))
	defer server.Close()

	auth := NewOpenCodeAuthWithHTTPClient(server.Client())
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	auth.SetNowFunc(func() time.Time { return now })
	type result struct {
		token *TokenData
		err   error
	}
	first := make(chan result, 1)
	go func() {
		token, err := auth.RefreshToken(context.Background(), server.URL, "good-token")
		first <- result{token: token, err: err}
	}()
	<-started
	secondEntered := make(chan struct{})
	second := make(chan result, 1)
	go func() {
		close(secondEntered)
		token, err := auth.RefreshToken(context.Background(), server.URL, "good-token")
		second <- result{token: token, err: err}
	}()
	<-secondEntered
	prev := runtime.GOMAXPROCS(1)
	runtime.Gosched()
	runtime.GOMAXPROCS(prev)
	close(release)
	res1, res2 := <-first, <-second
	if res1.err != nil || res2.err != nil {
		t.Fatalf("refresh errors = %v / %v", res1.err, res2.err)
	}
	if res1.token.AccessToken != "rotated-access" || res2.token.RefreshToken != "rotated-refresh" {
		t.Fatalf("tokens = %+v / %+v", res1.token, res2.token)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1", got)
	}

	calls.Store(0)
	token, err := auth.RefreshToken(context.Background(), server.URL, "bad-token")
	if err == nil || token != nil {
		t.Fatalf("invalid_grant refresh = %v, %v", token, err)
	}
	var authErr *RefreshError
	if !errors.As(err, &authErr) || authErr.Code != "invalid_grant" || authErr.HTTPStatus != http.StatusUnauthorized || authErr.Retryable {
		t.Fatalf("invalid_grant error = %#v", err)
	}
	if strings.Contains(err.Error(), "bad-token") {
		t.Fatalf("error leaked refresh token: %v", err)
	}
}

func TestRefreshTokenRedactsServerBodySecrets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"access_token":"secret-access","refresh_token":"secret-refresh"}`))
	}))
	defer server.Close()
	auth := NewOpenCodeAuthWithHTTPClient(server.Client())
	_, err := auth.RefreshToken(context.Background(), server.URL, "secret-refresh")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "secret-refresh") || strings.Contains(err.Error(), "secret-access") {
		t.Fatalf("error leaked token material: %v", err)
	}
}

func TestNormalizeServerCanonicalizationAndEndpointValidation(t *testing.T) {
	got, err := NormalizeServer(" HTTPS://Console.OpenCode.ai/ ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://opencode.ai/console" {
		t.Fatalf("normalized server = %q", got)
	}
	if _, err := NormalizeServer("ftp://opencode.ai"); err == nil {
		t.Fatal("expected invalid scheme error")
	}
	if _, err := NormalizeServer("https://user:pass@opencode.ai"); err == nil {
		t.Fatal("expected userinfo rejection")
	}
	if _, err := ValidateEndpointURL("http://opencode.ai/zen"); err == nil {
		t.Fatal("expected http endpoint rejection")
	}
	if _, err := ValidateEndpointURL("https://user@opencode.ai/zen"); err == nil {
		t.Fatal("expected userinfo endpoint rejection")
	}
	if _, err := ValidateHeaders(map[string]string{"Authorization": "Bearer x"}); err == nil {
		t.Fatal("expected sensitive header rejection")
	}
}

func TestNormalizeServerHardening(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		err  bool
	}{
		{"https://console.opencode.ai:443/", "https://opencode.ai/console", false},
		{"http://console.opencode.ai:80", "http://opencode.ai/console", false},
		{"https://console.opencode.ai:8443/", "https://opencode.ai:8443/console", false},
		{"https://notconsole.opencode.ai/", "https://notconsole.opencode.ai", false},
		{"https://staging.console.opencode.ai/console", "https://staging.console.opencode.ai/console", false},
		{"https://console.opencode.ai/consolefoo", "https://opencode.ai/console/consolefoo", false},
		{"https://console.opencode.ai/console/api", "https://opencode.ai/console/api", false},
		{"https://opencode.ai/console/a%20b", "https://opencode.ai/console/a%20b", false},
		{"https://opencode.ai/console/%2e%2e/secret", "", true},
		{"https://opencode.ai/console/a%2fb", "", true},
		{"https://opencode.ai/console//double", "", true},
		{"https://opencode.ai/console/./dot", "", true},
	} {
		got, err := NormalizeServer(tc.raw)
		if (err != nil) != tc.err {
			t.Fatalf("NormalizeServer(%q) error = %v, wantErr=%v", tc.raw, err, tc.err)
		}
		if err == nil && got != tc.want {
			t.Fatalf("NormalizeServer(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestOriginKeySeparatesIPv6HostAndPort(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://[::1]/", "https://[::1]"},
		{"https://[::1]:443/", "https://[::1]"},
		{"http://[::1]:80/", "http://[::1]"},
		{"http://[::1]:8080/", "http://[::1]:8080"},
		{"https://[0:0:0:0:0:0:0:1]:8443/", "https://[0:0:0:0:0:0:0:1]:8443"},
	} {
		got, err := NormalizeServer(tc.raw)
		if err != nil {
			t.Fatalf("NormalizeServer(%q) error = %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeServer(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	withPort, okWithPort := OriginKey("http://[::1]:8080/path")
	withoutPort, okWithoutPort := OriginKey("http://[::1:8080]/path")
	if !okWithPort || !okWithoutPort || withPort == withoutPort {
		t.Fatalf("IPv6 origin keys collided: %q vs %q", withPort, withoutPort)
	}
	if SameOrigin("http://[::1]:8080/a", "http://[::1:8080]/b") {
		t.Fatal("IPv6 host and port concatenation collided")
	}
	if !SameOrigin("https://[::1]/a", "https://[0:0:0:0:0:0:0:1]:443/b") {
		t.Fatal("equivalent IPv6 origins with default port did not match")
	}
}

func TestVerificationURLValidationRejectsUnsafeSchemes(t *testing.T) {
	server := "https://opencode.ai/console"
	for _, raw := range []string{"javascript:alert(1)", "JaVaScRiPt:alert(1)", "file:///etc/passwd", "data:text/html,hi", "ftp://opencode.ai/device", "https://user:pass@opencode.ai/device", "http://evil.example/device"} {
		if resolved := ResolveVerificationURL(server, raw); resolved != "" {
			t.Fatalf("ResolveVerificationURL(%q) = %q, want empty", raw, resolved)
		}
		if err := ValidateVerificationURL(server, raw); err == nil {
			t.Fatalf("ValidateVerificationURL(%q) accepted unsafe URL", raw)
		}
	}
	for _, tc := range []struct {
		server, raw, want string
	}{
		{server, "device?code=ABCD", "https://opencode.ai/console/device?code=ABCD"},
		{server, "https://verify.example/device?code=ABCD", "https://verify.example/device?code=ABCD"},
		{server, "http://127.0.0.1:8080/device?code=ABCD", "http://127.0.0.1:8080/device?code=ABCD"},
		{server, "http://localhost:4317/device", "http://localhost:4317/device"},
		{"http://console.example:4317/console", "http://console.example:4317/device", "http://console.example:4317/device"},
	} {
		resolved, err := ResolveAndValidateVerificationURL(tc.server, tc.raw)
		if err != nil || resolved != tc.want {
			t.Fatalf("ResolveAndValidateVerificationURL(%q, %q) = %q, %v; want %q", tc.server, tc.raw, resolved, err, tc.want)
		}
	}
}

func TestStartDeviceFlowRejectsUnsafeVerificationURL(t *testing.T) {
	for _, unsafeURI := range []string{"javascript:alert(1)", "file:///etc/passwd", "data:text/html,hi"} {
		t.Run(unsafeURI, func(t *testing.T) {
			password := unsafeURI
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/auth/device/code" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"device_code":"dev","user_code":"CODE","verification_uri_complete":"` + password + `","expires_in":120,"interval":1}`))
			}))
			defer server.Close()
			auth := NewOpenCodeAuthWithHTTPClient(server.Client())
			if _, err := auth.StartDeviceFlow(context.Background(), server.URL); err == nil {
				t.Fatalf("StartDeviceFlow accepted unsafe verification URL %q", unsafeURI)
			}
		})
	}
}

func decodeJSONRequest(r *http.Request, out any) error {
	dec := json.NewDecoder(r.Body)
	return dec.Decode(out)
}
