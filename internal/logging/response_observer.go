package logging

import (
	"context"
	"net/http"
	"time"
)

// WithResponseHeadersObserver observes HTTP headers and later websocket metadata.
// The callback runs outside the header holder lock.
func WithResponseHeadersObserver(ctx context.Context, fn func(http.Header, time.Time)) context.Context {
	return WithResponseHeadersReceiptObserver(ctx, func(receipt ResponseHeadersReceipt) {
		if fn != nil && !receipt.IsRawOnly() {
			fn(receipt.Headers, receipt.ReceivedAt)
		}
	})
}

// IsRawOnly reports whether the batch carries telemetry without a quota snapshot.
func (r ResponseHeadersReceipt) IsRawOnly() bool { return r.Headers == nil && len(r.Batch) != 0 }

// WithResponseHeadersReceiptObserver observes each incoming batch and the accumulated attempt headers.
func WithResponseHeadersReceiptObserver(ctx context.Context, fn func(ResponseHeadersReceipt)) context.Context {
	return context.WithValue(ctx, responseHeadersObserverKey{}, fn)
}

// MergeResponseHeaderBatch observes the full wire batch while only merging quota metadata into the connection holder.
func MergeResponseHeaderBatch(ctx context.Context, quota, batch http.Header, stamp ResponseHeaderStamp) {
	if len(quota) != 0 {
		recordResponseHeaders(ctx, quota, batch, true, stamp)
	} else if len(batch) != 0 && ctx != nil {
		if fn, _ := ctx.Value(responseHeadersObserverKey{}).(func(ResponseHeadersReceipt)); fn != nil {
			if stamp.At.IsZero() {
				stamp = StampResponseHeaders()
			}
			fn(ResponseHeadersReceipt{Batch: batch.Clone(), ReceivedAt: stamp.At, Sequence: stamp.Sequence})
		}
	}
}
