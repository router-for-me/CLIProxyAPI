package executor

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const defaultOpenAISIWCBaseURL = "https://api.openai.com/v1"

func codexUseSIWC(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	enabled := false
	if len(auth.Attributes) > 0 {
		if raw := strings.TrimSpace(auth.Attributes["use_siwc"]); raw != "" {
			if parsed, errParse := strconv.ParseBool(raw); errParse == nil {
				enabled = parsed
			}
		}
	}
	if !enabled && auth.Metadata != nil {
		switch v := auth.Metadata["use_siwc"].(type) {
		case bool:
			enabled = v
		case string:
			if parsed, errParse := strconv.ParseBool(strings.TrimSpace(v)); errParse == nil {
				enabled = parsed
			}
		}
	}
	return enabled
}

func (e *CodexExecutor) withCodexExtraUserAgents(ctx context.Context) context.Context {
	if e == nil || e.cfg == nil {
		return ctx
	}
	return cliproxyauth.WithCodexExtraUserAgentsIfUnset(ctx, e.cfg.Client.Codex.ExtraUserAgents)
}

func codexUseSIWCForRequest(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders ...http.Header) bool {
	return cliproxyauth.IsCodexUseSIWCForRequest(ctx, auth, clientHeaders...)
}

func ensureCodexSIWCCredentials(auth *cliproxyauth.Auth, apiKey string) error {
	return ensureCodexSIWCCredentialsForRequest(context.Background(), auth, apiKey)
}

func ensureCodexSIWCCredentialsForRequest(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, clientHeaders ...http.Header) error {
	if !codexUseSIWC(auth) {
		return nil
	}
	if cliproxyauth.IsCodexClientRequest(ctx, clientHeaders...) {
		if strings.TrimSpace(apiKey) == "" {
			return statusErr{code: 401, msg: "codex executor: original OAuth access_token is required for Codex client requests"}
		}
		return nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return statusErr{code: 401, msg: "codex executor: use_siwc is enabled but siwc access_token is missing"}
	}
	return nil
}

func codexSIWCAccessToken(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	siwcMap, ok := auth.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return ""
	}
	for _, key := range []string{"access_token", "access"} {
		if tok, okTok := siwcMap[key].(string); okTok && strings.TrimSpace(tok) != "" {
			return strings.TrimSpace(tok)
		}
	}
	return ""
}

func cloneSIWCMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		switch typed := v.(type) {
		case []string:
			s := make([]string, len(typed))
			copy(s, typed)
			dst[k] = s
		case []any:
			s := make([]any, len(typed))
			copy(s, typed)
			dst[k] = s
		default:
			dst[k] = v
		}
	}
	return dst
}

func resolveCodexAuthDiskPath(cfg *config.Config, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", nil
	}
	var candidates []string
	if len(auth.Attributes) > 0 {
		if p := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributePath]); p != "" {
			candidates = append(candidates, p)
		}
		if s := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeSource]); s != "" && !strings.Contains(s, ":") {
			candidates = append(candidates, s)
		}
	}
	for _, name := range []string{strings.TrimSpace(auth.FileName), strings.TrimSpace(auth.ID)} {
		if name == "" {
			continue
		}
		if filepath.IsAbs(name) {
			candidates = append(candidates, name)
		} else if cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
			candidates = append(candidates, filepath.Join(strings.TrimSpace(cfg.AuthDir), name))
		}
	}
	for _, candidate := range candidates {
		info, errStat := os.Stat(candidate)
		if errStat != nil {
			if os.IsNotExist(errStat) {
				continue
			}
			return "", fmt.Errorf("codex executor: stat credential file %s: %w", candidate, errStat)
		}
		if !info.IsDir() {
			canonical, errCanonical := filepath.EvalSymlinks(candidate)
			if errCanonical != nil {
				return "", fmt.Errorf("codex executor: resolve credential path: %w", errCanonical)
			}
			return filepath.Abs(canonical)
		}
	}
	return "", nil
}

func (e *CodexExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("codex executor: refresh called")
	var cfg *config.Config
	if e != nil {
		cfg = e.cfg
	}
	homeEnabled := cfg != nil && cfg.Home.Enabled
	if auth == nil {
		if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, cfg, auth); handled {
			return refreshed, err
		}
		return nil, statusErr{code: 500, msg: "codex executor: auth is nil"}
	}

	diskPath, errPath := resolveCodexAuthDiskPath(cfg, auth)
	if errPath != nil {
		return nil, errPath
	}
	if diskPath != "" {
		var outAuth *cliproxyauth.Auth
		errLock := codexauth.WithFileLock(diskPath, func() error {
			var errInner error
			outAuth, errInner = e.refreshLocked(ctx, auth, diskPath, homeEnabled)
			return errInner
		})
		return outAuth, errLock
	}
	return e.refreshLocked(ctx, auth, "", homeEnabled)
}

