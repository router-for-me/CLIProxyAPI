package executor

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/http2"
)

type lifetimeCodexExecutor struct {
	cliproxyauth.ProviderExecutor
	original chan weak.Pointer[byte]
}

func (e *lifetimeCodexExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.original <- weak.Make(&opts.OriginalRequest[0])
	return e.ProviderExecutor.ExecuteStream(ctx, auth, req, opts)
}

// WriteTo exposes the actual wire backing span without a readback copy.
type wireBodyProbe struct {
	weak.Pointer[byte]
	size    int
	largest int
}

func (p *wireBodyProbe) Write(b []byte) (int, error) {
	p.size += len(b)
	if len(b) > p.largest {
		p.Pointer, p.largest = weak.Make(&b[0]), len(b)
	}
	return len(b), nil
}

func TestCodexResponsesStreamReleasesRequestBuffers(t *testing.T) {
	t.Run("normalized", func(t *testing.T) { testCodexStreamLifetime(t, false, false) })
	t.Run("translated_buffered", func(t *testing.T) { testCodexStreamLifetime(t, true, false) })
	t.Run("http2", func(t *testing.T) { testCodexStreamLifetime(t, false, true) })
}

func testCodexStreamLifetime(t *testing.T, buffered, useHTTP2 bool) {
	const imageBytes = 8 << 20
	cfg := &config.Config{}
	cfg.Codex.StreamBootstrapBuffering = buffered
	if buffered {
		cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"audit.-1": "once"}}}
	}
	mgr := cliproxyauth.NewManager(nil, nil, nil)
	mgr.SetConfig(cfg)
	original := make(chan weak.Pointer[byte], 1)
	mgr.RegisterExecutor(&lifetimeCodexExecutor{NewCodexExecutor(cfg), original})
	release := make(chan struct{})
	mock := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if useHTTP2 && r.ProtoMajor != 2 {
			t.Errorf("upstream protocol = %s, want HTTP/2", r.Proto)
		}
		if n, errRead := io.Copy(io.Discard, r.Body); errRead != nil || n < imageBytes {
			t.Errorf("upstream consumed %d bytes: %v", n, errRead)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"!\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.in_progress\",\"response\":{}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[]}}\n\n")
	}))
	var transport http.RoundTripper
	if useHTTP2 {
		mock.EnableHTTP2 = true
		mock.StartTLS()
		h2 := &http2.Transport{TLSClientConfig: mock.Client().Transport.(*http.Transport).TLSClientConfig}
		defer h2.CloseIdleConnections()
		transport = h2
	} else {
		mock.Start()
		transport = mock.Client().Transport
	}
	defer mock.Close()
	auth := newCodexSignatureTestAuth(mock.URL)
	auth.ID, auth.Provider = "codex-stream-lifetime", "codex"
	if _, err := mgr.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gpt-5.4"}})
	defer reg.UnregisterClient(auth.ID)

	upstream := make(chan wireBodyProbe, 1)
	mgr.SetRoundTripperProvider(issue7749StaticRTProvider{rt: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var probe wireBodyProbe
		replay, errReplay := r.GetBody()
		if errReplay != nil {
			return nil, errReplay
		}
		_, err := io.Copy(&probe, replay)
		if errClose := replay.Close(); errClose != nil {
			return nil, errClose
		}
		if err != nil {
			return nil, err
		}
		upstream <- probe
		return transport.RoundTrip(r)
	})})
	capture := logging.NewDeferredAPICapture()
	defer capture.Close()
	h := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, mgr))
	router := gin.New()
	router.POST("/v1/responses", func(c *gin.Context) {
		c.Set(logging.DeferredAPIResponseContextKey, capture)
		h.Responses(c)
	})
	server := httptest.NewServer(router)
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	payload := makeCodexNormalizedLargeImagePayload(imageBytes)
	if buffered {
		doc := ojson.NewDoc(payload)
		if errDelete := doc.Delete("store"); errDelete != nil {
			t.Fatal(errDelete)
		}
		payload = doc.Bytes()
	}
	resp, err := server.Client().Post(server.URL+"/v1/responses", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	reader := bufio.NewReader(resp.Body)
	line, errRead := reader.ReadString('\n')
	if errRead != nil || !strings.Contains(line, "response.output_text.delta") {
		t.Fatalf("first SSE line=%q, err=%v", line, errRead)
	}
	if len(original) != 1 || len(upstream) != 1 {
		t.Fatalf("missing probe: original=%d upstream=%d", len(original), len(upstream))
	}
	raw, wire := <-original, <-upstream
	if wire.size < imageBytes || wire.largest < imageBytes || !capture.HasRequests() {
		t.Fatalf("wire bytes=%d largest=%d, captured=%v", wire.size, wire.largest, capture.HasRequests())
	}
	runtime.GC()
	runtime.GC()
	if raw.Value() != nil {
		t.Error("original request still reachable after first delta")
	}
	if wire.Value() != nil {
		t.Error("upstream request still reachable after first delta")
	}
	logged := capture.RenderAPIRequests()
	if len(logged) < imageBytes || (buffered && !bytes.Contains(logged, []byte(`"audit":["once"]`))) {
		t.Errorf("deferred log missing finalized request: %d bytes", len(logged))
	}
	unblock()
	rest, errRest := io.ReadAll(reader)
	if errRest != nil || !bytes.Contains(rest, []byte(`"model":"gpt-5.4"`)) || !bytes.Contains(rest, []byte("response.completed")) {
		t.Fatalf("remaining SSE=%s, err=%v", rest, errRest)
	}
}

func TestCodexResponsesStreamRetainsImageUsageAndModelFallback(t *testing.T) {
	capture := &codexResponseModelUsageCapture{alias: t.Name(), records: make(chan coreusage.Record, 4)}
	coreusage.RegisterNamedPlugin(t.Name(), capture)
	defer coreusage.RegisterNamedPlugin(t.Name(), codexResponseModelNoopUsagePlugin{})
	ctx := coreusage.WithRequestedModelAlias(t.Context(), t.Name())
	const events = `data: {"type":"response.created","response":{}}

data: {"type":"response.completed","response":{"output":[],"usage":{"total_tokens":3},"tool_usage":{"image_gen":{"total_tokens":7}}}}

`
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", codexAllocationTransport{stream: events})
	payload := []byte(`{"model":"gpt-5.4","input":"hi","tools":[{"type":"image_generation","model":"gpt-image-1.5","size":"1024x1024"}]}`)
	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: []byte(`{"model":"client-alias"}`)}
	res, err := NewCodexExecutor(&config.Config{}).ExecuteStream(ctx, newCodexSignatureTestAuth("https://example.invalid"), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		output.Write(chunk.Payload)
	}
	if !strings.Contains(output.String(), `"model":"client-alias"`) {
		t.Fatalf("missing original model: %s", output.String())
	}
	mainRecord, imageRecord := capture.await(t), capture.await(t)
	details := imageRecord.Detail.RequestedImageDetails
	if mainRecord.Model != "gpt-5.4" || imageRecord.Model != "gpt-image-1.5" || imageRecord.Detail.TotalTokens != 7 || details == nil || details.Size != "1024x1024" {
		t.Fatalf("main=%s image=%s usage=%+v details=%+v", mainRecord.Model, imageRecord.Model, imageRecord.Detail, details)
	}
}
