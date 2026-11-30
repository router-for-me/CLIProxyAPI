package helps

import (
	"net/http"
	"strconv"
	"testing"
)

func TestClassifyAntigravityRiskSignal(t *testing.T) {
	tosBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://example/appeal"}}]}}`)
	suspByReason := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`)
	suspByID := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PERMISSION_DENIED","metadata":{"service_suspended_enforcement_id":"enf-123"}}]}}`)
	plain403 := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"IAM_PERMISSION_DENIED"}]}}`)

	cases := []struct {
		name       string
		statusCode int
		body       []byte
		finish     string
		want       AntigravityRiskClass
	}{
		{"tos", http.StatusForbidden, tosBody, "", AntigravityRiskTOSViolation},
		{"suspension-reason", http.StatusForbidden, suspByReason, "", AntigravityRiskSuspension},
		{"suspension-id", http.StatusForbidden, suspByID, "", AntigravityRiskSuspension},
		{"plain-403-none", http.StatusForbidden, plain403, "", AntigravityRiskNone},
		{"quota", http.StatusTooManyRequests, nil, "", AntigravityRiskQuota},
		{"content-prohibited", http.StatusOK, nil, "PROHIBITED_CONTENT", AntigravityRiskContentFilter},
		{"content-blocklist", http.StatusOK, nil, "BLOCKLIST", AntigravityRiskContentFilter},
		{"content-recitation-lower", http.StatusOK, nil, "recitation", AntigravityRiskContentFilter},
		{"normal-stop", http.StatusOK, nil, "STOP", AntigravityRiskNone},
		{"empty", http.StatusOK, nil, "", AntigravityRiskNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyAntigravityRiskSignal(tc.statusCode, tc.body, tc.finish); got != tc.want {
				t.Fatalf("classify(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestAntigravityRiskClassAccountNeutral(t *testing.T) {
	if !AntigravityRiskContentFilter.AccountNeutral() {
		t.Fatal("content filter must be account-neutral")
	}
	for _, c := range []AntigravityRiskClass{AntigravityRiskTOSViolation, AntigravityRiskSuspension, AntigravityRiskQuota} {
		if c.AccountNeutral() {
			t.Fatalf("%v must not be account-neutral", c)
		}
	}
}

func TestRecordAntigravityRiskSignal(t *testing.T) {
	const id = "test-account-risk-counter"
	before := AntigravityRiskSignalCount(id, AntigravityRiskQuota)
	RecordAntigravityRiskSignal(id, AntigravityRiskQuota)
	RecordAntigravityRiskSignal(id, AntigravityRiskQuota)
	RecordAntigravityRiskSignal(id, AntigravityRiskNone) // no-op
	if got := AntigravityRiskSignalCount(id, AntigravityRiskQuota); got != before+2 {
		t.Fatalf("count = %d, want %d", got, before+2)
	}
}

func TestRecordAntigravityContentFilterFromPayloadShapes(t *testing.T) {
	cases := map[string]struct {
		payload string
		want    int64
	}{
		"first candidate":       {`{"candidates":[{"finishReason":"SAFETY"}]}`, 1},
		"wrapped later cand":    {`{"response":{"candidates":[{"finishReason":"STOP"},{"finishReason":"PROHIBITED_CONTENT"}]}}`, 1},
		"prompt block":          {`{"response":{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}}`, 1},
		"bare prompt block":     {`{"promptFeedback":{"blockReason":"SAFETY"}}`, 1},
		"both counted once":     {`{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[{"finishReason":"SAFETY"}]}`, 1},
		"normal stop":           {`{"candidates":[{"finishReason":"STOP"}]}`, 0},
		"empty prompt feedback": {`{"promptFeedback":{}}`, 0},
	}
	i := 0
	for name, tc := range cases {
		i++
		id := "shapes-" + strconv.Itoa(i)
		RecordAntigravityContentFilterFromPayload(id, []byte(tc.payload))
		if got := AntigravityRiskSignalCount(id, AntigravityRiskContentFilter); got != tc.want {
			t.Errorf("%s: count = %d, want %d", name, got, tc.want)
		}
	}
}

func TestParseAntigravitySuspensionUnwrapsRPCArray(t *testing.T) {
	body := []byte(`[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}]`)
	if got := ParseAntigravitySuspension(body); got == nil || got.Reason != "ACCOUNT_SUSPENDED" {
		t.Fatalf("array-wrapped suspension not detected: %+v", got)
	}
}
