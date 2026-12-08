package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func codexDisableImageGenModePtr(m config.DisableImageGenerationMode) *config.DisableImageGenerationMode {
	return &m
}

func runCodexCaptureRequest(t *testing.T, transport string, stream bool, cfg *config.Config, auth *cliproxyauth.Auth, model string, payload []byte) []byte {
	t.Helper()

	capturedBody := make(chan []byte, 1)
	completedEvent := []byte(`{"type":"response.completed","response":{"id":"resp_issue5874","object":"response","status":"completed","model":"` + model + `","output":[],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if transport == "websocket" {
			upgrader := websocket.Upgrader{}
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				t.Errorf("upgrade websocket: %v", errUpgrade)
				return
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					log.Errorf("websocket close error: %v", errClose)
				}
			}()
			_, msg, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Errorf("read websocket message: %v", errRead)
				return
			}
			capturedBody <- msg
			if errWrite := conn.WriteMessage(websocket.TextMessage, completedEvent); errWrite != nil {
				t.Errorf("write websocket message: %v", errWrite)
			}
			return
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read http body: %v", errRead)
			return
		}
		capturedBody <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(append(append([]byte("data: "), completedEvent...), '\n', '\n'))
	}))
	defer server.Close()

	authCopy := auth.Clone()
	if authCopy.Attributes == nil {
		authCopy.Attributes = make(map[string]string)
	}
	authCopy.Attributes["base_url"] = server.URL
	if cfg != nil && len(cfg.CodexKey) > 0 {
		cfgCopy := cfg.CloneForRuntime()
		for i := range cfgCopy.CodexKey {
			if cfgCopy.CodexKey[i].BaseURL == "TEST_SERVER_URL" {
				cfgCopy.CodexKey[i].BaseURL = server.URL
			}
		}
		cfg = cfgCopy
	}

	var exec cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
	if transport == "websocket" {
		exec = NewCodexWebsocketsExecutor(cfg)
	}
	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Stream:       stream,
		Metadata: map[string]any{
			cliproxyexecutor.RequestPathMetadataKey: "/v1/responses",
		},
	}

	if stream {
		res, errStream := exec.ExecuteStream(context.Background(), authCopy, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}
	} else {
		if _, errExec := exec.Execute(context.Background(), authCopy, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
	}

	return <-capturedBody
}

func payloadHasImageGenerationTool(body []byte) bool {
	tools := ojson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return false
	}
	for _, tool := range tools.Array() {
		if tool.Get("type").String() == "image_generation" {
			return true
		}
	}
	return false
}

func TestCodexPerCredentialDisableImageGeneration_V8ConfigParsing(t *testing.T) {
	const raw = `config-version: 8
multimedia:
  disable-image-generation: false
api-keys:
  codex:
    - name: azure-openai
      base-url: https://azure.example.invalid/openai/v1
      disable-image-generation: chat
      keys:
        - api-key: azure-inherit
        - api-key: azure-passthrough
          disable-image-generation: passthrough
        - api-key: azure-enabled
          disable-image-generation: false
`
	if errValidate := config.ValidateV8Config([]byte(raw)); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v", errValidate)
	}
	cfg, errParse := config.ParseConfigBytes([]byte(raw))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	if len(cfg.CodexKey) != 3 {
		t.Fatalf("len(cfg.CodexKey) = %d, want 3", len(cfg.CodexKey))
	}
	want := []config.DisableImageGenerationMode{
		config.DisableImageGenerationChat,
		config.DisableImageGenerationPassthrough,
		config.DisableImageGenerationOff,
	}
	for i, exp := range want {
		if cfg.CodexKey[i].DisableImageGeneration == nil || *cfg.CodexKey[i].DisableImageGeneration != exp {
			t.Fatalf("CodexKey[%d].DisableImageGeneration = %v, want %v", i, cfg.CodexKey[i].DisableImageGeneration, exp)
		}
	}
}

func TestCodexPerCredentialDisableImageGeneration_SkipsAutoInjection(t *testing.T) {
	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]}],"stream":true}`)
	cfg := &config.Config{
		SDKConfig: config.SDKConfig{
			DisableImageGeneration: config.DisableImageGenerationOff,
		},
	}

	for _, mode := range []string{"chat", "true", "passthrough"} {
		for _, transport := range []string{"http", "websocket"} {
			for _, stream := range []bool{false, true} {
				streamLabel := "false"
				if stream {
					streamLabel = "true"
				}
				t.Run(mode+"/"+transport+"/stream="+streamLabel, func(t *testing.T) {
					auth := &cliproxyauth.Auth{
						ID:       "azure-codex-key",
						Provider: "codex",
						Attributes: map[string]string{
							cliproxyauth.AttributeAPIKey:                      "sk-azure-test",
							cliproxyauth.AttributeCodexDisableImageGeneration: mode,
						},
					}
					gotBody := runCodexCaptureRequest(t, transport, stream, cfg, auth, "gpt-5.4", payload)
					if payloadHasImageGenerationTool(gotBody) {
						t.Fatalf("unexpected injected image_generation tool for mode=%s; body=%s", mode, gotBody)
					}
				})
			}
		}
	}
}

