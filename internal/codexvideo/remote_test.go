package codexvideo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

type recordedRequest struct {
	Method string
	URL    string
	Header http.Header
	Body   string
}

type fakeTransport struct {
	mu       sync.Mutex
	requests []recordedRequest
	handle   func(req recordedRequest, index int) *http.Response
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}
	if req.ContentLength >= 0 && req.Body != nil && int64(len(body)) != req.ContentLength {
		return nil, fmt.Errorf("content length %d does not match body %d", req.ContentLength, len(body))
	}
	recorded := recordedRequest{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone(), Body: string(body)}
	f.mu.Lock()
	f.requests = append(f.requests, recorded)
	index := len(f.requests) - 1
	f.mu.Unlock()
	resp := f.handle(recorded, index)
	if resp == nil {
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
	}
	resp.Request = req
	return resp, nil
}

func (f *fakeTransport) all() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func response(status int, contentType, body string, headers ...string) *http.Response {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		header.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

func noSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var sleeps []time.Duration
	previous := sleepContext
	sleepContext = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	t.Cleanup(func() { sleepContext = previous })
	return &sleeps
}

func newRemote(transport http.RoundTripper) Remote {
	return Remote{Client: &http.Client{Transport: transport}, Token: "test-token", AccountID: "acct-1"}
}

func assertJSONEqual(t *testing.T, name, got, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal([]byte(got), &gotValue); err != nil {
		t.Fatalf("%s: invalid JSON %q: %v", name, got, err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("%s: invalid expected JSON: %v", name, err)
	}
	gotNorm, _ := json.Marshal(gotValue)
	wantNorm, _ := json.Marshal(wantValue)
	if string(gotNorm) != string(wantNorm) {
		t.Fatalf("%s = %s, want %s", name, gotNorm, wantNorm)
	}
}

const signedUploadURL = "https://acct.blob.core.windows.net/files/file_abc?sig=secret-signature"

type cleanupTransport func(*http.Request) (*http.Response, error)

func (f cleanupTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSessionClosePropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called := false
	r := newRemote(cleanupTransport(func(req *http.Request) (*http.Response, error) {
		called = true
		if req.Method != http.MethodDelete {
			t.Fatalf("unexpected method %s", req.Method)
		}
		cancel()
		if req.Context().Err() != context.Canceled {
			t.Error("DELETE detached from caller cancellation")
		}
		return nil, context.Canceled
	}))
	s := mcpSession{client: r.httpClient(), remote: r, sessionID: "fixture"}
	s.close(ctx)
	if !called {
		t.Fatal("missing session DELETE")
	}
}

func TestFinalizeWaitsForUpstream(t *testing.T) {
	noSleep(t)
	previous := nowFunc
	t.Cleanup(func() { nowFunc = previous })
	now := time.Unix(0, 0)
	nowFunc = func() time.Time { return now }
	tr := &fakeTransport{handle: func(_ recordedRequest, index int) *http.Response {
		if index == 0 {
			now = now.Add(time.Minute)
			return response(200, "application/json", `{"status":"retry"}`)
		}
		return response(200, "application/json", `{"status":"success","download_url":"https://example.invalid/video"}`)
	}}
	r := newRemote(tr)
	if err := r.finalize(t.Context(), r.httpClient(), "file_test", nil); err != nil {
		t.Fatal(err)
	}
	if len(tr.all()) != 2 {
		t.Fatal("expected retry followed by success")
	}
}

func TestUploadCreatesPutsAndFinalizes(t *testing.T) {
	sleeps := noSleep(t)
	transport := &fakeTransport{}
	finalizeCalls := 0
	transport.handle = func(req recordedRequest, _ int) *http.Response {
		switch {
		case req.Method == http.MethodPost && req.URL == "https://chatgpt.com/backend-api/files":
			return response(200, "application/json", `{"file_id":"file_abc","upload_url":"`+signedUploadURL+`","upload_headers":{"Content-Type":"video/mp4","x-ms-meta-purpose":"codex","Authorization":"Bearer leaked","ChatGPT-Account-ID":"other"}}`)
		case req.Method == http.MethodPut && req.URL == signedUploadURL:
			return response(201, "", "")
		case req.Method == http.MethodPost && req.URL == "https://chatgpt.com/backend-api/files/file_abc/uploaded":
			finalizeCalls++
			if finalizeCalls == 1 {
				return response(200, "application/json", `{"status":"retry"}`)
			}
			return response(200, "application/json", `{"status":"success","download_url":"https://files.oaiusercontent.com/file_abc","file_name":"video.mp4","mime_type":"video/mp4"}`)
		}
		return nil
	}

	ref, err := newRemote(transport).Upload(context.Background(), []byte("hello"), "gpt-5.5")
	if err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	if ref != "sediment://file_abc" {
		t.Fatalf("Upload() = %q, want sediment://file_abc", ref)
	}
	requests := transport.all()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want 4", len(requests))
	}

	create := requests[0]
	assertJSONEqual(t, "create body", create.Body, `{"file_name":"video.mp4","file_size":5,"use_case":"codex","codex_connector_id":"connector_openai_video_tool","codex_action_name":"video_view","codex_model":"gpt-5.5"}`)
	if got := create.Header.Get("Authorization"); got != "Bearer test-token" {
		t.Fatalf("create Authorization = %q", got)
	}
	if got := create.Header.Get("ChatGPT-Account-ID"); got != "acct-1" {
		t.Fatalf("create ChatGPT-Account-ID = %q", got)
	}

	put := requests[1]
	if put.Body != "hello" {
		t.Fatalf("PUT body = %q", put.Body)
	}
	if put.Header.Get("Authorization") != "" || put.Header.Get("ChatGPT-Account-ID") != "" {
		t.Fatalf("PUT leaked ChatGPT credentials: %v", put.Header)
	}
	if put.Header.Get("x-ms-blob-type") != "BlockBlob" || put.Header.Get("Content-Type") != "video/mp4" || put.Header.Get("x-ms-meta-purpose") != "codex" {
		t.Fatalf("PUT headers = %v", put.Header)
	}
	if len(put.Header.Get("x-ms-client-request-id")) != 36 {
		t.Fatalf("PUT x-ms-client-request-id = %q", put.Header.Get("x-ms-client-request-id"))
	}

	for _, finalize := range requests[2:] {
		assertJSONEqual(t, "finalize body", finalize.Body, `{}`)
		if finalize.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatalf("finalize Authorization = %q", finalize.Header.Get("Authorization"))
		}
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != finalizeRetryDelay {
		t.Fatalf("sleeps = %v, want one finalize retry delay", *sleeps)
	}
}

