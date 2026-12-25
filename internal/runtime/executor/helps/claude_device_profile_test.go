package helps

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type fakeClaudeDeviceProfileKVClient struct {
	values        map[string][]byte
	getErr        error
	setErr        error
	setNXErr      error
	expireErr     error
	setNXResult   bool
	getCount      int
	setCount      int
	setNXCount    int
	expireCount   int
	lastSetTTL    time.Duration
	lastSetNXTTL  time.Duration
	lastExpireTTL time.Duration
}

func newFakeClaudeDeviceProfileKVClient() *fakeClaudeDeviceProfileKVClient {
	return &fakeClaudeDeviceProfileKVClient{
		values:      make(map[string][]byte),
		setNXResult: true,
	}
}

func (c *fakeClaudeDeviceProfileKVClient) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	c.getCount++
	if c.getErr != nil {
		return nil, false, c.getErr
	}
	value, ok := c.values[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), value...), true, nil
}

func (c *fakeClaudeDeviceProfileKVClient) KVSet(_ context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error) {
	c.setCount++
	c.lastSetTTL = opts.EX
	if c.setErr != nil {
		return false, c.setErr
	}
	c.values[key] = append([]byte(nil), value...)
	return true, nil
}

func (c *fakeClaudeDeviceProfileKVClient) KVSetNX(_ context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	c.setNXCount++
	c.lastSetNXTTL = ttl
	if c.setNXErr != nil {
		return false, c.setNXErr
	}
	if _, ok := c.values[key]; ok {
		return false, nil
	}
	if c.setNXResult {
		c.values[key] = append([]byte(nil), value...)
		return true, nil
	}
	return false, nil
}

func (c *fakeClaudeDeviceProfileKVClient) KVExpire(_ context.Context, _ string, ttl time.Duration) (bool, error) {
	c.expireCount++
	c.lastExpireTTL = ttl
	if c.expireErr != nil {
		return false, c.expireErr
	}
	return true, nil
}

func useFakeClaudeDeviceProfileKVClient(t *testing.T, client *fakeClaudeDeviceProfileKVClient, homeMode bool, errClient error) {
	t.Helper()
	previous := currentClaudeDeviceProfileKVClient
	currentClaudeDeviceProfileKVClient = func() (claudeDeviceProfileKVClient, bool, error) {
		return client, homeMode, errClient
	}
	t.Cleanup(func() {
		currentClaudeDeviceProfileKVClient = previous
	})
}

func mustClaudeDeviceProfileJSON(t *testing.T, value claudeDeviceProfileKVValue) []byte {
	t.Helper()
	raw, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		t.Fatalf("marshal device profile: %v", errMarshal)
	}
	return raw
}

func claudeDeviceHeaders(userAgent string) http.Header {
	return http.Header{
		"User-Agent":                  {userAgent},
		"X-Stainless-Package-Version": {defaultClaudeFingerprintPackageVersion},
		"X-Stainless-Runtime-Version": {defaultClaudeFingerprintRuntimeVersion},
		"X-Stainless-Os":              {"Windows"},
		"X-Stainless-Arch":            {"x64"},
	}
}

func TestResolveClaudeDeviceProfileLocalUsesBaselineForInvalidSignals(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-invalid-signals"}
	headers := claudeDeviceHeaders("claude-cli/999.0.0 (external, cli)")
	headers.Set("X-Stainless-Package-Version", "999.0.0")
	headers.Set("X-Stainless-Runtime-Version", "v999.0.0")

	profile := resolveClaudeDeviceProfileLocal(context.Background(), auth, "api-key", headers, nil)
	baseline := defaultClaudeDeviceProfile(nil)
	if profile.UserAgent != baseline.UserAgent || profile.PackageVersion != baseline.PackageVersion || profile.RuntimeVersion != baseline.RuntimeVersion {
		t.Fatalf("invalid profile = %#v, want local baseline %#v", profile, baseline)
	}
}

