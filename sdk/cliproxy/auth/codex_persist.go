package auth

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// IsCodexAuthRecord reports whether auth represents a Codex credential record.
func IsCodexAuthRecord(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return true
	}
	if auth.Metadata != nil {
		if t, ok := auth.Metadata["type"].(string); ok && strings.EqualFold(strings.TrimSpace(t), "codex") {
			return true
		}
	}
	if _, ok := auth.Storage.(*codex.CodexTokenStorage); ok {
		return true
	}
	return false
}

// PersistCodexAuthFile persists a Codex auth record to path using inter-process file locking,
// read-before-write merging, and scoped refresh patches when present.
// It returns handled=false when auth is not a Codex credential record.
func PersistCodexAuthFile(ctx context.Context, path string, auth *Auth) (bool, error) {
	handled, err := StageCodexAuthFile(ctx, path, auth)
	if handled && err == nil {
		auth.CommitCodexRefresh()
	}
	return handled, err
}

// CommitCodexRefresh releases the saved snapshot and acknowledges the rotation
// to other clones only if the authoritative store accepted those credentials.
func (a *Auth) CommitCodexRefresh() {
	if a == nil || a.CodexRefreshPatch == nil {
		return
	}
	a.CodexRefreshPatch.RecordPersistence(a.Metadata)
	a.CodexRefreshPatch = nil
	a.Storage = nil
}

func decodeCodexAuthFile(data []byte) (map[string]any, error) {
	var metadata map[string]any
	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, fmt.Errorf("auth filestore: invalid Codex credential JSON: %w", err)
	}
	if metadata == nil {
		return nil, fmt.Errorf("auth filestore: expected a Codex credential JSON object")
	}
	return metadata, nil
}

// StageCodexAuthFile writes a local mirror without acknowledging a pending
// rotation. Remote stores must call CommitCodexRefresh after committing it.
// ErrCodexAuthKindConflict is returned when persisting a Codex auth record
// conflicts with the current auth_kind or credential baseline on disk.
var ErrCodexAuthKindConflict = codex.ErrAuthKindMismatch

func validateCodexDiskAuthKind(ctx context.Context, authID string, diskMap, incomingMeta map[string]any) error {
	diskAPIKeyOnly := codex.IsAPIKeyOnlyMetadata(diskMap)
	incomingAPIKeyOnly := codex.IsAPIKeyOnlyMetadata(incomingMeta)
	intent := CodexFieldPatchIntentFromContext(ctx)
	if intent != nil && intent.AllowAuthKindTransition {
		if diskAPIKeyOnly != intent.ExpectedDiskAPIKeyOnly {
			return fmt.Errorf("auth filestore: %w: codex auth_kind changed on disk before field transition for %s", ErrCodexAuthKindConflict, authID)
		}
		if intent.ExpectedDiskAPIKeyOnly {
			if !codex.SameAPIKeyCredentialVersion(diskMap, intent.TransitionBaseline) {
				return fmt.Errorf("auth filestore: %w: codex api_key credential changed on disk before field transition for %s", ErrCodexAuthKindConflict, authID)
			}
		} else if !codex.SameOuterCredentialVersion(diskMap, intent.TransitionBaseline) ||
			!codex.SameSIWCCredentialVersion(diskMap, intent.TransitionBaseline) {
			return fmt.Errorf("auth filestore: %w: codex oauth credential changed on disk before field transition for %s", ErrCodexAuthKindConflict, authID)
		}
		return nil
	}
	if diskAPIKeyOnly != incomingAPIKeyOnly {
		return fmt.Errorf("auth filestore: %w for %s", ErrCodexAuthKindConflict, authID)
	}
	return nil
}

