package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestVertexListModels(t *testing.T) {
	var account map[string]any
	if errJSON := json.Unmarshal(testVertexServiceAccountJSON(t, "https://oauth2.googleapis.com/token"), &account); errJSON != nil {
		t.Fatal(errJSON)
	}
	exec := NewGeminiVertexExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "test", "service_account": account}}
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	for _, tc := range []struct {
		location, host string
	}{
		{"", "aiplatform.googleapis.com"},
		{"global", "aiplatform.googleapis.com"},
		{"us", "aiplatform.us.rep.googleapis.com"},
		{"eu", "aiplatform.eu.rep.googleapis.com"},
		{"us-central1", "us-central1-aiplatform.googleapis.com"},
	} {
		t.Run(tc.location, func(t *testing.T) {
			auth.Metadata["location"] = tc.location
			tokens, pages := 0, 0
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "oauth2.googleapis.com" {
					tokens++
					return reply(200, `{"access_token":"mock","expires_in":3600,"token_type":"Bearer"}`)
				}
				pages++
				if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != tc.host || r.URL.Path != "/v1beta1/publishers/google/models" || r.Header.Get("Authorization") != "Bearer mock" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				if pages == 1 && r.URL.RawQuery == "" {
					return reply(200, `{"publisherModels":[
						{"name":"publishers/google/models/gemini-3.1-flash-image-preview"},
						{"name":"projects/p1/locations/global/publishers/google/models/gemini-4-argon"},
						{"name":"publishers/google/models/gemini-helium"},
						{"name":"publishers/google/models/gemini-future-2.1-preview"},
						{"name":"publishers/google/models/gemini-embedding-001"},
						{"name":"publishers/google/models/gemini-2.5-flash-preview-tts"},
						{"name":"publishers/google/models/gemini-2.5-flash-native-audio"},
						{"name":"publishers/google/models/gemini-live-2.5-flash"},
						{"name":"publishers/google/models/gemini-4-live-translate"},
						{"name":"publishers/google/models/gemini-3.5-transcribe-preview"},
						{"name":"publishers/google/models/gemini-omni-1.1-flash-preview"},
						{"name":"publishers/google/models/gemini-robotics-er-2-preview-info"},
						{"name":"publishers/google/models/gemini-"},
						{"name":"publishers/google/models/gemini-helium:predict"},
						{"name":"publishers/google/models/gemini-helium(minimal)"},
						{"name":"publishers/google/models/gemini-2.5-flash@001"},
						{"name":"publishers/google/models/gemini-2.5-flash/video"},
						{"name":"publishers/google/models/veo-3.0-generate-001"},
						{"name":"publishers/google/models/imagen-3.0-capability-001"},
						{"name":"publishers/google/models/imagen-4.0-upscale-preview"},
						{"name":"publishers/other/models/gemini-3-pro"},
						{"name":"junk/publishers/google/models/gemini-3-pro"},
						{"name":"projects//locations/global/publishers/google/models/gemini-3-pro"},
						{"name":"google/gemini-3-pro"}
					],"nextPageToken":"a+b/="}`)
				}
				if pages != 2 || r.URL.Query().Get("pageToken") != "a+b/=" {
					t.Fatalf("unexpected page %d %s", pages, r.URL)
				}
				return reply(200, `{"publisherModels":[{"name":"publishers/google/models/imagen-4.0-ultra-generate-001"},{"name":"/projects/p1/locations/global/publishers/google/models/gemini-3-pro"}]}`)
			})
			ids, errList := exec.ListModels(context.WithValue(t.Context(), "cliproxy.roundtripper", rt), auth)
			want := []string{"gemini-3.1-flash-image-preview", "gemini-4-argon", "gemini-helium", "gemini-future-2.1-preview", "imagen-4.0-ultra-generate-001", "gemini-3-pro"}
			if errList != nil || !slices.Equal(ids, want) || tokens != 1 || pages != 2 {
				t.Fatalf("ids=%v err=%v tokens=%d pages=%d", ids, errList, tokens, pages)
			}
		})
	}
	t.Run("api key", func(t *testing.T) {
		keyAuth := auth.Clone()
		keyAuth.Attributes = map[string]string{"api_key": "test"}
		rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("API key triggered discovery")
			return nil, nil
		})
		if ids, errList := exec.ListModels(context.WithValue(t.Context(), "cliproxy.roundtripper", rt), keyAuth); ids != nil || errList != nil {
			t.Fatalf("ids=%v err=%v", ids, errList)
		}
	})
	for _, tc := range []struct {
		name, message string
		pages         int
	}{
		{"status", "HTTP 403", 2},
		{"invalid JSON", "invalid publisher models", 2},
		{"transport", "request failed", 2},
		{"repeated token", "repeated page token", 2},
		{"large page", "page too large", 2},
		{"page limit", "page limit exceeded", vertexCatalogMaxPages},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := 0
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "oauth2.googleapis.com" {
					return reply(200, `{"access_token":"mock","expires_in":3600,"token_type":"Bearer"}`)
				}
				pages++
				if pages > tc.pages {
					t.Fatalf("exceeded expected %d pages", tc.pages)
				}
				if pages == 1 {
					return reply(200, `{"publisherModels":[{"name":"publishers/google/models/gemini-3-pro"}],"nextPageToken":"secret"}`)
				}
				switch tc.name {
				case "status":
					return reply(403, "secret")
				case "invalid JSON":
					return reply(200, `{}secret`)
				case "transport":
					return nil, errors.New("secret")
				case "repeated token":
					return reply(200, `{"nextPageToken":"secret"}`)
				case "large page":
					return reply(200, `{}`+strings.Repeat(" ", vertexCatalogMaxPageBytes))
				default:
					return reply(200, fmt.Sprintf(`{"nextPageToken":"secret%d"}`, pages))
				}
			})
			ids, errList := exec.ListModels(context.WithValue(t.Context(), "cliproxy.roundtripper", rt), auth)
			if ids != nil || errList == nil || !strings.Contains(errList.Error(), tc.message) || strings.Contains(errList.Error(), "secret") || pages != tc.pages {
				t.Fatalf("ids=%v err=%v pages=%d", ids, errList, pages)
			}
		})
	}
}
