package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	liveBeta  = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	liveAlpha = "/ws/google.ai.generativelanguage.v1alpha.GenerativeService.BidiGenerateContent"
)

type liveUsage chan usage.Record

func (records liveUsage) HandleUsage(_ context.Context, record usage.Record) {
	if record.AuthID == "live-primary" {
		records <- record
	}
}

func newLiveServer(t *testing.T, upstream http.Handler, cfg *config.Config) (*Server, string) {
	t.Helper()
	fake := httptest.NewServer(upstream)
	t.Cleanup(fake.Close)
	cfg.APIKeys = []string{"test-key"}
	cfg.ProxyURL = "http://127.0.0.1:1"
	cfg.GeminiKey = []config.GeminiKey{{
		APIKey: "vendor", BaseURL: fake.URL + "/google/", ProxyURL: "direct",
		Models: []config.GeminiModel{{Name: "gemini-4-live", Alias: "voice"}, {Name: "gemini-transcribe-live-1"}},
	}}
	s := newTestServerWithConfig(t, cfg)
	manager := s.handlers.AuthManager
	manager.SetConfig(cfg)
	manager.RegisterExecutor(executor.NewGeminiExecutor(cfg))
	for _, cred := range []*auth.Auth{
		{
			ID: "live-primary", Provider: "gemini", Status: auth.StatusActive, ProxyURL: "direct",
			Attributes: map[string]string{"priority": "10", "api_key": "vendor", "base_url": cfg.GeminiKey[0].BaseURL},
		},
		{
			ID: "live-secondary", Provider: "gemini", Status: auth.StatusActive, ProxyURL: "direct",
			Attributes: map[string]string{"api_key": "secondary", "base_url": fake.URL + "/google"},
		},
	} {
		registry.GetGlobalRegistry().RegisterClient(cred.ID, cred.Provider, []*registry.ModelInfo{{ID: "voice"}, {ID: "gemini-transcribe-live-1"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(cred.ID) })
		if _, err := manager.Register(t.Context(), cred); err != nil {
			t.Fatal(err)
		}
	}
	proxy := httptest.NewServer(s.Handler())
	t.Cleanup(proxy.Close)
	return s, "ws" + strings.TrimPrefix(proxy.URL, "http")
}

func dialLive(t *testing.T, target string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(target+"?key=test-key&auth_token=test-key&access_token=test-key", http.Header{
		"Authorization": {"Bearer test-key"}, "X-Goog-Api-Key": {"test-key"}, "X-Api-Key": {"test-key"},
	})
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestGeminiLiveRelay(t *testing.T) {
	for _, tc := range []struct {
		path, requested, want string
		kind                  int
	}{
		{liveBeta, "models/voice", "models/gemini-4-live", websocket.TextMessage},
		{liveAlpha, "gemini-transcribe-live-1", "models/configured", websocket.BinaryMessage},
	} {
		t.Run(tc.path, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Payload.Override = []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-transcribe-live-1", Protocol: "gemini"}},
				Params: map[string]any{"setup.model": "models/configured"},
			}}
			connections := make(chan *websocket.Conn, 1)
			s, url := newLiveServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/google"+tc.path || r.URL.RawQuery != "" ||
					r.Header.Get("X-Goog-Api-Key") != "vendor" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
					t.Error("unexpected upstream path, query or credentials")
				}
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				connections <- conn
			}), cfg)
			scheduler := &capturePluginScheduler{}
			s.handlers.AuthManager.SetPluginScheduler(scheduler)
			records := make(liveUsage, 4)
			usage.RegisterNamedPlugin(t.Name(), records)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), noopHomeUnauthorizedUsagePlugin{}) })

			if conn, resp, err := websocket.DefaultDialer.Dial(url+tc.path, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
				if conn != nil {
					_ = conn.Close()
				}
				t.Fatal("unauthenticated upgrade was not rejected with HTTP 401")
			} else {
				_ = resp.Body.Close()
			}

			client := dialLive(t, url+tc.path)
			setup := `{"setup":{"model":"MODEL", "generationConfig":{"responseModalities":["AUDIO"]},"contextWindowCompression":{"triggerTokens":"104857"}}}`
			if err := client.WriteMessage(tc.kind, []byte(strings.Replace(setup, "MODEL", tc.requested, 1))); err != nil {
				t.Fatal(err)
			}
			var upstream *websocket.Conn
			select {
			case upstream = <-connections:
				defer func() { _ = upstream.Close() }()
			case <-time.After(5 * time.Second):
				t.Fatal("no upstream handshake")
			}
			check := func(c *websocket.Conn, kind int, want string) {
				t.Helper()
				gotKind, data, err := c.ReadMessage()
				if err != nil || gotKind != kind || string(data) != want {
					t.Fatalf("got (%d, %s, %v), want (%d, %s)", gotKind, data, err, kind, want)
				}
			}
			check(upstream, tc.kind, strings.Replace(setup, "MODEL", tc.want, 1))
			picks := scheduler.snapshot()
			if len(picks) != 1 || picks[0].Provider != "gemini" || picks[0].Model != strings.TrimPrefix(tc.requested, "models/") || !picks[0].Stream ||
				len(picks[0].Candidates) != 1 || picks[0].Candidates[0].ID != "live-primary" {
				t.Fatal("expected one streaming scheduler pick with the highest-priority Gemini credential")
			}
			relay := func(from, to *websocket.Conn, kind int, data string) {
				t.Helper()
				if err := from.WriteMessage(kind, []byte(data)); err != nil {
					t.Fatal(err)
				}
				check(to, kind, data)
			}
			relay(upstream, client, websocket.BinaryMessage, `{"setupComplete":{}}`)
			for i, turn := range []string{
				`{"usageMetadata":{"promptTokenCount":2071,"responseTokenCount":84,"totalTokenCount":2175,"responseTokensDetails":[{"modality":"AUDIO","tokenCount":27}],"thoughtsTokenCount":20}}`,
				`{"usage_metadata":{"prompt_token_count":13,"response_token_count":2,"response_tokens_details":[{"modality":"TEXT","token_count":2}]}}`,
			} {
				relay(client, upstream, tc.kind, `{"realtimeInput":{"text":"OK"}}`)
				relay(upstream, client, websocket.BinaryMessage, `{"serverContent":{"modelTurn":{"parts":[{"text":"OK"}]}}}`)
				relay(upstream, client, websocket.BinaryMessage, turn)
				select {
				case r := <-records:
					if !r.Stream || r.Provider != "gemini" || r.Alias != picks[0].Model ||
						r.SelectionID == "" || r.SelectionID != picks[0].Options.Metadata["selection_id"] {
						t.Fatal("usage lost scheduler attribution")
					}
					d := r.Detail
					if i == 0 && (d.InputTokens != 2071 || d.OutputTokens != 84 || d.ReasoningTokens != 20 || d.TotalTokens != 2175 ||
						d.AudioOutputTokens == nil || *d.AudioOutputTokens != 27) {
						t.Fatalf("audio turn: %+v", d)
					}
					if i == 1 && (d.OutputTokens != 2 || d.TextOutputTokens == nil || *d.TextOutputTokens != 2) {
						t.Fatalf("text turn: %+v", d)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("missing mid-session usage")
				}
			}
			if err := upstream.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1007, "unsupported model")); err != nil {
				t.Fatal(err)
			}
			_, _, err := client.ReadMessage()
			if e, ok := errors.AsType[*websocket.CloseError](err); !ok || e.Code != 1007 || e.Text != "unsupported model" {
				t.Fatalf("relay close = %v", err)
			}
		})
	}
}

