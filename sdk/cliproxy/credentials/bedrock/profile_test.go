package bedrock_test

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/credentials/bedrock"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const runtimeURL = "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"

func TestBedrockProfileConfig(t *testing.T) {
	raw := "api-keys:\n  openai-compatibility:\n    - name: managed\n      bedrock-profile: app\n      base-url: " + runtimeURL + "\n      keys: []\n"
	cfg, err := config.ParseConfigBytes([]byte(raw))
	if err != nil || len(cfg.OpenAICompatibility) != 1 || cfg.OpenAICompatibility[0].BedrockProfile != "app" {
		t.Fatalf("loading profile: %v", err)
	}
	for _, invalid := range []string{
		strings.Replace(raw, "keys: []", "keys: [{api-key: token}]", 1),
		strings.Replace(raw, runtimeURL, "https://other.invalid/v1", 1),
		strings.Replace(raw, "profile: app", "profile: ' '", 1),
	} {
		if _, errParse := config.ParseConfigBytes([]byte(invalid)); errParse == nil {
			t.Fatal("accepted invalid profile group")
		}
	}
}

func TestBedrockProfileDestinations(t *testing.T) {
	for _, base := range []string{
		strings.Replace(runtimeURL, "https:", "http:", 1),
		strings.Replace(runtimeURL, "https://", "https://user@", 1),
		strings.Replace(runtimeURL, ".com/", ".com.other.invalid/", 1),
		strings.Replace(runtimeURL, "us-east-1", "us-east-1.other", 1),
		strings.Replace(runtimeURL, ".com/", ".com:443/", 1),
		strings.Replace(runtimeURL, "/openai/v1", "/v1", 1),
		runtimeURL + "?override", runtimeURL + "#fragment", runtimeURL + "/other",
	} {
		if _, err := bedrock.NewProfile("app", base); err == nil {
			t.Errorf("accepted %s", base)
		}
	}
	profile, err := bedrock.NewProfile("app", runtimeURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"path", "host", "method", "Authorization", "X-Api-Key", "X-Amz-Security-Token"} {
		req, errReq := http.NewRequest(http.MethodPost, runtimeURL+"/chat/completions", nil)
		if errReq != nil {
			t.Fatal(errReq)
		}
		switch field {
		case "path":
			req.URL.Path = "/openai/v1/responses/compact"
		case "host":
			req.Host = "other.invalid"
		case "method":
			req.Method = http.MethodGet
		default:
			req.Header.Set(field, "conflict")
		}
		client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
			t.Fatal("unexpected upstream request")
			return nil, nil
		})}
		if _, errSend := profile.Do(client, req, nil); errSend == nil || !strings.Contains(errSend.Error(), "bedrock:") {
			t.Errorf("accepted conflicting %s", field)
		}
	}
}

func TestBedrockProfileSigning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials")
	if err := os.WriteFile(path, []byte("[app]\naws_access_key_id = selected\naws_secret_access_key = test\naws_session_token = session\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "unused")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	for _, tc := range []struct{ base, scope string }{
		{runtimeURL, "/us-east-1/bedrock/aws4_request"},
		{"https://bedrock-mantle.eu-west-1.api.aws/v1", "/eu-west-1/bedrock-mantle/aws4_request"},
		{"https://bedrock-mantle.us-west-2.api.aws/openai/v1", "/us-west-2/bedrock-mantle/aws4_request"},
	} {
		profile, err := bedrock.NewProfile("app", tc.base+"/")
		if err != nil {
			t.Fatal(err)
		}
		payload := []byte("{}")
		req, err := http.NewRequest(http.MethodPost, tc.base+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			calls++
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=selected/") || !strings.Contains(auth, tc.scope) || r.Header.Get("X-Amz-Security-Token") != "session" {
				t.Error("missing profile signature or session token")
			}
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://other.invalid"}}, Body: http.NoBody}, nil
		})}
		resp, err := profile.Do(client, req, payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, errRead := io.ReadAll(resp.Body); errRead != nil {
			t.Fatal(errRead)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		if calls != 1 || resp.StatusCode != 307 || client.CheckRedirect != nil || len(req.Header) != 0 {
			t.Fatal("followed redirect or changed the caller's client or request")
		}
	}
}
