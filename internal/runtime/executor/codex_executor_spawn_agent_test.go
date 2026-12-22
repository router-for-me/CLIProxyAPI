package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexExecutorOptimizeMultiAgentV2(t *testing.T) {
	modelID := "codex-executor-spawn-agent-test-model"
	clientID := "codex-executor-spawn-agent-test-client"
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(clientID, "codex", []*registry.ModelInfo{{
		ID:          modelID,
		Description: "Executor test model.",
		Thinking: &registry.ThinkingSupport{
			Levels: []string{"low", "medium", "high"},
		},
	}})
	defer modelRegistry.UnregisterClient(clientID)

	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		upstreamBody, _ = io.ReadAll(request.Body)
		if request.URL.Path == "/responses/compact" {
			w.Header().Set("Content-Type", "application/json")
			namespace := ojson.GetBytes(upstreamBody, "input.0.tools.0.name").String()
			compact := fmt.Sprintf(`{"id":"resp_1","object":"response.compaction","output":[{"type":"function_call","name":"spawn_agent","namespace":%q,"arguments":"{}","call_id":"call_1"}]}`, namespace)
			_, _ = w.Write([]byte(compact))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		namespace := ojson.GetBytes(upstreamBody, "input.0.tools.0.name").String()
		completed := fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","name":"spawn_agent","namespace":%q,"arguments":"{}","call_id":"call_1"}]}}`+"\n\n", namespace)
		_, _ = w.Write([]byte(completed))
	}))
	defer server.Close()

	payload := codexSpawnAgentTestPayload()
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"base_url": server.URL,
		"api_key":  "test",
	}}

	tests := []struct {
		name    string
		enabled bool
		mode    string
	}{
		{name: "execute enabled", enabled: true, mode: "execute"},
		{name: "execute disabled", enabled: false, mode: "execute"},
		{name: "stream enabled", enabled: true, mode: "stream"},
		{name: "stream disabled", enabled: false, mode: "stream"},
		{name: "compact enabled", enabled: true, mode: "compact"},
		{name: "compact disabled", enabled: false, mode: "compact"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamBody = nil
			executor := NewCodexExecutor(&config.Config{SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: tt.enabled}}}})
			ctx := codexSpawnAgentTestContext()
			headers := http.Header{"User-Agent": []string{"overridden-client/1.0"}}
			req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Headers: headers}

			var clientPayload []byte
			switch tt.mode {
			case "stream":
				result, errExecute := executor.ExecuteStream(ctx, auth, req, opts)
				if errExecute != nil {
					t.Fatalf("ExecuteStream() error = %v", errExecute)
				}
				for chunk := range result.Chunks {
					clientPayload = append(clientPayload, chunk.Payload...)
				}
			case "compact":
				opts.Alt = "responses/compact"
				response, errExecute := executor.Execute(ctx, auth, req, opts)
				if errExecute != nil {
					t.Fatalf("compact Execute() error = %v", errExecute)
				}
				clientPayload = response.Payload
			default:
				response, errExecute := executor.Execute(ctx, auth, req, opts)
				if errExecute != nil {
					t.Fatalf("Execute() error = %v", errExecute)
				}
				clientPayload = response.Payload
			}

			assertCodexSpawnAgentOptimization(t, upstreamBody, modelID, tt.enabled)
			assertCodexSpawnAgentRequestMessage(t, upstreamBody, tt.enabled)
			assertCodexSpawnAgentClientNamespace(t, clientPayload)
		})
	}
}

