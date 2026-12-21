package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestOpenAICompatInsecureGetPutPatch(t *testing.T) {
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
	router.GET("/openai-compatibility", h.GetOpenAICompat)
	router.PUT("/openai-compatibility", h.PutOpenAICompat)
	router.PATCH("/openai-compatibility", h.PatchOpenAICompat)

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/openai-compatibility", strings.NewReader(`[{"name":"compat","base-url":"https://compat.example/v1","insecure":true,"api-key-entries":[{"api-key":"key"}]}]`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/openai-compatibility", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		OpenAICompatibility []struct {
			Insecure bool `json:"insecure"`
		} `json:"openai-compatibility"`
	}
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
		t.Fatalf("decode GET: %v", errDecode)
	}
	if len(body.OpenAICompatibility) != 1 || !body.OpenAICompatibility[0].Insecure {
		t.Fatalf("GET insecure = %#v, want true", body.OpenAICompatibility)
	}

	recorder = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/openai-compatibility", strings.NewReader(`{"index":0,"value":{"insecure":false}}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if len(h.cfg.OpenAICompatibility) != 1 || h.cfg.OpenAICompatibility[0].Insecure {
		t.Fatalf("PATCH did not update insecure: %+v", h.cfg.OpenAICompatibility)
	}

	loaded, errReload := config.LoadConfig(path)
	if errReload != nil {
		t.Fatal(errReload)
	}
	if len(loaded.OpenAICompatibility) != 1 || loaded.OpenAICompatibility[0].Insecure {
		t.Fatalf("persisted insecure = %+v, want false", loaded.OpenAICompatibility)
	}
}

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

func TestAPICallInsecureTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("secure-ok"))
	}))
	defer server.Close()

	h := &Handler{cfg: &config.Config{}}
	router := gin.New()
	router.POST("/api-call", h.APICall)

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
	router.POST("/api-call", h.APICall)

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
