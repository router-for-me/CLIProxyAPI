package tui

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
)

// v8OnlyManagementServer is a test server that only implements the
// /v8/management contract. Every /v0/management request returns 404, matching
// a deployment where the deprecated routes were removed or blocked.
type v8OnlyManagementServer struct {
	*httptest.Server
	v0Requests int32
	config     map[string]any
}

func newV8OnlyManagementServer(t *testing.T) *v8OnlyManagementServer {
	t.Helper()
	srv := &v8OnlyManagementServer{
		config: map[string]any{
			"observability": map[string]any{
				"logs":  map[string]any{"debug": false},
				"usage": map[string]any{"usage-statistics-enabled": false},
			},
			"routing":  map[string]any{"strategy": "round-robin", "force-model-prefix": true},
			"requests": map[string]any{"proxy-url": ""},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&srv.v0Requests, 1)
		http.NotFound(w, r)
	})
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(t, w, srv.config)
	})
	mux.HandleFunc("PUT /v8/management/config/routing/force-model-prefix", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "false" {
			t.Errorf("force-model-prefix body = %q, err = %v, want JSON false", body, err)
		}
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []string{"client-key-1"})
	})
	mux.HandleFunc("/v8/management/config/api-keys/gemini", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []any{
			map[string]any{"name": "g1", "keys": []any{map[string]any{"api-key": "AIzaSyTestKey01"}}},
		})
	})
	mux.HandleFunc("/v8/management/credentials", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"files": []any{map[string]any{"name": "a.json"}}})
	})
	mux.HandleFunc("/v8/management/oauth/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"status": "wait"})
	})
	mux.HandleFunc("/v8/management/oauth/auth-url", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("provider"); got != "codex" {
			http.Error(w, "provider", http.StatusBadRequest)
			return
		}
		writeJSON(t, w, map[string]any{"url": "https://auth.example.com/x", "state": "st-1"})
	})
	mux.HandleFunc("/v8/management/observability/logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"lines": []string{"l1"}, "latest-timestamp": 5})
	})
	mux.HandleFunc("/v8/management/config/observability/logs/debug", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSON(t, w, true)
	})
	srv.Server = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode: %v", err)
	}
}

func (s *v8OnlyManagementServer) assertNoV0(t *testing.T) {
	t.Helper()
	if n := atomic.LoadInt32(&s.v0Requests); n != 0 {
		t.Fatalf("expected 0 v0 requests against a v8-only server, got %d", n)
	}
}