func TestCodexPerCredentialDisableImageGeneration_MixedInstanceAndModes(t *testing.T) {
	chatPayload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]}],"stream":true}`)
	clientImageToolPayload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Draw"}]}],"tools":[{"type":"image_generation","output_format":"webp"}],"stream":true}`)

	t.Run("mixed_pool_oauth_and_default_key_still_inject_while_azure_key_config_fallback_skips", func(t *testing.T) {
		cfg := &config.Config{
			SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
			CodexKey: []config.CodexKey{
				{
					APIKey:                 "sk-azure",
					BaseURL:                "TEST_SERVER_URL",
					DisableImageGeneration: codexDisableImageGenModePtr(config.DisableImageGenerationChat),
				},
				{
					APIKey:  "sk-default",
					BaseURL: "TEST_SERVER_URL",
				},
			},
		}

		// Azure API key without pre-synthesized attribute resolves via cfg.CodexKey.
		azureAuth := &cliproxyauth.Auth{
			ID:       "azure-key",
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey: "sk-azure",
			},
		}
		if got := runCodexCaptureRequest(t, "http", true, cfg, azureAuth, "gpt-5.4", chatPayload); payloadHasImageGenerationTool(got) {
			t.Fatalf("azure key should not inject image_generation; body=%s", got)
		}

		// Default API key with nil override still injects.
		defaultKeyAuth := &cliproxyauth.Auth{
			ID:       "default-key",
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey: "sk-default",
			},
		}
		if got := runCodexCaptureRequest(t, "http", true, cfg, defaultKeyAuth, "gpt-5.4", chatPayload); !payloadHasImageGenerationTool(got) {
			t.Fatalf("default codex-api-key should still inject image_generation; body=%s", got)
		}

		// Official OAuth credential in the same pool still injects even when sharing base_url.
		oauthAuth := &cliproxyauth.Auth{
			ID:       "official-oauth",
			Provider: "codex",
			Attributes: map[string]string{
				"plan_type": "pro",
			},
			Metadata: map[string]any{
				"access_token": "oauth-token",
				"account_id":   "acct-1",
			},
		}
		if got := runCodexCaptureRequest(t, "http", true, cfg, oauthAuth, "gpt-5.4", chatPayload); !payloadHasImageGenerationTool(got) {
			t.Fatalf("official Codex OAuth credential should still inject image_generation; body=%s", got)
		}
	})

	t.Run("passthrough_preserves_client_image_tool_while_chat_strips_it", func(t *testing.T) {
		cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff}}

		passthroughAuth := &cliproxyauth.Auth{
			ID:       "azure-passthrough",
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "sk-azure-pt",
				cliproxyauth.AttributeCodexDisableImageGeneration: "passthrough",
			},
		}
		gotPT := runCodexCaptureRequest(t, "http", false, cfg, passthroughAuth, "gpt-5.4", clientImageToolPayload)
		if !payloadHasImageGenerationTool(gotPT) || ojson.GetBytes(gotPT, "tools.0.output_format").String() != "webp" {
			t.Fatalf("passthrough credential should preserve client-supplied image_generation tool; body=%s", gotPT)
		}

		chatAuth := &cliproxyauth.Auth{
			ID:       "azure-chat",
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "sk-azure-chat",
				cliproxyauth.AttributeCodexDisableImageGeneration: "chat",
			},
		}
		gotChat := runCodexCaptureRequest(t, "http", false, cfg, chatAuth, "gpt-5.4", clientImageToolPayload)
		if payloadHasImageGenerationTool(gotChat) {
			t.Fatalf("chat credential should strip client-supplied image_generation tool; body=%s", gotChat)
		}
	})

	t.Run("explicit_false_overrides_global_chat_across_http_and_websocket", func(t *testing.T) {
		cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat}}
		auth := &cliproxyauth.Auth{
			ID:       "codex-explicit-false",
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "sk-explicit-false",
				cliproxyauth.AttributeCodexDisableImageGeneration: "false",
			},
		}
		for _, transport := range []string{"http", "websocket"} {
			got := runCodexCaptureRequest(t, transport, false, cfg, auth, "gpt-5.4", chatPayload)
			if !payloadHasImageGenerationTool(got) {
				t.Fatalf("%s credential with explicit disable-image-generation=false should inject image_generation; body=%s", transport, got)
			}
		}
	})
}

