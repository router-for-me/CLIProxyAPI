package util

import (
	"context"

	log "github.com/sirupsen/logrus"
)

// requestIDKey is the context key for storing/retrieving request IDs.
type requestIDKey struct{}

// WithRequestID returns a new context with the request ID attached.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// GetRequestID retrieves the request ID from the context.
// Returns empty string if not found.
func GetRequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

// LogWithRequestID returns a logrus entry tagged with the request ID from ctx when present.
func LogWithRequestID(ctx context.Context) *log.Entry {
	if requestID := GetRequestID(ctx); requestID != "" {
		return log.WithField("request_id", requestID)
	}
	return log.NewEntry(log.StandardLogger())
}