// TestClient_V8OnlyServer exercises every management surface the TUI uses
// against a server that no longer exposes /v0/management. The TUI client must
// reach the v8 routes instead of failing.
func TestClient_V8OnlyServer(t *testing.T) {
	srv := newV8OnlyManagementServer(t)
	client := NewClientWithBaseURL(srv.URL, "secret")

	t.Run("GetConfig", func(t *testing.T) {
		cfg, err := client.GetConfig()
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		tab := newConfigTabModel(client)
		tab.fields = tab.parseConfig(cfg)
		for i, field := range tab.fields {
			if field.apiPath != "force-model-prefix" {
				continue
			}
			if field.kind != "bool" || field.value != "true" {
				t.Fatalf("unexpected force-model-prefix field: %+v", field)
			}
			if msg := tab.toggleBool(i)().(configUpdateMsg); msg.err != nil {
				t.Fatalf("toggle force-model-prefix: %v", msg.err)
			}
			return
		}
		t.Fatal("missing force-model-prefix field")
	})

	t.Run("GetAPIKeys", func(t *testing.T) {
		keys, err := client.GetAPIKeys()
		if err != nil {
			t.Fatalf("GetAPIKeys: %v", err)
		}
		if len(keys) == 0 {
			t.Fatalf("expected at least one api key")
		}
	})

	t.Run("GetGeminiKeys", func(t *testing.T) {
		keys, err := client.GetGeminiKeys()
		if err != nil {
			t.Fatalf("GetGeminiKeys: %v", err)
		}
		if len(keys) == 0 {
			t.Fatalf("expected gemini keys")
		}
	})

	t.Run("GetAuthFiles", func(t *testing.T) {
		files, err := client.GetAuthFiles()
		if err != nil {
			t.Fatalf("GetAuthFiles: %v", err)
		}
		if len(files) == 0 {
			t.Fatalf("expected auth files")
		}
	})

	t.Run("GetAuthStatus", func(t *testing.T) {
		status, _, err := client.GetAuthStatus("st-1")
		if err != nil {
			t.Fatalf("GetAuthStatus: %v", err)
		}
		if status != "wait" {
			t.Fatalf("status = %q, want wait", status)
		}
	})

	t.Run("GetLogs", func(t *testing.T) {
		lines, latest, err := client.GetLogs(0, 10)
		if err != nil {
			t.Fatalf("GetLogs: %v", err)
		}
		if len(lines) == 0 || latest == 0 {
			t.Fatalf("expected log lines, got lines=%v latest=%d", lines, latest)
		}
	})

	t.Run("PutBoolField", func(t *testing.T) {
		if err := client.PutBoolField("debug", true); err != nil {
			t.Fatalf("PutBoolField: %v", err)
		}
	})

	t.Run("StartOAuth", func(t *testing.T) {
		data, err := client.StartOAuthFlow("codex")
		if err != nil {
			t.Fatalf("oauth auth-url: %v", err)
		}
		if getString(data, "url") == "" {
			t.Fatalf("expected auth url")
		}
	})

	srv.assertNoV0(t)
}

func TestClientDoesNotRetryUnavailableRoutesOnV0(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/v8/management/") {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					return
				}
				w.WriteHeader(code)
			}))
			defer srv.Close()
			client := NewClientWithBaseURL(srv.URL, "secret")
			if err := client.CheckManagementSupport(); !errors.Is(err, ErrManagementUnsupported) {
				t.Fatalf("CheckManagementSupport() = %v, want unsupported", err)
			}
			for _, tc := range []struct {
				name string
				call func() error
			}{
				{"config", func() error { _, err := client.GetConfig(); return err }},
				{"read YAML", func() error { _, err := client.GetConfigYAML(); return err }},
				{"write YAML", func() error { return client.PutConfigYAML("server: {}") }},
				{"debug", func() error { _, err := client.GetDebug(); return err }},
				{"set field", func() error { return client.PutBoolField("debug", true) }},
				{"delete field", func() error { return client.DeleteField("proxy-url") }},
				{"client keys", func() error { _, err := client.GetAPIKeys(); return err }},
				{"add key", func() error { return client.AddAPIKey("test") }},
				{"provider keys", func() error { _, err := client.GetGeminiKeys(); return err }},
				{"credentials", func() error { _, err := client.GetAuthFiles(); return err }},
				{"delete credential", func() error { return client.DeleteAuthFile("test.json") }},
				{"toggle credential", func() error { return client.ToggleAuthFile("test.json", true) }},
				{"refresh credentials", client.RefreshAllAuthFiles},
				{"logs", func() error { _, _, err := client.GetLogs(0, 5); return err }},
				{"login", func() error { _, err := client.StartOAuthFlow("claude"); return err }},
				{"callback", func() error { return client.SubmitOAuthCallback("claude", "https://example.com/", "s") }},
				{"status", func() error { _, _, err := client.GetAuthStatus("s"); return err }},
				{"cancel", func() error { return client.CancelAuthSession("s") }},
			} {
				if err := tc.call(); err == nil {
					t.Errorf("%s: missing error for HTTP %d", tc.name, code)
				}
			}
		})
	}
}

