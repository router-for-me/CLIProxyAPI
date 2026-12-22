// Package wire implements the binary metadata and borrowed buffer protocol of ABI v2.
package wire

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

const (
	Plugin  uint32 = 1
	Host    uint32 = 2
	Request uint32 = 1
	Success uint32 = 2
	Failure uint32 = 3
)

type Key struct{ Direction, ID uint32 }

var names = [3][]string{Plugin: {"", "plugin.register", "plugin.quiesce", "plugin.reconfigure", "plugin.shutdown", "model.register", "model.static", "model.for_auth", "auth.identifier", "auth.parse", "auth.login.start", "auth.login.poll", "auth.refresh", "frontend_auth.identifier", "frontend_auth.authenticate", "scheduler.pick", "scheduler.pick.cancel", "scheduler.continuity", "session_binding.outcome", "session_binding.restore.lookup", "session_binding.restore.event", "session_binding.restore.release", "model.route", "executor.identifier", "executor.execute", "executor.execute_stream", "executor.count_tokens", "executor.http_request", "request.translate", "request.normalize", "request.intercept_before", "request.intercept_after", "request.patch_body_before", "request.patch_body_after", "request.complete", "response.translate", "response.normalize_before", "response.normalize_after", "response.intercept_after", "response.intercept_stream_chunk", "websocket.response_event", "compaction.compact", "compaction.seal", "compaction.expand", "thinking.identifier", "thinking.apply", "usage.handle", "command_line.register", "command_line.execute", "management.register", "management.handle", "quota.identifier", "quota.describe", "quota.fetch", "quota.reset", "data_plane.register", "data_plane.handle"}, Host: {"", "host.http.do", "host.http.do_stream", "host.http.operation_open", "host.http.cancel", "host.http.stream_read", "host.http.stream_close", "host.model.execute", "host.model.execute_stream", "host.model.stream_read", "host.model.stream_close", "host.stream.emit", "host.stream.close", "host.log", "host.auth.list", "host.auth.get", "host.auth.get_runtime", "host.auth.save", "host.auth.models", "host.affinity.lookup", "host.context.done", "host.context.wait", "host.routing.reset_cooldown", "host.model.catalog"}}
var keys = func() map[string]Key {
	out := make(map[string]Key)
	for d, ns := range names {
		for i, s := range ns {
			if i != 0 {
				out[s] = Key{uint32(d), uint32(i)}
			}
		}
	}
	return out
}()

func Lookup(direction uint32, name string) (Key, bool) {
	k, ok := keys[name]
	return k, ok && k.Direction == direction
}
func (k Key) Name() string {
	if k.Direction >= uint32(len(names)) || k.ID >= uint32(len(names[k.Direction])) {
		return ""
	}
	return names[k.Direction][k.ID]
}
func (k Key) Valid() bool { return k.Name() != "" && !(k.Direction == Plugin && k.ID == 4) }
func (k Key) Void() bool {
	if k.Direction == Host {
		switch k.ID {
		case 4, 6, 10, 11, 12, 13:
			return true
		}
	} else if k.Direction == Plugin {
		switch k.ID {
		case 2, 16, 18, 20, 21, 34, 40, 46:
			return true
		}
	}
	return false
}
func AllowReuse(k Key, slot string) bool {
	return k.Direction == Plugin && slot == "Body" && ((k.ID >= 28 && k.ID <= 31) || (k.ID >= 35 && k.ID <= 39) || k.ID == 45)
}

// Frame is the transport representation. Its buffers never imply ownership transfer.
type Frame struct {
	// Synchronous identifies callbacks on the native caller stack. It is never serialized.
	Synchronous bool
	Key         Key
	Kind        uint32
	Meta        []byte
	Segments    [][]byte
	mu          sync.RWMutex
	expired     bool
}

func (f *Frame) Expire() {
	f.mu.Lock()
	f.expired = true
	f.Segments = nil
	f.Meta = nil
	f.mu.Unlock()
}

var ErrInvalid = errors.New("invalid ABI v2 frame")
var ErrExpired = errors.New("ABI v2 view expired")

type View struct {
	f          *Frame
	i          uint32
	start, end int
}

func Resolve(f *Frame, r *pb.SegmentRef) (View, error) {
	if f == nil || r == nil || r.Index == nil || r.Length == nil || r.Offset == nil {
		return View{}, ErrInvalid
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	i, a, n := *r.Index, *r.Offset, *r.Length
	if f.expired || uint64(i) >= uint64(len(f.Segments)) {
		return View{}, ErrInvalid
	}
	size := uint64(len(f.Segments[i]))
	if a > size || n > size-a {
		return View{}, ErrInvalid
	}
	return View{f, i, int(a), int(a + n)}, nil
}
func (v View) Len() int { return v.end - v.start }
func (v View) ReadAt(out []byte, off int64) (int, error) {
	if v.f == nil {
		return 0, ErrExpired
	}
	v.f.mu.RLock()
	defer v.f.mu.RUnlock()
	if v.f.expired {
		return 0, ErrExpired
	}
	if off < 0 || off > int64(v.Len()) {
		return 0, io.EOF
	}
	n := copy(out, v.f.Segments[v.i][v.start+int(off):v.end])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}
func (v View) Clone() []byte {
	if v.f == nil {
		return nil
	}
	v.f.mu.RLock()
	defer v.f.mu.RUnlock()
	if v.f.expired {
		return nil
	}
	return bytes.Clone(v.f.Segments[v.i][v.start:v.end])
}
func (f *Frame) add(b []byte) *pb.SegmentRef {
	idx := len(f.Segments)
	if len(b) > 0 {
		for i, p := range f.Segments {
			if len(p) == len(b) && &p[0] == &b[0] {
				idx = i
				break
			}
		}
	}
	if idx == len(f.Segments) {
		f.Segments = append(f.Segments, b)
	}
	return &pb.SegmentRef{Index: proto.Uint32(uint32(idx)), Offset: proto.Uint64(0), Length: proto.Uint64(uint64(len(b)))}
}
func (f *Frame) Message() (*pb.Message, error) {
	if f == nil || !f.Key.Valid() || (f.Kind != Request && f.Kind != Success) {
		return nil, ErrInvalid
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.expired {
		return nil, ErrExpired
	}
	m := new(pb.Message)
	if err := (proto.UnmarshalOptions{RecursionLimit: 192, DiscardUnknown: true}).Unmarshal(f.Meta, m); err != nil {
		return nil, fmt.Errorf("%w: metadata: %v", ErrInvalid, err)
	}
	if m.GetReuseBody() && (f.Kind != Success || !AllowReuse(f.Key, "Body")) {
		return nil, ErrInvalid
	}
	if m.StreamMode != nil && (f.Kind != Success || f.Key != (Key{Plugin, 25})) {
		return nil, ErrInvalid
	}
	if m.WaitForActivation != nil && (f.Kind != Request || f.Key.Direction != Host || (f.Key.ID != 11 && f.Key.ID != 12)) {
		return nil, ErrInvalid
	}
	return m, nil
}
