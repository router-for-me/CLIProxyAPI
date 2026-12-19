package cliproxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type vertexListTransport func(*http.Request) (*http.Response, error)

func (f vertexListTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVertexModelDiscovery(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a := &coreauth.Auth{ID: t.Name(), Provider: "vertex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth", "excluded_models": "gemini-hidden"},
		Metadata: map[string]any{"project_id": "test", "location": "us-central1", "models": "custom",
			"service_account": map[string]any{"type": "service_account", "client_email": "test@example.org",
				"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}}}
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	a, err = s.coreManager.Register(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	reg := GlobalModelRegistry()
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	calls, pages := 0, 0
	fail := false
	rt := vertexListTransport(func(r *http.Request) (*http.Response, error) {
		status := 200
		body := ""
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			calls++
			body = `{"access_token":"test-token","expires_in":3600,"token_type":"Bearer"}`
		case "us-central1-aiplatform.googleapis.com":
			pages++
			if r.Method != "GET" || r.URL.Path != "/v1beta1/publishers/google/models" || r.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatalf("unexpected request %s", r.URL)
			}
			switch r.URL.Query().Get("pageToken") {
			case "":
				body = `{"publisherModels":[{"name":"publishers/google/models/gemini-new"},{"name":"publishers/google/models/gemini-hidden"}],"nextPageToken":"a+b/="}`
			case "a+b/=":
				if fail {
					status = 403
				}
				body = `{"publisherModels":[{"name":"publishers/google/models/GEMINI-NEW"},{"name":"publishers/google/models/gemini-next"}]}`
			default:
				t.Fatalf("unexpected page %s", r.URL)
			}
		default:
			t.Fatalf("unexpected host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
	s.registerModelsForAuth(ctx, a)
	s.registerModelsForAuth(ctx, a)
	if calls != 1 || pages != 2 {
		t.Fatalf("got %d token exchanges and %d pages", calls, pages)
	}
	static := registry.GetGeminiVertexModels()
	if len(reg.GetModelsForClient(a.ID)) != len(static)+3 || !reg.ClientSupportsModel(a.ID, "gemini-next") || !reg.ClientSupportsModel(a.ID, "gemini-new") || reg.ClientSupportsModel(a.ID, "gemini-hidden") {
		t.Fatal("incorrect merged catalog")
	}
	fail = true
	entry, _ := s.vertexCatalogs.Load(a.ID)
	entry.(*vertexCatalog).expires = time.Time{}
	s.registerModelsForAuth(ctx, a)
	if pages != 4 || reg.ClientSupportsModel(a.ID, "gemini-new") || !reg.ClientSupportsModel(a.ID, "custom") || !reg.ClientSupportsModel(a.ID, static[0].ID) {
		t.Fatal("failed page should retain only static and custom models")
	}
}
