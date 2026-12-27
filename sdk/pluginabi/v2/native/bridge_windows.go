//go:build windows

package native

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"golang.org/x/sys/windows"
)

var stackThreads sync.Map
var callThunk = syscall.NewCallback(func(id, method, input, reply, t uintptr) uintptr {
	return uintptr(dispatch(uint64(id), uint32(method), unsafe.Pointer(input), unsafe.Pointer(reply), uint64(t)))
})
var replyThunk = syscall.NewCallback(func(t, f uintptr) uintptr {
	if t == 0 {
		return 1
	}
	if current, ok := stackThreads.Load(windows.GetCurrentThreadId()); !ok || current != uint64(t) {
		return 1
	}
	return uintptr(Reply(uint64(t), func() (*wire.Frame, error) { return readFrame(unsafe.Pointer(f)) }))
})
var stopThunk = syscall.NewCallback(func(id uintptr) uintptr { detach(uint64(id)); return 0 })

func alloc(n uintptr) unsafe.Pointer {
	p, _ := windows.VirtualAlloc(0, n, windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
	return unsafe.Pointer(p)
}
func free(p unsafe.Pointer)    { _ = windows.VirtualFree(uintptr(p), 0, windows.MEM_RELEASE) }
func callAddr() unsafe.Pointer { return unsafe.Pointer(callThunk) }
func stopAddr() unsafe.Pointer { return unsafe.Pointer(stopThunk) }
func onCallStack() bool {
	current, ok := stackThreads.Load(windows.GetCurrentThreadId())
	return ok && current != uint64(0)
}
func callInit(fn, h, p unsafe.Pointer) int32 {
	var pins runtime.Pinner
	defer pins.Unpin()
	if h != nil {
		pins.Pin(h)
	}
	if p != nil {
		pins.Pin(p)
	}
	rc, _, _ := syscall.SyscallN(uintptr(fn), uintptr(h), uintptr(p))
	return int32(rc)
}
func callRemote(fn unsafe.Pointer, id uint64, method uint32, p unsafe.Pointer, t uint64) int32 {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	thread := windows.GetCurrentThreadId()
	if previous, loaded := stackThreads.Swap(thread, t); loaded {
		defer stackThreads.Store(thread, previous)
	} else {
		defer stackThreads.Delete(thread)
	}
	rc, _, _ := syscall.SyscallN(uintptr(fn), uintptr(id), uintptr(method), uintptr(p), replyThunk, uintptr(t))
	return int32(rc)
}
func respond(fn unsafe.Pointer, t uint64, p unsafe.Pointer) int32 {
	rc, _, _ := syscall.SyscallN(uintptr(fn), uintptr(t), uintptr(p))
	return int32(rc)
}
func stopRemote(fn unsafe.Pointer, id uint64) { _, _, _ = syscall.SyscallN(uintptr(fn), uintptr(id)) }
