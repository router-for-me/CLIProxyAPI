package middleware

import (
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	// GzipDeflateDecompressionReserveBytes is the fixed workspace reserve added
	// per gzip or deflate Content-Encoding layer when accounting request body memory.
	GzipDeflateDecompressionReserveBytes int64 = 256 * 1024

	// ZstdBrotliDecompressionReserveBytes is the fixed workspace reserve added
	// per zstd or brotli Content-Encoding layer (matching the 8 MiB RFC 9659 window).
	ZstdBrotliDecompressionReserveBytes int64 = 8 * 1024 * 1024
)

// BodyMemoryBudgetSnapshot reports the instantaneous state of a BodyMemoryBudget.
type BodyMemoryBudgetSnapshot struct {
	LimitBytes    int64
	InUseBytes    int64
	RejectedTotal uint64
}

// BodyMemoryBudget tracks a process-wide byte budget shared across concurrent
// HTTP requests using lock-free atomic counters. A non-positive limit disables
// enforcement.
type BodyMemoryBudget struct {
	limit    atomic.Int64
	inUse    atomic.Int64
	rejected atomic.Uint64
}

// NewBodyMemoryBudget creates a BodyMemoryBudget initialized with limitBytes.
// Values <= 0 disable enforcement.
func NewBodyMemoryBudget(limitBytes int64) *BodyMemoryBudget {
	b := &BodyMemoryBudget{}
	b.SetLimit(limitBytes)
	return b
}

// SetLimit updates the configured byte limit. Non-positive values disable enforcement.
func (b *BodyMemoryBudget) SetLimit(limitBytes int64) {
	if b == nil {
		return
	}
	if limitBytes < 0 {
		limitBytes = 0
	}
	b.limit.Store(limitBytes)
}

// Limit returns the current byte budget limit (0 means disabled).
func (b *BodyMemoryBudget) Limit() int64 {
	if b == nil {
		return 0
	}
	return b.limit.Load()
}

// Acquire attempts to reserve n bytes without blocking. It returns true when
// n <= 0, the budget is disabled, or the reservation succeeds.
func (b *BodyMemoryBudget) Acquire(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	limit := b.limit.Load()
	if limit <= 0 {
		return true
	}
	for {
		used := b.inUse.Load()
		if used >= limit || n > limit-used {
			b.rejected.Add(1)
			return false
		}
		if b.inUse.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

// Release returns n previously acquired bytes to the budget.
func (b *BodyMemoryBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.inUse.Add(-n)
}

// Snapshot returns a point-in-time view of the budget counters.
func (b *BodyMemoryBudget) Snapshot() BodyMemoryBudgetSnapshot {
	if b == nil {
		return BodyMemoryBudgetSnapshot{}
	}
	return BodyMemoryBudgetSnapshot{
		LimitBytes:    b.limit.Load(),
		InUseBytes:    b.inUse.Load(),
		RejectedTotal: b.rejected.Load(),
	}
}

func addBytesSaturated(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// RequestBodyReserveBytes calculates the bytes to reserve for req based on its
// Content-Length and Content-Encoding headers.
func RequestBodyReserveBytes(req *http.Request) int64 {
	if req == nil {
		return 0
	}
	var reserve int64
	if req.ContentLength > 0 {
		reserve = req.ContentLength
	}
	encodingHeader := req.Header.Get("Content-Encoding")
	if encodingHeader == "" {
		return reserve
	}
	for _, part := range strings.Split(encodingHeader, ",") {
		enc := strings.ToLower(strings.TrimSpace(part))
		switch enc {
		case "gzip", "x-gzip", "deflate":
			reserve = addBytesSaturated(reserve, GzipDeflateDecompressionReserveBytes)
		case "zstd", "br":
			reserve = addBytesSaturated(reserve, ZstdBrotliDecompressionReserveBytes)
		}
	}
	return reserve
}

// BodyMemoryBudgetMiddleware rejects requests immediately with HTTP 503 when
// their estimated in-flight body memory reservation would exceed the budget.
// When the effective limit is <= 0, the middleware is a pass-through no-op.
func BodyMemoryBudgetMiddleware(budget *BodyMemoryBudget, limitProvider func() int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if budget == nil || c == nil || c.Request == nil {
			c.Next()
			return
		}
		if limitProvider != nil {
			budget.SetLimit(limitProvider())
		}
		if budget.Limit() <= 0 {
			c.Next()
			return
		}
		reserve := RequestBodyReserveBytes(c.Request)
		if reserve <= 0 {
			c.Next()
			return
		}
		if !budget.Acquire(reserve) {
			c.Header("Retry-After", "1")
			if c.Request.ProtoMajor == 1 {
				c.Header("Connection", "close")
				_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now())
			}
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error":   "service_unavailable",
				"message": "in-flight request body memory budget exhausted",
			})
			return
		}
		defer budget.Release(reserve)
		c.Next()
	}
}
