package antigravity

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestBuildAuthURLIncludesAICodeScope(t *testing.T) {
	parsedURL, err := url.Parse(NewAntigravityAuth(nil, nil).BuildAuthURL("state", "http://localhost/callback"))
	if err != nil {
		t.Fatalf("parse auth URL: %v", err)
	}

	for _, scope := range strings.Fields(parsedURL.Query().Get("scope")) {
		if scope == "https://www.googleapis.com/auth/aicode" {
			return
		}
	}
	t.Fatalf("authorization URL scope does not include %q", "https://www.googleapis.com/auth/aicode")
}

func TestFetchProjectIDFromLoadCodeAssist(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
			t.Fatalf("unexpected request URL: %s", req.URL.String())
		}
		assertLoadCodeAssistHeaders(t, req)
		assertJSONContains(t, req, `"ideType":"ANTIGRAVITY"`)
		return jsonResponse(`{"cloudaicompanionProject":"cogent-snow-4mnnp"}`), nil
	})})

	projectID, err := auth.FetchProjectID(context.Background(), "access-token")
	if err != nil {
		t.Fatalf("FetchProjectID error: %v", err)
	}
	if projectID != "cogent-snow-4mnnp" {
		t.Fatalf("projectID = %q", projectID)
	}
}

func TestFetchProjectIDFallsBackToDailyOnboardUser(t *testing.T) {
	var sawOnboard bool
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			assertLoadCodeAssistHeaders(t, req)
			return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
			sawOnboard = true
			assertOnboardUserHeaders(t, req)
			assertJSONContains(t, req, `"tierId":"free-tier"`)
			assertJSONContains(t, req, `"ideType":"ANTIGRAVITY"`)
			assertJSONNotContains(t, req, `"ideName"`)
			assertJSONNotContains(t, req, `"ideVersion"`)
			assertJSONNotContains(t, req, `"tier_id"`)
			assertJSONNotContains(t, req, `"ide_type"`)
			return jsonResponse(`{
				"done": true,
				"response": {
					"cloudaicompanionProject": {
						"id": "cogent-snow-4mnnp",
						"name": "cogent-snow-4mnnp",
						"projectNumber": "22597072101"
					}
				}
			}`), nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL.String())
			return nil, nil
		}
	})})

	projectID, err := auth.FetchProjectID(context.Background(), "access-token")
	if err != nil {
		t.Fatalf("FetchProjectID error: %v", err)
	}
	if !sawOnboard {
		t.Fatalf("expected onboardUser fallback")
	}
	if projectID != "cogent-snow-4mnnp" {
		t.Fatalf("projectID = %q", projectID)
	}
}

func TestFetchProjectIDUpstreamForbiddenReturnsStatus403(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"The caller does not have permission"}}`)),
		}, nil
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	if err == nil {
		t.Fatalf("expected error from 403 response")
	}
	type statusCoder interface {
		StatusCode() int
	}
	sc, ok := err.(statusCoder)
	if !ok || sc.StatusCode() != http.StatusForbidden {
		t.Fatalf("expected status code %d, got %T (%v)", http.StatusForbidden, err, err)
	}
}

func assertLoadCodeAssistHeaders(t *testing.T, req *http.Request) {
	t.Helper()
	if got := req.Header.Get("Authorization"); got != "Bearer access-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := req.Header.Get("Accept"); got != "" {
		t.Fatalf("Accept = %q, want omitted", got)
	}
	if got := req.Header.Get("X-Goog-Api-Client"); got != "" {
		t.Fatalf("X-Goog-Api-Client = %q, want empty", got)
	}
	userAgent := req.Header.Get("User-Agent")
	if !strings.HasPrefix(userAgent, "antigravity/hub/") {
		t.Fatalf("User-Agent = %q", userAgent)
	}
	if strings.Contains(userAgent, "google-api-nodejs-client/") {
		t.Fatalf("User-Agent = %q", userAgent)
	}
}

func assertOnboardUserHeaders(t *testing.T, req *http.Request) {
	t.Helper()
	if got := req.Header.Get("Authorization"); got != "Bearer access-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := req.Header.Get("Accept"); got != "" {
		t.Fatalf("Accept = %q, want omitted", got)
	}
	if got := req.Header.Get("X-Goog-Api-Client"); got != "" {
		t.Fatalf("X-Goog-Api-Client = %q, want empty", got)
	}
	userAgent := req.Header.Get("User-Agent")
	if !strings.HasPrefix(userAgent, "antigravity/hub/") {
		t.Fatalf("User-Agent = %q", userAgent)
	}
	if strings.Contains(userAgent, "google-api-nodejs-client/") {
		t.Fatalf("User-Agent = %q, want pure-Go Hub UA without nodejs suffix", userAgent)
	}
}

func assertJSONContains(t *testing.T, req *http.Request, want string) {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	bodyText := string(body)
	req.Body = io.NopCloser(strings.NewReader(bodyText))
	if !strings.Contains(bodyText, want) {
		t.Fatalf("body missing %s: %s", want, bodyText)
	}
}

func assertJSONNotContains(t *testing.T, req *http.Request, forbidden string) {
	t.Helper()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	bodyText := string(body)
	req.Body = io.NopCloser(strings.NewReader(bodyText))
	if strings.Contains(bodyText, forbidden) {
		t.Fatalf("body unexpectedly contains %s: %s", forbidden, bodyText)
	}
}

func TestNewAntigravityAuthUsesIsolatedHTTP11NoALPNTransport(t *testing.T) {
	auth := NewAntigravityAuth(nil, nil)
	if auth == nil || auth.httpClient == nil {
		t.Fatal("expected non-nil default httpClient")
	}
	tr, ok := auth.httpClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("default transport = %T, want *http.Transport", auth.httpClient.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("default transport must be cloned, not shared with http.DefaultTransport")
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want non-nil empty map", tr.TLSNextProto)
	}
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 0 {
		t.Fatalf("TLSClientConfig.NextProtos = %#v, want empty", tr.TLSClientConfig)
	}
	if tr.MaxIdleConnsPerHost != -1 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want -1", tr.MaxIdleConnsPerHost)
	}

	var advertisedALPN []string
	var negotiatedProto string
	var reqProto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqProto = r.Proto
		if r.TLS != nil {
			negotiatedProto = r.TLS.NegotiatedProtocol
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	origGetConfig := srv.TLS.GetConfigForClient
	srv.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		advertisedALPN = append([]string(nil), hello.SupportedProtos...)
		if origGetConfig != nil {
			return origGetConfig(hello)
		}
		return nil, nil
	}

	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	defer tr.CloseIdleConnections()

	resp, errDo := auth.httpClient.Get(srv.URL)
	if errDo != nil {
		t.Fatalf("GET test TLS server: %v", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
	}()

	if len(advertisedALPN) != 0 {
		t.Fatalf("ClientHello ALPN = %v, want empty (no ALPN)", advertisedALPN)
	}
	if reqProto != "HTTP/1.1" {
		t.Fatalf("request proto = %q, want HTTP/1.1", reqProto)
	}
	if negotiatedProto != "" {
		t.Fatalf("negotiated ALPN = %q, want empty", negotiatedProto)
	}
}

func TestNewAntigravityAuthOverridesBaseTransportHTTP2Protocols(t *testing.T) {
	var advertisedALPN []string
	var negotiatedProto string
	var reqProto string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqProto = r.Proto
		if r.TLS != nil {
			negotiatedProto = r.TLS.NegotiatedProtocol
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	origGetConfig := srv.TLS.GetConfigForClient
	srv.TLS.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		advertisedALPN = append([]string(nil), hello.SupportedProtos...)
		if origGetConfig != nil {
			return origGetConfig(hello)
		}
		return nil, nil
	}

	origDefault := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origDefault })

	baseTransport := srv.Client().Transport.(*http.Transport).Clone()
	var h2Protocols http.Protocols
	h2Protocols.SetHTTP1(true)
	h2Protocols.SetHTTP2(true)
	baseTransport.Protocols = &h2Protocols
	baseTransport.ForceAttemptHTTP2 = true
	baseTransport.TLSClientConfig = baseTransport.TLSClientConfig.Clone()
	baseTransport.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	defer baseTransport.CloseIdleConnections()
	http.DefaultTransport = baseTransport

	auth := NewAntigravityAuth(nil, nil)
	client := auth.httpClient
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("Protocols = %#v, want HTTP/1.1-only", tr.Protocols)
	}
	defer tr.CloseIdleConnections()

	resp, errDo := client.Get(srv.URL)
	if errDo != nil {
		t.Fatalf("GET test TLS server: %v", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			t.Errorf("close body: %v", errClose)
		}
	}()

	if len(advertisedALPN) != 0 {
		t.Fatalf("ClientHello ALPN = %v, want empty (no ALPN)", advertisedALPN)
	}
	if reqProto != "HTTP/1.1" {
		t.Fatalf("request proto = %q, want HTTP/1.1", reqProto)
	}
	if negotiatedProto != "" {
		t.Fatalf("negotiated ALPN = %q, want empty", negotiatedProto)
	}
}

func jsonResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestFetchProjectIDTooManyRequestsPreservesRetryAfter(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Retry-After", "45")
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"message":"rate limited"}}`)),
		}, nil
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	if err == nil {
		t.Fatalf("expected error from 429 response")
	}
	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	rap, ok := err.(retryAfterProvider)
	if !ok {
		t.Fatalf("expected error to expose RetryAfter, got %T (%v)", err, err)
	}
	if got := rap.RetryAfter(); got == nil || *got != 45*time.Second {
		t.Fatalf("RetryAfter() = %v, want 45s", got)
	}
}

func TestFetchProjectIDEmptyResponseWrapsErrProjectIDNotFound(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			return jsonResponse(`{"cloudaicompanionProject":{}}`), nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
			return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":{}}}`), nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL.String())
			return nil, nil
		}
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	if !errors.Is(err, ErrProjectIDNotFound) {
		t.Fatalf("FetchProjectID() err = %v, want errors.Is(_, ErrProjectIDNotFound)", err)
	}
}

func TestOnboardUserPreservesFullResponseBodyOnHTTPStatusError(t *testing.T) {
	longBody := `{"error":{"code":403,"message":"` + strings.Repeat("x", 260) + `","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(longBody)),
			}, nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL.String())
			return nil, nil
		}
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	var httpErr *HTTPStatusError
	if !errors.As(err, &httpErr) || httpErr == nil {
		t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
	}
	if got := string(httpErr.ResponseBody()); got != longBody {
		t.Fatalf("ResponseBody() len=%d, want full untruncated body len=%d", len(got), len(longBody))
	}
}

func TestOnboardUserIncompletePollingDoesNotWrapErrProjectIDNotFound(t *testing.T) {
	t.Run("missing operation name fails after single POST without re-POSTing", func(t *testing.T) {
		postCalls := 0
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				postCalls++
				return jsonResponse(`{"done":false}`), nil
			default:
				t.Fatalf("unexpected request URL: %s", req.URL.String())
				return nil, nil
			}
		})})

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		if err == nil {
			t.Fatal("FetchProjectID() = nil, want incomplete onboarding error")
		}
		if postCalls != 1 {
			t.Fatalf("postCalls = %d, want 1 (must never re-POST onboardUser)", postCalls)
		}
		if errors.Is(err, ErrProjectIDNotFound) {
			t.Fatalf("FetchProjectID() err = %v, must NOT wrap ErrProjectIDNotFound when onboarding did not complete", err)
		}
		if !strings.Contains(err.Error(), "did not complete") {
			t.Fatalf("FetchProjectID() err = %v, want incomplete onboarding message", err)
		}
	})

	t.Run("exhausted LRO GET polling does not wrap ErrProjectIDNotFound", func(t *testing.T) {
		postCalls := 0
		getCalls := 0
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				postCalls++
				return jsonResponse(`{"done":false,"name":"operations/incomplete-1"}`), nil
			case req.Method == http.MethodGet && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/incomplete-1":
				getCalls++
				if ct := req.Header.Get("Content-Type"); ct != "" {
					t.Fatalf("LRO GET must not send Content-Type header, got %q", ct)
				}
				return jsonResponse(`{"done":false,"name":"operations/incomplete-1"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				return nil, nil
			}
		})})
		auth.setOnboardPollingForTest(0, 3)

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		if err == nil {
			t.Fatal("FetchProjectID() = nil, want incomplete onboarding error")
		}
		if postCalls != 1 {
			t.Fatalf("postCalls = %d, want 1", postCalls)
		}
		if getCalls != 3 {
			t.Fatalf("getCalls = %d, want 3", getCalls)
		}
		if errors.Is(err, ErrProjectIDNotFound) {
			t.Fatalf("FetchProjectID() err = %v, must NOT wrap ErrProjectIDNotFound", err)
		}
		if !strings.Contains(err.Error(), "did not complete") {
			t.Fatalf("FetchProjectID() err = %v, want incomplete onboarding message", err)
		}
	})
}