func (e *CodexExecutor) refreshLocked(ctx context.Context, auth *cliproxyauth.Auth, diskPath string, homeEnabled bool) (*cliproxyauth.Auth, error) {
	var cfg *config.Config
	if e != nil {
		cfg = e.cfg
	}
	beforeRefresh := auth.Clone()
	auth.CodexRefreshPatch = nil
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}

	now := time.Now()
	initial := cliproxyauth.CodexGrantRefreshPlan(auth, now, cliproxyauth.CodexGrantRefreshOptions{ManagedByHome: homeEnabled})
	explicitUnscheduled := !initial.Outer && !initial.SIWC && !initial.RejectedOuter && !initial.RejectedSIWC

	diskRotatedOuter := false
	pluginOverrodeDiskAPIKey := codexPluginOverrodeDiskAPIKey(auth)
	diskRotatedSIWC := false
	var diskBaseline map[string]any
	if diskPath != "" {
		existingBytes, errRead := os.ReadFile(diskPath)
		if errRead != nil {
			return nil, fmt.Errorf("codex executor: read credential file %s: %w", diskPath, errRead)
		}
		var diskMap map[string]any
		if errUnmarshal := json.Unmarshal(existingBytes, &diskMap); errUnmarshal != nil || len(diskMap) == 0 {
			return nil, fmt.Errorf("codex executor: invalid credential JSON in %s: %w", diskPath, errUnmarshal)
		}
		if !pluginOverrodeDiskAPIKey && codexauth.IsAPIKeyOnlyMetadata(diskMap) {
			return nil, fmt.Errorf("codex executor: credential %s is configured as api_key auth", diskPath)
		}
		diskBaseline = cloneSIWCMap(diskMap)
		if siwcSub, okSub := diskMap["siwc"].(map[string]any); okSub {
			diskBaseline["siwc"] = cloneSIWCMap(siwcSub)
		}
		inOuterRef := firstNonEmptyCodexMetaString(auth.Metadata, "refresh_token", "refreshToken")
		inOuterAcc := firstNonEmptyCodexMetaString(auth.Metadata, "access_token", "accessToken")
		diskOuterRef := firstNonEmptyCodexMetaString(diskMap, "refresh_token", "refreshToken")
		diskOuterAcc := firstNonEmptyCodexMetaString(diskMap, "access_token", "accessToken")
		if (diskOuterRef != "" && diskOuterRef != inOuterRef) ||
			(diskOuterAcc != "" && diskOuterAcc != inOuterAcc) {
			diskRotatedOuter = true
			codexauth.ReplaceOuterCredentialsFromDisk(auth.Metadata, diskMap)
			for _, key := range []string{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"} {
				delete(auth.Attributes, key)
			}
			auth.LastRefreshedAt = cliproxyauth.ReconcileLastRefreshedAt(beforeRefresh, auth, true)
		}
		diskSIWC, _ := diskMap["siwc"].(map[string]any)
		inSIWC, _ := auth.Metadata["siwc"].(map[string]any)
		if len(diskSIWC) > 0 {
			inSIWCRef := firstNonEmptyCodexMetaString(inSIWC, "refresh_token", "refreshToken")
			inSIWCAcc := firstNonEmptyCodexMetaString(inSIWC, "access_token", "accessToken")
			diskSIWCRef := firstNonEmptyCodexMetaString(diskSIWC, "refresh_token", "refreshToken")
			diskSIWCAcc := firstNonEmptyCodexMetaString(diskSIWC, "access_token", "accessToken")
			if (diskSIWCRef != "" && diskSIWCRef != inSIWCRef) ||
				(diskSIWCAcc != "" && diskSIWCAcc != inSIWCAcc) {
				diskRotatedSIWC = true
				auth.Metadata["siwc"] = cloneSIWCMap(diskSIWC)
			}
		}
		if diskUse, hasDiskUse := diskMap["use_siwc"]; hasDiskUse {
			auth.Metadata["use_siwc"] = diskUse
		}
	}

	var outerRefreshToken string
	var existingSIWC map[string]any
	var siwcRefreshToken string
	var preservedUseSIWC any
	hasPreservedUseSIWC := false

	if v, ok := auth.Metadata["refresh_token"].(string); ok && strings.TrimSpace(v) != "" {
		outerRefreshToken = strings.TrimSpace(v)
	}
	if v, exists := auth.Metadata["use_siwc"]; exists {
		preservedUseSIWC = v
		hasPreservedUseSIWC = true
	}
	if siwcRaw, ok := auth.Metadata["siwc"].(map[string]any); ok && len(siwcRaw) > 0 {
		existingSIWC = cloneSIWCMap(siwcRaw)
		if v, okStr := existingSIWC["refresh_token"].(string); okStr {
			siwcRefreshToken = strings.TrimSpace(v)
		}
	}

	plan := cliproxyauth.CodexGrantRefreshPlan(auth, now, cliproxyauth.CodexGrantRefreshOptions{
		ManagedByHome: homeEnabled, Force: cliproxyauth.IsForceRefreshContext(ctx), Explicit: explicitUnscheduled,
		RotatedOuter: diskRotatedOuter, RotatedSIWC: diskRotatedSIWC,
	})
	// A legacy refreshToken can make the scheduler request a check, but local
	// acquisition only uses refresh_token from the authoritative post-lock read.
	if !homeEnabled && outerRefreshToken == "" {
		plan.Outer, plan.RejectedOuter = false, false
	}
	needOuter, needSIWC := plan.Outer, plan.SIWC
	forwardSIWC := homeEnabled && needSIWC && siwcRefreshToken == ""

	if !needOuter && !needSIWC {
		if !diskRotatedOuter && !diskRotatedSIWC && (plan.RejectedOuter || plan.RejectedSIWC) {
			if auth.RefreshError != nil {
				return nil, auth.RefreshError
			}
			return nil, statusErr{code: http.StatusUnauthorized, msg: "codex executor: refresh token is invalid; sign-in required"}
		}
		// A skipped refresh must not verify renewal or clear access-token rejection.
		patch := codexauth.NewCredentialRefreshPatchWithDiskBaseline(beforeRefresh.Metadata, diskBaseline, auth.Metadata, diskRotatedOuter, diskRotatedSIWC)
		patch.SetUpstreamRefreshed(false)
		patch.SetAllowDiskAPIKeyMetadata(pluginOverrodeDiskAPIKey)
		auth.CodexRefreshPatch = patch
		if storage, ok := auth.Storage.(*codexauth.CodexTokenStorage); ok && storage != nil {
			clonedStorage := *storage
			clonedStorage.RefreshPatch = patch
			auth.Storage = &clonedStorage
		}
		return auth, nil
	}

	svc := codexauth.NewCodexAuthWithProxyURL(cfg, auth.ProxyURL)
	if diskPath != "" && (cfg == nil || cfg.AuthDir == "") {
		svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: filepath.Dir(diskPath)})
	}
	store := sdkauth.GetTokenStore()
	if _, isFileStore := store.(*sdkauth.FileTokenStore); !isFileStore {
		if journal, okJournal := store.(codexauth.RefreshJournal); okJournal {
			svc.SetRefreshJournal(journal)
		}
	}

	outerRefreshed := false
	var outerErr error
	siwcRefreshed := false
	var siwcErr error

	// Execute refreshes sequentially so outer and SIWC never race on the same credential state.
	if needOuter || forwardSIWC {
		if homeEnabled {
			if refreshed, handled, errHome := helps.RefreshAuthViaHome(ctx, cfg, auth); handled {
				if errHome != nil {
					outerErr = errHome
				} else if refreshed != nil {
					outerRefreshed = needOuter
					if refreshed.ID != "" {
						auth.ID = refreshed.ID
					}
					if refreshed.Provider != "" {
						auth.Provider = refreshed.Provider
					}
					auth.Index = refreshed.Index
					if refreshed.Metadata != nil {
						for k, val := range refreshed.Metadata {
							if k == "siwc" || k == "use_siwc" {
								continue
							}
							auth.Metadata[k] = val
						}
						if homeSIWC, okSIWC := refreshed.Metadata["siwc"].(map[string]any); okSIWC && len(homeSIWC) > 0 {
							if codexSIWCAccessToken(refreshed) != "" && (forwardSIWC || codexSIWCAccessToken(refreshed) != codexSIWCAccessToken(beforeRefresh)) {
								existingSIWC = cloneSIWCMap(homeSIWC)
								siwcRefreshed = true
								needSIWC = false
							}
						}
					}
					if len(refreshed.Attributes) > 0 {
						clonedAttributes := make(map[string]string, len(auth.Attributes)+len(refreshed.Attributes))
						for k, v := range auth.Attributes {
							clonedAttributes[k] = v
						}
						for k, v := range refreshed.Attributes {
							clonedAttributes[k] = v
						}
						auth.Attributes = clonedAttributes
					}
				}
			}
		} else {
			outerRefreshed, outerErr = sdkauth.RefreshCodexOuter(ctx, svc, auth, outerRefreshToken)
		}
	}

	if needSIWC && !forwardSIWC {
		updated, err := sdkauth.RefreshCodexSIWC(ctx, svc, existingSIWC)
		siwcErr = err
		if err == nil {
			existingSIWC = updated
			siwcRefreshed = true
		}
	}

	// Always preserve use_siwc and siwc fields on both Metadata and Storage.
	if hasPreservedUseSIWC {
		auth.Metadata["use_siwc"] = preservedUseSIWC
	}
	if len(existingSIWC) > 0 {
		auth.Metadata["siwc"] = cloneSIWCMap(existingSIWC)
	}
	if storage, ok := auth.Storage.(*codexauth.CodexTokenStorage); ok && storage != nil {
		clonedStorage := *storage
		if hasPreservedUseSIWC {
			if b, okBool := preservedUseSIWC.(bool); okBool {
				clonedStorage.UseSIWC = &b
			}
		}
		if len(existingSIWC) > 0 {
			clonedStorage.SIWC = cloneSIWCMap(existingSIWC)
		}
		auth.Storage = &clonedStorage
	}

	if !outerRefreshed && !siwcRefreshed && !diskRotatedOuter && !diskRotatedSIWC {
		if errCombined := codexauth.NewPartitionRefreshError(outerErr, siwcErr); errCombined != nil {
			return nil, errCombined
		}
		return nil, fmt.Errorf("codex executor: refresh failed")
	}
	if outerErr != nil {
		log.Warnf("codex executor: SIWC token refreshed but outer token refresh failed for %s: %v", auth.ID, outerErr)
	}
	if siwcErr != nil {
		log.Warnf("codex executor: outer token refreshed but SIWC token refresh failed for %s: %v", auth.ID, siwcErr)
	}

	patch := codexauth.NewCredentialRefreshPatchWithDiskBaseline(beforeRefresh.Metadata, diskBaseline, auth.Metadata, outerRefreshed || diskRotatedOuter, siwcRefreshed || diskRotatedSIWC)
	patch.SetUpstreamRefreshed(outerRefreshed || siwcRefreshed)
	patch.SetPartitionErrors(outerErr, siwcErr)
	patch.SetAllowDiskAPIKeyMetadata(pluginOverrodeDiskAPIKey)
	auth.CodexRefreshPatch = patch
	if storage, ok := auth.Storage.(*codexauth.CodexTokenStorage); ok && storage != nil {
		clonedStorage := *storage
		clonedStorage.RefreshPatch = patch
		auth.Storage = &clonedStorage
	}
	if diskPath != "" {
		latestBytes, errReadLatest := os.ReadFile(diskPath)
		if errReadLatest != nil {
			return auth, fmt.Errorf("codex executor: re-read credential file %s before write: %w", diskPath, errReadLatest)
		}
		var latestDisk map[string]any
		if errUnmarshal := json.Unmarshal(latestBytes, &latestDisk); errUnmarshal != nil || len(latestDisk) == 0 {
			return auth, fmt.Errorf("codex executor: invalid credential JSON in %s before write: %w", diskPath, errUnmarshal)
		}
		if !pluginOverrodeDiskAPIKey && codexauth.IsAPIKeyOnlyMetadata(latestDisk) {
			return nil, fmt.Errorf("codex executor: credential %s switched to api_key auth during refresh", diskPath)
		}
		mergedDisk := patch.Apply(latestDisk)
		if errWrite := codexauth.WriteJSONFileAtomic(diskPath, mergedDisk); errWrite != nil {
			return auth, fmt.Errorf("codex executor: persist refreshed credentials to %s: %w", diskPath, errWrite)
		}
		auth.Metadata = mergedDisk
	}
	if siwcRefreshed {
		log.Debug("SIWC token renewal completed")
	}
	return auth, nil
}

