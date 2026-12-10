package executor

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newMetaDualStackTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, func() [][]string, func() []string) {
	t.Helper()
	var (
		mu         sync.Mutex
		alpnOffers [][]string
		protos     []string
	)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		protos = append(protos, r.Proto)
		mu.Unlock()
		handler.ServeHTTP(w, r)
	})
	srv := httptest.NewUnstartedServer(wrapped)
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			cp := append([]string(nil), hello.SupportedProtos...)
			mu.Lock()
			alpnOffers = append(alpnOffers, cp)
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	getALPN := func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		out := make([][]string, len(alpnOffers))
		for i := range alpnOffers {
			out[i] = append([]string(nil), alpnOffers[i]...)
		}
		return out
	}
	getProtos := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), protos...)
	}
	return srv, getALPN, getProtos
}

func TestMetaExecutorTransport_ALPNHTTP11Only(t *testing.T) {
	helps.ResetMetaTransports()
	t.Cleanup(helps.ResetMetaTransports)

	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			srv, getALPN, getProtos := newMetaDualStackTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeMetaResponsesOK(w, "alpn-ok")
			}))

			flag := enabled
			cfg := &config.Config{
				Meta: config.MetaConfig{
					ConnectionPool: config.MetaConnectionPoolConfig{
						Enabled: &flag,
					},
				},
			}
			exec := NewMetaExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:       "meta-alpn-" + name,
				Provider: "meta",
				Attributes: map[string]string{
					"base_url": srv.URL,
					"api_key":  "LLM|alpn-token-" + name,
				},
			}

			baseTR, ok := srv.Client().Transport.(*http.Transport)
			if !ok || baseTR == nil {
				t.Fatalf("test server client transport = %T, want *http.Transport", srv.Client().Transport)
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(baseTR))
			req := cliproxyexecutor.Request{
				Model:   "muse-spark-1.3",
				Payload: []byte(`{"model":"muse-spark-1.3","input":"ping"}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAIResponse,
			}

			if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
				t.Fatalf("Execute() error = %v", errExec)
			}

			offers := getALPN()
			if len(offers) != 1 {
				t.Fatalf("ClientHello count = %d, want 1", len(offers))
			}
			wantALPN := []string{"http/1.1"}
			if !reflect.DeepEqual(offers[0], wantALPN) {
				t.Fatalf("ClientHello ALPN offered = %v, want %v", offers[0], wantALPN)
			}
			protos := getProtos()
			if len(protos) != 1 || protos[0] != "HTTP/1.1" {
				t.Fatalf("negotiated HTTP proto = %v, want [HTTP/1.1]", protos)
			}
		})
	}
}

func TestMetaExecutorTransport_PoolToggleAndIsolation(t *testing.T) {
	helps.ResetMetaTransports()
	t.Cleanup(helps.ResetMetaTransports)

	var (
		mu       sync.Mutex
		addrs    []string
		connHdrs []string
	)
	resetRec := func() {
		mu.Lock()
		addrs = nil
		connHdrs = nil
		mu.Unlock()
	}
	getRec := func() ([]string, []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), addrs...), append([]string(nil), connHdrs...)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs = append(addrs, r.RemoteAddr)
		connHdrs = append(connHdrs, r.Header.Get("Connection"))
		mu.Unlock()
		if r.URL.Path == "/responses" {
			writeMetaResponsesOK(w, "ok")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	runExecute := func(t *testing.T, exec *MetaExecutor, auth *cliproxyauth.Auth) {
		t.Helper()
		req := cliproxyexecutor.Request{
			Model:   "muse-spark-1.3",
			Payload: []byte(`{"model":"muse-spark-1.3","input":"hi"}`),
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse,
		}); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
	}

	runRelay := func(t *testing.T, exec *MetaExecutor, auth *cliproxyauth.Auth) {
		t.Helper()
		httpReq, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/muse-code/config", nil)
		if errReq != nil {
			t.Fatalf("NewRequest error = %v", errReq)
		}
		resp, errDo := exec.HttpRequest(context.Background(), auth, httpReq)
		if errDo != nil {
			t.Fatalf("HttpRequest() error = %v", errDo)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}

	t.Run("default_disabled_short_lived_ignores_per_auth_override", func(t *testing.T) {
		helps.ResetMetaTransports()
		resetRec()
		perKeyEnabled := true
		exec := NewMetaExecutor(&config.Config{})
		authAPIKey := &cliproxyauth.Auth{
			ID:       "meta-apikey-off",
			Provider: "meta",
			Attributes: map[string]string{
				"base_url": srv.URL,
				"api_key":  "LLM|apikey-off",
			},
			ProxyConnectionPool: &cliproxyauth.ProxyConnectionPoolOverride{Enabled: &perKeyEnabled},
		}

		runExecute(t, exec, authAPIKey)
		runExecute(t, exec, authAPIKey)

		gotAddrs, gotConns := getRec()
		if len(gotAddrs) != 2 {
			t.Fatalf("recorded %d requests, want 2", len(gotAddrs))
		}
		if gotAddrs[0] == gotAddrs[1] {
			t.Fatalf("disabled pool reused TCP connection %s across requests", gotAddrs[0])
		}
		for i, hdr := range gotConns {
			if strings.EqualFold(hdr, "close") {
				t.Fatalf("request %d sent Connection: %q, want keep-alive framing", i, hdr)
			}
		}
	})

	t.Run("enabled_reuses_within_credential_and_lane_isolates_across_credentials_and_lanes", func(t *testing.T) {
		helps.ResetMetaTransports()
		resetRec()
		enabled := true
		cfg := &config.Config{
			Meta: config.MetaConfig{
				ConnectionPool: config.MetaConnectionPoolConfig{
					Enabled: &enabled,
				},
			},
		}
		exec := NewMetaExecutor(cfg)

		authOAuthA := &cliproxyauth.Auth{
			ID:       "meta-oauth-a",
			Provider: "meta",
			Metadata: map[string]any{
				"auth_kind":    "oauth",
				"access_token": "LLM|oauth-token-a",
				"api_key":      "LLM|oauth-token-a",
				"dca_token":    "dca:acct-a",
				"base_url":     srv.URL,
			},
		}
		authAPIKeyB := &cliproxyauth.Auth{
			ID:       "meta-apikey-b",
			Provider: "meta",
			Attributes: map[string]string{
				"base_url": srv.URL,
				"api_key":  "LLM|apikey-token-b",
			},
		}

		runExecute(t, exec, authOAuthA)
		runExecute(t, exec, authOAuthA)
		runExecute(t, exec, authAPIKeyB)
		runExecute(t, exec, authAPIKeyB)
		runRelay(t, exec, authOAuthA)
		runRelay(t, exec, authOAuthA)

		gotAddrs, _ := getRec()
		if len(gotAddrs) != 6 {
			t.Fatalf("recorded %d requests, want 6", len(gotAddrs))
		}
		if gotAddrs[0] != gotAddrs[1] {
			t.Fatalf("OAuth A responses lane did not reuse keep-alive connection: %s vs %s", gotAddrs[0], gotAddrs[1])
		}
		if gotAddrs[2] != gotAddrs[3] {
			t.Fatalf("APIKey B responses lane did not reuse keep-alive connection: %s vs %s", gotAddrs[2], gotAddrs[3])
		}
		if gotAddrs[0] == gotAddrs[2] {
			t.Fatalf("distinct Meta credentials shared TCP connection %s", gotAddrs[0])
		}
		if gotAddrs[4] != gotAddrs[5] {
			t.Fatalf("OAuth A relay lane did not reuse keep-alive connection: %s vs %s", gotAddrs[4], gotAddrs[5])
		}
		if gotAddrs[4] == gotAddrs[0] {
			t.Fatalf("OAuth A relay lane shared TCP connection %s with responses lane", gotAddrs[0])
		}
	})
}

func TestMetaExecutorTransport_EvictsIdleOn401And403(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "401", status: http.StatusUnauthorized},
		{name: "403", status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helps.ResetMetaTransports()
			t.Cleanup(helps.ResetMetaTransports)

			var (
				callNum atomic.Int32
				mu      sync.Mutex
				addrs   []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := callNum.Add(1)
				mu.Lock()
				addrs = append(addrs, r.RemoteAddr)
				mu.Unlock()
				if n == 2 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"error":{"message":"auth rejected"}}`)
					return
				}
				writeMetaResponsesOK(w, "ok")
			}))
			defer srv.Close()

			enabled := true
			exec := NewMetaExecutor(&config.Config{
				Meta: config.MetaConfig{
					ConnectionPool: config.MetaConnectionPoolConfig{Enabled: &enabled},
				},
			})
			auth := &cliproxyauth.Auth{
				ID:       "meta-evict-" + tc.name,
				Provider: "meta",
				Attributes: map[string]string{
					"base_url": srv.URL,
					"api_key":  "LLM|evict-token-" + tc.name,
				},
			}
			req := cliproxyexecutor.Request{
				Model:   "muse-spark-1.3",
				Payload: []byte(`{"model":"muse-spark-1.3","input":"hi"}`),
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}

			if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
				t.Fatalf("call 1 error = %v", err)
			}
			if _, err := exec.Execute(context.Background(), auth, req, opts); err == nil {
				t.Fatalf("call 2 expected HTTP %d error, got nil", tc.status)
			}
			if _, err := exec.Execute(context.Background(), auth, req, opts); err != nil {
				t.Fatalf("call 3 error = %v", err)
			}

			mu.Lock()
			got := append([]string(nil), addrs...)
			mu.Unlock()
			if len(got) != 3 {
				t.Fatalf("recorded %d requests, want 3", len(got))
			}
			if got[0] != got[1] {
				t.Fatalf("call 2 did not reuse warm connection: %s vs %s", got[0], got[1])
			}
			if got[2] == got[1] {
				t.Fatalf("call 3 after %s reused evicted connection %s", tc.name, got[1])
			}
		})
	}
}