func TestOnboardUserCompletedOperationErrorDoesNotWrapErrProjectIDNotFound(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
			return jsonResponse(`{"done":true,"error":{"code":14,"message":"UNAVAILABLE"}}`), nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL.String())
			return nil, nil
		}
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	if err == nil {
		t.Fatal("FetchProjectID() = nil, want onboardUser operation error")
	}
	if errors.Is(err, ErrProjectIDNotFound) {
		t.Fatalf("FetchProjectID() err = %v, must NOT wrap ErrProjectIDNotFound when done=true carries an operation error", err)
	}
	if !strings.Contains(err.Error(), "14") || !strings.Contains(err.Error(), "UNAVAILABLE") {
		t.Fatalf("FetchProjectID() err = %v, want preserved operation error code and message", err)
	}
}

func TestOnboardUserCompletedOperationPermissionDeniedPreservesHTTP403AndBody(t *testing.T) {
	const lroTOSBody = `{"done":true,"error":{"code":7,"message":"Violation of Terms of Service","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudaicompanion.googleapis.com","metadata":{"appeal_url":"https://forms.gle/lroAppeal","appeal_url_link_text":"Submit Appeal"}}]}}`
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
			return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
		case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
			return jsonResponse(lroTOSBody), nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL.String())
			return nil, nil
		}
	})})

	_, err := auth.FetchProjectID(context.Background(), "access-token")
	if err == nil {
		t.Fatal("FetchProjectID() = nil, want HTTPStatusError 403 for LRO PERMISSION_DENIED")
	}
	var httpErr *HTTPStatusError
	if !errors.As(err, &httpErr) || httpErr == nil {
		t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
	}
	if httpErr.StatusCode() != http.StatusForbidden {
		t.Fatalf("StatusCode() = %d, want 403", httpErr.StatusCode())
	}
	if got := string(httpErr.ResponseBody()); got != lroTOSBody {
		t.Fatalf("ResponseBody() = %q, want full LRO body %q", got, lroTOSBody)
	}
}

type boundedCountingReader struct {
	remaining int64
	readBytes atomic.Int64
	fill      byte
}

func (r *boundedCountingReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = r.fill
	}
	r.remaining -= int64(n)
	r.readBytes.Add(int64(n))
	return n, nil
}

func (r *boundedCountingReader) Close() error {
	return nil
}

func TestOnboardUserPreservesStructuredErrorDetailsPast200Bytes(t *testing.T) {
	t.Run("403 TOS_VIOLATION envelope past 200 bytes", func(t *testing.T) {
		tosBody := `{"error":{"code":403,"message":"` + strings.Repeat("account suspended notice ", 12) + `","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"cloudaicompanion.googleapis.com","metadata":{"appeal_url":"https://forms.gle/testAppeal7759"}}]}}`
		if len(tosBody) < 500 {
			t.Fatalf("test fixture too short: len=%d", len(tosBody))
		}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(tosBody)),
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if httpErr.StatusCode() != http.StatusForbidden {
			t.Fatalf("StatusCode() = %d, want 403", httpErr.StatusCode())
		}
		if !strings.Contains(httpErr.Error(), "TOS_VIOLATION") {
			t.Fatalf("Error() lost TOS_VIOLATION detail: %q", httpErr.Error())
		}
		if !strings.Contains(httpErr.Error(), "https://forms.gle/testAppeal7759") {
			t.Fatalf("Error() lost appeal_url detail: %q", httpErr.Error())
		}
		if got := string(httpErr.ResponseBody()); got != tosBody {
			t.Fatalf("ResponseBody() = %q, want %q", got, tosBody)
		}
	})

	t.Run("429 RetryInfo past 200 bytes and Retry-After header", func(t *testing.T) {
		rateLimitBody := `{"error":{"code":429,"message":"` + strings.Repeat("quota exceeded detail ", 14) + `","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"37s"}]}}`
		if len(rateLimitBody) < 400 {
			t.Fatalf("test fixture too short: len=%d", len(rateLimitBody))
		}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Retry-After", "42")
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(rateLimitBody)),
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if httpErr.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", httpErr.StatusCode())
		}
		if !strings.Contains(httpErr.Error(), `"retryDelay":"37s"`) {
			t.Fatalf("Error() lost retryDelay detail: %q", httpErr.Error())
		}
		if got := httpErr.RetryAfter(); got == nil || *got != 42*time.Second {
			t.Fatalf("RetryAfter() = %v, want 42s", got)
		}
	})
}

func TestAuthErrorMessageTruncationRespectsUTF8AndSafeCap(t *testing.T) {
	// Place a 3-byte UTF-8 rune ("中") straddling both byte 200 and byte 8192 (8<<10).
	shortBody := strings.Repeat("a", 199) + "中" + strings.Repeat("b", 80)
	longBody := strings.Repeat("a", (8<<10)-1) + "中" + strings.Repeat("z", 2048)

	t.Run("OnboardUser mid-UTF-8 around byte 200 is not corrupted", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(shortBody)),
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if !utf8.ValidString(httpErr.Error()) {
			t.Fatalf("Error() contains invalid UTF-8: %q", httpErr.Error())
		}
		if !strings.Contains(httpErr.Error(), "中"+strings.Repeat("b", 80)) {
			t.Fatalf("Error() truncated short UTF-8 body unexpectedly: %q", httpErr.Error())
		}
	})

	t.Run("OnboardUser caps very large error message cleanly on UTF-8 boundary", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(longBody)),
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if !utf8.ValidString(httpErr.Error()) {
			t.Fatalf("Error() contains invalid UTF-8: len=%d", len(httpErr.Error()))
		}
		if len(httpErr.Error()) > (8<<10)+64 {
			t.Fatalf("Error() length = %d, want bounded around 8 KiB", len(httpErr.Error()))
		}
		if len(httpErr.Error()) < (8 << 10) {
			t.Fatalf("Error() length = %d, want close to 8 KiB cap (not 200-byte slice)", len(httpErr.Error()))
		}
	})

	t.Run("FetchProjectID caps very large error message cleanly on UTF-8 boundary", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(longBody)),
			}, nil
		})})

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if !utf8.ValidString(httpErr.Error()) {
			t.Fatalf("Error() contains invalid UTF-8: len=%d", len(httpErr.Error()))
		}
		if len(httpErr.Error()) > (8<<10)+64 {
			t.Fatalf("Error() length = %d, want bounded around 8 KiB", len(httpErr.Error()))
		}
	})
}