func TestResolveClaudeDeviceProfileLocalKeepsExactMeasuredSoftwareBaseline(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	auth := &cliproxyauth.Auth{ID: "auth-newer-patch-signals"}
	headers := claudeDeviceHeaders("claude-cli/2.1.322 (external, cli)")

	profile := resolveClaudeDeviceProfileLocal(context.Background(), auth, "api-key", headers, nil)
	baseline := defaultClaudeDeviceProfile(nil)
	if profile.UserAgent != baseline.UserAgent || profile.PackageVersion != baseline.PackageVersion || profile.RuntimeVersion != baseline.RuntimeVersion {
		t.Fatalf("unmeasured profile = %#v, want exact local baseline %#v", profile, baseline)
	}
}

func TestApplyClaudeLegacyDeviceHeadersReplacesInvalidNativeSoftwareSignals(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	incoming := claudeDeviceHeaders("claude-cli/999.0.0 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "999.0.0")
	incoming.Set("X-Stainless-Runtime-Version", "v999.0.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, nil, true)

	baseline := defaultClaudeDeviceProfile(nil)
	if got := request.Header.Get("User-Agent"); got != baseline.UserAgent {
		t.Fatalf("User-Agent = %q, want local baseline %q", got, baseline.UserAgent)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != baseline.PackageVersion {
		t.Fatalf("X-Stainless-Package-Version = %q, want %q", got, baseline.PackageVersion)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != baseline.RuntimeVersion {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want %q", got, baseline.RuntimeVersion)
	}
}

func TestApplyClaudeLegacyDeviceHeadersAcceptsConfiguredMeasuredBaseline(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
		UserAgent:      "claude-cli/2.2.0 (external, cli)",
		PackageVersion: "0.95.0",
		RuntimeVersion: "v26.4.0",
		OS:             "MacOS",
		Arch:           "arm64",
	}}
	incoming := claudeDeviceHeaders("claude-cli/2.2.0 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "0.95.0")
	incoming.Set("X-Stainless-Runtime-Version", "v26.4.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, cfg, true)

	if got := request.Header.Get("User-Agent"); got != "claude-cli/2.2.0 (external, cli)" {
		t.Fatalf("User-Agent = %q, want configured measured baseline", got)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != "0.95.0" {
		t.Fatalf("X-Stainless-Package-Version = %q, want 0.95.0", got)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != "v26.4.0" {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want v26.4.0", got)
	}
}

func TestApplyClaudeLegacyDeviceHeadersKeepNewerVersionsUsesConfiguredBaseline(t *testing.T) {
	request, errRequest := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if errRequest != nil {
		t.Fatal(errRequest)
	}
	cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
		UserAgent:      "claude-cli/2.2.0 (external, cli)",
		PackageVersion: "0.95.0",
		RuntimeVersion: "v26.4.0",
		OS:             "MacOS",
		Arch:           "arm64",
	}}
	incoming := claudeDeviceHeaders("claude-cli/2.2.5 (external, cli)")
	incoming.Set("X-Stainless-Package-Version", "0.128.0")
	incoming.Set("X-Stainless-Runtime-Version", "v26.5.0")

	ApplyClaudeLegacyDeviceHeaders(request, incoming, cfg, true, true)

	if got := request.Header.Get("User-Agent"); got != "claude-cli/2.2.5 (external, cli)" {
		t.Fatalf("User-Agent = %q, want claude-cli/2.2.5 (external, cli)", got)
	}
	if got := request.Header.Get("X-Stainless-Package-Version"); got != "0.128.0" {
		t.Fatalf("X-Stainless-Package-Version = %q, want 0.128.0", got)
	}
	if got := request.Header.Get("X-Stainless-Runtime-Version"); got != "v26.5.0" {
		t.Fatalf("X-Stainless-Runtime-Version = %q, want v26.5.0", got)
	}
}

func TestResolveClaudeDeviceProfileRequiredHomeReadWithoutCandidate(t *testing.T) {
	client := newFakeClaudeDeviceProfileKVClient()
	auth := &cliproxyauth.Auth{ID: "auth-1"}
	key := claudeDeviceProfileKVKey(auth, "api-key", ClaudeDeviceProfile{})
	client.values[key] = mustClaudeDeviceProfileJSON(t, claudeDeviceProfileKVValue{
		UserAgent:      "claude-cli/2.2.0 (external, cli)",
		PackageVersion: "0.80.0",
		RuntimeVersion: "v24.4.0",
		OS:             "Windows",
		Arch:           "x64",
	})
	useFakeClaudeDeviceProfileKVClient(t, client, true, nil)

	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", nil, nil)
	if errProfile != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() error = %v", errProfile)
	}
	if profile.UserAgent != defaultClaudeFingerprintUserAgent {
		t.Fatalf("UserAgent = %q, want local baseline %q for unmeasured cached profile", profile.UserAgent, defaultClaudeFingerprintUserAgent)
	}
	if profile.OS != defaultClaudeFingerprintOS || profile.Arch != defaultClaudeFingerprintArch {
		t.Fatalf("platform = %s/%s, want baseline pinned %s/%s", profile.OS, profile.Arch, defaultClaudeFingerprintOS, defaultClaudeFingerprintArch)
	}
	if client.expireCount != 1 || client.lastExpireTTL != claudeDeviceProfileTTL {
		t.Fatalf("KVExpire count/ttl = %d/%v, want 1/%v", client.expireCount, client.lastExpireTTL, claudeDeviceProfileTTL)
	}
}

func TestResolveClaudeDeviceProfileRequiredHomeCandidateLocksRereadsAndWrites(t *testing.T) {
	client := newFakeClaudeDeviceProfileKVClient()
	auth := &cliproxyauth.Auth{ID: "auth-1"}
	useFakeClaudeDeviceProfileKVClient(t, client, true, nil)

	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), nil)
	if errProfile != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() error = %v", errProfile)
	}
	if profile.UserAgent != defaultClaudeFingerprintUserAgent {
		t.Fatalf("UserAgent = %q, want candidate %q", profile.UserAgent, defaultClaudeFingerprintUserAgent)
	}
	if client.setNXCount != 1 || client.lastSetNXTTL != claudeDeviceProfileLockTTL {
		t.Fatalf("KVSetNX count/ttl = %d/%v, want 1/%v", client.setNXCount, client.lastSetNXTTL, claudeDeviceProfileLockTTL)
	}
	if client.getCount != 1 {
		t.Fatalf("KVGet count = %d, want re-read after lock", client.getCount)
	}
	if client.setCount != 1 || client.lastSetTTL != claudeDeviceProfileTTL {
		t.Fatalf("KVSet count/ttl = %d/%v, want 1/%v", client.setCount, client.lastSetTTL, claudeDeviceProfileTTL)
	}
}

