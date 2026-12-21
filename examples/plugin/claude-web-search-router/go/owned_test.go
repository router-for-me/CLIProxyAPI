package main

import (
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"testing"
)

func TestV2RouterOwnsAsyncInput(t *testing.T) {
	payload := []byte("immutable")
	k, _ := wire.Lookup(wire.Plugin, "executor.execute_stream")
	f, err := wire.Encode(k, wire.Request, rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{Payload: payload, OriginalRequest: payload}, StreamID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	var owned rpcExecutorRequest
	_, err = wire.Handle(f, nil, func(c *wire.Call) (*wire.Result, error) { var e error; owned, e = ownStreamInput(c); return nil, e })
	if err != nil {
		t.Fatal(err)
	}
	f.Expire()
	clear(payload)
	if string(owned.Payload) != "immutable" || string(owned.OriginalRequest) != "immutable" {
		t.Fatal("async input retained native memory")
	}
}
