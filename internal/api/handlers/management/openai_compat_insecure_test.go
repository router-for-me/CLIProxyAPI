package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestConfigV8OpenAICompatInsecureGetPutPatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := `config-version: 8
server:
  port: 8317
api-keys:
  openai-compatibility:
    - name: compat
      base-url: https://compat.example/v1
      insecure: false
      keys:
        - api-key: key
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.GET("/v8/management/config", h.ConfigV8)
	router.GET("/v8/management/config/*path", h.ConfigV8)
	router.PUT("/v8/management/config/*path", h.ConfigV8)
	router.PATCH("/v8/management/config", h.ConfigV8)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v8/management/config/api-keys/openai-compatibility", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"insecure":false`) {
		t.Fatalf("GET body missing insecure=false: %s", recorder.Body.String())
	}

	putBody := `[{"name":"compat","base-url":"https://compat.example/v1","insecure":true,"keys":[{"api-key":"key"}]}]`
	recorder = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/v8/management/config/api-keys/openai-compatibility", strings.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	loaded, errReload := config.LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if len(loaded.OpenAICompatibility) != 1 || !loaded.OpenAICompatibility[0].Insecure {
		t.Fatalf("PUT persisted insecure = %+v, want true", loaded.OpenAICompatibility)
	}

	recorder = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v8/management/config", strings.NewReader(`{"api-keys":{"openai-compatibility":[{"name":"compat","base-url":"https://compat.example/v1","insecure":false,"keys":[{"api-key":"key"}]}]}}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	loaded, errReload = config.LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if len(loaded.OpenAICompatibility) != 1 || loaded.OpenAICompatibility[0].Insecure {
		t.Fatalf("PATCH persisted insecure = %+v, want false", loaded.OpenAICompatibility)
	}
}

func TestLegacyQuotaProbeKeepsStrictTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"summary":[{"key":"balance","label":"Balance","value":42,"unit":"credits"}]}`))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:         "legacy-quota-insecure",
		FileName:   "legacy-quota.json",
		Provider:   "probe-provider",
		Attributes: map[string]string{coreauth.AttributeInsecureTLS: "true"},
		Metadata: map[string]any{
			"quota_probe": map[string]any{"url": server.URL, "method": "GET"},
		},
	}
	authIndex := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/fetch", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.FetchCredentialQuota(ctx)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("legacy quota probe code=%d, want 502 (strict TLS); body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestAPICallTransportStrictUnlessOptedIn(t *testing.T) {
	t.Parallel()
	h := &Handler{}
	auth := &coreauth.Auth{Attributes: map[string]string{coreauth.AttributeInsecureTLS: "true"}}

	strictTransport, ok := h.apiCallTransport(auth, "").(*http.Transport)
	if !ok {
		t.Fatal("strict api-call transport is not *http.Transport")
	}
	if strictTransport.TLSClientConfig != nil && strictTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("apiCallTransport honored auth insecure policy without opt-in")
	}
	insecureTransport, ok := h.apiCallTransportWithInsecure(auth, "", true).(*http.Transport)
	if !ok {
		t.Fatal("insecure api-call transport is not *http.Transport")
	}
	if insecureTransport.TLSClientConfig == nil || !insecureTransport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("apiCallTransportWithInsecure(..., true) did not disable TLS verification")
	}
}

func TestPutOpenAICompatLegacyIgnoresInsecure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	router.PUT("/openai-compatibility", h.PutOpenAICompat)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/openai-compatibility", strings.NewReader(`[{"name":"legacy","base-url":"https://legacy.example/v1","insecure":true,"api-key-entries":[{"api-key":"key"}]}]`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("legacy PUT status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	loaded, errReload := config.LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if len(loaded.OpenAICompatibility) != 1 || loaded.OpenAICompatibility[0].Insecure {
		t.Fatalf("legacy PUT persisted insecure = %+v, want false", loaded.OpenAICompatibility)
	}
}

func TestConfigV8OpenAICompatInsecureAuthIndexes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := `config-version: 8
server:
  port: 8317
