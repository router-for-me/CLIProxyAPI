package handlers

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

func TestReadRawRequestBodyLargeContentLengthAvoidsCappedGrowLoop(t *testing.T) {
	payload := bytes.Repeat([]byte("B"), 8<<20)

	got, errRead := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
	if errRead != nil {
		t.Fatalf("readAllWithContentLengthHint: %v", errRead)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %d bytes, want %d bytes", len(got), len(payload))
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out, errBench := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
			if errBench != nil || len(out) != len(payload) {
				b.Fatalf("read failed: len=%d err=%v", len(out), errBench)
			}
		}
	})
	stdRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out, errBench := io.ReadAll(bytes.NewReader(payload))
			if errBench != nil || len(out) != len(payload) {
				b.Fatalf("io.ReadAll failed: len=%d err=%v", len(out), errBench)
			}
		}
	})
	maxAllowed := stdRes.AllocedBytesPerOp() + (1 << 20)
	if res.AllocedBytesPerOp() > maxAllowed {
		t.Fatalf("readAllWithContentLengthHint allocated %d B/op for 8 MiB payload, want <= %d (io.ReadAll=%d)", res.AllocedBytesPerOp(), maxAllowed, stdRes.AllocedBytesPerOp())
	}
}

func BenchmarkReadRequestBodyWithLengthHint(b *testing.B) {
	for _, size := range []int{1 << 20, 8 << 20, 64 << 20} {
		payload := bytes.Repeat([]byte("x"), size)
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, errRead := readAllWithContentLengthHint(bytes.NewReader(payload), int64(len(payload)), 0)
				if errRead != nil || len(out) != len(payload) {
					b.Fatalf("read failed: len=%d err=%v", len(out), errRead)
				}
			}
		})
	}
}
