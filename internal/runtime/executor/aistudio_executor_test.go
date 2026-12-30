package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/wsrelay"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAIStudioTranslateRequestPreservesSummaryFromOriginalRequest(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.6-flash",
		Payload: []byte(`{"model":"gemini-3.6-flash","input":"hi"}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: []byte(`{"model":"gemini-3.6-flash","reasoning":{"summary":"auto"},"input":"hi"}`),
	}
	payload, _, err := executor.translateRequest(context.Background(), req, opts, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	if !ojson.GetBytes(payload, "generationConfig.thinkingConfig.includeThoughts").Bool() {
		t.Fatalf("original request summary intent was lost: %s", payload)
	}
}

func TestAIStudioTranslateRequestNormalizesThinkingLevel(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	req := cliproxyexecutor.Request{
		Model: "gemini-3.8-flash",
		Payload: []byte(`{
			"contents":[{"role":"user","parts":[{"text":"Human: Hi"}]}],
			"model":"gemini-3.8-flash",
			"generationConfig":{"thinkingConfig":{"thinkingLevel":"high","includeThoughts":true}}
		}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}

	payload, _, err := executor.translateRequest(context.Background(), req, opts, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	if got := ojson.GetBytes(payload, "generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Fatalf("thinkingLevel = %q, want HIGH; payload=%s", got, payload)
	}
	if !ojson.GetBytes(payload, "generationConfig.thinkingConfig.includeThoughts").Bool() {
		t.Fatalf("includeThoughts was lost: %s", payload)
	}
}

func TestAIStudioTranslateRequestPayloadOverrideWinsThinkingNormalization(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "gemini-3.7-flash", Protocol: "gemini"}},
		Params: map[string]any{"generationConfig.thinkingConfig.thinkingLevel": "medium"},
	}}}}, "aistudio", nil)
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"model":"gemini-3.7-flash"}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}

	payload, _, err := executor.translateRequest(context.Background(), req, opts, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	if got := ojson.GetBytes(payload, "generationConfig.thinkingConfig.thinkingLevel").String(); got != "medium" {
		t.Fatalf("thinkingLevel = %q, want medium; payload=%s", got, payload)
	}
}

func TestNormalizeAIStudioThinkingLevel(t *testing.T) {
	tests := []struct {
		name      string
		levelJSON string
		want      string
		unchanged bool
	}{
		{name: "minimal", levelJSON: `"minimal"`, want: "MINIMAL"},
		{name: "low", levelJSON: `"low"`, want: "LOW"},
		{name: "medium", levelJSON: `"medium"`, want: "MEDIUM"},
		{name: "mixed case high", levelJSON: `"hIgH"`, want: "HIGH"},
		{name: "already uppercase", levelJSON: `"HIGH"`, want: "HIGH", unchanged: true},
		{name: "none", levelJSON: `"none"`, want: "none", unchanged: true},
		{name: "xhigh", levelJSON: `"xhigh"`, want: "xhigh", unchanged: true},
		{name: "max", levelJSON: `"max"`, want: "max", unchanged: true},
		{name: "custom", levelJSON: `"custom"`, want: "custom", unchanged: true},
		{name: "non-string", levelJSON: `1`, want: "1", unchanged: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":%s}},"marker":true}`, test.levelJSON))
			output := normalizeAIStudioThinkingLevel(input)
			level := ojson.GetBytes(output, "generationConfig.thinkingConfig.thinkingLevel")
			if got := level.String(); got != test.want {
				t.Fatalf("thinkingLevel = %q, want %q; payload=%s", got, test.want, output)
			}
			if test.unchanged && string(output) != string(input) {
				t.Fatalf("payload changed from %s to %s", input, output)
			}
		})
	}
}

