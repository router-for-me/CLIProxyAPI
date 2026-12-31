//go:build cgo && (linux || darwin || freebsd)

package pluginhost

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost/testdata/abi_matrix/meter"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginwire"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func fixtureClient(tb testing.TB, flag string) pluginClient {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "bench"+pluginExtension(runtime.GOOS))
	if out, e := exec.Command("cc", "-shared", "-fPIC", "-D"+flag, "testdata/v2_fixture/plugin.c", "-o", path).CombinedOutput(); e != nil {
		tb.Fatal(e, string(out))
	}
	c, e := (dynamicLibraryLoader{}).Open(pluginFile{ID: "bench", Path: path}, New())
	if e != nil {
		tb.Fatal(e)
	}
	g := newGuardedPluginClient(c)
	tb.Cleanup(g.Shutdown)
	return g
}
func TestV2NativeParity(t *testing.T) {
	for _, flag := range []string{"ONLY_LEGACY", "DUAL", "ONLY_BINARY"} {
		c := fixtureClient(t, flag)
		if usesV2(c) != (flag != "ONLY_LEGACY") {
			t.Fatal(flag)
		}
		r, ok, e := callPluginLifecycleRegistration(context.Background(), c, "plugin.register", rpcLifecycleRequest{SchemaVersion: 16})
		if e != nil || !ok || !r.Capabilities.RequestTranslator {
			t.Fatal(flag, r, ok, e)
		}
		{
			src := []byte{0, 255, 1}
			out, err := callPlugin[pluginapi.PayloadResponse](context.Background(), c, "request.translate", pluginapi.RequestTransformRequest{Body: src})
			if err != nil || !bytes.Equal(src, out.Body) {
				t.Fatal(err, out)
			}
		}
	}
}
func TestV2NativeRewriteAndCallback(t *testing.T) {
	for _, flag := range []string{"ONLY_LEGACY", "DUAL"} {
		c := fixtureClient(t, flag)
		body := make([]byte, 1024)
		out, err := callPlugin[pluginapi.PayloadResponse](context.Background(), c, "request.normalize", pluginapi.RequestTransformRequest{Body: body})
		if err != nil || len(out.Body) != len(body) || out.Body[0] != 64 || body[0] != 0 {
			t.Fatal(flag, err)
		}
		reverse := reverseFixture(t, c)
		reverse(t)
	}
}
func reverseFixture(tb testing.TB, c pluginClient) func(testing.TB) {
	client := c.(*guardedPluginClient).inner.(*dynamicLibraryClient)
	host := client.host
	in := make(chan handlers.ModelExecutionChunk, 1)
	id := host.modelStreams.open("bench", client.instance, "", in, nil)
	if id != "1" {
		tb.Fatal(id)
	}
	var gate *streamGate
	if usesV2(c) {
		gate = newStreamGate()
		if err := gate.Activate(); err != nil {
			tb.Fatal(err)
		}
	}
	stream, ch, cleanup := host.streams.openGated(context.Background(), "bench", client.instance, nil, gate)
	tb.Cleanup(cleanup)
	if stream != "1" {
		tb.Fatal(stream)
	}
	src := bytes.Repeat([]byte{255}, 1024)
	return func(t testing.TB) {
		in <- handlers.ModelExecutionChunk{Payload: src}
		if _, err := callPlugin[rpcEmptyResponse](context.Background(), c, "usage.handle", pluginapi.UsageRecord{}); err != nil {
			t.Fatal(err)
		}
		if got := <-ch; !bytes.Equal(src, got.Payload) {
			t.Fatal("reverse stream lost bytes")
		}
	}
}
func TestV2SmallTransformBudget(t *testing.T) {
	k := wire.Key{Direction: wire.Plugin, ID: 28}
	src := pluginapi.RequestTransformRequest{Body: []byte("ok")}
	allocs := testing.AllocsPerRun(50, func() {
		if _, err := encodeV2(k, wire.Request, src); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 12 {
		t.Fatalf("%.0f allocations encoding small transform, want <= 12", allocs)
	}
}
func cpuMicros() (int64, int64) {
	var usage syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
	return (usage.Utime.Nano() + usage.Stime.Nano()) / 1000, usage.Maxrss
}
func BenchmarkV2Native(b *testing.B) {
	for _, flag := range []string{"ONLY_LEGACY", "DUAL"} {
		c := fixtureClient(b, flag)
		second := fixtureClient(b, flag)
		reverse := reverseFixture(b, c)
		firstAdapter := &rpcPluginAdapter{id: "first", client: c}
		secondAdapter := &rpcPluginAdapter{id: "second", client: second}
		host := newHostWithRecords(capabilityRecord{id: "first", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{RequestNormalizer: firstAdapter, RequestTranslator: firstAdapter}}})
		handles := []unsafe.Pointer{c.(*guardedPluginClient).inner.(*dynamicLibraryClient).handle, second.(*guardedPluginClient).inner.(*dynamicLibraryClient).handle}
		for _, tc := range []struct {
			name         string
			size, frames int
		}{{"small", 16, 1}, {"same1", 1 << 20, 1}, {"same8", 8 << 20, 1}, {"different1", 1 << 20, 1}, {"different8", 8 << 20, 1}, {"read", 1 << 20, 1}, {"write", 1 << 20, 1}, {"two", 1 << 20, 1}, {"read8", 8 << 20, 1}, {"write8", 8 << 20, 1}, {"two8", 8 << 20, 1}, {"stream1", 1 << 16, 1}, {"stream1000", 1 << 16, 1000}, {"reverse", 1024, 1}} {
			b.Run(flag+"/"+tc.name, func(b *testing.B) {
				ctx := context.Background()
				src := make([]byte, tc.size)
				other := src
				if tc.name == "different1" || tc.name == "different8" {
					other = bytes.Clone(src)
				}
				body := make([]byte, 256)
				var first time.Duration
				var snapshots int64
				b.ReportAllocs()
				b.SetBytes(int64(tc.size))
				meter.Take(handles...)
				b.ResetTimer()
				start, _ := cpuMicros()
				for i := 0; i < b.N; i++ {
					switch tc.name {
					case "reverse":
						reverse(b)
					case "small", "read", "read8", "two", "two8":
						out, ok := host.TranslateRequest(ctx, "", "", "", src, false)
						if !ok || len(out) != len(src) {
							b.Fatal("missing translation")
						}
						if strings.HasPrefix(tc.name, "two") {
							next, err := secondAdapter.TranslateRequest(ctx, pluginapi.RequestTransformRequest{Body: adapterBody(out, secondAdapter)})
							if err != nil || len(next.Body) != len(out) {
								b.Fatal("second translation", err)
							}
						}
					case "write", "write8":
						out := host.NormalizeRequest(ctx, "", "", "", src, false)
						if len(out) != len(src) || out[0] != 64 || src[0] != 0 {
							b.Fatal("missing rewrite")
						}
					case "stream1", "stream1000":
						parent, cancel := context.WithCancel(ctx)
						attempt := pluginwire.WithAttempt(parent)
						var prev []byte
						begin := time.Now()
						for j := 0; j < tc.frames; j++ {
							a, d := src, other
							frameCtx := attempt
							if usesV2(c) {
								a, d = pluginwire.RequestPair(attempt, src, other)
								if prev == nil || &prev[0] != &a[0] {
									snapshots += int64(len(a))
								}
								prev = a
								frameCtx = context.WithValue(attempt, ownedSegmentKey{}, [][]byte{a, d})
							} else {
								a, d = bytes.Clone(src), bytes.Clone(other)
								snapshots += int64(len(a) + len(d))
							}
							out, err := callPlugin[pluginapi.PayloadResponse](frameCtx, c, "response.translate", pluginapi.ResponseTransformRequest{OriginalRequest: a, TranslatedRequest: d, Body: body, Stream: true})
							if err != nil || len(out.Body) != len(body) {
								b.Fatal(err)
							}
							if j == 0 {
								first += time.Since(begin)
							}
						}
						cancel()
					default:
						if _, err := callPlugin[pluginapi.ExecutorResponse](ctx, c, "executor.execute", rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{Payload: src, OriginalRequest: other}}); err != nil {
							b.Fatal(err)
						}
					}
				}
				end, rss := cpuMicros()
				b.StopTimer()
				metrics := meter.Take(handles...)
				for j, key := range []string{"native-allocs/op", "native-B/op", "transfer-B/op", "business-B/op"} {
					b.ReportMetric(float64(metrics[j])/float64(b.N), key)
				}
				if tc.frames > 1 {
					b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*tc.frames), "frame-ns/op")
				}
				b.ReportMetric(float64(end-start)/float64(b.N), "cpu-us/op")
				b.ReportMetric(float64(rss), "maxrss")
				b.ReportMetric(float64(snapshots)/float64(b.N), "snapshot-B/op")
				if first > 0 {
					b.ReportMetric(float64(first.Nanoseconds())/float64(b.N), "first-ns/op")
				}
			})
		}
	}
}

