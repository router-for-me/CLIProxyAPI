package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func newOpenCodeAPICallHandler(t *testing.T, serverURL string) (*Handler, *coreauth.Auth) {
	t.Helper()
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	auth := &coreauth.Auth{
		ID:       "opencode-org-a.json",
		FileName: "opencode-org-a.json",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"auth_kind":     "oauth",
			"access_token":  "oc-access-token",
			"refresh_token": "oc-refresh-token",
			"org_id":        "org-a",
			"org_name":      "Alpha",
			"server":        serverURL,
			"user_id":       "user-a",
			"email":         "user@example.com",
			"expired":       expiry,
		},
		Attributes: map[string]string{
			"auth_kind": "oauth",
			"server":    serverURL,
			"org_id":    "org-a",
		},
		Storage: &opencodeauth.TokenStorage{
			Type:         opencodeauth.ProviderID,
			AuthKind:     "oauth",
			AccessToken:  "oc-access-token",
			RefreshToken: "oc-refresh-token",
			OrgID:        "org-a",
			OrgName:      "Alpha",
			Server:       serverURL,
			UserID:       "user-a",
			Email:        "user@example.com",
			Expired:      expiry,
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register opencode auth: %v", errRegister)
	}
	return &Handler{cfg: &config.Config{}, authManager: manager}, auth
}

func callOpenCodeAPI(t *testing.T, h *Handler, auth *coreauth.Auth, method, targetURL string, headers map[string]string, data string) (int, apiCallResponse) {
	t.Helper()
	router := gin.New()
	router.POST("/v8/management/requests/api-call", h.APICallV8)
	payload := map[string]any{
		"auth_index": auth.EnsureIndex(),
		"method":     method,
		"url":        targetURL,
	}
	if headers != nil {
		payload["header"] = headers
	}
	if data != "" {
		payload["data"] = data
	}
	encoded, _ := json.Marshal(payload)
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/requests/api-call", strings.NewReader(string(encoded)))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	var response apiCallResponse
	if recorder.Code == http.StatusOK {
		if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
			t.Fatalf("decode APICall response: %v (%s)", errDecode, recorder.Body.String())
		}
	}
	return recorder.Code, response
}