func TestUploadWithoutModelAndC2PAReservation(t *testing.T) {
	noSleep(t)
	transport := &fakeTransport{}
	transport.handle = func(req recordedRequest, _ int) *http.Response {
		switch {
		case strings.HasSuffix(req.URL, "/backend-api/files"):
			return response(200, "application/json", `{"file_id":"file_w","upload_url":"https://sdmntprwestus.oaiusercontent.com/x?sig=1","pdf_c2pa_reservation":true}`)
		case req.Method == http.MethodPut:
			return response(200, "", "")
		case strings.HasSuffix(req.URL, "/uploaded"):
			return response(200, "application/json", `{"status":"success","download_url":"https://x"}`)
		}
		return nil
	}
	webm := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x01}
	if _, err := newRemote(transport).Upload(context.Background(), webm, ""); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	requests := transport.all()
	createBody := `{"file_name":"video.webm","file_size":5,"use_case":"codex"}`
	assertJSONEqual(t, "create body", requests[0].Body, createBody)
	assertJSONEqual(t, "finalize body", requests[2].Body, `{"pdf_c2pa_create_request":`+createBody+`}`)
}

func TestUploadAcceptsSameOriginUploadURL(t *testing.T) {
	noSleep(t)
	origin, err := url.Parse(backendBaseURL)
	if err != nil {
		t.Fatalf("parse backendBaseURL: %v", err)
	}
	cases := []struct {
		name      string
		uploadURL string
	}{
		{
			name:      "backend base prefix",
			uploadURL: backendBaseURL + "/fixture",
		},
		{
			name:      "default port with escaped path and query",
			uploadURL: "https://" + origin.Host + "/fixture/a%2Fb?first=c%2Fd&sig=x%2By%3D",
		},
		{
			name:      "explicit port 443",
			uploadURL: "https://" + origin.Host + ":443/fixture/a%2Fb?first=c%2Fd&sig=x%2By%3D",
		},
		{
			name:      "case-insensitive host",
			uploadURL: "https://" + strings.ToUpper(origin.Host) + "/fixture/a%2Fb?first=c%2Fd&sig=x%2By%3D",
		},
		{
			name:      "case-insensitive host with explicit port 443",
			uploadURL: "https://" + strings.ToUpper(origin.Host) + ":443/fixture",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &fakeTransport{}
			transport.handle = func(req recordedRequest, index int) *http.Response {
				switch index {
				case 0:
					if req.Method != http.MethodPost || req.URL != filesURL {
						t.Fatalf("create request = %s %s, want POST %s", req.Method, req.URL, filesURL)
					}
					if req.Header.Get("Authorization") != "Bearer test-token" || req.Header.Get("ChatGPT-Account-ID") != "acct-1" {
						t.Fatalf("create missing auth headers: %v", req.Header)
					}
					return response(200, "application/json", `{"file_id":"file_same","upload_url":"`+tc.uploadURL+`","upload_headers":{"Content-Type":"video/mp4","X-Upload-Meta":"ok","Authorization":"Bearer leaked","Proxy-Authorization":"Basic leaked","Cookie":"sid=secret","ChatGPT-Account-ID":"other","Host":"evil.example.com","Content-Length":"999","Transfer-Encoding":"chunked","Connection":"close"}}`)
				case 1:
					if req.Method != http.MethodPut || req.URL != tc.uploadURL || req.Body != "control" {
						t.Fatalf("PUT request = %s %s body=%q, want PUT %s body=%q", req.Method, req.URL, req.Body, tc.uploadURL, "control")
					}
					for blocked := range blockedUploadHeader {
						if got := req.Header.Get(blocked); got != "" {
							t.Fatalf("PUT forwarded blocked header %q = %q", blocked, got)
						}
					}
					if req.Header.Get("Content-Type") != "video/mp4" || req.Header.Get("X-Upload-Meta") != "ok" {
						t.Fatalf("PUT dropped allowed upload headers: %v", req.Header)
					}
					if req.Header.Get("x-ms-blob-type") != "BlockBlob" || len(req.Header.Get("x-ms-client-request-id")) != 36 {
						t.Fatalf("PUT missing blob headers: %v", req.Header)
					}
					return response(201, "", "")
				case 2:
					if req.Method != http.MethodPost || req.URL != filesURL+"/file_same/uploaded" {
						t.Fatalf("finalize request = %s %s", req.Method, req.URL)
					}
					if req.Header.Get("Authorization") != "Bearer test-token" || req.Header.Get("ChatGPT-Account-ID") != "acct-1" {
						t.Fatalf("finalize missing auth headers: %v", req.Header)
					}
					return response(200, "application/json", `{"status":"success","download_url":"https://files.oaiusercontent.com/file_same"}`)
				}
				return nil
			}
			ref, errUpload := newRemote(transport).Upload(t.Context(), []byte("control"), "gpt-6.3-astra")
			if errUpload != nil {
				t.Fatalf("Upload() error = %v", errUpload)
			}
			if ref != "sediment://file_same" {
				t.Fatalf("Upload() = %q, want sediment://file_same", ref)
			}
			if got := len(transport.all()); got != 3 {
				t.Fatalf("requests = %d, want 3", got)
			}
		})
	}
}

