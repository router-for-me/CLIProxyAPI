package cliproxy

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type bedrockTransport func(*http.Request) (*http.Response, error)

func (f bedrockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (f bedrockTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper  { return f }

func TestBedrockProfileRoutesAndSignsFinalPayload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials")
	if err := os.WriteFile(path, []byte("[app]\naws_access_key_id = selected\naws_secret_access_key = test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	cfg, err := config.ParseConfigBytes([]byte(`api-keys:
  openai-compatibility:
    - name: managed
      base-url: https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1
      bedrock-profile: app
      keys: []
      models: [{name: "us.openai.gpt-5.4", alias: "managed-chat", use-max-completion-tokens: true}]
`))
	if err != nil {
		t.Fatal(err)
	}
	match := []config.PayloadModelRule{{Name: "us.openai.gpt-5.4", Protocol: "openai"}}
	cfg.Payload.Override = []config.PayloadRule{{Models: match, Params: map[string]any{"max_completion_tokens": 75}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: match, Params: []string{"temperature", "stream_options"}}}
	auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg})
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesize: count=%d err=%v", len(auths), err)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetRoundTripperProvider(bedrockTransport(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		if req.URL.String() != "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1/chat/completions" ||
			!strings.HasPrefix(req.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=selected/") ||
			req.Header.Get("X-Amz-Content-Sha256") != fmt.Sprintf("%x", sha256.Sum256(body)) {
			t.Error("expected signed final request at the configured endpoint")
		}
		doc := ojson.ParseBytes(body)
		if doc.Get("model").String() != "us.openai.gpt-5.4" || doc.Get("max_completion_tokens").Int() != 75 ||
			doc.Get("max_tokens").Exists() || doc.Get("temperature").Exists() || doc.Get("stream_options").Exists() {
			t.Errorf("model alias or payload rule lost: %s", body)
		}
		raw := `{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"signed"},"finish_reason":"stop"}]}`
		if doc.Get("stream").Bool() {
			raw = "data: " + `{"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"signed"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: req}, nil
	}))
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyCoreAuthAddOrUpdate(t.Context(), auths[0])
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auths[0].ID) })
	router := gin.New()
	handler := openai.NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	router.POST("/v1/chat/completions", handler.ChatCompletions)
	for _, stream := range []bool{false, true} {
		payload := fmt.Sprintf(`{"model":"managed-chat","stream":%t,"messages":[{"role":"user","content":"hello"}],"temperature":0.5,"max_tokens":50}`, stream)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "signed") {
			t.Fatalf("stream=%t returned %d: %s", stream, response.Code, response.Body.String())
		}
	}
}