func TestResolveClaudeDeviceProfileRequiredHomeSeparatesVSCodeAgentSDKFromCLI(t *testing.T) {
	client := newFakeClaudeDeviceProfileKVClient()
	auth := &cliproxyauth.Auth{ID: "auth-home-subclient-isolation"}
	useFakeClaudeDeviceProfileKVClient(t, client, true, nil)

	cliProfile, errCLI := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), nil)
	if errCLI != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() CLI error = %v", errCLI)
	}
	vscodeUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, claude-vscode, agent-sdk/0.3.220)"
	vscodeProfile, errVSCode := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(vscodeUA), nil)
	if errVSCode != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() VSCode error = %v", errVSCode)
	}

	if cliProfile.UserAgent != defaultClaudeFingerprintUserAgent {
		t.Fatalf("CLI UserAgent = %q, want CLI profile", cliProfile.UserAgent)
	}
	if vscodeProfile.UserAgent != vscodeUA {
		t.Fatalf("VSCode UserAgent = %q, want %q", vscodeProfile.UserAgent, vscodeUA)
	}
	if client.setCount != 2 {
		t.Fatalf("KVSet count = %d, want separate CLI and VSCode profiles", client.setCount)
	}
	cliKey := claudeDeviceProfileKVKey(auth, "api-key", cliProfile)
	vscodeKey := claudeDeviceProfileKVKey(auth, "api-key", vscodeProfile)
	if cliKey == vscodeKey {
		t.Fatalf("CLI and VSCode KV keys are equal: %q", cliKey)
	}
	if _, ok := client.values[cliKey]; !ok {
		t.Fatalf("CLI profile missing from KV key %q", cliKey)
	}
	if _, ok := client.values[vscodeKey]; !ok {
		t.Fatalf("VSCode profile missing from KV key %q", vscodeKey)
	}
}

