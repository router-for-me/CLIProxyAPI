//go:build cgo && !windows

package native

/*
#include "bridge.h"
*/
import "C"
import (
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

func alloc(n uintptr) unsafe.Pointer         { return C.cpa_alloc(C.size_t(n)) }
func free(p unsafe.Pointer)                  { C.free(p) }
func callAddr() unsafe.Pointer               { return C.cpa_call_address() }
func stopAddr() unsafe.Pointer               { return C.cpa_shutdown_address() }
func callInit(fn, h, p unsafe.Pointer) int32 { return int32(C.cpa_init_call(fn, h, p)) }
func callRemote(fn unsafe.Pointer, id uint64, method uint32, p unsafe.Pointer, t uint64) int32 {
	return int32(C.cpa_invoke(fn, C.uint64_t(id), C.uint32_t(method), p, C.uint64_t(t)))
}
func respond(fn unsafe.Pointer, t uint64, p unsafe.Pointer) int32 {
	return int32(C.cpa_respond(fn, C.uint64_t(t), p))
}
func stopRemote(fn unsafe.Pointer, id uint64) { C.cpa_stop(fn, C.uint64_t(id)) }

//export cpaGoV2Call
func cpaGoV2Call(id C.uint64_t, method C.uint32_t, input, reply unsafe.Pointer, t C.uint64_t) C.int32_t {
	return C.int32_t(dispatch(uint64(id), uint32(method), input, reply, uint64(t)))
}

//export cpaGoV2Reply
func cpaGoV2Reply(t C.uint64_t, f unsafe.Pointer) C.int32_t {
	return C.int32_t(Reply(uint64(t), func() (*wire.Frame, error) { return readFrame(f) }))
}

//export cpaGoV2Stop
func cpaGoV2Stop(id C.uint64_t) { detach(uint64(id)) }

func onCallStack() bool { return C.cpa_on_stack() != 0 }