func TestAPICallOpenCodeAllowlistOrgBindingAndNoRedirect(t *testing.T) {
	var authHeader, orgHeader atomic.Value
	var redirectHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		_, _ = w.Write([]byte("should not be called"))
	}))
	defer redirectTarget.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
			return
		}
		authHeader.Store(r.Header.Get("Authorization"))
		orgHeader.Store(r.Header.Get("x-opencode-org-id"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	h, auth := newOpenCodeAPICallHandler(t, upstream.URL)
	rec, resp := callOpenCodeAPI(t, h, auth, http.MethodGet, upstream.URL+"/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, "")
	if rec != http.StatusOK || resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed usage call = status %d upstream %d body=%s", rec, resp.StatusCode, resp.Body)
	}
	if authHeader.Load() != "Bearer oc-access-token" || orgHeader.Load() != "org-a" {
		t.Fatalf("upstream headers = auth=%v org=%v", authHeader.Load(), orgHeader.Load())
	}

	// Case-variant organization header with the matching value is normalized.
	rec, resp = callOpenCodeAPI(t, h, auth, http.MethodGet, upstream.URL+"/inference/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$", "X-Org-Id": "org-a"}, "")
	if rec != http.StatusOK || resp.StatusCode != http.StatusOK || orgHeader.Load() != "org-a" {
		t.Fatalf("case-variant org header = status %d upstream %d org=%v", rec, resp.StatusCode, orgHeader.Load())
	}

	// Redirects must not be followed.
	rec, resp = callOpenCodeAPI(t, h, auth, http.MethodGet, upstream.URL+"/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, "")
	if rec != http.StatusOK || resp.StatusCode != http.StatusOK || redirectHits.Load() != 0 {
		t.Fatalf("redirect check = status %d upstream %d hits=%d", rec, resp.StatusCode, redirectHits.Load())
	}
}

func TestAPICallOpenCodeRejectsUnsafeRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	h, auth := newOpenCodeAPICallHandler(t, upstream.URL)
	cases := []struct {
		name    string
		url     string
		headers map[string]string
		data    string
	}{
		{"non-https different origin", "http://evil.example/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"third-party https usage origin", "https://evil.example/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"third-party https budgets origin", "https://evil.example/console/api/policies/current-budgets", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"userinfo", "https://user:pass@opencode.example/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"fragment", upstream.URL + "/zen/go/v1/usage#frag", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"path not allowed", upstream.URL + "/zen/go/v1/usage/extra", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"network path reference", upstream.URL + "//evil.example/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"traversal", upstream.URL + "/zen/go/v1/../v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"token in url", upstream.URL + "/zen/go/v1/usage?token=$TOKEN$", map[string]string{"Authorization": "Bearer $TOKEN$"}, ""},
		{"host override", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$", "hOsT": "evil.example"}, ""},
		{"token outside authorization header", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer oc-access-token", "X-Custom": "$TOKEN$"}, ""},
		{"token in body", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, `{"token":"$TOKEN$"}`},
		{"duplicate org case variants", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$", "x-org-id": "org-a", "X-Org-Id": "org-a"}, ""},
		{"both org aliases", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$", "x-org-id": "org-a", "x-opencode-org-id": "org-a"}, ""},
		{"org mismatch", upstream.URL + "/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$", "x-opencode-org-id": "org-b"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := callOpenCodeAPI(t, h, auth, http.MethodGet, tc.url, tc.headers, tc.data)
			if rec != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec)
			}
		})
	}
}

func TestValidateOpenCodeAPICallBudgetsPathAndRedirectDisabled(t *testing.T) {
	auth := &coreauth.Auth{
		Provider:   opencodeauth.ProviderID,
		Metadata:   map[string]any{"org_id": "org-a", "server": "https://console.opencode.ai"},
		Attributes: map[string]string{"org_id": "org-a", "server": "https://console.opencode.ai"},
	}
	parsed, _ := url.Parse("https://opencode.ai/console/api/policies/current-budgets")
	headers := map[string]string{"Authorization": "Bearer $TOKEN$"}
	if err := validateOpenCodeAPICall(auth, parsed, parsed.String(), headers, ""); err != nil {
		t.Fatalf("budgets path should be allowed: %v", err)
	}
	if headers["x-org-id"] != "org-a" {
		t.Fatalf("budgets org header not auto-bound: %v", headers)
	}
	if _, exists := headers["x-opencode-org-id"]; exists {
		t.Fatalf("budgets endpoint bound the usage org header: %v", headers)
	}
	budgetsAlias := map[string]string{"Authorization": "Bearer $TOKEN$", "X-OpenCode-Org-Id": "org-a"}
	if err := validateOpenCodeAPICall(auth, parsed, parsed.String(), budgetsAlias, ""); err != nil {
		t.Fatalf("budgets alias header rejected: %v", err)
	}
	if budgetsAlias["x-org-id"] != "org-a" {
		t.Fatalf("budgets alias header not canonicalized: %v", budgetsAlias)
	}
	if _, exists := budgetsAlias["x-opencode-org-id"]; exists {
		t.Fatalf("budgets alias kept usage header: %v", budgetsAlias)
	}
	duplicateAlias := map[string]string{"Authorization": "Bearer $TOKEN$", "x-org-id": "org-a", "x-opencode-org-id": "org-a"}
	if err := validateOpenCodeAPICall(auth, parsed, parsed.String(), duplicateAlias, ""); err == nil {
		t.Fatal("duplicate org header aliases must be rejected")
	}
	wrong, _ := url.Parse("https://opencode.ai/api/policies/current-budgets")
	if err := validateOpenCodeAPICall(auth, wrong, wrong.String(), map[string]string{"Authorization": "Bearer $TOKEN$"}, ""); err == nil {
		t.Fatal("budgets path without credential server prefix must be rejected")
	}
}

func TestValidateOpenCodeAPICallStrictOriginsAndOrgHeaders(t *testing.T) {
	catalog, err := opencodeauth.ParseCatalog([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}}}}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	auth := &coreauth.Auth{
		Provider:        opencodeauth.ProviderID,
		Status:          coreauth.StatusActive,
		OpenCodeCatalog: catalog,
		Metadata:        map[string]any{"org_id": "org-a", "server": "https://opencode.ai/console"},
		Attributes:      map[string]string{"org_id": "org-a", "server": "https://opencode.ai/console"},
	}
	usage, _ := url.Parse("https://zen.example/zen/go/v1/usage")
	usageHeaders := map[string]string{"Authorization": "Bearer $TOKEN$", "X-Org-Id": "org-a"}
	if err := validateOpenCodeAPICall(auth, usage, usage.String(), usageHeaders, ""); err != nil {
		t.Fatalf("active catalog origin rejected: %v", err)
	}
	if usageHeaders["x-opencode-org-id"] != "org-a" {
		t.Fatalf("usage org header not canonicalized: %v", usageHeaders)
	}
	for _, raw := range []string{
		"https://evil.example/zen/go/v1/usage",
		"https://evil.example/inference/go/v1/usage",
		"https://evil.example/console/api/policies/current-budgets",
	} {
		parsed, _ := url.Parse(raw)
		if err := validateOpenCodeAPICall(auth, parsed, raw, map[string]string{"Authorization": "Bearer $TOKEN$"}, ""); err == nil {
			t.Fatalf("third-party origin %s was allowed", raw)
		}
	}
	invalidServer := &coreauth.Auth{
		Provider:   opencodeauth.ProviderID,
		Metadata:   map[string]any{"org_id": "org-a", "server": "https://user:pass@opencode.ai/console"},
		Attributes: map[string]string{"org_id": "org-a", "server": "https://user:pass@opencode.ai/console"},
	}
	parsed, _ := url.Parse("https://opencode.ai/console/api/policies/current-budgets")
	if err := validateOpenCodeAPICall(invalidServer, parsed, parsed.String(), map[string]string{"Authorization": "Bearer $TOKEN$"}, ""); err == nil {
		t.Fatal("malformed credential server was accepted")
	}
}

