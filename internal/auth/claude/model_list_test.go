package claude

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
)

// newModelListTestAuth answers every connection with response and reports the raw
// request header, using the connection wrapper of the production transport.
func newModelListTestAuth(response string) (*ClaudeAuth, <-chan string) {
	requests := make(chan string, 1)
	transport := &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			reader := bufio.NewReader(server)
			var header strings.Builder
			for !strings.HasSuffix(header.String(), "\r\n\r\n") {
				line, errRead := reader.ReadString('\n')
				if errRead != nil {
					return
				}
				header.WriteString(line)
			}
			requests <- header.String()
			_, _ = io.WriteString(server, response)
			_ = server.Close()
		}()
		return httpwire.NewOrderedRequestConn(client, claudeOAuthRequestHeaderOrder), nil
	}}
	return &ClaudeAuth{httpClient: &http.Client{Transport: transport}}, requests
}

func modelListTestResponse(status, header, body string) string {
	return fmt.Sprintf("HTTP/1.1 %s\r\n%sContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, header, len(body), body)
}

func TestFetchCodeModelsMatchesNative358Capture(t *testing.T) {
	const userAgent = "claude-cli/2.1.358 (external, cli)"
	previous := &CodeModelList{ETag: `"probe-etag-1"`}
	for _, testCase := range []struct {
		name         string
		organization string
		userAgent    string
		want         []string
	}{
		{
			name:         "organization",
			organization: "0f9d3c1e-1111-4222-8333-444455556666",
			userAgent:    userAgent,
			want: []string{
				"GET /api/organizations/0f9d3c1e-1111-4222-8333-444455556666/model_selector/cc HTTP/1.1",
				"Accept: application/json, text/plain, */*",
				"Content-Type: application/json",
				"User-Agent: claude-cli/2.1.358 (external, cli)",
				"Authorization: Bearer sk-ant-oat01-test",
				"anthropic-version: 2023-06-01",
				"anthropic-client-platform: claude_code_cli",
				"x-organization-uuid: 0f9d3c1e-1111-4222-8333-444455556666",
				`If-None-Match: "probe-etag-1"`,
				"Accept-Encoding: gzip, compress, deflate, br",
				"Host: api.anthropic.com",
				"Connection: keep-alive",
			},
		},
		{
			name:      "unknown organization",
			userAgent: userAgent,
			want: []string{
				"GET /api/model_selector/cc HTTP/1.1",
				"Accept: application/json, text/plain, */*",
				"User-Agent: claude-cli/2.1.358 (external, cli)",
				"Authorization: Bearer sk-ant-oat01-test",
				"anthropic-beta: oauth-2025-04-20",
				"anthropic-client-platform: claude_code_cli",
				`If-None-Match: "probe-etag-1"`,
				"Accept-Encoding: gzip, compress, deflate, br",
				"Host: api.anthropic.com",
				"Connection: keep-alive",
			},
		},
		{
			name:         "sdk entrypoint",
			organization: "org",
			userAgent:    "claude-cli/2.1.358 (external, sdk-cli)",
			want: []string{
				"GET /api/organizations/org/model_selector/cc HTTP/1.1",
				"Accept: application/json, text/plain, */*",
				"Content-Type: application/json",
				"User-Agent: claude-cli/2.1.358 (external, sdk-cli)",
				"Authorization: Bearer sk-ant-oat01-test",
				"anthropic-version: 2023-06-01",
				"anthropic-client-platform: claude_code_sdk",
				"x-organization-uuid: org",
				`If-None-Match: "probe-etag-1"`,
				"Accept-Encoding: gzip, compress, deflate, br",
				"Host: api.anthropic.com",
				"Connection: keep-alive",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			auth, requests := newModelListTestAuth(modelListTestResponse("304 Not Modified", "", ""))
			list, errFetch := auth.FetchCodeModels(context.Background(), "sk-ant-oat01-test", testCase.organization, testCase.userAgent, previous)
			if errFetch != nil {
				t.Fatalf("FetchCodeModels() error = %v", errFetch)
			}
			if list != previous {
				t.Fatalf("FetchCodeModels() = %+v, want the revalidated list", list)
			}
			if got, want := <-requests, strings.Join(testCase.want, "\r\n")+"\r\n\r\n"; got != want {
				t.Fatalf("request differs from Claude Code\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestFetchCodeModelsUsesNative358TLSProfile(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	auth := NewClaudeAuthWithProxyURL(nil, "")
	auth.httpClient.Transport.(*utlsRoundTripper).dialer = claudeTestDialer{conn: client}
	done := make(chan error, 1)
	go func() {
		_, errFetch := auth.FetchCodeModels(context.Background(), "sk-ant-oat01-test", "org", "claude-cli/2.1.358 (external, cli)", nil)
		done <- errFetch
	}()

	record := readClaudeClientHelloRecord(t, server)
	if errClose := server.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	if errFetch := <-done; errFetch == nil {
		t.Fatal("FetchCodeModels() error = nil, want the aborted handshake")
	}
	hello, errFingerprint := (&tls.Fingerprinter{}).FingerprintClientHello(record)
	if errFingerprint != nil {
		t.Fatal(errFingerprint)
	}
	if got, want := claudeOAuthExtensionTypes(t, hello.Extensions), []uint16{0, 23, 65281, 10, 11, 35, 16, 13, 51, 45, 43}; !slices.Equal(got, want) {
		t.Fatalf("extension types = %v, want the captured %v", got, want)
	}
	if got, want := hello.CipherSuites, claudeOAuthTLSClientHelloSpec().CipherSuites; !slices.Equal(got, want) {
		t.Fatalf("cipher suites = %v, want %v", got, want)
	}
	for _, extension := range hello.Extensions {
		if alpn, ok := extension.(*tls.ALPNExtension); ok && !slices.Equal(alpn.AlpnProtocols, []string{"http/1.1"}) {
			t.Fatalf("ALPN = %v, want http/1.1", alpn.AlpnProtocols)
		}
	}
}

// stalledDialer dials until its context ends.
type stalledDialer struct{ dialing, released chan struct{} }

func (d stalledDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d stalledDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	close(d.dialing)
	<-ctx.Done()
	close(d.released)
	return nil, ctx.Err()
}

func TestFetchCodeModelsReleasesStalledDial(t *testing.T) {
	dialer := stalledDialer{dialing: make(chan struct{}), released: make(chan struct{})}
	auth := NewClaudeAuthWithProxyURL(nil, "")
	auth.httpClient.Transport.(*utlsRoundTripper).dialer = dialer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, errFetch := auth.FetchCodeModels(ctx, "sk-ant-oat01-test", "org", "claude-cli/2.1.358 (external, cli)", nil)
		done <- errFetch
	}()

	select {
	case <-dialer.dialing:
		cancel()
	case errFetch := <-done:
		t.Fatalf("FetchCodeModels() ended before it dialed: %v", errFetch)
	}
	if errFetch := <-done; !errors.Is(errFetch, context.Canceled) {
		t.Fatalf("FetchCodeModels() error = %v, want context.Canceled", errFetch)
	}
	select {
	case <-dialer.released:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial is still running after the request was cancelled")
	}
}

func TestFetchCodeModelsResponses(t *testing.T) {
	const row = `{"id":"claude-opus-9","name":"Opus 9","section":"main","min_claude_code_version":"2.1.300","offered_on":["first_party"],"runtime":{"max_input_tokens":1000000,"max_output_tokens":128000,"effort_levels":["low","high"],"capabilities":["mm_images"]}}`
	for _, testCase := range []struct {
		name       string
		response   string
		wantIDs    []string
		wantStatus int
		wantErr    bool
	}{
		{name: "list", response: modelListTestResponse("200 OK", "ETag: \"v1\"\r\n", `{"model_selector_config":[{"id":"other","models":[{"id":"ignored"}]},{"id":"cc","models":[`+row+`]}]}`), wantIDs: []string{"claude-opus-9"}},
		{name: "unreadable rows", response: modelListTestResponse("200 OK", "ETag: \"v1\"\r\n", `{"model_selector_config":[{"id":"cc","models":[{"id":7},{"name":"no id"},"text",`+row+`]}]}`), wantIDs: []string{"claude-opus-9"}},
		{name: "surface missing", response: modelListTestResponse("200 OK", "", `{"model_selector_config":[]}`), wantErr: true},
		{name: "not json", response: modelListTestResponse("200 OK", "", `<html></html>`), wantErr: true},
		{name: "rejected", response: modelListTestResponse("403 Forbidden", "", `{"error":{}}`), wantErr: true, wantStatus: http.StatusForbidden},
		{name: "unrequested not modified", response: modelListTestResponse("304 Not Modified", "", ""), wantErr: true, wantStatus: http.StatusNotModified},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			auth, _ := newModelListTestAuth(testCase.response)
			list, errFetch := auth.FetchCodeModels(context.Background(), "sk-ant-oat01-test", "org", "claude-cli/2.1.358 (external, cli)", nil)
			if (errFetch != nil) != testCase.wantErr {
				t.Fatalf("FetchCodeModels() error = %v, want error = %v", errFetch, testCase.wantErr)
			}
			var status CodeModelListStatusError
			if errors.As(errFetch, &status); int(status) != testCase.wantStatus {
				t.Fatalf("status = %d, want %d", int(status), testCase.wantStatus)
			}
			if testCase.wantErr {
				return
			}
			var ids []string
			for _, model := range list.Models {
				ids = append(ids, model.ID)
			}
			if !slices.Equal(ids, testCase.wantIDs) || list.ETag != `"v1"` {
				t.Fatalf("list = %v with ETag %s, want %v with ETag \"v1\"", ids, list.ETag, testCase.wantIDs)
			}
			model := list.Models[0]
			if model.Name != "Opus 9" || model.MinClaudeCodeVersion != "2.1.300" || model.Runtime.MaxInputTokens != 1000000 || model.Runtime.MaxOutputTokens != 128000 || !slices.Equal(model.Runtime.EffortLevels, []string{"low", "high"}) {
				t.Fatalf("model = %+v", model)
			}
		})
	}
}