func TestOnboardUserPollingCancelsImmediatelyOnContextDone(t *testing.T) {
	t.Run("context canceled during polling sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if errCtx := req.Context().Err(); errCtx != nil {
					return nil, errCtx
				}
				attempts.Add(1)
				return jsonResponse(`{"done":false,"name":"operations/op-cancel-1"}`), nil
			})})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			errCh := make(chan error, 1)
			go func() {
				_, err := auth.OnboardUser(ctx, "access-token", "free-tier")
				errCh <- err
			}()

			// Wait until OnboardUser has completed POST and is durably blocked in its 1s LRO poll delay.
			synctest.Wait()
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts before cancel = %d, want 1", got)
			}

			cancelAt := time.Now()
			cancel()
			err := <-errCh
			elapsed := time.Since(cancelAt)

			if !errors.Is(err, context.Canceled) {
				t.Fatalf("OnboardUser() err = %v, want context.Canceled", err)
			}
			if elapsed != 0 {
				t.Fatalf("OnboardUser() took %v after cancel, want immediate exit without 1s sleep", elapsed)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts after cancel = %d, want 1", got)
			}
		})
	})

	t.Run("context deadline exceeded during polling sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if errCtx := req.Context().Err(); errCtx != nil {
					return nil, errCtx
				}
				attempts.Add(1)
				return jsonResponse(`{"done":false,"name":"operations/op-deadline-1"}`), nil
			})})

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			start := time.Now()
			_, err := auth.OnboardUser(ctx, "access-token", "free-tier")
			elapsed := time.Since(start)

			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("OnboardUser() err = %v, want context.DeadlineExceeded", err)
			}
			if elapsed != 500*time.Millisecond {
				t.Fatalf("OnboardUser() took %v, want 500ms deadline exit", elapsed)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("attempts = %d, want 1", got)
			}
		})
	})

	t.Run("nil context polls safely without panic", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					if req.Method != http.MethodPost {
						t.Fatalf("first call method = %q, want POST", req.Method)
					}
					return jsonResponse(`{"done":false,"name":"operations/op-nil-ctx"}`), nil
				}
				if req.Method != http.MethodGet || req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/op-nil-ctx" {
					t.Fatalf("poll call = %s %s, want GET /v1internal/operations/op-nil-ctx", req.Method, req.URL.String())
				}
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"nil-ctx-project"}}`), nil
			})})

			//nolint:staticcheck // intentionally verify nil context defensive handling
			projectID, err := auth.OnboardUser(nil, "access-token", "free-tier")
			if err != nil {
				t.Fatalf("OnboardUser(nil, ...) error: %v", err)
			}
			if projectID != "nil-ctx-project" {
				t.Fatalf("projectID = %q, want %q", projectID, "nil-ctx-project")
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
		})
	})
}

func TestTruncateUTF8Bytes(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		maxBytes int
		want     string
	}{
		{name: "zero max", input: "abc", maxBytes: 0, want: ""},
		{name: "fits ascii", input: "hello", maxBytes: 10, want: "hello"},
		{name: "cuts 3-byte rune after byte 1", input: "ab中c", maxBytes: 3, want: "ab"},
		{name: "cuts 3-byte rune after byte 2", input: "ab中c", maxBytes: 4, want: "ab"},
		{name: "keeps complete 3-byte rune", input: "ab中c", maxBytes: 5, want: "ab中"},
		{name: "cuts 4-byte emoji after byte 3", input: "a😀b", maxBytes: 4, want: "a"},
		{name: "keeps complete 4-byte emoji", input: "a😀b", maxBytes: 5, want: "a😀"},
		{name: "trims incomplete trailing utf8 from limit reader", input: "abc\xe4\xb8", maxBytes: 16, want: "abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateUTF8Bytes(tc.input, tc.maxBytes)
			if got != tc.want {
				t.Fatalf("truncateUTF8Bytes(%q, %d) = %q, want %q", tc.input, tc.maxBytes, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("truncateUTF8Bytes(%q, %d) produced invalid UTF-8: %q", tc.input, tc.maxBytes, got)
			}
		})
	}
}

func TestFetchProjectIDAndOnboardUserBoundResponseBodyReads(t *testing.T) {
	const oversizedLen = 4 << 20 // 4 MiB
	const maxSuccessRead = maxAntigravityAuthResponseBytes + 1
	const maxErrorRead = maxAntigravityAuthErrorBodyBytes

	t.Run("FetchProjectID bounds 200 response read", func(t *testing.T) {
		reader := &boundedCountingReader{remaining: oversizedLen, fill: 'a'}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       reader,
			}, nil
		})})

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		if err == nil {
			t.Fatal("FetchProjectID() = nil, want error for oversized 200 body")
		}
		if got := reader.readBytes.Load(); got > maxSuccessRead {
			t.Fatalf("FetchProjectID read %d bytes from oversized 200 body, want bounded <= %d", got, maxSuccessRead)
		}
	})

	t.Run("FetchProjectID bounds error response read and preserves HTTPStatusError", func(t *testing.T) {
		reader := &boundedCountingReader{remaining: oversizedLen, fill: 'e'}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Retry-After", "15")
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     hdr,
				Body:       reader,
			}, nil
		})})

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if httpErr.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("StatusCode() = %d, want 429", httpErr.StatusCode())
		}
		if got := httpErr.RetryAfter(); got == nil || *got != 15*time.Second {
			t.Fatalf("RetryAfter() = %v, want 15s", got)
		}
		if got := reader.readBytes.Load(); got > maxErrorRead {
			t.Fatalf("FetchProjectID read %d bytes from oversized error body, want bounded <= %d", got, maxErrorRead)
		}
		if got := len(httpErr.ResponseBody()); got > maxErrorRead {
			t.Fatalf("FetchProjectID ResponseBody() len = %d, want <= %d", got, maxErrorRead)
		}
	})

	t.Run("OnboardUser bounds 200 response read", func(t *testing.T) {
		reader := &boundedCountingReader{remaining: oversizedLen, fill: 'a'}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       reader,
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		if err == nil {
			t.Fatal("OnboardUser() = nil, want error for oversized 200 body")
		}
		if got := reader.readBytes.Load(); got > maxSuccessRead {
			t.Fatalf("OnboardUser read %d bytes from oversized 200 body, want bounded <= %d", got, maxSuccessRead)
		}
	})

	t.Run("OnboardUser bounds error response read and preserves HTTPStatusError", func(t *testing.T) {
		reader := &boundedCountingReader{remaining: oversizedLen, fill: 'e'}
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Retry-After", "25")
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     hdr,
				Body:       reader,
			}, nil
		})})

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr == nil {
			t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
		}
		if httpErr.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("StatusCode() = %d, want 503", httpErr.StatusCode())
		}
		if got := httpErr.RetryAfter(); got == nil || *got != 25*time.Second {
			t.Fatalf("RetryAfter() = %v, want 25s", got)
		}
		if got := reader.readBytes.Load(); got > maxErrorRead {
			t.Fatalf("OnboardUser read %d bytes from oversized error body, want bounded <= %d", got, maxErrorRead)
		}
		if got := len(httpErr.ResponseBody()); got > maxErrorRead {
			t.Fatalf("OnboardUser ResponseBody() len = %d, want <= %d", got, maxErrorRead)
		}
	})
}

func TestFetchProjectIDLoadCodeAssistSetsFullEligibilityCheckMode(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		assertJSONContains(t, req, `"mode":"FULL_ELIGIBILITY_CHECK"`)
		return jsonResponse(`{"cloudaicompanionProject":"proj-mode-check"}`), nil
	})})
	projectID, err := auth.FetchProjectID(context.Background(), "access-token")
	if err != nil {
		t.Fatalf("FetchProjectID error: %v", err)
	}
	if projectID != "proj-mode-check" {
		t.Fatalf("projectID = %q, want proj-mode-check", projectID)
	}
}

func TestClaimBankedQuotaReset(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Fatalf("method = %q, want POST", req.Method)
		}
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:claimBankedQuotaReset" {
			t.Fatalf("url = %q", req.URL.String())
		}
		if got := req.Header.Get("Authorization"); got != "Bearer access-token" {
			t.Fatalf("Authorization = %q", got)
		}
		assertJSONContains(t, req, `"project":"proj-1"`)
		assertJSONContains(t, req, `"resetId":"reset-abc"`)
		assertJSONContains(t, req, `"requestId":"req-123"`)
		return jsonResponse(`{"quotaSummary":{"buckets":[]}}`), nil
	})})
	respBody, err := auth.ClaimBankedQuotaReset(context.Background(), "access-token", "", "proj-1", "reset-abc", "req-123")
	if err != nil {
		t.Fatalf("ClaimBankedQuotaReset error: %v", err)
	}
	if !strings.Contains(string(respBody), `"quotaSummary"`) {
		t.Fatalf("unexpected body: %s", respBody)
	}
}

func TestAICodeConstants(t *testing.T) {
	if AICodePreprodAPIEndpoint != "https://preprod-aicode.sandbox.googleapis.com" {
		t.Fatalf("AICodePreprodAPIEndpoint = %q", AICodePreprodAPIEndpoint)
	}
	if AICodeClaimBankedQuotaResetPath != "/v1alpha:claimBankedQuotaReset" {
		t.Fatalf("AICodeClaimBankedQuotaResetPath = %q", AICodeClaimBankedQuotaResetPath)
	}
}

func TestValidateAntigravityDynamicEndpointURL(t *testing.T) {
	validCases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "standard daily endpoint", input: "https://daily-cloudcode-pa.googleapis.com", want: "https://daily-cloudcode-pa.googleapis.com"},
		{name: "trims whitespace uppercase and trailing slashes", input: "  HTTPS://CloudCode-PA.GoogleAPIs.com///  ", want: "https://cloudcode-pa.googleapis.com"},
		{name: "allows explicit default port 443", input: "https://autopush-cloudcode-pa.sandbox.googleapis.com:443/", want: "https://autopush-cloudcode-pa.sandbox.googleapis.com"},
		{name: "allows apex googleapis.com", input: "https://googleapis.com", want: "https://googleapis.com"},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			got, ok := ValidateAntigravityDynamicEndpointURL(tc.input)
			if !ok || got != tc.want {
				t.Fatalf("ValidateAntigravityDynamicEndpointURL(%q) = (%q, %v), want (%q, true)", tc.input, got, ok, tc.want)
			}
		})
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "whitespace", input: "   "},
		{name: "http scheme", input: "http://daily-cloudcode-pa.googleapis.com"},
		{name: "ftp scheme", input: "ftp://daily-cloudcode-pa.googleapis.com"},
		{name: "userinfo", input: "https://user:pass@cloudcode-pa.googleapis.com"},
		{name: "non-empty path", input: "https://cloudcode-pa.googleapis.com/v1internal"},
		{name: "non-empty path with trailing slash", input: "https://cloudcode-pa.googleapis.com/v1internal/"},
		{name: "query string", input: "https://cloudcode-pa.googleapis.com?foo=bar"},
		{name: "empty query mark", input: "https://cloudcode-pa.googleapis.com?"},
		{name: "fragment", input: "https://cloudcode-pa.googleapis.com#frag"},
		{name: "empty fragment mark", input: "https://cloudcode-pa.googleapis.com#"},
		{name: "non-443 port", input: "https://cloudcode-pa.googleapis.com:8443"},
		{name: "port 80", input: "https://cloudcode-pa.googleapis.com:80"},
		{name: "empty port after colon", input: "https://cloudcode-pa.googleapis.com:"},
		{name: "untrusted host", input: "https://evil.example.com"},
		{name: "suffix spoofing", input: "https://notgoogleapis.com"},
		{name: "subdomain spoofing", input: "https://googleapis.com.evil.com"},
		{name: "ipv4 literal", input: "https://127.0.0.1"},
		{name: "ipv6 literal", input: "https://[::1]"},
		{name: "ipv6 literal with 443", input: "https://[::1]:443"},
		{name: "double dot", input: "https://a..googleapis.com"},
		{name: "leading dot", input: "https://.googleapis.com"},
		{name: "trailing dot", input: "https://cloudcode-pa.googleapis.com."},
		{name: "leading hyphen label", input: "https://-bad.googleapis.com"},
		{name: "trailing hyphen label", input: "https://bad-.googleapis.com"},
		{name: "empty host", input: "https://"},
		{name: "crlf injection", input: "https://cloudcode-pa.googleapis.com\r\nX-Test: 1"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			got, ok := ValidateAntigravityDynamicEndpointURL(tc.input)
			if ok || got != "" {
				t.Fatalf("ValidateAntigravityDynamicEndpointURL(%q) = (%q, %v), want (\"\", false)", tc.input, got, ok)
			}
		})
	}
}

func TestAntigravityAuthDynamicEndpointURLAndOnboardingFlow(t *testing.T) {
	t.Run("EndpointURL and UpdateEndpointURL are thread-safe and reject invalid URLs", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{})
		if got := auth.EndpointURL(); got != "" {
			t.Fatalf("initial EndpointURL() = %q, want empty", got)
		}
		if ok := auth.UpdateEndpointURL("http://evil.example.com"); ok {
			t.Fatal("UpdateEndpointURL accepted invalid URL")
		}
		if got := auth.EndpointURL(); got != "" {
			t.Fatalf("EndpointURL() after invalid update = %q, want empty", got)
		}
		if ok := auth.UpdateEndpointURL("HTTPS://Autopush-CloudCode-PA.Sandbox.GoogleAPIs.com:443/"); !ok {
			t.Fatal("UpdateEndpointURL rejected valid Google API URL")
		}
		const want = "https://autopush-cloudcode-pa.sandbox.googleapis.com"
		if got := auth.EndpointURL(); got != want {
			t.Fatalf("EndpointURL() = %q, want %q", got, want)
		}
		if ok := auth.UpdateEndpointURL("https://evil.example.com"); ok {
			t.Fatal("UpdateEndpointURL accepted untrusted host")
		}
		if got := auth.EndpointURL(); got != want {
			t.Fatalf("EndpointURL() overwritten by invalid update: got %q, want %q", got, want)
		}

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if idx%2 == 0 {
					auth.UpdateEndpointURL("https://cloudcode-pa.googleapis.com")
				} else {
					_ = auth.EndpointURL()
				}
			}(i)
		}
		wg.Wait()
	})

	t.Run("loadCodeAssist endpointUrl redirects subsequent OnboardUser call", func(t *testing.T) {
		var seenURLs []string
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				assertJSONContains(t, req, `"mode":"FULL_ELIGIBILITY_CHECK"`)
				return jsonResponse(`{"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com/","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case "https://autopush-cloudcode-pa.sandbox.googleapis.com/v1internal:onboardUser":
				assertOnboardUserHeaders(t, req)
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"dyn-proj-1"}}`), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})})

		projectID, err := auth.FetchProjectID(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("FetchProjectID error: %v", err)
		}
		if projectID != "dyn-proj-1" {
			t.Fatalf("projectID = %q, want dyn-proj-1", projectID)
		}
		if got := auth.EndpointURL(); got != "https://autopush-cloudcode-pa.sandbox.googleapis.com" {
			t.Fatalf("EndpointURL() = %q, want normalized dynamic endpoint", got)
		}
		if len(seenURLs) != 2 {
			t.Fatalf("seenURLs = %v, want 2 calls", seenURLs)
		}
	})

	t.Run("dynamic endpoint unsupported status falls back to DailyAPIEndpoint for OnboardUser", func(t *testing.T) {
		var seenURLs []string
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return jsonResponse(`{"endpointUrl":"https://regional-cloudcode-pa.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case "https://regional-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"fallback-proj-2"}}`), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})})

		projectID, err := auth.FetchProjectID(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("FetchProjectID error: %v", err)
		}
		if projectID != "fallback-proj-2" {
			t.Fatalf("projectID = %q, want fallback-proj-2", projectID)
		}
		if len(seenURLs) != 3 {
			t.Fatalf("seenURLs = %v, want 3 calls (loadCodeAssist -> dynamic onboard -> daily fallback)", seenURLs)
		}
	})

	t.Run("invalid loadCodeAssist endpointUrl is ignored", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return jsonResponse(`{"endpointUrl":"https://evil.example.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"safe-proj-3"}}`), nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})})

		projectID, err := auth.FetchProjectID(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("FetchProjectID error: %v", err)
		}
		if projectID != "safe-proj-3" {
			t.Fatalf("projectID = %q, want safe-proj-3", projectID)
		}
		if got := auth.EndpointURL(); got != "" {
			t.Fatalf("EndpointURL() = %q, want empty after invalid endpointUrl", got)
		}
	})

	t.Run("dynamic endpoint 3xx redirect is never followed and shared client is not mutated", func(t *testing.T) {
		var requestCount atomic.Int32
		sharedClient := &http.Client{
			Timeout: 15 * time.Second,
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				requestCount.Add(1)
				if req.URL.Host == "evil.example" {
					t.Fatalf("redirect target must never be requested: %s", req.URL.String())
				}
				hdr := make(http.Header)
				hdr.Set("Location", "http://evil.example/steal-token")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("redirecting")),
				}, nil
			}),
		}
		auth := NewAntigravityAuth(nil, sharedClient)
		if !auth.UpdateEndpointURL("https://autopush-cloudcode-pa.sandbox.googleapis.com") {
			t.Fatal("UpdateEndpointURL rejected valid endpoint")
		}

		_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode() != http.StatusFound {
			t.Fatalf("OnboardUser err = %v, want *HTTPStatusError 302", err)
		}
		if got := requestCount.Load(); got != 1 {
			t.Fatalf("request count = %d, want 1 (no redirect follow, no second request)", got)
		}
		if sharedClient.CheckRedirect != nil {
			t.Fatal("shared http.Client.CheckRedirect was mutated")
		}
	})

	t.Run("FetchProjectID discovered dynamic endpoint 3xx redirect issues no redirect request", func(t *testing.T) {
		var seenURLs []string
		sharedClient := &http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				seenURLs = append(seenURLs, req.URL.String())
				switch req.URL.String() {
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
					return jsonResponse(`{"endpointUrl":"https://regional-cloudcode-pa.googleapis.com","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
				case "https://regional-cloudcode-pa.googleapis.com/v1internal:onboardUser":
					hdr := make(http.Header)
					hdr.Set("Location", "http://evil.example/redirected")
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     hdr,
						Body:       io.NopCloser(strings.NewReader("found")),
					}, nil
				default:
					t.Fatalf("unexpected request (redirect or fallback must not run): %s", req.URL.String())
					return nil, nil
				}
			}),
		}
		auth := NewAntigravityAuth(nil, sharedClient)

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode() != http.StatusFound {
			t.Fatalf("FetchProjectID err = %v, want *HTTPStatusError 302", err)
		}
		if len(seenURLs) != 2 {
			t.Fatalf("seenURLs = %v, want exactly 2 calls (loadCodeAssist + single dynamic onboardUser)", seenURLs)
		}
		if sharedClient.CheckRedirect != nil {
			t.Fatal("shared http.Client.CheckRedirect was mutated")
		}
	})

	t.Run("loadCodeAssist 3xx redirect is never followed", func(t *testing.T) {
		var requestCount atomic.Int32
		sharedClient := &http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				requestCount.Add(1)
				if req.URL.Host == "evil.example" {
					t.Fatalf("redirect target must never be requested: %s", req.URL.String())
				}
				hdr := make(http.Header)
				hdr.Set("Location", "https://evil.example/phish")
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}),
		}
		auth := NewAntigravityAuth(nil, sharedClient)

		_, err := auth.FetchProjectID(context.Background(), "access-token")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode() != http.StatusTemporaryRedirect {
			t.Fatalf("FetchProjectID err = %v, want *HTTPStatusError 307", err)
		}
		if got := requestCount.Load(); got != 1 {
			t.Fatalf("request count = %d, want 1", got)
		}
		if sharedClient.CheckRedirect != nil {
			t.Fatal("shared http.Client.CheckRedirect was mutated")
		}
	})

	t.Run("loadCodeAssist stays on fixed endpoint and is not wedged by stale broken dynamic endpoint", func(t *testing.T) {
		var seenURLs []string
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenURLs = append(seenURLs, req.URL.String())
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				return jsonResponse(`{"allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"daily-proj-4"}}`), nil
			default:
				t.Fatalf("unexpected request to stale dynamic endpoint: %s", req.URL.String())
				return nil, nil
			}
		})})
		if !auth.UpdateEndpointURL("https://stale-broken-cloudcode-pa.googleapis.com") {
			t.Fatal("UpdateEndpointURL rejected valid endpoint")
		}

		projectID, err := auth.FetchProjectID(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("FetchProjectID error: %v", err)
		}
		if projectID != "daily-proj-4" {
			t.Fatalf("projectID = %q, want daily-proj-4", projectID)
		}
		if len(seenURLs) != 2 {
			t.Fatalf("seenURLs = %v, want 2 fixed-endpoint calls", seenURLs)
		}
	})

	t.Run("concurrent FetchProjectID calls onboard against their own discovered endpoints", func(t *testing.T) {
		const (
			endpointA = "https://region-a-cloudcode-pa.googleapis.com"
			endpointB = "https://region-b-cloudcode-pa.googleapis.com"
		)
		var loadEntered atomic.Int32
		bothLoaded := make(chan struct{})
		var closeBothLoaded sync.Once

		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			switch req.URL.String() {
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
				if loadEntered.Add(1) >= 2 {
					closeBothLoaded.Do(func() { close(bothLoaded) })
				}
				<-bothLoaded
				if token == "token-a" {
					return jsonResponse(`{"endpointUrl":"` + endpointA + `","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
				}
				return jsonResponse(`{"endpointUrl":"` + endpointB + `","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
			case endpointA + "/v1internal:onboardUser":
				if token != "token-a" {
					return nil, errors.New("token-b wrongly onboarded against endpointA")
				}
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"proj-a"}}`), nil
			case endpointB + "/v1internal:onboardUser":
				if token != "token-b" {
					return nil, errors.New("token-a wrongly onboarded against endpointB")
				}
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"proj-b"}}`), nil
			default:
				return nil, errors.New("unexpected URL: " + req.URL.String())
			}
		})})

		const pairs = 8
		start := make(chan struct{})
		errCh := make(chan error, pairs*2)
		var wg sync.WaitGroup
		for i := 0; i < pairs; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				pid, errFetch := auth.FetchProjectID(context.Background(), "token-a")
				if errFetch != nil {
					errCh <- errFetch
					return
				}
				if pid != "proj-a" {
					errCh <- errors.New("token-a got project " + pid)
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				pid, errFetch := auth.FetchProjectID(context.Background(), "token-b")
				if errFetch != nil {
					errCh <- errFetch
					return
				}
				if pid != "proj-b" {
					errCh <- errors.New("token-b got project " + pid)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for errItem := range errCh {
			t.Fatalf("concurrent FetchProjectID failed: %v", errItem)
		}
		if got := auth.EndpointURL(); got != endpointA && got != endpointB {
			t.Fatalf("EndpointURL() = %q, want %q or %q", got, endpointA, endpointB)
		}
	})
}

