//go:build windows || (cgo && (linux || darwin || freebsd))

package pluginhost

import (
	"context"
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
)

func (c *dynamicLibraryClient) openBinary(symbol unsafe.Pointer) (pluginClient, error) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		return nil, wire.ErrInvalid
	}
	host := c.host
	host.registerHostCallbackInstance(c.pluginID, c.instance)
	ctx := withHostCallbackIdentity(context.Background(), c.pluginID, c.instance)
	b, err := native.Open(symbol, func(f *wire.Frame) (*wire.Frame, error) { return host.fromV2(ctx, f) })
	if err != nil {
		c.closeAfterOpenFailure()
		return nil, err
	}
	c.binary = b
	return c, nil
}
func (c *dynamicLibraryClient) UsesV2() bool { return c != nil && c.binary != nil }
func (c *dynamicLibraryClient) CallV2(ctx context.Context, f *wire.Frame, consume func(*wire.Frame) error) error {
	if !c.UsesV2() {
		return wire.ErrInvalid
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return c.binary.Call(f, consume)
}