func TestAIStudioTranslateRequestPrependsLeadingUserForIssue4959ResponsesHistory(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	_, body, err := executor.translateRequest(context.Background(), cliproxyexecutor.Request{
		Model:   "gemini-3.7-flash-high",
		Payload: issue4959ResponsesModelFirstPayload(),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	assertIssue4959LeadingUserContents(t, ojson.GetBytes(body.payload, "contents").Array())
}

func TestAIStudioTranslateRequestAppendsTrailingUserForTrailingModelTurn(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	_, body, err := executor.translateRequest(context.Background(), cliproxyexecutor.Request{
		Model: "gemini-3.7-flash",
		Payload: []byte(`{"contents":[` +
			`{"role":"user","parts":[{"text":"hello"}]},` +
			`{"role":"model","parts":[{"text":"answer"}]}` +
			`]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	contents := ojson.GetBytes(body.payload, "contents").Array()
	if len(contents) != 3 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" || contents[2].Get("role").String() != "user" {
		t.Fatalf("contents roles malformed: %s", body.payload)
	}
	if got := contents[2].Get("parts.0.text").String(); got != "" {
		t.Fatalf("trailing user prompt = %q, want empty string; body=%s", got, body.payload)
	}
}

func TestAIStudioTranslateRequestCountTokensPreservesTrailingModelTurn(t *testing.T) {
	executor := NewAIStudioExecutor(&config.Config{}, "aistudio", nil)
	// When action is countTokens, trailing model turn must not be modified
	_, body, err := executor.translateRequest(context.Background(), cliproxyexecutor.Request{
		Model: "gemini-3.7-flash",
		Payload: []byte(`{"contents":[` +
			`{"role":"user","parts":[{"text":"hello"}]},` +
			`{"role":"model","parts":[{"text":"answer"}]}` +
			`]}`),
		Metadata: map[string]any{"action": "countTokens"},
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}, false)
	if err != nil {
		t.Fatalf("translateRequest() error = %v", err)
	}
	contents := ojson.GetBytes(body.payload, "contents").Array()
	if len(contents) != 2 || contents[0].Get("role").String() != "user" || contents[1].Get("role").String() != "model" {
		t.Fatalf("countTokens contents roles malformed: %s", body.payload)
	}
}

func TestAIStudioExecutorWithoutRelaySessionDoesNotMarkUpstreamAttempt(t *testing.T) {
	const authID = "aistudio-not-connected"
	relay := wsrelay.NewManager(wsrelay.Options{})
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}
	req := cliproxyexecutor.Request{
		Model:   "gemini-3.1-pro-preview",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}

	tests := []struct {
		name string
		run  func(context.Context) error
	}{
		{
			name: "HTTP request",
			run: func(ctx context.Context) error {
				httpReq, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/generate", strings.NewReader(`{"contents":[]}`))
				if errRequest != nil {
					return errRequest
				}
				_, errRequest = exec.HttpRequest(ctx, auth, httpReq)
				return errRequest
			},
		},
		{
			name: "execute",
			run: func(ctx context.Context) error {
				_, errExecute := exec.Execute(ctx, auth, req, opts)
				return errExecute
			},
		},
		{
			name: "stream",
			run: func(ctx context.Context) error {
				_, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				return errStream
			},
		},
		{
			name: "count tokens",
			run: func(ctx context.Context) error {
				_, errCount := exec.CountTokens(ctx, auth, req, opts)
				return errCount
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, capture := captureUpstreamUsage(t)
			ctx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
			errRun := test.run(ctx)
			if errRun == nil || !strings.Contains(errRun.Error(), "not connected") {
				t.Fatalf("request error = %v, want provider not connected", errRun)
			}
			if cliproxyexecutor.UpstreamAttempted(ctx) {
				t.Fatal("missing relay session was marked as an upstream attempt")
			}
			if test.name == "execute" || test.name == "stream" {
				if record := capture.await(t); record.UpstreamTarget != (usage.UpstreamTarget{}) {
					t.Errorf("missing session reported destination %+v", record.UpstreamTarget)
				}
			}
		})
	}
}

func TestAIStudioExecutorExecuteStartsTTFTBeforeRelayWait(t *testing.T) {
	const authID = "aistudio-ttft-auth"
	delay := 40 * time.Millisecond
	connected := make(chan struct{})
	var connectedOnce sync.Once
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) {
			return authID, nil
		},
		OnConnected: func(provider string) {
			if provider == authID {
				connectedOnce.Do(func() {
					close(connected)
				})
			}
		},
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	}()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("websocket close error = %v", errClose)
		}
	}()
	select {
	case <-connected:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay connection")
	}

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
			clientDone <- fmt.Errorf("read relay request: %w", errReadJSON)
			return
		}
		if msg.Type != wsrelay.MessageTypeHTTPReq {
			clientDone <- fmt.Errorf("relay message type = %q, want %q", msg.Type, wsrelay.MessageTypeHTTPReq)
			return
		}
		time.Sleep(delay)
		response := wsrelay.Message{
			ID:   msg.ID,
			Type: wsrelay.MessageTypeHTTPResp,
			Payload: map[string]any{
				"status":  float64(http.StatusOK),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`,
			},
		}
		if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
			clientDone <- fmt.Errorf("write relay response: %w", errWriteJSON)
			return
		}
		clientDone <- nil
	}()

	plugin := &captureAIStudioUsagePlugin{records: make(chan usage.Record, 16)}
	usage.RegisterPlugin(plugin)
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
	_, errExecute := exec.Execute(ctx, &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
		Model:   "gemini-3.1-pro-preview",
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatal("relay request did not mark an upstream attempt")
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}

	record := waitForAIStudioUsageRecord(t, plugin.records, "gemini-3.1-pro-preview")
	if record.UpstreamEndpoint != "POST /v1beta/models/gemini-3.1-pro-preview:generateContent" || record.UpstreamTransport != "websocket_relay" {
		t.Errorf("relay destination = %+v", record.UpstreamTarget)
	}
	if record.TTFT < delay {
		t.Fatalf("ttft = %v, want >= %v", record.TTFT, delay)
	}
}

type captureAIStudioUsagePlugin struct {
	records chan usage.Record
}

func (p *captureAIStudioUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	if p == nil {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func waitForAIStudioUsageRecord(t *testing.T, records <-chan usage.Record, model string) usage.Record {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case record := <-records:
			if record.Provider == "aistudio" && record.Model == model {
				return record
			}
		case <-timeout:
			t.Fatalf("timed out waiting for AI Studio usage record")
		}
	}
}

func TestAIStudioApplyPatchExecutorReuse(t *testing.T) {
	const authID = "aistudio-patch"
	connected := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	relay := wsrelay.NewManager(wsrelay.Options{ProviderFactory: func(*http.Request) (string, error) { return authID, nil }, OnConnected: func(string) { close(connected) }})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	}()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	<-connected
	defer unblock()
	requests := make(chan []byte, 2)
	clientDone := make(chan error, 1)
	go func() {
		for i := 0; i < 2; i++ {
			var msg wsrelay.Message
			if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
				clientDone <- errReadJSON
				return
			}
			body, _ := msg.Payload["body"].(string)
			requests <- []byte(body)
			var responses []wsrelay.Message
			if i == 0 {
				responses = []wsrelay.Message{{ID: msg.ID, Type: wsrelay.MessageTypeHTTPResp, Payload: map[string]any{"status": 200, "body": executorPatchResponse}}}
			} else {
				// A snapshot-only upstream can stream text, but not patch generation progress.
				for _, response := range []wsrelay.Message{
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}},
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: {\"responseId\":\"patch\",\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"preparing\"}]}}]}\n\n"}},
				} {
					if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
						clientDone <- errWriteJSON
						return
					}
				}
				select {
				case <-release:
				case <-t.Context().Done():
					return
				}
				responses = []wsrelay.Message{{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + executorPatchResponse}}, {ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd}}
			}
			for _, response := range responses {
				if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
					clientDone <- errWriteJSON
					return
				}
			}
		}
		clientDone <- nil
	}()
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}
	req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: []byte(executorPatchRequest)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload}
	response, errExecute := exec.Execute(context.Background(), auth, req, opts)
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	assertExecutorPatchDeclaration(t, <-requests)
	assertExecutorPatchOutput(t, response.Payload)
	stream, errExecuteStream := exec.ExecuteStream(context.Background(), auth, req, opts)
	if errExecuteStream != nil {
		t.Fatal(errExecuteStream)
	}
	assertExecutorPatchDeclaration(t, <-requests)
	assertExecutorPatchStream(t, stream.Chunks, unblock)
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func TestApplyPatchAIStudioErrorsAndEOF(t *testing.T) {
	for _, mode := range []string{"invalid", "eof"} {
		t.Run(mode, func(t *testing.T) { task6AIStudioFailure(t, mode) })
	}
}
func task6AIStudioFailure(t *testing.T, mode string, gateway ...bool) {
	responseBody := strings.ReplaceAll(executorPatchResponse, `"input":"  *** Begin Patch\n*** End Patch\n "`, `"input":7,"secret":"RAW_SECRET"`)
	if mode == "eof" {
		responseBody = strings.ReplaceAll(executorPatchResponse, `,"finishReason":"STOP"`, "")
	}
	if len(gateway) > 0 && gateway[0] {
		responseBody = strings.ReplaceAll(responseBody, "functions__apply_patch", "apply_patch")
	}
	authID := "aistudio-" + t.Name()
	connected := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{ProviderFactory: func(*http.Request) (string, error) { return authID, nil }, OnConnected: func(string) { close(connected) }})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	}()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	<-connected
	requests := make(chan []byte, 2)
	clientDone := make(chan error, 1)
	go func() {
		for i := 0; i < 2; i++ {
			var msg wsrelay.Message
			if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
				clientDone <- errReadJSON
				return
			}
			body, _ := msg.Payload["body"].(string)
			requests <- []byte(body)
			var responses []wsrelay.Message
			if i == 0 {
				responses = []wsrelay.Message{{ID: msg.ID, Type: wsrelay.MessageTypeHTTPResp, Payload: map[string]any{"status": 200, "body": responseBody}}}
			} else {
				responses = []wsrelay.Message{{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}}, {ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + responseBody}}, {ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd}}
			}
			for _, response := range responses {
				if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
					clientDone <- errWriteJSON
					return
				}
			}
		}
		clientDone <- nil
	}()
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}
	req := cliproxyexecutor.Request{Model: "gemini-3.1-pro-preview", Payload: []byte(executorPatchRequest)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload}
	if len(gateway) > 0 && gateway[0] {
		nonstream := task6Gateway(t, exec, auth, false)
		if mode != "eof" && (nonstream.Code != http.StatusBadGateway || strings.Contains(nonstream.Body.String(), "RAW_SECRET")) {
			t.Fatalf("relay HTTP nonstream error: %d %s", nonstream.Code, nonstream.Body.String())
		}
		<-requests
		task6DrainUsage(t)
		checkUsage := task6CaptureFailureUsage(t, auth.ID)
		streamResponse := task6Gateway(t, exec, auth, true)
		checkUsage()
		<-requests
		body := streamResponse.Body.String()
		if streamResponse.Code != http.StatusOK || strings.Count(body, "event: response.failed") != 1 || strings.Contains(body, "event: response.completed") || strings.Contains(body, "data: [DONE]") || strings.Contains(body, "RAW_SECRET") {
			t.Fatalf("relay HTTP stream error: %d %s", streamResponse.Code, body)
		}
	} else {
		if mode != "eof" {
			checkUsage := task6CaptureFailureUsage(t, auth.ID)
			response, errExecute := exec.Execute(context.Background(), auth, req, opts)
			checkUsage()
			assertTask6PatchError(t, errExecute)
			if len(response.Payload) != 0 {
				t.Fatal("failed nonstream payload")
			}
		} else {
			if _, errExecute := exec.Execute(context.Background(), auth, req, opts); errExecute != nil {
				t.Fatal(errExecute)
			}
		}
		assertExecutorPatchDeclaration(t, <-requests)
		task6DrainUsage(t)
		checkUsage := task6CaptureFailureUsage(t, auth.ID)
		stream, errExecuteStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errExecuteStream != nil {
			t.Fatal(errExecuteStream)
		}
		assertExecutorPatchDeclaration(t, <-requests)
		assertTask6FailedStream(t, stream.Chunks)
		checkUsage()
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func TestApplyPatchAIStudioHTTPGatewayErrorMatrix(t *testing.T) {
	for _, mode := range []string{"invalid", "eof"} {
		t.Run(mode, func(t *testing.T) { task6AIStudioFailure(t, mode, true) })
	}
}

func TestAIStudioExecutorClaudeMalformedFunctionCallReturnsRetryableError(t *testing.T) {
	malformedBody := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	authID := "aistudio-" + t.Name()
	connected := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected:     func(string) { close(connected) },
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	}()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	<-connected

	clientDone := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			var msg wsrelay.Message
			if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
				clientDone <- errReadJSON
				return
			}
			var responses []wsrelay.Message
			switch i {
			case 0, 2:
				responses = []wsrelay.Message{{
					ID:   msg.ID,
					Type: wsrelay.MessageTypeHTTPResp,
					Payload: map[string]any{
						"status":  float64(http.StatusOK),
						"headers": map[string]any{"Content-Type": "application/json"},
						"body":    malformedBody,
					},
				}}
			case 1:
				responses = []wsrelay.Message{
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}},
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + malformedBody + "\n\n"}},
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd},
				}
			}
			for _, response := range responses {
				if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
					clientDone <- errWriteJSON
					return
				}
			}
		}
		clientDone <- nil
	}()

	capture := &malformedFunctionCallUsageCapture{authID: authID, records: make(chan usage.Record, 3)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
	}

	_, errExec := exec.Execute(context.Background(), auth, req, opts)
	if errExec == nil {
		t.Fatal("Execute() error = nil, want retryable 502 error for MALFORMED_FUNCTION_CALL")
	}
	status, okStatus := errExec.(interface{ StatusCode() int })
	if !okStatus || status.StatusCode() != http.StatusBadGateway {
		t.Fatalf("Execute() error = %T %v, want status 502", errExec, errExec)
	}
	if got := ojson.Get(errExec.Error(), "error.type").String(); got != "api_error" {
		t.Fatalf("Execute() error.type = %q, want api_error. Error: %s", got, errExec.Error())
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)

	for _, mode := range []string{"stream_chunk", "http_resp"} {
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errStream != nil {
			t.Fatalf("%s ExecuteStream() error = %v", mode, errStream)
		}
		var combined bytes.Buffer
		var streamErr error
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
				continue
			}
			combined.Write(chunk.Payload)
		}
		if streamErr == nil {
			t.Fatalf("%s ExecuteStream() chunk.Err = nil, want 502 error propagated", mode)
		}
		streamText := combined.String()
		if strings.TrimSpace(streamText) != "" {
			t.Fatalf("%s stream unexpectedly emitted payload before bootstrap retryable error:\n%s", mode, streamText)
		}
		streamStatus, okStreamStatus := streamErr.(interface{ StatusCode() int })
		if !okStreamStatus || streamStatus.StatusCode() != http.StatusBadGateway {
			t.Fatalf("%s ExecuteStream() chunk.Err = %T %v, want status 502", mode, streamErr, streamErr)
		}
		if got := ojson.Get(streamErr.Error(), "error.type").String(); got != "api_error" {
			t.Fatalf("%s ExecuteStream() chunk.Err error.type = %q, want api_error; err=%s", mode, got, streamErr.Error())
		}
		assertMalformedFunctionCallFailedUsage(t, capture.records)
	}

	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func TestAIStudioExecutorClaudeMalformedFunctionCallCancelAfterErrorRecordsConductorFailure(t *testing.T) {
	malformedBody := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	for _, mode := range []string{"stream_end", "http_resp"} {
		t.Run(mode, func(t *testing.T) {
			authID := "aistudio-cancel-" + mode
			connected := make(chan struct{})
			canceled := make(chan struct{})
			relay := wsrelay.NewManager(wsrelay.Options{
				ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
				OnConnected:     func(string) { close(connected) },
			})
			server := httptest.NewServer(relay.Handler())
			defer server.Close()
			defer func() {
				if errStop := relay.Stop(context.Background()); errStop != nil {
					t.Error(errStop)
				}
			}()
			conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Error(errClose)
				}
			}()
			<-connected

			clientDone := make(chan error, 1)
			go func() {
				var msg wsrelay.Message
				if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
					clientDone <- errReadJSON
					return
				}
				if mode == "http_resp" {
					if errWriteJSON := conn.WriteJSON(wsrelay.Message{
						ID:   msg.ID,
						Type: wsrelay.MessageTypeHTTPResp,
						Payload: map[string]any{
							"status":  float64(http.StatusOK),
							"headers": map[string]any{"Content-Type": "application/json"},
							"body":    malformedBody,
						},
					}); errWriteJSON != nil {
						clientDone <- errWriteJSON
						return
					}
					clientDone <- nil
					return
				}
				for _, response := range []wsrelay.Message{
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}},
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"planning\"}]}}],\"modelVersion\":\"gemini-4-argon\"}\n\n"}},
					{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + malformedBody + "\n\n"}},
				} {
					if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
						clientDone <- errWriteJSON
						return
					}
				}
				<-canceled
				if errWriteJSON := conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd}); errWriteJSON != nil {
					clientDone <- errWriteJSON
					return
				}
				clientDone <- nil
			}()

			capture := &malformedFunctionCallUsageCapture{authID: authID, records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() {
				usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
			})

			exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
			auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio", Status: cliproxyauth.StatusActive}
			resultHook := &malformedFunctionCallResultHook{authID: auth.ID, results: make(chan cliproxyauth.Result, 1)}
			manager := cliproxyauth.NewManager(nil, nil, resultHook)
			manager.RegisterExecutor(exec)
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("Register() error = %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gemini-4-argon"}})
			t.Cleanup(func() {
				registry.GetGlobalRegistry().UnregisterClient(auth.ID)
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := cliproxyexecutor.Request{
				Model:   "gemini-4-argon",
				Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
				Stream:         true,
			}

			streamRes, errStream := manager.ExecuteStream(ctx, []string{"aistudio"}, req, opts)
			if errStream != nil {
				t.Fatalf("manager.ExecuteStream() error = %v", errStream)
			}
			var cancelOnce sync.Once
			for chunk := range streamRes.Chunks {
				if strings.Contains(string(chunk.Payload), "event: error") {
					cancelOnce.Do(func() {
						cancel()
						close(canceled)
					})
				}
			}
			assertMalformedFunctionCallFailedUsage(t, capture.records)
			assertMalformedFunctionCallConductorResultUncooled(t, manager, auth.ID, "gemini-4-argon", resultHook.results)
			if errClient := <-clientDone; errClient != nil {
				t.Fatal(errClient)
			}
		})
	}
}

