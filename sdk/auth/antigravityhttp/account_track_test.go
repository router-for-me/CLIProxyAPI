package antigravityhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

const trustedRPC = "https://cloudcode-pa.googleapis.com/v1internal:fetchAvailableModels"

func TestApplyAccountTrack(t *testing.T) {
	for _, tc := range []struct {
		target, host string
		trusted      bool
	}{
		{trustedRPC, "", true},
		{trustedRPC, "DAILY-cloudcode-pa.googleapis.com.:443", true},
		{"https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal/operations/id", "", true},
		{"https://staging.cloudcode-pa.googleapis.com:443/v1internal:loadCodeAssist", "", true},
		{trustedRPC, "example.com", false},
		{trustedRPC, "cloudcode-pa.googleapis.com/elsewhere", false},
		{trustedRPC, "other@daily-cloudcode-pa.googleapis.com", false},
		{"https://other.example/v1internal:rpc", "cloudcode-pa.googleapis.com", false},
		{"http://cloudcode-pa.googleapis.com/v1internal:rpc", "", false},
		{"https://cloudcode-pa.googleapis.com:8443/v1internal:rpc", "", false},
		{"https://cloudcode-pa.googleapis.com.example/v1internal:rpc", "", false},
		{"https://aicode.googleapis.com/v1internal:rpc", "", false},
		{"https://cloudcode-pa.googleapis.com/v1alpha:rpc", "", false},
		{"https://cloudcode-pa.googleapis.com/v1internalFake:rpc", "", false},
		{"https://cloudcode-pa.googleapis.com/v1internal/%2e%2e/v1alpha:rpc", "", false},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.target, nil)
		if tc.host != "" {
			req.Host = tc.host
		}
		injected := ApplyAccountTrack(req, AccountTrackBusiness)
		want := ""
		if tc.trusted {
			want = AccountTrackBusiness
		}
		if got := req.Header.Get(AccountTrackHeader); injected != tc.trusted || got != want {
			t.Errorf("%s Host %q: injected=%v, track=%q, want %q", tc.target, tc.host, injected, got, want)
		}
	}
}

func TestAccountTrackConfiguredOriginIsInitialOnly(t *testing.T) {
	const origin = "https://proxy.example.com:8443"
	for _, path := range []string{"/v1alpha:rpc", "/v1internalFake:rpc", "/v1internal/%2e%2e/v1alpha:rpc"} {
		req := httptest.NewRequest(http.MethodPost, origin+path, nil)
		if ApplyAccountTrackForEndpoint(req, AccountTrackBusiness, origin) {
			t.Errorf("unexpected track for %s", path)
		}
	}
	req := httptest.NewRequest(http.MethodPost, origin+"/v1internal:rpc", nil)
	if !ApplyAccountTrackForEndpoint(req, AccountTrackBusiness, origin) {
		t.Fatal("missing initial track")
	}
	next := req.Clone(t.Context())
	if err := AccountTrackRedirectPolicy(nil)(next, []*http.Request{req}); err != nil {
		t.Fatal(err)
	}
	if next.Header.Get(AccountTrackHeader) != "" {
		t.Fatal("configured origin was trusted on redirect")
	}
}

func TestAccountTrackExplicitAndMissing(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, trustedRPC, nil)
	if ApplyAccountTrack(req, "") || ApplyAccountTrack(req, "invalid") || req.Header.Get(AccountTrackHeader) != "" {
		t.Fatal("unexpected track for missing or invalid metadata")
	}
	req.Header.Set(AccountTrackHeader, "explicit")
	if ApplyAccountTrack(req, AccountTrackConsumer) || req.Header.Get(AccountTrackHeader) != "explicit" {
		t.Fatal("explicit account track was overridden")
	}
}

func TestAccountTrackRedirectPolicy(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, trustedRPC, nil)
	req.Header.Set(AccountTrackHeader, AccountTrackConsumer)
	guard := AccountTrackRedirectPolicy(nil)
	if err := guard(req, make([]*http.Request, 9)); err != nil || req.Header.Get(AccountTrackHeader) != AccountTrackConsumer {
		t.Fatal("trusted redirect lost track or failed early")
	}
	if err := guard(req, make([]*http.Request, 10)); err == nil {
		t.Fatal("default redirect limit was bypassed")
	}
	guard = AccountTrackRedirectPolicy(func(next *http.Request, via []*http.Request) error {
		next.Host = "example.com"
		return nil
	})
	if err := guard(req, nil); err != nil || req.Header.Get(AccountTrackHeader) != "" {
		t.Fatal("redirect policy leaked the track after a Host rewrite")
	}
	req.Header.Set(AccountTrackHeader, AccountTrackConsumer)
	req.Header.Set("X-Other", "keep")
	guard = AccountTrackRedirectPolicy(func(next *http.Request, via []*http.Request) error {
		if next.Header.Get(AccountTrackHeader) != "" || next.Header.Get("X-Other") != "keep" {
			t.Fatal("incorrect headers passed to the existing redirect policy")
		}
		return http.ErrUseLastResponse
	})
	if err := guard(req, nil); err != http.ErrUseLastResponse {
		t.Fatalf("existing no-redirect policy not preserved: %v", err)
	}
}