func TestValidateUploadURLRejectsUnsafeSameOriginVariants(t *testing.T) {
	origin, err := url.Parse(backendBaseURL)
	if err != nil {
		t.Fatalf("parse backendBaseURL: %v", err)
	}
	host := origin.Host
	cases := []string{
		"http://" + host + "/put",
		"https://user@" + host + "/put",
		"https://user:pass@" + host + "/put",
		"https://" + host + "@evil.example.com/put",
		"https://" + host + ".evil.example.com/put",
		"https://sub." + host + "/put",
		"https://not" + host + "/put",
		"https://" + host + ":444/put",
		"https://" + host + ":0443/put",
		"https://" + host + ":/put",
		"https://" + host + "./put",
		"https://[" + host + "]/put",
		"https://" + host,
		"https://" + host + "/",
		"https://" + host + "?sig=1",
		"https://" + host + "/?sig=1",
		"https://" + host + "/put#fragment",
		"https://" + host + "/put#",
		"https://127.0.0.1/put",
		"https://[::1]/put",
	}
	for _, target := range cases {
		t.Run(target, func(t *testing.T) {
			if _, errValidate := validateUploadURL(target); errValidate == nil {
				t.Fatalf("validateUploadURL(%q) error = nil, want rejection", target)
			}
		})
	}
}