func TestResolveClaudeDeviceProfileRequiredHomeNormalizesUnmeasuredCachedProfile(t *testing.T) {
	client := newFakeClaudeDeviceProfileKVClient()
	auth := &cliproxyauth.Auth{ID: "auth-1"}
	key := claudeDeviceProfileKVKey(auth, "api-key", ClaudeDeviceProfile{})
	client.values[key] = mustClaudeDeviceProfileJSON(t, claudeDeviceProfileKVValue{
		UserAgent:      "claude-cli/2.4.0 (external, cli)",
		PackageVersion: "0.90.0",
		RuntimeVersion: "v24.5.0",
		OS:             "Windows",
		Arch:           "x64",
	})
	useFakeClaudeDeviceProfileKVClient(t, client, true, nil)

	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders("claude-cli/2.3.0 (external, cli)"), nil)
	if errProfile != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() error = %v", errProfile)
	}
	if profile.UserAgent != defaultClaudeFingerprintUserAgent {
		t.Fatalf("UserAgent = %q, want local baseline %q", profile.UserAgent, defaultClaudeFingerprintUserAgent)
	}
	if client.setCount != 0 {
		t.Fatalf("KVSet count = %d, want no downgrade write", client.setCount)
	}
	if client.expireCount != 1 {
		t.Fatalf("KVExpire count = %d, want cached refresh", client.expireCount)
	}
}

func TestResolveClaudeDeviceProfileRequiredHomeFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers http.Header
		client  *fakeClaudeDeviceProfileKVClient
	}{
		{name: "read", client: &fakeClaudeDeviceProfileKVClient{values: make(map[string][]byte), getErr: errors.New("get failed")}},
		{name: "lock", headers: claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), client: &fakeClaudeDeviceProfileKVClient{values: make(map[string][]byte), setNXResult: true, setNXErr: errors.New("lock failed")}},
		{name: "lock-miss", headers: claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), client: &fakeClaudeDeviceProfileKVClient{values: make(map[string][]byte), setNXResult: false}},
		{name: "reread", headers: claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), client: &fakeClaudeDeviceProfileKVClient{values: make(map[string][]byte), setNXResult: true, getErr: errors.New("re-read failed")}},
		{name: "write", headers: claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), client: &fakeClaudeDeviceProfileKVClient{values: make(map[string][]byte), setNXResult: true, setErr: errors.New("write failed")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFakeClaudeDeviceProfileKVClient(t, tc.client, true, nil)
			if _, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), &cliproxyauth.Auth{ID: "auth-1"}, "api-key", tc.headers, nil); errProfile == nil {
				t.Fatalf("ResolveClaudeDeviceProfileRequired() error = nil, want error")
			}
		})
	}
}

