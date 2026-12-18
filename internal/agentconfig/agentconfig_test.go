package agentconfig

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha256"
	"fmt"
	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"strings"
	"testing"
	"time"
)

func decodeEnvelope(t *testing.T, link string) envelope {
	t.Helper()
	if !strings.HasPrefix(link, LinkPrefix) {
		t.Fatalf("link = %q, want prefix %q", link, LinkPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(link, LinkPrefix))
	if err != nil {
		t.Fatalf("decode link: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	return env
}

func TestBuildImportLink(t *testing.T) {
	res, err := Build(Options{
		Provider: "clirelay",
		Label:    "Desk key",
		BaseURL:  "https://relay.example.com/v0/management/",
		Models:   []string{" gpt-5.4 ", "gpt-5.4", "claude-*", "", "kimi k2"},
		Now:      time.UnixMilli(1_700_000_000_000),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if res.Endpoint != "https://relay.example.com/v1" {
		t.Fatalf("endpoint = %q", res.Endpoint)
	}
	if len(res.Models) != 1 || res.Models[0] != "gpt-5.4" {
		t.Fatalf("models = %#v", res.Models)
	}
	env := decodeEnvelope(t, res.Link)
	if env.Schema != Schema || env.V != Version || env.Trust != "shared" ||
		env.Src != "clirelay" || env.Label != "Desk key" ||
		env.Created != 1_700_000_000_000 {
		t.Fatalf("envelope = %+v", env)
	}
	if len(env.Capabilities) != 1 || env.Capabilities[0] != "models" {
		t.Fatalf("capabilities = %#v", env.Capabilities)
	}
	if env.Payload.Alg != "none" {
		t.Fatalf("payload alg = %q", env.Payload.Alg)
	}
	secretBytes, err := base64.StdEncoding.DecodeString(env.Payload.CT)
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	var secret secretSection
	if err := json.Unmarshal(secretBytes, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	if secret.Endpoints["clirelay"] != "https://relay.example.com/v1" ||
		len(secret.Secrets) != 0 ||
		len(secret.ProviderHints) != 1 ||
		secret.ProviderHints[0].BaseURL != "https://relay.example.com/v1" {
		t.Fatalf("secret = %+v", secret)
	}
	if len(env.Pub.Models) != 1 || env.Pub.Models[0] != (modelEntry{Provider: "clirelay", ID: "gpt-5.4"}) {
		t.Fatalf("pub.models = %#v", env.Pub.Models)
	}
}

func TestBuildWithoutModelsOmitsModelsCapability(t *testing.T) {
	res, err := Build(Options{
		Provider: "clirelay",
		BaseURL:  "http://127.0.0.1:8317",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	env := decodeEnvelope(t, res.Link)
	if len(env.Capabilities) != 0 || len(env.Pub.Models) != 0 {
		t.Fatalf("capabilities = %#v, models = %#v", env.Capabilities, env.Pub.Models)
	}
	if res.Endpoint != "http://127.0.0.1:8317/v1" {
		t.Fatalf("endpoint = %q", res.Endpoint)
	}
}

func TestGatewayEndpointNormalization(t *testing.T) {
	cases := map[string]string{
		"https://relay.example.com":               "https://relay.example.com/v1",
		"https://relay.example.com/":              "https://relay.example.com/v1",
		"https://relay.example.com/v1":            "https://relay.example.com/v1",
		"https://relay.example.com/v0/management": "https://relay.example.com/v1",
		"https://relay.example.com/manage":        "https://relay.example.com/v1",
		"relay.example.com":                       "https://relay.example.com/v1",
		"http://127.0.0.1:8317":                   "http://127.0.0.1:8317/v1",
		"localhost:8317":                          "http://localhost:8317/v1",
		"https://relay.example.com/proxy":         "https://relay.example.com/proxy/v1",
	}
	for input, want := range cases {
		got, err := GatewayEndpoint(input)
		if err != nil {
			t.Fatalf("GatewayEndpoint(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("GatewayEndpoint(%q) = %q, want %q", input, got, want)
		}
	}
	if _, err := GatewayEndpoint("   "); err != ErrMissingBaseURL {
		t.Fatalf("empty base URL error = %v, want %v", err, ErrMissingBaseURL)
	}
}

func TestBuildRejectsOversizedLink(t *testing.T) {
	models := make([]string, 800)
	for i := range models {
		models[i] = fmt.Sprintf("%s-%04d", strings.Repeat("m", 80), i)
	}
	if _, err := Build(Options{Provider: "clirelay", BaseURL: "https://relay.example.com", Models: models}); err != ErrTooLarge {
		t.Fatalf("error = %v, want %v", err, ErrTooLarge)
	}
}

func TestBuildEncryptedSelfBundleCarriesAPIKey(t *testing.T) {
	res, err := Build(Options{
		Provider: "clirelay",
		BaseURL:  "https://relay.example.com",
		Label:    "Desk key",
		Models:   []string{"gpt-5.4"},
		APIKey:   "sk-secret-agentconfig",
		Password: "backup-pass",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	env := decodeEnvelope(t, res.Link)
	if env.Trust != "self" || env.Payload.Alg != "PBKDF2-SHA256-AES-256-GCM" || env.Payload.Iterations != PBKDF2Iterations {
		t.Fatalf("envelope = %+v", env)
	}
	salt, _ := base64.StdEncoding.DecodeString(env.Payload.Salt)
	iv, _ := base64.StdEncoding.DecodeString(env.Payload.IV)
	ct, _ := base64.StdEncoding.DecodeString(env.Payload.CT)
	if len(salt) != 16 || len(iv) != 12 || len(ct) < 16 {
		t.Fatalf("payload lengths = %d/%d/%d", len(salt), len(iv), len(ct))
	}
	key, err := pbkdf2.Key(sha256.New, "backup-pass", salt, env.Payload.Iterations, 32)
	if err != nil {
		t.Fatalf("pbkdf2: %v", err)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, iv, ct, nil)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var secret secretSection
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	providerSecret, ok := secret.Secrets["clirelay"].(map[string]any)
	if !ok || providerSecret["apiKey"] != "sk-secret-agentconfig" {
		t.Fatalf("secrets = %#v", secret.Secrets)
	}
}

func TestBuildCredentialsRequirePassword(t *testing.T) {
	if _, err := Build(Options{Provider: "clirelay", BaseURL: "https://relay.example.com", APIKey: "sk-secret"}); err != ErrMissingPassword {
		t.Fatalf("error = %v, want %v", err, ErrMissingPassword)
	}
}
