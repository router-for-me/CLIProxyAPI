package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

// ErrCodexCredentialChanged rejects a stale edit before it can overwrite a new login.
var ErrCodexCredentialChanged = errors.New("Codex credential changed during save")

type daybreakPreferenceEditKey struct{}

// WithDaybreakPreferenceEdit requires a durable, same-owner save of the entire
// settings patch. Background credential updates keep their usual save policy.
func WithDaybreakPreferenceEdit(ctx context.Context, before map[string]any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, daybreakPreferenceEditKey{}, CloneMetadata(daybreakSettings(before)))
}

func isDaybreakPreferenceEdit(ctx context.Context) bool {
	return ctx != nil && ctx.Value(daybreakPreferenceEditKey{}) != nil
}

// Compare the editor's starting settings with the locked file. Token rotations
// are allowed, but a concurrent disable or routing change must win over the edit.
func daybreakSettings(metadata map[string]any) map[string]any {
	settings := maps.Clone(metadata)
	NormalizeCredentialMetadata(settings)
	for key := range settings {
		if codex.IsCodexCredentialKey(key) && key != "use_siwc" {
			delete(settings, key)
		}
	}
	if settings["disabled"] == false {
		delete(settings, "disabled")
	}
	return settings
}

// Check settings under the credential lock, before merging newer tokens.
// Compare the persisted JSON values, including typed numbers and slices.
func checkDaybreakEdit(ctx context.Context, auth *Auth, disk map[string]any) error {
	if !IsCodexAuthRecord(&Auth{Metadata: disk}) || !codex.SameDaybreakOwner(auth.Metadata, disk) {
		return ErrCodexCredentialChanged
	}
	raw, err := json.Marshal(ctx.Value(daybreakPreferenceEditKey{}))
	if err != nil {
		return fmt.Errorf("encode original Codex settings: %w", err)
	}
	before, err := decodeCodexAuthFile(raw)
	if err != nil || !reflect.DeepEqual(before, daybreakSettings(disk)) {
		return ErrCodexCredentialChanged
	}
	return nil
}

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
	return stageCodexAuthFile(ctx, path, auth, nil)
}

// SaveRemoteDaybreakEdit commits a settings edit before replacing the watched
// credential. An empty path and nil error leave ordinary saves to the store.
func SaveRemoteDaybreakEdit(ctx context.Context, path string, auth *Auth, commit func([]byte) error) (string, error) {
	if !isDaybreakPreferenceEdit(ctx) {
		return "", nil
	}
	if _, err := stageCodexAuthFile(ctx, path, auth, commit); err != nil {
		return "", err
	}
	return path, nil
}

func stageCodexAuthFile(ctx context.Context, path string, auth *Auth, commit func([]byte) error) (bool, error) {
	editing := isDaybreakPreferenceEdit(ctx)
	if editing && (!IsCodexAuthRecord(auth) || auth.Metadata == nil) {
		return true, ErrCodexCredentialChanged
	}
	if !IsCodexAuthRecord(auth) {
		return false, nil
	}

	type metadataSetter interface {
		SetMetadata(map[string]any)
	}

	switch {
	case auth.CodexRefreshPatch != nil:
		if editing {
			return true, errors.New("Codex refresh persistence is pending")
		}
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

	case auth.Storage != nil && !editing:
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
		if HasAuthCreationIntent(ctx) {
			// A login may have read older settings before the file lock.
			auth.Metadata = diskMap
			if disabled, ok := diskMap["disabled"].(bool); ok {
				auth.Disabled = disabled
			}
		} else {
			auth.Metadata = codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
		}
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
				if editing {
					if errCheck := checkDaybreakEdit(ctx, auth, diskMap); errCheck != nil {
						return errCheck
					}
					// Adopt even an access-only grant without restoring an old refresh token.
					codex.ReplaceOuterCredentials(auth.Metadata, diskMap)
					if _, present := diskMap["siwc"]; !present {
						delete(auth.Metadata, "siwc")
					}
					auth.Storage = nil
				}
				if !HasAuthCreationIntent(ctx) {
					merged := codex.MergeCodexCredentialsFromDisk(diskMap, auth.Metadata)
					if editing {
						merged["daybreak_blue"] = auth.Metadata["daybreak_blue"]
					}
					auth.Metadata = merged
				}
				NormalizeCredentialMetadata(auth.Metadata)
				if commit != nil {
					return codex.CommitJSONFileAtomic(path, auth.Metadata, commit)
				}
				raw, errMarshal := json.Marshal(auth.Metadata)
				if errMarshal != nil {
					return fmt.Errorf("auth filestore: encode Codex credentials: %w", errMarshal)
				}
				if bytes.Equal(existing, raw) {
					return nil
				}
			} else if !os.IsNotExist(errRead) {
				return fmt.Errorf("auth filestore: read existing failed: %w", errRead)
			} else if editing {
				return ErrCodexCredentialChanged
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