func TestCodexPerCredentialDisableImageGeneration_ImagesEndpointModeAllReturns404(t *testing.T) {
	cfg := &config.Config{
		SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
	}
	exec := NewCodexExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "azure-all-disabled",
		Provider: "codex",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "sk-azure",
			"base_url":                   "https://azure.example.invalid/openai/v1",
			cliproxyauth.AttributeCodexDisableImageGeneration: "true",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-image-1.5",
		Payload: []byte(`{"model":"gpt-image-1.5","prompt":"cat"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString(codexOpenAIImageSourceFormat),
		Metadata: map[string]any{
			cliproxyexecutor.RequestPathMetadataKey: codexImagesGenerationsPath,
		},
	}

	assertStatus404 := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected 404 error when credential disable-image-generation=true, got nil")
		}
		var sc interface{ StatusCode() int }
		if !errors.As(err, &sc) || sc.StatusCode() != http.StatusNotFound {
			t.Fatalf("error = %v, want HTTP 404 status error", err)
		}
	}

	t.Run("non_stream", func(t *testing.T) {
		_, errExec := exec.Execute(context.Background(), auth, req, opts)
		assertStatus404(t, errExec)
	})

	t.Run("stream", func(t *testing.T) {
		streamOpts := opts
		streamOpts.Stream = true
		_, errStream := exec.ExecuteStream(context.Background(), auth, req, streamOpts)
		assertStatus404(t, errStream)
	})
}

func TestCodexPerCredentialDisableImageGeneration_WebsocketSteerStripsImageTools(t *testing.T) {
	captured := make(chan []byte, 4)
	serverDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(serverDone)
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() {
			if errClose := conn.Close(); errClose != nil {
				log.Errorf("websocket close error: %v", errClose)
			}
		}()
		for turn := 0; ; turn++ {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			captured <- bytes.Clone(body)
			if ojson.GetBytes(body, "type").String() == "response.steer" {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r0"}}`)); errWrite != nil {
					t.Errorf("write steer accepted: %v", errWrite)
					return
				}
			}
			for _, evt := range []string{
				`{"type":"response.created","response":{"id":"r` + string(rune('0'+turn)) + `","status":"in_progress","output":[]}}`,
				`{"type":"response.completed","response":{"id":"r` + string(rune('0'+turn)) + `","status":"completed","output":[]}}`,
			} {
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(evt)); errWrite != nil {
					t.Errorf("write ws event: %v", errWrite)
					return
				}
			}
		}
	}))
	defer server.Close()

	cfg := &config.Config{
		Codex:     config.CodexConfig{ResponseSteering: true},
		SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
	}
	exec := NewCodexWebsocketsExecutor(cfg)
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	defer exec.CloseExecutionSession(t.Name())

	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "codex",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "sk-azure-steer",
			"base_url":                   server.URL,
			"websockets":                 "true",
			cliproxyauth.AttributeCodexDisableImageGeneration: "chat",
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input := make(chan cliproxyexecutor.WebsocketInput, 1)
	ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Metadata: map[string]any{
			cliproxyexecutor.ExecutionSessionMetadataKey: t.Name(),
			cliproxyexecutor.RequestPathMetadataKey:      "/v1/responses",
		},
	}
	result, errExec := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   "gpt-5.4",
		Payload: []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"turn 1"}]}`),
	}, opts)
	if errExec != nil {
		t.Fatalf("ExecuteStream() error = %v", errExec)
	}

	consumeTurn := func() {
		for {
			chunk, ok := <-result.Chunks
			if !ok {
				t.Fatal("stream closed unexpectedly")
			}
			if chunk.Err != nil {
				t.Fatalf("stream chunk error: %v", chunk.Err)
			}
			for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), []byte("data:")))
				if ojson.GetBytes(payload, "type").String() == "response.completed" {
					return
				}
			}
		}
	}

	consumeTurn()
	<-captured // initial response.create

	input <- cliproxyexecutor.WebsocketInput{
		Payload: []byte(`{"type":"response.steer","previous_response_id":"r0","input":[{"role":"user","content":"steer"},{"type":"additional_tools","tools":[{"type":"image_generation"},{"type":"function","name":"lookup"}]}],"tools":[{"type":"image_generation"},{"type":"function","name":"lookup"}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"image_generation"},{"type":"function","name":"lookup"}]}}`),
	}
	consumeTurn()
	steerBody := <-captured
	cancel()
	for range result.Chunks {
	}
	<-serverDone

	if payloadHasImageGenerationTool(steerBody) {
		t.Fatalf("response.steer still contains top-level image_generation tool: %s", steerBody)
	}
	addTools := ojson.GetBytes(steerBody, "input.1.tools").Array()
	if len(addTools) != 1 || addTools[0].Get("type").String() != "function" {
		t.Fatalf("response.steer additional_tools = %s, want only function tool; body=%s", ojson.GetBytes(steerBody, "input.1.tools").Raw, steerBody)
	}
	allowedTools := ojson.GetBytes(steerBody, "tool_choice.tools").Array()
	if len(allowedTools) != 1 || allowedTools[0].Get("type").String() != "function" {
		t.Fatalf("response.steer tool_choice.tools = %s, want only function tool; body=%s", ojson.GetBytes(steerBody, "tool_choice").Raw, steerBody)
	}
}

func TestCodexPerCredentialDisableImageGeneration_ConfigOnlyFailoverDoesNotCooldown(t *testing.T) {
	upstreamHits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		if r.Header.Get("Authorization") != "Bearer sk-enabled-fallback" {
			t.Errorf("unexpected credential hit upstream: %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if ojson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aW1hZ2U=\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"aW1hZ2U="}]}`)
	}))
	defer server.Close()

	cfg := &config.Config{
		SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
		CodexKey: []config.CodexKey{
			{
				APIKey:                 "sk-disabled-cfg-only",
				BaseURL:                server.URL,
				DisableImageGeneration: codexDisableImageGenModePtr(config.DisableImageGenerationAll),
			},
			{
				APIKey:  "sk-enabled-fallback",
				BaseURL: server.URL,
			},
		},
	}
	exec := NewCodexExecutor(cfg)
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	manager.RegisterExecutor(exec)

	disabledAuth := &cliproxyauth.Auth{
		ID:       "codex-disabled-cfg-only-5874",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "sk-disabled-cfg-only",
			"base_url":                   server.URL,
			"priority":                   "10",
		},
	}
	enabledAuth := &cliproxyauth.Auth{
		ID:       "codex-enabled-fallback-5874",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "sk-enabled-fallback",
			"base_url":                   server.URL,
			"priority":                   "1",
		},
	}
	if _, errReg := manager.Register(context.Background(), disabledAuth); errReg != nil {
		t.Fatalf("register disabledAuth: %v", errReg)
	}
	if _, errReg := manager.Register(context.Background(), enabledAuth); errReg != nil {
		t.Fatalf("register enabledAuth: %v", errReg)
	}
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(disabledAuth.ID, "codex", []*registry.ModelInfo{{ID: "gpt-image-1.5", Object: "model", OwnedBy: "codex", Type: "codex"}})
	modelRegistry.RegisterClient(enabledAuth.ID, "codex", []*registry.ModelInfo{{ID: "gpt-image-1.5", Object: "model", OwnedBy: "codex", Type: "codex"}})
	manager.RefreshSchedulerEntry(disabledAuth.ID)
	manager.RefreshSchedulerEntry(enabledAuth.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(disabledAuth.ID)
		modelRegistry.UnregisterClient(enabledAuth.ID)
	})

	req := cliproxyexecutor.Request{
		Model:   "gpt-image-1.5",
		Payload: []byte(`{"model":"gpt-image-1.5","prompt":"cat"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString(codexOpenAIImageSourceFormat),
		Metadata: map[string]any{
			cliproxyexecutor.RequestPathMetadataKey: codexImagesGenerationsPath,
		},
	}
	resp, errExec := manager.Execute(context.Background(), []string{"codex"}, req, opts)
	if errExec != nil {
		t.Fatalf("manager.Execute() error = %v, want failover to enabled credential", errExec)
	}
	if ojson.GetBytes(resp.Payload, "data.0.b64_json").String() != "aW1hZ2U=" {
		t.Fatalf("unexpected image response: %s", resp.Payload)
	}

	streamOpts := opts
	streamOpts.Stream = true
	streamRes, errStream := manager.ExecuteStream(context.Background(), []string{"codex"}, req, streamOpts)
	if errStream != nil {
		t.Fatalf("manager.ExecuteStream() error = %v, want failover to enabled credential", errStream)
	}
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	if upstreamHits != 2 {
		t.Fatalf("upstreamHits = %d, want 2", upstreamHits)
	}
	gotDisabled, ok := manager.GetByID(disabledAuth.ID)
	if !ok || gotDisabled == nil {
		t.Fatal("disabledAuth missing from manager")
	}
	if gotDisabled.Unavailable || !gotDisabled.NextRetryAfter.IsZero() {
		t.Fatalf("disabledAuth was unexpectedly cooled: unavailable=%v nextRetry=%v", gotDisabled.Unavailable, gotDisabled.NextRetryAfter)
	}
	if ms := gotDisabled.ModelStates["gpt-image-1.5"]; ms != nil && (ms.Unavailable || !ms.NextRetryAfter.IsZero()) {
		t.Fatalf("disabledAuth model state was unexpectedly cooled: %+v", ms)
	}

	// Verify all-disabled config-only pool returns HTTP 404 without cooling down the credential.
	allDisabledMgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	allDisabledMgr.RegisterExecutor(exec)
	onlyDisabled := &cliproxyauth.Auth{
		ID:       "codex-only-disabled-cfg-only-5874",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey: "sk-disabled-cfg-only",
			"base_url":                   server.URL,
		},
	}
	if _, errReg := allDisabledMgr.Register(context.Background(), onlyDisabled); errReg != nil {
		t.Fatalf("register onlyDisabled: %v", errReg)
	}
	modelRegistry.RegisterClient(onlyDisabled.ID, "codex", []*registry.ModelInfo{{ID: "gpt-image-1.5", Object: "model", OwnedBy: "codex", Type: "codex"}})
	allDisabledMgr.RefreshSchedulerEntry(onlyDisabled.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(onlyDisabled.ID)
	})

	_, errOnly := allDisabledMgr.Execute(context.Background(), []string{"codex"}, req, opts)
	if errOnly == nil {
		t.Fatal("all-disabled manager.Execute() = nil, want HTTP 404 error")
	}
	var sc interface{ StatusCode() int }
	if !errors.As(errOnly, &sc) || sc.StatusCode() != http.StatusNotFound {
		t.Fatalf("all-disabled error = %v, want HTTP 404", errOnly)
	}
	gotOnly, ok := allDisabledMgr.GetByID(onlyDisabled.ID)
	if !ok || gotOnly == nil {
		t.Fatal("onlyDisabled missing from manager")
	}
	if gotOnly.Unavailable || !gotOnly.NextRetryAfter.IsZero() {
		t.Fatalf("onlyDisabled was unexpectedly cooled: unavailable=%v nextRetry=%v", gotOnly.Unavailable, gotOnly.NextRetryAfter)
	}
	if ms := gotOnly.ModelStates["gpt-image-1.5"]; ms != nil && (ms.Unavailable || !ms.NextRetryAfter.IsZero()) {
		t.Fatalf("onlyDisabled model state was unexpectedly cooled: %+v", ms)
	}
}
