package test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type sdkGeminiCompactionTransport func(*http.Request) (*http.Response, error)

func (f sdkGeminiCompactionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeminiCompactionThroughSDK(t *testing.T) {
	const model = "gemini-3.8-flash"
	const authID = "sdk-gemini-compaction"
	registry.GetGlobalRegistry().RegisterClient(authID, "gemini", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	newManager := func() *cliproxyauth.Manager {
		t.Helper()
		manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(&config.Config{}))
		if _, errRegister := manager.Register(context.Background(), &cliproxyauth.Auth{ID: authID, Provider: "gemini", Status: cliproxyauth.StatusActive, Attributes: map[string]string{"base_url": "https://gemini.example", "api_key": "sdk-fixture-key"}}); errRegister != nil {
			t.Fatal(errRegister)
		}
		return manager
	}
	var calls int
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(sdkGeminiCompactionTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		if r.URL.Path != "/v1beta/models/gemini-3.8-flash:generateContent" || r.Header.Get("x-goog-api-key") != "sdk-fixture-key" {
			t.Error("SDK routing lost the selected Gemini credential")
		}
		if calls == 1 && bytes.Contains(body, []byte("compaction_trigger")) {
			t.Error("trigger leaked into native request")
		}
		if calls == 2 && !bytes.Contains(body, []byte("SDK marker COBALT-731")) {
			t.Error("fresh manager did not replay capsule summary")
		}
		if bytes.Contains(body, []byte("cpa-ag-compact-v1:")) {
			t.Error("capsule reached Gemini")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"SDK marker COBALT-731"}]},"finishReason":"STOP"}]}`)), Request: r}, nil
	})))
	request := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"gemini-3.8-flash","input":[{"role":"user","content":"Keep COBALT-731."},{"type":"compaction_trigger"}],"stream":true}`)}
	opts := cliproxyexecutor.Options{Stream: true, SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: request.Payload}
	res, errStream := newManager().ExecuteStream(ctx, []string{"gemini"}, request, opts)
	if errStream != nil {
		t.Fatal(errStream)
	}
	var capsule string
	var done int
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data: ")) {
				continue
			}
			data := bytes.TrimPrefix(line, []byte("data: "))
			if ojson.GetBytes(data, "type").String() == "response.output_item.done" {
				done++
			}
			if ojson.GetBytes(data, "type").String() == "response.completed" {
				items := ojson.GetBytes(data, "response.output").Array()
				if len(items) != 1 || items[0].Get("type").String() != "compaction" {
					t.Fatal("SDK stream did not contain one compaction output")
				}
				capsule = items[0].Raw
			}
		}
	}
	if capsule == "" || done != 1 {
		t.Fatal("SDK stream missing capsule or duplicated output item")
	}
	request.Payload = []byte(`{"model":"gemini-3.8-flash","input":[` + capsule + `,{"role":"user","content":"Continue after restarting the manager."}]}`)
	opts.Stream, opts.OriginalRequest = false, request.Payload
	continued, errExecute := newManager().Execute(ctx, []string{"gemini"}, request, opts)
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	if calls != 2 || !bytes.Contains(continued.Payload, []byte("SDK marker COBALT-731")) {
		t.Fatal("SDK continuation failed")
	}
}