func TestCodexExecutorIsCompatConvertsAgentMessage(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		upstreamBody, _ = io.ReadAll(request.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}` + "\n\n"))
	}))
	defer server.Close()

	payload := codexSpawnAgentTestPayload()
	baseCfg := config.Config{
		SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}},
		CodexKey: []config.CodexKey{{
			APIKey:  "test",
			BaseURL: server.URL,
			Models: []config.CodexModel{
				{Name: "deepseek-v4-flash", Alias: "deepseek-alias", IsCompat: true},
				{Name: "gpt-5.4", Alias: "codex-native"},
			},
		}},
	}
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test",
		},
	}

	tests := []struct {
		name           string
		model          string
		enabled        bool
		wantType       string
		wantRole       string
		wantRoleExists bool
	}{
		{
			name:           "is-compat converts agent_message",
			model:          "deepseek-v4-flash",
			enabled:        true,
			wantType:       "message",
			wantRole:       "user",
			wantRoleExists: true,
		},
		{
			name:           "native model keeps agent_message",
			model:          "gpt-5.4",
			enabled:        true,
			wantType:       "agent_message",
			wantRoleExists: false,
		},
		{
			name:           "optimize disabled converts agent_message for compat model",
			model:          "deepseek-v4-flash",
			enabled:        false,
			wantType:       "message",
			wantRole:       "user",
			wantRoleExists: true,
		},
		{
			name:           "native model keeps agent_message when optimize disabled",
			model:          "gpt-5.4",
			enabled:        false,
			wantType:       "agent_message",
			wantRoleExists: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamBody = nil
			cfg := baseCfg
			cfg.Client.Codex.OptimizeMultiAgentV2 = tt.enabled
			executor := NewCodexExecutor(&cfg)
			ctx := codexSpawnAgentTestContext()
			req := cliproxyexecutor.Request{Model: tt.model, Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString("openai-response"),
				Headers:      http.Header{"User-Agent": []string{"overridden-client/1.0"}},
			}
			if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			message := ojson.GetBytes(upstreamBody, "input.1")
			if message.Get("type").String() != tt.wantType {
				t.Fatalf("input.1.type = %q, want %q; body=%s", message.Get("type").String(), tt.wantType, upstreamBody)
			}
			if tt.wantRoleExists {
				if message.Get("role").String() != tt.wantRole {
					t.Fatalf("input.1.role = %q, want %q; body=%s", message.Get("role").String(), tt.wantRole, upstreamBody)
				}
				if message.Get("content.1.type").String() != "input_text" || message.Get("content.1.text").String() != "delegated task" {
					t.Fatalf("compat conversion did not normalize content: %s", upstreamBody)
				}
				return
			}
			if message.Get("role").Exists() {
				t.Fatalf("input.1.role unexpectedly present: %s", upstreamBody)
			}
		})
	}
}

func TestCodexExecutorsMultiAgentV2UsesSelectedHomeModel(t *testing.T) {
	capturedPayload := make(chan []byte, 1)
	upgrader := websocket.Upgrader{}
	completed := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if websocket.IsWebSocketUpgrade(request) {
			conn, errUpgrade := upgrader.Upgrade(w, request, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Errorf("close websocket: %v", errClose)
				}
			}()
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Errorf("read websocket request: %v", errRead)
				return
			}
			capturedPayload <- payload
			if errWrite := conn.WriteMessage(websocket.TextMessage, completed); errWrite != nil {
				t.Errorf("write websocket response: %v", errWrite)
			}
			return
		}
		payload, errRead := io.ReadAll(request.Body)
		if errRead != nil {
			t.Errorf("read request: %v", errRead)
			http.Error(w, errRead.Error(), http.StatusInternalServerError)
			return
		}
		capturedPayload <- payload
		if request.URL.Path == "/responses/compact" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response.compaction","output":[]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", completed)
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name, model string
		isCompat    bool
	}{
		{name: "native alias", model: "gpt-5.4"},
		{name: "compat alias", model: "gpt-5.4", isCompat: true},
		{name: "native suffix", model: "gpt-5.4(high)"},
		{name: "compat suffix", model: "gpt-5.4(high)", isCompat: true},
	} {
		for _, mode := range []string{"execute", "stream", "compact", "websocket execute", "websocket stream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				cfg := &config.Config{Home: config.HomeConfig{Enabled: true}, SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}}}
				var executor cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
				if strings.HasPrefix(mode, "websocket") {
					executor = NewCodexWebsocketsExecutor(cfg)
				}
				auth := &cliproxyauth.Auth{
					ID: t.Name(), Provider: "codex", Prefix: "tenant",
					Attributes: map[string]string{
						"base_url": server.URL, "api_key": "test", "auth_kind": cliproxyauth.AuthKindAPIKey,
						"home_upstream_model": tc.model,
					},
					Metadata: map[string]any{"credential_options": map[string]any{"models": []config.CodexModel{
						{Name: "gpt-5.4", Alias: "other", IsCompat: !tc.isCompat},
						{Name: tc.model, Alias: "chosen", IsCompat: tc.isCompat},
					}}},
				}
				req := cliproxyexecutor.Request{
					Model: tc.model, Payload: codexSpawnAgentTestPayload(),
					Metadata: map[string]any{"cliproxy.resolved_home_model_info": &registry.ModelInfo{
						ID: "gpt-5.4", IsCompat: tc.isCompat, Thinking: &registry.ThinkingSupport{Levels: []string{"high"}},
					}},
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response")}
				ctx := codexSpawnAgentTestContext()
				if strings.HasSuffix(mode, "stream") {
					result, errStream := executor.ExecuteStream(ctx, auth, req, opts)
					if errStream != nil {
						t.Fatal(errStream)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
					}
				} else {
					if mode == "compact" {
						opts.Alt = "responses/compact"
					}
					if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
						t.Fatal(errExecute)
					}
				}
				upstreamPayload := <-capturedPayload
				message := ojson.GetBytes(upstreamPayload, "input.1")
				if tc.isCompat {
					if message.Get("type").String() != "message" || message.Get("role").String() != "user" {
						t.Fatalf("selected compat model must receive a user message: %s", message.Raw)
					}
					if message.Get("author").Exists() || message.Get("recipient").Exists() || message.Get("internal_chat_message_metadata_passthrough").Exists() {
						t.Fatalf("compat message retained internal metadata: %s", message.Raw)
					}
				} else {
					assertCodexSpawnAgentRequestMessage(t, upstreamPayload, true)
				}
			})
		}
	}
}

func TestCodexExecutor_IsCompat_StripsAuthorAndRecipient_Issue6136(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var errRead error
		upstreamBody, errRead = io.ReadAll(request.Body)
		if errRead != nil {
			http.Error(w, errRead.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}` + "\n\n"))
	}))
	defer server.Close()

	payload := codexSpawnAgentTestPayload()
	baseCfg := config.Config{
		SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}},
		CodexKey: []config.CodexKey{{
			APIKey:  "test",
			BaseURL: server.URL,
			Models: []config.CodexModel{
				{Name: "compat-model", Alias: "compat-alias", IsCompat: true},
				{Name: "native-model", Alias: "native-alias", IsCompat: false},
			},
		}},
	}
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test",
		},
	}

	t.Run("is-compat strips author, recipient, and internal passthrough metadata", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.154.0"}},
		}
		if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if message.Get("role").String() != "user" {
			t.Fatalf("input.1.role = %q, want user; body=%s", message.Get("role").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("author was not stripped under is-compat: true; got=%s", author.String())
		}
		if recipient := message.Get("recipient"); recipient.Exists() {
			t.Fatalf("recipient was not stripped under is-compat: true; got=%s", recipient.String())
		}
		if passthrough := message.Get("internal_chat_message_metadata_passthrough"); passthrough.Exists() {
			t.Fatalf("internal_chat_message_metadata_passthrough was not stripped under is-compat: true; got=%s", passthrough.String())
		}
	})

	t.Run("is-compat stream strips author, recipient, and internal passthrough metadata", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			Stream:       true,
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.154.0"}},
		}
		streamResult, errStream := executor.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		if streamResult != nil && streamResult.Chunks != nil {
			for range streamResult.Chunks {
			}
		}
		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("stream input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("stream author was not stripped under is-compat: true; got=%s", author.String())
		}
		if recipient := message.Get("recipient"); recipient.Exists() {
			t.Fatalf("stream recipient was not stripped under is-compat: true; got=%s", recipient.String())
		}
		if passthrough := message.Get("internal_chat_message_metadata_passthrough"); passthrough.Exists() {
			t.Fatalf("stream internal_chat_message_metadata_passthrough was not stripped under is-compat: true; got=%s", passthrough.String())
		}
	})

	t.Run("is-compat compact strips author, recipient, and internal passthrough metadata", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			Alt:          "responses/compact",
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.154.0"}},
		}
		if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatalf("Execute() compact error = %v", errExecute)
		}
		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("compact input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("compact author was not stripped under is-compat: true; got=%s", author.String())
		}
		if recipient := message.Get("recipient"); recipient.Exists() {
			t.Fatalf("compact recipient was not stripped under is-compat: true; got=%s", recipient.String())
		}
		if passthrough := message.Get("internal_chat_message_metadata_passthrough"); passthrough.Exists() {
			t.Fatalf("compact internal_chat_message_metadata_passthrough was not stripped under is-compat: true; got=%s", passthrough.String())
		}
	})

	t.Run("is-compat true with optimize-multi-agent-v2 false converts agent_message and strips metadata", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		cfg.Client.Codex.OptimizeMultiAgentV2 = false
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.154.0"}},
		}
		if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if message.Get("role").String() != "user" {
			t.Fatalf("input.1.role = %q, want user; body=%s", message.Get("role").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("author was not stripped under is-compat: true with optimize=false; got=%s", author.String())
		}
		if recipient := message.Get("recipient"); recipient.Exists() {
			t.Fatalf("recipient was not stripped under is-compat: true with optimize=false; got=%s", recipient.String())
		}
		if passthrough := message.Get("internal_chat_message_metadata_passthrough"); passthrough.Exists() {
			t.Fatalf("internal_chat_message_metadata_passthrough was not stripped under is-compat: true with optimize=false; got=%s", passthrough.String())
		}
	})

	t.Run("is-compat false preserves agent_message, author, and recipient", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "native-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.154.0"}},
		}
		if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}
		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "agent_message" {
			t.Fatalf("input.1.type = %q, want agent_message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if author := message.Get("author").String(); author != "/root" {
			t.Fatalf("input.1.author = %q, want /root", author)
		}
		if recipient := message.Get("recipient").String(); recipient != "/root/worker" {
			t.Fatalf("input.1.recipient = %q, want /root/worker", recipient)
		}
		if passthrough := message.Get("internal_chat_message_metadata_passthrough.turn_id").String(); passthrough != "turn_1" {
			t.Fatalf("input.1.internal_chat_message_metadata_passthrough.turn_id = %q, want turn_1", passthrough)
		}
	})
}

