package helps

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const (
	// claudeCodeFallbackVersion is the Claude Code release advertised until the
	// release channel has been read, and the oldest one accepted from it. It was
	// measured together with defaultClaudeFingerprintPackageVersion and
	// defaultClaudeFingerprintRuntimeVersion: update all three as one, and add the
	// new patch to the shipped baselines in plausibleClaudeCLIVersion.
	claudeCodeFallbackVersion = "2.1.358"
	// claudeCodeVersionRefreshInterval is the time between release channel reads.
	claudeCodeVersionRefreshInterval = 3 * time.Hour

	claudeCodeReleaseContextKey claudeContextKey = "cpa_claude_code_release"
)

// claudeCodeLatestVersionURL is the pointer that Claude Code's installer and
// "claude update" read for the latest channel. Its body is the bare version.
var claudeCodeLatestVersionURL = "https://downloads.claude.ai/claude-code-releases/latest"

// claudeCodeRelease is immutable once stored, so requests share it by pointer.
type claudeCodeRelease struct {
	version   string
	userAgent string
}

var (
	fallbackClaudeCodeRelease = newClaudeCodeRelease(claudeCodeFallbackVersion)
	cachedClaudeCodeRelease   atomic.Pointer[claudeCodeRelease]
)

func newClaudeCodeRelease(version string) *claudeCodeRelease {
	return &claudeCodeRelease{
		version:   version,
		userAgent: strings.Replace(defaultClaudeFingerprintUserAgent, claudeCodeFallbackVersion, version, 1),
	}
}

func currentClaudeCodeRelease() *claudeCodeRelease {
	if release := cachedClaudeCodeRelease.Load(); release != nil {
		return release
	}
	return fallbackClaudeCodeRelease
}

// claudeCodeReleasePin holds the release of one request. Only the goroutine that builds
// the request uses it.
type claudeCodeReleasePin struct{ release *claudeCodeRelease }

// PinClaudeCodeVersion fixes the advertised Claude Code version for one request.
// The version is written into both the billing header and the User-Agent, so a
// refresh landing between the two would otherwise send a mismatched pair.
func PinClaudeCodeVersion(ctx context.Context) context.Context {
	return context.WithValue(ctx, claudeCodeReleaseContextKey, &claudeCodeReleasePin{release: currentClaudeCodeRelease()})
}

// KeepClaudeConversationVersion makes the request pinned in ctx advertise the version
// that its conversation started with. continuityKey is the key of the conversation's
// continuity state, which also bounds how long the version is kept.
func KeepClaudeConversationVersion(ctx context.Context, continuityKey string) {
	pin, ok := ctx.Value(claudeCodeReleaseContextKey).(*claudeCodeReleasePin)
	if !ok {
		return
	}
	claudeDiagnosticsState.Lock()
	defer claudeDiagnosticsState.Unlock()
	entry, found := claudeDiagnosticsState.entries[continuityKey]
	if !found {
		return
	}
	if entry.release == nil {
		entry.release = pin.release
		claudeDiagnosticsState.entries[continuityKey] = entry
	}
	pin.release = entry.release
}

func claudeCodeReleaseFromContext(ctx context.Context) *claudeCodeRelease {
	if pin, ok := ctx.Value(claudeCodeReleaseContextKey).(*claudeCodeReleasePin); ok {
		return pin.release
	}
	return currentClaudeCodeRelease()
}

// DefaultClaudeUserAgent returns the User-Agent the baseline device profile
// advertises at the current release.
func DefaultClaudeUserAgent(cfg *config.Config) string {
	return defaultClaudeDeviceProfile(cfg).UserAgent
}

// DefaultClaudeVersionAtLeast reports whether the advertised release satisfies
// minimum. A minimum that is empty or not a version sets no requirement.
func DefaultClaudeVersionAtLeast(cfg *config.Config, minimum string) bool {
	required, ok := parseClaudeSemver(minimum)
	if !ok {
		return true
	}
	advertised, _ := parseClaudeSemver(DefaultClaudeVersion(context.Background(), cfg))
	return advertised.Compare(required) >= 0
}

// StartClaudeCodeVersionUpdater reads the release channel now and then every
// claudeCodeVersionRefreshInterval until ctx is done. proxyURL is resolved for
// each read, so a reloaded proxy setting applies without a restart. Requests only
// read the cached version and never wait for the network.
func StartClaudeCodeVersionUpdater(ctx context.Context, proxyURL func() string) {
	endpoint := claudeCodeLatestVersionURL
	go func() {
		ticker := time.NewTicker(claudeCodeVersionRefreshInterval)
		defer ticker.Stop()
		log.Infof("periodic Claude Code version refresh started (interval=%s)", claudeCodeVersionRefreshInterval)
		runClaudeCodeVersionUpdater(ctx, ticker.C, func(attemptCtx context.Context) error {
			return refreshClaudeCodeVersion(attemptCtx, endpoint, proxyURL())
		})
	}()
}

