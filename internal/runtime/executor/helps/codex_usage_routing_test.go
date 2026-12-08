package helps

import "testing"

func TestParseCodexUsageRoutingHeaders(t *testing.T) {
	headers, err := ParseCodexUsageRoutingHeaders([]byte(`{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":25.5,"limit_window_seconds":18000,"reset_at":2000000000},"secondary_window":{"used_percent":70,"limit_window_seconds":604800,"reset_at":2000100000}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"X-Codex-Allowed": "true", "X-Codex-Limit-Reached": "false",
		"X-Codex-Primary-Used-Percent": "25.5", "X-Codex-Primary-Window-Minutes": "300",
		"X-Codex-Secondary-Window-Minutes": "10080", "X-Codex-Secondary-Reset-At": "2000100000",
	} {
		if got := headers.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	for _, invalid := range []string{`{`, `{}`, `{"rate_limit":null}`, `{"rate_limit":{"primary_window":{"used_percent":"bad","limit_window_seconds":604800,"reset_at":2000000000}}}`} {
		if _, err := ParseCodexUsageRoutingHeaders([]byte(invalid)); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	headers, err = ParseCodexUsageRoutingHeaders([]byte(`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":2000000000},"secondary_window":null}}`))
	if err != nil || headers.Get("X-Codex-Primary-Window-Minutes") != "10080" {
		t.Fatalf("single weekly window = %v, %v", headers, err)
	}
}

func TestParseCodexUsageRoutingHeadersKeepsAdditionalPools(t *testing.T) {
	for _, additional := range []string{`[{"limit_name":"GPT-5.3-Codex-Spark","rate_limit":{"allowed":false,"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_at":2000000000}}}]`, `{"GPT-5.3-Codex-Spark":{"rate_limit":{"allowed":false,"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_at":2000000000}}}}`} {
		headers, err := ParseCodexUsageRoutingHeaders([]byte(`{"rate_limit":{"allowed":true},"additional_rate_limits":` + additional + `}`))
		prefix := "X-Codex-Additional-GPT-5.3-Codex-Spark-"
		if err != nil || headers.Get(prefix+"Allowed") != "false" || headers.Get(prefix+"Primary-Used-Percent") != "100" || headers.Get(prefix+"Primary-Window-Minutes") != "300" || headers.Get(prefix+"Primary-Reset-At") != "2000000000" || headers.Get("X-Codex-Allowed") != "true" {
			t.Fatalf("headers=%v err=%v", headers, err)
		}
	}
}
