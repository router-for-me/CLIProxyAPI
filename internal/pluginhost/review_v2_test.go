package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"google.golang.org/protobuf/proto"
)

func TestV2ReviewStreamShutdown(t *testing.T) {
	for _, state := range []string{"emit", "close", "full", "reserved"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			h := New()
			old, next := &hostCallbackInstance{}, &hostCallbackInstance{}
			g := newStreamGate()
			id, ch, cleanup := h.streams.openGated(ctx, "owner", old, nil, g)
			defer cleanup()
			other := newStreamGate()
			_, _, stop := h.streams.openGated(ctx, "owner", next, nil, other)
			defer stop()
			done := make(chan error, 1)
			switch state {
			case "full":
				if err := g.Activate(); err != nil {
					t.Fatal(err)
				}
				for range streamBridgeBufferSize {
					if err := h.streams.emitForCaller(ctx, "owner", old, id, pluginapi.ExecutorStreamChunk{Payload: []byte{1}}); err != nil {
						t.Fatal(err)
					}
				}
				go func() { done <- h.streams.emitForCaller(ctx, "owner", old, id, pluginapi.ExecutorStreamChunk{}) }()
			case "emit", "close":
				k, _ := wire.Lookup(wire.Host, "host.stream."+state)
				f, err := wire.Encode(k, wire.Request, map[string]any{"stream_id": id})
				if err != nil {
					t.Fatal(err)
				}
				msg, _ := f.Message()
				wait := true
				msg.WaitForActivation = &wait
				f.Meta, _ = proto.Marshal(msg)
				go func() { _, e := h.fromV2(withHostCallbackIdentity(ctx, "owner", old), f); done <- e }()
				<-g.waiting
			}
			h.closeHostHTTPCallbackInstance("owner", old)
			h.streams.mu.Lock()
			left := h.streams.streams[id]
			h.streams.mu.Unlock()
			if left != nil || g.Activate() == nil {
				t.Fatal("closed instance retained a stream")
			}
			if state != "reserved" && <-done == nil {
				t.Fatal("operation succeeded after shutdown")
			}
			if _, ok := <-ch; ok {
				t.Fatal("unexpected delivery")
			}
			if err := other.Activate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestV2ReviewStreamAdmission(t *testing.T) {
	ctx := context.Background()
	h := New()
	gate := newStreamGate()
	id, ch, stop := h.streams.openGated(ctx, "", nil, nil, gate)
	defer stop()
	k, _ := wire.Lookup(wire.Host, "host.stream.emit")
	src := []byte("payload")
	f, err := wire.Encode(k, wire.Request, rpcStreamEmitRequest{StreamID: id, Payload: src})
	if err != nil {
		t.Fatal(err)
	}
	check := func(code string) {
		_, e := h.fromV2(ctx, f)
		var d *pluginabi.Error
		if !errors.As(e, &d) || d.Code != code {
			t.Errorf("expected %s, got %v", code, e)
		}
	}
	check("stream_not_ready")
	if err = gate.Activate(); err != nil {
		t.Fatal(err)
	}
	if _, err = h.fromV2(ctx, f); err != nil {
		t.Fatal(err)
	}
	clear(src)
	if string((<-ch).Payload) != "payload" {
		t.Fatal("borrow escaped")
	}
	stop()
	check("stream_closed")
}
func TestV2ReviewLateReconfigure(t *testing.T) {
	for _, accept := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			release := make(chan struct{})
			c := newGuardedPluginClient(testBinaryClient{func(f *wire.Frame, consume func(*wire.Frame) error) error {
				<-release
				if !accept {
					return errors.New("rejected")
				}
				return consume(&wire.Frame{Key: f.Key, Kind: wire.Success})
			}})
			var accepted bool
			var err error
			go func() {
				_, accepted, err = callPluginLifecycleRegistration(ctx, c, "plugin.reconfigure", rpcLifecycleRequest{})
			}()
			synctest.Wait()
			cancel()
			synctest.Wait()
			close(release)
			synctest.Wait()
			c.Shutdown()
			if accepted != accept || err == nil {
				t.Fatalf("accepted=%v, want %v with cancellation; err=%v", accepted, accept, err)
			}
		})
	}
}
func TestV2ReviewMetadataPrivacy(t *testing.T) {
	type internal struct {
		Secret          []byte
		NotSerializable complex64
	}
	src := pluginapi.ExecutorRequest{Metadata: map[string]any{"local": errors.New("private-error"), "nested": []any{[]byte("private-data"), internal{Secret: []byte("private-struct")}}, "visible": []byte("ok")}}
	f, err := wire.Encode(wire.Key{Direction: wire.Plugin, ID: 24}, wire.Request, src)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(f.Meta, []byte("private")) || len(f.Segments) != 1 || string(f.Segments[0]) != "ok" {
		t.Fatal("hidden metadata crossed the native boundary")
	}
}
func TestV2ReviewHTTPProjection(t *testing.T) {
	req := pluginapi.HTTPRequest{Method: "POST", URL: "https://example.invalid", Headers: http.Header{"X-Test": {"a", "b"}}, Body: []byte{1, 0, 2}}
	for _, method := range []string{"host.http.do", "host.http.do_stream"} {
		f := &wire.Frame{Key: wire.Key{Direction: wire.Plugin, ID: 24}, Kind: wire.Request}
		_, err := wire.Handle(f, func(frame *wire.Frame, _ func(*wire.Frame) error) error {
			var got rpcHostHTTPRequest
			if e := decodeV2(frame, &got); e != nil {
				t.Fatal(e)
			}
			if got.Method != req.Method || got.URL != req.URL || !reflect.DeepEqual(http.Header(got.Headers), req.Headers) || !bytes.Equal(got.Body, req.Body) {
				t.Errorf("%s: lost fields", method)
			}
			return nil
		}, func(call *wire.Call) (*wire.Result, error) { return nil, call.HostClient().Do(method, req, nil, false) })
		if err != nil {
			t.Fatal(err)
		}
	}
}
func TestV2ReviewExecutorOwnedOutput(t *testing.T) {
	a := &executorAdapter{executor: rpcProviderExecutor{rpcPluginAdapter: &rpcPluginAdapter{client: testBinaryClient{}}}}
	ctx := context.Background()
	body := []byte("owned")
	out := a.translateExecutorResponse(ctx, preparedExecutorCall{}, body, false, nil)
	if &out[0] != &body[0] {
		t.Error("response was copied twice")
	}
	in := make(chan pluginapi.ExecutorStreamChunk, 1)
	in <- pluginapi.ExecutorStreamChunk{Payload: body}
	close(in)
	if &(<-a.mapExecutorStreamChunks(ctx, in)).Payload[0] != &body[0] {
		t.Error("frame was copied twice")
	}
}

