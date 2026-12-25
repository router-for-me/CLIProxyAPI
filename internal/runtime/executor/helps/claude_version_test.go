package helps

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// newerClaudeCodeVersion is ahead of any baseline this project will ship on the 2.1 line.
const newerClaudeCodeVersion = "2.1.99999"

// useClaudeCodeVersionCache starts the test with version cached and restores the cache afterwards.
func useClaudeCodeVersionCache(t *testing.T, version string) {
	t.Helper()
	t.Cleanup(SetClaudeCodeVersionForTest(version))
}

func claudeCodeVersionServer(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestRefreshClaudeCodeVersion(t *testing.T) {
	const cached = "2.1.88888"
	for _, testCase := range []struct {
		name    string
		status  int
		body    string
		want    string
		wantErr bool
	}{
		{name: "newer patch", status: http.StatusOK, body: newerClaudeCodeVersion, want: newerClaudeCodeVersion},
		{name: "trailing newline", status: http.StatusOK, body: newerClaudeCodeVersion + "\n", want: newerClaudeCodeVersion},
		{name: "withdrawn release", status: http.StatusOK, body: "2.1.77777", want: "2.1.77777"},
		{name: "behind baseline", status: http.StatusOK, body: "2.1.300", want: claudeCodeFallbackVersion},
		{name: "other minor line", status: http.StatusOK, body: "2.2.0", want: cached, wantErr: true},
		{name: "other major line", status: http.StatusOK, body: "3.1.99999", want: cached, wantErr: true},
		{name: "prerelease", status: http.StatusOK, body: newerClaudeCodeVersion + "-beta.1", want: cached, wantErr: true},
		{name: "signed number", status: http.StatusOK, body: "2.1.+99999", want: cached, wantErr: true},
		{name: "html page", status: http.StatusOK, body: "<!DOCTYPE html><html><body>App unavailable in region</body></html>", want: cached, wantErr: true},
		{name: "empty body", status: http.StatusOK, want: cached, wantErr: true},
		{name: "server error", status: http.StatusServiceUnavailable, body: newerClaudeCodeVersion, want: cached, wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			useClaudeCodeVersionCache(t, cached)
			errRefresh := refreshClaudeCodeVersion(context.Background(), claudeCodeVersionServer(t, testCase.status, testCase.body), "direct")
			if (errRefresh != nil) != testCase.wantErr {
				t.Fatalf("refreshClaudeCodeVersion() error = %v, want error = %v", errRefresh, testCase.wantErr)
			}
			if got := DefaultClaudeVersion(context.Background(), nil); got != testCase.want {
				t.Fatalf("advertised version = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestClaudeCodeVersionFallsBackBeforeFirstSuccessfulRead(t *testing.T) {
	previous := cachedClaudeCodeRelease.Swap(nil)
	t.Cleanup(func() { cachedClaudeCodeRelease.Store(previous) })

	if errRefresh := refreshClaudeCodeVersion(context.Background(), claudeCodeVersionServer(t, http.StatusBadGateway, ""), "direct"); errRefresh == nil {
		t.Fatal("refreshClaudeCodeVersion() error = nil, want HTTP status error")
	}
	if got := defaultClaudeDeviceProfile(nil).UserAgent; got != defaultClaudeFingerprintUserAgent {
		t.Fatalf("User-Agent = %q, want fallback %q", got, defaultClaudeFingerprintUserAgent)
	}
}

func TestRefreshClaudeCodeVersionUsesConfiguredProxy(t *testing.T) {
	useClaudeCodeVersionCache(t, claudeCodeFallbackVersion)
	// The host does not resolve, so only the proxy can answer.
	proxy := claudeCodeVersionServer(t, http.StatusOK, newerClaudeCodeVersion)
	if errRefresh := refreshClaudeCodeVersion(context.Background(), "http://releases.invalid/latest", proxy); errRefresh != nil {
		t.Fatalf("refreshClaudeCodeVersion() error = %v", errRefresh)
	}
	if got := DefaultClaudeVersion(context.Background(), nil); got != newerClaudeCodeVersion {
		t.Fatalf("advertised version = %q, want %q", got, newerClaudeCodeVersion)
	}
}

func TestClaudeCodeVersionUpdaterReplacesStalledRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan time.Time)
	attempts := make(chan context.Context)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runClaudeCodeVersionUpdater(ctx, ticks, func(attemptCtx context.Context) error {
			attempts <- attemptCtx
			<-attemptCtx.Done()
			return attemptCtx.Err()
		})
	}()

	stalled := <-attempts
	ticks <- time.Time{}
	replacement := <-attempts
	<-stalled.Done()
	if errReplacement := replacement.Err(); errReplacement != nil {
		t.Fatalf("replacement refresh context error = %v, want an open context", errReplacement)
	}
	cancel()
	<-replacement.Done()
	<-stopped
}

// A release channel ahead of installed clients must not turn them into foreign clients.
func TestNewerReleaseKeepsNativeClientFloor(t *testing.T) {
	useClaudeCodeVersionCache(t, newerClaudeCodeVersion)
	configured := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{UserAgent: "claude-cli/2.1.356 (external, cli)"}}
	minimum := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{MinNativeVersion: "2.1.345"}}
	for _, testCase := range []struct {
		name          string
		client        string
		cfg           *config.Config
		wantConfirmed bool
	}{
		{name: "oldest supported", client: "2.1.321", wantConfirmed: true},
		{name: "previous release", client: claudeCodeFallbackVersion, wantConfirmed: true},
		{name: "too old", client: "2.1.320"},
		{name: "other line", client: "2.2.0"},
		{name: "configured baseline", client: "2.1.356", cfg: configured, wantConfirmed: true},
		{name: "below configured baseline", client: "2.1.355", cfg: configured},
		{name: "configured minimum", client: "2.1.345", cfg: minimum, wantConfirmed: true},
		{name: "below configured minimum", client: "2.1.344", cfg: minimum},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			headers := confirmedClaudeCodeHeaders()
			headers.Set("User-Agent", "claude-cli/"+testCase.client+" (external, cli)")
			detection := DetectClaudeCodeRequest(headers, claudeCodeDetectionPayload(validClaudeCodeMetadataUserID), false, testCase.cfg)
			if detection.Confirmed != testCase.wantConfirmed {
				t.Fatalf("confirmed = %v, want %v", detection.Confirmed, testCase.wantConfirmed)
			}

			ResetClaudeDeviceProfileCache()
			t.Cleanup(ResetClaudeDeviceProfileCache)
			baseline := defaultClaudeDeviceProfile(testCase.cfg)
			candidate, _ := extractClaudeDeviceProfile(claudeDeviceHeaders(headers.Get("User-Agent")), baseline)
			if got := plausibleClaudeDeviceProfileBaseline(candidate, baseline, testCase.cfg); got != testCase.wantConfirmed {
				t.Fatalf("plausible device profile = %v, want %v", got, testCase.wantConfirmed)
			}
		})
	}
}

func TestConfiguredClaudeUserAgentOverridesReleaseChannel(t *testing.T) {
	useClaudeCodeVersionCache(t, newerClaudeCodeVersion)
	for _, testCase := range []struct{ userAgent, want string }{
		{userAgent: "claude-cli/2.1.200 (external, cli)", want: "2.1.200"},
		{userAgent: "custom-client", want: newerClaudeCodeVersion},
	} {
		cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{UserAgent: testCase.userAgent}}
		if got := DefaultClaudeVersion(context.Background(), cfg); got != testCase.want {
			t.Errorf("DefaultClaudeVersion(%q) = %q, want %q", testCase.userAgent, got, testCase.want)
		}
		request := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
		ApplyClaudeDefaultDeviceProfileHeaders(request, cfg)
		if got := request.Header.Get("User-Agent"); got != testCase.userAgent {
			t.Errorf("User-Agent = %q, want configured %q", got, testCase.userAgent)
		}
	}
}