func TestClient_V8OAuthStartUsesProviderID(t *testing.T) {
	var gotPath, gotProvider string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotProvider = r.URL.Query().Get("provider")
		writeJSON(t, w, map[string]any{"url": "https://x", "state": "s"})
	}))
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")
	data, err := client.StartOAuthFlow("claude")
	if err != nil {
		t.Fatalf("StartOAuthFlow: %v", err)
	}
	if gotPath != "/v8/management/oauth/auth-url" {
		t.Fatalf("path = %q, want /v8/management/oauth/auth-url", gotPath)
	}
	if gotProvider != "claude" {
		t.Fatalf("provider = %q, want claude", gotProvider)
	}
	if getString(data, "url") == "" {
		t.Fatalf("expected url")
	}
}

// readBody returns the request body as a string.
func readBody(t *testing.T, r *http.Request) string {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	return string(data)
}

// TestClient_EnterpriseOAuthStartPostsOptionsInBody verifies the enterprise
// login sends its options in the POST body, never in the URL.
func TestClient_EnterpriseOAuthStartPostsOptionsInBody(t *testing.T) {
	var gotMethod, gotPath, gotQuery, gotContentType string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		gotContentType = r.Header.Get("Content-Type")
		if err := json.Unmarshal([]byte(readBody(t, r)), &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		writeJSON(t, w, map[string]any{"url": "https://x", "state": "s", "auth_mode": "business_licensed_enterprise", "project_id": "acme-gemini-prod"})
	}))
	defer srv.Close()

	data, err := NewClientWithBaseURL(srv.URL, "secret").StartAntigravityEnterpriseOAuthFlow("  acme-gemini-prod ")
	if err != nil {
		t.Fatalf("StartAntigravityEnterpriseOAuthFlow: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v8/management/oauth/auth-url" {
		t.Fatalf("request = %s %s, want POST /v8/management/oauth/auth-url", gotMethod, gotPath)
	}
	if gotQuery != "" {
		t.Fatalf("query = %q, want the options kept out of the URL", gotQuery)
	}
	if !strings.HasPrefix(gotContentType, "application/json") {
		t.Fatalf("content type = %q, want JSON", gotContentType)
	}
	want := map[string]any{
		"provider":   "antigravity",
		"is_webui":   true,
		"auth_mode":  "business_licensed_enterprise",
		"project_id": "acme-gemini-prod",
	}
	for key, value := range want {
		if gotBody[key] != value {
			t.Fatalf("body[%q] = %v, want %v", key, gotBody[key], value)
		}
	}
	if len(gotBody) != len(want) {
		t.Fatalf("body = %v, want only %v", gotBody, want)
	}
	if getString(data, "state") != "s" {
		t.Fatalf("state = %q, want s", getString(data, "state"))
	}
}

// TestClient_EnterpriseOAuthStartErrors verifies a rejected enterprise login
// surfaces the server's reason, and that a server without enterprise support
// is reported instead of signing in a consumer account.
func TestClient_EnterpriseOAuthStartErrors(t *testing.T) {
	t.Run("rejected options", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(t, w, map[string]any{"error": "invalid project_id"})
		}))
		defer srv.Close()
		_, err := NewClientWithBaseURL(srv.URL, "secret").StartAntigravityEnterpriseOAuthFlow("Bad Project")
		if err == nil || !strings.Contains(err.Error(), "invalid project_id") {
			t.Fatalf("err = %v, want the server's reason", err)
		}
	})

	t.Run("server without the login endpoint", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		_, err := NewClientWithBaseURL(srv.URL, "secret").StartAntigravityEnterpriseOAuthFlow("acme-gemini-prod")
		if err == nil || !strings.Contains(err.Error(), "does not support enterprise login") {
			t.Fatalf("err = %v, want an unsupported-server error", err)
		}
	})

	// A v8 server that predates enterprise login answers 200 and ignores the
	// options, so it would run consumer onboarding. Without the acknowledgment
	// the login is refused and the session the server started is cancelled.
	for name, response := range map[string]map[string]any{
		"v8 server that ignores the options":        {"status": "ok", "url": "https://x", "state": "s-old"},
		"v8 server that acknowledges consumer mode": {"status": "ok", "url": "https://x", "state": "s-old", "auth_mode": "personal_consumer"},
	} {
		t.Run(name, func(t *testing.T) {
			var cancelled []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v8/management/oauth/auth-url":
					writeJSON(t, w, response)
				case r.Method == http.MethodDelete && r.URL.Path == "/v8/management/oauth/session":
					cancelled = append(cancelled, r.URL.Query().Get("state"))
					writeJSON(t, w, map[string]any{"status": "ok"})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			data, err := NewClientWithBaseURL(srv.URL, "secret").StartAntigravityEnterpriseOAuthFlow("acme-gemini-prod")
			if err == nil || data != nil || !strings.Contains(err.Error(), "does not support enterprise login") {
				t.Fatalf("result = (%v, %v), want an unsupported-server error and no session data", data, err)
			}
			if len(cancelled) != 1 || cancelled[0] != "s-old" {
				t.Fatalf("cancelled sessions = %q, want the started session cancelled once", cancelled)
			}
		})
	}
}

