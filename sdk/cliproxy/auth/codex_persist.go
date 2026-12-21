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
func StageCodexAuthFile(ctx context.Context, path string, auth *Auth) (bool, error) {
	if !IsCodexAuthRecord(auth) {
		return false, nil
	}

	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	switch {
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
		return true, nil

	case auth.Storage != nil:
		if auth.Metadata == nil {
			auth.Metadata = make(map[string]any)
		}
		auth.Metadata["disabled"] = auth.Disabled
		if storage, ok := auth.Storage.(*codex.CodexTokenStorage); ok && storage != nil {
			clonedStorage := *storage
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
		auth.Metadata = codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
		NormalizeCredentialMetadata(auth.Metadata)
		return true, nil

	case auth.Metadata != nil:
		auth.Metadata["disabled"] = auth.Disabled
		errLock := codex.WithFileLock(path, func() error {
			existing, errRead := os.ReadFile(path)
			if errRead == nil {
				diskMap, errDecode := decodeCodexAuthFile(existing)
				if errDecode != nil {
					return errDecode
				}
				if !HasAuthCreationIntent(ctx) {
					auth.Metadata = codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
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
		if errLock != nil {
			return true, errLock
		}
		return true, nil

	default:
		return false, nil
	}
}
