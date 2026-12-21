//go:build cgo || windows

package native

import (
	"fmt"
	"sync"
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

// The plugin must copy the input table during init. Only the function addresses and tokens persist.
type table struct {
	Version, Size uint32
	Features, ID  uint64
	Call          unsafe.Pointer
}
type pluginTable struct {
	table
	Shutdown unsafe.Pointer
}
type Dispatch func(*wire.Frame) (*wire.Frame, error)
type endpoint struct {
	direction uint32
	handler   Dispatch
	stop      func()
}

var endpoints sync.Map

func attach(dir uint32, h Dispatch, stop func()) table {
	id := sequence.Add(1)
	endpoints.Store(id, &endpoint{dir, h, stop})
	return table{2, uint32(unsafe.Sizeof(table{})), 0, id, callAddr()}
}
func detach(id uint64) {
	if e, ok := endpoints.LoadAndDelete(id); ok && e.(*endpoint).stop != nil {
		defer func() { _ = recover() }()
		e.(*endpoint).stop()
	}
}
func (t table) valid() bool {
	return t.Version == 2 && t.Size >= uint32(unsafe.Sizeof(t)) && t.Features>>32 == 0 && t.Call != nil && t.ID != 0
}

type Client struct {
	remote pluginTable
	local  uint64
	once   sync.Once
}

func Open(symbol unsafe.Pointer, h Dispatch) (*Client, error) {
	if symbol == nil || unsafe.Sizeof(uintptr(0)) != 8 {
		return nil, wire.ErrInvalid
	}
	host := attach(wire.Host, h, nil)
	plugin := pluginTable{}
	plugin.Size = uint32(unsafe.Sizeof(plugin))
	rc := callInit(symbol, unsafe.Pointer(&host), unsafe.Pointer(&plugin))
	if rc != 0 {
		detach(host.ID)
		return nil, fmt.Errorf("cliproxy_plugin_init_v2 returned %d", rc)
	}
	if !plugin.valid() || plugin.Size < uint32(unsafe.Sizeof(plugin)) || plugin.Shutdown == nil {
		detach(host.ID)
		if plugin.Version == 2 && plugin.Size >= uint32(unsafe.Sizeof(plugin)) && plugin.ID != 0 && plugin.Shutdown != nil {
			stopRemote(plugin.Shutdown, plugin.ID)
		}
		return nil, fmt.Errorf("invalid ABI v2 function table")
	}
	return &Client{remote: plugin, local: host.ID}, nil
}
func (c *Client) Close() {
	c.once.Do(func() { detach(c.local); stopRemote(c.remote.Shutdown, c.remote.ID) })
}
func (c *Client) Call(f *wire.Frame, consume func(*wire.Frame) error) error {
	if _, ok := endpoints.Load(c.local); !ok {
		return wire.ErrExpired
	}
	return c.remote.invoke(f, consume)
}
func (t table) invoke(f *wire.Frame, consume func(*wire.Frame) error) error {
	if f == nil || !f.Key.Valid() || f.Kind != wire.Request {
		return wire.ErrInvalid
	}
	ticket := Begin(f.Key, consume)
	rc := withFrame(f, func(raw unsafe.Pointer) int32 { return callRemote(t.Call, t.ID, f.Key.ID, raw, ticket) })
	return Finish(ticket, rc)
}
func withFrame(f *wire.Frame, fn func(unsafe.Pointer) int32) int32 {
	l, e := Pin(f)
	if e != nil {
		return 1
	}
	defer l.Close()
	sz := unsafe.Sizeof(rawFrame{})
	n := len(f.Segments)
	mem := alloc(sz + uintptr(n)*unsafe.Sizeof(rawView{}))
	if mem == nil {
		return 1
	}
	defer free(mem)
	r := (*rawFrame)(mem)
	r.size = uint32(sz)
	r.kind = f.Kind
	r.meta = viewOf(f.Meta)
	r.count = uint32(n)
	if n != 0 {
		r.segments = (*rawView)(unsafe.Add(mem, sz))
		ds := unsafe.Slice(r.segments, n)
		for i, b := range f.Segments {
			ds[i] = viewOf(b)
		}
	}
	defer clear(unsafe.Slice((*byte)(mem), int(sz)+n*int(unsafe.Sizeof(rawView{}))))
	return fn(mem)
}
func dispatch(id uint64, method uint32, input, reply unsafe.Pointer, ticket uint64) (rc int32) {
	defer func() {
		if recover() != nil {
			rc = 1
		}
	}()
	e, ok := endpoints.Load(id)
	if !ok || reply == nil {
		return 1
	}
	ep := e.(*endpoint)
	k := wire.Key{Direction: ep.direction, ID: method}
	if !k.Valid() || ep.handler == nil {
		return 1
	}
	f, err := readFrame(input)
	if err != nil || f.Kind != wire.Request {
		return 1
	}
	defer f.Expire()
	f.Key = k
	f.Synchronous = onCallStack()
	result, err := ep.handler(f)
	if err != nil {
		result, err = wire.Encode(k, wire.Failure, err)
		if err != nil {
			return 1
		}
	}
	if result == nil {
		if k.Void() {
			return 0
		}
		return 1
	}
	return withFrame(result, func(p unsafe.Pointer) int32 { return respond(reply, ticket, p) })
}
func Init(host, plugin unsafe.Pointer, handler wire.Handler, shutdown func()) int32 {
	if unsafe.Sizeof(uintptr(0)) != 8 || host == nil || plugin == nil || handler == nil || (*table)(host).Size < uint32(unsafe.Sizeof(table{})) || (*table)(plugin).Size < uint32(unsafe.Sizeof(pluginTable{})) {
		return 1
	}
	remote := *(*table)(host)
	if !remote.valid() {
		return 1
	}
	t := attach(wire.Plugin, func(f *wire.Frame) (*wire.Frame, error) { return wire.Handle(f, remote.invoke, handler) }, shutdown)
	t.Size = uint32(unsafe.Sizeof(pluginTable{}))
	*(*pluginTable)(plugin) = pluginTable{t, stopAddr()}
	return 0
}