func TestClaimAICodeBankedQuotaReset(t *testing.T) {
	t.Run("default base URL with quota project and requestId", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost {
				t.Fatalf("method = %q, want POST", req.Method)
			}
			if req.URL.String() != "https://aicode.googleapis.com/v1alpha:claimBankedQuotaReset" {
				t.Fatalf("url = %q", req.URL.String())
			}
			if got := req.Header.Get("Authorization"); got != "Bearer aicode-tok" {
				t.Fatalf("Authorization = %q", got)
			}
			if got := req.Header.Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q", got)
			}
			if got := req.Header.Get("User-Agent"); !strings.HasPrefix(got, "antigravity/hub/") {
				t.Fatalf("User-Agent = %q", got)
			}
			if got := req.Header.Get("X-Goog-Api-Client"); !strings.HasPrefix(got, "gl-go/") {
				t.Fatalf("X-Goog-Api-Client = %q, want gl-go/ prefix", got)
			}
			if got := req.Header.Get("X-Goog-User-Project"); got != "quota-proj-1" {
				t.Fatalf("X-Goog-User-Project = %q, want quota-proj-1", got)
			}
			assertJSONContains(t, req, `"resetId":"rst-1"`)
			assertJSONContains(t, req, `"requestId":"req-1"`)
			return jsonResponse(`{"quotaSummary":{"description":"reset claimed"}}`), nil
		})})

		body, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "aicode-tok", "", "quota-proj-1", "rst-1", "req-1")
		if err != nil {
			t.Fatalf("ClaimAICodeBankedQuotaReset error: %v", err)
		}
		if !strings.Contains(string(body), `"reset claimed"`) {
			t.Fatalf("unexpected body: %s", body)
		}
	})

	t.Run("custom preprod base URL omits empty requestId and quotaProject", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://preprod-aicode.sandbox.googleapis.com/v1alpha:claimBankedQuotaReset" {
				t.Fatalf("url = %q", req.URL.String())
			}
			if got := req.Header.Get("X-Goog-User-Project"); got != "" {
				t.Fatalf("X-Goog-User-Project = %q, want empty", got)
			}
			assertJSONContains(t, req, `"resetId":"rst-2"`)
			assertJSONNotContains(t, req, `"requestId"`)
			return jsonResponse(`{"quotaSummary":{}}`), nil
		})})

		_, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "aicode-tok", AICodePreprodAPIEndpoint+"/", "", "rst-2", "")
		if err != nil {
			t.Fatalf("ClaimAICodeBankedQuotaReset error: %v", err)
		}
	})

	t.Run("returns HTTPStatusError on non-2xx and rejects missing params", func(t *testing.T) {
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			hdr := make(http.Header)
			hdr.Set("Retry-After", "30")
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)),
			}, nil
		})})

		if _, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "", "", "", "rst-1", ""); err == nil {
			t.Fatal("expected error for missing access token")
		}
		if _, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "tok", "", "", "", ""); err == nil {
			t.Fatal("expected error for missing reset id")
		}
		_, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "tok", "", "", "rst-1", "")
		var httpErr *HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("err = %v, want *HTTPStatusError 429", err)
		}
		if ra := httpErr.RetryAfter(); ra == nil || *ra != 30*time.Second {
			t.Fatalf("RetryAfter() = %v, want 30s", ra)
		}
	})

	t.Run("strips projects prefix from X-Goog-User-Project header", func(t *testing.T) {
		var seenProj string
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			seenProj = req.Header.Get("X-Goog-User-Project")
			return jsonResponse(`{"quotaSummary":{}}`), nil
		})})
		if _, errClaim := auth.ClaimAICodeBankedQuotaReset(context.Background(), "aicode-tok", "", "projects/my-project", "rst-3", ""); errClaim != nil {
			t.Fatalf("ClaimAICodeBankedQuotaReset error: %v", errClaim)
		}
		if seenProj != "my-project" {
			t.Fatalf("X-Goog-User-Project = %q, want my-project", seenProj)
		}
	})

	t.Run("detects HTTP 200 object and array-wrapped in-band RPC errors", func(t *testing.T) {
		cases := []struct {
			name       string
			body       string
			wantStatus int
		}{
			{
				name:       "object-wrapped RPC error",
				body:       `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"banked reset denied"}}`,
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "array-wrapped RPC error",
				body:       `[{"error":{"code":14,"status":"UNAVAILABLE","message":"quota service unavailable"}}]`,
				wantStatus: http.StatusServiceUnavailable,
			},
			{
				name:       "scope-insufficient only details falls back to 403",
				body:       `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "explicit 400 with scope-insufficient details preserves 400",
				body:       `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus: http.StatusBadRequest,
			},
			{
				name:       "unmapped non-scope error falls back to 502",
				body:       `{"error":{"message":"unmapped failure"}}`,
				wantStatus: http.StatusBadGateway,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return jsonResponse(tc.body), nil
				})})
				body, err := auth.ClaimAICodeBankedQuotaReset(context.Background(), "aicode-tok", "", "qp-1", "rst-1", "")
				if err == nil || body != nil {
					t.Fatalf("ClaimAICodeBankedQuotaReset = (%q, %v), want (nil, *HTTPStatusError %d)", string(body), err, tc.wantStatus)
				}
				var httpErr *HTTPStatusError
				if !errors.As(err, &httpErr) || httpErr.StatusCode() != tc.wantStatus {
					t.Fatalf("err = %v, want *HTTPStatusError %d", err, tc.wantStatus)
				}
				if gotBody := string(httpErr.ResponseBody()); gotBody != tc.body {
					t.Fatalf("ResponseBody() = %q, want %q", gotBody, tc.body)
				}
			})
		}
	})
}