func TestAPICallV0DoesNotInterceptOpenCode(t *testing.T) {
	var authHeader, orgHeader, bodyToken string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		orgHeader = r.Header.Get("x-opencode-org-id")
		bodyToken = r.Header.Get("X-Body-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	h, auth := newOpenCodeAPICallHandler(t, "https://opencode.ai/console")
	router := gin.New()
	router.POST("/v0/management/api-call", h.APICall)
	payload := map[string]any{
		"auth_index": auth.EnsureIndex(),
		"method":     http.MethodGet,
		"url":        upstream.URL + "/not/allowlisted/for/opencode",
		"header": map[string]string{
			"Authorization": "Bearer $TOKEN$",
			"X-Body-Token":  "$TOKEN$",
		},
	}
	encoded, _ := json.Marshal(payload)
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v0/management/api-call", strings.NewReader(string(encoded)))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("v0 APICall status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var response apiCallResponse
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
		t.Fatalf("decode v0 APICall response: %v", errDecode)
	}
	if response.StatusCode != http.StatusOK || authHeader != "Bearer oc-access-token" || bodyToken != "oc-access-token" || orgHeader != "" {
		t.Fatalf("v0 APICall was intercepted: upstream status=%d auth=%q body-token=%q org=%q", response.StatusCode, authHeader, bodyToken, orgHeader)
	}
}

func TestAPICallOpenCodeDoesNotFollowRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte("followed"))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()
	h, auth := newOpenCodeAPICallHandler(t, redirector.URL)
	rec, resp := callOpenCodeAPI(t, h, auth, http.MethodGet, redirector.URL+"/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, "")
	if rec != http.StatusOK || resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect response = HTTP %d upstream %d body=%s", rec, resp.StatusCode, resp.Body)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was followed %d times", targetHits.Load())
	}
}

