package codexvideo

import (
	"context"
	"errors"
	"net/http"
)

// upstreamStatus deliberately stores neither response bodies nor signed URLs.
// Only a rejected file creation may be retried with another account. After
// the PUT starts, even an ambiguous transport error is local to this request.
type upstreamStatus struct {
	code         int
	beforeUpload bool
}

func (e upstreamStatus) StatusCode() int       { return e.code }
func (e upstreamStatus) IsRequestScoped() bool { return !e.beforeUpload }

// A configured continue rule must not replay an upload on another account.
func (e upstreamStatus) IsRequestStop() bool { return !e.beforeUpload }
func (e upstreamStatus) Error() string       { return "Codex video: " + http.StatusText(e.code) }

func videoFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if local, ok := errors.AsType[turnError](err); ok {
		return local
	}
	if status, ok := errors.AsType[upstreamStatus](err); ok {
		return status
	}
	if status, ok := errors.AsType[interface {
		error
		StatusCode() int
	}](err); ok {
		if code := status.StatusCode(); code >= 400 && code <= 599 {
			return upstreamStatus{code: code}
		}
	}
	return upstreamStatus{code: http.StatusBadGateway}
}