func TestAIStudioExecutorEmbeddingStaysNativeOverRelay(t *testing.T) {
	const authID = "aistudio-embed"

	for _, tt := range []struct {
		name     string
		action   string
		payload  string
		wantPath string
	}{
		{
			name:     "embedContent",
			action:   helps.GeminiEmbedContentAction,
			payload:  `{"content":{"parts":[{"text":"hi"}]}}`,
			wantPath: "/v1beta/models/gemini-embedding-001:embedContent",
		},
		{
			name:     "batchEmbedContents",
			action:   helps.GeminiBatchEmbedContentsAction,
			payload:  `{"requests":[{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"a"}]}},{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"b"}]}}]}`,
			wantPath: "/v1beta/models/gemini-embedding-001:batchEmbedContents",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			connected := make(chan struct{})
			var connectedOnce sync.Once
			relay := wsrelay.NewManager(wsrelay.Options{
				ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
				OnConnected: func(provider string) {
					if provider == authID {
						connectedOnce.Do(func() { close(connected) })
					}
				},
			})
			server := httptest.NewServer(relay.Handler())
			defer server.Close()
			defer func() {
				if errStop := relay.Stop(context.Background()); errStop != nil {
					t.Errorf("relay stop error = %v", errStop)
				}
			}()

			wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
			conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
			if errDial != nil {
				t.Fatalf("dial websocket: %v", errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Errorf("websocket close error = %v", errClose)
				}
			}()
			select {
			case <-connected:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for relay connection")
			}

			type captured struct {
				url  string
				body string
			}
			gotCh := make(chan captured, 1)
			clientDone := make(chan error, 1)
			const upstreamBody = `{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`
			go func() {
				var msg wsrelay.Message
				if errRead := conn.ReadJSON(&msg); errRead != nil {
					clientDone <- fmt.Errorf("read relay request: %w", errRead)
					return
				}
				url, _ := msg.Payload["url"].(string)
				body, _ := msg.Payload["body"].(string)
				gotCh <- captured{url: url, body: body}
				response := wsrelay.Message{
					ID:   msg.ID,
					Type: wsrelay.MessageTypeHTTPResp,
					Payload: map[string]any{
						"status":  float64(http.StatusOK),
						"headers": map[string]any{"Content-Type": "application/json"},
						"body":    upstreamBody,
					},
				}
				if errWrite := conn.WriteJSON(response); errWrite != nil {
					clientDone <- fmt.Errorf("write relay response: %w", errWrite)
					return
				}
				clientDone <- nil
			}()

			exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
			resp, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
				Model:    "gemini-embedding-001",
				Payload:  []byte(tt.payload),
				Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: tt.action},
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Alt: "sse"})
			if errExecute != nil {
				t.Fatalf("Execute() error = %v", errExecute)
			}
			if errClient := <-clientDone; errClient != nil {
				t.Fatal(errClient)
			}
			if string(resp.Payload) != upstreamBody {
				t.Fatalf("response payload = %s, want upstream body unchanged", resp.Payload)
			}

			got := <-gotCh
			if !strings.HasSuffix(got.url, tt.wantPath) {
				t.Fatalf("relay url = %q, want suffix %q", got.url, tt.wantPath)
			}
			if strings.Contains(got.url, "alt=") {
				t.Fatalf("embedding relay url must not carry alt: %q", got.url)
			}
			for _, field := range []string{"contents", "safetySettings", "tools", "generationConfig"} {
				if ojson.GetBytes([]byte(got.body), field).Exists() {
					t.Fatalf("relay body must not contain %q: %s", field, got.body)
				}
			}
		})
	}
}