func TestResolveOpenCodeTokenRejectsStaleCredentialVersion(t *testing.T) {
	h, auth := newOpenCodeAPICallHandler(t, "https://opencode.ai/console")
	stale := auth.Clone()
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	stale.Metadata["expired"] = past
	if storage, ok := stale.Storage.(*opencodeauth.TokenStorage); ok {
		storage.Expired = past
	}
	replacement := auth.Clone()
	replacement.Metadata["access_token"] = "replacement-token"
	replacement.Metadata["server"] = "https://other.example/console"
	replacement.Attributes["server"] = "https://other.example/console"
	if storage, ok := replacement.Storage.(*opencodeauth.TokenStorage); ok {
		storage.AccessToken = "replacement-token"
		storage.Server = "https://other.example/console"
	}
	if _, errUpdate := h.authManager.Update(context.Background(), replacement); errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}
	current, okCurrent := h.authManager.GetByID(auth.ID)
	if !okCurrent || current == nil {
		t.Fatal("replacement credential missing")
	}
	if current.CredentialVersion == stale.CredentialVersion && current.RegistrationEpoch == stale.RegistrationEpoch {
		t.Fatalf("replacement did not advance credential version: stale=%+v current=%+v", stale, current)
	}
	token, prepared, errResolve := h.resolveOpenCodeToken(context.Background(), stale, "")
	if errResolve == nil {
		t.Fatal("stale selected credential was prepared instead of rejected")
	}
	if token != "" || prepared != nil {
		t.Fatalf("stale credential returned token=%q prepared=%+v", token, prepared)
	}
}

