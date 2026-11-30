package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostModelExecuteStreamDetachesFromCallbackParentCancel(t *testing.T) {
	host := New()
	ctxSeen := make(chan context.Context, 1)
	host.SetModelExecutor(&fakeHostModelExecutor{
		executeModelStream: func(ctx context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionStream, *interfaces.ErrorMessage) {
			ctxSeen <- ctx
			return handlers.ModelExecutionStream{
				StatusCode: http.StatusOK,
				Chunks:     make(chan handlers.ModelExecutionChunk),
			}, nil
		},
	})
	parentCtx, cancelParent := context.WithCancel(context.Background())
	callbackID, closeCallback := host.openCallbackContext(parentCtx)
	defer closeCallback()

	rawReq, errMarshal := json.Marshal(rpcHostModelExecutionRequest{
		HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
			EntryProtocol: "openai",
			ExitProtocol:  "openai",
			Model:         "model-1",
			Stream:        true,
			Body:          []byte(`{"stream":true}`),
		},
		HostCallbackID: callbackID,
	})
	if errMarshal != nil {
		t.Fatalf("marshal request: %v", errMarshal)
	}
	rawResp, errCall := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelExecuteStream, rawReq)
	if errCall != nil {
		t.Fatalf("callFromPlugin() error = %v", errCall)
	}
	resp, errDecode := decodeRPCEnvelope[pluginapi.HostModelStreamResponse](rawResp)
	if errDecode != nil {
		t.Fatalf("decode response: %v", errDecode)
	}
	if resp.StreamID == "" {
		t.Fatalf("stream id is empty: %#v", resp)
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-ctxSeen:
	case <-time.After(time.Second):
		t.Fatal("model executor was not called")
	}
	cancelParent()
	select {
	case <-streamCtx.Done():
		t.Fatal("stream context was canceled by callback parent context")
	default:
	}

	closeCallback()
	select {
	case <-streamCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("stream context was not canceled after callback scope closed")
	}
}

// A nested executor must observe cancellation while it is still opening
// the stream, before the plugin has a stream ID to close.
func TestHostModelExecuteStreamCancelsDuringBootstrap(t *testing.T) {
	for _, tc := range []struct {
		name       string
		closeScope bool
	}{
		{name: "parent cancellation"},
		{name: "callback scope closure", closeScope: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := New()
			started := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			otherCtx := make(chan context.Context, 1)
			host.SetModelExecutor(&fakeHostModelExecutor{
				executeModelStream: func(ctx context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionStream, *interfaces.ErrorMessage) {
					if req.Model == "unrelated" {
						otherCtx <- ctx
						return handlers.ModelExecutionStream{StatusCode: http.StatusOK, Chunks: make(chan handlers.ModelExecutionChunk)}, nil
					}
					close(started)
					select {
					case <-ctx.Done():
						return handlers.ModelExecutionStream{}, &interfaces.ErrorMessage{Error: ctx.Err()}
					case <-release:
						return handlers.ModelExecutionStream{}, &interfaces.ErrorMessage{Error: errors.New("test released blocked executor")}
					}
				},
			})
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			callbackID, closeCallback := host.openCallbackContext(parent)
			defer closeCallback()
			otherID, closeOther := host.openCallbackContext(context.Background())
			defer closeOther()
			makeRequest := func(id, model string) []byte {
				t.Helper()
				raw, errMarshal := json.Marshal(rpcHostModelExecutionRequest{
					HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
						EntryProtocol: "openai", ExitProtocol: "openai", Model: model, Stream: true,
					},
					HostCallbackID: id,
				})
				if errMarshal != nil {
					t.Fatal(errMarshal)
				}
				return raw
			}
			if _, errCall := host.callHostModelExecuteStream(context.Background(), makeRequest(otherID, "unrelated")); errCall != nil {
				t.Fatal(errCall)
			}
			unrelated := <-otherCtx
			raw := makeRequest(callbackID, "blocked")
			result := make(chan error, 1)
			go func() {
				_, errCall := host.callHostModelExecuteStream(context.Background(), raw)
				result <- errCall
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("nested executor did not start")
			}
			if tc.closeScope {
				closeCallback()
			} else {
				cancel()
			}
			select {
			case errCall := <-result:
				if !errors.Is(errCall, context.Canceled) {
					t.Fatalf("bootstrap error = %v, want context.Canceled", errCall)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("nested executor remained blocked after cancellation")
			}
			if errContext := unrelated.Err(); errContext != nil {
				t.Fatalf("unrelated stream was canceled: %v", errContext)
			}
			host.modelStreams.mu.Lock()
			inflight, streams := len(host.modelStreams.inflight), len(host.modelStreams.streams)
			host.modelStreams.mu.Unlock()
			if inflight != 0 || streams != 1 {
				t.Fatalf("inflight = %d, streams = %d; want 0 and 1", inflight, streams)
			}
		})
	}
}

func TestHostModelExecuteStreamExpiredBootstrapDoesNotDispatch(t *testing.T) {
	host := New()
	called := false
	host.SetModelExecutor(&fakeHostModelExecutor{
		executeModelStream: func(ctx context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionStream, *interfaces.ErrorMessage) {
			called = true
			return handlers.ModelExecutionStream{Chunks: make(chan handlers.ModelExecutionChunk)}, nil
		},
	})
	parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	callbackID, closeCallback := host.openCallbackContext(parent)
	defer closeCallback()
	raw, errMarshal := json.Marshal(rpcHostModelExecutionRequest{
		HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{Model: "model-1", Stream: true},
		HostCallbackID:            callbackID,
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	_, errCall := host.callHostModelExecuteStream(context.Background(), raw)
	if !errors.Is(errCall, context.DeadlineExceeded) || called {
		t.Fatalf("error = %v, dispatched = %t; want deadline exceeded without dispatch", errCall, called)
	}
}