func TestCodexExecutor_IsCompat_V8Layout_ClientScope_Issue6233(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var errRead error
		upstreamBody, errRead = io.ReadAll(request.Body)
		if errRead != nil {
			http.Error(w, errRead.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}` + "\n\n"))
	}))
	defer server.Close()

	payload := codexSpawnAgentTestPayload()
	// The historical OAuth spelling now migrates to client-wide optimization.
	parsed, errParse := config.ParseConfigBytes([]byte("oauth: {providers: {codex: {optimize-multi-agent-v2: true, orphan-delegation-compatibility: true}}}"))
	if errParse != nil {
		t.Fatalf("parse historical config: %v", errParse)
	}
	baseCfg := *parsed
	baseCfg.CodexKey = []config.CodexKey{{
		APIKey:  "test",
		BaseURL: server.URL,
		Models: []config.CodexModel{
			{Name: "compat-model", Alias: "compat-alias", IsCompat: true},
		},
	}}
	if !baseCfg.ForAPIKey().Client.Codex.OptimizeMultiAgentV2 {
		t.Fatal("API-key scoping cleared client optimization")
	}
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"base_url": server.URL,
			"api_key":  "test",
		},
	}

	t.Run("Execute converts agent_message under client scope", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.158.0-alpha.2.1"}},
		}
		if _, errExecute := executor.Execute(ctx, auth, req, opts); errExecute != nil {
			t.Fatalf("Execute() error = %v", errExecute)
		}

		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if message.Get("role").String() != "user" {
			t.Fatalf("input.1.role = %q, want user; body=%s", message.Get("role").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("author was not stripped; got=%s", author.String())
		}
	})

	t.Run("ExecuteStream converts agent_message under client scope", func(t *testing.T) {
		upstreamBody = nil
		cfg := baseCfg
		executor := NewCodexExecutor(&cfg)
		ctx := codexSpawnAgentTestContext()
		req := cliproxyexecutor.Request{Model: "compat-model", Payload: payload}
		opts := cliproxyexecutor.Options{
			Stream:       true,
			SourceFormat: sdktranslator.FromString("openai-response"),
			Headers:      http.Header{"User-Agent": []string{"Codex Desktop/0.158.0-alpha.2.1"}},
		}
		streamResult, errStream := executor.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		if streamResult != nil && streamResult.Chunks != nil {
			for range streamResult.Chunks {
			}
		}

		message := ojson.GetBytes(upstreamBody, "input.1")
		if message.Get("type").String() != "message" {
			t.Fatalf("stream input.1.type = %q, want message; body=%s", message.Get("type").String(), upstreamBody)
		}
		if message.Get("role").String() != "user" {
			t.Fatalf("stream input.1.role = %q, want user; body=%s", message.Get("role").String(), upstreamBody)
		}
		if author := message.Get("author"); author.Exists() {
			t.Fatalf("stream author was not stripped; got=%s", author.String())
		}
	})
}

func codexSpawnAgentTestPayload() []byte {
	return []byte(`{
		"model":"gpt-5.4",
		"input":[{
			"type":"additional_tools",
			"role":"developer",
			"tools":[{
				"type":"namespace",
				"name":"collaboration",
				"tools":[{
					"type":"function",
					"name":"spawn_agent",
					"description":"Available model overrides (optional; inherited parent model is preferred):\n- old-model\nSpawns an agent.",
					"parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true}}}
				}]
			}]
		},{
			"type":"agent_message",
			"id":"amsg_1",
			"author":"/root",
			"recipient":"/root/worker",
			"content":[
				{"type":"input_text","text":"Payload:\n"},
				{"type":"encrypted_content","encrypted_content":"delegated task"}
			],
			"internal_chat_message_metadata_passthrough":{"turn_id":"turn_1"}
		}]
	}`)
}

func codexSpawnAgentTestContext() context.Context {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("User-Agent", "codex-tui/0.154.0")
	ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtx.Request = request
	return context.WithValue(context.Background(), "gin", ginCtx)
}

func assertCodexSpawnAgentClientNamespace(t *testing.T, payload []byte) {
	t.Helper()
	if strings.Contains(string(payload), "collaboration-optimize") {
		t.Fatalf("optimized namespace leaked to client: %s", payload)
	}
	if !strings.Contains(string(payload), `"namespace":"collaboration"`) {
		t.Fatalf("restored collaboration namespace missing from client payload: %s", payload)
	}
}

func assertCodexSpawnAgentRequestMessage(t *testing.T, payload []byte, enabled bool) {
	t.Helper()
	message := ojson.GetBytes(payload, "input.1")
	if message.Get("type").String() != "agent_message" || message.Get("role").Exists() {
		t.Fatalf("Codex executor changed outer agent message: %s", payload)
	}
	if message.Get("author").String() != "/root" || message.Get("recipient").String() != "/root/worker" || message.Get("internal_chat_message_metadata_passthrough.turn_id").String() != "turn_1" {
		t.Fatalf("Codex executor changed agent message metadata: %s", payload)
	}
	if enabled {
		if message.Get("content.1.type").String() != "input_text" || message.Get("content.1.text").String() != "delegated task" {
			t.Fatalf("Codex executor did not normalize agent message content: %s", payload)
		}
		if message.Get("content.1.encrypted_content").Exists() {
			t.Fatalf("Codex executor preserved encrypted_content: %s", payload)
		}
		return
	}
	if message.Get("content.1.type").String() != "encrypted_content" || message.Get("content.1.encrypted_content").String() != "delegated task" {
		t.Fatalf("disabled optimization changed agent message content: %s", payload)
	}
}

func assertCodexSpawnAgentOptimization(t *testing.T, payload []byte, modelID string, enabled bool) {
	t.Helper()
	namespace := ojson.GetBytes(payload, "input.0.tools.0.name").String()
	description := ojson.GetBytes(payload, "input.0.tools.0.tools.0.description").String()
	encrypted := ojson.GetBytes(payload, "input.0.tools.0.tools.0.parameters.properties.message.encrypted")
	if enabled {
		if namespace != "collaboration-optimize" {
			t.Fatalf("optimized namespace = %q, want collaboration-optimize", namespace)
		}
		wantModel := "- `" + modelID + "`: Executor test model. Reasoning efforts: low, medium (default), high."
		if !strings.Contains(description, wantModel) {
			t.Fatalf("description does not contain model metadata: %q", description)
		}
		if encrypted.Exists() {
			t.Fatalf("message encrypted was not removed: %s", encrypted.Raw)
		}
		return
	}
	if namespace != "collaboration" {
		t.Fatalf("disabled namespace = %q, want collaboration", namespace)
	}
	if !strings.Contains(description, "- old-model") {
		t.Fatalf("disabled optimization changed description: %q", description)
	}
	if !encrypted.Bool() {
		t.Fatalf("disabled optimization removed message encrypted: %s", encrypted.Raw)
	}
}

func TestCodexExecutorOptimizeMultiAgentV2RestoresDottedFlatToolName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		completed := `data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","name":"collaboration-optimize.spawn_agent","namespace":null,"arguments":"{}","call_id":"call_1"}]}}` + "\n\n"
		_, _ = w.Write([]byte(completed))
	}))
	defer server.Close()

	payload := codexSpawnAgentTestPayload()
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"base_url": server.URL,
		"api_key":  "test",
	}}

	executor := NewCodexExecutor(&config.Config{SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}}})
	ctx := codexSpawnAgentTestContext()
	headers := http.Header{"User-Agent": []string{"overridden-client/1.0"}}
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Headers: headers}

	// Test streaming execution
	result, errStream := executor.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var streamClientPayload []byte
	for chunk := range result.Chunks {
		streamClientPayload = append(streamClientPayload, chunk.Payload...)
	}
	assertCodexSpawnAgentClientNamespace(t, streamClientPayload)
	if name := ojson.GetBytes(streamClientPayload, "response.output.0.name").String(); name != "spawn_agent" {
		t.Fatalf("stream output name = %q, want spawn_agent", name)
	}

	// Test non-streaming execution
	response, errExecute := executor.Execute(ctx, auth, req, opts)
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertCodexSpawnAgentClientNamespace(t, response.Payload)
	executeName := ojson.GetBytes(response.Payload, "output.0.name").String()
	if executeName == "" {
		executeName = ojson.GetBytes(response.Payload, "response.output.0.name").String()
	}
	if executeName != "spawn_agent" {
		t.Fatalf("execute output name = %q, want spawn_agent; payload=%s", executeName, response.Payload)
	}
}

