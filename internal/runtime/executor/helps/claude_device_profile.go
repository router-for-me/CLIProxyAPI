package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	defaultClaudeFingerprintUserAgent      = "claude-cli/" + claudeCodeFallbackVersion + " (external, cli)"
	defaultClaudeFingerprintPackageVersion = "0.128.0"
	defaultClaudeFingerprintRuntimeVersion = "v26.12.1"
	defaultClaudeFingerprintOS             = "MacOS"
	defaultClaudeFingerprintArch           = "arm64"
	claudeDeviceProfileTTL                 = 7 * 24 * time.Hour
	claudeDeviceProfileLockTTL             = 5 * time.Second
	claudeDeviceProfileCleanupPeriod       = time.Hour
)

var (
	claudeCLIVersionPattern     = regexp.MustCompile(`^claude-cli/(\d+)\.(\d+)\.(\d+)`)
	claudePackageVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	claudeRuntimeVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

	claudeDeviceProfileCache            = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileCacheMu          sync.RWMutex
	claudeDeviceProfileCacheCleanupOnce sync.Once

	ClaudeDeviceProfileBeforeCandidateStore func(ClaudeDeviceProfile)
)

type claudeDeviceProfileKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentClaudeDeviceProfileKVClient = func() (claudeDeviceProfileKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

type claudeCLIVersion struct {
	major int
	minor int
	patch int
}

func (v claudeCLIVersion) Compare(other claudeCLIVersion) int {
	switch {
	case v.major != other.major:
		if v.major > other.major {
			return 1
		}
		return -1
	case v.minor != other.minor:
		if v.minor > other.minor {
			return 1
		}
		return -1
	case v.patch != other.patch:
		if v.patch > other.patch {
			return 1
		}
		return -1
	default:
		return 0
	}
}

type ClaudeDeviceProfile struct {
	UserAgent      string
	PackageVersion string
	RuntimeVersion string
	OS             string
	Arch           string
	version        claudeCLIVersion
	hasVersion     bool
}

// Entrypoint returns the Claude Code entrypoint represented by the profile.
func (p ClaudeDeviceProfile) Entrypoint() string {
	entrypoint, _ := parseClaudeCodeUserAgentDetails(p.UserAgent)
	return entrypoint
}

// Version returns the semantic version string (e.g. "2.1.354") from the profile's User-Agent.
func ParseClaudeCodeVersion(userAgent string) (int, bool) {
	version, ok := parseClaudeCodeUserAgent(userAgent)
	if !ok || version.version.major != 2 || version.version.minor != 1 {
		return 0, false
	}
	return version.version.patch, true
}

func (p ClaudeDeviceProfile) Version() string {
	if p.hasVersion {
		return strconv.Itoa(p.version.major) + "." + strconv.Itoa(p.version.minor) + "." + strconv.Itoa(p.version.patch)
	}
	if version, ok := parseClaudeCLIVersion(p.UserAgent); ok {
		return strconv.Itoa(version.major) + "." + strconv.Itoa(version.minor) + "." + strconv.Itoa(version.patch)
	}
	return ""
}

type claudeDeviceProfileCacheEntry struct {
	profile ClaudeDeviceProfile
	expire  time.Time
}

type claudeDeviceProfileKVValue struct {
	UserAgent      string `json:"user_agent"`
	PackageVersion string `json:"package_version"`
	RuntimeVersion string `json:"runtime_version"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
}

func ClaudeDeviceProfileStabilizationEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile == nil {
		return false
	}
	return *cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile
}

func ResetClaudeDeviceProfileCache() {
	claudeDeviceProfileCacheMu.Lock()
	claudeDeviceProfileCache = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileCacheMu.Unlock()
}

func MapStainlessOS() string {
	return mapStainlessOS()
}

func MapStainlessArch() string {
	return mapStainlessArch()
}

// defaultClaudeDeviceProfile returns the baseline profile at the current release.
// Code that writes the version into a request uses requestClaudeDeviceProfile.
func defaultClaudeDeviceProfile(cfg *config.Config) ClaudeDeviceProfile {
	return requestClaudeDeviceProfile(context.Background(), cfg)
}

// requestClaudeDeviceProfile returns the baseline profile at the release pinned
// to ctx. A configured User-Agent takes precedence over the release channel.
func requestClaudeDeviceProfile(ctx context.Context, cfg *config.Config) ClaudeDeviceProfile {
	hdrDefault := func(cfgVal, fallback string) string {
		if strings.TrimSpace(cfgVal) != "" {
			return strings.TrimSpace(cfgVal)
		}
		return fallback
	}

	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}

	profile := ClaudeDeviceProfile{
		UserAgent:      hdrDefault(hd.UserAgent, claudeCodeReleaseFromContext(ctx).userAgent),
		PackageVersion: hdrDefault(hd.PackageVersion, defaultClaudeFingerprintPackageVersion),
		RuntimeVersion: hdrDefault(hd.RuntimeVersion, defaultClaudeFingerprintRuntimeVersion),
		OS:             hdrDefault(hd.OS, defaultClaudeFingerprintOS),
		Arch:           hdrDefault(hd.Arch, defaultClaudeFingerprintArch),
	}
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		profile.version = version
		profile.hasVersion = true
	}
	return profile
}

// mapStainlessOS maps runtime.GOOS to Stainless SDK OS names.
func mapStainlessOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "freebsd":
		return "FreeBSD"
	default:
		return "Other::" + runtime.GOOS
	}
}

// mapStainlessArch maps runtime.GOARCH to Stainless SDK architecture names.
func mapStainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	default:
		return "other::" + runtime.GOARCH
	}
}

func parseClaudeCLIVersion(userAgent string) (claudeCLIVersion, bool) {
	matches := claudeCLIVersionPattern.FindStringSubmatch(strings.TrimSpace(userAgent))
	if len(matches) != 4 {
		return claudeCLIVersion{}, false
	}
	major, err := strconv.Atoi(matches[1])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	minor, err := strconv.Atoi(matches[2])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	patch, err := strconv.Atoi(matches[3])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	return claudeCLIVersion{major: major, minor: minor, patch: patch}, true
}

func shouldUpgradeClaudeDeviceProfile(candidate, current ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if current.UserAgent == "" || !current.hasVersion {
		return true
	}
	return candidate.version.Compare(current.version) > 0
}

// plausibleClaudeCLIVersion checks the incoming version before any device profile
// pinning. A configured minimum never changes the baseline's release line.
func plausibleClaudeCLIVersion(candidate, baseline claudeCLIVersion, cfg *config.Config) bool {
	if candidate.major != baseline.major || candidate.minor != baseline.minor {
		return false
	}
	floor := baseline.patch
	// Installed clients update after the release channel moves, so a baseline that follows
	// the channel accepts 2.1.321 and newer however far the channel is ahead. The listed
	// patches shipped as built-in baselines; configuring one of them keeps that floor.
	configured := cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.UserAgent) != ""
	if baseline.major == 2 && baseline.minor == 1 && (!configured || slices.Contains([]int{351, 354, 358}, baseline.patch)) {
		floor = 321
	}
	if cfg != nil && cfg.ClaudeHeaderDefaults.MinNativeVersion != "" {
		raw := strings.TrimSpace(cfg.ClaudeHeaderDefaults.MinNativeVersion)
		minimum, ok := parseClaudeSemver(raw)
		if ok && claudePackageVersionPattern.MatchString(raw) && minimum.major == baseline.major && minimum.minor == baseline.minor {
			floor = minimum.patch
		}
	}
	return candidate.patch >= floor
}

func parseClaudeSemver(raw string) (claudeCLIVersion, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return claudeCLIVersion{}, false
	}
	major, errMajor := strconv.Atoi(parts[0])
	if errMajor != nil {
		return claudeCLIVersion{}, false
	}
	minor, errMinor := strconv.Atoi(parts[1])
	if errMinor != nil {
		return claudeCLIVersion{}, false
	}
	patch, errPatch := strconv.Atoi(parts[2])
	if errPatch != nil {
		return claudeCLIVersion{}, false
	}
	return claudeCLIVersion{major: major, minor: minor, patch: patch}, true
}

func plausibleClaudePackageVersion(candidate, baseline string) bool {
	candidate = strings.TrimSpace(candidate)
	if !claudePackageVersionPattern.MatchString(candidate) {
		return false
	}
	candVer, okCand := parseClaudeSemver(candidate)
	baseVer, okBase := parseClaudeSemver(baseline)
	if !okCand || !okBase {
		return candidate == strings.TrimSpace(baseline)
	}
	return candVer.Compare(baseVer) >= 0
}

func plausibleClaudeRuntimeVersion(candidate, baseline string) bool {
	candidate = strings.TrimSpace(candidate)
	if !claudeRuntimeVersionPattern.MatchString(candidate) {
		return false
	}
	candVer, okCand := parseClaudeSemver(strings.TrimPrefix(candidate, "v"))
	baseVer, okBase := parseClaudeSemver(strings.TrimPrefix(strings.TrimSpace(baseline), "v"))
	if !okCand || !okBase {
		return candidate == strings.TrimSpace(baseline)
	}
	return candVer.Compare(baseVer) >= 0
}

func meetsClaudeDeviceProfileBaseline(candidate, baseline ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if baseline.UserAgent == "" || !baseline.hasVersion {
		return false
	}
	return candidate.version.Compare(baseline.version) == 0 &&
		candidate.PackageVersion == baseline.PackageVersion &&
		candidate.RuntimeVersion == baseline.RuntimeVersion
}

func plausibleClaudeDeviceProfileBaseline(candidate, baseline ClaudeDeviceProfile, cfg *config.Config) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion || baseline.UserAgent == "" || !baseline.hasVersion {
		return false
	}
	entrypoint, _ := parseClaudeCodeUserAgentDetails(candidate.UserAgent)
	if entrypoint != "cli" && !meetsClaudeDeviceProfileBaseline(candidate, baseline) {
		return false
	}
	return plausibleClaudeCLIVersion(candidate.version, baseline.version, cfg) &&
		candidate.PackageVersion == baseline.PackageVersion &&
		candidate.RuntimeVersion == baseline.RuntimeVersion
}

func pinClaudeDeviceProfilePlatform(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile.OS = baseline.OS
	profile.Arch = baseline.Arch
	return profile
}

// normalizeClaudeDeviceProfile pins stabilized profiles to the configured platform
// and replaces any software tuple that does not exactly match the measured baseline.
func normalizeClaudeDeviceProfile(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile = pinClaudeDeviceProfilePlatform(profile, baseline)
	if !meetsClaudeDeviceProfileBaseline(profile, baseline) {
		baselineUA, validBaselineUA := parseClaudeCodeUserAgent(baseline.UserAgent)
		profileUA, validProfileUA := parseClaudeCodeUserAgent(profile.UserAgent)
		if validBaselineUA && validProfileUA {
			userAgent := baselineUA.profileUserAgent
			if profileUA.entrypoint != "" && profileUA.entrypoint != baselineUA.entrypoint {
				userAgent = ClaudeUserAgentWithEntrypoint(userAgent, profileUA.entrypoint)
			}
			if profileUA.agentSDKVersion != "" && baselineUA.agentSDKVersion == "" {
				userAgent = strings.TrimSuffix(userAgent, ")") + ", agent-sdk/" + profileUA.agentSDKVersion + ")"
			}
			profile.UserAgent = userAgent
		} else {
			profile.UserAgent = baseline.UserAgent
		}
		profile.PackageVersion = baseline.PackageVersion
		profile.RuntimeVersion = baseline.RuntimeVersion
		profile.version = baseline.version
		profile.hasVersion = baseline.hasVersion
	}
	return profile
}

func extractClaudeDeviceProfile(headers http.Header, baseline ClaudeDeviceProfile) (ClaudeDeviceProfile, bool) {
	if headers == nil {
		return ClaudeDeviceProfile{}, false
	}

	userAgent, ok := parseClaudeCodeUserAgent(HeaderValueCaseInsensitive(headers, "User-Agent"))
	if !ok {
		return ClaudeDeviceProfile{}, false
	}

	packageVersion := firstNonEmptyHeader(headers, "X-Stainless-Package-Version", baseline.PackageVersion)
	if !claudePackageVersionPattern.MatchString(packageVersion) {
		packageVersion = baseline.PackageVersion
	}
	runtimeVersion := firstNonEmptyHeader(headers, "X-Stainless-Runtime-Version", baseline.RuntimeVersion)
	if !claudeRuntimeVersionPattern.MatchString(runtimeVersion) {
		runtimeVersion = baseline.RuntimeVersion
	}
	profile := ClaudeDeviceProfile{
		UserAgent:      userAgent.profileUserAgent,
		PackageVersion: packageVersion,
		RuntimeVersion: runtimeVersion,
		OS:             firstNonEmptyHeader(headers, "X-Stainless-Os", baseline.OS),
		Arch:           firstNonEmptyHeader(headers, "X-Stainless-Arch", baseline.Arch),
		version:        userAgent.version,
		hasVersion:     true,
	}
	return profile, true
}

func firstNonEmptyHeader(headers http.Header, name, fallback string) string {
	if headers == nil {
		return fallback
	}
	if value := strings.TrimSpace(HeaderValueCaseInsensitive(headers, name)); value != "" {
		return value
	}
	return fallback
}

func claudeDeviceProfileScopeKey(auth *cliproxyauth.Auth, apiKey string) string {
	switch {
	case auth != nil && strings.TrimSpace(auth.ID) != "":
		return "auth:" + strings.TrimSpace(auth.ID)
	case strings.TrimSpace(apiKey) != "":
		return "api_key:" + strings.TrimSpace(apiKey)
	default:
		return "global"
	}
}

// claudeDeviceProfileSubclientScope keeps first-party clients with distinct
// wire identities from replacing one another in a credential's stabilized
// profile. The CLI retains the legacy base scope for cache compatibility.
func claudeDeviceProfileSubclientScope(profile ClaudeDeviceProfile, configs ...*config.Config) string {
	var cfg *config.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	entrypoint, _ := parseClaudeCodeUserAgentDetails(profile.UserAgent)
	if entrypoint == "" || entrypoint == "cli" {
		return ""
	}
	if isNativeClaudeEntrypoint(entrypoint, cfg) {
		return entrypoint
	}
	return "other"
}

func claudeDeviceProfileScopedKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	key := claudeDeviceProfileScopeKey(auth, apiKey)
	if subclient := claudeDeviceProfileSubclientScope(profile, configs...); subclient != "" {
		key += "|subclient:" + subclient
	}
	return key
}

func claudeDeviceProfileCacheKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	sum := sha256.Sum256([]byte(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...)))
	return hex.EncodeToString(sum[:])
}

func claudeDeviceProfileKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	return "cpa:claude:device-profile:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...))
}

func claudeDeviceProfileLockKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile, configs ...*config.Config) string {
	return "cpa:claude:device-profile-lock:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile, configs...))
}

func startClaudeDeviceProfileCacheCleanup() {
	go func() {
		ticker := time.NewTicker(claudeDeviceProfileCleanupPeriod)
		defer ticker.Stop()
		for range ticker.C {
			purgeExpiredClaudeDeviceProfiles()
		}
	}()
}

func purgeExpiredClaudeDeviceProfiles() {
	now := time.Now()
	claudeDeviceProfileCacheMu.Lock()
	for key, entry := range claudeDeviceProfileCache {
		if !entry.expire.After(now) {
			delete(claudeDeviceProfileCache, key)
		}
	}
	claudeDeviceProfileCacheMu.Unlock()
}

func ResolveClaudeDeviceProfile(auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) ClaudeDeviceProfile {
	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, apiKey, headers, cfg)
	if errProfile != nil {
		return defaultClaudeDeviceProfile(cfg)
	}
	return profile
}

// ResolveClaudeDeviceProfileRequired resolves a stable Claude Code device profile for request-time paths.
func ResolveClaudeDeviceProfileRequired(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, error) {
	client, homeMode, errClient := currentClaudeDeviceProfileKVClient()
	if homeMode {
		if errClient != nil {
			return ClaudeDeviceProfile{}, errClient
		}
		return resolveClaudeDeviceProfileHome(ctx, client, auth, apiKey, headers, cfg)
	}
	return resolveClaudeDeviceProfileLocal(ctx, auth, apiKey, headers, cfg), nil
}

func resolveClaudeDeviceProfileLocal(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) ClaudeDeviceProfile {
	claudeDeviceProfileCacheCleanupOnce.Do(startClaudeDeviceProfileCacheCleanup)

	now := time.Now()
	baseline := requestClaudeDeviceProfile(ctx, cfg)
	scopeProfile, hasCandidate := extractClaudeDeviceProfile(headers, baseline)
	cacheKey := claudeDeviceProfileCacheKey(auth, apiKey, scopeProfile, cfg)

	claudeDeviceProfileCacheMu.RLock()
	entry, hasCached := claudeDeviceProfileCache[cacheKey]
	cachedValid := hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
	claudeDeviceProfileCacheMu.RUnlock()

	if hasCandidate && plausibleClaudeDeviceProfileBaseline(scopeProfile, baseline, cfg) {
		candidate := normalizeClaudeDeviceProfile(scopeProfile, baseline)
		if ClaudeDeviceProfileBeforeCandidateStore != nil {
			ClaudeDeviceProfileBeforeCandidateStore(candidate)
		}

		claudeDeviceProfileCacheMu.Lock()
		entry, hasCached = claudeDeviceProfileCache[cacheKey]
		cachedValid = hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
		// Compare with the profile as it was stored: at the version of a newer baseline
		// it would never look older than the client that has updated with the baseline.
		if cachedValid && !shouldUpgradeClaudeDeviceProfile(candidate, entry.profile) {
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return normalizeClaudeDeviceProfile(entry.profile, baseline)
		}

		claudeDeviceProfileCache[cacheKey] = claudeDeviceProfileCacheEntry{
			profile: candidate,
			expire:  now.Add(claudeDeviceProfileTTL),
		}
		claudeDeviceProfileCacheMu.Unlock()
		return candidate
	}

	if cachedValid {
		claudeDeviceProfileCacheMu.Lock()
		entry = claudeDeviceProfileCache[cacheKey]
		if entry.expire.After(now) && entry.profile.UserAgent != "" {
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return normalizeClaudeDeviceProfile(entry.profile, baseline)
		}
		claudeDeviceProfileCacheMu.Unlock()
	}

	return baseline
}

func resolveClaudeDeviceProfileHome(ctx context.Context, client claudeDeviceProfileKVClient, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, error) {
	baseline := requestClaudeDeviceProfile(ctx, cfg)
	scopeProfile, hasCandidate := extractClaudeDeviceProfile(headers, baseline)
	valueKey := claudeDeviceProfileKVKey(auth, apiKey, scopeProfile, cfg)
	if !hasCandidate || !plausibleClaudeDeviceProfileBaseline(scopeProfile, baseline, cfg) {
		return readClaudeDeviceProfileFromHome(ctx, client, valueKey, baseline)
	}
	candidate := normalizeClaudeDeviceProfile(scopeProfile, baseline)

	lockKey := claudeDeviceProfileLockKVKey(auth, apiKey, scopeProfile, cfg)
	gotLock, errLock := client.KVSetNX(ctx, lockKey, []byte("1"), claudeDeviceProfileLockTTL)
	if errLock != nil {
		return ClaudeDeviceProfile{}, errLock
	}
	if ClaudeDeviceProfileBeforeCandidateStore != nil {
		ClaudeDeviceProfileBeforeCandidateStore(candidate)
	}

	cached, found, errRead := readClaudeDeviceProfileValueFromHome(ctx, client, valueKey)
	if errRead != nil {
		return ClaudeDeviceProfile{}, errRead
	}
	if found && !shouldUpgradeClaudeDeviceProfile(candidate, cached) {
		if _, errExpire := client.KVExpire(ctx, valueKey, claudeDeviceProfileTTL); errExpire != nil {
			return ClaudeDeviceProfile{}, errExpire
		}
		return normalizeClaudeDeviceProfile(cached, baseline), nil
	}
	if !gotLock {
		if found {
			return normalizeClaudeDeviceProfile(cached, baseline), nil
		}
		return ClaudeDeviceProfile{}, fmt.Errorf("home kv device profile lock not acquired and profile missing")
	}

	if errWrite := writeClaudeDeviceProfileToHome(ctx, client, valueKey, candidate); errWrite != nil {
		return ClaudeDeviceProfile{}, errWrite
	}
	return candidate, nil
}

func readClaudeDeviceProfileFromHome(ctx context.Context, client claudeDeviceProfileKVClient, key string, baseline ClaudeDeviceProfile) (ClaudeDeviceProfile, error) {
	profile, found, errRead := readClaudeDeviceProfileValueFromHome(ctx, client, key)
	if errRead != nil {
		return ClaudeDeviceProfile{}, errRead
	}
	if !found {
		return baseline, nil
	}
	if _, errExpire := client.KVExpire(ctx, key, claudeDeviceProfileTTL); errExpire != nil {
		return ClaudeDeviceProfile{}, errExpire
	}
	return normalizeClaudeDeviceProfile(profile, baseline), nil
}

func readClaudeDeviceProfileValueFromHome(ctx context.Context, client claudeDeviceProfileKVClient, key string) (ClaudeDeviceProfile, bool, error) {
	raw, found, errGet := client.KVGet(ctx, key)
	if errGet != nil || !found {
		return ClaudeDeviceProfile{}, false, errGet
	}
	var value claudeDeviceProfileKVValue
	if errUnmarshal := json.Unmarshal(raw, &value); errUnmarshal != nil {
		return ClaudeDeviceProfile{}, false, errUnmarshal
	}
	profile := value.ToProfile()
	if strings.TrimSpace(profile.UserAgent) == "" {
		return ClaudeDeviceProfile{}, false, nil
	}
	return profile, true, nil
}

func writeClaudeDeviceProfileToHome(ctx context.Context, client claudeDeviceProfileKVClient, key string, profile ClaudeDeviceProfile) error {
	raw, errMarshal := json.Marshal(claudeDeviceProfileKVValueFromProfile(profile))
	if errMarshal != nil {
		return errMarshal
	}
	written, errSet := client.KVSet(ctx, key, raw, homekv.KVSetOptions{EX: claudeDeviceProfileTTL})
	if errSet != nil {
		return errSet
	}
	if !written {
		return fmt.Errorf("home kv device profile write skipped")
	}
	return nil
}

func claudeDeviceProfileKVValueFromProfile(profile ClaudeDeviceProfile) claudeDeviceProfileKVValue {
	return claudeDeviceProfileKVValue{
		UserAgent:      profile.UserAgent,
		PackageVersion: profile.PackageVersion,
		RuntimeVersion: profile.RuntimeVersion,
		OS:             profile.OS,
		Arch:           profile.Arch,
	}
}

func (value claudeDeviceProfileKVValue) ToProfile() ClaudeDeviceProfile {
	profile := ClaudeDeviceProfile{
		UserAgent:      strings.TrimSpace(value.UserAgent),
		PackageVersion: strings.TrimSpace(value.PackageVersion),
		RuntimeVersion: strings.TrimSpace(value.RuntimeVersion),
		OS:             strings.TrimSpace(value.OS),
		Arch:           strings.TrimSpace(value.Arch),
	}
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		profile.version = version
		profile.hasVersion = true
	}
	return profile
}

// ApplyClaudeDeviceProfileHeaders applies a stable software identity. An optional
// UA from a confirmed native caller preserves the caller's entrypoint and supplies
// only this request's extension fields.
func ApplyClaudeDeviceProfileHeaders(r *http.Request, profile ClaudeDeviceProfile, requestUserAgent ...string) {
	if r == nil {
		return
	}
	userAgent := profile.UserAgent
	if len(requestUserAgent) > 0 {
		stable, validStable := parseClaudeCodeUserAgent(profile.UserAgent)
		current, validCurrent := parseClaudeCodeUserAgent(requestUserAgent[0])
		if validStable && validCurrent {
			userAgent = stable.profileUserAgent
			if current.entrypoint != "" && current.entrypoint != stable.entrypoint {
				userAgent = ClaudeUserAgentWithEntrypoint(userAgent, current.entrypoint)
			}
			if len(current.requestFields) > 0 {
				userAgent = strings.TrimSuffix(userAgent, ")") + "," + strings.Join(current.requestFields, ",") + ")"
			}
		}
	}
	for _, headerName := range []string{
		"User-Agent",
		"X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version",
		"X-Stainless-Os",
		"X-Stainless-Arch",
	} {
		r.Header.Del(headerName)
	}
	r.Header.Set("User-Agent", userAgent)
	r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
	r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
	r.Header.Set("X-Stainless-Os", profile.OS)
	r.Header.Set("X-Stainless-Arch", profile.Arch)
}

// DefaultClaudeVersion returns the version the baseline device profile advertises
// for the request behind ctx. A configured User-Agent without a parsable version
// yields the tracked release.
func DefaultClaudeVersion(ctx context.Context, cfg *config.Config) string {
	if version := requestClaudeDeviceProfile(ctx, cfg).Version(); version != "" {
		return version
	}
	return claudeCodeReleaseFromContext(ctx).version
}

func ApplyClaudeDefaultDeviceProfileHeaders(r *http.Request, cfg *config.Config) {
	ApplyClaudeDeviceProfileHeaders(r, requestClaudeDeviceProfile(r.Context(), cfg))
}

func ApplyClaudeLegacyDeviceHeaders(r *http.Request, ginHeaders http.Header, cfg *config.Config, confirmedClaudeCode bool, keepNewerVersions ...bool) {
	if r == nil {
		return
	}
	allowNewer := len(keepNewerVersions) > 0 && keepNewerVersions[0]
	profile := requestClaudeDeviceProfile(r.Context(), cfg)
	miscEnsure := func(name, fallback string, valid func(string) bool) {
		if current := strings.TrimSpace(r.Header.Get(name)); current != "" && (valid == nil || valid(current)) {
			return
		}
		if incoming := strings.TrimSpace(ginHeaders.Get(name)); incoming != "" && (valid == nil || valid(incoming)) {
			r.Header.Set(name, incoming)
			return
		}
		r.Header.Set(name, fallback)
	}

	if confirmedClaudeCode {
		validRuntime := func(value string) bool {
			if !allowNewer && cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.RuntimeVersion) != "" {
				return value == profile.RuntimeVersion
			}
			return plausibleClaudeRuntimeVersion(value, profile.RuntimeVersion)
		}
		validPackage := func(value string) bool {
			if !allowNewer && cfg != nil && strings.TrimSpace(cfg.ClaudeHeaderDefaults.PackageVersion) != "" {
				return value == profile.PackageVersion
			}
			return plausibleClaudePackageVersion(value, profile.PackageVersion)
		}
		miscEnsure("X-Stainless-Runtime-Version", profile.RuntimeVersion, validRuntime)
		miscEnsure("X-Stainless-Package-Version", profile.PackageVersion, validPackage)
		miscEnsure("X-Stainless-Os", mapStainlessOS(), nil)
		miscEnsure("X-Stainless-Arch", mapStainlessArch(), nil)
		if clientUA := strings.TrimSpace(ginHeaders.Get("User-Agent")); plausibleClaudeCodeUserAgent(clientUA, cfg) {
			r.Header.Set("User-Agent", clientUA)
			return
		}
	}

	// Unconfirmed clients must not leak a copied or third-party software profile
	// into the upstream Claude Code SDK fingerprint.
	r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
	r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
	r.Header.Set("X-Stainless-Os", profile.OS)
	r.Header.Set("X-Stainless-Arch", profile.Arch)
	r.Header.Set("User-Agent", profile.UserAgent)
}