func firstNonEmptyCodexMetaString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v, ok := m[key].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func codexPluginOverrodeDiskAPIKey(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.AuthKind() != cliproxyauth.AuthKindOAuth {
		return false
	}
	if codexauth.IsAPIKeyOnlyMetadata(auth.Metadata) {
		return true
	}
	return auth.Attributes != nil && strings.EqualFold(strings.TrimSpace(auth.Attributes["plugin_oauth_override"]), "true")
}

func codexCreds(a *cliproxyauth.Auth) (apiKey, baseURL string) {
	return codexCredsForRequest(context.Background(), a)
}

func codexCredsForRequest(ctx context.Context, a *cliproxyauth.Auth, clientHeaders ...http.Header) (apiKey, baseURL string) {
	if a == nil {
		return "", ""
	}
	if a.Attributes != nil {
		baseURL = a.Attributes["base_url"]
	}
	if codexUseSIWCForRequest(ctx, a, clientHeaders...) {
		apiKey = codexSIWCAccessToken(a)
		if strings.TrimSpace(baseURL) == "" {
			baseURL = defaultOpenAISIWCBaseURL
		}
		return
	}
	if a.Attributes != nil {
		apiKey = a.Attributes["api_key"]
	}
	if apiKey == "" && a.Metadata != nil {
		if v, ok := a.Metadata["access_token"].(string); ok {
			apiKey = v
		}
	}
	return
}

