package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV2RegistrationAndStreamMode(t *testing.T) {
	for _, mode := range []pb.StreamMode{pb.StreamMode_INLINE, pb.StreamMode_ASYNC, 0, 3} {
		c := testBinaryClient{func(f *wire.Frame, fn func(*wire.Frame) error) error {
			msg := new(pb.Message)
			if mode != 0 {
				msg.StreamMode = &mode
			}
			reply, err := wire.EncodeMessage(f.Key, wire.Success, rpcExecutorStreamResponse{}, msg)
			if err != nil {
				return err
			}
			return fn(reply)
		}}
		out, _, err := callBinary[rpcExecutorStreamResponse](context.Background(), c, pluginabi.MethodExecutorExecuteStream, rpcExecutorRequest{})
		if (err == nil) != (mode == 1 || mode == 2) || out.async != (mode == pb.StreamMode_ASYNC) {
			t.Fatal(mode, out, err)
		}
	}
}
func TestV2FailureMetadata(t *testing.T) {
	k, _ := wire.Lookup(wire.Plugin, pluginabi.MethodExecutorExecute)
	f, err := wire.Encode(k, wire.Failure, &pluginabi.Error{Code: "busy", HTTPStatus: 429, Message: "busy", CredentialScoped: true, RetryAfterSeconds: 3})
	if err != nil {
		t.Fatal(err)
	}
	e, ok := decodeV2(f, &pluginapi.ExecutorResponse{}).(rpcError)
	if !ok || !e.IsCredentialScoped() || e.StatusCode() != 429 || e.RetryAfter() == nil {
		t.Fatal(e)
	}
}
