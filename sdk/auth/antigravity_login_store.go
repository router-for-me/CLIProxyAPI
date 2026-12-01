package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var (
	antigravityLoginSaveMu      sync.Mutex
	errAntigravityLoginRecovery = errors.New("antigravity: existing credential identity is ambiguous or cannot be verified; use explicit credential recovery")
)

type antigravityManagedSaveKey struct{}
type antigravityLegacyProofKey struct{}

type antigravityLegacyProof struct {
	id, accessToken string
}

func (m *Manager) saveAntigravityLogin(ctx context.Context, cfg *config.Config, record *coreauth.Auth, proxy string) (*coreauth.Auth, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	antigravityLoginSaveMu.Lock()
	defer antigravityLoginSaveMu.Unlock()

	if setter, ok := m.store.(interface{ SetBaseDir(string) }); ok && cfg != nil {
		setter.SetBaseDir(cfg.AuthDir)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, antigravity.OAuthLoginTimeout)
	defer cancel()
	identity := antigravity.NewAntigravityAuth(cfg, nil)
	preparedCtx, errPrepare := prepareAntigravityLoginSave(lookupCtx, m.store, record, identity.FetchLoginIdentity)
	if errPrepare != nil {
		return nil, "", errPrepare
	}
	applyLoginProxyToRecord(record, proxy)
	if errCtx := preparedCtx.Err(); errCtx != nil {
		return nil, "", errCtx
	}
	// The credential lookup deadline must not become a persistence deadline.
	ctx = context.WithValue(ctx, antigravityManagedSaveKey{}, true)
	if proof, ok := preparedCtx.Value(antigravityLegacyProofKey{}).(antigravityLegacyProof); ok {
		ctx = context.WithValue(ctx, antigravityLegacyProofKey{}, proof)
	}
	path, errSave := m.store.Save(coreauth.WithAuthCreationIntent(ctx), record)
	return record, path, errSave
}

func prepareAntigravityLoginSave(ctx context.Context, store coreauth.Store, record *coreauth.Auth, fetchIdentity func(context.Context, string) (string, string, error)) (context.Context, error) {
	binding := metadataStringValue(record.Metadata, antigravity.LoginAccountBindingKey)
	if binding == "" {
		return ctx, errAntigravityLoginRecovery
	}
	entries, errList := store.List(ctx)
	if errList != nil {
		// A fresh file store need not create its auth directory before login.
		fileStore, isFileStore := store.(*FileTokenStore)
		var pathErr *os.PathError
		if !isFileStore || !errors.As(errList, &pathErr) || !os.IsNotExist(pathErr) || pathErr.Path != fileStore.baseDirSnapshot() {
			return ctx, fmt.Errorf("%w: could not enumerate stored credentials", errAntigravityLoginRecovery)
		}
	}
	email := antigravity.NormalizeCredentialEmail(metadataStringValue(record.Metadata, "email"))
	legacyName := antigravity.CredentialFileName(email)
	var previous *coreauth.Auth
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		name := entry.FileName
		if name == "" {
			name = entry.ID
		}
		sameName := strings.EqualFold(name, record.FileName) || strings.EqualFold(entry.ID, record.ID)
		legacySlot := legacyName != "" && strings.EqualFold(filepath.Base(name), legacyName)
		isAntigravity := strings.EqualFold(strings.TrimSpace(entry.Provider), "antigravity")
		if !isAntigravity && !sameName && !legacySlot {
			continue
		}
		oldBinding := metadataStringValue(entry.Metadata, antigravity.LoginAccountBindingKey)
		sameEmail := email != "" && strings.EqualFold(email, antigravity.NormalizeCredentialEmail(metadataStringValue(entry.Metadata, "email")))
		if !sameName && !legacySlot && oldBinding != binding && !(isAntigravity && oldBinding == "" && sameEmail) {
			continue
		}
		if !isAntigravity || previous != nil || !filepath.IsLocal(name) || (oldBinding != "" && oldBinding != binding) {
			return ctx, errAntigravityLoginRecovery
		}
		if oldBinding == "" {
			// Email and filename only locate a possible match. Prove ownership
			// using the legacy bearer at Google's fixed, non-redirecting userInfo.
			if raw, present := entry.Metadata[antigravity.LoginAccountBindingKey]; present && raw != "" {
				return ctx, errAntigravityLoginRecovery
			}
			oldAccess := coreauth.AntigravityAccessToken(entry)
			if oldAccess == "" || sameName || fetchIdentity == nil {
				return ctx, errAntigravityLoginRecovery
			}
			if fileStore, ok := store.(*FileTokenStore); ok {
				oldMetadata, errRead := antigravity.ReadLoginCredentialFile(filepath.Join(fileStore.baseDirSnapshot(), name))
				if errRead != nil || coreauth.AntigravityAccessToken(&coreauth.Auth{Metadata: oldMetadata}) != oldAccess {
					return ctx, errAntigravityLoginRecovery
				}
			}
			_, oldSubject, errIdentity := fetchIdentity(ctx, oldAccess)
			if errIdentity != nil || antigravity.LoginAccountBinding(oldSubject) != binding {
				return ctx, errAntigravityLoginRecovery
			}
			ctx = context.WithValue(ctx, antigravityLegacyProofKey{}, antigravityLegacyProof{id: entry.ID, accessToken: oldAccess})
		}
		previous = entry
	}
	if previous != nil {
		if value, hasDisabled := previous.Metadata["disabled"]; hasDisabled {
			if _, ok := value.(bool); !ok {
				return ctx, errAntigravityLoginRecovery
			}
		}
		record.ID, record.FileName = previous.ID, previous.FileName
		if record.FileName == "" {
			record.FileName = previous.ID
		}
		coreauth.MergeExistingAuthMetadata(record, previous.Metadata)
		if record.Disabled || previous.Disabled || previous.Status == coreauth.StatusDisabled {
			record.Status = coreauth.StatusDisabled
			record.Disabled = true
			record.Metadata["disabled"] = true
		}
		record.ProxyURL = metadataStringValue(record.Metadata, "proxy_url")
		if record.ProxyURL == "" && previous.ProxyURL != "" {
			applyLoginProxyToRecord(record, previous.ProxyURL)
		}
	}
	if metadataStringValue(record.Metadata, "paid_tier") == "" {
		delete(record.Metadata, "paid_tier")
	}
	return ctx, nil
}