func TestValidateAntigravityCustomAICodeBaseURL(t *testing.T) {
	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "https://aicode.googleapis.com", want: "https://aicode.googleapis.com"},
		{raw: "HTTPS://BUSINESSAICODE.GOOGLEAPIS.COM/", want: "https://businessaicode.googleapis.com"},
		{raw: "https://preprod-aicode.sandbox.googleapis.com:443/", want: "https://preprod-aicode.sandbox.googleapis.com"},
		{raw: "https://us-central1.businessaicode.googleapis.com", want: "https://us-central1.businessaicode.googleapis.com"},
		{raw: "https://autopush-aicode.sandbox.googleapis.com", want: "https://autopush-aicode.sandbox.googleapis.com"},
	}
	for _, tc := range validCases {
		got, ok := ValidateAntigravityCustomAICodeBaseURL(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("ValidateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}

	invalidURLs := []string{
		"",
		"http://aicode.googleapis.com",
		"http://businessaicode.googleapis.com",
		"businessaicode.googleapis.com",
		"https://user:pass@businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com/v1alpha",
		"https://businessaicode.googleapis.com?foo=bar",
		"https://businessaicode.googleapis.com#frag",
		"https://businessaicode.googleapis.com:8443",
		"https://businessaicode.googleapis.com.",
		"https://daily-cloudcode-pa.googleapis.com",
		"https://evil.example.com",
		"https://127.0.0.1",
		"https://aicode.googleapis.com\r\n",
		"https://businessaicode.googleapis.com\r\n",
		"\thttps://businessaicode.googleapis.com",
		"https://businessaicode.googleapis.com\u00a0",
	}
	for _, raw := range invalidURLs {
		if got, ok := ValidateAntigravityCustomAICodeBaseURL(raw); ok || got != "" {
			t.Fatalf("ValidateAntigravityCustomAICodeBaseURL(%q) = (%q, %v), want (%q, false)", raw, got, ok, "")
		}
	}
}

func TestNormalizeQuotaProjectIDStrictIdempotent(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{raw: "proj-a", want: "proj-a"},
		{raw: "  proj-a  ", want: "proj-a"},
		{raw: "projects/proj-a", want: "proj-a"},
		{raw: "PROJECTS/proj-a", want: "proj-a"},
		{raw: "  Projects/proj-a  ", want: "proj-a"},
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: "projects/", want: ""},
		{raw: "projects/projects/p", want: ""},
		{raw: "projects/ proj-a", want: ""},
		{raw: "  projects/ proj-a  ", want: ""},
		{raw: "proj-a\r\n", want: ""},
		{raw: "\tproj-a", want: ""},
		{raw: "proj a", want: ""},
		{raw: "proj/a", want: ""},
		{raw: "proj\x00a", want: ""},
	}
	for _, tc := range cases {
		got := NormalizeQuotaProjectID(tc.raw)
		if got != tc.want {
			t.Fatalf("NormalizeQuotaProjectID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if again := NormalizeQuotaProjectID(got); again != got {
			t.Fatalf("NormalizeQuotaProjectID is not idempotent for %q: f(%q) = %q", tc.raw, got, again)
		}
	}
}

func TestAntigravityLocalProjectIDsAreNotUpstreamProjects(t *testing.T) {
	for _, project := range []string{"outside-of-project", "default-cli-project", "agy-sobi-project"} {
		for _, raw := range []string{project, "  PROJECTS/" + strings.ToUpper(project) + "  "} {
			if got := NormalizeQuotaProjectID(raw); got != "" {
				t.Fatalf("NormalizeQuotaProjectID(%q) = %q", raw, got)
			}
			for _, field := range []any{raw, map[string]any{"id": raw}} {
				if got := extractCloudaicompanionProject(map[string]any{"cloudaicompanionProject": field}); got != "" {
					t.Fatalf("extractCloudaicompanionProject accepted %q: %q", raw, got)
				}
			}
			headers := make(http.Header)
			headers.Set("X-Goog-User-Project", raw)
			StripLocalAntigravityProjectHeader(headers)
			if got := headers.Get("X-Goog-User-Project"); got != "" {
				t.Fatalf("quota header still carries %q", got)
			}
		}
	}
	if got := extractCloudaicompanionProject(map[string]any{"cloudaicompanionProject": "projects/provider-project"}); got != "provider-project" {
		t.Fatalf("valid qualified project = %q, want provider-project", got)
	}
}

func TestFetchProjectIDAndOnboardUserRejectHTTP200InBandRPCErrors(t *testing.T) {
	rpcBodies := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "top_level_error_503",
			body:       `{"error":{"code":503,"status":"UNAVAILABLE","message":"backend down"}}`,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "array_wrapped_error_403",
			body:       `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}]`,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "response_wrapped_error_503",
			body:       `{"response":{"error":{"code":14,"status":"UNAVAILABLE","message":"wrapped unavailable"}}}`,
			wantStatus: http.StatusServiceUnavailable,
		},
	}

	for _, tc := range rpcBodies {
		t.Run("FetchProjectID/"+tc.name, func(t *testing.T) {
			var loadCalls, onboardCalls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist":
					loadCalls.Add(1)
					return jsonResponse(tc.body), nil
				case "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
					onboardCalls.Add(1)
					t.Fatalf("FetchProjectID unexpectedly started onboarding after HTTP 200 RPC error")
					return nil, nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})})

			_, err := auth.FetchProjectID(context.Background(), "access-token")
			var httpErr *HTTPStatusError
			if !errors.As(err, &httpErr) || httpErr.StatusCode() != tc.wantStatus {
				t.Fatalf("FetchProjectID() err = %v, want *HTTPStatusError %d", err, tc.wantStatus)
			}
			if loadCalls.Load() != 1 || onboardCalls.Load() != 0 {
				t.Fatalf("calls load=%d onboard=%d, want 1/0", loadCalls.Load(), onboardCalls.Load())
			}
		})

		t.Run("OnboardUser/"+tc.name, func(t *testing.T) {
			var onboardCalls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				onboardCalls.Add(1)
				return jsonResponse(tc.body), nil
			})})

			_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
			var httpErr *HTTPStatusError
			if !errors.As(err, &httpErr) || httpErr.StatusCode() != tc.wantStatus {
				t.Fatalf("OnboardUser() err = %v, want *HTTPStatusError %d", err, tc.wantStatus)
			}
			if onboardCalls.Load() != 1 {
				t.Fatalf("OnboardUser polled %d times on HTTP 200 RPC error, want immediate stop (1 call)", onboardCalls.Load())
			}
		})
	}
}

func TestOnboardUserHTTP200InBandRPCErrorDynamicEndpointFallback(t *testing.T) {
	const dynamicEndpoint = "https://autopush-cloudcode-pa.sandbox.googleapis.com"

	for _, tc := range []struct {
		name           string
		dynamicBody    string
		wantFallback   bool
		wantStatusCode int
	}{
		{
			name:           "in_band_503_does_not_duplicate_post_to_daily",
			dynamicBody:    `{"error":{"code":503,"status":"UNAVAILABLE","message":"dynamic down"}}`,
			wantFallback:   false,
			wantStatusCode: http.StatusServiceUnavailable,
		},
		{
			name:         "in_band_404_falls_back_to_daily",
			dynamicBody:  `{"error":{"code":404,"status":"NOT_FOUND","message":"dynamic route missing"}}`,
			wantFallback: true,
		},
		{
			name:         "in_band_501_unimplemented_falls_back_to_daily",
			dynamicBody:  `{"error":{"code":12,"status":"UNIMPLEMENTED","message":"unimplemented"}}`,
			wantFallback: true,
		},
		{
			name:           "in_band_403_does_not_fall_back",
			dynamicBody:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"forbidden"}}`,
			wantFallback:   false,
			wantStatusCode: http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dynamicCalls, dailyCalls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case dynamicEndpoint + "/v1internal:onboardUser":
					dynamicCalls.Add(1)
					return jsonResponse(tc.dynamicBody), nil
				case DailyAPIEndpoint + "/v1internal:onboardUser":
					dailyCalls.Add(1)
					return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":{"id":"daily-fallback-proj"}}}`), nil
				default:
					t.Fatalf("unexpected URL: %s", req.URL.String())
					return nil, nil
				}
			})})
			if !auth.UpdateEndpointURL(dynamicEndpoint) {
				t.Fatal("UpdateEndpointURL(dynamicEndpoint) = false, want true")
			}

			projectID, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
			if tc.wantFallback {
				if err != nil {
					t.Fatalf("OnboardUser() error = %v, want fallback success", err)
				}
				if projectID != "daily-fallback-proj" {
					t.Fatalf("projectID = %q, want daily-fallback-proj", projectID)
				}
				if dynamicCalls.Load() != 1 || dailyCalls.Load() != 1 {
					t.Fatalf("calls dynamic=%d daily=%d, want 1/1", dynamicCalls.Load(), dailyCalls.Load())
				}
				return
			}
			var httpErr *HTTPStatusError
			if !errors.As(err, &httpErr) || httpErr.StatusCode() != tc.wantStatusCode {
				t.Fatalf("OnboardUser() err = %v, want *HTTPStatusError %d", err, tc.wantStatusCode)
			}
			if dynamicCalls.Load() != 1 || dailyCalls.Load() != 0 {
				t.Fatalf("calls dynamic=%d daily=%d, want 1/0 (no fallback on 403)", dynamicCalls.Load(), dailyCalls.Load())
			}
		})
	}
}