func TestResolveClaudeDeviceProfilePreservesConfirmedClientAtBaselineVersion(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	client := newFakeClaudeDeviceProfileKVClient()
	useFakeClaudeDeviceProfileKVClient(t, client, false, nil)
	auth := &cliproxyauth.Auth{ID: "auth-baseline-entrypoint"}
	headers := claudeDeviceHeaders("claude-cli/" + claudeCodeFallbackVersion + " (external, cli)")
	headers.Set("X-Stainless-Package-Version", "0.128.0")
	headers.Set("X-Stainless-Runtime-Version", "v26.12.1")

	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", headers, nil)
	if errProfile != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() error = %v", errProfile)
	}
	if profile.UserAgent != "claude-cli/"+claudeCodeFallbackVersion+" (external, cli)" {
		t.Fatalf("UserAgent = %q, want confirmed cli entrypoint preserved", profile.UserAgent)
	}
	if profile.PackageVersion != "0.128.0" || profile.RuntimeVersion != "v26.12.1" {
		t.Fatalf("software profile = %s/%s, want 0.128.0/v26.12.1", profile.PackageVersion, profile.RuntimeVersion)
	}
}

func TestResolveClaudeDeviceProfileSeparatesVSCodeAgentSDKFromCLI(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	client := newFakeClaudeDeviceProfileKVClient()
	useFakeClaudeDeviceProfileKVClient(t, client, false, nil)
	auth := &cliproxyauth.Auth{ID: "auth-subclient-isolation"}

	cliHeaders := claudeDeviceHeaders("claude-cli/" + claudeCodeFallbackVersion + " (external, cli)")
	cliHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	cliHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	cliProfile, errCLI := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", cliHeaders, nil)
	if errCLI != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() CLI error = %v", errCLI)
	}

	vscodeUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, claude-vscode, agent-sdk/0.3.220)"
	vscodeHeaders := claudeDeviceHeaders(vscodeUA)
	vscodeHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	vscodeHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	vscodeProfile, errVSCode := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", vscodeHeaders, nil)
	if errVSCode != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() VSCode error = %v", errVSCode)
	}

	sdkTSUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, sdk-ts, agent-sdk/0.3.220)"
	sdkTSHeaders := claudeDeviceHeaders(sdkTSUA)
	sdkTSHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	sdkTSHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	sdkTSProfile, errSDKTS := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", sdkTSHeaders, nil)
	if errSDKTS != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() sdk-ts error = %v", errSDKTS)
	}

	cfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			NativeEntrypoints: []string{"t3-code", "custom-ide"},
		},
	}
	t3CodeUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, t3-code, agent-sdk/0.3.276)"
	t3CodeHeaders := claudeDeviceHeaders(t3CodeUA)
	t3CodeHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	t3CodeHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	t3CodeProfile, errT3Code := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", t3CodeHeaders, cfg)
	if errT3Code != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() t3-code error = %v", errT3Code)
	}

	customIDEUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, custom-ide, agent-sdk/0.3.276)"
	customIDEHeaders := claudeDeviceHeaders(customIDEUA)
	customIDEHeaders.Set("X-Stainless-Package-Version", "0.128.0")
	customIDEHeaders.Set("X-Stainless-Runtime-Version", "v26.12.1")
	customIDEProfile, errCustomIDE := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", customIDEHeaders, cfg)
	if errCustomIDE != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() custom-ide error = %v", errCustomIDE)
	}

	if cliProfile.UserAgent != "claude-cli/"+claudeCodeFallbackVersion+" (external, cli)" {
		t.Fatalf("CLI UserAgent = %q, want CLI profile", cliProfile.UserAgent)
	}
	if vscodeProfile.UserAgent != vscodeUA {
		t.Fatalf("VSCode UserAgent = %q, want %q", vscodeProfile.UserAgent, vscodeUA)
	}
	if sdkTSProfile.UserAgent != sdkTSUA {
		t.Fatalf("sdk-ts UserAgent = %q, want %q", sdkTSProfile.UserAgent, sdkTSUA)
	}
	if t3CodeProfile.UserAgent != t3CodeUA {
		t.Fatalf("t3-code UserAgent = %q, want %q", t3CodeProfile.UserAgent, t3CodeUA)
	}
	if customIDEProfile.UserAgent != customIDEUA {
		t.Fatalf("custom-ide UserAgent = %q, want %q", customIDEProfile.UserAgent, customIDEUA)
	}

	cliProfileAgain, errCLIAgain := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", cliHeaders, nil)
	if errCLIAgain != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() second CLI error = %v", errCLIAgain)
	}
	if cliProfileAgain.UserAgent != cliProfile.UserAgent {
		t.Fatalf("second CLI UserAgent = %q, want isolated cached %q", cliProfileAgain.UserAgent, cliProfile.UserAgent)
	}
}