func TestAIStudioExecutorEmbeddingMapsRelayErrorStatus(t *testing.T) {
	const authID = "aistudio-embed-error"
	connected := make(chan struct{})
	var connectedOnce sync.Once
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected: func(provider string) {
			if provider == authID {
				connectedOnce.Do(func() { close(connected) })
			}
		},
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	}()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("websocket close error = %v", errClose)
		}
	}()
	select {
	case <-connected:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay connection")
	}

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errRead := conn.ReadJSON(&msg); errRead != nil {
			clientDone <- fmt.Errorf("read relay request: %w", errRead)
			return
		}
		if errWrite := conn.WriteJSON(wsrelay.Message{
			ID:   msg.ID,
			Type: wsrelay.MessageTypeHTTPResp,
			Payload: map[string]any{
				"status":  float64(http.StatusTooManyRequests),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    `{"error":{"message":"quota"}}`,
			},
		}); errWrite != nil {
			clientDone <- fmt.Errorf("write relay response: %w", errWrite)
			return
		}
		clientDone <- nil
	}()

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	_, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
		Model:    "gemini-embedding-001",
		Payload:  []byte(`{"content":{"parts":[{"text":"hi"}]}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiEmbedContentAction},
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want relay status error")
	}
	var status interface{ StatusCode() int }
	if !errors.As(errExecute, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error = %v, want status %d", errExecute, http.StatusTooManyRequests)
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

// newAIStudioDecisionsRelay wires a relay client that answers one request per case.
func newAIStudioDecisionsRelay(t *testing.T, authID string, status int, responseBody string) (*wsrelay.Manager, *httptest.Server, *websocket.Conn) {
	t.Helper()
	connected := make(chan struct{})
	var connectedOnce sync.Once
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected: func(provider string) {
			if provider == authID {
				connectedOnce.Do(func() { close(connected) })
			}
		},
	})
	server := httptest.NewServer(relay.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	})

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	t.Cleanup(func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("websocket close error = %v", errClose)
		}
	})
	select {
	case <-connected:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay connection")
	}
	return relay, server, conn
}

func TestAIStudioExecutorDecisionsStaysNativeOverRelay(t *testing.T) {
	const authID = "aistudio-decisions"
	const upstreamBody = `{"answers":{"q":{"type":"noul","noul":0.9,"confidence":0.9}},"usage":{"total_input_tokens":2,"total_output_tokens":0,"total_tokens":2}}`
	relay, _, conn := newAIStudioDecisionsRelay(t, authID, http.StatusOK, upstreamBody)

	type captured struct{ url, body string }
	gotCh := make(chan captured, 1)
	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errRead := conn.ReadJSON(&msg); errRead != nil {
			clientDone <- fmt.Errorf("read relay request: %w", errRead)
			return
		}
		url, _ := msg.Payload["url"].(string)
		body, _ := msg.Payload["body"].(string)
		gotCh <- captured{url: url, body: body}
		if errWrite := conn.WriteJSON(wsrelay.Message{
			ID:   msg.ID,
			Type: wsrelay.MessageTypeHTTPResp,
			Payload: map[string]any{
				"status":  float64(http.StatusOK),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    upstreamBody,
			},
		}); errWrite != nil {
			clientDone <- fmt.Errorf("write relay response: %w", errWrite)
			return
		}
		clientDone <- nil
	}()

	plugin := &captureAIStudioUsagePlugin{records: make(chan usage.Record, 16)}
	usage.RegisterPlugin(plugin)
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	resp, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Alt: "sse"})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
	if string(resp.Payload) != upstreamBody {
		t.Fatalf("response payload = %s, want upstream body unchanged", resp.Payload)
	}

	got := <-gotCh
	if !strings.HasSuffix(got.url, "/v1beta/decisions") {
		t.Fatalf("relay url = %q, want model-less /v1beta/decisions suffix", got.url)
	}
	if strings.Contains(got.url, "/models/") {
		t.Fatalf("relay url must not contain a models segment: %q", got.url)
	}
	if strings.Contains(got.url, "alt=") {
		t.Fatalf("relay url must not carry alt: %q", got.url)
	}
	if gotField := ojson.GetBytes([]byte(got.body), "model").String(); gotField != "gemini-decision-1" {
		t.Fatalf("relay body model = %q, want bare gemini-decision-1", gotField)
	}
	for _, field := range []string{"contents", "safetySettings", "tools", "generationConfig"} {
		if ojson.GetBytes([]byte(got.body), field).Exists() {
			t.Fatalf("relay body must not contain %q: %s", field, got.body)
		}
	}

	record := waitForAIStudioUsageRecord(t, plugin.records, "gemini-decision-1")
	if record.Detail.InputTokens != 2 {
		t.Fatalf("input tokens = %d, want 2", record.Detail.InputTokens)
	}
	if record.Detail.OutputTokens != 0 {
		t.Fatalf("output tokens = %d, want 0", record.Detail.OutputTokens)
	}
}

func TestAIStudioExecutorDecisionsMapsRelayErrorStatus(t *testing.T) {
	const authID = "aistudio-decisions-error"
	relay, _, conn := newAIStudioDecisionsRelay(t, authID, http.StatusTooManyRequests, `{"error":{"message":"quota"}}`)

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errRead := conn.ReadJSON(&msg); errRead != nil {
			clientDone <- fmt.Errorf("read relay request: %w", errRead)
			return
		}
		if errWrite := conn.WriteJSON(wsrelay.Message{
			ID:   msg.ID,
			Type: wsrelay.MessageTypeHTTPResp,
			Payload: map[string]any{
				"status":  float64(http.StatusTooManyRequests),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    `{"error":{"message":"quota"}}`,
			},
		}); errWrite != nil {
			clientDone <- fmt.Errorf("write relay response: %w", errWrite)
			return
		}
		clientDone <- nil
	}()

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	_, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want relay status error")
	}
	var status interface{ StatusCode() int }
	if !errors.As(errExecute, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("error = %v, want status %d", errExecute, http.StatusTooManyRequests)
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func TestAIStudioExecutorDecisionsRejectsInvalidPayloadWithoutRelay(t *testing.T) {
	const authID = "aistudio-decisions-invalid"
	relay := wsrelay.NewManager(wsrelay.Options{ProviderFactory: func(*http.Request) (string, error) { return authID, nil }})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	}()

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	for _, payload := range []string{`[]`, `{"input":"hi"}`, `{"input":"hi","questions":{},"stream":true}`} {
		_, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
			Model:    "gemini-decision-1",
			Payload:  []byte(payload),
			Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if errExecute == nil {
			t.Fatalf("payload %s: Execute() error = nil, want client error", payload)
		}
		var status interface{ StatusCode() int }
		if !errors.As(errExecute, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Fatalf("payload %s: error = %v, want status %d", payload, errExecute, http.StatusBadRequest)
		}
	}
}

// TestAIStudioExecutorDecisionsRelayRecordsTTFT guards the native relay path against
// publishing a zero TTFT: the chat path starts timing before the relay call and marks
// the first response byte, and the embedding/decisions path must do the same.
func TestAIStudioExecutorDecisionsRelayRecordsTTFT(t *testing.T) {
	const authID = "aistudio-decisions-ttft"
	const upstreamBody = `{"answers":{},"usage":{"total_input_tokens":3,"total_output_tokens":0,"total_tokens":3}}`
	relay, _, conn := newAIStudioDecisionsRelay(t, authID, http.StatusOK, upstreamBody)

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errRead := conn.ReadJSON(&msg); errRead != nil {
			clientDone <- fmt.Errorf("read relay request: %w", errRead)
			return
		}
		if errWrite := conn.WriteJSON(wsrelay.Message{
			ID:   msg.ID,
			Type: wsrelay.MessageTypeHTTPResp,
			Payload: map[string]any{
				"status":  float64(http.StatusOK),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    upstreamBody,
			},
		}); errWrite != nil {
			clientDone <- fmt.Errorf("write relay response: %w", errWrite)
			return
		}
		clientDone <- nil
	}()

	plugin := &captureAIStudioUsagePlugin{records: make(chan usage.Record, 16)}
	usage.RegisterPlugin(plugin)
	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	if _, errExecute := exec.Execute(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}, cliproxyexecutor.Request{
		Model:    "gemini-decision-1",
		Payload:  []byte(`{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`),
		Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: helps.GeminiDecisionsAction},
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini}); errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
	record := waitForAIStudioUsageRecord(t, plugin.records, "gemini-decision-1")
	if record.TTFT <= 0 {
		t.Fatalf("TTFT = %v, want a recorded first-byte latency", record.TTFT)
	}
}

func TestAIStudioExecutorClaudeMalformedFunctionCallMarksPairedTerminalError(t *testing.T) {
	malformedBody := `{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`
	authID := "aistudio-paired-terminal-error"
	connected := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected:     func(string) { close(connected) },
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	}()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	<-connected

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
			clientDone <- errReadJSON
			return
		}
		for _, response := range []wsrelay.Message{
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}},
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"planning"}]}}],"modelVersion":"gemini-4-argon"}` + "\n\n"}},
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + malformedBody + "\n\n"}},
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd},
		} {
			if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
				clientDone <- errWriteJSON
				return
			}
		}
		clientDone <- nil
	}()

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio", Status: cliproxyauth.StatusActive}
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         true,
	}

	streamRes, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	var sawPairedErrorPayload bool
	var pairedErr error
	for chunk := range streamRes.Chunks {
		if strings.Contains(string(chunk.Payload), "event: error") {
			if !chunk.PairedTerminalError {
				t.Fatalf("translated Claude error chunk missing PairedTerminalError: %q", string(chunk.Payload))
			}
			sawPairedErrorPayload = true
		} else if chunk.PairedTerminalError {
			t.Fatalf("non-error payload chunk unexpectedly set PairedTerminalError: %q", string(chunk.Payload))
		}
		if chunk.Err != nil {
			pairedErr = chunk.Err
		}
	}
	if !sawPairedErrorPayload {
		t.Fatal("expected translated Claude event: error chunk")
	}
	if pairedErr == nil {
		t.Fatal("expected paired terminal StreamChunk.Err after translated Claude error chunk")
	}
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func TestAIStudioExecutorClaudeMalformedFunctionCallCancelStreamEndFlushesPendingUsage(t *testing.T) {
	malformedWithGrounding := `{"candidates":[{"content":{"role":"model","parts":[]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}]},"finishReason":"MALFORMED_FUNCTION_CALL"}],"modelVersion":"gemini-4-argon"}`
	trailingUsageNoBlankLine := `data: {"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":10,"thoughtsTokenCount":313,"totalTokenCount":443},"modelVersion":"gemini-4-argon"}`

	authID := "aistudio-cancel-pending-usage"
	connected := make(chan struct{})
	canceled := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected:     func(string) { close(connected) },
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Error(errStop)
		}
	}()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	<-connected

	clientDone := make(chan error, 1)
	go func() {
		var msg wsrelay.Message
		if errReadJSON := conn.ReadJSON(&msg); errReadJSON != nil {
			clientDone <- errReadJSON
			return
		}
		for _, response := range []wsrelay.Message{
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": 200}},
			// Pack the trailing usage line (without a terminating SSE blank line) in the
			// same chunk so RelaySSEBuffer deterministically retains it while the first
			// frame emits event: error and triggers downstream cancellation.
			{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": "data: " + malformedWithGrounding + "\n\n" + trailingUsageNoBlankLine}},
		} {
			if errWriteJSON := conn.WriteJSON(response); errWriteJSON != nil {
				clientDone <- errWriteJSON
				return
			}
		}
		<-canceled
		if errWriteJSON := conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd}); errWriteJSON != nil {
			clientDone <- errWriteJSON
			return
		}
		clientDone <- nil
	}()

	capture := &malformedFunctionCallUsageCapture{authID: authID, records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio", Status: cliproxyauth.StatusActive}
	resultHook := &malformedFunctionCallResultHook{authID: auth.ID, results: make(chan cliproxyauth.Result, 1)}
	manager := cliproxyauth.NewManager(nil, nil, resultHook)
	manager.RegisterExecutor(exec)
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gemini-4-argon"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-argon",
		Payload: []byte(`{"model":"gemini-4-argon","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         true,
	}

	streamRes, errStream := manager.ExecuteStream(ctx, []string{"aistudio"}, req, opts)
	if errStream != nil {
		t.Fatalf("manager.ExecuteStream() error = %v", errStream)
	}
	var cancelOnce sync.Once
	for chunk := range streamRes.Chunks {
		if strings.Contains(string(chunk.Payload), "event: error") {
			cancelOnce.Do(func() {
				cancel()
				close(canceled)
			})
		}
	}
	assertMalformedFunctionCallFailedUsage(t, capture.records)
	assertMalformedFunctionCallConductorResultUncooled(t, manager, auth.ID, "gemini-4-argon", resultHook.results)
	if errClient := <-clientDone; errClient != nil {
		t.Fatal(errClient)
	}
}

func runAIStudioRelayFailureUsageCase(t *testing.T, model, body, end string, startStatus int, stream bool) (error, usage.Record) {
	t.Helper()
	return runAIStudioRelayUsageCase(t, model, body, end, startStatus, stream, cliproxyexecutor.Request{
		Model:   model,
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
}

func runAIStudioRelayUsageCase(t *testing.T, model, body, end string, startStatus int, stream bool, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (error, usage.Record) {
	t.Helper()

	if startStatus == 0 {
		startStatus = http.StatusCreated
	}
	authID := strings.ToLower("aistudio-relay-" + t.Name())
	connected := make(chan struct{})
	var connectedOnce sync.Once
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected: func(provider string) {
			if provider == authID {
				connectedOnce.Do(func() { close(connected) })
			}
		},
	})
	server := httptest.NewServer(relay.Handler())
	defer server.Close()
	defer func() {
		if errStop := relay.Stop(context.Background()); errStop != nil {
			t.Errorf("relay stop error = %v", errStop)
		}
	}()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + relay.Path()
	conn, _, errDial := websocket.DefaultDialer.Dial(wsURL, nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	var closeOnce sync.Once
	closeClientConn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	defer closeClientConn()

	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for relay connection")
	}

	cut := len(body) / 2
	if idx := strings.Index(body, `"usageMetadata"`); idx > 0 {
		cut = idx
	}
	ctx, cancel := context.WithTimeout(cliproxyexecutor.WithUpstreamAttemptTracker(context.Background()), 5*time.Second)
	defer cancel()

	chunksDispatched := make(chan struct{})
	var dispatchedOnce sync.Once
	signalDispatched := func() { dispatchedOnce.Do(func() { close(chunksDispatched) }) }
	clientDone := make(chan error, 1)
	go func() {
		var clientErr error
		defer func() {
			signalDispatched()
			if clientErr != nil {
				closeClientConn()
				cancel()
			}
			clientDone <- clientErr
		}()
		deadline := time.Now().Add(5 * time.Second)
		if errDeadline := conn.SetReadDeadline(deadline); errDeadline != nil {
			clientErr = errDeadline
			return
		}
		if errDeadline := conn.SetWriteDeadline(deadline); errDeadline != nil {
			clientErr = errDeadline
			return
		}
		var msg wsrelay.Message
		if errRead := conn.ReadJSON(&msg); errRead != nil {
			clientErr = fmt.Errorf("read relay request: %w", errRead)
			return
		}
		write := func(messageType string, payload map[string]any) error {
			return conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: messageType, Payload: payload})
		}
		if errWrite := write(wsrelay.MessageTypeStreamStart, map[string]any{
			"status":  float64(startStatus),
			"headers": map[string]any{"Content-Type": "application/json"},
		}); errWrite != nil {
			clientErr = errWrite
			return
		}
		if cut > 0 {
			if errWrite := write(wsrelay.MessageTypeStreamChunk, map[string]any{"data": body[:cut]}); errWrite != nil {
				clientErr = errWrite
				return
			}
		}
		if cut < len(body) {
			if errWrite := write(wsrelay.MessageTypeStreamChunk, map[string]any{"data": body[cut:]}); errWrite != nil {
				clientErr = errWrite
				return
			}
		}
		switch end {
		case "error":
			clientErr = write(wsrelay.MessageTypeError, map[string]any{
				"error":  "relay lost the upstream connection",
				"status": float64(http.StatusBadGateway),
			})
		case "stream_end":
			clientErr = write(wsrelay.MessageTypeStreamEnd, map[string]any{})
		case "http_resp_error":
			clientErr = write(wsrelay.MessageTypeHTTPResp, map[string]any{
				"status":  float64(http.StatusBadGateway),
				"headers": map[string]any{"Content-Type": "application/json"},
				"body":    `{"error":{"message":"upstream failed"}}`,
			})
		case "close":
			closeOnce.Do(func() {
				clientErr = conn.UnderlyingConn().Close()
			})
		case "cancel":
			// Ping/pong guarantees chunks are dispatched to the server session before cancel.
			if errPing := conn.WriteJSON(wsrelay.Message{ID: "sync-ping", Type: wsrelay.MessageTypePing}); errPing != nil {
				clientErr = errPing
				return
			}
			var pong wsrelay.Message
			if errPong := conn.ReadJSON(&pong); errPong != nil {
				clientErr = errPong
				return
			}
			signalDispatched()
		default:
			clientErr = fmt.Errorf("unexpected end mode %q", end)
		}
	}()

	var cancelWG sync.WaitGroup
	if end == "cancel" {
		cancelWG.Add(1)
		go func() {
			defer cancelWG.Done()
			select {
			case <-chunksDispatched:
				cancel()
			case <-t.Context().Done():
			}
		}()
	}

	plugin := &captureAIStudioUsagePlugin{records: make(chan usage.Record, 16)}
	usage.RegisterNamedPlugin(t.Name(), plugin)
	t.Cleanup(func() {
		usage.RegisterNamedPlugin(t.Name(), malformedFunctionCallUsageNoop{})
	})

	exec := NewAIStudioExecutor(&config.Config{}, "aistudio", relay)
	auth := &cliproxyauth.Auth{ID: authID, Provider: "aistudio"}

	var errExecute error
	if stream {
		result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			errExecute = errStream
		} else {
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					errExecute = chunk.Err
				}
			}
		}
	} else {
		_, errExecute = exec.Execute(ctx, auth, req, opts)
	}
	select {
	case errClient := <-clientDone:
		cancelWG.Wait()
		if errClient != nil {
			t.Fatal(errClient)
		}
	case <-time.After(5 * time.Second):
		closeClientConn()
		cancelWG.Wait()
		t.Fatal("timed out waiting for relay client goroutine")
	}
	record := waitForAIStudioUsageRecord(t, plugin.records, model)
	action := "generateContent"
	if stream {
		action = "streamGenerateContent"
	}
	expectedEndpoint := "POST /v1beta/models/" + model + ":" + action
	if nativeAction := helps.GeminiNativeAction(req); nativeAction != "" {
		if nativeAction == helps.GeminiDecisionsAction {
			expectedEndpoint = "POST /v1beta/decisions"
		} else {
			expectedEndpoint = "POST /v1beta/models/" + model + ":" + nativeAction
		}
	}
	if record.UpstreamOrigin != "https://generativelanguage.googleapis.com" || record.UpstreamEndpoint != expectedEndpoint || record.UpstreamTransport != "websocket_relay" {
		t.Errorf("relay destination = %+v", record.UpstreamTarget)
	}
	return errExecute, record
}

func TestAIStudioExecutorExecuteKeepsReceivedUsageWhenRelayFails(t *testing.T) {
	const fullBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10},"modelVersion":"gemini-2.5-flash-001"}`
	const truncatedBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"`

	tests := []struct {
		name            string
		body            string
		end             string
		wantErr         bool
		wantStatusCode  int
		wantErrContains string
		wantInput       int64
		wantOutput      int64
		wantTotal       int64
		wantRespModel   string
	}{
		{
			name:          "relay sends stream_end",
			body:          fullBody,
			end:           "stream_end",
			wantErr:       false,
			wantInput:     7,
			wantOutput:    3,
			wantTotal:     10,
			wantRespModel: "gemini-2.5-flash-001",
		},
		{
			name:          "relay sends error after the body",
			body:          fullBody,
			end:           "error",
			wantErr:       true,
			wantInput:     7,
			wantOutput:    3,
			wantTotal:     10,
			wantRespModel: "gemini-2.5-flash-001",
		},
		{
			name:          "relay socket closes after the body",
			body:          fullBody,
			end:           "close",
			wantErr:       true,
			wantInput:     7,
			wantOutput:    3,
			wantTotal:     10,
			wantRespModel: "gemini-2.5-flash-001",
		},
		{
			name:            "relay sends non-2xx http_resp after the body",
			body:            fullBody,
			end:             "http_resp_error",
			wantErr:         true,
			wantStatusCode:  http.StatusBadGateway,
			wantErrContains: "upstream failed",
			wantInput:       7,
			wantOutput:      3,
			wantTotal:       10,
			wantRespModel:   "gemini-2.5-flash-001",
		},
		{
			name:          "context canceled after the body",
			body:          fullBody,
			end:           "cancel",
			wantErr:       true,
			wantInput:     7,
			wantOutput:    3,
			wantTotal:     10,
			wantRespModel: "gemini-2.5-flash-001",
		},
		{
			name:       "relay sends error after truncated json",
			body:       truncatedBody,
			end:        "error",
			wantErr:    true,
			wantInput:  0,
			wantOutput: 0,
			wantTotal:  0,
		},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := fmt.Sprintf("gemini-2.5-flash-relay-nonstream-%d", index)
			errExecute, record := runAIStudioRelayFailureUsageCase(t, model, tc.body, tc.end, http.StatusCreated, false)
			if (errExecute != nil) != tc.wantErr || record.Failed != tc.wantErr {
				t.Fatalf("want failed = %v, got error = %v and usage record failed = %v", tc.wantErr, errExecute, record.Failed)
			}
			if tc.wantStatusCode > 0 {
				status, okStatus := errExecute.(interface{ StatusCode() int })
				if !okStatus || status.StatusCode() != tc.wantStatusCode {
					t.Fatalf("error = %T %v, want status code %d", errExecute, errExecute, tc.wantStatusCode)
				}
			}
			if tc.wantErrContains != "" && (errExecute == nil || !strings.Contains(errExecute.Error(), tc.wantErrContains)) {
				t.Fatalf("error = %v, want substring %q", errExecute, tc.wantErrContains)
			}
			detail := record.Detail
			if detail.InputTokens != tc.wantInput || detail.OutputTokens != tc.wantOutput || detail.TotalTokens != tc.wantTotal {
				t.Fatalf("usage published = %d/%d/%d, want %d/%d/%d",
					detail.InputTokens, detail.OutputTokens, detail.TotalTokens,
					tc.wantInput, tc.wantOutput, tc.wantTotal)
			}
			if tc.wantRespModel != "" && record.ResponseModel != tc.wantRespModel {
				t.Fatalf("response model = %q, want %q", record.ResponseModel, tc.wantRespModel)
			}
		})
	}
}

