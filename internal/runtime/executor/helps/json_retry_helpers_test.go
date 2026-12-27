package helps

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestParseRetryDelay_Issue7565Formats(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    time.Duration
		wantErr bool
	}{
		{
			name: "issue 7565 google rpc RetryInfo 2190s",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2190s"}]}}`,
			want: 2190 * time.Second,
		},
		{
			name: "issue 7565 message Please retry in fractional duration",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted. Please retry in 36m41.110635822s."}}`,
			want: 36*time.Minute + 41110635822*time.Nanosecond,
		},
		{
			name: "message with earlier word after still finds retry in duration",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded after multiple requests. Please retry in 36m41.110635822s."}}`,
			want: 36*time.Minute + 41110635822*time.Nanosecond,
		},
		{
			name: "uppercase duration units in message are accepted",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota will reset after 1H2M3S."}}`,
			want: time.Hour + 2*time.Minute + 3*time.Second,
		},
		{
			name: "uppercase retry in duration units are accepted",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 36M41.5S."}}`,
			want: 36*time.Minute + 41*time.Second + 500*time.Millisecond,
		},
		{
			name: "array wrapped google rpc RetryInfo",
			body: `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2190s"}]}}]`,
			want: 2190 * time.Second,
		},
		{
			name: "malformed RetryInfo falls back to ErrorInfo quotaResetDelay",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"not-a-duration"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"120s"}}]}}`,
			want: 120 * time.Second,
		},
		{
			name: "zero RetryInfo preserved for legacy ParseRetryDelay callers",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`,
			want: 0,
		},
		{
			name: "zero quotaResetDelay preserved for legacy ParseRetryDelay callers",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"0s"}}]}}`,
			want: 0,
		},
		{
			name: "zero message duration preserved for legacy ParseRetryDelay callers",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Your quota will reset after 0s."}}`,
			want: 0,
		},
		{
			name:    "negative RetryInfo without fallback fails",
			body:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"-5s"}]}}`,
			wantErr: true,
		},
		{
			name:    "word starting with unit letter after number does not false-match",
			body:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Failed after 3models or retry in 2steps."}}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, errParse := ParseRetryDelay([]byte(tc.body))
			if tc.wantErr {
				if errParse == nil && got != nil {
					t.Fatalf("ParseRetryDelay() = %v, nil; want error", *got)
				}
				return
			}
			if errParse != nil {
				t.Fatalf("ParseRetryDelay() error = %v", errParse)
			}
			if got == nil || *got != tc.want {
				t.Fatalf("ParseRetryDelay() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseGoogleRetryAfter_PrecedenceAndHeaders(t *testing.T) {
	now := time.Date(2026, 11, 15, 15, 8, 53, 0, time.UTC)
	futureHTTPDate := now.Add(2190 * time.Second).UTC().Format(http.TimeFormat)
	pastHTTPDate := now.Add(-10 * time.Second).UTC().Format(http.TimeFormat)

	wantDuration := func(d time.Duration) *time.Duration {
		return &d
	}

	tests := []struct {
		name    string
		status  int
		headers http.Header
		body    string
		want    *time.Duration
	}{
		{
			name:    "non-429 ignores Retry-After and RetryInfo",
			status:  http.StatusServiceUnavailable,
			headers: http.Header{"Retry-After": []string{"2190"}},
			body:    `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2190s"}]}}`,
			want:    nil,
		},
		{
			name:    "structured RetryInfo wins over Retry-After header and message",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"60"}},
			body:    `{"error":{"code":429,"message":"Please retry in 10s.","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2190s"}]}}`,
			want:    wantDuration(2190 * time.Second),
		},
		{
			name:    "zero RetryInfo falls back to positive Retry-After header",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"2190"}},
			body:    `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`,
			want:    wantDuration(2190 * time.Second),
		},
		{
			name:    "zero RetryInfo alone yields nil for Gemini",
			status:  http.StatusTooManyRequests,
			headers: nil,
			body:    `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`,
			want:    nil,
		},
		{
			name:    "Retry-After header wins over unstructured message text",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"2190"}},
			body:    `{"error":{"code":429,"message":"Please retry in 36m41.110635822s."}}`,
			want:    wantDuration(2190 * time.Second),
		},
		{
			name:    "lowercase retry-after header key honored",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"retry-after": []string{"2190"}},
			body:    `{"error":{"code":429}}`,
			want:    wantDuration(2190 * time.Second),
		},
		{
			name:    "future HTTP-date Retry-After honored",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{futureHTTPDate}},
			body:    `{"error":{"code":429}}`,
			want:    wantDuration(2190 * time.Second),
		},
		{
			name:    "zero Retry-After without body hint yields nil",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"0"}},
			body:    `{"error":{"code":429}}`,
			want:    nil,
		},
		{
			name:    "past HTTP-date Retry-After falls back to uppercase message duration",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{pastHTTPDate}},
			body:    `{"error":{"code":429,"message":"Please retry in 1M30S."}}`,
			want:    wantDuration(90 * time.Second),
		},
		{
			name:    "invalid Retry-After yields nil when body has no hint",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"soon"}},
			body:    `{"error":{"code":429,"message":"Rate limited."}}`,
			want:    nil,
		},
		{
			name:    "huge Retry-After seconds clamps to MaxInt64",
			status:  http.StatusTooManyRequests,
			headers: http.Header{"Retry-After": []string{"18446744074"}},
			body:    `{"error":{"code":429}}`,
			want:    wantDuration(time.Duration(math.MaxInt64)),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseGoogleRetryAfter(tc.status, tc.headers, []byte(tc.body), now)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("ParseGoogleRetryAfter() = %v, want nil", *got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("ParseGoogleRetryAfter() = %v, want %v", got, *tc.want)
			}
		})
	}
}

