package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	xaiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/xai"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// PatchAuthFileStatus toggles the disabled state of an auth file
func (h *Handler) PatchAuthFileStatus(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req struct {
		Name      string `json:"name"`
		AuthIndex string `json:"auth_index"`
		Disabled  *bool  `json:"disabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), gin.H{"error": "invalid request body"})
		return
	}

	name := strings.TrimSpace(req.Name)
	authIndex := strings.TrimSpace(req.AuthIndex)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if req.Disabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "disabled is required"})
		return
	}

	h.authStatusMu.Lock()
	locked := true
	defer func() {
		if locked {
			h.authStatusMu.Unlock()
		}
	}()

	ctx := c.Request.Context()

	targetAuth, _ := h.lookupAuthFile(name, authIndex)
	if targetAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if coreauth.IsPluginVirtualAuth(targetAuth) {
		// Allow status changes only when targeting the source auth file name, matching delete semantics.
		// Expanded virtual project auths still cannot be modified independently.
		if !isPluginVirtualSourceDelete(name, targetAuth) {
			c.JSON(http.StatusConflict, gin.H{"error": errPluginVirtualAuth.Error()})
			return
		}
		hookAuths, errPatch := h.patchPluginVirtualSourceStatus(ctx, targetAuth, *req.Disabled)
		if errPatch != nil {
			status := http.StatusInternalServerError
			if errors.Is(errPatch, errAuthFileNotFound) || os.IsNotExist(errPatch) {
				status = http.StatusNotFound
			}
			c.JSON(status, gin.H{"error": errPatch.Error()})
			return
		}
		locked = false
		h.authStatusMu.Unlock()
		if errHook := h.invokePostAuthPersistHooks(ctx, hookAuths); errHook != nil {
			log.Errorf("post-auth persist hook failed for plugin virtual source status update on %s: %v", targetAuth.ID, errHook)
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to synchronize plugin virtual auth: %v", errHook)})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": *req.Disabled})
		return
	}

	if coreauth.IsConfigAPIKeyAuth(targetAuth) {
		h.mu.Lock()
		handled, errToggle := toggleConfigAPIKeyExcludedAll(h.cfg, targetAuth, *req.Disabled)
		if errToggle != nil {
			h.mu.Unlock()
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update config api key: %v", errToggle)})
			return
		}
		if !handled {
			h.mu.Unlock()
			c.JSON(http.StatusNotFound, gin.H{"error": "config api key entry not found"})
			return
		}
		cfgSnapshot, okSnapshot := h.saveConfigAndSnapshotLocked(c)
		h.mu.Unlock()
		if !okSnapshot {
			return
		}
		h.reloadConfigAfterManagementSave(ctx, cfgSnapshot)
		if h.tokenStore != nil {
			_ = h.tokenStore.Delete(ctx, targetAuth.ID)
		}
		c.JSON(http.StatusOK, gin.H{
			"status":           "ok",
			"disabled":         *req.Disabled,
			"via":              "config:excluded-models",
			"excluded_pattern": configAPIKeyDisablePattern,
		})
		return
	}

	updatedAuth, committed, errModify := h.authManager.Modify(ctx, targetAuth.ID, targetAuth.RegistrationEpoch, func(current *coreauth.Auth) error {
		applyAuthDisabledState(current, *req.Disabled)
		return nil
	})
	if errModify != nil {
		if errors.Is(errModify, coreauth.ErrCodexAuthKindConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errModify)})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errModify)})
		return
	}
	if !committed || updatedAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	locked = false
	h.authStatusMu.Unlock()
	if errHook := h.invokePostAuthPersistHooks(ctx, []*coreauth.Auth{updatedAuth}); errHook != nil {
		log.Errorf("post-auth persist hook failed for status update on %s: %v", targetAuth.ID, errHook)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to synchronize auth runtime: %v", errHook)})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok", "disabled": *req.Disabled})
}

// patchPluginVirtualSourceStatus toggles disabled on a plugin multi-auth source file and all
// runtime auths expanded from it. Virtual project children cannot be toggled independently.
func (h *Handler) patchPluginVirtualSourceStatus(ctx context.Context, targetAuth *coreauth.Auth, disabled bool) ([]*coreauth.Auth, error) {
	if h == nil || h.authManager == nil || targetAuth == nil {
		return nil, fmt.Errorf("core auth manager unavailable")
	}
	sourcePath := strings.TrimSpace(authAttribute(targetAuth, coreauth.AttributeVirtualSource))
	if sourcePath == "" {
		sourcePath = strings.TrimSpace(authAttribute(targetAuth, "path"))
	}
	if sourcePath == "" {
		return nil, errPluginVirtualAuth
	}
	if errWrite := setSourceAuthFileDisabled(sourcePath, disabled); errWrite != nil {
		if os.IsNotExist(errWrite) {
			return nil, errAuthFileNotFound
		}
		return nil, fmt.Errorf("failed to update source auth file: %w", errWrite)
	}
	now := time.Now()
	hookAuths := make([]*coreauth.Auth, 0)
	for _, auth := range h.authManager.List() {
		if auth == nil {
			continue
		}
		if !sameAuthFilePath(authAttribute(auth, "path"), sourcePath) &&
			!sameAuthFilePath(authAttribute(auth, coreauth.AttributeVirtualSource), sourcePath) {
			continue
		}
		updated, committed, errUpdate := h.authManager.Modify(ctx, auth.ID, auth.RegistrationEpoch, func(current *coreauth.Auth) error {
			applyAuthDisabledState(current, disabled)
			current.UpdatedAt = now
			return nil
		})
		if errUpdate != nil {
			return nil, fmt.Errorf("failed to update auth %s: %w", auth.ID, errUpdate)
		}
		if !committed || updated == nil {
			continue
		}
		hookAuths = append(hookAuths, updated)
	}
	return hookAuths, nil
}

func (h *Handler) invokePostAuthPersistHooks(ctx context.Context, auths []*coreauth.Auth) error {
	if h == nil || h.postAuthPersistHook == nil {
		return nil
	}
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errHook := h.postAuthPersistHook(ctx, auth); errHook != nil {
			return errHook
		}
	}
	return nil
}

func setSourceAuthFileDisabled(path string, disabled bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("source auth path is empty")
	}
	targetPath := path
	info, errLstat := os.Lstat(path)
	if errLstat != nil {
		return errLstat
	}
	if info.Mode()&os.ModeSymlink != 0 {
		resolvedPath, errResolve := filepath.EvalSymlinks(path)
		if errResolve != nil {
			return errResolve
		}
		targetPath = resolvedPath
	}
	data, errRead := os.ReadFile(targetPath)
	if errRead != nil {
		return errRead
	}
	metadata := make(map[string]any)
	if len(bytes.TrimSpace(data)) > 0 {
		if errUnmarshal := json.Unmarshal(data, &metadata); errUnmarshal != nil {
			return fmt.Errorf("invalid auth file: %w", errUnmarshal)
		}
	}
	if metadata == nil {
		metadata = make(map[string]any)
	}
	coreauth.NormalizeCredentialMetadata(metadata)
	metadata["disabled"] = disabled
	raw, errMarshal := json.Marshal(metadata)
	if errMarshal != nil {
		return fmt.Errorf("marshal auth file: %w", errMarshal)
	}
	if errWrite := misc.WriteFileAtomic(targetPath, raw, 0o600); errWrite != nil {
		return errWrite
	}
	return nil
}

func applyAuthDisabledState(auth *coreauth.Auth, disabled bool) {
	if auth != nil {
		sdkAuth.SetCredentialDisabled(auth, disabled)
		auth.UpdatedAt = time.Now()
	}
}

// PatchAuthFileFields updates arbitrary metadata fields of an auth file.
func (h *Handler) PatchAuthFileFields(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req map[string]json.RawMessage
	decoder := json.NewDecoder(c.Request.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&req); err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), gin.H{"error": "invalid request body"})
		return
	}

	nameRaw, ok := req["name"]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	var nameValue string
	if err := json.Unmarshal(nameRaw, &nameValue); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	name := strings.TrimSpace(nameValue)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	delete(req, "name")
	patch, errPatch := sdkAuth.ParseCredentialFieldPatch(req)
	if errPatch != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errPatch.Error()})
		return
	}

	ctx := c.Request.Context()

	// Find auth by name or ID
	var targetAuth *coreauth.Auth
	if auth, ok := h.authManager.GetByID(name); ok {
		targetAuth = auth
	} else {
		auths := h.authManager.List()
		for _, auth := range auths {
			if auth.FileName == name {
				targetAuth = auth
				break
			}
		}
	}

	// Config-sourced credentials are managed through config endpoints, not as auth files.
	if targetAuth == nil || targetAuth.AuthSourceKind() == coreauth.AuthSourceConfig {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if coreauth.IsPluginVirtualAuth(targetAuth) {
		c.JSON(http.StatusConflict, gin.H{"error": errPluginVirtualAuth.Error()})
		return
	}

	var enableBlue *bool
	if c.GetBool(ConfigV8ContextKey) {
		enableBlue, errPatch = patch.DaybreakBlue()
		if errPatch != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": errPatch.Error()})
			return
		}
	}
	errDaybreakUnavailable := errors.New("Daybreak Blue eligibility could not be confirmed for this credential")
	errDaybreakChanged := errors.New("Daybreak Blue eligibility changed. Reopen the credential settings and try again")
	modifyCtx, patchIntent := coreauth.WithCodexFieldPatchIntent(ctx)
	patchIntent.ExplicitRefreshKeys = patch.ExplicitRefreshTimestampKeys()
	patchIntent.ExplicitOuterKeys = patch.ExplicitCodexOuterKeys()
	if enableBlue != nil {
		modifyCtx = coreauth.WithDaybreakPreferenceEdit(modifyCtx, targetAuth.Metadata)
	}
	updatedAuth, committed, errModify := h.authManager.Modify(modifyCtx, targetAuth.ID, targetAuth.RegistrationEpoch, func(current *coreauth.Auth) error {
		if enableBlue != nil {
			revision := current.ActiveCodexCatalog(time.Now()).BlueRevision()
			if revision == "" {
				return errDaybreakUnavailable
			}
			// Require the specific eligibility shown in the drawer, even when
			// a new account has since become eligible at the same file path.
			if tags := c.Request.Header.Values("If-Match"); len(tags) != 1 || strings.TrimSpace(tags[0]) != `"`+revision+`"` {
				return errDaybreakChanged
			}
		}
		var beforeMeta map[string]any
		isCodex := strings.EqualFold(strings.TrimSpace(current.Provider), "codex")
		if isCodex {
			beforeMeta = coreauth.CloneMetadata(current.Metadata)
		}
		patch.Apply(current)
		if enableBlue != nil && !codex.SameDaybreakOwner(targetAuth.Metadata, current.Metadata) {
			return errDaybreakUnavailable
		}
		if isCodex {
			patchIntent.ConfigureFromPatch(beforeMeta, current.Metadata, len(patchIntent.ExplicitOuterKeys) > 0)
		}
		current.UpdatedAt = time.Now()
		return nil
	})
	if errors.Is(errModify, errDaybreakChanged) {
		c.JSON(http.StatusPreconditionFailed, gin.H{"error": errModify.Error()})
		return
	}
	if enableBlue != nil && (errors.Is(errModify, coreauth.ErrCodexCredentialChanged) || errors.Is(errModify, coreauth.ErrCodexAuthKindConflict)) {
		// A different login or settings edit may have reached disk before the watcher ran.
		// Adopt its actual settings without writing the rejected edit back.
		if path := authAttribute(targetAuth, "path"); path != "" {
			if errReload := h.reloadAuthFileV8(ctx, path); errReload != nil {
				log.Debug("codex: credential unavailable after a conflicting settings save")
			}
		}
		c.JSON(http.StatusConflict, gin.H{"error": "Credential changed. Reopen the credential settings and try again"})
		return
	}
	if errors.Is(errModify, errDaybreakUnavailable) {
		c.JSON(http.StatusConflict, gin.H{"error": errModify.Error()})
		return
	}
	if errModify != nil {
		if errors.Is(errModify, coreauth.ErrCodexAuthKindConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errModify)})
			return
		}
		if enableBlue != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save Daybreak Blue settings"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("failed to update auth: %v", errModify)})
		return
	}
	if !committed || updatedAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if h.postAuthPersistHook != nil {
		if errHook := h.postAuthPersistHook(ctx, updatedAuth); errHook != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("post-auth persist hook failed: %v", errHook)})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) removeAuth(ctx context.Context, id string) {
	if h == nil || h.authManager == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if _, ok := h.authManager.GetByID(id); ok {
		h.authManager.Remove(ctx, id)
		return
	}
	authID := h.authIDForPath(id)
	if authID == "" {
		return
	}
	h.authManager.Remove(ctx, authID)
}

func (h *Handler) removeAuthsForPath(ctx context.Context, path string, fallbackID string) {
	if h == nil || h.authManager == nil {
		return
	}
	removed := false
	for _, auth := range h.authManager.List() {
		if auth == nil {
			continue
		}
		if sameAuthFilePath(authAttribute(auth, "path"), path) || sameAuthFilePath(authAttribute(auth, coreauth.AttributeVirtualSource), path) {
			h.removeAuth(ctx, auth.ID)
			removed = true
		}
	}
	if removed {
		return
	}
	if strings.TrimSpace(fallbackID) != "" {
		h.removeAuth(ctx, fallbackID)
		return
	}
	h.removeAuth(ctx, path)
}

func sameAuthFilePath(left, right string) bool {
	left = cleanAuthFilePath(left)
	right = cleanAuthFilePath(right)
	if left == "" || right == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func cleanAuthFilePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if abs, errAbs := filepath.Abs(path); errAbs == nil && strings.TrimSpace(abs) != "" {
		path = abs
	}
	return filepath.Clean(path)
}

func (h *Handler) deleteTokenRecord(ctx context.Context, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("auth path is empty")
	}
	store := h.tokenStoreWithBaseDir()
	if store == nil {
		return fmt.Errorf("token store unavailable")
	}
	return store.Delete(ctx, path)
}

func (h *Handler) tokenStoreWithBaseDir() coreauth.Store {
	if h == nil {
		return nil
	}
	store := h.tokenStore
	if store == nil {
		store = sdkAuth.GetTokenStore()
		h.tokenStore = store
	}
	if cfg := h.configSnapshot(); cfg != nil {
		if dirSetter, ok := store.(interface{ SetBaseDir(string) }); ok {
			dirSetter.SetBaseDir(cfg.AuthDir)
		}
	}
	return store
}

func (h *Handler) mergeExistingAuthFileMetadata(record *coreauth.Auth) {
	if h == nil || record == nil {
		return
	}
	var existingMap map[string]any

	if cfg := h.configSnapshot(); cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
		fullPath := ""
		if record.Attributes != nil {
			fullPath = strings.TrimSpace(record.Attributes[coreauth.AttributePath])
		}
		if fullPath == "" {
			targetFile := coreauth.EnsureAuthJSONFileName(strings.TrimSpace(record.FileName))
			if targetFile == "" {
				targetFile = coreauth.EnsureAuthJSONFileName(strings.TrimSpace(record.ID))
			}
			if targetFile != "" {
				fullPath = filepath.Join(cfg.AuthDir, targetFile)
			}
		}
		if fullPath != "" {
			var canonicalMap map[string]any
			if raw, errRead := os.ReadFile(fullPath); errRead == nil && len(raw) > 0 {
				_ = json.Unmarshal(raw, &canonicalMap)
			}
			var legacyMap map[string]any
			if legacyPath := coreauth.LegacyExtensionlessAuthPath(record, fullPath, cfg.AuthDir, ""); legacyPath != "" {
				if legacyRaw, errLegacyRead := os.ReadFile(legacyPath); errLegacyRead == nil && len(legacyRaw) > 0 {
					_ = json.Unmarshal(legacyRaw, &legacyMap)
				}
			}
			existingMap = coreauth.OverlayAuthMetadataMaps(canonicalMap, legacyMap)
		}
	}

	if existingMap == nil && h.authManager != nil {
		if existing, ok := h.authManager.GetByID(record.ID); ok && existing != nil && existing.Metadata != nil {
			existingMap = existing.Metadata
		} else {
			for _, auth := range h.authManager.List() {
				if auth != nil && auth.FileName == record.FileName && auth.Metadata != nil {
					existingMap = auth.Metadata
					break
				}
			}
		}
	}

	if len(existingMap) > 0 {
		coreauth.MergeExistingAuthMetadata(record, existingMap)
	}
}

type targetedOAuthSaveContextKey struct{}

func withTargetedOAuthSave(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, targetedOAuthSaveContextKey{}, true)
}

func isTargetedOAuthSave(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	targeted, _ := ctx.Value(targetedOAuthSaveContextKey{}).(bool)
	return targeted
}

type antigravityLoginIdentityFetcherKey struct{}

type antigravityLoginIdentityFetcher func(context.Context, string) (string, string, error)

func withAntigravityLoginIdentityFetcher(ctx context.Context, fetcher antigravityLoginIdentityFetcher) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fetcher == nil {
		return ctx
	}
	return context.WithValue(ctx, antigravityLoginIdentityFetcherKey{}, fetcher)
}

func antigravityLoginIdentityFetcherFromContext(ctx context.Context) antigravityLoginIdentityFetcher {
	if ctx == nil {
		return nil
	}
	fetcher, _ := ctx.Value(antigravityLoginIdentityFetcherKey{}).(antigravityLoginIdentityFetcher)
	return fetcher
}

func (h *Handler) antigravityLoginIdentityFetcher(ctx context.Context, proxyURL string) antigravityLoginIdentityFetcher {
	if fetcher := antigravityLoginIdentityFetcherFromContext(ctx); fetcher != nil {
		return fetcher
	}
	cfg := h.oauthConfigWithProxy(strings.TrimSpace(proxyURL))
	if svc, ok := newAntigravityOAuthService(cfg).(antigravityLoginOAuthService); ok {
		return svc.FetchLoginIdentity
	}
	return antigravity.NewAntigravityAuth(cfg, nil).FetchLoginIdentity
}

func (h *Handler) saveTokenRecord(ctx context.Context, record *coreauth.Auth) (string, error) {
	if record == nil {
		return "", fmt.Errorf("token record is nil")
	}
	binding, _ := record.Metadata[antigravity.LoginAccountBindingKey].(string)
	isTargeted := isTargetedOAuthSave(ctx)

	var savedPath string
	var errSave error
	var legacyClaudeCredential *coreauth.Auth
	var legacyXAICredential *coreauth.Auth
	var adoptXAICredential bool

	store := h.tokenStoreWithBaseDir()
	if store == nil {
		return "", fmt.Errorf("token store unavailable")
	}
	if binding != "" && !isTargeted {
		cfg := h.configSnapshot()
		fetchIdentity := h.antigravityLoginIdentityFetcher(ctx, record.ProxyURL)
		beforeSave := func(saveCtx context.Context, prepared *coreauth.Auth) error {
			if h.authManager != nil {
				if existing, ok := h.authManager.GetByID(prepared.ID); ok && existing != nil {
					if errOwner := sdkAuth.VerifyAntigravityExistingRuntimeOwner(saveCtx, prepared, existing); errOwner != nil {
						return errOwner
					}
				}
			}
			if h.postAuthHook != nil {
				if errHook := h.postAuthHook(saveCtx, prepared); errHook != nil {
					return fmt.Errorf("post-auth hook failed: %w", errHook)
				}
			}
			return nil
		}
		savedPath, errSave = sdkAuth.SaveAntigravityLogin(ctx, store, cfg, record, "", fetchIdentity, beforeSave)
		if errSave != nil {
			return savedPath, errSave
		}
	} else {
		if binding != "" {
			path := strings.TrimSpace(record.Attributes[coreauth.AttributePath])
			if cfg := h.configSnapshot(); path == "" && cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
				path = filepath.Join(cfg.AuthDir, record.FileName)
			}
			if path != "" {
				if errOwner := antigravity.CheckLoginCredentialFile(path, record.Metadata, isTargeted); errOwner != nil {
					return "", errOwner
				}
			}
			if h.authManager != nil {
				if existing, ok := h.authManager.GetByID(record.ID); ok && existing != nil {
					if errOwner := antigravity.CheckLoginCredentialOwner(record.Metadata, existing.Metadata, isTargeted); errOwner != nil {
						return "", errOwner
					}
				}
			}
		}
		h.mergeExistingAuthFileMetadata(record)
		if binding != "" && metadataStringValue(record.Metadata, "paid_tier") == "" {
			delete(record.Metadata, "paid_tier")
		}
		if !isTargeted {
			var errLegacy error
			legacyClaudeCredential, errLegacy = claudeauth.FindMatchingLegacyCredential(ctx, store, record)
			if errLegacy != nil {
				return "", errLegacy
			}
			if legacyClaudeCredential != nil {
				coreauth.MergeExistingAuthMetadata(record, legacyClaudeCredential.Metadata)
			}
			var errLegacyXAI error
			legacyXAICredential, errLegacyXAI = xaiauth.FindMatchingLegacyCredential(ctx, store, record)
			if errLegacyXAI != nil {
				return "", errLegacyXAI
			}
		}
		adoptXAICredential = legacyXAICredential != nil &&
			strings.EqualFold(strings.TrimSpace(record.Provider), "xai") &&
			metadataStringValue(record.Metadata, "email") == "" &&
			metadataStringValue(record.Metadata, "sub") != "" &&
			metadataStringValue(legacyXAICredential.Metadata, "email") != ""
		if adoptXAICredential {
			// The upstream stopped returning the email; keep the account on its
			// richer email-named credential (richest-known name wins) so the next
			// login that returns the email finds the same file again. Renaming is
			// limited to stores that resolve the save path from the record name;
			// every built-in backend (file, git, Postgres, object) exposes the
			// SetBaseDir capability, so unknown stores keep the ordinary
			// migration instead of risking a rename they cannot honor.
			if _, isFileNameStore := store.(interface{ SetBaseDir(string) }); !isFileNameStore {
				adoptXAICredential = false
			} else if disabled, hasDisabled := record.Metadata["disabled"].(bool); hasDisabled && disabled {
				// The destination file deliberately disables this credential; renaming
				// would leave it disabled while the richer file gets deleted, losing
				// the operator's opt-out and the saved credential on re-login.
				adoptXAICredential = false
			}
		}
		if legacyXAICredential != nil {
			coreauth.MergeExistingAuthMetadata(record, legacyXAICredential.Metadata)
		}
		if adoptXAICredential {
			adoptLegacyXAIFileName(record, legacyXAICredential)
		}
		if h.postAuthHook != nil {
			if errHook := h.postAuthHook(ctx, record); errHook != nil {
				return "", fmt.Errorf("post-auth hook failed: %w", errHook)
			}
		}
		savedPath, errSave = store.Save(coreauth.WithAuthCreationIntent(ctx), record)
		if errSave != nil {
			return savedPath, errSave
		}
	}
	if legacyClaudeCredential != nil {
		if strings.TrimSpace(savedPath) == "" {
			return "", fmt.Errorf("canonical Claude credential was not persisted; legacy credential retained")
		}
		legacyID := strings.TrimSpace(legacyClaudeCredential.ID)
		if legacyID == "" {
			legacyID = strings.TrimSpace(legacyClaudeCredential.FileName)
		}
		if errDelete := store.Delete(ctx, legacyID); errDelete != nil {
			return savedPath, fmt.Errorf("canonical Claude credential saved but legacy credential cleanup failed: %w", errDelete)
		}
	}
	if legacyXAICredential != nil && !adoptXAICredential {
		if strings.TrimSpace(savedPath) == "" {
			return "", fmt.Errorf("canonical xAI credential was not persisted; legacy credential retained")
		}
		legacyID := strings.TrimSpace(legacyXAICredential.ID)
		if legacyID == "" {
			legacyID = strings.TrimSpace(legacyXAICredential.FileName)
		}
		if errDelete := store.Delete(ctx, legacyID); errDelete != nil {
			return savedPath, fmt.Errorf("canonical xAI credential saved but legacy credential cleanup failed: %w", errDelete)
		}
	}
	if h.postAuthPersistHook != nil {
		persistedRecord := record
		if data, errRead := os.ReadFile(savedPath); errRead == nil && len(data) > 0 {
			cfg := h.configSnapshot()
			authDir := filepath.Dir(savedPath)
			if cfg != nil && strings.TrimSpace(cfg.AuthDir) != "" {
				authDir = cfg.AuthDir
			}
			auths, errSynthesize := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
				Config:           cfg,
				AuthDir:          authDir,
				Now:              time.Now(),
				IDGenerator:      synthesizer.NewStableIDGenerator(),
				PluginAuthParser: h.pluginHostSnapshot(),
			}, savedPath, data)
			if errSynthesize != nil {
				return savedPath, fmt.Errorf("synthesize persisted auth failed: %w", errSynthesize)
			}
			for _, auth := range auths {
				if auth != nil && (auth.ID == record.ID || len(auths) == 1) {
					if len(auths) == 1 && strings.TrimSpace(record.ID) != "" {
						auth.ID = record.ID
					}
					if auth.LastRefreshedAt.IsZero() && !record.LastRefreshedAt.IsZero() {
						auth.LastRefreshedAt = record.LastRefreshedAt
					}
					persistedRecord = auth
					break
				}
			}
		}
		if errHook := h.postAuthPersistHook(ctx, persistedRecord); errHook != nil {
			return savedPath, fmt.Errorf("post-auth persist hook failed: %w", errHook)
		}
	} else if h.authManager != nil && strings.TrimSpace(savedPath) != "" {
		if errReg := h.registerAuthFromFileWithID(ctx, savedPath, nil, record.ID); errReg != nil {
			return savedPath, fmt.Errorf("register persisted auth failed: %w", errReg)
		}
	}
	return savedPath, nil
}

func metadataStringValue(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

// adoptLegacyXAIFileName points a subject-only xAI record at the existing
// email-named credential so the save refreshes that file in place. The token
// storage email is backfilled because SaveTokenToFile merges the record
// metadata over the serialized storage and would otherwise drop the email.
// Path attributes pointing at the superseded subject-named file are cleared
// so the store resolves the adopted name.
func adoptLegacyXAIFileName(record, legacy *coreauth.Auth) {
	legacyFileName := strings.TrimSpace(legacy.FileName)
	if legacyFileName == "" {
		legacyFileName = strings.TrimSpace(legacy.ID)
	}
	if legacyFileName == "" {
		return
	}
	oldBaseName := filepath.Base(strings.TrimSpace(record.FileName))
	if oldBaseName == "" || oldBaseName == "." {
		oldBaseName = filepath.Base(strings.TrimSpace(record.ID))
	}
	record.ID = legacyFileName
	record.FileName = legacyFileName
	if storage, ok := record.Storage.(*xaiauth.TokenStorage); ok && storage != nil {
		if email := metadataStringValue(legacy.Metadata, "email"); email != "" {
			storage.Email = email
		}
	}
	for key, value := range record.Attributes {
		if strings.TrimSpace(value) != "" && strings.EqualFold(filepath.Base(strings.TrimSpace(value)), oldBaseName) {
			delete(record.Attributes, key)
		}
	}
}