func TestResolveClaudeDeviceProfileRequiredNonHomeKeepsLocalCache(t *testing.T) {
	ResetClaudeDeviceProfileCache()
	client := newFakeClaudeDeviceProfileKVClient()
	useFakeClaudeDeviceProfileKVClient(t, client, false, nil)
	auth := &cliproxyauth.Auth{ID: "auth-1"}
	cfg := &config.Config{}

	first, errFirst := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(defaultClaudeFingerprintUserAgent), cfg)
	if errFirst != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() first error = %v", errFirst)
	}
	second, errSecond := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", nil, cfg)
	if errSecond != nil {
		t.Fatalf("ResolveClaudeDeviceProfileRequired() second error = %v", errSecond)
	}
	if second.UserAgent != first.UserAgent {
		t.Fatalf("cached UserAgent = %q, want %q", second.UserAgent, first.UserAgent)
	}
	if client.getCount != 0 || client.setCount != 0 || client.setNXCount != 0 {
		t.Fatalf("KV calls = get %d set %d setnx %d, want all zero", client.getCount, client.setCount, client.setNXCount)
	}
}

func TestResolveClaudeDeviceProfileNewerSubclientDoesNotReadCLIBucket(t *testing.T) {
	for _, homeMode := range []bool{false, true} {
		name := "local"
		if homeMode {
			name = "home"
		}
		t.Run(name, func(t *testing.T) {
			ResetClaudeDeviceProfileCache()
			t.Cleanup(ResetClaudeDeviceProfileCache)
			client := newFakeClaudeDeviceProfileKVClient()
			useFakeClaudeDeviceProfileKVClient(t, client, homeMode, nil)
			auth := &cliproxyauth.Auth{ID: "auth-subclient-newer-" + name}

			cliAgentSDKUA := "claude-cli/" + claudeCodeFallbackVersion + " (external, cli, agent-sdk/0.3.220)"
			cliProfile, errCLI := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", claudeDeviceHeaders(cliAgentSDKUA), nil)
			if errCLI != nil {
				t.Fatalf("ResolveClaudeDeviceProfileRequired(cli) error = %v", errCLI)
			}
			if cliProfile.UserAgent != cliAgentSDKUA {
				t.Fatalf("cli UserAgent = %q, want %q", cliProfile.UserAgent, cliAgentSDKUA)
			}

			for _, headerCase := range []struct {
				label   string
				headers http.Header
			}{
				{
					label:   "canonical",
					headers: claudeDeviceHeaders("claude-cli/2.1.331 (external, sdk-cli)"),
				},
				{
					label: "lowercase",
					headers: http.Header{
						"user-agent":                  {"claude-cli/2.1.331 (external, sdk-cli)"},
						"x-stainless-package-version": {defaultClaudeFingerprintPackageVersion},
						"x-stainless-runtime-version": {defaultClaudeFingerprintRuntimeVersion},
						"x-stainless-os":              {"Windows"},
						"x-stainless-arch":            {"x64"},
					},
				},
			} {
				t.Run(headerCase.label, func(t *testing.T) {
					sdkProfile, errSDK := ResolveClaudeDeviceProfileRequired(context.Background(), auth, "api-key", headerCase.headers, nil)
					if errSDK != nil {
						t.Fatalf("ResolveClaudeDeviceProfileRequired(sdk-cli %s) error = %v", headerCase.label, errSDK)
					}
					if sdkProfile.UserAgent != defaultClaudeFingerprintUserAgent {
						t.Fatalf("sdk-cli (%s) fallback UserAgent = %q, want clean baseline %q without cli agent-sdk", headerCase.label, sdkProfile.UserAgent, defaultClaudeFingerprintUserAgent)
					}
					if sdkProfile.Version() != claudeCodeFallbackVersion {
						t.Fatalf("sdkProfile.Version() = %q, want %s", sdkProfile.Version(), claudeCodeFallbackVersion)
					}
				})
			}
		})
	}
}