func TestUploadSameOriginDoesNotFollowRedirectsOrLeakSignature(t *testing.T) {
	noSleep(t)
	transport := &fakeTransport{}
	transport.handle = func(req recordedRequest, index int) *http.Response {
		switch index {
		case 0:
			return response(200, "application/json", `{"file_id":"file_same","upload_url":"`+backendBaseURL+`/fixture?sig=secret-signature"}`)
		case 1:
			if req.Method != http.MethodPut {
				t.Fatalf("second request method = %s, want PUT", req.Method)
			}
			return response(http.StatusTemporaryRedirect, "", "", "Location", "https://evil.example.com/steal")
		}
		return nil
	}
	_, err := newRemote(transport).Upload(t.Context(), []byte("control"), "gpt-6.3-astra")
	if err == nil {
		t.Fatal("Upload() error = nil, want redirect failure")
	}
	if strings.Contains(err.Error(), "secret-signature") || strings.Contains(err.Error(), "evil.example.com") {
		t.Fatalf("error leaks redirect or signature details: %v", err)
	}
	if got := len(transport.all()); got != 2 {
		t.Fatalf("requests = %d, want 2 (create + blocked PUT redirect)", got)
	}
}

func TestUploadRejectsUnsafeUploadURLs(t *testing.T) {
	cases := []string{
		"http://acct.blob.core.windows.net/x",
		"https://evil.example.com/x",
		"https://blob.core.windows.net/x",
		"https://acct.blob.core.windows.net.evil.com/x",
		"https://user:pass@acct.blob.core.windows.net/x",
		"https://acct.blob.core.windows.net:8443/x",
		"https://127.0.0.1/x",
		"https://a..blob.core.windows.net/x",
		"not a url",
	}
	for _, uploadURL := range cases {
		t.Run(uploadURL, func(t *testing.T) {
			transport := &fakeTransport{}
			transport.handle = func(req recordedRequest, _ int) *http.Response {
				if req.Method == http.MethodPost && strings.HasSuffix(req.URL, "/backend-api/files") {
					return response(200, "application/json", `{"file_id":"file_abc","upload_url":"`+uploadURL+`"}`)
				}
				return nil
			}
			_, err := newRemote(transport).Upload(context.Background(), []byte("hello"), "")
			if err == nil {
				t.Fatal("Upload() error = nil, want rejection")
			}
			if len(transport.all()) != 1 {
				t.Fatalf("requests = %d, want only the create request", len(transport.all()))
			}
		})
	}
}

func TestUploadDoesNotFollowRedirects(t *testing.T) {
	noSleep(t)
	t.Run("create", func(t *testing.T) {
		transport := &fakeTransport{}
		transport.handle = func(req recordedRequest, _ int) *http.Response {
			if strings.HasSuffix(req.URL, "/backend-api/files") {
				return response(http.StatusFound, "", "", "Location", "https://evil.example.com/steal")
			}
			return nil
		}
		if _, err := newRemote(transport).Upload(context.Background(), []byte("hello"), ""); err == nil {
			t.Fatal("Upload() error = nil, want redirect failure")
		}
		if len(transport.all()) != 1 {
			t.Fatalf("requests = %d, want 1", len(transport.all()))
		}
	})
	t.Run("blob", func(t *testing.T) {
		transport := &fakeTransport{}
		transport.handle = func(req recordedRequest, _ int) *http.Response {
			switch {
			case strings.HasSuffix(req.URL, "/backend-api/files"):
				return response(200, "application/json", `{"file_id":"file_abc","upload_url":"`+signedUploadURL+`"}`)
			case req.Method == http.MethodPut:
				return response(http.StatusTemporaryRedirect, "", "", "Location", "https://evil.example.com/steal")
			}
			return nil
		}
		_, err := newRemote(transport).Upload(context.Background(), []byte("hello"), "")
		if err == nil {
			t.Fatal("Upload() error = nil, want redirect failure")
		}
		if strings.Contains(err.Error(), "secret-signature") {
			t.Fatalf("error leaks upload signature: %v", err)
		}
		if len(transport.all()) != 2 {
			t.Fatalf("requests = %d, want 2", len(transport.all()))
		}
	})
}