func TestV2ReviewProbeFailure(t *testing.T) {
	for _, flag := range []string{"BAD_INIT", "SHORT_TABLE", "NO_CALL"} {
		t.Run(flag, func(t *testing.T) {
			d := t.TempDir()
			count := filepath.Join(d, "count")
			t.Setenv("CPA_INIT_COUNT", count)
			path := filepath.Join(d, "probe"+pluginExtension(runtime.GOOS))
			if out, e := exec.Command("cc", "-shared", "-fPIC", "-DINIT_COUNT", "-D"+flag, "testdata/v2_fixture/plugin.c", "-o", path).CombinedOutput(); e != nil {
				t.Fatal(e, string(out))
			}
			if c, e := (dynamicLibraryLoader{}).Open(pluginFile{ID: "probe", Path: path}, New()); e == nil {
				c.Shutdown()
				t.Fatal("unexpected success")
			}
			if b, e := os.ReadFile(count); e != nil || string(b) != "2" {
				t.Fatalf("initialization trace %q: %v", b, e)
			}
		})
	}
}
func TestV2ReviewForeignReply(t *testing.T) {
	c := fixtureClient(t, "FOREIGN_REPLY")
	if _, _, e := callPluginLifecycleRegistration(context.Background(), c, "plugin.register", rpcLifecycleRequest{SchemaVersion: 16}); e != nil {
		t.Fatal(e)
	}
}