func TestParseRetryDelayWithHeaders_FallbackAndPrecedence(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 30, 0, 0, time.UTC)
	futureHTTPDate := now.Add(45 * time.Second).UTC().Format(http.TimeFormat)
	pastHTTPDate := now.Add(-15 * time.Second).UTC().Format(http.TimeFormat)

	tests := []struct {
		name    string
		headers http.Header
		body    string
		want    time.Duration
		wantErr bool
	}{
		{
			name:    "body RetryInfo wins over Retry-After header",
			headers: http.Header{"Retry-After": []string{"45"}},
			body:    `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"}]}}`,
			want:    12 * time.Second,
		},
		{
			name:    "body zero RetryInfo preserved over Retry-After header",
			headers: http.Header{"Retry-After": []string{"45"}},
			body:    `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`,
			want:    0,
		},
		{
			name:    "body message duration wins over Retry-After header",
			headers: http.Header{"Retry-After": []string{"45"}},
			body:    `{"error":{"code":429,"message":"Your quota will reset after 1h43m56s."}}`,
			want:    time.Hour + 43*time.Minute + 56*time.Second,
		},
		{
			name:    "delta-seconds Retry-After fallback when body lacks delay",
			headers: http.Header{"Retry-After": []string{"45"}},
			body:    `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			want:    45 * time.Second,
		},
		{
			name:    "lowercase retry-after header key honored on empty body",
			headers: http.Header{"retry-after": []string{"30"}},
			body:    "",
			want:    30 * time.Second,
		},
		{
			name:    "future HTTP-date Retry-After fallback",
			headers: http.Header{"Retry-After": []string{futureHTTPDate}},
			body:    `{"error":{"code":429,"message":"Too many requests."}}`,
			want:    45 * time.Second,
		},
		{
			name:    "huge Retry-After seconds clamps to MaxInt64",
			headers: http.Header{"Retry-After": []string{"18446744074"}},
			body:    `{"error":{"code":429}}`,
			want:    time.Duration(math.MaxInt64),
		},
		{
			name:    "zero Retry-After preserved for Antigravity when body has no delay",
			headers: http.Header{"Retry-After": []string{"0"}},
			body:    `{"error":{"code":429}}`,
			want:    0,
		},
		{
			name:    "negative Retry-After yields error when body has no delay",
			headers: http.Header{"Retry-After": []string{"-10"}},
			body:    `{"error":{"code":429}}`,
			wantErr: true,
		},
		{
			name:    "past HTTP-date Retry-After yields error when body has no delay",
			headers: http.Header{"Retry-After": []string{pastHTTPDate}},
			body:    `{"error":{"code":429}}`,
			wantErr: true,
		},
		{
			name:    "malformed Retry-After yields error when body has no delay",
			headers: http.Header{"Retry-After": []string{"soon"}},
			body:    `{"error":{"code":429}}`,
			wantErr: true,
		},
		{
			name:    "nil headers and body without hint yields error",
			headers: nil,
			body:    `{"error":{"code":429}}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, errParse := ParseRetryDelayWithHeaders(tc.headers, []byte(tc.body), now)
			if tc.wantErr {
				if errParse == nil {
					t.Fatalf("ParseRetryDelayWithHeaders() error = nil (got=%v), want error", got)
				}
				if got != nil {
					t.Fatalf("ParseRetryDelayWithHeaders() = %v, err=%v; want nil duration", *got, errParse)
				}
				return
			}
			if errParse != nil {
				t.Fatalf("ParseRetryDelayWithHeaders() error = %v", errParse)
			}
			if got == nil || *got != tc.want {
				t.Fatalf("ParseRetryDelayWithHeaders() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRetryDelayTruncatedKeyAtEOF(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{
			name: "unclosed retryDelay key at EOF",
			raw:  `{"error":{"details":[{"retryDelay`,
			want: true,
		},
		{
			name: "unclosed quotaResetDelay key at EOF",
			raw:  `{"error":{"details":[{"quotaResetDelay`,
			want: true,
		},
		{
			name: "unclosed quotaResetDelay key after comma and space at EOF",
			raw:  `{"error":{"details":[{"a":1, "quotaResetDelay`,
			want: true,
		},
		{
			name: "unclosed retryDelay key after comma at EOF",
			raw:  `{"error":{"details":[{"a":1,"retryDelay`,
			want: true,
		},
		{
			name: "truncated retryDelay array element after comma does not trigger",
			raw:  `{"error":{"details":["diagnostic","retryDelay`,
			want: false,
		},
		{
			name: "truncated quotaResetDelay array element after comma does not trigger",
			raw:  `{"error":{"details":["diagnostic", "quotaResetDelay`,
			want: false,
		},
		{
			name: "truncated retryDelay key after string containing bracket triggers",
			raw:  `{"error":{"message":"unmatched [ bracket","retryDelay`,
			want: true,
		},
		{
			name: "unclosed retryDelay key after comma and newline at EOF",
			raw:  "{\"error\":{\"details\":[{\"a\":1,\n  \"retryDelay",
			want: true,
		},
		{
			name: "truncated retryDelay value after colon does not trigger",
			raw:  `{"error":{"message":"retryDelay`,
			want: false,
		},
		{
			name: "truncated quotaResetDelay value after colon does not trigger",
			raw:  `{"error":{"message":"quotaResetDelay`,
			want: false,
		},
		{
			name: "unclosed retryDelay key with trailing whitespace at EOF",
			raw:  "{\"error\":{\"details\":[{\"retryDelay  \n",
			want: true,
		},
		{
			name: "unclosed quotaResetDelay key with trailing whitespace at EOF",
			raw:  "{\"error\":{\"details\":[{\"quotaResetDelay \r\n",
			want: true,
		},
		{
			name: "escaped retryDelay quote inside message at EOF does not trigger",
			raw:  `{"error":{"message":"debug \"retryDelay`,
			want: false,
		},
		{
			name: "unrelated key with retryDelay prefix does not trigger",
			raw:  `{"error":{"details":[{"retryDelayExtra":"2s"`,
			want: false,
		},
		{
			name: "null retryDelay followed by truncated quotaResetDelay triggers",
			raw:  `{"error":{"details":[{"retryDelay":null,"quotaResetDelay":"999`,
			want: true,
		},
		{
			name: "valid retryDelay and null quotaResetDelay with truncated unrelated key stays false",
			raw:  `{"error":{"details":[{"retryDelay":"2s","quotaResetDelay":null,"other":"trunc`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExceedsAntigravityRetryDelayCeiling(nil, []byte(tc.raw), now); got != tc.want {
				t.Fatalf("ExceedsAntigravityRetryDelayCeiling(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}

	t.Run("large repeated-key input completes in single linear pass", func(t *testing.T) {
		const repeats = 20000
		var b strings.Builder
		b.Grow(repeats*24 + 64)
		b.WriteString(`{"error":{"details":[`)
		for i := 0; i < repeats; i++ {
			b.WriteString(`{"retryDelay":"2s"},`)
		}
		prefix := b.String()

		benign := prefix + `{"other":"trunc`
		if hasTruncatedRetryDelayKey(benign) {
			t.Fatal("hasTruncatedRetryDelayKey(large benign repeated keys) = true, want false")
		}

		truncated := prefix + `{"quotaResetDelay":"999`
		if !hasTruncatedRetryDelayKey(truncated) {
			t.Fatal("hasTruncatedRetryDelayKey(large repeated keys + truncated tail) = false, want true")
		}

		unclosedKey := prefix + `{"retryDelay`
		if !hasTruncatedRetryDelayKey(unclosedKey) {
			t.Fatal("hasTruncatedRetryDelayKey(large repeated keys + unclosed key) = false, want true")
		}
	})
}

func TestParseRetryAfterHeaderDuration_RetryAfterMSPrecedence(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	t.Run("retry-after-ms takes precedence over Retry-After", func(t *testing.T) {
		hdr := http.Header{}
		hdr.Set("Retry-After-Ms", "1500")
		hdr.Set("Retry-After", "10")
		d, errParse := ParseRetryDelayWithHeaders(hdr, nil, now)
		if errParse != nil || d == nil {
			t.Fatalf("ParseRetryDelayWithHeaders() = (%v, %v), want 1500ms", d, errParse)
		}
		if *d != 1500*time.Millisecond {
			t.Fatalf("delay = %v, want 1500ms", *d)
		}
	})

	t.Run("non-canonical lowercase retry-after-ms map key is honored", func(t *testing.T) {
		hdr := http.Header{
			"retry-after-ms": []string{"250"},
			"Retry-After":    []string{"30"},
		}
		d := parseRetryAfterHeaderDuration(hdr, now, true)
		if d == nil || *d != 250*time.Millisecond {
			t.Fatalf("delay = %v, want 250ms", d)
		}
	})

	t.Run("zero retry-after-ms respects allowZeroSeconds and falls back when disallowed", func(t *testing.T) {
		hdr := http.Header{
			"retry-after-ms": []string{"0"},
			"Retry-After":    []string{"5"},
		}
		if d := parseRetryAfterHeaderDuration(hdr, now, true); d == nil || *d != 0 {
			t.Fatalf("allowZero=true delay = %v, want 0", d)
		}
		if d := parseRetryAfterHeaderDuration(hdr, now, false); d == nil || *d != 5*time.Second {
			t.Fatalf("allowZero=false delay = %v, want fallback 5s", d)
		}
	})

	t.Run("invalid or negative retry-after-ms falls back to Retry-After", func(t *testing.T) {
		for _, bad := range []string{"-100", "abc", "1.5"} {
			hdr := http.Header{}
			hdr.Set("Retry-After-Ms", bad)
			hdr.Set("Retry-After", "7")
			d := parseRetryAfterHeaderDuration(hdr, now, true)
			if d == nil || *d != 7*time.Second {
				t.Fatalf("retry-after-ms=%q delay = %v, want fallback 7s", bad, d)
			}
		}
	})
}

func TestGoogleStructuredRetryDelay_SnakeCaseProtoJSON(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("ParseRetryDelay and ParseRetryDelayWithHeaders honor snake_case retry_delay and quota_reset_delay", func(t *testing.T) {
		tests := []struct {
			name string
			body string
			want time.Duration
		}{
			{
				name: "RetryInfo retry_delay",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"250s"}]}}`,
				want: 250 * time.Second,
			},
			{
				name: "RetryInfo zero retry_delay preserved",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"0s"}]}}`,
				want: 0,
			},
			{
				name: "ErrorInfo metadata.quota_reset_delay",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_reset_delay":"300s"}}]}}`,
				want: 300 * time.Second,
			},
			{
				name: "ErrorInfo zero metadata.quota_reset_delay preserved",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_reset_delay":"0s"}}]}}`,
				want: 0,
			},
			{
				name: "array wrapped response.error retry_delay",
				body: `[{"response":{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"45s"}]}}}]`,
				want: 45 * time.Second,
			},
			{
				name: "empty camelCase retryDelay falls back to retry_delay",
				body: `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"","retry_delay":"90s"}]}}`,
				want: 90 * time.Second,
			},
			{
				name: "malformed camelCase retryDelay falls back to retry_delay",
				body: `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"invalid","retry_delay":"75s"}]}}`,
				want: 75 * time.Second,
			},
			{
				name: "empty camelCase quotaResetDelay falls back to quota_reset_delay",
				body: `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"","quota_reset_delay":"180s"}}]}}`,
				want: 180 * time.Second,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got, errParse := ParseRetryDelay([]byte(tc.body))
				if errParse != nil || got == nil || *got != tc.want {
					t.Fatalf("ParseRetryDelay() = (%v, %v), want %v", got, errParse, tc.want)
				}
				gotHdr, errHdr := ParseRetryDelayWithHeaders(nil, []byte(tc.body), now)
				if errHdr != nil || gotHdr == nil || *gotHdr != tc.want {
					t.Fatalf("ParseRetryDelayWithHeaders() = (%v, %v), want %v", gotHdr, errHdr, tc.want)
				}
			})
		}
	})

	t.Run("ParseGoogleRetryAfter honors snake_case retry_delay and quota_reset_delay", func(t *testing.T) {
		bodyRetry := []byte(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"250s"}]}}`)
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, bodyRetry, now); got == nil || *got != 250*time.Second {
			t.Fatalf("ParseGoogleRetryAfter(retry_delay) = %v, want 250s", got)
		}

		bodyQuota := []byte(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quota_reset_delay":"180s"}}]}}`)
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, bodyQuota, now); got == nil || *got != 180*time.Second {
			t.Fatalf("ParseGoogleRetryAfter(quota_reset_delay) = %v, want 180s", got)
		}

		bodyZero := []byte(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"0s"}]}}`)
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, bodyZero, now); got != nil {
			t.Fatalf("ParseGoogleRetryAfter(zero retry_delay) = %v, want nil", *got)
		}
	})

	t.Run("ParseLastRetryInfoDelayWithHeaders honors snake_case retry_delay and quota_reset_delay", func(t *testing.T) {
		bodyMulti := []byte(`{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"3s"}]}}`)
		got, errParse := ParseLastRetryInfoDelayWithHeaders(nil, bodyMulti, now)
		if errParse != nil || got == nil || *got != 3*time.Second {
			t.Fatalf("ParseLastRetryInfoDelayWithHeaders(multi) = (%v, %v), want 3s", got, errParse)
		}

		bodyQuota := []byte(`{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quota_reset_delay":"25s"}}]}}`)
		gotQuota, errQuota := ParseLastRetryInfoDelayWithHeaders(nil, bodyQuota, now)
		if errQuota != nil || gotQuota == nil || *gotQuota != 25*time.Second {
			t.Fatalf("ParseLastRetryInfoDelayWithHeaders(quota_reset_delay) = (%v, %v), want 25s", gotQuota, errQuota)
		}
	})

	t.Run("MaxRetryDelayWithHeaders and ExceedsAntigravityRetryDelayCeiling honor snake_case in valid and truncated JSON", func(t *testing.T) {
		validCases := []struct {
			name        string
			body        string
			wantMax     time.Duration
			wantExceeds bool
		}{
			{
				name:        "RetryInfo retry_delay exceeding 240s",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"241s"}]}}`,
				wantMax:     241 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "ErrorInfo metadata.quota_reset_delay exceeding 240s",
				body:        `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quota_reset_delay":"250s"}}]}}`,
				wantMax:     250 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "RetryInfo camelCase takes precedence over snake_case on same detail",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"5s","retry_delay":"250s"}]}}`,
				wantMax:     5 * time.Second,
				wantExceeds: false,
			},
			{
				name:        "ErrorInfo camelCase takes precedence over snake_case on same detail",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"5s","quota_reset_delay":"250s"}}]}}`,
				wantMax:     5 * time.Second,
				wantExceeds: false,
			},
			{
				name:        "RetryInfo empty camelCase falls back to snake_case",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"","retry_delay":"250s"}]}}`,
				wantMax:     250 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "ErrorInfo empty camelCase falls back to snake_case",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"","quota_reset_delay":"250s"}}]}}`,
				wantMax:     250 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "multiple detail entries with camelCase and snake_case still take max",
				body:        `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"5s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"250s"}]}}`,
				wantMax:     250 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "truncated JSON with complete snake_case retry_delay exceeding 240s",
				body:        `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retry_delay":"300s"}`,
				wantMax:     300 * time.Second,
				wantExceeds: true,
			},
			{
				name:        "truncated JSON with complete snake_case quota_reset_delay exceeding 240s",
				body:        `{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quota_reset_delay":"300s"}`,
				wantMax:     300 * time.Second,
				wantExceeds: true,
			},
		}

		for _, tc := range validCases {
			t.Run(tc.name, func(t *testing.T) {
				gotMax := MaxRetryDelayWithHeaders(nil, []byte(tc.body), now)
				if gotMax == nil || *gotMax != tc.wantMax {
					t.Fatalf("MaxRetryDelayWithHeaders() = %v, want %v", gotMax, tc.wantMax)
				}
				if gotExceeds := ExceedsAntigravityRetryDelayCeiling(nil, []byte(tc.body), now); gotExceeds != tc.wantExceeds {
					t.Fatalf("ExceedsAntigravityRetryDelayCeiling() = %v, want %v", gotExceeds, tc.wantExceeds)
				}
			})
		}

		truncatedCases := []struct {
			name string
			raw  string
			want bool
		}{
			{
				name: "unclosed retry_delay key at EOF",
				raw:  `{"error":{"details":[{"retry_delay`,
				want: true,
			},
			{
				name: "unclosed quota_reset_delay key at EOF",
				raw:  `{"error":{"details":[{"quota_reset_delay`,
				want: true,
			},
			{
				name: "truncated retry_delay value at EOF",
				raw:  `{"error":{"details":[{"retry_delay":"999`,
				want: true,
			},
			{
				name: "truncated quota_reset_delay value at EOF",
				raw:  `{"error":{"details":[{"quota_reset_delay":"999`,
				want: true,
			},
			{
				name: "valid short retry_delay and null quota_reset_delay with unrelated truncated key stays false",
				raw:  `{"error":{"details":[{"retry_delay":"2s","quota_reset_delay":null,"other":"trunc`,
				want: false,
			},
		}

		for _, tc := range truncatedCases {
			t.Run(tc.name, func(t *testing.T) {
				if got := ExceedsAntigravityRetryDelayCeiling(nil, []byte(tc.raw), now); got != tc.want {
					t.Fatalf("ExceedsAntigravityRetryDelayCeiling(%q) = %v, want %v", tc.raw, got, tc.want)
				}
			})
		}
	})
}