// TestClient_V8MissingNodeWrites verifies that an absent config node is treated
// as an empty value on the v8 contract (not a missing route), so the TUI can
// create the first access.api-keys entry and reads empty provider lists.
func TestClient_V8MissingNodeWrites(t *testing.T) {
	var v0Requests int32
	var ifMatchSeen string
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&v0Requests, 1)
		http.NotFound(w, r)
	})
	// The root config still supplies a version when a child node is missing.
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"root-etag"`)
		writeJSON(t, w, map[string]any{"server": map[string]any{"port": 8317}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// Node not set on the server.
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
		case http.MethodPut:
			ifMatchSeen = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/v8/management/config/api-keys/codex", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	keys, err := client.GetAPIKeys()
	if err != nil {
		t.Fatalf("GetAPIKeys on missing node: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected empty list for missing node, got %v", keys)
	}

	codex, err := client.GetCodexKeys()
	if err != nil {
		t.Fatalf("GetCodexKeys on missing node: %v", err)
	}
	if len(codex) != 0 {
		t.Fatalf("expected empty provider list, got %v", codex)
	}

	if err := client.DeleteField("api-keys/codex"); err != nil {
		t.Fatalf("delete missing config node: %v", err)
	}
	if err := client.AddAPIKey("first-key"); err != nil {
		t.Fatalf("AddAPIKey creating first key: %v", err)
	}
	if atomic.LoadInt32(&v0Requests) != 0 {
		t.Fatalf("v0 fallback used on v8-only server: %d requests", v0Requests)
	}
	// A create on a missing node must still be conditional: the root config
	// ETag guards the write so a concurrent creator is not silently overwritten.
	if ifMatchSeen != `"root-etag"` {
		t.Fatalf("If-Match on missing-node create = %q, want %q", ifMatchSeen, `"root-etag"`)
	}
}

// TestClient_V8APIKeyConditionalWrite ensures the config ETag captured on read
// is sent as If-Match on the subsequent replace, guarding concurrent edits.
func TestClient_V8APIKeyConditionalWrite(t *testing.T) {
	var ifMatch string
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	// Read path now goes through the root config document so the list value and
	// its ETag share one versioned snapshot.
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"abc123"`)
		writeJSON(t, w, map[string]any{"access": map[string]any{"api-keys": []string{"k1"}}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			ifMatch = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "method", http.StatusMethodNotAllowed)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	if err := client.EditAPIKey(0, "k1-new"); err != nil {
		t.Fatalf("EditAPIKey: %v", err)
	}
	if ifMatch != `"abc123"` {
		t.Fatalf("If-Match = %q, want %q", ifMatch, `"abc123"`)
	}
}