func resolveCodexDiskMergeOptions(ctx context.Context, before *Auth, diskMap, incomingMeta map[string]any) codex.CodexDiskMergeOptions {
	opts := codex.CodexDiskMergeOptions{
		ProtectBareAccessToken: HasCodexDiskOuterProtection(ctx),
	}
	if intent := CodexFieldPatchIntentFromContext(ctx); intent != nil && intent.ExplicitOuterCredentialEdit {
		if codex.SameOuterCredentialVersion(diskMap, intent.OuterBaseline) {
			opts.PreserveIncomingOuter = true
			if len(intent.ExplicitOuterKeys) > 0 {
				opts.ExplicitIncomingOuterKeys = intent.ExplicitOuterKeys
			}
		} else {
			opts.ProtectBareAccessToken = true
		}
		return opts
	}
	if before != nil && before.codexOuterBaseline != "" {
		diskFP := codex.OuterCredentialVersionDigest(diskMap)
		incomingFP := codex.OuterCredentialVersionDigest(incomingMeta)
		if incomingFP == before.codexOuterBaseline {
			if diskFP != before.codexOuterBaseline {
				opts.ProtectBareAccessToken = true
			}
		} else if diskFP == before.codexOuterBaseline {
			if !codex.HasRefreshTokenOrValidLastRefresh(diskMap) {
				opts.PreserveIncomingOuter = true
			}
		} else {
			opts.ProtectBareAccessToken = true
		}
	}
	return opts
}

func reconcileCodexPersistedLastRefresh(before, auth *Auth) {
	if before == nil || auth == nil {
		return
	}
	outerChanged := outerCredentialsChanged(before, auth)
	if outerChanged {
		clearRefreshTimestampAttributes(auth)
	}
	auth.LastRefreshedAt = ReconcileLastRefreshedAt(before, auth, outerChanged)
	auth.RecordCodexOuterBaseline()
}

func pendingCodexRefreshPatch(auth *Auth) *codex.CredentialRefreshPatch {
	if auth == nil {
		return nil
	}
	if auth.CodexRefreshPatch != nil {
		return auth.CodexRefreshPatch
	}
	if cs, ok := auth.Storage.(*codex.CodexTokenStorage); ok && cs != nil {
		return cs.RefreshPatch
	}
	return nil
}

func persistCodexMetadataLocked(ctx context.Context, path string, before, auth *Auth) error {
	auth.Metadata["disabled"] = auth.Disabled
	pendingPatch := pendingCodexRefreshPatch(auth)
	if auth.CodexRefreshPatch == nil && pendingPatch != nil {
		auth.CodexRefreshPatch = pendingPatch
	}
	return codex.WithFileLock(path, func() error {
		existing, errRead := os.ReadFile(path)
		if errRead == nil {
			diskMap, errDecode := decodeCodexAuthFile(existing)
			if errDecode != nil {
				return errDecode
			}
			if !HasAuthCreationIntent(ctx) {
				if errKind := validateCodexDiskAuthKind(ctx, auth.ID, diskMap, auth.Metadata); errKind != nil {
					return errKind
				}
				effectiveDisk := diskMap
				if pendingPatch != nil {
					intent := CodexFieldPatchIntentFromContext(ctx)
					if intent == nil || !intent.AllowAuthKindTransition {
						effectiveDisk = pendingPatch.Apply(diskMap)
						if intent != nil && intent.ExplicitOuterCredentialEdit &&
							!codex.SameOuterCredentialVersion(diskMap, intent.OuterBaseline) &&
							!codex.SameOuterCredentialVersion(effectiveDisk, intent.OuterBaseline) {
							return fmt.Errorf("auth filestore: %w: pending refresh patch conflicts with explicit field edit for %s", ErrCodexAuthKindConflict, auth.ID)
						}
					}
				}
				mergeOpts := resolveCodexDiskMergeOptions(ctx, before, effectiveDisk, auth.Metadata)
				auth.Metadata = codex.MergeCodexCredentialsFromDiskWithOptions(effectiveDisk, auth.Metadata, mergeOpts)
			}
			NormalizeCredentialMetadata(auth.Metadata)
			raw, errMarshal := json.Marshal(auth.Metadata)
			if errMarshal != nil {
				return fmt.Errorf("auth filestore: encode Codex credentials: %w", errMarshal)
			}
			if string(existing) == string(raw) {
				return nil
			}
		} else if !os.IsNotExist(errRead) {
			return fmt.Errorf("auth filestore: read existing failed: %w", errRead)
		}
		return codex.WriteJSONFileAtomic(path, auth.Metadata)
	})
}