func TestParseRetryDelay_MultiElementRPCArray(t *testing.T) {
	now := time.Unix(1700000000, 0)

	retryInfoArr := []byte(`[{"candidates":[]},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"45s"}]}}]`)
	if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, retryInfoArr, now); got == nil || *got != 45*time.Second {
		t.Fatalf("ParseGoogleRetryAfter(arr[1] RetryInfo) = %v, want 45s", got)
	}
	if got, errParse := ParseRetryDelay(retryInfoArr); errParse != nil || got == nil || *got != 45*time.Second {
		t.Fatalf("ParseRetryDelay(arr[1] RetryInfo) = (%v, %v), want (45s, nil)", got, errParse)
	}

	lastRetryInfoArr := []byte(`[{"candidates":[]},{"response":{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"10s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"25s"}]}}}]`)
	if got, errParse := ParseLastRetryInfoDelayWithHeaders(nil, lastRetryInfoArr, now); errParse != nil || got == nil || *got != 25*time.Second {
		t.Fatalf("ParseLastRetryInfoDelayWithHeaders(arr[1] response.error) = (%v, %v), want (25s, nil)", got, errParse)
	}

	msgArr := []byte(`[{"candidates":[]},{"error":{"code":429,"message":"Quota exceeded. Please retry in 15s."}}]`)
	if got, errParse := ParseRetryDelay(msgArr); errParse != nil || got == nil || *got != 15*time.Second {
		t.Fatalf("ParseRetryDelay(arr[1] message) = (%v, %v), want (15s, nil)", got, errParse)
	}

	codeZeroThenRetryInfo := []byte(`[{"error":{"code":0}},{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"50s"}]}}]`)
	if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, codeZeroThenRetryInfo, now); got == nil || *got != 50*time.Second {
		t.Fatalf("ParseGoogleRetryAfter(code 0 then RetryInfo) = %v, want 50s", got)
	}
	if got, errParse := ParseRetryDelay(codeZeroThenRetryInfo); errParse != nil || got == nil || *got != 50*time.Second {
		t.Fatalf("ParseRetryDelay(code 0 then RetryInfo) = (%v, %v), want (50s, nil)", got, errParse)
	}

	completeShortThenTruncatedLong := []byte(`[{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}]}},{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}`)
	if gotMax := MaxRetryDelayWithHeaders(nil, completeShortThenTruncatedLong, now); gotMax == nil || *gotMax != 300*time.Second {
		t.Fatalf("MaxRetryDelayWithHeaders(complete 2s then truncated 300s) = %v, want 300s", gotMax)
	}
}