func TestV2ReviewNormalizerBorrow(t *testing.T) {
	src := []byte("source")
	c := testBinaryClient{func(f *wire.Frame, consume func(*wire.Frame) error) error {
		if len(f.Segments) != 1 || &f.Segments[0][0] != &src[0] {
			t.Error("stable input was cloned before the call")
		}
		return consume(&wire.Frame{Key: f.Key, Kind: wire.Success, Meta: []byte{16, 1}})
	}}
	a := &rpcPluginAdapter{client: c}
	h := newHostWithRecords(capabilityRecord{id: "binary", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{RequestNormalizer: a, ResponseBeforeTranslator: rpcResponseNormalizer{rpcPluginAdapter: a, method: "response.normalize_before"}, ResponseAfterTranslator: rpcResponseNormalizer{rpcPluginAdapter: a, method: "response.normalize_after"}}}})
	ctx := context.Background()
	h.NormalizeRequest(ctx, "", "", "", src, false)
	h.NormalizeResponseBefore(ctx, "", "", "", nil, nil, src, false)
	h.NormalizeResponseAfter(ctx, "", "", "", nil, nil, src, false)
}

func TestV2ReviewHTTPRoundTrip(t *testing.T) {
	body := []byte{'a', 0, 'b'}
	values := []string{"one", "two"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(data, body) || r.Method != "POST" || !reflect.DeepEqual(r.Header.Values("X-Test"), values) {
			t.Error("request changed at callback boundary")
		}
		w.WriteHeader(201)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	h := New()
	instance := &hostCallbackInstance{}
	ctx := withHostCallbackIdentity(context.Background(), "local", instance)
	defer h.closeHostHTTPCallbackInstance("local", instance)
	invoke := func(f *wire.Frame, consume func(*wire.Frame) error) error {
		out, err := h.fromV2(ctx, f)
		if err != nil || out == nil {
			return err
		}
		return consume(out)
	}
	_, err := wire.Handle(&wire.Frame{Key: wire.Key{Direction: wire.Plugin, ID: 24}, Kind: wire.Request}, invoke, func(call *wire.Call) (*wire.Result, error) {
		client := call.HostClient()
		req := pluginapi.HTTPRequest{Method: "POST", URL: server.URL, Headers: http.Header{"X-Test": values}, Body: body}
		var resp pluginapi.HTTPResponse
		if e := client.Do("host.http.do", req, &resp, false); e != nil || resp.StatusCode != 201 || !bytes.Equal(resp.Body, body) {
			t.Fatalf("http.do: %v", e)
		}
		var stream rpcHostHTTPStreamResponse
		if e := client.Do("host.http.do_stream", &req, &stream, false); e != nil || stream.StatusCode != 201 || stream.StreamID == "" {
			t.Fatalf("http.do_stream: %v", e)
		}
		var result []byte
		in := rpcHostHTTPStreamReadRequest{StreamID: stream.StreamID}
		for {
			var part rpcHostHTTPStreamReadResponse
			if e := client.Do("host.http.stream_read", in, &part, false); e != nil {
				t.Fatal(e)
			}
			result = append(result, part.Payload...)
			if part.Done {
				break
			}
		}
		if !bytes.Equal(result, body) {
			t.Fatal("stream data changed")
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
