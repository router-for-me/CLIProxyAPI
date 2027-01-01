package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func newMetaVideoServer(t *testing.T, upstream http.HandlerFunc) *Server {
	t.Helper()
	origin := httptest.NewServer(upstream)
	t.Cleanup(origin.Close)
	models := []config.PayloadModelRule{{Name: registry.MetaVideoModelID}}
	cfg := &config.Config{
		SDKConfig: sdkconfig.SDKConfig{APIKeys: []string{"creator", "other"}},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{Models: models, Params: map[string]any{"duration": 4}}},
			Filter:   []config.PayloadFilterRule{{Models: models, Params: []string{"debug"}}},
		},
	}
	server := newTestServerWithConfig(t, cfg)
	manager := server.handlers.AuthManager
	manager.RegisterExecutor(executor.NewMetaExecutor(server.getConfig()))
	for _, key := range []string{"meta-first", "meta-second"} {
		cred := &auth.Auth{
			ID: t.Name() + "-" + key, Provider: "meta", Status: auth.StatusActive,
			Attributes: map[string]string{"api_key": key, "base_url": origin.URL + "/v1"},
		}
		registry.GetGlobalRegistry().RegisterClient(cred.ID, "meta", registry.GetMetaModels())
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(cred.ID) })
		if _, err := manager.Register(t.Context(), cred); err != nil {
			t.Fatal(err)
		}
	}
	return server
}

func metaVideoRequest(server *Server, key, path, body string) *httptest.ResponseRecorder {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	if strings.HasSuffix(path, "/content") {
		req.Header.Set("Range", "bytes=0-3")
	}
	rec := httptest.NewRecorder()
	server.engine.ServeHTTP(rec, req)
	return rec
}

func TestMetaVideoNativeLifecycle(t *testing.T) {
	const path = "/v1/videos/video_abc123"
	const receipt = `{"id":"video_abc123","model":"muse-video-2.0","status":"queued"}`
	const body = `{"model":"muse-video-2.0","prompt":"sunrise","duration":7,"ratio":"9:16","reference_images":[{"file_id":"file_1"}],"debug":true}`
	var calls atomic.Int32
	var createdWith atomic.Value
	server := newMetaVideoServer(t, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		key := req.Header.Get("Authorization")
		if req.Method == http.MethodPost && req.URL.Path == "/v1/videos" {
			if key != "Bearer meta-first" && key != "Bearer meta-second" {
				t.Error("wrong upstream credential")
			}
			createdWith.Store(key)
			raw, _ := io.ReadAll(req.Body)
			job := ojson.ParseBytes(raw)
			if job.Get("duration").Int() != 4 || job.Get("debug").Exists() || job.Get("model").String() != registry.MetaVideoModelID ||
				job.Get("ratio").String() != "9:16" || job.Get("reference_images.0.file_id").String() != "file_1" ||
				job.Get("prompt").String() != "sunrise" || job.Get("input").Exists() {
				t.Errorf("unexpected finalized native payload %s", raw)
			}
			_, _ = io.WriteString(w, receipt)
			return
		}
		if key != createdWith.Load() || req.Method != http.MethodGet || req.URL.RawQuery != "" {
			t.Error("incorrect account or invalid follow-up request")
		}
		switch req.URL.Path {
		case path:
			_, _ = io.WriteString(w, `{"id":"video_abc123","status":"completed"}`)
		case path + "/content":
			if req.Header.Get("Range") != "bytes=0-3" {
				t.Error("missing Range")
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-3/42")
			w.Header().Set("Set-Cookie", "upstream=secret")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "ftyp")
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if r := metaVideoRequest(server, "creator", "/v1/chat/completions", body); r.Code != http.StatusBadRequest {
		t.Fatalf("unexpected chat status %d: %s", r.Code, r.Body)
	}
	if r := metaVideoRequest(server, "creator", "/v1/videos", body); r.Code != http.StatusOK || r.Body.String() != receipt {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	for _, p := range []string{path, path + "/content", "/v1/videos/video_unknown"} {
		if r := metaVideoRequest(server, "other", p, ""); r.Code != http.StatusNotFound {
			t.Fatalf("other client got %d for %s", r.Code, p)
		}
	}
	if r := metaVideoRequest(server, "creator", path, ""); r.Code != http.StatusOK || ojson.Get(r.Body.String(), "status").String() != "completed" {
		t.Fatalf("poll: %d %s", r.Code, r.Body)
	}
	r := metaVideoRequest(server, "creator", path+"/content", "")
	if r.Code != http.StatusPartialContent || r.Body.String() != "ftyp" || r.Header().Get("Content-Range") != "bytes 0-3/42" ||
		r.Header().Get("Content-Type") != "video/mp4" || r.Header().Get("Set-Cookie") != "" {
		t.Fatalf("content: %d %v %s", r.Code, r.Header(), r.Body)
	}
	registry.GetGlobalRegistry().UnregisterClient(t.Name() + "-" + strings.TrimPrefix(createdWith.Load().(string), "Bearer "))
	if r := metaVideoRequest(server, "creator", path, ""); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable credential: %d %s", r.Code, r.Body)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected only create, poll and content upstream, got %d calls", calls.Load())
	}
}

func TestMetaVideoSubmissionSafety(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"ambiguous", 502, "unavailable"},
		{"timeout", 408, "timeout"},
		{"bad JSON", 200, `{"id":"video_partial",`},
		{"redirect", 307, ""},
		{"unsafe ID", 200, `{"id":"../outside"}`},
		{"missing ID", 200, `{"status":"queued"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			server := newMetaVideoServer(t, func(w http.ResponseWriter, req *http.Request) {
				count.Add(1)
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			})
			const body = `{"model":"muse-video-2.0","prompt":"sunset"}`
			if r := metaVideoRequest(server, "creator", "/v1/videos/edits", body); r.Code != http.StatusBadRequest {
				t.Fatalf("unexpected edit status %d", r.Code)
			}
			if r := metaVideoRequest(server, "creator", "/v1/videos", body); r.Code != http.StatusBadGateway {
				t.Fatalf("create: %d %s", r.Code, r.Body)
			}
			if r := metaVideoRequest(server, "creator", "/v1/videos/video_missing/content", ""); r.Code != http.StatusNotFound {
				t.Fatalf("unbound download: %d %s", r.Code, r.Body)
			}
			if count.Load() != 1 {
				t.Fatalf("expected one attempt, got %d", count.Load())
			}
		})
	}
}

func TestMetaVideoPermissionDeniedDoesNotSwitchAccount(t *testing.T) {
	var attempts atomic.Int32
	server := newMetaVideoServer(t, func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"client_attestation_denied","message":"use an eligible client"}}`)
	})
	r := metaVideoRequest(server, "creator", "/v1/videos", `{"model":"muse-video-2.0","prompt":"lake"}`)
	if r.Code != http.StatusForbidden || attempts.Load() != 1 {
		t.Fatalf("denied submission: status=%d attempts=%d", r.Code, attempts.Load())
	}
}