func (e *CodexExecutor) resolveCodexConfig(auth *cliproxyauth.Auth) *config.CodexKey {
	if e == nil {
		return nil
	}
	return resolveCodexKeyConfig(e.cfg, auth)
}

func resolveCodexKeyConfig(cfg *config.Config, auth *cliproxyauth.Auth) *config.CodexKey {
	if auth == nil || cfg == nil {
		return nil
	}
	if !cliproxyauth.IsConfigAPIKeyAuth(auth) && auth.AuthSourceKind() != "" {
		return nil
	}
	var attrKey, attrBase string
	if auth.Attributes != nil {
		attrKey = strings.TrimSpace(auth.Attributes["api_key"])
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
		if index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeConfigIndex])); errIndex == nil && index >= 0 && index < len(cfg.CodexKey) {
			entry := &cfg.CodexKey[index]
			cfgKey := strings.TrimSpace(entry.APIKey)
			cfgBase := strings.TrimSpace(entry.BaseURL)
			if (attrKey == "" || strings.EqualFold(cfgKey, attrKey)) && (attrBase == "" || strings.EqualFold(cfgBase, attrBase)) {
				return entry
			}
		}
	}
	for i := range cfg.CodexKey {
		entry := &cfg.CodexKey[i]
		cfgKey := strings.TrimSpace(entry.APIKey)
		cfgBase := strings.TrimSpace(entry.BaseURL)
		if attrKey != "" && attrBase != "" {
			if strings.EqualFold(cfgKey, attrKey) && strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
			continue
		}
		if attrKey != "" && strings.EqualFold(cfgKey, attrKey) {
			if cfgBase == "" || strings.EqualFold(cfgBase, attrBase) {
				return entry
			}
		}
		if attrKey == "" && attrBase != "" && strings.EqualFold(cfgBase, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.CodexKey {
			entry := &cfg.CodexKey[i]
			if strings.EqualFold(strings.TrimSpace(entry.APIKey), attrKey) {
				return entry
			}
		}
	}
	return nil
}

func (e *CodexExecutor) resolveCodexModelIsCompat(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, baseModel string) bool {
	if modelInfo, ok := cliproxyauth.ResolvedModelInfo(req); ok && modelInfo != nil {
		return modelInfo.IsCompat
	}
	entry := e.resolveCodexConfig(auth)
	if entry != nil && len(entry.Models) > 0 {
		requested := strings.TrimSpace(req.Model)
		target := strings.TrimSpace(baseModel)
		for i := range entry.Models {
			name := strings.TrimSpace(entry.Models[i].Name)
			alias := strings.TrimSpace(entry.Models[i].Alias)
			if (target != "" && (strings.EqualFold(name, target) || strings.EqualFold(alias, target))) ||
				(requested != "" && (strings.EqualFold(name, requested) || strings.EqualFold(alias, requested))) {
				return entry.Models[i].IsCompat
			}
		}
		return false
	}
	if cliproxyauth.CodexAPIKeyModelIsCompat(e.cfg, auth, baseModel) || cliproxyauth.CodexAPIKeyModelIsCompat(e.cfg, auth, req.Model) {
		return true
	}
	return false
}