func TestAPICallOpenCodeRevalidatesPreparedCredential(t *testing.T) {
	var authHeader, orgHeader atomic.Value
	var refreshCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/device/token":
			refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"refreshed-token","refresh_token":"refreshed-refresh","org_id":"org-a","token_type":"Bearer","expires_in":3600}`))
		case "/zen/go/v1/usage":
			authHeader.Store(r.Header.Get("Authorization"))
			orgHeader.Store(r.Header.Get("x-opencode-org-id"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	auth := &coreauth.Auth{
		ID:       "opencode-refresh.json",
		FileName: "opencode-refresh.json",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"auth_kind":     "oauth",
			"access_token":  "stale-token",
			"refresh_token": "old-refresh",
			"server":        server.URL,
			"expired":       past,
		},
		Attributes: map[string]string{
			"auth_kind": "oauth",
			"server":    server.URL,
		},
		Storage: &opencodeauth.TokenStorage{
			Type:         opencodeauth.ProviderID,
			AuthKind:     "oauth",
			AccessToken:  "stale-token",
			RefreshToken: "old-refresh",
			Server:       server.URL,
			Expired:      past,
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register opencode auth: %v", errRegister)
	}
	h := &Handler{cfg: &config.Config{}, authManager: manager}
	rec, resp := callOpenCodeAPI(t, h, auth, http.MethodGet, server.URL+"/zen/go/v1/usage", map[string]string{"Authorization": "Bearer $TOKEN$"}, "")
	if rec != http.StatusOK || resp.StatusCode != http.StatusOK {
		t.Fatalf("usage call = status %d upstream %d body=%s", rec, resp.StatusCode, resp.Body)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", refreshCalls.Load())
	}
	if authHeader.Load() != "Bearer refreshed-token" {
		t.Fatalf("upstream authorization = %v", authHeader.Load())
	}
	if orgHeader.Load() != "org-a" {
		t.Fatalf("prepared credential organization header = %v", orgHeader.Load())
	}
}

func TestPatchAuthFileFieldsOpenCodeServerValidationOnlyOnV8(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{
		ID:       "opencode.json",
		FileName: "opencode.json",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{"type": opencodeauth.ProviderID},
	}); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	patch := func(v8 bool, body string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(body))
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		h.PatchAuthFileFields(ctx)
		return rec.Code
	}
	if code := patch(false, `{"name":"opencode.json","server":"ftp://opencode.ai"}`); code != http.StatusOK {
		t.Fatalf("v0 patch status = %d, want 200", code)
	}
	if code := patch(false, `{"name":"opencode.json","server.host":"legacy.example"}`); code != http.StatusOK {
		t.Fatalf("v0 nested patch status = %d, want 200", code)
	}
	if code := patch(true, `{"name":"opencode.json","server":"ftp://opencode.ai"}`); code != http.StatusBadRequest {
		t.Fatalf("v8 malformed server status = %d, want 400", code)
	}
	if code := patch(true, `{"name":"opencode.json","server.host":"evil.example"}`); code != http.StatusBadRequest {
		t.Fatalf("v8 nested server status = %d, want 400", code)
	}
}

func TestAuthFileEntryExposesOpenCodeMetadataOnlyOnV8(t *testing.T) {
	auth := &coreauth.Auth{
		ID:       "opencode-org-b.json",
		FileName: "opencode-org-b.json",
		Provider: opencodeauth.ProviderID,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"access_token":  "secret-access-token",
			"refresh_token": "secret-refresh-token",
			"org_id":        "org-b",
			"org_name":      " Beta\nTeam ",
			"server":        "https://console.opencode.ai/",
		},
		Attributes: map[string]string{"runtime_only": "true"},
	}
	h := &Handler{cfg: &config.Config{AuthDir: t.TempDir()}}
	v8 := h.buildAuthFileEntry(auth, authFileQuotaContext{v8: true})
	if v8["org_id"] != "org-b" || v8["org_name"] != "BetaTeam" || v8["server"] != "https://opencode.ai/console" {
		t.Fatalf("v8 metadata = org_id=%v org_name=%v server=%v", v8["org_id"], v8["org_name"], v8["server"])
	}
	if _, exists := v8["access_token"]; exists {
		t.Fatal("v8 entry leaked access token")
	}
	v0 := h.buildAuthFileEntry(auth, authFileQuotaContext{})
	for _, key := range []string{"org_id", "org_name", "server"} {
		if _, exists := v0[key]; exists {
			t.Fatalf("v0 entry exposed %s: %v", key, v0[key])
		}
	}
}

func TestAuthFilesListFromDiskOpenCodeMetadataOnlyOnV8(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	raw := `{"type":"opencode","email":"user@example.com","org_id":"org-b","org_name":"Beta","server":"https://console.opencode.ai"}`
	if err := os.WriteFile(filepath.Join(authDir, "opencode-org-b.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	list := func(v8 bool) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("ListAuthFiles status = %d body=%s", rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		files, _ := payload["files"].([]any)
		if len(files) != 1 {
			t.Fatalf("files = %#v", payload)
		}
		entry, _ := files[0].(map[string]any)
		return entry
	}
	v8 := list(true)
	if v8["org_id"] != "org-b" || v8["org_name"] != "Beta" || v8["server"] != "https://opencode.ai/console" {
		t.Fatalf("v8 disk entry = %#v", v8)
	}
	v0 := list(false)
	for _, key := range []string{"org_id", "org_name", "server"} {
		if _, exists := v0[key]; exists {
			t.Fatalf("v0 disk entry exposed %s: %v", key, v0[key])
		}
	}
}

func TestGetAuthFileModelsExposesSourceModelIDOnV8(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reg := registry.GetGlobalRegistry()
	clientID := t.Name()
	reg.RegisterClient(clientID, opencodeauth.ProviderID, []*registry.ModelInfo{{
		ID:            "opencode-go/kimi-k2.5",
		SourceModelID: "opencode-go/kimi-k2.5",
		DisplayName:   "Kimi",
		Type:          opencodeauth.ProviderID,
		OwnedBy:       opencodeauth.ProviderID,
	}})
	t.Cleanup(func() { reg.UnregisterClient(clientID) })
	h := &Handler{}
	query := func(v8 bool) map[string]any {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials/models?name="+clientID, nil)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		h.GetAuthFileModels(ctx)
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		models, _ := payload["models"].([]any)
		if len(models) != 1 {
			t.Fatalf("models = %#v", payload)
		}
		entry, _ := models[0].(map[string]any)
		return entry
	}
	if got := query(true)["source_model_id"]; got != "opencode-go/kimi-k2.5" {
		t.Fatalf("v8 source_model_id = %v", got)
	}
	if _, exists := query(false)["source_model_id"]; exists {
		t.Fatal("v0 models response exposed source_model_id")
	}
}

func TestOpenCodeOrganizationIdentityAndRecoveryTarget(t *testing.T) {
	auth := &coreauth.Auth{
		ID:       "opencode-target.json",
		FileName: "opencode-target.json",
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":     opencodeauth.ProviderID,
			"user_id":  "user-a",
			"email":    "user@example.com",
			"org_id":   "org-a",
			"org_name": "Alpha",
			"server":   "https://opencode.ai/console",
		},
		Attributes: map[string]string{"server": "https://opencode.ai/console"},
	}
	if got := authIdentityOrganizationID(auth); got != "org-a" {
		t.Fatalf("authIdentityOrganizationID() = %q, want org-a", got)
	}
	target := oauthRecoveryTarget{AuthID: auth.ID, FileName: auth.FileName, Provider: opencodeauth.ProviderID, Server: "https://opencode.ai/console", Email: "user@example.com", AccountID: "user-a", OrganizationID: "org-a"}
	matching := &coreauth.Auth{
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":    opencodeauth.ProviderID,
			"user_id": "user-a",
			"email":   "user@example.com",
			"org_id":  "org-a",
			"server":  "https://console.opencode.ai",
		},
	}
	if !applyOAuthRecoveryTargetToRecord(target, matching) {
		t.Fatal("matching OpenCode organization recovery was rejected")
	}
	drifted := &coreauth.Auth{
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":    opencodeauth.ProviderID,
			"user_id": "user-a",
			"email":   "user@example.com",
			"org_id":  "org-b",
		},
	}
	if applyOAuthRecoveryTargetToRecord(target, drifted) {
		t.Fatal("OpenCode organization drift must be rejected")
	}
	otherServer := &coreauth.Auth{
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":    opencodeauth.ProviderID,
			"user_id": "user-a",
			"email":   "user@example.com",
			"org_id":  "org-a",
			"server":  "https://custom.example/console",
		},
	}
	if applyOAuthRecoveryTargetToRecord(target, otherServer) {
		t.Fatal("OpenCode server drift must be rejected")
	}
	noOrgTarget := target
	noOrgTarget.OrganizationID = ""
	unexpectedOrg := &coreauth.Auth{
		Provider: opencodeauth.ProviderID,
		Metadata: map[string]any{
			"type":    opencodeauth.ProviderID,
			"user_id": "user-a",
			"email":   "user@example.com",
			"org_id":  "org-b",
			"server":  "https://opencode.ai/console",
		},
	}
	if applyOAuthRecoveryTargetToRecord(noOrgTarget, unexpectedOrg) {
		t.Fatal("OpenCode organization appeared when target organization was empty")
	}
	noOrgMatch := matching.Clone()
	delete(noOrgMatch.Metadata, "org_id")
	if !applyOAuthRecoveryTargetToRecord(noOrgTarget, noOrgMatch) {
		t.Fatal("matching OpenCode account without an organization was rejected")
	}
}

type openCodeHandlerFakeService struct {
	server, org string
	startErr    error
	started     *opencodeauth.DeviceCodeResponse
	waited      chan struct{}
}

func (f *openCodeHandlerFakeService) StartDeviceFlow(_ context.Context, server string) (*opencodeauth.DeviceCodeResponse, error) {
	f.server = server
	if f.startErr != nil {
		return nil, f.startErr
	}
	if f.started == nil {
		f.started = &opencodeauth.DeviceCodeResponse{DeviceCode: "dev", UserCode: "ABCD", VerificationURIComplete: "https://opencode.ai/console/device?code=ABCD", ExpiresIn: 60, Interval: 1}
	}
	return f.started, nil
}

func (f *openCodeHandlerFakeService) WaitForAuthorization(_ context.Context, server string, _ *opencodeauth.DeviceCodeResponse, org string) (*opencodeauth.AuthBundle, error) {
	f.server = server
	f.org = org
	if f.waited != nil {
		select {
		case <-f.waited:
		default:
			close(f.waited)
		}
	}
	return nil, errors.New("not authorized in test")
}

func TestStartOAuthV8OpenCodeRejectsInvalidParamsAndCapsExpiry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &openCodeHandlerFakeService{started: &opencodeauth.DeviceCodeResponse{DeviceCode: "dev", UserCode: "ABCD", VerificationURIComplete: "https://opencode.ai/console/device?code=ABCD", ExpiresIn: 7200, Interval: 1}}
	previous := newOpenCodeOAuthService
	newOpenCodeOAuthService = func(_ *config.Config, _ string) openCodeOAuthService { return fake }
	t.Cleanup(func() { newOpenCodeOAuthService = previous })
	h := &Handler{cfg: &config.Config{AuthDir: t.TempDir()}}
	router := gin.New()
	router.POST("/v8/management/oauth/auth-url", h.StartOAuthV8)
	for _, tc := range []struct {
		name   string
		target string
		body   string
		status int
	}{
		{"non-string body server", "/v8/management/oauth/auth-url", `{"provider":"opencode","server":123}`, http.StatusBadRequest},
		{"non-string body org", "/v8/management/oauth/auth-url", `{"provider":"opencode","org_id":123}`, http.StatusBadRequest},
		{"conflicting server query and body", "/v8/management/oauth/auth-url?provider=opencode&server=https%3A%2F%2Fopencode.ai%2Fconsole", `{"provider":"opencode","server":"https://custom.example/console"}`, http.StatusBadRequest},
		{"conflicting org query and body", "/v8/management/oauth/auth-url?provider=opencode&org_id=org-a", `{"provider":"opencode","org_id":"org-b"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d body=%s, want %d", rec.Code, rec.Body.String(), tc.status)
			}
		})
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/oauth/auth-url", strings.NewReader(`{"provider":"opencode","server":"https://console.opencode.ai","org_id":"org-b"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	expiresIn, _ := payload["expires_in"].(float64)
	if expiresIn != float64(oauthSessionTTL/time.Second) {
		t.Fatalf("expires_in = %v, want %d", payload["expires_in"], int(oauthSessionTTL/time.Second))
	}
	state, _ := payload["state"].(string)
	if len(state) != 32 {
		t.Fatalf("state = %q, want 32 hex characters", state)
	}
	CancelOAuthSession(state)
}