// TestClient_V8OpenAICompatPreservesGroups verifies openai-compatibility
// upstream entries are returned intact (name/base-url/prefix kept), not
// expanded into per-key rows.
func TestClient_V8OpenAICompatPreservesGroups(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{})
	})
	mux.HandleFunc("/v8/management/config/api-keys/openai-compatibility", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []any{
			map[string]any{
				"name":     "custom-upstream",
				"base-url": "https://api.example.com",
				"prefix":   "cu",
				"keys": []any{
					map[string]any{"api-key": "k1"},
					map[string]any{"api-key": "k2"},
				},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	entries, err := client.GetOpenAICompat()
	if err != nil {
		t.Fatalf("GetOpenAICompat: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 upstream entry, got %d: %v", len(entries), entries)
	}
	if getString(entries[0], "name") != "custom-upstream" {
		t.Fatalf("name lost: %v", entries[0])
	}
	if getString(entries[0], "base-url") != "https://api.example.com" {
		t.Fatalf("base-url lost: %v", entries[0])
	}
}

// TestClient_V8Business404NotFallback ensures a resource-level 404 on a
// reachable v8 route is surfaced to the caller, not silently retried on v0.
func TestClient_V8Business404NotFallback(t *testing.T) {
	var v0Calls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&v0Calls, 1)
		w.WriteHeader(http.StatusOK) // would wrongly "succeed" if retried
	})
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{})
	})
	mux.HandleFunc("/v8/management/credentials/status", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"credential not found"}`, http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	err := client.ToggleAuthFile("missing.json", true)
	if err == nil {
		t.Fatalf("expected error for missing credential")
	}
	if atomic.LoadInt32(&v0Calls) != 0 {
		t.Fatalf("business 404 was retried on v0 (%d calls)", v0Calls)
	}
}

func TestClientConfigReadRecoversAfterTransientFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v8/management/config/access/api-keys" {
			t.Errorf("unexpected request: %s", r.URL.Path)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeJSON(t, w, []string{"k"})
	}))
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")
	if _, err := client.GetAPIKeys(); err == nil {
		t.Fatal("transient failure turned into an empty key list")
	}
	if keys, err := client.GetAPIKeys(); err != nil || len(keys) != 1 || keys[0] != "k" {
		t.Fatalf("GetAPIKeys after recovery: keys=%v err=%v", keys, err)
	}
}

// TestClient_V8DeleteAuthFileBusiness404 ensures a credential-not-found 404 on
// a reachable v8 route does not trigger a v0 delete.
func TestClient_V8DeleteAuthFileBusiness404(t *testing.T) {
	var v0Calls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&v0Calls, 1)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{})
	})
	mux.HandleFunc("/v8/management/credentials", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			http.Error(w, `{"error":"credential not found"}`, http.StatusNotFound)
			return
		}
		writeJSON(t, w, map[string]any{"files": []any{}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	err := client.DeleteAuthFile("missing.json")
	if err == nil {
		t.Fatalf("expected error for missing credential")
	}
	if atomic.LoadInt32(&v0Calls) != 0 {
		t.Fatalf("business 404 delete was retried on v0 (%d calls)", v0Calls)
	}
}

// TestClient_V8ProviderKeyNullInheritsGroup verifies a per-key null field
// inherits the group value, matching v8 semantics.
func TestClient_V8ProviderKeyNullInheritsGroup(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{})
	})
	mux.HandleFunc("/v8/management/config/api-keys/gemini", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []any{
			map[string]any{
				"name":      "g1",
				"prefix":    "grp",
				"base-url":  "https://g.example.com",
				"proxy-url": "socks5://p",
				"keys": []any{
					map[string]any{"api-key": "k1", "prefix": nil},
					map[string]any{"api-key": "k2"},
				},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	keys, err := client.GetGeminiKeys()
	if err != nil {
		t.Fatalf("GetGeminiKeys: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys, got %v", keys)
	}
	// k1 has explicit null prefix -> inherits "grp"; k2 absent prefix -> inherits too.
	if getString(keys[0], "prefix") != "grp" {
		t.Fatalf("null prefix did not inherit group: %v", keys[0])
	}
	if getString(keys[0], "base-url") != "https://g.example.com" {
		t.Fatalf("base-url not inherited: %v", keys[0])
	}
}

// TestClient_V8MissingETagRefusesWrite ensures an api-keys write is refused
// rather than sent unconditionally when the server supplies no ETag.
func TestClient_V8MissingETagRefusesWrite(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		// No ETag header at all.
		writeJSON(t, w, map[string]any{"access": map[string]any{"api-keys": []string{"k1"}}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	if err := client.EditAPIKey(0, "x"); err == nil {
		t.Fatalf("expected refusal to write without a config version")
	}
}

// TestCheckManagementSupport exercises the pre-flight compatibility probe.
func TestCheckManagementSupport(t *testing.T) {
	t.Run("v8 present", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v8/management/config" {
				writeJSON(t, w, map[string]any{})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()
		if err := NewClientWithBaseURL(srv.URL, "x").CheckManagementSupport(); err != nil {
			t.Fatalf("v8 server should be supported: %v", err)
		}
	})

	t.Run("v0 only", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v0/management/config" {
				writeJSON(t, w, map[string]any{})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()
		if err := NewClientWithBaseURL(srv.URL, "x").CheckManagementSupport(); !errors.Is(err, ErrManagementUnsupported) {
			t.Fatalf("v0-only server should be unsupported: %v", err)
		}
	})

	t.Run("neither", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()
		err := NewClientWithBaseURL(srv.URL, "x").CheckManagementSupport()
		if err == nil {
			t.Fatalf("expected unsupported-server error")
		}
	})
}

// TestClient_V8IndexGuardPreventsStaleDelete ensures a selection made on an
// older snapshot cannot delete the wrong entry after a concurrent reorder.
func TestClient_V8IndexGuardPreventsStaleDelete(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	// Server list has since changed: A removed, B is now at index 0.
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"e2"`)
		writeJSON(t, w, map[string]any{"access": map[string]any{"api-keys": []string{"B", "C"}}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	// User selected index 1 when the displayed list was [A,B,C] and value B.
	// On the server it is now [B,C]; index 1 holds C, so the guard must refuse.
	err := client.DeleteAPIKey(1, "B")
	if err == nil {
		t.Fatalf("expected stale-selection refusal")
	}
}

// TestClient_V8StaleSelectionAfterRefresh simulates pressing edit on index 1
// (value B) and, before submit, a background refresh swapping the list. The
// guard uses the value captured at intent time, so the write must be refused.
func TestClient_V8StaleSelectionAfterRefresh(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"e3"`)
		// Refreshed list: A removed; index 1 now holds C, not the B the user picked.
		writeJSON(t, w, map[string]any{"access": map[string]any{"api-keys": []string{"B", "C"}}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	// pendingValue captured at intent time was "B"; index 1 now holds "C".
	if err := client.EditAPIKey(1, "B-edited", "B"); err == nil {
		t.Fatalf("expected refusal editing a shifted entry")
	}
}

// TestClient_V8PreconditionFailedNotRetried ensures a 412 from a concurrent
// write is surfaced and NOT retried or turned into a v0 request.
func TestClient_V8PreconditionFailedNotRetried(t *testing.T) {
	var v0Calls, putCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&v0Calls, 1)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"old"`)
		writeJSON(t, w, map[string]any{"access": map[string]any{"api-keys": []string{"k"}}})
	})
	mux.HandleFunc("/v8/management/config/access/api-keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			atomic.AddInt32(&putCalls, 1)
			http.Error(w, `{"error":"precondition_failed"}`, http.StatusPreconditionFailed)
			return
		}
		http.Error(w, "method", http.StatusMethodNotAllowed)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	err := client.AddAPIKey("k2")
	if err == nil {
		t.Fatalf("expected 412 to surface")
	}
	if atomic.LoadInt32(&v0Calls) != 0 {
		t.Fatalf("412 must not fall back to v0")
	}
}