func TestOnboardUserSinglePostAndLROGetPolling(t *testing.T) {
	t.Run("single POST then GET LRO polling without Content-Type until done", func(t *testing.T) {
		var postCalls, getCalls atomic.Int32
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
				postCalls.Add(1)
				assertOnboardUserHeaders(t, req)
				if got := req.Header.Get("Content-Type"); got != "application/json" {
					t.Fatalf("POST Content-Type = %q, want application/json", got)
				}
				assertJSONContains(t, req, `"tierId":"free-tier"`)
				assertJSONContains(t, req, `"ideType":"ANTIGRAVITY"`)
				assertJSONNotContains(t, req, `"ideName"`)
				assertJSONNotContains(t, req, `"ideVersion"`)
				return jsonResponse(`{"done":false,"name":"operations/onboard-op-42"}`), nil
			case req.Method == http.MethodGet && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/onboard-op-42":
				n := getCalls.Add(1)
				if got := req.Header.Get("Authorization"); got != "Bearer access-token" {
					t.Fatalf("GET Authorization = %q, want Bearer access-token", got)
				}
				if got := req.Header.Get("Content-Type"); got != "" {
					t.Fatalf("GET Content-Type = %q, want omitted", got)
				}
				if got := req.Header.Get("Accept"); got != "" {
					t.Fatalf("GET Accept = %q, want omitted", got)
				}
				if got := req.Header.Get("X-Goog-Api-Client"); got != "" {
					t.Fatalf("GET X-Goog-Api-Client = %q, want omitted", got)
				}
				if got := req.Header.Get("User-Agent"); !strings.HasPrefix(got, "antigravity/hub/") || strings.Contains(got, "google-api-nodejs-client/") {
					t.Fatalf("GET User-Agent = %q, want pure-Go Hub UA", got)
				}
				if n < 2 {
					return jsonResponse(`{"done":false,"name":"operations/onboard-op-42"}`), nil
				}
				return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":{"id":"lro-proj-42"}}}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				return nil, nil
			}
		})})
		auth.setOnboardPollingForTest(0, 5)

		projectID, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
		if err != nil {
			t.Fatalf("OnboardUser() error = %v", err)
		}
		if projectID != "lro-proj-42" {
			t.Fatalf("projectID = %q, want lro-proj-42", projectID)
		}
		if postCalls.Load() != 1 || getCalls.Load() != 2 {
			t.Fatalf("calls POST=%d GET=%d, want 1/2", postCalls.Load(), getCalls.Load())
		}
	})

	t.Run("strips single leading v1internal prefix from op.Name without doubling", func(t *testing.T) {
		for _, rawName := range []string{
			"v1internal/operations/op-prefixed-1",
			"/v1internal/operations/op-prefixed-1",
		} {
			var postCalls, getCalls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
					postCalls.Add(1)
					return jsonResponse(`{"done":false,"name":"` + rawName + `"}`), nil
				case req.Method == http.MethodGet && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/op-prefixed-1":
					getCalls.Add(1)
					return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":{"id":"prefixed-proj"}}}`), nil
				default:
					t.Fatalf("unexpected request for rawName=%q: %s %s", rawName, req.Method, req.URL.String())
					return nil, nil
				}
			})})
			auth.setOnboardPollingForTest(0, 3)

			projectID, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
			if err != nil {
				t.Fatalf("OnboardUser(rawName=%q) error = %v", rawName, err)
			}
			if projectID != "prefixed-proj" {
				t.Fatalf("projectID = %q, want prefixed-proj", projectID)
			}
			if postCalls.Load() != 1 || getCalls.Load() != 1 {
				t.Fatalf("calls POST=%d GET=%d, want 1/1", postCalls.Load(), getCalls.Load())
			}
		}
	})

	t.Run("shared 30s deadline applies across entire POST and GET LRO polling sequence", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var postCalls, getCalls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				sleepOrCancel := func(d time.Duration) error {
					timer := time.NewTimer(d)
					defer timer.Stop()
					select {
					case <-req.Context().Done():
						return req.Context().Err()
					case <-timer.C:
						return nil
					}
				}
				switch {
				case req.Method == http.MethodPost && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal:onboardUser":
					postCalls.Add(1)
					if errWait := sleepOrCancel(20 * time.Second); errWait != nil {
						return nil, errWait
					}
					return jsonResponse(`{"done":false,"name":"operations/shared-deadline-1"}`), nil
				case req.Method == http.MethodGet && req.URL.String() == "https://daily-cloudcode-pa.googleapis.com/v1internal/operations/shared-deadline-1":
					getCalls.Add(1)
					if errWait := sleepOrCancel(15 * time.Second); errWait != nil {
						return nil, errWait
					}
					return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"should-have-timed-out"}}`), nil
				default:
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
					return nil, nil
				}
			})})
			auth.setOnboardPollingForTest(0, 5)

			start := time.Now()
			_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
			elapsed := time.Since(start)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("OnboardUser() err = %v, want context.DeadlineExceeded (elapsed=%s)", err, elapsed)
			}
			if elapsed != 30*time.Second {
				t.Fatalf("elapsed = %s, want shared 30s deadline", elapsed)
			}
			if postCalls.Load() != 1 || getCalls.Load() != 1 {
				t.Fatalf("calls POST=%d GET=%d, want 1/1", postCalls.Load(), getCalls.Load())
			}
		})
	})

	t.Run("dynamic endpoint fallback only on endpoint-unsupported statuses and never duplicates POST on transport error", func(t *testing.T) {
		const dynamicEndpoint = "https://regional-cloudcode-pa.googleapis.com"
		for _, tc := range []struct {
			name         string
			statusCode   int
			transportErr error
			wantFallback bool
		}{
			{name: "http_404_falls_back", statusCode: http.StatusNotFound, wantFallback: true},
			{name: "http_405_falls_back", statusCode: http.StatusMethodNotAllowed, wantFallback: true},
			{name: "http_501_falls_back", statusCode: http.StatusNotImplemented, wantFallback: true},
			{name: "http_503_no_duplicate_post", statusCode: http.StatusServiceUnavailable, wantFallback: false},
			{name: "ambiguous_transport_eof_no_duplicate_post", transportErr: io.ErrUnexpectedEOF, wantFallback: false},
			{name: "ambiguous_timeout_no_duplicate_post", transportErr: context.DeadlineExceeded, wantFallback: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var dynamicPosts, dailyPosts atomic.Int32
				auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case dynamicEndpoint + "/v1internal:onboardUser":
						dynamicPosts.Add(1)
						if tc.transportErr != nil {
							return nil, tc.transportErr
						}
						return &http.Response{
							StatusCode: tc.statusCode,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":` + strconv.Itoa(tc.statusCode) + `,"message":"dynamic error"}}`)),
						}, nil
					case DailyAPIEndpoint + "/v1internal:onboardUser":
						dailyPosts.Add(1)
						return jsonResponse(`{"done":true,"response":{"cloudaicompanionProject":"daily-fb-proj"}}`), nil
					default:
						t.Fatalf("unexpected URL: %s", req.URL.String())
						return nil, nil
					}
				})})
				if !auth.UpdateEndpointURL(dynamicEndpoint) {
					t.Fatal("UpdateEndpointURL failed")
				}

				projectID, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
				if tc.wantFallback {
					if err != nil || projectID != "daily-fb-proj" {
						t.Fatalf("OnboardUser() = (%q, %v), want (daily-fb-proj, nil)", projectID, err)
					}
					if dynamicPosts.Load() != 1 || dailyPosts.Load() != 1 {
						t.Fatalf("POSTs dynamic=%d daily=%d, want 1/1", dynamicPosts.Load(), dailyPosts.Load())
					}
					return
				}
				if err == nil {
					t.Fatal("OnboardUser() error = nil, want non-nil error without duplicate daily POST")
				}
				if dynamicPosts.Load() != 1 || dailyPosts.Load() != 0 {
					t.Fatalf("POSTs dynamic=%d daily=%d, want 1/0 (must not duplicate POST)", dynamicPosts.Load(), dailyPosts.Load())
				}
			})
		}
	})

	t.Run("rejects unsafe SSRF or path-traversal LRO operation names", func(t *testing.T) {
		for _, badName := range []string{
			"../evil",
			"operations/../../steal",
			"v1internal",
			"/v1internal",
			"v1internal/",
			"v1internal/v1internal",
			"/v1internal/v1internal",
			"v1internal/v1internal/operations/op1",
			"/v1internal/v1internal/operations/op1",
			"v1internal/../evil",
			"v1internal/operations/1?foo=bar",
			"v1internal/operations/1#frag",
			"https://evil.example/operations/1",
			"operations/1?foo=bar",
			"operations/1#frag",
			"operations/1\\bad",
			"operations/bad space",
		} {
			var getCalled atomic.Bool
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet {
					getCalled.Store(true)
					t.Fatalf("must not issue GET for unsafe operation name %q: %s", badName, req.URL.String())
				}
				escaped := strings.ReplaceAll(badName, "\\", "\\\\")
				return jsonResponse(`{"done":false,"name":"` + escaped + `"}`), nil
			})})
			auth.setOnboardPollingForTest(0, 3)

			if _, err := auth.OnboardUser(context.Background(), "access-token", "free-tier"); err == nil {
				t.Fatalf("OnboardUser(badName=%q) error = nil, want error", badName)
			}
			if getCalled.Load() {
				t.Fatalf("unexpected GET issued for badName=%q", badName)
			}
		}
	})
}

func TestFetchProjectIDLoadCodeAssistTwoPassPaidTierResolution(t *testing.T) {
	t.Run("issues second pass with cloudaicompanionProject when pass 1 omits paidTier", func(t *testing.T) {
		var passCount atomic.Int32
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
				t.Fatalf("unexpected URL: %s", req.URL.String())
			}
			assertLoadCodeAssistHeaders(t, req)
			switch passCount.Add(1) {
			case 1:
				assertJSONContains(t, req, `"ideType":"ANTIGRAVITY"`)
				assertJSONNotContains(t, req, `"cloudaicompanionProject"`)
				return jsonResponse(`{"cloudaicompanionProject":"proj-2pass-1","currentTier":{"id":"free-tier"}}`), nil
			case 2:
				assertJSONContains(t, req, `"ideType":"ANTIGRAVITY"`)
				assertJSONContains(t, req, `"cloudaicompanionProject":"proj-2pass-1"`)
				return jsonResponse(`{"cloudaicompanionProject":"proj-2pass-1","paidTier":{"id":"g1-pro-tier"},"endpointUrl":"https://autopush-cloudcode-pa.sandbox.googleapis.com"}`), nil
			default:
				t.Fatalf("unexpected extra loadCodeAssist call")
				return nil, nil
			}
		})})

		projectID, paidTierID, err := auth.FetchProjectIDWithTier(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("FetchProjectIDWithTier() error = %v", err)
		}
		if projectID != "proj-2pass-1" {
			t.Fatalf("projectID = %q, want proj-2pass-1", projectID)
		}
		if passCount.Load() != 2 {
			t.Fatalf("loadCodeAssist calls = %d, want 2", passCount.Load())
		}
		if paidTierID != "g1-pro-tier" {
			t.Fatalf("paidTierID = %q, want g1-pro-tier", paidTierID)
		}
		if got := auth.EndpointURL(); got != "https://autopush-cloudcode-pa.sandbox.googleapis.com" {
			t.Fatalf("EndpointURL() = %q, want dynamic endpoint from pass 2", got)
		}
	})

	t.Run("skips second pass when pass 1 already resolves paidTier and isolates reused instance across accounts", func(t *testing.T) {
		var passCount atomic.Int32
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			passCount.Add(1)
			if req.Header.Get("Authorization") == "Bearer token-paid" {
				return jsonResponse(`{"cloudaicompanionProject":"proj-paid-pass1","paidTier":{"id":"g1-ultra-tier"}}`), nil
			}
			return jsonResponse(`{"cloudaicompanionProject":"proj-free-acct","currentTier":{"id":"free-tier"}}`), nil
		})})

		projectID, paidTierID, err := auth.FetchProjectIDWithTier(context.Background(), "token-paid")
		if err != nil {
			t.Fatalf("FetchProjectIDWithTier(paid) error = %v", err)
		}
		if projectID != "proj-paid-pass1" || paidTierID != "g1-ultra-tier" {
			t.Fatalf("got (%q, %q), want (proj-paid-pass1, g1-ultra-tier)", projectID, paidTierID)
		}
		if passCount.Load() != 1 {
			t.Fatalf("loadCodeAssist calls = %d, want 1 when pass 1 already has paidTier", passCount.Load())
		}

		// Reusing the same AntigravityAuth for a second account without paidTier MUST NOT leak g1-ultra-tier.
		projFree, tierFree, errFree := auth.FetchProjectIDWithTier(context.Background(), "token-free")
		if errFree != nil {
			t.Fatalf("FetchProjectIDWithTier(free) error = %v", errFree)
		}
		if projFree != "proj-free-acct" || tierFree != "" {
			t.Fatalf("free account got (%q, %q), want (proj-free-acct, empty)", projFree, tierFree)
		}
	})

	t.Run("pass 2 explicit HTTP 401 and 403 auth errors fail instead of downgrading to success", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			var calls atomic.Int32
			auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return jsonResponse(`{"cloudaicompanionProject":"proj-pass1"}`), nil
				}
				return &http.Response{
					StatusCode: status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":` + strconv.Itoa(status) + `,"message":"auth denied"}}`)),
				}, nil
			})})

			_, _, err := auth.FetchProjectIDWithTier(context.Background(), "access-token")
			var httpErr *HTTPStatusError
			if !errors.As(err, &httpErr) || httpErr.StatusCode() != status {
				t.Fatalf("pass 2 status %d: err = %v, want *HTTPStatusError %d", status, err, status)
			}
		}
	})

	t.Run("pass 2 transient 503 warns and gracefully falls back to pass 1 projectID", func(t *testing.T) {
		var calls atomic.Int32
		auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return jsonResponse(`{"cloudaicompanionProject":"proj-pass1-fallback"}`), nil
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":503,"status":"UNAVAILABLE","message":"transient"}}`)),
			}, nil
		})})

		projectID, paidTierID, err := auth.FetchProjectIDWithTier(context.Background(), "access-token")
		if err != nil {
			t.Fatalf("pass 2 transient 503 error = %v, want graceful fallback to pass 1 projectID", err)
		}
		if projectID != "proj-pass1-fallback" || paidTierID != "" {
			t.Fatalf("got (%q, %q), want (proj-pass1-fallback, empty)", projectID, paidTierID)
		}
	})
}