func TestAIStudioExecutorExecuteStreamKeepsReceivedUsageWhenRelayFails(t *testing.T) {
	const jsonPayload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10},"modelVersion":"gemini-2.5-flash-001"}`

	tests := []struct {
		name           string
		body           string
		end            string
		startStatus    int
		wantErr        bool
		wantStatusCode int
	}{
		{
			name:        "relay sends error after sse frame",
			body:        "data: " + jsonPayload + "\n\n",
			end:         "error",
			startStatus: http.StatusCreated,
			wantErr:     true,
		},
		{
			name:        "relay socket closes after sse frame",
			body:        "data: " + jsonPayload + "\n\n",
			end:         "close",
			startStatus: http.StatusCreated,
			wantErr:     true,
		},
		{
			name:        "relay sends error before trailing blank line",
			body:        "data: " + jsonPayload + "\n",
			end:         "error",
			startStatus: http.StatusCreated,
			wantErr:     true,
		},
		{
			name:           "relay sends non-2xx http_resp after sse frame",
			body:           "data: " + jsonPayload + "\n\n",
			end:            "http_resp_error",
			startStatus:    http.StatusCreated,
			wantErr:        true,
			wantStatusCode: http.StatusBadGateway,
		},
		{
			name:           "non-2xx stream_start with sse usage chunks before error",
			body:           "data: " + jsonPayload + "\n\n",
			end:            "error",
			startStatus:    http.StatusBadGateway,
			wantErr:        true,
			wantStatusCode: http.StatusBadGateway,
		},
		{
			name:           "non-2xx stream_start with raw json usage chunks before socket close",
			body:           jsonPayload,
			end:            "close",
			startStatus:    http.StatusBadGateway,
			wantErr:        true,
			wantStatusCode: http.StatusBadGateway,
		},
		{
			name:        "context canceled with buffered sse frame missing blank line",
			body:        "data: " + jsonPayload + "\n",
			end:         "cancel",
			startStatus: http.StatusCreated,
			wantErr:     false,
		},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := fmt.Sprintf("gemini-2.5-flash-relay-stream-%d", index)
			errExecute, record := runAIStudioRelayFailureUsageCase(t, model, tc.body, tc.end, tc.startStatus, true)
			if tc.wantErr && errExecute == nil {
				t.Fatalf("want stream error, got nil (usage record failed = %v)", record.Failed)
			}
			if !record.Failed {
				t.Fatalf("want failed usage record, got failed = false (err = %v)", errExecute)
			}
			if tc.wantStatusCode > 0 {
				status, okStatus := errExecute.(interface{ StatusCode() int })
				if !okStatus || status.StatusCode() != tc.wantStatusCode {
					t.Fatalf("error = %T %v, want status code %d", errExecute, errExecute, tc.wantStatusCode)
				}
			}
			detail := record.Detail
			if detail.InputTokens != 7 || detail.OutputTokens != 3 || detail.TotalTokens != 10 {
				t.Fatalf("usage published = %d/%d/%d, want 7/3/10",
					detail.InputTokens, detail.OutputTokens, detail.TotalTokens)
			}
			if record.ResponseModel != "gemini-2.5-flash-001" {
				t.Fatalf("response model = %q, want %q", record.ResponseModel, "gemini-2.5-flash-001")
			}
		})
	}
}

// TestAIStudioExecutorNativeRelayKeepsReceivedUsageWhenRelayFails guards the native
// embedding/Decisions relay path against reporting an all-zero failure after the
// upstream body was already delivered in stream chunks.
func TestAIStudioExecutorNativeRelayKeepsReceivedUsageWhenRelayFails(t *testing.T) {
	tests := []struct {
		name           string
		model          string
		action         string
		reqPayload     string
		body           string
		end            string
		wantStatusCode int
		wantInput      int64
		wantOutput     int64
		wantTotal      int64
	}{
		{
			name:       "embedContent after body",
			model:      "gemini-embedding-001",
			action:     helps.GeminiEmbedContentAction,
			reqPayload: `{"content":{"parts":[{"text":"hi"}]}}`,
			body:       `{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`,
			end:        "error",
			wantInput:  2,
			wantTotal:  2,
		},
		{
			name:       "batchEmbedContents after body",
			model:      "gemini-embedding-001",
			action:     helps.GeminiBatchEmbedContentsAction,
			reqPayload: `{"requests":[{"content":{"parts":[{"text":"a"}]}}]}`,
			body:       `{"embeddings":[{"values":[0.5]}],"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}`,
			end:        "error",
			wantInput:  3,
			wantTotal:  3,
		},
		{
			name:       "decisions after body",
			model:      "gemini-decision-relay",
			action:     helps.GeminiDecisionsAction,
			reqPayload: `{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`,
			body:       `{"answers":{},"usage":{"total_input_tokens":4,"total_output_tokens":0,"total_tokens":4}}`,
			end:        "error",
			wantInput:  4,
			wantTotal:  4,
		},
		{
			name:       "embedContent socket closed after body",
			model:      "gemini-embedding-001",
			action:     helps.GeminiEmbedContentAction,
			reqPayload: `{"content":{"parts":[{"text":"hi"}]}}`,
			body:       `{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`,
			end:        "close",
			wantInput:  2,
			wantTotal:  2,
		},
		{
			name:           "embedContent terminal non-2xx http_resp after body",
			model:          "gemini-embedding-001",
			action:         helps.GeminiEmbedContentAction,
			reqPayload:     `{"content":{"parts":[{"text":"hi"}]}}`,
			body:           `{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`,
			end:            "http_resp_error",
			wantStatusCode: http.StatusBadGateway,
			wantInput:      2,
			wantTotal:      2,
		},
		{
			name:           "decisions terminal non-2xx http_resp after body",
			model:          "gemini-decision-relay",
			action:         helps.GeminiDecisionsAction,
			reqPayload:     `{"input":"hi","questions":{"q":{"type":"noul","instructions":"ok?"}}}`,
			body:           `{"answers":{},"usage":{"total_input_tokens":4,"total_output_tokens":0,"total_tokens":4}}`,
			end:            "http_resp_error",
			wantStatusCode: http.StatusBadGateway,
			wantInput:      4,
			wantTotal:      4,
		},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model := fmt.Sprintf("%s-native-%d", tc.model, index)
			errExecute, record := runAIStudioRelayUsageCase(t, model, tc.body, tc.end, http.StatusCreated, false,
				cliproxyexecutor.Request{
					Model:    model,
					Payload:  []byte(tc.reqPayload),
					Metadata: map[string]any{cliproxyexecutor.RequestActionMetadataKey: tc.action},
				},
				cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, Alt: "sse"})
			if errExecute == nil {
				t.Fatalf("want relay error, got nil (usage record failed = %v)", record.Failed)
			}
			if !record.Failed {
				t.Fatalf("want failed usage record, got failed = false (err = %v)", errExecute)
			}
			if tc.wantStatusCode > 0 {
				status, okStatus := errExecute.(interface{ StatusCode() int })
				if !okStatus || status.StatusCode() != tc.wantStatusCode {
					t.Fatalf("error = %T %v, want status code %d", errExecute, errExecute, tc.wantStatusCode)
				}
			}
			detail := record.Detail
			if detail.InputTokens != tc.wantInput || detail.OutputTokens != tc.wantOutput || detail.TotalTokens != tc.wantTotal {
				t.Fatalf("usage published = %d/%d/%d, want %d/%d/%d",
					detail.InputTokens, detail.OutputTokens, detail.TotalTokens,
					tc.wantInput, tc.wantOutput, tc.wantTotal)
			}
		})
	}
}
