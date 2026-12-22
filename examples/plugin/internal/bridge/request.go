// Package bridge keeps transport choices outside the example business functions.
package bridge

import (
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
)

type Request struct {
	Raw  []byte
	Call *wire.Call
}

func (r Request) Decode(dst any) error {
	if r.Call != nil {
		return r.Call.Borrow(dst)
	}
	return json.Unmarshal(r.Raw, dst)
}
func (r Request) Present() bool { return r.Call != nil || len(r.Raw) > 0 }
func (r Request) AuthBytes() []byte {
	// Store the credential itself, not the RPC request containing it.
	var input struct{ RawJSON, StorageJSON []byte }
	if r.Decode(&input) != nil {
		return nil
	}
	if input.RawJSON != nil {
		return input.RawJSON
	}
	return input.StorageJSON
}

type Handler func(string, Request) (any, error)

func Binary(handle Handler) wire.Handler {
	return func(call *wire.Call) (*wire.Result, error) {
		if call.Method() == pluginabi.MethodPluginQuiesce {
			return nil, nil
		}
		data, err := handle(call.Method(), Request{Call: call})
		if err != nil {
			return nil, err
		}
		if result, ok := data.(*wire.Result); ok {
			return result, nil
		}
		r := &wire.Result{Data: data}
		if call.Method() == pluginabi.MethodExecutorExecuteStream {
			r.Mode = pb.StreamMode_INLINE
		}
		return r, nil
	}
}

type Host struct {
	Client *wire.HostClient
	Legacy func(string, any) (json.RawMessage, error)
}

func (r Request) Host(legacy func(string, any) (json.RawMessage, error)) Host {
	if r.Call == nil {
		return Host{Legacy: legacy}
	}
	h := r.Call.HostClient()
	return Host{Client: &h}
}
func (h Host) Do(method string, in, out any) error {
	if h.Client != nil {
		return h.Client.Do(method, in, out, method == pluginabi.MethodHostStreamEmit || method == pluginabi.MethodHostStreamClose)
	}
	raw, err := h.Legacy(method, in)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