func TestAntigravityAuthErrorRedactsInlineSecretsAndAppealPLT(t *testing.T) {
	const fullAppeal = "https://accounts.google.com/appeal?plt=SECRET_AUTH_PLT_77&hl=en"
	tosBody := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Denied ya29.a0AfB_authSecret 1//0gAuthRefresh sk-proj-0123456789abcdef8888","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"` + fullAppeal + `"}}]}}`
	auth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(tosBody)),
		}, nil
	})})

	_, err := auth.OnboardUser(context.Background(), "access-token", "free-tier")
	var httpErr *HTTPStatusError
	if !errors.As(err, &httpErr) || httpErr == nil {
		t.Fatalf("expected *HTTPStatusError, got %T (%v)", err, err)
	}
	for _, leaked := range []string{"SECRET_AUTH_PLT_77", "ya29.a0AfB_authSecret", "1//0gAuthRefresh", "sk-proj-0123456789abcdef8888"} {
		if strings.Contains(httpErr.Error(), leaked) {
			t.Fatalf("HTTPStatusError.Error() leaked %q: %s", leaked, httpErr.Error())
		}
	}
	if !strings.Contains(string(httpErr.ResponseBody()), fullAppeal) {
		t.Fatalf("ResponseBody() did not preserve full appeal_url for internal metadata extraction: %s", httpErr.ResponseBody())
	}

	rpcSummary := (GoogleInBandRPCError{
		Code:    7,
		Status:  "PERMISSION_DENIED",
		Message: "bad ya29.a0AfB_rpcTok 1//0gRpcRef https://accounts.google.com/appeal?plt=RPC_PLT_SECRET",
	}).Summary()
	for _, leaked := range []string{"ya29.a0AfB_rpcTok", "1//0gRpcRef", "RPC_PLT_SECRET"} {
		if strings.Contains(rpcSummary, leaked) {
			t.Fatalf("GoogleInBandRPCError.Summary() leaked %q: %s", leaked, rpcSummary)
		}
	}

	t.Run("RPC Summary redacts bare credentials in Status and Message while preserving raw internal fields", func(t *testing.T) {
		strBody := []byte(`{"error":"ya29.example"}`)
		parsedStr, okStr := ParseGoogleInBandRPCError(strBody)
		if !okStr {
			t.Fatal("ParseGoogleInBandRPCError(string form) = false, want true")
		}
		if parsedStr.Status != "ya29.example" || parsedStr.Message != "ya29.example" {
			t.Fatalf("raw fields altered: status=%q message=%q", parsedStr.Status, parsedStr.Message)
		}
		strSummary := parsedStr.Summary()
		if strings.Contains(strSummary, "ya29.example") || !strings.Contains(strSummary, "[REDACTED]") {
			t.Fatalf("Summary() leaked or failed to redact string-form RPC status: %q", strSummary)
		}

		// A secret straddling the 64-byte status truncation boundary must be redacted before truncation.
		longStrBody := []byte(`{"error":"` + strings.Repeat("x", 56) + ` sk-proj-0123456789abcdef9999"}`)
		parsedLong, okLong := ParseGoogleInBandRPCError(longStrBody)
		if !okLong {
			t.Fatal("ParseGoogleInBandRPCError(long string form) = false, want true")
		}
		longSummary := parsedLong.Summary()
		if strings.Contains(longSummary, "sk-proj-") || strings.Contains(longSummary, "0123456789") {
			t.Fatalf("Summary() leaked boundary-straddling secret in Status: %q", longSummary)
		}

		objBody := []byte(`{"error":{"status":"ya29.example","message":"denied 1//0gObjRef appeal denied: plt=PRIVATE_VALUE"}}`)
		parsedObj, okObj := ParseGoogleInBandRPCError(objBody)
		if !okObj {
			t.Fatal("ParseGoogleInBandRPCError(object form) = false, want true")
		}
		if parsedObj.Status != "ya29.example" || parsedObj.RawStatus != "ya29.example" {
			t.Fatalf("raw object status altered: status=%q raw=%q", parsedObj.Status, parsedObj.RawStatus)
		}
		objSummary := parsedObj.Summary()
		for _, leaked := range []string{"ya29.example", "1//0gObjRef", "PRIVATE_VALUE"} {
			if strings.Contains(objSummary, leaked) {
				t.Fatalf("object Summary() leaked %q: %q", leaked, objSummary)
			}
		}
		if !strings.Contains(objSummary, "status=[REDACTED]") {
			t.Fatalf("object Summary() = %q, want status=[REDACTED]", objSummary)
		}
	})

	t.Run("OAuth /token and /userinfo non-2xx errors allowlist structured JSON fields and exclude extra fields", func(t *testing.T) {
		tokenBody := `{"error":"invalid_grant","error_description":"Token expired ya29.a0AfB_descTok","refresh_token":"unprefixed-refresh-secret-999","extra_secret":"should-never-appear"}`
		tokenAuth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tokenBody)),
			}, nil
		})})
		_, errTok := tokenAuth.ExchangeCodeForTokensWithPKCE(context.Background(), "code-1", "http://localhost/cb", "verifier-1")
		if errTok == nil {
			t.Fatal("ExchangeCodeForTokensWithPKCE() error = nil, want non-nil")
		}
		tokMsg := errTok.Error()
		if !strings.Contains(tokMsg, "invalid_grant") || !strings.Contains(tokMsg, "Token expired") {
			t.Fatalf("token error missing allowlisted OAuth2 fields: %q", tokMsg)
		}
		for _, leaked := range []string{"unprefixed-refresh-secret-999", "should-never-appear", "ya29.a0AfB_descTok"} {
			if strings.Contains(tokMsg, leaked) {
				t.Fatalf("token error leaked %q: %q", leaked, tokMsg)
			}
		}

		userInfoBody := `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Invalid token ya29.a0AfB_uiTok"},"refresh_token":"unprefixed-ui-refresh-secret"}`
		uiAuth := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(userInfoBody)),
			}, nil
		})})
		_, errUI := uiAuth.FetchUserInfo(context.Background(), "access-token")
		if errUI == nil {
			t.Fatal("FetchUserInfo() error = nil, want non-nil")
		}
		uiMsg := errUI.Error()
		if !strings.Contains(uiMsg, "UNAUTHENTICATED") || !strings.Contains(uiMsg, "Invalid token") {
			t.Fatalf("userinfo error missing allowlisted RPC fields: %q", uiMsg)
		}
		for _, leaked := range []string{"unprefixed-ui-refresh-secret", "ya29.a0AfB_uiTok"} {
			if strings.Contains(uiMsg, leaked) {
				t.Fatalf("userinfo error leaked %q: %q", leaked, uiMsg)
			}
		}

		// Valid JSON without any allowlisted OAuth2/RPC error fields must emit no extra fields.
		if got := FormatOAuthErrorBody([]byte(`{"refresh_token":"unprefixed-secret-only","access_token":"raw-secret"}`)); got != "" {
			t.Fatalf("FormatOAuthErrorBody(unlisted JSON) = %q, want empty", got)
		}

		// Non-JSON bodies use bounded redacted fallback.
		plainFallback := FormatOAuthErrorBody([]byte("upstream denied: plt=PRIVATE_VALUE ya29.a0AfB_plain " + strings.Repeat("z", 400)))
		if strings.Contains(plainFallback, "PRIVATE_VALUE") || strings.Contains(plainFallback, "ya29.a0AfB_plain") {
			t.Fatalf("FormatOAuthErrorBody(non-JSON) leaked secret: %q", plainFallback)
		}
		if len(plainFallback) > maxOAuthErrorFallbackSnippetBytes {
			t.Fatalf("FormatOAuthErrorBody(non-JSON) len = %d, want <= %d", len(plainFallback), maxOAuthErrorFallbackSnippetBytes)
		}
	})

	t.Run("truncated >8 KiB OAuth JSON error never falls back to plaintext and never leaks unprefixed secrets", func(t *testing.T) {
		oversizedBody := `{"refresh_token":"opaque-value","error":"invalid_grant","padding":"` + strings.Repeat("a", maxAntigravityAuthErrorMessageBytes+512) + `"}`
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(oversizedBody)),
			}, nil
		})
		authSvc := NewAntigravityAuth(nil, &http.Client{Transport: rt})

		_, errTok := authSvc.ExchangeCodeForTokensWithPKCE(context.Background(), "code-trunc", "http://localhost/cb", "verifier-trunc")
		if errTok == nil {
			t.Fatal("ExchangeCodeForTokensWithPKCE(>8KiB error) = nil, want error")
		}
		if !strings.Contains(errTok.Error(), "truncated response body") {
			t.Fatalf("ExchangeCodeForTokensWithPKCE(>8KiB error) = %q, want truncated response body", errTok.Error())
		}
		for _, leaked := range []string{"refresh_token", "opaque-value"} {
			if strings.Contains(errTok.Error(), leaked) {
				t.Fatalf("ExchangeCodeForTokensWithPKCE(>8KiB error) leaked %q: %q", leaked, errTok.Error())
			}
		}

		_, errUI := authSvc.FetchUserInfo(context.Background(), "access-token")
		if errUI == nil {
			t.Fatal("FetchUserInfo(>8KiB error) = nil, want error")
		}
		if !strings.Contains(errUI.Error(), "truncated response body") {
			t.Fatalf("FetchUserInfo(>8KiB error) = %q, want truncated response body", errUI.Error())
		}
		for _, leaked := range []string{"refresh_token", "opaque-value"} {
			if strings.Contains(errUI.Error(), leaked) {
				t.Fatalf("FetchUserInfo(>8KiB error) leaked %q: %q", leaked, errUI.Error())
			}
		}

		// Truncated/malformed JSON starting with '{' or '[' (with or without UTF-8 BOM)
		// must never echo raw bytes as plaintext in FormatOAuthErrorBody.
		for _, malformed := range []string{
			`{"refresh_token":"opaque-value","error":"invalid_grant`,
			`[{"refresh_token":"opaque-value"`,
			"\xef\xbb\xbf" + `{"refresh_token":"opaque-value"`,
		} {
			if got := FormatOAuthErrorBody([]byte(malformed)); got != "" {
				t.Fatalf("FormatOAuthErrorBody(%q) = %q, want empty", malformed, got)
			}
		}
	})

	t.Run("non-string RPC status and message fields are detected without serializing nested objects or numeric statuses", func(t *testing.T) {
		for _, emptyBody := range []string{
			`{"error":null}`,
			`{"error":""}`,
			`{"error":{}}`,
			`{"error":false}`,
			`{"error":0}`,
			`{"error":{"code":0}}`,
			`{"error":{"code":"0"}}`,
			`{"error":{"code":"0.0"}}`,
			`{"response":{"error":{"code":"0"}}}`,
			`{"error":{"message":null}}`,
			`{"error":{"details":[]}}`,
		} {
			if parsedEmpty, okEmpty := ParseGoogleInBandRPCError([]byte(emptyBody)); okEmpty {
				t.Fatalf("ParseGoogleInBandRPCError(%s) = (%+v, true), want false", emptyBody, parsedEmpty)
			}
		}

		// Non-zero / non-numeric string codes must still be treated as RPC errors.
		if _, okNonZeroStrCode := ParseGoogleInBandRPCError([]byte(`{"error":{"code":"INTERNAL"}}`)); !okNonZeroStrCode {
			t.Fatal("ParseGoogleInBandRPCError(string code INTERNAL) = false, want true")
		}

		// HTTP 200 with string proto3 OK code "0" must not be turned into HTTP 502.
		okZeroCodeRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"0"}}`)),
			}, nil
		})
		okZeroCodeSvc := NewAntigravityAuth(nil, &http.Client{Transport: okZeroCodeRT})
		if _, errZeroCode := okZeroCodeSvc.ClaimAICodeBankedQuotaResetWithAuthMode(context.Background(), "tok", "https://daily-cloudcode-pa.googleapis.com", "proj-1", "", "rst-1", "req-1"); errZeroCode != nil {
			t.Fatalf("ClaimAICodeBankedQuotaResetWithAuthMode(HTTP 200 string code 0) = %v, want nil", errZeroCode)
		}

		nestedMsgBody := []byte(`{"error":{"message":{"refresh_token":"opaque-value"}}}`)
		parsedNested, okNested := ParseGoogleInBandRPCError(nestedMsgBody)
		if !okNested {
			t.Fatal("ParseGoogleInBandRPCError(nested message object only) = false, want true")
		}
		if parsedNested.Code != 0 || parsedNested.Status != "" || parsedNested.Message != "" {
			t.Fatalf("ParseGoogleInBandRPCError(nested message object only) = %+v, want empty scalar fields", parsedNested)
		}
		nestedSummary := parsedNested.Summary()
		if nestedSummary != "unknown RPC error" {
			t.Fatalf("nested Summary() = %q, want %q", nestedSummary, "unknown RPC error")
		}
		for _, leaked := range []string{"refresh_token", "opaque-value", "{", "}"} {
			if strings.Contains(nestedSummary, leaked) {
				t.Fatalf("nested Summary() leaked %q: %q", leaked, nestedSummary)
			}
		}
		if got := FormatOAuthErrorBody(nestedMsgBody); got != "" {
			t.Fatalf("FormatOAuthErrorBody(nested message object) = %q, want empty", got)
		}

		// HTTP 200 with non-string error envelope must never be treated as success.
		reasonBody := `{"error":{"message":{"reason":"denied","refresh_token":"opaque-claim-secret"}}}`
		claimRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reasonBody)),
			}, nil
		})
		claimSvc := NewAntigravityAuth(nil, &http.Client{Transport: claimRT})
		_, errClaim := claimSvc.ClaimAICodeBankedQuotaResetWithAuthMode(context.Background(), "tok", "https://daily-cloudcode-pa.googleapis.com", "proj-1", "", "rst-1", "req-1")
		if errClaim == nil {
			t.Fatal("ClaimAICodeBankedQuotaResetWithAuthMode(HTTP 200 non-string error envelope) = nil, want error")
		}
		var httpClaimErr *HTTPStatusError
		if !errors.As(errClaim, &httpClaimErr) || httpClaimErr.StatusCode() != http.StatusBadGateway {
			t.Fatalf("ClaimAICodeBankedQuotaResetWithAuthMode() err = %v, want *HTTPStatusError 502", errClaim)
		}
		for _, leaked := range []string{"denied", "reason", "refresh_token", "opaque-claim-secret"} {
			if strings.Contains(errClaim.Error(), leaked) {
				t.Fatalf("ClaimAICodeBankedQuotaResetWithAuthMode() leaked %q: %q", leaked, errClaim.Error())
			}
		}

		nestedWithCodeBody := []byte(`{"error":{"code":400,"status":{"refresh_token":"opaque-status"},"message":{"refresh_token":"opaque-value"}}}`)
		parsedWithCode, okWithCode := ParseGoogleInBandRPCError(nestedWithCodeBody)
		if !okWithCode || parsedWithCode.Code != 400 || parsedWithCode.Status != "" || parsedWithCode.Message != "" {
			t.Fatalf("ParseGoogleInBandRPCError(nested status/message with code) = (%+v, %v), want code=400 and empty status/message", parsedWithCode, okWithCode)
		}
		if gotSummary := FormatOAuthErrorBody(nestedWithCodeBody); gotSummary != "code=400" {
			t.Fatalf("FormatOAuthErrorBody(nested status/message with code) = %q, want %q", gotSummary, "code=400")
		}

		wrappedNestedBody := []byte(`{"response":{"error":{"status":["opaque-arr"],"message":{"refresh_token":"opaque-value"}}}}`)
		parsedWrapped, okWrapped := ParseGoogleInBandRPCError(wrappedNestedBody)
		if !okWrapped {
			t.Fatal("ParseGoogleInBandRPCError(wrapped nested object/array) = false, want true")
		}
		if parsedWrapped.Code != 0 || parsedWrapped.Status != "" || parsedWrapped.Message != "" {
			t.Fatalf("ParseGoogleInBandRPCError(wrapped nested object/array) = %+v, want empty scalar fields", parsedWrapped)
		}
		wrappedSummary := parsedWrapped.Summary()
		for _, leaked := range []string{"opaque-arr", "refresh_token", "opaque-value", "[", "{"} {
			if strings.Contains(wrappedSummary, leaked) {
				t.Fatalf("wrapped Summary() leaked %q: %q", leaked, wrappedSummary)
			}
		}
		if gotWrapped := FormatOAuthErrorBody(wrappedNestedBody); gotWrapped != "" {
			t.Fatalf("FormatOAuthErrorBody(wrapped nested object/array) = %q, want empty", gotWrapped)
		}

		if gotNumericStatus := FormatOAuthErrorBody([]byte(`{"error":{"code":403,"status":7,"message":"denied"}}`)); gotNumericStatus != "code=403, denied" {
			t.Fatalf("FormatOAuthErrorBody(numeric status) = %q, want %q", gotNumericStatus, "code=403, denied")
		}

		numericOnlyBody := []byte(`{"error":{"status":123456789}}`)
		parsedNumOnly, okNumOnly := ParseGoogleInBandRPCError(numericOnlyBody)
		if !okNumOnly || parsedNumOnly.Status != "123456789" || parsedNumOnly.RawStatus != "" {
			t.Fatalf("ParseGoogleInBandRPCError(numeric status only) = (%+v, %v), want Status=123456789 empty RawStatus ok=true", parsedNumOnly, okNumOnly)
		}
		numSummary := parsedNumOnly.Summary()
		if strings.Contains(numSummary, "123456789") || strings.Contains(numSummary, "status=") {
			t.Fatalf("Summary(numeric status only) leaked numeric status: %q", numSummary)
		}
		if gotNumOAuth := FormatOAuthErrorBody(numericOnlyBody); gotNumOAuth != "" {
			t.Fatalf("FormatOAuthErrorBody(numeric status only) = %q, want empty", gotNumOAuth)
		}

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(nestedMsgBody))),
			}, nil
		})
		authSvc := NewAntigravityAuth(nil, &http.Client{Transport: rt})
		_, errTok := authSvc.ExchangeCodeForTokensWithPKCE(context.Background(), "code-nested", "http://localhost/cb", "verifier-nested")
		if errTok == nil {
			t.Fatal("ExchangeCodeForTokensWithPKCE(nested message) = nil, want error")
		}
		for _, leaked := range []string{"refresh_token", "opaque-value"} {
			if strings.Contains(errTok.Error(), leaked) {
				t.Fatalf("ExchangeCodeForTokensWithPKCE(nested message) leaked %q: %q", leaked, errTok.Error())
			}
		}

		numRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(numericOnlyBody))),
			}, nil
		})
		numAuthSvc := NewAntigravityAuth(nil, &http.Client{Transport: numRT})
		_, errNumTok := numAuthSvc.ExchangeCodeForTokensWithPKCE(context.Background(), "code-num", "http://localhost/cb", "verifier-num")
		if errNumTok == nil {
			t.Fatal("ExchangeCodeForTokensWithPKCE(numeric status only) = nil, want error")
		}
		if strings.Contains(errNumTok.Error(), "123456789") || strings.Contains(errNumTok.Error(), "status=123456789") {
			t.Fatalf("ExchangeCodeForTokensWithPKCE(numeric status only) leaked numeric status: %q", errNumTok.Error())
		}
	})
}

func TestParseGoogleInBandRPCError_MultiElementArray(t *testing.T) {
	quotaArr := []byte(`[{"candidates":[]},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}]`)
	gotQuota, okQuota := ParseGoogleInBandRPCError(quotaArr)
	if !okQuota || gotQuota.Code != 429 || gotQuota.Status != "RESOURCE_EXHAUSTED" || gotQuota.RawStatus != "RESOURCE_EXHAUSTED" || gotQuota.Message != "quota exceeded" {
		t.Fatalf("ParseGoogleInBandRPCError(arr[1] 429) = (%+v, %v), want code=429 status=RESOURCE_EXHAUSTED message=quota exceeded", gotQuota, okQuota)
	}

	locArr := []byte(`[{"candidates":[],"error":null},{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}}]`)
	gotLoc, okLoc := ParseGoogleInBandRPCError(locArr)
	if !okLoc || gotLoc.Code != 403 || gotLoc.RawStatus != "PERMISSION_DENIED" || !gotLoc.IsLocationNotEligible || gotLoc.DetectedLocation != "CN" {
		t.Fatalf("ParseGoogleInBandRPCError(arr[1] LOCATION_NOT_ELIGIBLE) = (%+v, %v), want 403 LOCATION_NOT_ELIGIBLE CN", gotLoc, okLoc)
	}

	tosArr := []byte(`[{"candidates":[]},{"error":{"code":403,"status":"PERMISSION_DENIED","message":"blocked","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`)
	gotTOS, okTOS := ParseGoogleInBandRPCError(tosArr)
	if !okTOS || gotTOS.Code != 403 || gotTOS.RawStatus != "PERMISSION_DENIED" || gotTOS.Message != "blocked" || !gotTOS.HasStrictDenial || gotTOS.StrictDenialReason != "TOS_VIOLATION" {
		t.Fatalf("ParseGoogleInBandRPCError(arr[1] TOS_VIOLATION) = (%+v, %v), want 403 PERMISSION_DENIED TOS_VIOLATION", gotTOS, okTOS)
	}

	zeroThenErrArr := []byte(`[{"error":{"code":0}},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}]`)
	gotZeroThenErr, okZeroThenErr := ParseGoogleInBandRPCError(zeroThenErrArr)
	if !okZeroThenErr || gotZeroThenErr.Code != 429 || gotZeroThenErr.RawStatus != "RESOURCE_EXHAUSTED" {
		t.Fatalf("ParseGoogleInBandRPCError(code 0 then 429) = (%+v, %v), want 429 RESOURCE_EXHAUSTED", gotZeroThenErr, okZeroThenErr)
	}

	unrelatedDetailsObj := []byte(`{"error":{"code":0},"details":[{"unrelated":1}]}`)
	if gotUnrelated, okUnrelated := ParseGoogleInBandRPCError(unrelatedDetailsObj); okUnrelated {
		t.Fatalf("ParseGoogleInBandRPCError(code 0 with unrelated details) = (%+v, true), want false", gotUnrelated)
	}
}

func TestContactSupportTOSViolationReasons(t *testing.T) {
	contactSupportReasons := []string{
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	}

	for _, reason := range contactSupportReasons {
		t.Run(reason, func(t *testing.T) {
			if !IsStrictAICodeDenialReason(reason) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", reason)
			}
			if !IsStrictAICodeDenialReason(" " + strings.ToLower(reason) + " ") {
				t.Fatalf("IsStrictAICodeDenialReason(normalized %q) = false, want true", reason)
			}

			if got := (GoogleRPCErrorInfo{Reason: reason}).DenialPriority(); got != 30 {
				t.Fatalf("DenialPriority(%q) = %d, want 30", reason, got)
			}
			if got := (GoogleRPCErrorInfo{Reason: reason, Domain: "aicode.googleapis.com"}).DenialPriority(); got != 31 {
				t.Fatalf("DenialPriority(%q, aicode) = %d, want 31", reason, got)
			}

			// Must outrank VALIDATION_REQUIRED (priority 20) and override secondary reasons.
			mixedBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"aicode.googleapis.com"},` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"CN"}},` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"aicode.googleapis.com"},` +
				`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `","domain":"cloudcode-pa.googleapis.com","metadata":{"appeal_url":"https://forms.gle/supportAppeal"}}` +
				`]}}`)
			summary := SummarizeGoogleRPCErrorInfo(mixedBody)
			if summary.StrictDenialReason != reason {
				t.Fatalf("SummarizeGoogleRPCErrorInfo(mixed).StrictDenialReason = %q, want %q", summary.StrictDenialReason, reason)
			}
			parsed, okParsed := ParseGoogleInBandRPCError(mixedBody)
			if !okParsed || !parsed.HasStrictDenial || parsed.StrictDenialReason != reason {
				t.Fatalf("ParseGoogleInBandRPCError(mixed) = (%+v, %v), want HasStrictDenial=true StrictDenialReason=%q", parsed, okParsed, reason)
			}

			// Untyped legacy details must still trigger strict denial stop without setting HasErrorInfo.
			untypedBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"reason":"` + reason + `"}]}}`)
			parsedUntyped, okUntyped := ParseGoogleInBandRPCError(untypedBody)
			if !okUntyped || parsedUntyped.HasErrorInfo || !parsedUntyped.HasStrictDenial || parsedUntyped.StrictDenialReason != reason || parsedUntyped.IsScopeInsufficient {
				t.Fatalf("ParseGoogleInBandRPCError(untyped) = (%+v, %v), want HasErrorInfo=false HasStrictDenial=true StrictDenialReason=%q IsScopeInsufficient=false", parsedUntyped, okUntyped, reason)
			}
		})
	}
}

func TestFetchProjectIDCLIProfileOmitsEligibilityMode(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli"}}
	auth := NewAntigravityAuth(cfg, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if strings.Contains(string(body), `"mode"`) {
			t.Fatalf("CLI runtime loadCodeAssist must not send mode: %s", body)
		}
		return jsonResponse(`{"cloudaicompanionProject":"proj-cli-mode"}`), nil
	})})
	projectID, err := auth.FetchProjectID(context.Background(), "access-token")
	if err != nil {
		t.Fatalf("FetchProjectID error: %v", err)
	}
	if projectID != "proj-cli-mode" {
		t.Fatalf("projectID = %q, want proj-cli-mode", projectID)
	}
}

func TestFetchLoginProjectCLIProfileKeepsEligibilityMode(t *testing.T) {
	cfg := &config.Config{Antigravity: config.AntigravityConfig{ClientProfile: "cli"}}
	auth := NewAntigravityAuth(cfg, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		// Login must request eligibility even under the CLI profile: the default
		// onboarding tier is only returned with FULL_ELIGIBILITY_CHECK.
		assertJSONContains(t, req, `"mode":"FULL_ELIGIBILITY_CHECK"`)
		return jsonResponse(`{"cloudaicompanionProject":"proj-login-123","allowedTiers":[{"id":"free-tier","isDefault":true}]}`), nil
	})})
	project, err := auth.FetchLoginProject(context.Background(), "access-token")
	if err != nil {
		t.Fatalf("FetchLoginProject error: %v", err)
	}
	if project.ID != "proj-login-123" {
		t.Fatalf("project.ID = %q, want proj-login-123", project.ID)
	}
}

func TestShortUserAgentConcurrentWithSetClientProfile(t *testing.T) {
	auth := NewAntigravityAuth(nil, &http.Client{})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = auth.shortUserAgent() }()
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				auth.SetClientProfile("cli")
			} else {
				auth.SetClientProfile("hub")
			}
		}(i)
	}
	wg.Wait()
}