// TestClient_V8EmptyKeysGroupYieldsNoEntry ensures a provider group with an
// explicit empty keys list produces no phantom key in the TUI.
func TestClient_V8EmptyKeysGroupYieldsNoEntry(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v0/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/v8/management/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{})
	})
	mux.HandleFunc("/v8/management/config/api-keys/claude", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, []any{map[string]any{"name": "empty-group", "keys": []any{}}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClientWithBaseURL(srv.URL, "secret")

	keys, err := client.GetClaudeKeys()
	if err != nil {
		t.Fatalf("GetClaudeKeys: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("empty keys group rendered a phantom entry: %v", keys)
	}
}

// TestRunWithBaseURLUnsupportedExitsNonZero drives RunWithBaseURL against a
// server without a v8 management API and asserts a non-nil error (non-zero
// exit) is returned rather than silently rendering and exiting 0.
func TestRunWithBaseURLUnsupportedExitsNonZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// hook == nil -> client mode -> pre-flight support check runs.
	err := RunWithBaseURL(srv.URL, "secret", nil, io.Discard)
	if err == nil {
		t.Fatalf("expected non-nil error for unsupported server")
	}
}

// TestApp_AuthThenUnsupportedExitsNonZero simulates the auth-then-404 flow: an
// auth-gated probe admits the user, credentials fail at runtime without a
// v8 management API, and the resulting fatal error must propagate through the
// final model so Run returns non-zero.
func TestApp_AuthThenUnsupportedExitsNonZero(t *testing.T) {
	var authed int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		atomic.AddInt32(&authed, 1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Pre-flight sees 401 (auth-gated) => supported, so we get past it.
	app := NewAppWithBaseURL(srv.URL, "", nil)
	if app.fatalErr != nil {
		t.Fatalf("pre-flight should not mark an auth-gated server fatal")
	}
	// Simulate entering a password then the connect discovering unsupported.
	cmd := app.connectWithPassword("pw")
	msg := cmd()
	acm, ok := msg.(authConnectMsg)
	if !ok {
		t.Fatalf("expected authConnectMsg, got %T", msg)
	}
	if acm.fatal == nil {
		t.Fatalf("expected fatal error when v8 is absent after auth")
	}
	// Feed through Update to confirm fatalErr + quit propagation.
	next, _ := app.Update(acm)
	if nextApp, ok := next.(App); !ok || nextApp.fatalErr == nil {
		t.Fatalf("fatal error did not propagate to the app model")
	}
}

// TestApp_AuthTransientProbeStaysRetryable ensures a transient support-probe
// failure (e.g. 503) after a wrong/absent credential is NOT fatal: the user
// keeps the retryable auth-gate error instead of being exited.
func TestApp_AuthTransientProbeStaysRetryable(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		switch r.URL.Path {
		case "/v8/management/config":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	app := NewAppWithBaseURL(srv.URL, "", nil)
	msg := app.connectWithPassword("pw")()
	acm, ok := msg.(authConnectMsg)
	if !ok {
		t.Fatalf("expected authConnectMsg, got %T", msg)
	}
	// A 503 is transient.
	if acm.fatal != nil {
		t.Fatalf("transient probe failure must not be fatal, got %v", acm.fatal)
	}
	if acm.err == nil {
		t.Fatalf("expected a retryable auth error")
	}
}

// TestRunWithBaseURLTransientProbeNotFatal asserts the startup pre-flight only
// exits on a definitive unsupported server, not on a transient probe failure.
func TestRunWithBaseURLTransientProbeNotFatal(t *testing.T) {
	// A 503 should allow another attempt.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v8/management/config" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// Pre-flight must NOT return a fatal error; it falls through to Bubble Tea,
	// which runs until its window closes. We therefore assert CheckManagement
	// Support alone does not classify this as ErrManagementUnsupported.
	err := NewClientWithBaseURL(srv.URL, "x").CheckManagementSupport()
	if errors.Is(err, ErrManagementUnsupported) {
		t.Fatalf("transient v8 failure must not be reported as ErrManagementUnsupported")
	}
}
