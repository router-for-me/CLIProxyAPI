package auth

import (
	"context"
	"net/http"
	"testing"
)

func TestShouldRecordCanceledUpstreamErrorTransientTransport502(t *testing.T) {
	transient502 := &Error{
		Code:       ErrorCodeTransientTransport,
		Message:    "upstream malformed stream error",
		HTTPStatus: http.StatusBadGateway,
	}
	if !shouldRecordCanceledUpstreamError("aistudio", transient502) {
		t.Fatal("expected classified transient 502 to be recorded after stream cancellation")
	}

	plain502 := &Error{
		Code:       "upstream_error",
		Message:    "bad gateway",
		HTTPStatus: http.StatusBadGateway,
	}
	if shouldRecordCanceledUpstreamError("aistudio", plain502) {
		t.Fatal("expected unclassified 502 not to be recorded after stream cancellation")
	}

	if shouldRecordCanceledUpstreamError("aistudio", context.Canceled) {
		t.Fatal("expected plain context.Canceled not to be recorded")
	}
	if shouldRecordCanceledUpstreamError("aistudio", context.DeadlineExceeded) {
		t.Fatal("expected context.DeadlineExceeded not to be recorded")
	}
}