// The release channel moves and the client updates with it. Its own Agent SDK version
// must then go with the new release.
func TestResolveClaudeDeviceProfileFollowsClientUpdate(t *testing.T) {
	const before, after = "claude-cli/2.1.88888 (external, claude-vscode, agent-sdk/0.3.88888)", "claude-cli/2.1.99999 (external, claude-vscode, agent-sdk/0.3.99999)"
	for name, homeMode := range map[string]bool{"local": false, "home": true} {
		t.Run(name, func(t *testing.T) {
			ResetClaudeDeviceProfileCache()
			t.Cleanup(ResetClaudeDeviceProfileCache)
			client := newFakeClaudeDeviceProfileKVClient()
			useFakeClaudeDeviceProfileKVClient(t, client, homeMode, nil)
			auth := &cliproxyauth.Auth{ID: "auth-client-update-" + name}
			resolve := func(userAgent string) string {
				t.Helper()
				headers := claudeDeviceHeaders(userAgent)
				profile, errProfile := ResolveClaudeDeviceProfileRequired(t.Context(), auth, "api-key", headers, nil)
				if errProfile != nil {
					t.Fatal(errProfile)
				}
				// The write lock expires long before the next release.
				scope, _ := extractClaudeDeviceProfile(headers, defaultClaudeDeviceProfile(nil))
				delete(client.values, claudeDeviceProfileLockKVKey(auth, "api-key", scope, nil))
				return profile.UserAgent
			}

			t.Cleanup(SetClaudeCodeVersionForTest("2.1.88888"))
			resolve(before)
			SetClaudeCodeVersionForTest("2.1.99999")
			if got, want := resolve(before), "claude-cli/2.1.99999 (external, claude-vscode, agent-sdk/0.3.88888)"; got != want {
				t.Fatalf("User-Agent before the client updated = %q, want %q", got, want)
			}
			if got := resolve(after); got != after {
				t.Fatalf("User-Agent after the client updated = %q, want its own %q", got, after)
			}
		})
	}
}

func TestClaudeMinNativeVersion(t *testing.T) {
	payload := claudeCodeDetectionPayload(validClaudeCodeMetadataUserID)
	for _, tc := range []struct {
		name, baseline, minimum, client string
		want                            bool
	}{
		{"custom baseline unchanged by default", "2.1.352", "", "2.1.351", false},
		{"older stable client", "2.1.352", " 2.1.321 ", "2.1.351", true},
		{"inclusive minimum", "2.1.352", "2.1.345", "2.1.345", true},
		{"below minimum", "2.1.352", "2.1.345", "2.1.344", false},
		{"newer patch", "2.1.352", "2.1.345", "2.1.355", true},
		{"override built-in exception", "2.1.354", "2.1.345", "2.1.332", false},
		{"minimum above baseline", "2.1.352", "2.1.353", "2.1.352", false},
		{"different client minor", "2.1.352", "2.1.321", "2.2.351", false},
		{"different client major", "2.1.352", "2.1.321", "3.1.351", false},
		{"different minimum line", "2.1.352", "2.0.321", "2.1.351", false},
		{"minimum cannot switch release lines", "2.1.352", "2.0.321", "2.0.351", false},
		{"malformed minimum", "2.1.352", "2.1.-1", "2.1.351", false},
		{"invalid minimum keeps compatibility", "2.1.351", "bad", "2.1.321", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.ParseConfigBytes([]byte(`upstream:
  claude:
    header-defaults:
      user-agent: "claude-cli/` + tc.baseline + ` (external, cli)"
      min-native-version: "` + tc.minimum + `"
`))
			if err != nil {
				t.Fatal(err)
			}
			headers := confirmedClaudeCodeHeaders()
			headers.Set("User-Agent", "claude-cli/"+tc.client+" (external, cli)")
			detection := DetectClaudeCodeRequest(headers, payload, false, cfg)
			if detection.UserAgent != tc.want || detection.Confirmed != tc.want {
				t.Fatalf("client %s with baseline %s and minimum %q: UserAgent=%v Confirmed=%v, want %v", tc.client, tc.baseline, tc.minimum, detection.UserAgent, detection.Confirmed, tc.want)
			}
			headers.Del("X-App")
			if DetectClaudeCodeRequest(headers, payload, false, cfg).Confirmed {
				t.Fatal("a version match must not bypass the other native signals")
			}
		})
	}
}

