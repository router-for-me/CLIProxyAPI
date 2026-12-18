// Package meter counts explicit ABI allocations for instrumented Unix test builds only.
package meter

/*
#cgo linux LDFLAGS: -ldl
#include <stdint.h>
#include <dlfcn.h>
static int take(void *handle, uint64_t *out) {
    void (*fn)(uint64_t *) = dlsym(handle, "cpa_fixture_take");
    if (!fn) return 0;
    fn(out);
    return 1;
}
*/
import "C"
import (
	"sync/atomic"
	"unsafe"
)

var count, size, copied atomic.Uint64

func Alloc(n int)    { count.Add(1); size.Add(uint64(n)) }
func Copy(n int)     { copied.Add(uint64(n)) }
func Transfer(n int) { Alloc(n); Copy(n) }

// Take drains explicit heap allocations, ABI copies and plugin-owned rewrites.
func Take(handles ...unsafe.Pointer) [4]uint64 {
	out := [4]uint64{count.Swap(0), size.Swap(0), copied.Swap(0)}
	for _, h := range handles {
		var v [4]C.uint64_t
		if C.take(h, &v[0]) == 0 {
			panic("missing fixture counters")
		}
		for i, n := range v {
			out[i] += uint64(n)
		}
	}
	return out
}
