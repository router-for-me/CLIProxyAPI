package helps

import (
	"net/http"
	"testing"
	"time"
)

func TestHelpsIsAntigravityTransientNotFoundErrorWrapper(t *testing.T) {
	generic := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
	if !IsAntigravityTransientNotFoundError(http.StatusNotFound, generic) {
		t.Fatal("IsAntigravityTransientNotFoundError(404, generic) = false, want true")
	}

	explicitModel := []byte(`{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}`)
	if IsAntigravityTransientNotFoundError(http.StatusNotFound, explicitModel) {
		t.Fatal("IsAntigravityTransientNotFoundError(404, explicitModel) = true, want false")
	}

	typedDenial := []byte(`{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND"}]}}`)
	if IsAntigravityTransientNotFoundError(http.StatusNotFound, typedDenial) {
		t.Fatal("IsAntigravityTransientNotFoundError(404, typedDenial) = true, want false")
	}

	if IsAntigravityTransientNotFoundError(http.StatusBadRequest, generic) {
		t.Fatal("IsAntigravityTransientNotFoundError(400, generic) = true, want false")
	}
}

func TestParseRetryDelayPreservesZeroDelayOnErrorObjectOverSiblingArrayDetails(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	payload := []byte(`[{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"90s"}]},{"error":{"code":429,"message":"rate limited","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}]`)

	if got, err := ParseRetryDelayWithHeaders(nil, payload, now); err != nil || got == nil || *got != 0 {
		t.Fatalf("ParseRetryDelayWithHeaders() = (%v, %v), want (0s, nil)", got, err)
	}
	if got, err := ParseLastRetryInfoDelayWithHeaders(nil, payload, now); err != nil || got == nil || *got != 0 {
		t.Fatalf("ParseLastRetryInfoDelayWithHeaders() = (%v, %v), want (0s, nil)", got, err)
	}
	if gotMax := MaxRetryDelayWithHeaders(nil, payload, now); gotMax == nil || *gotMax != 0 {
		t.Fatalf("MaxRetryDelayWithHeaders() = %v, want 0s (selected error object)", gotMax)
	}
	if got404Max := MaxAntigravityNotFoundRetryDelayWithHeaders(nil, payload, now); got404Max == nil || *got404Max != 90*time.Second {
		t.Fatalf("MaxAntigravityNotFoundRetryDelayWithHeaders() = %v, want 90s", got404Max)
	}

	localizedSibling := []byte(`[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Retry in 600s."}]}]`)
	if gotLocalized := MaxAntigravityNotFoundRetryDelayWithHeaders(nil, localizedSibling, now); gotLocalized == nil || *gotLocalized != 600*time.Second {
		t.Fatalf("MaxAntigravityNotFoundRetryDelayWithHeaders(sibling LocalizedMessage) = %v, want 600s", gotLocalized)
	}
	if gotNon404Localized := MaxRetryDelayWithHeaders(nil, localizedSibling, now); gotNon404Localized != nil {
		t.Fatalf("MaxRetryDelayWithHeaders(sibling LocalizedMessage) = %v, want nil (non-404 preserves unwrapped object)", gotNon404Localized)
	}
}
