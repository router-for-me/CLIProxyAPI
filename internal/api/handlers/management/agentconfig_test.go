package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/agentconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestGetAgentConfigLink(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"sk-client-agentconfig-test"}},
		RemoteManagement: config.RemoteManagement{
			BaseURL: "https://relay.example.com",
		},
	}, "", nil)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/agentconfig",
		strings.NewReader(`{"api_key":"sk-client-agentconfig-test","label":"Desk key","models":["gpt-5.4","claude-*","gpt-5.4"]}`))
	c.Request.Header.Set("Content-Type", "application/json")
	h.GetAgentConfigLink(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got agentConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !got.Found || !got.OK || got.Provider != "cliproxyapi" || got.Endpoint != "https://relay.example.com/v1" {
		t.Fatalf("response = %+v", got)
	}
	if len(got.Models) != 1 || got.Models[0] != "gpt-5.4" {
		t.Fatalf("models = %#v", got.Models)
	}
	if got.APIKey == "sk-client-agentconfig-test" || got.APIKey == "" {
		t.Fatalf("api_key should be masked, got %q", got.APIKey)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(got.URL, agentconfig.LinkPrefix))
	if err != nil {
		t.Fatalf("decode link: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	if envelope["trust"] != "self" || envelope["src"] != "cliproxyapi" || envelope["label"] != "Desk key" {
		t.Fatalf("envelope = %#v", envelope)
	}
	payload, _ := envelope["payload"].(map[string]any)
	ct, _ := payload["ct"].(string)
	secretBytes, err := base64.StdEncoding.DecodeString(ct)
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	var secret struct {
		Secrets map[string]map[string]string `json:"secrets"`
	}
	if err := json.Unmarshal(secretBytes, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	if secret.Secrets["cliproxyapi"]["apiKey"] != "sk-client-agentconfig-test" {
		t.Fatalf("secrets = %#v", secret.Secrets)
	}
}

func TestGetAgentConfigLinkRejectsUnknownKeyAndMissingOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"sk-client-agentconfig-test"}},
	}, "", nil)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/agentconfig",
		strings.NewReader(`{"api_key":"sk-unknown"}`))
	h.GetAgentConfigLink(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown key status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/agentconfig",
		strings.NewReader(`{"api_key":"sk-client-agentconfig-test","base_url":"   "}`))
	c.Request.Host = ""
	h.GetAgentConfigLink(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing origin status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetAgentConfigLinkIncludesAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(&config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"sk-client-agentconfig-direct"}},
		RemoteManagement: config.RemoteManagement{
			BaseURL: "https://relay.example.com",
		},
	}, "", nil)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/agentconfig",
		strings.NewReader(`{"api_key":"sk-client-agentconfig-direct","models":["gpt-5.4"]}`))
	h.GetAgentConfigLink(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got agentConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(got.URL, agentconfig.LinkPrefix))
	if err != nil {
		t.Fatalf("decode link: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	if envelope["trust"] != "self" {
		t.Fatalf("trust = %v, want self", envelope["trust"])
	}
	payload, _ := envelope["payload"].(map[string]any)
	if payload["alg"] != "none" {
		t.Fatalf("payload = %#v", payload)
	}
	ct, _ := payload["ct"].(string)
	secretBytes, err := base64.StdEncoding.DecodeString(ct)
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	var secret struct {
		Secrets map[string]map[string]string `json:"secrets"`
	}
	if err := json.Unmarshal(secretBytes, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	if secret.Secrets["cliproxyapi"]["apiKey"] != "sk-client-agentconfig-direct" {
		t.Fatalf("secrets = %#v", secret.Secrets)
	}
}
