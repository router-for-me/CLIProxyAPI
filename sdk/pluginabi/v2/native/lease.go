// Package native manages the lifetime of borrowed frames at a native boundary.
package native

import (
	"runtime"
	"sync"
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

type Lease struct {
	frame *wire.Frame
	pins  runtime.Pinner
	once  sync.Once
}

func Pin(f *wire.Frame) (*Lease, error) {
	if f == nil || uint64(len(f.Segments)) > maxSegments {
		return nil, wire.ErrInvalid
	}
	l := &Lease{frame: f}
	pin := func(b []byte) {
		if len(b) > 0 {
			l.pins.Pin(&b[0])
		}
	}
	pin(f.Meta)
	for _, b := range f.Segments {
		pin(b)
	}
	return l, nil
}
func (l *Lease) Close() {
	l.once.Do(func() { l.pins.Unpin(); runtime.KeepAlive(l.frame); l.frame = nil })
}

const maxSegments = 1 << 20
const maxInt = uint64(^uint(0) >> 1)

type rawView struct {
	ptr    unsafe.Pointer
	length uint64
}
type rawFrame struct {
	size, kind, flags, count uint32
	meta                     rawView
	segments                 *rawView
}

func viewOf(b []byte) rawView {
	if len(b) == 0 {
		return rawView{}
	}
	return rawView{unsafe.Pointer(&b[0]), uint64(len(b))}
}
func (v rawView) bytes() ([]byte, error) {
	if v.length == 0 {
		return []byte{}, nil
	}
	if v.ptr == nil || v.length > maxInt || uintptr(v.ptr) > ^uintptr(0)-uintptr(v.length) {
		return nil, wire.ErrInvalid
	}
	return unsafe.Slice((*byte)(v.ptr), int(v.length)), nil
}
func readFrame(ptr unsafe.Pointer) (*wire.Frame, error) {
	if ptr == nil {
		return nil, wire.ErrInvalid
	}
	r := (*rawFrame)(ptr)
	if r.size < uint32(unsafe.Sizeof(rawFrame{})) || r.flags != 0 || r.count > maxSegments || r.count != 0 && r.segments == nil {
		return nil, wire.ErrInvalid
	}
	if uintptr(unsafe.Pointer(r.segments)) > ^uintptr(0)-uintptr(r.count)*unsafe.Sizeof(rawView{}) {
		return nil, wire.ErrInvalid
	}
	meta, err := r.meta.bytes()
	if err != nil {
		return nil, err
	}
	f := &wire.Frame{Kind: r.kind, Meta: meta, Segments: make([][]byte, int(r.count))}
	total := uint64(len(meta))
	for i, d := range unsafe.Slice(r.segments, int(r.count)) {
		if d.length > maxInt-total {
			return nil, wire.ErrInvalid
		}
		total += d.length
		b, e := d.bytes()
		if e != nil {
			return nil, e
		}
		f.Segments[i] = b
	}
	return f, nil
}