func TestParseRetryDelay_ResetsInAndLocalizedMessage(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	wantDelay := time.Hour + 19*time.Minute + 6*time.Second
	hdrShort := http.Header{"Retry-After": []string{"8"}}

	payloadA := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 1h19m6s."}}`)
	payloadB := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}`)
	payloadBSingularUpper := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Reset in 1H19M6S."}]}}`)
	payloadBArrayWrapped := []byte(`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}]`)
	payloadBResponseWrapped := []byte(`{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}}`)
	payloadBMultiLocalized := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached."},{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Resets in 1h19m6s."}]}}`)

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{name: "error.message Resets in", body: payloadA},
		{name: "LocalizedMessage Resets in", body: payloadB},
		{name: "LocalizedMessage singular Reset in uppercase", body: payloadBSingularUpper},
		{name: "array wrapped LocalizedMessage Resets in", body: payloadBArrayWrapped},
		{name: "response.error wrapped LocalizedMessage Resets in", body: payloadBResponseWrapped},
		{name: "multiple LocalizedMessage entries fall through to duration", body: payloadBMultiLocalized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errParse := ParseRetryDelay(tc.body)
			if errParse != nil || got == nil || *got != wantDelay {
				t.Fatalf("ParseRetryDelay() = (%v, %v), want (%v, nil)", got, errParse, wantDelay)
			}
			gotWithHdr, errHdr := ParseRetryDelayWithHeaders(hdrShort, tc.body, now)
			if errHdr != nil || gotWithHdr == nil || *gotWithHdr != wantDelay {
				t.Fatalf("ParseRetryDelayWithHeaders(Retry-After: 8) = (%v, %v), want (%v, nil)", gotWithHdr, errHdr, wantDelay)
			}
			gotLast, errLast := ParseLastRetryInfoDelayWithHeaders(hdrShort, tc.body, now)
			if errLast != nil || gotLast == nil || *gotLast != wantDelay {
				t.Fatalf("ParseLastRetryInfoDelayWithHeaders(Retry-After: 8) = (%v, %v), want (%v, nil)", gotLast, errLast, wantDelay)
			}
			gotMax := MaxRetryDelayWithHeaders(hdrShort, tc.body, now)
			if gotMax == nil || *gotMax != wantDelay {
				t.Fatalf("MaxRetryDelayWithHeaders(Retry-After: 8) = %v, want %v", gotMax, wantDelay)
			}
			if !ExceedsAntigravityRetryDelayCeiling(hdrShort, tc.body, now) {
				t.Fatalf("ExceedsAntigravityRetryDelayCeiling(Retry-After: 8) = false, want true")
			}
		})
	}

	t.Run("MaxRetryDelayWithHeaders picks longer LocalizedMessage over shorter error.message", func(t *testing.T) {
		body := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Please retry in 5s.","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}`)
		gotMax := MaxRetryDelayWithHeaders(hdrShort, body, now)
		if gotMax == nil || *gotMax != wantDelay {
			t.Fatalf("MaxRetryDelayWithHeaders() = %v, want %v", gotMax, wantDelay)
		}
		if !ExceedsAntigravityRetryDelayCeiling(hdrShort, body, now) {
			t.Fatalf("ExceedsAntigravityRetryDelayCeiling() = false, want true")
		}
	})

	t.Run("truncated JSON with Resets in triggers ceiling", func(t *testing.T) {
		body := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","message":"Individual quota reached. Resets in 1h19m6s."`)
		gotMax := MaxRetryDelayWithHeaders(hdrShort, body, now)
		if gotMax == nil || *gotMax != wantDelay {
			t.Fatalf("MaxRetryDelayWithHeaders(truncated) = %v, want %v", gotMax, wantDelay)
		}
		if !ExceedsAntigravityRetryDelayCeiling(hdrShort, body, now) {
			t.Fatalf("ExceedsAntigravityRetryDelayCeiling(truncated) = false, want true")
		}
	})

	t.Run("ParseGoogleRetryAfter preserves Retry-After header priority and falls back to LocalizedMessage", func(t *testing.T) {
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, hdrShort, payloadB, now); got == nil || *got != 8*time.Second {
			t.Fatalf("ParseGoogleRetryAfter(hdr=8, payloadB) = %v, want 8s", got)
		}
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, payloadB, now); got == nil || *got != wantDelay {
			t.Fatalf("ParseGoogleRetryAfter(nil hdr, payloadB) = %v, want %v", got, wantDelay)
		}
	})

	t.Run("zero duration and non-duration edge cases for resets in", func(t *testing.T) {
		zeroBody := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","message":"Individual quota reached. Resets in 0s."}]}}`)
		if got, errParse := ParseRetryDelay(zeroBody); errParse != nil || got == nil || *got != 0 {
			t.Fatalf("ParseRetryDelay(zero LocalizedMessage) = (%v, %v), want (0s, nil)", got, errParse)
		}
		if got := ParseGoogleRetryAfter(http.StatusTooManyRequests, nil, zeroBody, now); got != nil {
			t.Fatalf("ParseGoogleRetryAfter(zero LocalizedMessage) = %v, want nil", *got)
		}

		invalidWord := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota resets in 2steps or reset in 3models."}}`)
		if got, errParse := ParseRetryDelay(invalidWord); errParse == nil || got != nil {
			t.Fatalf("ParseRetryDelay(non-duration unit word) = (%v, %v), want error", got, errParse)
		}
	})
}
