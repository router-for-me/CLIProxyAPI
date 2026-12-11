package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRPCExecuteStreamKeepsHostCallbackScopeUntilStreamCloses(t *testing.T) {
	host := New()
	client := newStreamCallbackPluginClient()
	adapter := &rpcPluginAdapter{
		id:     "stream-plugin",
		host:   host,
		client: client,
	}

	stream, errStream := adapter.ExecuteStream(context.Background(), pluginapi.ExecutorRequest{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	waitForStreamCallbackPlugin(t, client)
	if client.callbackID == "" {
		t.Fatal("host callback id is empty")
	}
	if !callbackContextExists(host, client.callbackID) {
		t.Fatal("host callback scope closed before plugin stream closed")
	}

	closeReq, errMarshal := json.Marshal(rpcStreamCloseRequest{StreamID: client.streamID})
	if errMarshal != nil {
		t.Fatalf("marshal close request: %v", errMarshal)
	}
	if _, errClose := host.callFromPlugin(withHostCallbackPluginID(context.Background(), "stream-plugin"), pluginabi.MethodHostStreamClose, closeReq); errClose != nil {
		t.Fatalf("close stream: %v", errClose)
	}
	for range stream.Chunks {
	}

	if callbackContextExists(host, client.callbackID) {
		t.Fatal("host callback scope remained open after plugin stream closed")
	}
}

func TestRPCExecuteStreamClosesHostCallbackScopeOnContextCancelWhileChunkPending(t *testing.T) {
	host := New()
	client := newStreamCallbackPluginClient()
	adapter := &rpcPluginAdapter{
		id:     "stream-plugin",
		host:   host,
		client: client,
	}
	ctx, cancel := context.WithCancel(context.Background())
	stream, errStream := adapter.ExecuteStream(ctx, pluginapi.ExecutorRequest{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	waitForStreamCallbackPlugin(t, client)

	emitReq, errMarshal := json.Marshal(rpcStreamEmitRequest{StreamID: client.streamID, Payload: []byte("pending")})
	if errMarshal != nil {
		t.Fatalf("marshal emit request: %v", errMarshal)
	}
	if _, errEmit := host.callFromPlugin(withHostCallbackPluginID(context.Background(), "stream-plugin"), pluginabi.MethodHostStreamEmit, emitReq); errEmit != nil {
		t.Fatalf("emit stream: %v", errEmit)
	}
	cancel()
	for range stream.Chunks {
	}

	if callbackContextExists(host, client.callbackID) {
		t.Fatal("host callback scope remained open after context cancel")
	}
}

func callbackContextExists(host *Host, callbackID string) bool {
	if host == nil || host.callbackContexts == nil {
		return false
	}
	host.callbackContexts.mu.RLock()
	_, exists := host.callbackContexts.contexts[callbackID]
	host.callbackContexts.mu.RUnlock()
	return exists
}

type streamCallbackPluginClient struct {
	called     chan struct{}
	streamID   string
	callbackID string
}

func newStreamCallbackPluginClient() *streamCallbackPluginClient {
	return &streamCallbackPluginClient{called: make(chan struct{})}
}

func (c *streamCallbackPluginClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	if method != pluginabi.MethodExecutorExecuteStream {
		return nil, fmt.Errorf("method = %s, want %s", method, pluginabi.MethodExecutorExecuteStream)
	}
	var req rpcExecutorRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode executor stream request: %w", errUnmarshal)
	}
	c.streamID = req.StreamID
	c.callbackID = req.HostCallbackID
	close(c.called)
	return marshalRPCResult(rpcExecutorStreamResponse{
		Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
	})
}

func (c *streamCallbackPluginClient) Shutdown() {}

func waitForStreamCallbackPlugin(t *testing.T, client *streamCallbackPluginClient) {
	t.Helper()
	select {
	case <-client.called:
	case <-time.After(time.Second):
		t.Fatal("plugin stream method was not called")
	}
}

type staticStreamClient struct {
	resp rpcExecutorStreamResponse
}

func (c *staticStreamClient) Call(_ context.Context, method string, _ []byte) ([]byte, error) {
	if method != pluginabi.MethodExecutorExecuteStream {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	return marshalRPCResult(c.resp)
}

func (c *staticStreamClient) Shutdown() {}

func TestRPCExecuteStreamPropagatesAttribution(t *testing.T) {
	wantAttr := &pluginapi.UsageAttribution{
		AuthIndex: "idx-stream-1",
		AuthType:  "oauth",
		Source:    "acct-stream@example.com",
	}

	t.Run("inline chunks", func(t *testing.T) {
		host := New()
		adapter := &rpcPluginAdapter{
			id:   "stream-attr",
			host: host,
			client: &staticStreamClient{
				resp: rpcExecutorStreamResponse{
					Headers:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Chunks:      []pluginapi.ExecutorStreamChunk{{Payload: []byte("data: ok\n\n")}},
					Attribution: wantAttr,
				},
			},
		}

		res, errStream := adapter.ExecuteStream(context.Background(), pluginapi.ExecutorRequest{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		if res.Attribution == nil || *res.Attribution != *wantAttr {
			t.Fatalf("res.Attribution = %+v, want %+v", res.Attribution, wantAttr)
		}
		for range res.Chunks {
		}
	})

	t.Run("async stream", func(t *testing.T) {
		host := New()
		adapter := &rpcPluginAdapter{
			id:   "stream-attr-async",
			host: host,
			client: &staticStreamClient{
				resp: rpcExecutorStreamResponse{
					Headers:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Attribution: wantAttr,
				},
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		res, errStream := adapter.ExecuteStream(ctx, pluginapi.ExecutorRequest{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		t.Cleanup(func() {
			cancel()
			for range res.Chunks {
			}
		})
		if res.Attribution == nil || *res.Attribution != *wantAttr {
			t.Fatalf("res.Attribution = %+v, want %+v", res.Attribution, wantAttr)
		}
	})
}

type staticExecuteClient struct {
	resp pluginapi.ExecutorResponse
}

func (c *staticExecuteClient) Call(_ context.Context, method string, _ []byte) ([]byte, error) {
	if method != pluginabi.MethodExecutorExecute {
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	return marshalRPCResult(c.resp)
}

func (c *staticExecuteClient) Shutdown() {}

func TestRPCExecutorPropagatesUsageMeasurements(t *testing.T) {
	credit := 0.01
	closeCredit := 0.02
	zero := 0.0

	t.Run("non-stream execute", func(t *testing.T) {
		host := New()
		adapter := &rpcPluginAdapter{
			id:   "workbuddy",
			host: host,
			client: &staticExecuteClient{
				resp: pluginapi.ExecutorResponse{
					Payload: []byte(`{"id":"chatcmpl-1"}`),
					UsageMeasurements: []pluginapi.UsageMeasurement{
						{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
						{Name: "zero", Value: &zero},
					},
				},
			},
		}

		res, errExec := adapter.Execute(context.Background(), pluginapi.ExecutorRequest{})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if len(res.UsageMeasurements) != 2 ||
			res.UsageMeasurements[0].Name != "workbuddy.credits" || *res.UsageMeasurements[0].Value != 0.01 ||
			res.UsageMeasurements[1].Name != "zero" || res.UsageMeasurements[1].Value == nil || *res.UsageMeasurements[1].Value != 0 {
			t.Fatalf("res.UsageMeasurements = %+v", res.UsageMeasurements)
		}
	})

	t.Run("inline stream response and chunks", func(t *testing.T) {
		host := New()
		adapter := &rpcPluginAdapter{
			id:   "workbuddy",
			host: host,
			client: &staticStreamClient{
				resp: rpcExecutorStreamResponse{
					Headers: http.Header{"Content-Type": []string{"text/event-stream"}},
					UsageMeasurements: []pluginapi.UsageMeasurement{
						{Name: "workbuddy.requests", Value: &zero, Unit: "requests"},
					},
					Chunks: []pluginapi.ExecutorStreamChunk{
						{Payload: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")},
						{
							Payload: []byte("data: {\"choices\":[],\"usage\":{\"credit\":0.01}}\n\n"),
							UsageMeasurements: []pluginapi.UsageMeasurement{
								{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
							},
						},
					},
				},
			},
		}

		res, errStream := adapter.ExecuteStream(context.Background(), pluginapi.ExecutorRequest{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		if len(res.UsageMeasurements) != 1 || res.UsageMeasurements[0].Name != "workbuddy.requests" || *res.UsageMeasurements[0].Value != 0 {
			t.Fatalf("res.UsageMeasurements = %+v", res.UsageMeasurements)
		}
		var chunks []pluginapi.ExecutorStreamChunk
		for chunk := range res.Chunks {
			chunks = append(chunks, chunk)
		}
		if len(chunks) != 2 || len(chunks[1].UsageMeasurements) != 1 || *chunks[1].UsageMeasurements[0].Value != 0.01 {
			t.Fatalf("chunks = %+v", chunks)
		}
	})

	t.Run("async stream emit and close callbacks", func(t *testing.T) {
		host := New()
		client := newStreamCallbackPluginClient()
		adapter := &rpcPluginAdapter{
			id:     "workbuddy",
			host:   host,
			client: client,
		}

		res, errStream := adapter.ExecuteStream(context.Background(), pluginapi.ExecutorRequest{Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		waitForStreamCallbackPlugin(t, client)

		emitReq, errMarshalEmit := json.Marshal(rpcStreamEmitRequest{
			StreamID: client.streamID,
			Payload:  []byte("data: {\"choices\":[],\"usage\":{\"credit\":0.01}}\n\n"),
			UsageMeasurements: []pluginapi.UsageMeasurement{
				{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
			},
		})
		if errMarshalEmit != nil {
			t.Fatalf("marshal emit: %v", errMarshalEmit)
		}
		ownerCtx := withHostCallbackPluginID(context.Background(), "workbuddy")
		if _, errEmit := host.callHostStreamEmit(ownerCtx, emitReq); errEmit != nil {
			t.Fatalf("callHostStreamEmit() error = %v", errEmit)
		}

		closeReq, errMarshalClose := json.Marshal(rpcStreamCloseRequest{
			StreamID: client.streamID,
			UsageMeasurements: []pluginapi.UsageMeasurement{
				{Name: "workbuddy.credits", Value: &closeCredit, Unit: "credits"},
			},
		})
		if errMarshalClose != nil {
			t.Fatalf("marshal close: %v", errMarshalClose)
		}
		if _, errClose := host.callHostStreamClose(ownerCtx, closeReq); errClose != nil {
			t.Fatalf("callHostStreamClose() error = %v", errClose)
		}

		var got []pluginapi.ExecutorStreamChunk
		for chunk := range res.Chunks {
			got = append(got, chunk)
		}
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
		}
		if len(got[0].UsageMeasurements) != 1 || *got[0].UsageMeasurements[0].Value != 0.01 {
			t.Fatalf("emit chunk measurements = %+v, want 0.01", got[0].UsageMeasurements)
		}
		if got[1].Err != nil || len(got[1].Payload) != 0 || len(got[1].UsageMeasurements) != 1 || *got[1].UsageMeasurements[0].Value != 0.02 {
			t.Fatalf("close chunk = %+v, want nil err, empty payload, measurements=0.02", got[1])
		}
	})
}

func TestStreamCallbacksRejectMismatchedOwnerAndUnacceptedCloseMeasurements(t *testing.T) {
	host := New()
	ownerInstance := &hostCallbackInstance{}
	otherInstance := &hostCallbackInstance{}
	client := newStreamCallbackPluginClient()
	adapter := &rpcPluginAdapter{
		id:       "workbuddy",
		instance: ownerInstance,
		host:     host,
		client:   client,
	}

	execCtx, collector := helps.WithPluginUsageMeasurementCollector(context.Background())
	res, errStream := adapter.ExecuteStream(execCtx, pluginapi.ExecutorRequest{Stream: true})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	waitForStreamCallbackPlugin(t, client)

	spoofed := 99.0
	legit := 0.01
	spoofEmitReq, errMarshalEmit := json.Marshal(rpcStreamEmitRequest{
		StreamID: client.streamID,
		Payload:  []byte("data: spoof\n\n"),
		UsageMeasurements: []pluginapi.UsageMeasurement{
			{Name: "credits", Value: &spoofed, Unit: "credits"},
		},
	})
	if errMarshalEmit != nil {
		t.Fatalf("marshal spoof emit: %v", errMarshalEmit)
	}
	spoofCloseReq, errMarshalClose := json.Marshal(rpcStreamCloseRequest{
		StreamID: client.streamID,
		UsageMeasurements: []pluginapi.UsageMeasurement{
			{Name: "credits", Value: &spoofed, Unit: "credits"},
		},
	})
	if errMarshalClose != nil {
		t.Fatalf("marshal spoof close: %v", errMarshalClose)
	}

	otherPluginCtx := withHostCallbackIdentity(context.Background(), "other-plugin", ownerInstance)
	otherInstanceCtx := withHostCallbackIdentity(context.Background(), "workbuddy", otherInstance)
	anonymousCtx := context.Background()

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "other plugin", ctx: otherPluginCtx},
		{name: "other instance", ctx: otherInstanceCtx},
		{name: "anonymous", ctx: anonymousCtx},
	} {
		if _, errEmit := host.callFromPlugin(tc.ctx, pluginabi.MethodHostStreamEmit, spoofEmitReq); errEmit == nil {
			t.Fatalf("%s emit unexpectedly succeeded", tc.name)
		}
		if _, errClose := host.callFromPlugin(tc.ctx, pluginabi.MethodHostStreamClose, spoofCloseReq); errClose == nil {
			t.Fatalf("%s close unexpectedly succeeded", tc.name)
		}
	}
	if got := collector.Snapshot(); len(got) != 0 {
		t.Fatalf("collector polluted by rejected callers: %+v", got)
	}

	// Owner stream is still open and accepts legitimate emit + close.
	ownerCtx := withHostCallbackIdentity(context.Background(), "workbuddy", ownerInstance)
	legitCloseReq, errMarshalLegit := json.Marshal(rpcStreamCloseRequest{
		StreamID: client.streamID,
		UsageMeasurements: []pluginapi.UsageMeasurement{
			{Name: "credits", Value: &legit, Unit: "credits"},
		},
	})
	if errMarshalLegit != nil {
		t.Fatalf("marshal legit close: %v", errMarshalLegit)
	}
	if _, errClose := host.callFromPlugin(ownerCtx, pluginabi.MethodHostStreamClose, legitCloseReq); errClose != nil {
		t.Fatalf("owner close error = %v", errClose)
	}
	for range res.Chunks {
	}
	got := collector.Snapshot()
	if len(got) != 1 || got[0].Name != "workbuddy:credits" || *got[0].Value != 0.01 {
		t.Fatalf("collector = %+v, want workbuddy:credits=0.01", got)
	}

	// Subsequent close with measurements on already-closed stream must fail loudly.
	if _, errSecondClose := host.callFromPlugin(ownerCtx, pluginabi.MethodHostStreamClose, legitCloseReq); errSecondClose == nil {
		t.Fatal("close with measurements on closed stream succeeded, want error")
	}
	// Idempotent close without measurements on already-closed stream remains allowed.
	emptyCloseReq, errMarshalEmpty := json.Marshal(rpcStreamCloseRequest{StreamID: client.streamID})
	if errMarshalEmpty != nil {
		t.Fatalf("marshal empty close: %v", errMarshalEmpty)
	}
	if _, errEmptyClose := host.callFromPlugin(ownerCtx, pluginabi.MethodHostStreamClose, emptyCloseReq); errEmptyClose != nil {
		t.Fatalf("idempotent empty close returned error = %v, want nil", errEmptyClose)
	}
}