func StageCodexAuthFile(ctx context.Context, path string, auth *Auth) (bool, error) {
	if !IsCodexAuthRecord(auth) {
		return false, nil
	}
	before := auth.Clone()

	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	intent := CodexFieldPatchIntentFromContext(ctx)
	hasFieldPatchIntent := intent != nil && auth.Metadata != nil
	explicitMetadataPatch := hasFieldPatchIntent && (intent.ExplicitOuterCredentialEdit || intent.AllowAuthKindTransition)
	hasPendingPatch := pendingCodexRefreshPatch(auth) != nil

	switch {
	case explicitMetadataPatch || (hasFieldPatchIntent && hasPendingPatch):
		if errLock := persistCodexMetadataLocked(ctx, path, before, auth); errLock != nil {
			return true, errLock
		}
		if explicitMetadataPatch && auth.CodexRefreshPatch == nil {
			auth.Storage = nil
		}
		reconcileCodexPersistedLastRefresh(before, auth)
		return true, nil

	case auth.CodexRefreshPatch != nil:
		errRefresh := codex.WithFileLock(path, func() error {
			existing, errRead := os.ReadFile(path)
			if errRead != nil {
				if os.IsNotExist(errRead) {
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any)
					}
					auth.Metadata["disabled"] = auth.Disabled
					NormalizeCredentialMetadata(auth.Metadata)
					return codex.WriteJSONFileAtomic(path, auth.Metadata)
				}
				return fmt.Errorf("auth filestore: read refresh source failed: %w", errRead)
			}
			diskMap, errDecode := decodeCodexAuthFile(existing)
			if errDecode != nil {
				return errDecode
			}
			merged := auth.CodexRefreshPatch.Apply(diskMap)
			NormalizeCredentialMetadata(merged)
			if errWrite := codex.WriteJSONFileAtomic(path, merged); errWrite != nil {
				return errWrite
			}
			auth.Metadata = merged
			return nil
		})
		if errRefresh != nil {
			return true, errRefresh
		}
		if disabled, ok := auth.Metadata["disabled"].(bool); ok {
			auth.Disabled = disabled
		}
		reconcileCodexPersistedLastRefresh(before, auth)
		return true, nil

	case auth.Storage != nil:
		if auth.Metadata == nil {
			auth.Metadata = make(map[string]any)
		}
		auth.Metadata["disabled"] = auth.Disabled
		codexStorage, isCodexStorage := auth.Storage.(*codex.CodexTokenStorage)
		if !HasAuthCreationIntent(ctx) && !isCodexStorage {
			errCheck := codex.WithFileLock(path, func() error {
				existing, errReadExisting := os.ReadFile(path)
				if errReadExisting == nil {
					diskMap, errDecodeExisting := decodeCodexAuthFile(existing)
					if errDecodeExisting != nil {
						return errDecodeExisting
					}
					return validateCodexDiskAuthKind(ctx, auth.ID, diskMap, auth.Metadata)
				}
				if !os.IsNotExist(errReadExisting) {
					return fmt.Errorf("auth filestore: read existing failed: %w", errReadExisting)
				}
				return nil
			})
			if errCheck != nil {
				return true, errCheck
			}
		}
		if isCodexStorage && codexStorage != nil {
			clonedStorage := *codexStorage
			clonedStorage.ReplaceCredentials = HasAuthCreationIntent(ctx)
			auth.Storage = &clonedStorage
		}
		if setter, ok := auth.Storage.(metadataSetter); ok {
			setter.SetMetadata(auth.Metadata)
		}
		if errSave := auth.Storage.SaveTokenToFile(path); errSave != nil {
			return true, errSave
		}
		persistedBytes, errRead := os.ReadFile(path)
		if errRead != nil {
			return true, fmt.Errorf("auth filestore: read saved Codex credentials: %w", errRead)
		}
		diskMap, errDecode := decodeCodexAuthFile(persistedBytes)
		if errDecode != nil {
			return true, errDecode
		}
		auth.Metadata = codex.MergeCodexCredentialsFromDiskWithOptions(diskMap, auth.Metadata, resolveCodexDiskMergeOptions(ctx, before, diskMap, auth.Metadata))
		NormalizeCredentialMetadata(auth.Metadata)
		reconcileCodexPersistedLastRefresh(before, auth)
		return true, nil

	case auth.Metadata != nil:
		if errLock := persistCodexMetadataLocked(ctx, path, before, auth); errLock != nil {
			return true, errLock
		}
		reconcileCodexPersistedLastRefresh(before, auth)
		return true, nil

	default:
		return false, nil
	}
}
