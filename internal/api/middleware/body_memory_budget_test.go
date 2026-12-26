package middleware

import (
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBodyMemoryBudgetConcurrentOverlap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		totalRequests = 20
		bodySize      = int64(4 * 1024 * 1024)
		budgetLimit   = int64(16 * 1024 * 1024)
		maxAdmitted   = 4
	)

	budget := NewBodyMemoryBudget(budgetLimit)
	entered := make(chan struct{}, totalRequests)
	rejected := make(chan struct{}, totalRequests)
	release := make(chan struct{})

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Next()
		if c.Writer.Status() == http.StatusServiceUnavailable {
			rejected <- struct{}{}
		}
	})
	router.Use(BodyMemoryBudgetMiddleware(budget, nil))
	router.POST("/v1/messages", func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.Status(http.StatusOK)
	})

	var okCount atomic.Int32
	var rejectedCount atomic.Int32
	var retryAfterMissing atomic.Int32
	var connCloseMissing atomic.Int32

	var wg sync.WaitGroup
	wg.Add(totalRequests)
	for range totalRequests {
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			req.ProtoMajor = 1
			req.ContentLength = bodySize
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusServiceUnavailable:
				rejectedCount.Add(1)
				if rec.Header().Get("Retry-After") != "1" {
					retryAfterMissing.Add(1)
				}
				if rec.Header().Get("Connection") != "close" {
					connCloseMissing.Add(1)
				}
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}

	// Wait until every request has either entered the handler (admitted) or
	// been rejected with 503 while all admitted slots remain held.
	var admittedSeen, rejectedSeen int
	for admittedSeen+rejectedSeen < totalRequests {
		select {
		case <-entered:
			admittedSeen++
		case <-rejected:
			rejectedSeen++
		}
	}

	snapDuring := budget.Snapshot()
	if snapDuring.InUseBytes != budgetLimit {
		close(release)
		wg.Wait()
		t.Fatalf("during overlap InUseBytes = %d, want %d", snapDuring.InUseBytes, budgetLimit)
	}

	close(release)
	wg.Wait()

	if got := okCount.Load(); got != maxAdmitted {
		t.Fatalf("okCount = %d, want %d", got, maxAdmitted)
	}
	if got := rejectedCount.Load(); got != totalRequests-maxAdmitted {
		t.Fatalf("rejectedCount = %d, want %d", got, totalRequests-maxAdmitted)
	}
	if got := retryAfterMissing.Load(); got != 0 {
		t.Fatalf("retryAfterMissing = %d, want 0", got)
	}
	if got := connCloseMissing.Load(); got != 0 {
		t.Fatalf("connCloseMissing = %d, want 0", got)
	}

	snapAfter := budget.Snapshot()
	if snapAfter.InUseBytes != 0 {
		t.Fatalf("after completion InUseBytes = %d, want 0", snapAfter.InUseBytes)
	}
	if snapAfter.RejectedTotal != uint64(totalRequests-maxAdmitted) {
		t.Fatalf("RejectedTotal = %d, want %d", snapAfter.RejectedTotal, totalRequests-maxAdmitted)
	}
}

func TestBodyMemoryBudgetDefaultDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	budget := NewBodyMemoryBudget(0)
	router := gin.New()
	router.Use(BodyMemoryBudgetMiddleware(budget, nil))
	router.POST("/v1/messages", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.ContentLength = 512 * 1024 * 1024
	req.Header.Set("Content-Encoding", "zstd")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	snap := budget.Snapshot()
	if snap.InUseBytes != 0 || snap.RejectedTotal != 0 {
		t.Fatalf("unexpected snapshot when disabled: %+v", snap)
	}
}

func TestBodyMemoryBudgetCompressedZstdReserve(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		payloadSize = int64(1024)
		budgetLimit = int64(10 * 1024 * 1024)
	)
	expectedReserve := payloadSize + ZstdBrotliDecompressionReserveBytes

	budget := NewBodyMemoryBudget(budgetLimit)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	router := gin.New()
	router.Use(BodyMemoryBudgetMiddleware(budget, nil))
	router.POST("/v1/messages", func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.Status(http.StatusOK)
	})

	var firstStatus int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.ContentLength = payloadSize
		req.Header.Set("Content-Encoding", "zstd")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		firstStatus = rec.Code
	}()

	<-entered
	if got := budget.Snapshot().InUseBytes; got != expectedReserve {
		t.Fatalf("in-flight zstd reserve = %d, want %d", got, expectedReserve)
	}

	// Second zstd request requires another ~8 MiB, exceeding the 10 MiB budget.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req2.ContentLength = payloadSize
	req2.Header.Set("Content-Encoding", "zstd")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("second zstd status = %d, want 503", rec2.Code)
	}
	if rec2.Header().Get("Retry-After") != "1" {
		t.Fatalf("second zstd Retry-After = %q, want 1", rec2.Header().Get("Retry-After"))
	}

	close(release)
	wg.Wait()

	if firstStatus != http.StatusOK {
		t.Fatalf("firstStatus = %d, want 200", firstStatus)
	}
	if got := budget.Snapshot().InUseBytes; got != 0 {
		t.Fatalf("after zstd release InUseBytes = %d, want 0", got)
	}

	// Verify gzip/deflate reserve calculation and overflow saturation.
	gzipReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	gzipReq.ContentLength = 2048
	gzipReq.Header.Set("Content-Encoding", "gzip")
	if got := RequestBodyReserveBytes(gzipReq); got != 2048+GzipDeflateDecompressionReserveBytes {
		t.Fatalf("gzip reserve = %d, want %d", got, 2048+GzipDeflateDecompressionReserveBytes)
	}

	overflowReq := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	overflowReq.ContentLength = math.MaxInt64 - 1
	overflowReq.Header.Set("Content-Encoding", "zstd")
	if got := RequestBodyReserveBytes(overflowReq); got != math.MaxInt64 {
		t.Fatalf("overflow reserve = %d, want MaxInt64", got)
	}
}