func TestGeminiLiveErrors(t *testing.T) {
	s, url := newLiveServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "rejected", http.StatusTooManyRequests)
	}), &config.Config{})
	for _, tc := range []struct {
		setup string
		code  int
	}{
		{`null`, 1007},
		{`{"setup":null}`, 1007},
		{`{"setup":{"model":42}}`, 1007},
		{`{"setup":{"model":"models/"}}`, 1007},
		{`{"setup":{"model":"voice"}} trailing`, 1007},
		{`{"setup":{"model":"unknown"}}`, 1013},
		{`{"setup":{"model":"voice"}}`, 1013},
	} {
		client := dialLive(t, url+liveBeta)
		if err := client.WriteMessage(websocket.TextMessage, []byte(tc.setup)); err != nil {
			t.Fatal(err)
		}
		_, _, err := client.ReadMessage()
		if !websocket.IsCloseError(err, tc.code) {
			t.Fatalf("setup %q: got %v, want close %d", tc.setup, err, tc.code)
		}
	}
	cred, _ := s.handlers.AuthManager.GetByID("live-primary")
	if state := cred.ModelStates["gemini-4-live"]; state == nil || !state.Unavailable || !state.Quota.Exceeded {
		t.Fatal("upstream 429 did not cool down the selected model")
	}
}