func TestUploadRetriesTransientBlobFailures(t *testing.T) {
	sleeps := noSleep(t)
	transport := &fakeTransport{}
	puts := 0
	transport.handle = func(req recordedRequest, _ int) *http.Response {
		switch {
		case strings.HasSuffix(req.URL, "/backend-api/files"):
			return response(200, "application/json", `{"file_id":"file_abc","upload_url":"`+signedUploadURL+`"}`)
		case req.Method == http.MethodPut:
			puts++
			if puts == 1 {
				return response(503, "", "busy", "x-ms-retry-after-ms", "40")
			}
			return response(201, "", "")
		case strings.HasSuffix(req.URL, "/uploaded"):
			return response(200, "application/json", `{"status":"success","download_url":"https://x"}`)
		}
		return nil
	}
	if _, err := newRemote(transport).Upload(context.Background(), []byte("hello"), ""); err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	if puts != 2 || len(*sleeps) != 1 || (*sleeps)[0] != 40*time.Millisecond {
		t.Fatalf("puts = %d sleeps = %v", puts, *sleeps)
	}
	requests := transport.all()
	if requests[1].Header.Get("x-ms-client-request-id") == requests[2].Header.Get("x-ms-client-request-id") {
		t.Fatal("retry reused x-ms-client-request-id")
	}
	if requests[2].Body != "hello" {
		t.Fatalf("retry body = %q", requests[2].Body)
	}
}

