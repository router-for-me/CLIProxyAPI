//go:build windows

package native

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"unsafe"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"golang.org/x/sys/windows"
)

var (
	testWinInitHostCalls   atomic.Int64
	testWinInitPluginCalls atomic.Int64
	testWinInitShutdowns   atomic.Int64
	testWinInitCallback    = syscall.NewCallback(testWindowsInitReentrant)
)

func testWindowsInitReentrant(hostPtr, pluginPtr unsafe.Pointer) uintptr {
	if hostPtr == nil || pluginPtr == nil {
		return 1
	}
	remote := *(*table)(hostPtr)
	if !remote.valid() {
		return 1
	}
	// Trigger a synchronous host callback that grows the Go stack before
	// populating the plugin table via pluginPtr.
	errInvoke := remote.invoke(&wire.Frame{
		Key:  wire.Key{Direction: wire.Host, ID: 13},
		Kind: wire.Request,
	}, nil)
	if errInvoke != nil {
		return 2
	}
	return uintptr(Init(
		hostPtr,
		pluginPtr,
		func(call *wire.Call) (*wire.Result, error) {
			testWinInitPluginCalls.Add(1)
			if call.Method() == "plugin.quiesce" {
				return nil, nil
			}
			return &wire.Result{Data: map[string]any{"identifier": "win-reentrant"}}, nil
		},
		func() {
			testWinInitShutdowns.Add(1)
		},
	))
}

//go:noinline
func testGrowWindowsInitStack(depth int) int {
	var padding [1024]byte
	for i := range padding {
		padding[i] = byte(i + depth)
	}
	if depth == 0 {
		return int(padding[0])
	}
	return testGrowWindowsInitStack(depth-1) + int(padding[depth%len(padding)])
}

func TestWindowsCallInitSurvivesReentrantCallbackStackGrowth(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("ABI v2 requires 64-bit pointers")
	}

	hostBefore := testWinInitHostCalls.Load()
	pluginBefore := testWinInitPluginCalls.Load()
	shutdownBefore := testWinInitShutdowns.Load()

	client, errOpen := Open(unsafe.Pointer(testWinInitCallback), func(f *wire.Frame) (*wire.Frame, error) {
		testWinInitHostCalls.Add(1)
		_ = testGrowWindowsInitStack(64)
		return nil, nil
	})
	if errOpen != nil {
		t.Fatalf("Open() error = %v", errOpen)
	}
	if got := testWinInitHostCalls.Load(); got != hostBefore+1 {
		t.Fatalf("host callback count during init = %d, want %d", got, hostBefore+1)
	}

	var gotReplyKind uint32
	errCall := client.Call(
		&wire.Frame{Key: wire.Key{Direction: wire.Plugin, ID: 8}, Kind: wire.Request},
		func(f *wire.Frame) error {
			gotReplyKind = f.Kind
			return nil
		},
	)
	if errCall != nil {
		t.Fatalf("Call() error = %v", errCall)
	}
	if gotReplyKind != wire.Success {
		t.Fatalf("reply kind = %d, want %d", gotReplyKind, wire.Success)
	}
	if got := testWinInitPluginCalls.Load(); got != pluginBefore+1 {
		t.Fatalf("plugin call count = %d, want %d", got, pluginBefore+1)
	}

	client.Close()
	if got := testWinInitShutdowns.Load(); got != shutdownBefore+1 {
		t.Fatalf("shutdown count = %d, want %d", got, shutdownBefore+1)
	}
}

func TestWindowsReplyThunkRejectsZeroTicket(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	thread := windows.GetCurrentThreadId()
	if previous, loaded := stackThreads.Swap(thread, uint64(0)); loaded {
		defer stackThreads.Store(thread, previous)
	} else {
		defer stackThreads.Delete(thread)
	}

	var consumed atomic.Bool
	zeroSlot := &slot{
		key: wire.Key{Direction: wire.Plugin, ID: 8},
		consume: func(*wire.Frame) error {
			consumed.Store(true)
			return nil
		},
	}
	replies.Store(uint64(0), zeroSlot)
	defer replies.Delete(uint64(0))

	frameMem := alloc(unsafe.Sizeof(rawFrame{}))
	if frameMem == nil {
		t.Fatal("alloc(rawFrame) returned nil")
	}
	defer free(frameMem)
	raw := (*rawFrame)(frameMem)
	raw.size = uint32(unsafe.Sizeof(rawFrame{}))
	raw.kind = wire.Success

	if onCallStack() {
		t.Fatal("onCallStack() = true for zero ticket, want false")
	}
	rc, _, _ := syscall.SyscallN(replyThunk, 0, uintptr(frameMem))
	if int32(rc) == 0 {
		t.Fatal("replyThunk(0, frame) returned 0, want non-zero rejection")
	}
	zeroSlot.Lock()
	used := zeroSlot.used
	zeroSlot.Unlock()
	if used {
		t.Fatal("zero ticket slot was marked used by replyThunk")
	}
	if consumed.Load() {
		t.Fatal("zero ticket consumer was invoked by replyThunk")
	}
}