api-keys:
  openai-compatibility:
    - name: strict
      base-url: https://compat.example/v1
      insecure: false
      keys:
        - api-key: shared-key
    - name: insecure
      base-url: https://compat.example/v1
      insecure: true
      keys:
        - api-key: shared-key
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, errLoad := config.LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	auths, errSynthesize := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
		Config:      cfg,
		Now:         time.Now(),
		IDGenerator: synthesizer.NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		t.Fatalf("Synthesize() error = %v", errSynthesize)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	expectedIndexes := make(map[string]string, len(auths))
	for _, auth := range auths {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register auth: %v", errRegister)
		}
		expectedIndexes[auth.Label] = auth.EnsureIndex()
	}
	if len(expectedIndexes) != 2 || expectedIndexes["strict"] == "" || expectedIndexes["insecure"] == "" ||
		expectedIndexes["strict"] == expectedIndexes["insecure"] {
		t.Fatalf("expected distinct strict/insecure auth indexes, got %#v", expectedIndexes)
	}

	h := &Handler{cfg: cfg, configFilePath: path, authManager: manager}
	router := gin.New()
	router.GET("/v8/management/config/*path", h.ConfigV8)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v8/management/config/api-keys/openai-compatibility", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var groups []struct {
		Name string `json:"name"`
		Keys []struct {
			AuthIndex string `json:"auth_index"`
		} `json:"keys"`
	}
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &groups); errDecode != nil {
		t.Fatalf("decode GET: %v", errDecode)
	}
	if len(groups) != 2 || len(groups[0].Keys) != 1 || len(groups[1].Keys) != 1 {
		t.Fatalf("unexpected GET shape: %#v", groups)
	}
	if got := groups[0].Keys[0].AuthIndex; got != expectedIndexes["strict"] {
		t.Fatalf("strict auth_index = %q, want %q", got, expectedIndexes["strict"])
	}
	if got := groups[1].Keys[0].AuthIndex; got != expectedIndexes["insecure"] {
		t.Fatalf("insecure auth_index = %q, want %q", got, expectedIndexes["insecure"])
	}
}

func TestAPICallInsecureTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("secure-ok"))
	}))
	defer server.Close()

	h := &Handler{cfg: &config.Config{}}
	router := gin.New()
	router.POST("/api-call", func(c *gin.Context) {
		c.Set(ConfigV8ContextKey, true)
		h.APICall(c)
	})

	post := func(body string) (int, apiCallResponse) {
		t.Helper()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api-call", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		var response apiCallResponse
		if recorder.Code == http.StatusOK {
			if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
				t.Fatalf("decode response: %v", errDecode)
			}
		}
		return recorder.Code, response
	}

	if code, _ := post(`{"method":"GET","url":"` + server.URL + `"}`); code != http.StatusBadGateway {
		t.Fatalf("default TLS status = %d, want %d", code, http.StatusBadGateway)
	}
	if code, _ := post(`{"method":"GET","url":"` + server.URL + `","insecure":false}`); code != http.StatusBadGateway {
		t.Fatalf("insecure=false status = %d, want %d", code, http.StatusBadGateway)
	}
	code, response := post(`{"method":"GET","url":"` + server.URL + `","insecure":true}`)
	if code != http.StatusOK || response.StatusCode != http.StatusOK || response.Body != "secure-ok" {
		t.Fatalf("insecure=true response code=%d status=%d body=%q", code, response.StatusCode, response.Body)
	}
	code, response = post(`{"method":"GET","url":"` + server.URL + `","proxy_url":"direct","insecure":true}`)
	if code != http.StatusOK || response.StatusCode != http.StatusOK || response.Body != "secure-ok" {
		t.Fatalf("proxy_url+insecure response code=%d status=%d body=%q", code, response.StatusCode, response.Body)
	}
}

func TestAPICallInsecureTLSFromSavedAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("saved-ok"))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "openai-compat:insecure",
		Provider: "openai-compatibility",
		Label:    "compat",
		Attributes: map[string]string{
			"api_key":     "key",
			"compat_name": "compat",
			"insecure":    "true",
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	authIndex := auth.EnsureIndex()

	h := &Handler{
		cfg: &config.Config{
			OpenAICompatibility: []config.OpenAICompatibility{{
				Name:     "compat",
				BaseURL:  server.URL,
				Insecure: true,
				APIKeyEntries: []config.OpenAICompatibilityAPIKey{{
					APIKey: "key",
				}},
			}},
		},
		authManager: manager,
	}
	router := gin.New()
	router.POST("/api-call", func(c *gin.Context) {
		c.Set(ConfigV8ContextKey, true)
		h.APICall(c)
	})

	post := func(body string) (int, apiCallResponse) {
		t.Helper()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api-call", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		var response apiCallResponse
		if recorder.Code == http.StatusOK {
			if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
				t.Fatalf("decode response: %v", errDecode)
			}
		}
		return recorder.Code, response
	}

	code, response := post(`{"auth_index":"` + authIndex + `","method":"GET","url":"` + server.URL + `"}`)
	if code != http.StatusOK || response.Body != "saved-ok" {
		t.Fatalf("saved auth inference code=%d body=%q", code, response.Body)
	}
	if code, _ := post(`{"auth_index":"` + authIndex + `","method":"GET","url":"` + server.URL + `","insecure":false}`); code != http.StatusBadGateway {
		t.Fatalf("explicit insecure=false did not override saved auth: code=%d", code)
	}
}

func TestAPICallInsecureTLSUsesDistinctAuthIndexes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	strict := &coreauth.Auth{
		ID:       "openai-compat:strict",
		Provider: "openai-compatibility",
		Label:    "strict",
		Attributes: map[string]string{
			"api_key":     "shared-key",
			"base_url":    server.URL,
			"compat_name": "strict",
		},
	}
	insecure := &coreauth.Auth{
		ID:       "openai-compat:insecure",
		Provider: "openai-compatibility",
		Label:    "insecure",
		Attributes: map[string]string{
			"api_key":                     "shared-key",
			"base_url":                    server.URL,
			"compat_name":                 "insecure",
			coreauth.AttributeInsecureTLS: "true",
		},
	}
	for _, auth := range []*coreauth.Auth{strict, insecure} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register auth: %v", errRegister)
		}
		auth.EnsureIndex()
	}
	if strict.Index == insecure.Index {
		t.Fatalf("strict and insecure auth share index %q", strict.Index)
	}

	h := &Handler{cfg: &config.Config{}, authManager: manager}
	router := gin.New()
	router.POST("/api-call", func(c *gin.Context) {
		c.Set(ConfigV8ContextKey, true)
		h.APICall(c)
	})
	post := func(body string) (int, apiCallResponse) {
		t.Helper()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api-call", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		var response apiCallResponse
		if recorder.Code == http.StatusOK {
			if errDecode := json.Unmarshal(recorder.Body.Bytes(), &response); errDecode != nil {
				t.Fatalf("decode response: %v", errDecode)
			}
		}
		return recorder.Code, response
	}

	if code, _ := post(`{"auth_index":"` + strict.Index + `","method":"GET","url":"` + server.URL + `"}`); code != http.StatusBadGateway {
		t.Fatalf("strict auth index accepted self-signed certificate: code=%d", code)
	}
	code, response := post(`{"auth_index":"` + insecure.Index + `","method":"GET","url":"` + server.URL + `"}`)
	if code != http.StatusOK || response.Body != "ok" {
		t.Fatalf("insecure auth index failed code=%d body=%q", code, response.Body)
	}
}

func TestAPICallLegacyIgnoresInsecureTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "openai-compat:legacy-insecure",
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"api_key":                     "key",
			"base_url":                    server.URL,
			coreauth.AttributeInsecureTLS: "true",
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	authIndex := auth.EnsureIndex()

	h := &Handler{cfg: &config.Config{}, authManager: manager}
	router := gin.New()
	router.POST("/api-call", h.APICall)
	post := func(body string) int {
		t.Helper()
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api-call", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, req)
		return recorder.Code
	}

	if code := post(`{"method":"GET","url":"` + server.URL + `","insecure":true}`); code != http.StatusBadGateway {
		t.Fatalf("legacy api-call honored insecure=true: code=%d", code)
	}
	if code := post(`{"auth_index":"` + authIndex + `","method":"GET","url":"` + server.URL + `"}`); code != http.StatusBadGateway {
		t.Fatalf("legacy api-call inherited credential insecure policy: code=%d", code)
	}
}
