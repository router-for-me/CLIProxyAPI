package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
)

func TestOpenAILiveAPIKeyRoutes(t *testing.T) {
	const (
		start            = `{"type":"session.start","event_id":"e1","session":{"model":"voice/live","instructions":"Be brief."}}`
		started          = `{"type":"session.started","session":{"id":"s1","model":"gpt-live-1.2"}}`
		audio            = `{"type":"session.output_audio.delta","delta":"AAE="}`
		closeSession     = `{"type":"session.close"}`
		closed           = `{"type":"session.closed","usage":{"seconds":0}}`
		created          = `{"type":"session.created"}`
		offer            = `{"session":{"model":"voice/live"},"transport":{"type":"webrtc","sdp":"offer"}}`
		answer           = `{"session":{"id":"s1"},"transport":{"type":"webrtc","sdp":"answer"}}`
		invalidTransport = `{"session":{"model":"voice/live"},"transport":{"type":"other"}}`
		rejection        = `{"error":{"message":"Only the webrtc transport is supported."}}`
	)
	expectFrame := func(conn *websocket.Conn, want string) {
		t.Helper()
		kind, data, errRead := conn.ReadMessage()
		if errRead != nil || kind != websocket.TextMessage || string(data) != want {
			t.Errorf("read frame = %d %s, %v; want %s", kind, data, errRead, want)
		}
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "/v1/realtime?model=rejected" {
			if r.Header.Get("Authorization") != "Bearer codex-key" {
				t.Error("wrong Codex API key")
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Header.Get("Authorization") != "Bearer voice-key" || r.Header.Get("Chatgpt-Account-Id") != "" {
			t.Error("incorrect upstream credentials")
		}
		if r.Method == http.MethodPost && r.RequestURI == "/v1/live/sessions" {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("read JSON offer: %v", errRead)
			}
			w.Header().Set("Content-Type", "application/json")
			switch string(body) {
			case strings.Replace(offer, "voice/live", "gpt-live-1.2", 1):
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, answer)
			case strings.Replace(invalidTransport, "voice/live", "gpt-live-1.2", 1):
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, rejection)
			default:
				t.Errorf("unexpected offer %s", body)
			}
			return
		}
		if offered := websocket.Subprotocols(r); len(offered) > 1 || len(offered) == 1 && offered[0] != "realtime" {
			t.Errorf("client subprotocols reached the upstream: %q", offered)
		}
		upgrader := websocket.Upgrader{Subprotocols: []string{"realtime"}}
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upstream upgrade: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		switch r.RequestURI {
		case "/v1/live/sessions":
			expectFrame(conn, strings.Replace(start, "voice/live", "gpt-live-1.2", 1))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(started))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(audio))
			expectFrame(conn, closeSession)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(closed))
		case "/v1/realtime?model=gpt-realtime-2.1":
			_ = conn.WriteMessage(websocket.TextMessage, []byte(created))
		default:
			t.Errorf("unexpected upstream URL %s", r.RequestURI)
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{APIKeys: []string{"gateway-key"}},
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name: "openai", Prefix: "voice", BaseURL: upstream.URL + "/v1/",
			APIKeyEntries: []config.OpenAICompatibilityAPIKey{{APIKey: "voice-key"}},
			Models:        []config.OpenAICompatibilityModel{{Name: "gpt-live-1.2", Alias: "live"}, {Name: "gpt-realtime-2.1", Alias: "rt"}},
		}},
		CodexKey: []config.CodexKey{{APIKey: "codex-key", BaseURL: upstream.URL + "/v1", Models: []config.CodexModel{{Name: "rejected", Alias: "busy"}}}},
	}
	server := newTestServerWithConfig(t, cfg)
	manager := server.handlers.AuthManager
	manager.SetConfig(cfg)
	keys, errKeys := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg})
	if errKeys != nil {
		t.Fatal(errKeys)
	}
	reg := registry.GetGlobalRegistry()
	for _, key := range keys {
		models := []*registry.ModelInfo{{ID: "voice/live"}, {ID: "voice/rt"}}
		if key.Provider == "codex" {
			manager.RegisterExecutor(executor.NewCodexExecutor(cfg))
			models = []*registry.ModelInfo{{ID: "busy"}}
		} else {
			manager.RegisterExecutor(executor.NewOpenAICompatExecutor(key.Provider, cfg))
		}
		if _, errRegister := manager.Register(t.Context(), key); errRegister != nil {
			t.Fatal(errRegister)
		}
		reg.RegisterClient(key.ID, key.Provider, models)
		t.Cleanup(func() { reg.UnregisterClient(key.ID) })
	}
	gateway := httptest.NewServer(server.engine)
	defer gateway.Close()
	headers := http.Header{"Authorization": {"Bearer gateway-key"}}
	wsBase := "ws" + strings.TrimPrefix(gateway.URL, "http")
	dial := func(path string) *websocket.Conn {
		t.Helper()
		conn, _, errDial := websocket.DefaultDialer.Dial(wsBase+path, headers)
		if errDial != nil {
			t.Fatal(errDial)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	live := dial("/v1/live/sessions?model=ignored")
	_ = live.WriteMessage(websocket.TextMessage, []byte(start))
	expectFrame(live, started)
	expectFrame(live, audio)
	_ = live.WriteMessage(websocket.TextMessage, []byte(closeSession))
	expectFrame(live, closed)
	expectFrame(dial("/v1/realtime?model=voice%2Frt"), created)
	browser := websocket.Dialer{Subprotocols: []string{"realtime", "openai-insecure-api-key.gateway-key"}}
	conn, _, errBrowser := browser.Dial(wsBase+"/v1/realtime?model=voice%2Frt", headers)
	if errBrowser != nil {
		t.Fatal(errBrowser)
	}
	defer func() { _ = conn.Close() }()
	if conn.Subprotocol() != "realtime" {
		t.Errorf("negotiated subprotocol = %q, want realtime", conn.Subprotocol())
	}
	expectFrame(conn, created)
	_, resp, errDial := websocket.DefaultDialer.Dial(wsBase+"/v1/realtime?model=busy", headers)
	if errDial == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rejected handshake = %v, %v", resp, errDial)
	}
	_ = resp.Body.Close()

	for _, frame := range []string{`null`, `{"type":"session.update","session":{"model":"voice/live"}}`, `{"type":"session.start","session":{"model":"unknown"}}`} {
		conn := dial("/v1/live/sessions")
		_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
		if _, _, errRead := conn.ReadMessage(); !websocket.IsCloseError(errRead, websocket.ClosePolicyViolation) {
			t.Errorf("invalid start %s: %v", frame, errRead)
		}
	}
	for _, tc := range []struct {
		body   string
		status int
		want   string
	}{
		{offer, http.StatusCreated, answer},
		{invalidTransport, http.StatusBadRequest, rejection},
		{`null`, http.StatusBadRequest, ""},
		{`{"session":{"model":42}}`, http.StatusBadRequest, ""},
		{`{"session":{"model":"unknown"}}`, http.StatusNotFound, ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(tc.body))
		req.Header = headers.Clone()
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.engine.ServeHTTP(rec, req)
		if rec.Code != tc.status || tc.want != "" && rec.Body.String() != tc.want {
			t.Errorf("POST %s: got %d %s, want %d %s", tc.body, rec.Code, rec.Body.String(), tc.status, tc.want)
		}
	}
}