// runClaudeCodeVersionUpdater starts one refresh immediately and one per tick.
// A refresh still open at the next tick is cancelled, so a stalled server or
// proxy cannot block later refreshes and the request needs no timeout.
func runClaudeCodeVersionUpdater(ctx context.Context, ticks <-chan time.Time, refresh func(context.Context) error) {
	for {
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		go func() {
			if errRefresh := refresh(attemptCtx); errRefresh != nil && ctx.Err() == nil {
				log.WithError(errRefresh).Warnf("failed to refresh Claude Code version, keeping %s", currentClaudeCodeRelease().version)
			}
		}()
		select {
		case <-ctx.Done():
			cancelAttempt()
			return
		case <-ticks:
			cancelAttempt()
		}
	}
}

func refreshClaudeCodeVersion(ctx context.Context, endpoint, proxyURL string) error {
	client, release, errClient := newClaudeCodeVersionClient(proxyURL)
	if errClient != nil {
		return errClient
	}
	defer release()
	version, errFetch := fetchClaudeCodeVersion(ctx, client, endpoint)
	if errFetch != nil {
		return errFetch
	}
	if version == currentClaudeCodeRelease().version {
		return nil
	}
	cachedClaudeCodeRelease.Store(newClaudeCodeRelease(version))
	log.WithField("version", version).Info("updated Claude Code version")
	return nil
}

// newClaudeCodeVersionClient returns a client for one read and a function that ends
// all its connections. A dial outlives its cancelled request until the transport is
// told to close, so a stalled proxy would otherwise keep one connection per read. The
// transport is not shared, because closing it would disturb other requests.
func newClaudeCodeVersionClient(proxyURL string) (*http.Client, func(), error) {
	if _, standard := http.DefaultTransport.(*http.Transport); !standard && strings.TrimSpace(proxyURL) == "" {
		// An SDK embedder replaced the default transport, which cannot be cloned.
		return &http.Client{}, func() {}, nil
	}
	transport, errBuild := buildPooledBaseTransport(proxyURL)
	if errBuild != nil {
		return nil, nil, fmt.Errorf("build Claude Code version transport: %w", errBuild)
	}
	return &http.Client{Transport: transport}, transport.CloseIdleConnections, nil
}

func fetchClaudeCodeVersion(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if errReq != nil {
		return "", fmt.Errorf("create Claude Code version request: %w", errReq)
	}
	req.Header.Set("User-Agent", "CLIProxyAPI")
	// Closing idle connections skips an HTTP/2 connection whose cancelled stream is not
	// released yet, so it must not become idle in the first place.
	req.Close = true

	resp, errDo := client.Do(req)
	if errDo != nil {
		return "", fmt.Errorf("request Claude Code version: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close Claude Code version response body: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("request Claude Code version: unexpected HTTP status %d", resp.StatusCode)
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 64))
	if errRead != nil {
		return "", fmt.Errorf("read Claude Code version: %w", errRead)
	}
	return acceptClaudeCodeVersion(strings.TrimSpace(string(body)))
}

// acceptClaudeCodeVersion checks a published version against the measured
// baseline. Another major or minor line is refused, because client detection and
// version-dependent headers only cover the measured one. A pointer that is behind
// the baseline resolves to the baseline.
func acceptClaudeCodeVersion(raw string) (string, error) {
	published, ok := parseClaudeSemver(raw)
	if !ok || !claudePackageVersionPattern.MatchString(raw) {
		return "", fmt.Errorf("release channel returned %q instead of a version", raw)
	}
	baseline, _ := parseClaudeSemver(claudeCodeFallbackVersion)
	if published.major != baseline.major || published.minor != baseline.minor {
		return "", fmt.Errorf("published version %s is outside the supported %d.%d line", raw, baseline.major, baseline.minor)
	}
	if published.patch < baseline.patch {
		return claudeCodeFallbackVersion, nil
	}
	return raw, nil
}

// SetClaudeCodeVersionForTest replaces the cached version until the returned
// function is called.
func SetClaudeCodeVersionForTest(version string) func() {
	previous := cachedClaudeCodeRelease.Swap(newClaudeCodeRelease(version))
	return func() { cachedClaudeCodeRelease.Store(previous) }
}

// OverrideClaudeCodeVersionURLForTest redirects updaters started before the
// returned function is called.
func OverrideClaudeCodeVersionURLForTest(endpoint string) func() {
	previous := claudeCodeLatestVersionURL
	claudeCodeLatestVersionURL = endpoint
	return func() { claudeCodeLatestVersionURL = previous }
}