func TestClaudeMinNativeVersionStabilizedProfile(t *testing.T) {
	for _, tc := range []struct {
		minimum, client, wantSDK string
	}{
		{"2.1.345", "2.1.345", "0.3.220"},
		{"2.1.345", "2.1.344", ""},
		{"2.1.353", "2.1.353", "0.3.220"},
		{"2.1.353", "2.1.352", ""},
	} {
		cfg, err := config.ParseConfigBytes([]byte(`upstream:
  claude:
    header-defaults:
      user-agent: "claude-cli/2.1.352 (external, cli)"
      min-native-version: "` + tc.minimum + `"
      stabilize-device-profile: true
`))
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"local", "home"} {
			t.Run(mode+"/"+tc.client, func(t *testing.T) {
				ResetClaudeDeviceProfileCache()
				t.Cleanup(ResetClaudeDeviceProfileCache)
				useFakeClaudeDeviceProfileKVClient(t, newFakeClaudeDeviceProfileKVClient(), mode == "home", nil)
				headers := claudeDeviceHeaders("claude-cli/" + tc.client + " (external, cli, agent-sdk/0.3.220)")
				profile, errResolve := ResolveClaudeDeviceProfileRequired(t.Context(), nil, "issue-9273", headers, cfg)
				if errResolve != nil {
					t.Fatal(errResolve)
				}
				_, sdk := parseClaudeCodeUserAgentDetails(profile.UserAgent)
				if profile.Version() != "2.1.352" || sdk != tc.wantSDK {
					t.Fatalf("profile = %q, want pinned 2.1.352 with agent-sdk %q", profile.UserAgent, tc.wantSDK)
				}
			})
		}
	}
}

func TestExplicitShippedBaselinePreserves321CompatibilityFloor(t *testing.T) {
	for _, userAgent := range []string{"claude-cli/2.1.351 (external, cli)", "claude-cli/2.1.354 (external, cli)", defaultClaudeFingerprintUserAgent} {
		t.Run(userAgent, func(t *testing.T) { assertShippedBaselineAccepts321Clients(t, userAgent) })
	}
}

func assertShippedBaselineAccepts321Clients(t *testing.T, userAgent string) {
	t.Helper()
	cfg := &config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: userAgent,
		},
	}

	nativeHeaders := http.Header{
		"User-Agent":     {"claude-cli/2.1.331 (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}
	nativePayload := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"account_uuid\":\"\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"}}`)
	if det := DetectClaudeCodeRequest(nativeHeaders, nativePayload, false, cfg); !det.Confirmed {
		t.Fatalf("DetectClaudeCodeRequest(2.1.331 with explicit %s baseline) confirmed = false, want true", userAgent)
	}

	baseline := defaultClaudeDeviceProfile(cfg)
	candidate := defaultClaudeDeviceProfile(&config.Config{
		ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{
			UserAgent: "claude-cli/2.1.331 (external, cli)",
		},
	})
	if !plausibleClaudeDeviceProfileBaseline(candidate, baseline, cfg) {
		t.Fatalf("plausibleClaudeDeviceProfileBaseline(2.1.331, %s) = false, want true", userAgent)
	}
}