func TestOpenCodeCredentialRejectsMalformedServerViaPatchAndUpload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, auth := newOpenCodeAPICallHandler(t, "https://opencode.ai/console")
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"`+auth.ID+`","server":"ftp://opencode.ai"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Set(ConfigV8ContextKey, true)
	h.PatchAuthFileFields(ctx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("patch malformed server status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	uploadHandler := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	rec = httptest.NewRecorder()
	uploadCtx, _ := gin.CreateTestContext(rec)
	uploadCtx.Request = httptest.NewRequest(http.MethodPost, "/v8/management/credentials?name=bad.json", strings.NewReader(`{"type":"opencode","server":"https://user:pass@opencode.ai/console"}`))
	uploadCtx.Request.Header.Set("Content-Type", "application/json")
	uploadHandler.UploadAuthFileV8(uploadCtx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("upload malformed server status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}
	if entries, errRead := os.ReadDir(authDir); errRead != nil || len(entries) != 0 {
		t.Fatalf("auth dir entries = %v (err %v), want none", entries, errRead)
	}
}

func TestStartOAuthV8OpenCodeDeviceFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fake := &openCodeHandlerFakeService{waited: make(chan struct{})}
	previous := newOpenCodeOAuthService
	newOpenCodeOAuthService = func(_ *config.Config, _ string) openCodeOAuthService { return fake }
	t.Cleanup(func() { newOpenCodeOAuthService = previous })

	h := &Handler{cfg: &config.Config{AuthDir: t.TempDir()}}
	router := gin.New()
	router.GET("/v8/management/oauth/auth-url", h.StartOAuthV8)
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=opencode&server=https://console.opencode.ai&org_id=org-b", nil)
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("StartOAuthV8 status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["flow"] != "device" || payload["user_code"] != "ABCD" || payload["url"] != "https://opencode.ai/console/device?code=ABCD" {
		t.Fatalf("OAuth response = %#v", payload)
	}
	state, _ := payload["state"].(string)
	if state == "" || !IsOAuthSessionPending(state, opencodeauth.ProviderID) {
		t.Fatalf("pending state = %q", state)
	}
	<-fake.waited
	if fake.server != "https://opencode.ai/console" || fake.org != "org-b" {
		t.Fatalf("service input = server=%q org=%q", fake.server, fake.org)
	}
	cancelRecorder := httptest.NewRecorder()
	cancelReq := httptest.NewRequest(http.MethodDelete, "/v8/management/oauth/session?state="+state, nil)
	router.DELETE("/v8/management/oauth/session", h.CancelAuthSession)
	router.ServeHTTP(cancelRecorder, cancelReq)
	CancelOAuthSession(state)
}