func TestPutBlobLongRetryAfter(t *testing.T) {
	target, err := validateUploadURL(signedUploadURL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &fakeTransport{handle: func(_ recordedRequest, _ int) *http.Response {
		return response(503, "", "busy", "Retry-After", "300")
	}}
	client := &http.Client{Transport: transport}
	t.Run("attempt limit", func(t *testing.T) {
		sleeps := noSleep(t)
		errPut := putBlob(t.Context(), client, target, nil, []byte("hello"))
		if errPut == nil || !strings.Contains(errPut.Error(), "status 503") {
			t.Fatalf("putBlob() error = %v, want status 503", errPut)
		}
		if puts := len(transport.all()); puts != 5 || len(*sleeps) != 4 {
			t.Fatalf("puts = %d sleeps = %v, want five attempts and four delays", puts, *sleeps)
		}
		for _, delay := range *sleeps {
			if delay != 300*time.Second {
				t.Errorf("delay = %v, want 300s", delay)
			}
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		previous := sleepContext
		t.Cleanup(func() { sleepContext = previous })
		sleepContext = func(waitCtx context.Context, delay time.Duration) error {
			cancel()
			return waitCtx.Err()
		}
		before := len(transport.all())
		if errPut := putBlob(ctx, client, target, nil, []byte("hello")); errPut != context.Canceled {
			t.Fatalf("putBlob() error = %v, want context cancellation", errPut)
		}
		if puts := len(transport.all()) - before; puts != 1 {
			t.Fatalf("puts = %d, want one attempt", puts)
		}
	})
}

func TestUploadBlobFailureOmitsSignature(t *testing.T) {
	noSleep(t)
	transport := &fakeTransport{}
	transport.handle = func(req recordedRequest, _ int) *http.Response {
		switch {
		case strings.HasSuffix(req.URL, "/backend-api/files"):
			return response(200, "application/json", `{"file_id":"file_abc","upload_url":"`+signedUploadURL+`"}`)
		case req.Method == http.MethodPut:
			return response(500, "", "try again", "x-ms-request-id", "azure-request", "x-ms-error-code", "ServerBusy")
		}
		return nil
	}
	_, err := newRemote(transport).Upload(context.Background(), []byte("hello"), "")
	if err == nil {
		t.Fatal("Upload() error = nil")
	}
	message := err.Error()
	for _, want := range []string{"status 500", "azure_request_id=azure-request", "azure_error_code=ServerBusy", "acct.blob.core.windows.net"} {
		if !strings.Contains(message, want) {
			t.Fatalf("error %q missing %q", message, want)
		}
	}
	if strings.Contains(message, "secret-signature") || strings.Contains(message, "try again") {
		t.Fatalf("error leaks upload details: %q", message)
	}
	if len(transport.all()) != 2 {
		t.Fatalf("requests = %d, want no retry for 500", len(transport.all()))
	}
}

func TestUploadRejectsMissingTokenAndEmptyData(t *testing.T) {
	transport := &fakeTransport{handle: func(recordedRequest, int) *http.Response { return nil }}
	if _, err := (Remote{Client: &http.Client{Transport: transport}}).Upload(context.Background(), []byte("x"), ""); err == nil {
		t.Fatal("Upload() without token error = nil")
	}
	if _, err := newRemote(transport).Upload(context.Background(), nil, ""); err == nil {
		t.Fatal("Upload() with empty data error = nil")
	}
	if len(transport.all()) != 0 {
		t.Fatalf("requests = %d, want 0", len(transport.all()))
	}
}

func imageBlocks(count int) string {
	blocks := []string{`{"type":"text","text":"{\"next_cursor\":null}"}`}
	for i := range count {
		blocks = append(blocks, fmt.Sprintf(`{"type":"image","mimeType":"image/jpeg","data":"%s"}`, frameData(i)))
	}
	return strings.Join(blocks, ",")
}

func frameData(i int) string {
	return fmt.Sprintf("ZnJhbWU%c", 'A'+i)
}

func mcpHandler(t *testing.T, toolResponse func() *http.Response) func(recordedRequest, int) *http.Response {
	return func(req recordedRequest, _ int) *http.Response {
		if req.URL != "https://chatgpt.com/backend-api/ps/mcp" {
			return nil
		}
		if req.Method == http.MethodDelete {
			return response(204, "", "")
		}
		switch ojson.Get(req.Body, "method").String() {
		case "initialize":
			return response(200, "application/json", `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"apps"}}}`, "Mcp-Session-Id", "sess-1")
		case "notifications/initialized":
			return response(202, "", "")
		case "tools/call":
			return toolResponse()
		}
		t.Errorf("unexpected MCP body %s", req.Body)
		return nil
	}
}

func TestViewStreamableHTTPWithSSE(t *testing.T) {
	transport := &fakeTransport{}
	sse := ": keepalive\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\n" +
		"data: \"result\":{\"content\":[" + imageBlocks(14) + "]}}\n\n"
	transport.handle = mcpHandler(t, func() *http.Response {
		return response(200, "text/event-stream", sse)
	})

	frames, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 1.5, 9, 2)
	if err != nil {
		t.Fatalf("View() error = %v", err)
	}
	if len(frames) != maxFrames {
		t.Fatalf("frames = %d, want %d", len(frames), maxFrames)
	}
	for i, frame := range frames {
		if want := "data:image/jpeg;base64," + frameData(i); frame != want {
			t.Fatalf("frame[%d] = %q, want %q", i, frame, want)
		}
	}

	requests := transport.all()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want initialize, initialized, tools/call, DELETE", len(requests))
	}
	initialize := requests[0]
	assertJSONEqual(t, "initialize", initialize.Body, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"capabilities":{},"protocolVersion":"2025-06-18","clientInfo":{"name":"codex-mcp-client","title":"Codex","version":"0.177.4"}}}`)
	if initialize.Header.Get("Mcp-Session-Id") != "" || initialize.Header.Get("MCP-Protocol-Version") != "" {
		t.Fatalf("initialize headers = %v", initialize.Header)
	}
	for _, req := range requests {
		if req.Header.Get("Authorization") != "Bearer test-token" || req.Header.Get("ChatGPT-Account-ID") != "acct-1" {
			t.Fatalf("%s missing auth headers: %v", req.Method, req.Header)
		}
		if req.Header.Get("X-OpenAI-Product-Sku") != "codex" || req.Header.Get("originator") != "codex_cli_rs" {
			t.Fatalf("%s missing Codex app headers: %v", req.Method, req.Header)
		}
	}
	for _, req := range requests[1:] {
		if req.Header.Get("Mcp-Session-Id") != "sess-1" || req.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
			t.Fatalf("%s session headers = %v", req.Method, req.Header)
		}
	}
	for _, req := range requests[:3] {
		if req.Header.Get("Accept") != "text/event-stream, application/json" || req.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("POST negotiation headers = %v", req.Header)
		}
	}
	assertJSONEqual(t, "initialized", requests[1].Body, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	call := requests[2].Body
	if got := ojson.Get(call, "params.name").String(); got != "video_understanding.video_view" {
		t.Fatalf("tool name = %q", got)
	}
	assertJSONEqual(t, "arguments", ojson.Get(call, "params.arguments").Raw, `{"source_ref":"sediment://file_abc","start":1.5,"end":9,"fps":2,"resolution":360,"modalities":["frames"]}`)
	if got := ojson.Get(call, "params._meta._codex_apps.resource_uri").String(); got != videoViewResourceURI {
		t.Fatalf("resource_uri = %q", got)
	}
	if !strings.HasPrefix(ojson.Get(call, "params._meta._codex_apps.call_id").String(), "call_") {
		t.Fatalf("call_id missing: %s", call)
	}
	if ojson.Get(call, "id").Int() != 1 || ojson.Get(call, "jsonrpc").String() != "2.0" {
		t.Fatalf("tools/call envelope = %s", call)
	}
	if requests[3].Method != http.MethodDelete {
		t.Fatalf("last request = %s, want DELETE", requests[3].Method)
	}
}

func TestViewJSONResponseAndDefaults(t *testing.T) {
	transport := &fakeTransport{}
	transport.handle = mcpHandler(t, func() *http.Response {
		return response(200, "application/json; charset=utf-8", `{"jsonrpc":"2.0","id":1,"result":{"content":[`+imageBlocks(2)+`]}}`)
	})
	frames, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 0, 0, 0)
	if err != nil {
		t.Fatalf("View() error = %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	call := transport.all()[2].Body
	assertJSONEqual(t, "arguments", ojson.Get(call, "params.arguments").Raw, `{"source_ref":"sediment://file_abc","start":0,"resolution":360,"modalities":["frames"]}`)
}

func TestViewErrors(t *testing.T) {
	cases := map[string]string{
		"tool error":    `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"source not found"}]}}`,
		"rpc error":     `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"unknown tool"}}`,
		"no frames":     `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"metadata only"}]}}`,
		"bad mime":      `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","mimeType":"text/html","data":"QQ=="}]}}`,
		"bad base64":    `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","mimeType":"image/png","data":"@@"}]}}`,
		"mismatched id": `{"jsonrpc":"2.0","id":7,"result":{"content":[]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			transport := &fakeTransport{}
			transport.handle = mcpHandler(t, func() *http.Response { return response(200, "application/json", body) })
			if _, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 0, 0, 0); err == nil {
				t.Fatal("View() error = nil")
			}
		})
	}
	t.Run("http status", func(t *testing.T) {
		transport := &fakeTransport{}
		transport.handle = mcpHandler(t, func() *http.Response { return response(403, "application/json", `{"detail":"forbidden"}`) })
		_, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 0, 0, 0)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("View() error = %v, want 403", err)
		}
	})
	t.Run("sse without response", func(t *testing.T) {
		transport := &fakeTransport{}
		transport.handle = mcpHandler(t, func() *http.Response {
			return response(200, "text/event-stream", "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		})
		if _, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 0, 0, 0); err == nil {
			t.Fatal("View() error = nil")
		}
	})
	t.Run("redirect", func(t *testing.T) {
		transport := &fakeTransport{}
		transport.handle = func(recordedRequest, int) *http.Response {
			return response(http.StatusTemporaryRedirect, "", "", "Location", "https://evil.example.com/mcp")
		}
		if _, err := newRemote(transport).View(context.Background(), "sediment://file_abc", 0, 0, 0); err == nil {
			t.Fatal("View() error = nil")
		}
		if len(transport.all()) != 1 {
			t.Fatalf("requests = %d, want 1", len(transport.all()))
		}
	})
}

func TestViewRejectsInvalidArgumentsWithoutRequests(t *testing.T) {
	cases := []struct {
		ref             string
		start, end, fps float64
	}{
		{"file_abc", 0, 0, 0},
		{"sediment://file_", 0, 0, 0},
		{"sediment://file_a/b", 0, 0, 0},
		{"https://chatgpt.com/file_abc", 0, 0, 0},
		{"sediment://file_abc", -1, 0, 0},
		{"sediment://file_abc", 5, 5, 0},
		{"sediment://file_abc", 0, 0, 61},
	}
	for _, tc := range cases {
		transport := &fakeTransport{handle: func(recordedRequest, int) *http.Response { return nil }}
		if _, err := newRemote(transport).View(context.Background(), tc.ref, tc.start, tc.end, tc.fps); err == nil {
			t.Fatalf("View(%q, %v, %v, %v) error = nil", tc.ref, tc.start, tc.end, tc.fps)
		}
		if len(transport.all()) != 0 {
			t.Fatalf("View(%q) sent requests", tc.ref)
		}
	}
}