func TestCodexExecutorOptimizeMultiAgentV2IncrementalSendMessage(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		upstreamBody, _ = io.ReadAll(request.Body)
		namespace := ojson.GetBytes(upstreamBody, "input.0.tools.0.name").String()
		if request.URL.Path == "/responses/compact" {
			w.Header().Set("Content-Type", "application/json")
			compact := fmt.Sprintf(`{"id":"resp_1","object":"response.compaction","output":[{"type":"function_call","name":"send_message","namespace":%q,"arguments":"{}","call_id":"call_1"}]}`, namespace)
			_, _ = w.Write([]byte(compact))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		completed := fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"function_call","name":"send_message","namespace":%q,"arguments":"{}","call_id":"call_1"}]}}`+"\n\n", namespace)
		_, _ = w.Write([]byte(completed))
	}))
	defer server.Close()

	payload := []byte(`{
		"model":"gpt-5.4",
		"stream":true,
		"input":[
			{
				"type":"additional_tools",
				"role":"developer",
				"tools":[
					{
						"type":"namespace",
						"name":"collaboration",
						"tools":[
							{
								"type":"function",
								"name":"send_message",
								"description":"Send a message.",
								"parameters":{
									"type":"object",
									"properties":{
										"message":{"type":"string","encrypted":true},
										"target":{"type":"string"}
									},
									"required":["target","message"],
									"additionalProperties":false
								}
							}
						]
					}
				]
			},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply OK."}]}
		]
	}`)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"base_url": server.URL,
		"api_key":  "test",
	}}
	executor := NewCodexExecutor(&config.Config{SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}}})

	for _, mode := range []string{"execute", "stream", "compact"} {
		t.Run(mode, func(t *testing.T) {
			upstreamBody = nil
			req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FromString("openai-response"),
				Headers:      http.Header{"User-Agent": []string{"codex_exec/0.179.0"}},
			}

			var clientPayload []byte
			switch mode {
			case "stream":
				result, errStream := executor.ExecuteStream(context.Background(), auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range result.Chunks {
					clientPayload = append(clientPayload, chunk.Payload...)
				}
			case "compact":
				opts.Alt = "responses/compact"
				response, errExecute := executor.Execute(context.Background(), auth, req, opts)
				if errExecute != nil {
					t.Fatalf("compact Execute() error = %v", errExecute)
				}
				clientPayload = response.Payload
			default:
				response, errExecute := executor.Execute(context.Background(), auth, req, opts)
				if errExecute != nil {
					t.Fatalf("Execute() error = %v", errExecute)
				}
				clientPayload = response.Payload
			}

			if namespace := ojson.GetBytes(upstreamBody, "input.0.tools.0.name").String(); namespace != "collaboration-optimize" {
				t.Fatalf("upstream namespace = %q, want collaboration-optimize", namespace)
			}
			if encrypted := ojson.GetBytes(upstreamBody, "input.0.tools.0.tools.0.parameters.properties.message.encrypted"); encrypted.Exists() {
				t.Fatalf("message.encrypted was not removed: %s", encrypted.Raw)
			}
			assertCodexSpawnAgentClientNamespace(t, clientPayload)
		})
	}
}
