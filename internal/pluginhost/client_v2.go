package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type binaryClient interface {
	UsesV2() bool
	CallV2(context.Context, *wire.Frame, func(*wire.Frame) error) error
}

func asBinary(v any) (binaryClient, bool)   { b, ok := v.(binaryClient); return b, ok && b.UsesV2() }
func usesV2(v any) bool                     { _, ok := asBinary(v); return ok }
func (a *rpcPluginAdapter) UsesV2() bool    { return a != nil && usesV2(a.client) }
func (c *guardedPluginClient) UsesV2() bool { return c != nil && c.binary }
func (c *guardedPluginClient) CallV2(ctx context.Context, f *wire.Frame, consume func(*wire.Frame) error) error {
	// Lifecycle recovery already waits for the real reconfigure call. Observe its
	// final acceptance even when the caller cancels during the native invocation.
	reconfigure := f != nil && f.Key == (wire.Key{Direction: wire.Plugin, ID: 3})
	if ctx == nil || ctx.Done() == nil || reconfigure {
		inner, err := c.acquire()
		if err != nil {
			return err
		}
		defer c.release()
		if finish := claimPluginCallFinish(ctx); finish != nil {
			defer finish()
		}
		b, ok := asBinary(inner)
		if !ok {
			return wire.ErrInvalid
		}
		if errCall := b.CallV2(ctx, f, consume); errCall != nil {
			return errCall
		}
		if reconfigure && ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	_, err := guardedCall(ctx, c, func(inner pluginClient) (struct{}, error) {
		b, ok := asBinary(inner)
		if !ok {
			return struct{}{}, wire.ErrInvalid
		}
		return struct{}{}, b.CallV2(ctx, f, consume)
	})
	return err
}

// The callback writes only to private staging storage. Cancellation never publishes a partial result.
func callBinary[T any](ctx context.Context, c binaryClient, method string, req any) (T, bool, error) {
	var zero, out T
	k, ok := wire.Lookup(wire.Plugin, method)
	if !ok {
		return zero, false, wire.ErrInvalid
	}
	f, err := encodeV2(k, wire.Request, req)
	if err != nil {
		return zero, false, err
	}
	if ctx != nil && ctx.Done() != nil {
		for i, b := range f.Segments {
			if !ownsSegment(ctx, b) {
				f.Segments[i] = bytes.Clone(b)
			}
		}
	}
	var accepted atomic.Bool
	err = c.CallV2(ctx, f, func(reply *wire.Frame) error {
		if reply.Key != k {
			return wire.ErrInvalid
		}
		if reply.Kind == wire.Failure {
			return decodeV2(reply, &out)
		}
		accepted.Store(true)
		msg, e := reply.Message()
		if e != nil {
			return e
		}
		if msg.Fields != nil {
			if e = decodeRecord(reply, msg, &out); e != nil {
				return e
			}
		}
		if msg.GetReuseBody() {
			if e = reuseBody(req, &out); e != nil {
				return e
			}
		}
		if r, isStream := any(&out).(*rpcExecutorStreamResponse); isStream {
			if msg.StreamMode == nil {
				return wire.ErrInvalid
			}
			switch *msg.StreamMode {
			case pb.StreamMode_INLINE:
			case pb.StreamMode_ASYNC:
				if len(r.Chunks) != 0 {
					return wire.ErrInvalid
				}
				r.async = true
			default:
				return wire.ErrInvalid
			}
		}
		return nil
	})
	if err != nil {
		var detail *pluginabi.Error
		if errors.As(err, &detail) {
			err = rpcStreamError("plugin call failed", detail)
		}
		return zero, accepted.Load(), err
	}
	return out, true, nil
}

// Reuse identifies exactly one complete body of this method, never a caller-provided segment index.
func reuseBody(req, dst any) error {
	var b []byte
	switch x := req.(type) {
	case pluginapi.RequestTransformRequest:
		b = x.Body
	case pluginapi.ResponseTransformRequest:
		b = x.Body
	case rpcRequestInterceptRequest:
		b = x.Body
	case rpcResponseInterceptRequest:
		b = x.Body
	case rpcStreamChunkInterceptRequest:
		b = x.Body
	case rpcThinkingApplyRequest:
		b = x.Body
	default:
		return wire.ErrInvalid
	}
	if b == nil {
		return wire.ErrInvalid
	}
	var slot *[]byte
	switch v := dst.(type) {
	case *pluginapi.PayloadResponse:
		slot = &v.Body
	case *pluginapi.RequestInterceptResponse:
		if v.Terminate || len(v.Edits)+len(v.BodyEdits) > 0 {
			return wire.ErrInvalid
		}
		slot = &v.Body
	case *pluginapi.ResponseInterceptResponse:
		slot = &v.Body
	case *pluginapi.StreamChunkInterceptResponse:
		if v.DropChunk {
			return wire.ErrInvalid
		}
		slot = &v.Body
	default:
		return wire.ErrInvalid
	}
	if *slot != nil {
		return wire.ErrInvalid
	}
	*slot = b
	return nil
}

type ownedSegmentKey struct{}

func ownsSegment(ctx context.Context, b []byte) bool {
	list, _ := ctx.Value(ownedSegmentKey{}).([][]byte)
	for _, src := range list {
		if len(b) > 0 && len(src) == len(b) && &src[0] == &b[0] {
			return true
		}
	}
	return false
}
