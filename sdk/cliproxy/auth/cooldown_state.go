package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	log "github.com/sirupsen/logrus"
)

// CooldownStateRecord is a persisted runtime cooldown snapshot for one auth/model pair.
type CooldownStateRecord struct {
	Provider       string     `json:"provider,omitempty"`
	AuthID         string     `json:"auth_id"`
	AuthFile       string     `json:"-"`
	Model          string     `json:"model,omitempty"`
	Status         string     `json:"status,omitempty"`
	NextRetryAfter time.Time  `json:"next_retry_after"`
	Reason         string     `json:"reason,omitempty"`
	Quota          QuotaState `json:"quota,omitempty"`
	// Snapshot is the credential's quota snapshot, on the auth-level record only.
	Snapshot  *QuotaSnapshot `json:"snapshot,omitempty"`
	LastError *Error         `json:"last_error,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
	// UpdatedAt dates the record for legacy stores. A wrapped record can have
	// an account event without any execution of this model.
	ModelExecutedAt time.Time                `json:"model_executed_at,omitzero"`
	AccountEventAt  time.Time                `json:"account_event_at,omitzero"`
	LastObservedAt  time.Time                `json:"last_observed_at,omitzero"`
	QuotaResetAt    time.Time                `json:"quota_reset_at,omitzero"`
	NonQuota        *ModelFailureObservation `json:"non_quota_failure,omitempty"`
	// IndependentState preserves a model's own cooldown beneath an
	// auth-level credential-quota layer so a restart cannot lose the
	// distinction and quota restoration keeps reinstate-exactly semantics.
	IndependentState *ModelState `json:"independent_state,omitempty"`
	// CredentialQuotaPropagated preserves wrap provenance for models that
	// carry no independent layer (e.g. the reporting model itself).
	CredentialQuotaPropagated bool `json:"credential_quota_propagated,omitempty"`
	// CooldownSignals persists bounded rejected quota headers captured when
	// this cooldown was recorded without touching passive Quota.Signals watermarks.
	CooldownSignals map[string]string `json:"cooldown_signals,omitempty"`
	// IndependentCooldownSignals persists CooldownSignals for IndependentState.
	IndependentCooldownSignals map[string]string `json:"independent_cooldown_signals,omitempty"`
	// ForceCooldownUntil persists the exact outer ErrorCodeForceCooldown deadline
	// (credQuotaForceUntil for wrapped model records, model/auth forceCooldownUntil otherwise),
	// preventing longer ordinary extensions or sibling shadows from inflating it on restore.
	ForceCooldownUntil time.Time `json:"force_cooldown_until,omitempty"`
	// CredQuotaForceCooldownUntil persists auth-level credential_quota force provenance
	// independently from model-less auth ForceCooldownUntil when both coexist on an auth.
	CredQuotaForceCooldownUntil time.Time `json:"cred_quota_force_cooldown_until,omitempty"`
	// IndependentForceCooldownUntil persists the exact ErrorCodeForceCooldown deadline
	// for IndependentState beneath a credential_quota wrap.
	IndependentForceCooldownUntil time.Time `json:"independent_force_cooldown_until,omitempty"`
	// ForceCooldownEvaluated marks records produced by provenance-aware versions so
	// a zero ForceCooldownUntil means "explicitly ordinary" rather than legacy unknown.
	ForceCooldownEvaluated bool `json:"force_cooldown_evaluated,omitempty"`
	// CredentialRetryAfter persists a non-429 credential-wide retry deadline so
	// restart recovery blocks all models even when ModelStates also exist.
	CredentialRetryAfter time.Time `json:"credential_retry_after,omitempty"`
	// NonAuthCredentialRetryAfter persists the deadline of any non-429 credential-wide
	// cooldown that is not an auth/grant failure (e.g. 403 VALIDATION_REQUIRED), so a
	// subsequent OAuth token refresh only clears auth/grant retry windows.
	NonAuthCredentialRetryAfter time.Time `json:"non_auth_credential_retry_after,omitempty"`
	// AuthCredentialRebindUntil persists the deadline of any refresh-clearable
	// auth/grant credential cooldown (e.g. 401/invalid_grant) that triggers
	// session-affinity rebinding even when overlapped by a longer transient 5xx.
	AuthCredentialRebindUntil time.Time `json:"auth_credential_rebind_until,omitempty"`
	// NonAuthCredentialLastError persists the underlying non-auth credential error
	// paired with NonAuthCredentialRetryAfter so it survives a subsequent 401 and restart.
	NonAuthCredentialLastError *Error `json:"non_auth_credential_last_error,omitempty"`
	// NonAuthCredentialRebindUntil persists the deadline of any non-refresh-clearable
	// credential cooldown that triggers session-affinity rebinding (e.g. 403/402/404)
	// independently from NonAuthCredentialRetryAfter when overlapped by a longer transient 5xx.
	NonAuthCredentialRebindUntil time.Time `json:"non_auth_credential_rebind_until,omitempty"`
	// NonAuthCredentialRetryEvaluated marks records produced by provenance-aware versions so
	// a zero NonAuthCredentialRetryAfter means "explicitly no non-auth layer" rather than legacy unknown.
	NonAuthCredentialRetryEvaluated bool `json:"non_auth_credential_retry_evaluated,omitempty"`
	// QuotaForceCooldownUntil persists the deadline of any active quota (429)
	// ErrorCodeForceCooldown layer so a subsequent expired non-quota LastError
	// does not misclassify the remaining quota force window across restarts.
	QuotaForceCooldownUntil time.Time `json:"quota_force_cooldown_until,omitempty"`
	// IndependentQuotaForceCooldownUntil persists QuotaForceCooldownUntil for
	// IndependentState beneath a credential_quota wrap.
	IndependentQuotaForceCooldownUntil time.Time `json:"independent_quota_force_cooldown_until,omitempty"`
	// NonQuotaCooldownUntil persists the deadline of any active non-quota
	// cooldown layer even after a subsequent 429 overwrites LastError.
	NonQuotaCooldownUntil time.Time `json:"non_quota_cooldown_until,omitempty"`
	// IndependentNonQuotaCooldownUntil persists NonQuotaCooldownUntil for
	// IndependentState beneath a credential_quota wrap.
	IndependentNonQuotaCooldownUntil time.Time `json:"independent_non_quota_cooldown_until,omitempty"`
	// NonCapacityCooldownUntil persists the deadline of any active non-quota
	// cooldown layer other than non-forced 503 capacity exhaustion so a
	// subsequent capacity 503 cannot mask it across restarts.
	NonCapacityCooldownUntil time.Time `json:"non_capacity_cooldown_until,omitempty"`
	// IndependentNonCapacityCooldownUntil persists NonCapacityCooldownUntil for
	// IndependentState beneath a credential_quota wrap.
	IndependentNonCapacityCooldownUntil time.Time `json:"independent_non_capacity_cooldown_until,omitempty"`
	// NonAuthNonQuotaCooldownUntil persists the deadline of any active model
	// non-quota cooldown layer that is not refresh-clearable (e.g. 404/403/503)
	// so stripping a stale 401 after refresh preserves it.
	NonAuthNonQuotaCooldownUntil time.Time `json:"non_auth_non_quota_cooldown_until,omitempty"`
	// IndependentNonAuthNonQuotaCooldownUntil persists NonAuthNonQuotaCooldownUntil
	// for IndependentState beneath a credential_quota wrap.
	IndependentNonAuthNonQuotaCooldownUntil time.Time `json:"independent_non_auth_non_quota_cooldown_until,omitempty"`
	// NonAuthNonCapacityCooldownUntil persists the non-capacity counterpart of
	// NonAuthNonQuotaCooldownUntil.
	NonAuthNonCapacityCooldownUntil time.Time `json:"non_auth_non_capacity_cooldown_until,omitempty"`
	// IndependentNonAuthNonCapacityCooldownUntil persists NonAuthNonCapacityCooldownUntil
	// for IndependentState beneath a credential_quota wrap.
	IndependentNonAuthNonCapacityCooldownUntil time.Time `json:"independent_non_auth_non_capacity_cooldown_until,omitempty"`
}

// UnmarshalJSON decodes the record. A snapshot that does not decode is dropped with a warning,
// so one bad record cannot block the restore of every credential.
func (r *CooldownStateRecord) UnmarshalJSON(data []byte) error {
	type plain CooldownStateRecord
	var record struct {
		plain
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	record.plain.Snapshot = nil
	if len(record.Snapshot) > 0 && string(record.Snapshot) != "null" {
		var snapshot QuotaSnapshot
		if err := json.Unmarshal(record.Snapshot, &snapshot); err != nil {
			log.WithFields(log.Fields{"auth_id": record.AuthID, "provider": record.Provider}).
				Warnf("cooldown state: dropping quota snapshot that does not decode: %v", err)
		} else {
			record.plain.Snapshot = &snapshot
		}
	}
	*r = CooldownStateRecord(record.plain)
	return nil
}

// legacyQuotaObservation converts the raw quota signals of a record (one that
// carries no saved snapshot) into one observation. Claude,
// Codex, and xAI signals are canonical header names; a model-scoped record
// passes its model so Claude's 7d_oi becomes a scoped window. Devin keys go
// through devinLegacySignals. Legacy data is Source headers, so the first poll
// overrides it.
func legacyQuotaObservation(kind ProviderKind, record CooldownStateRecord) (QuotaObservation, bool) {
	if len(record.Quota.Signals) == 0 || record.Quota.ObservedAt.IsZero() {
		return QuotaObservation{}, false
	}
	headers := make(http.Header, len(record.Quota.Signals))
	for key, value := range record.Quota.Signals {
		headers.Set(key, value)
	}
	model := strings.TrimSpace(record.Model)
	observedAt := record.Quota.ObservedAt
	switch kind {
	case ProviderClaude:
		return claudeHeadersObservation(headers, model, observedAt)
	case ProviderCodex:
		return codexHeadersObservation(headers, model, observedAt)
	case ProviderXAI:
		obs, ok := xaiBillingHeadersObservation(headers, observedAt)
		if !ok {
			return QuotaObservation{}, false
		}
		obs.Source = SourceHeaders
		obs.Sections = nil
		for i := range obs.Windows {
			obs.Windows[i].Source = SourceHeaders
		}
		return obs, true
	case ProviderDevin:
		obs, ok := devinLegacySignals(record.Quota.Signals, observedAt)
		if !ok {
			return QuotaObservation{}, false
		}
		obs.Sections = nil
		return obs, true
	default:
		return QuotaObservation{}, false
	}
}

// cooldownStateStatusObserved marks a record that carries only a quota snapshot
// and no active cooldown. Saving snapshots lets quota-aware routing and the
// management quota view keep their data across restarts instead of relearning
// it from live traffic.
const cooldownStateStatusObserved = "observed"

// quotaObservationPersistInterval throttles observation saves: every upstream
// response refreshes the observation, but disk writes happen at most this often.
const quotaObservationPersistInterval = time.Minute

// CooldownStateStore persists runtime cooldown state independently from auth tokens.
type CooldownStateStore interface {
	Load(context.Context) ([]CooldownStateRecord, error)
	Save(context.Context, []CooldownStateRecord) error
}

// CooldownStateStoreProvider exposes a backend-specific cooldown state store.
type CooldownStateStoreProvider interface {
	CooldownStateStore() CooldownStateStore
}

type cooldownStateFile struct {
	Version   int                   `json:"version"`
	AuthID    string                `json:"auth_id,omitempty"`
	Provider  string                `json:"provider,omitempty"`
	UpdatedAt time.Time             `json:"updated_at"`
	Records   []CooldownStateRecord `json:"records"`
}

// FileCooldownStateStore stores cooldown state as one .cds file per auth.
type FileCooldownStateStore struct {
	mu      sync.Mutex
	dir     string
	authDir string
}

// NewFileCooldownStateStore creates a file-backed cooldown state store rooted at dir.
func NewFileCooldownStateStore(dir string) *FileCooldownStateStore {
	return NewFileCooldownStateStoreWithAuthDir(dir, "")
}

// NewFileCooldownStateStoreWithAuthDir creates a store and derives per-auth .cds
// paths from auth files relative to authDir when possible.
func NewFileCooldownStateStoreWithAuthDir(dir, authDir string) *FileCooldownStateStore {
	return &FileCooldownStateStore{
		dir:     strings.TrimSpace(dir),
		authDir: strings.TrimSpace(authDir),
	}
}

// Load reads all cooldown state files. A missing directory is treated as empty state.
func (s *FileCooldownStateStore) Load(ctx context.Context) ([]CooldownStateRecord, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}

	records := make([]CooldownStateRecord, 0)
	errWalk := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry == nil || entry.IsDir() {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".cds") {
			return nil
		}
		fileRecords, errRead := readCooldownStateFile(ctx, path)
		if errRead != nil {
			return errRead
		}
		records = append(records, fileRecords...)
		return nil
	})
	if errWalk != nil {
		if errors.Is(errWalk, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cooldown state directory: %w", errWalk)
	}
	return records, nil
}

func readCooldownStateFile(ctx context.Context, path string) ([]CooldownStateRecord, error) {
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		if errors.Is(errRead, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cooldown state %s: %w", path, errRead)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var envelope cooldownStateFile
	if errUnmarshal := json.Unmarshal(data, &envelope); errUnmarshal != nil {
		return nil, fmt.Errorf("parse cooldown state %s: %w", path, errUnmarshal)
	}
	return envelope.Records, nil
}

// Save atomically writes one cooldown state file per auth and removes stale files.
func (s *FileCooldownStateStore) Save(ctx context.Context, records []CooldownStateRecord) error {
	if s == nil || s.dir == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	groups := make(map[string][]CooldownStateRecord)
	for _, record := range records {
		authID := strings.TrimSpace(record.AuthID)
		if authID == "" {
			continue
		}
		path, errPath := s.statePath(record)
		if errPath != nil {
			return errPath
		}
		groups[path] = append(groups[path], record)
	}

	if len(groups) == 0 {
		return s.removeAllStateFiles(ctx)
	}
	if errMkdir := os.MkdirAll(s.dir, 0o700); errMkdir != nil {
		return fmt.Errorf("create cooldown state directory: %w", errMkdir)
	}

	desired := make(map[string]struct{}, len(groups))
	for path, groupedRecords := range groups {
		if errSave := writeCooldownStateGroup(ctx, path, groupedRecords); errSave != nil {
			return errSave
		}
		desired[filepath.Clean(path)] = struct{}{}
	}
	return s.removeStaleStateFiles(ctx, desired)
}

func writeCooldownStateGroup(ctx context.Context, path string, records []CooldownStateRecord) error {
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].Model < records[j].Model
	})
	envelope := cooldownStateFile{
		Version:   1,
		UpdatedAt: time.Now().UTC(),
		Records:   records,
	}
	if len(records) > 0 {
		envelope.AuthID = records[0].AuthID
		envelope.Provider = records[0].Provider
	}
	data, errMarshal := json.MarshalIndent(envelope, "", "  ")
	if errMarshal != nil {
		return fmt.Errorf("marshal cooldown state: %w", errMarshal)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		return fmt.Errorf("create cooldown state directory: %w", errMkdir)
	}

	tmpFile, errCreate := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if errCreate != nil {
		return fmt.Errorf("create cooldown state temp file: %w", errCreate)
	}
	tmp := tmpFile.Name()
	if _, errWrite := tmpFile.Write(data); errWrite != nil {
		if errClose := tmpFile.Close(); errClose != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("write cooldown state temp file: %w; close temp file: %v", errWrite, errClose)
		}
		_ = os.Remove(tmp)
		return fmt.Errorf("write cooldown state temp file: %w", errWrite)
	}
	if errClose := tmpFile.Close(); errClose != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close cooldown state temp file: %w", errClose)
	}
	if errRename := os.Rename(tmp, path); errRename != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace cooldown state file: %w", errRename)
	}
	return nil
}

func (s *FileCooldownStateStore) removeAllStateFiles(ctx context.Context) error {
	return s.removeStaleStateFiles(ctx, nil)
}

func (s *FileCooldownStateStore) removeStaleStateFiles(ctx context.Context, desired map[string]struct{}) error {
	errWalk := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
		if entry == nil || entry.IsDir() {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".cds") {
			return nil
		}
		if desired != nil {
			if _, ok := desired[filepath.Clean(path)]; ok {
				return nil
			}
		}
		if errRemove := os.Remove(path); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			return fmt.Errorf("remove stale cooldown state %s: %w", path, errRemove)
		}
		return nil
	})
	if errWalk != nil && !errors.Is(errWalk, os.ErrNotExist) {
		return fmt.Errorf("clean cooldown state directory: %w", errWalk)
	}
	return nil
}

func (s *FileCooldownStateStore) statePath(record CooldownStateRecord) (string, error) {
	rel := s.stateRelativePath(record)
	if rel == "" {
		return "", fmt.Errorf("cooldown state path: missing auth identity")
	}
	return filepath.Join(s.dir, rel), nil
}

func (s *FileCooldownStateStore) stateRelativePath(record CooldownStateRecord) string {
	authFile := strings.TrimSpace(record.AuthFile)
	if authFile != "" {
		if strings.TrimSpace(s.authDir) != "" {
			if rel, errRel := filepath.Rel(s.authDir, authFile); errRel == nil && rel != "." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != ".." {
				return cdsPathForRel(rel)
			}
		}
		if !filepath.IsAbs(authFile) {
			return cdsPathForRel(authFile)
		}
		return sanitizeCooldownFileName(filepath.Base(authFile))
	}
	return sanitizeCooldownFileName(strings.TrimSpace(record.AuthID))
}

func cdsPathForRel(rel string) string {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return ""
	}
	dir := filepath.Dir(clean)
	base := sanitizeCooldownFileName(filepath.Base(clean))
	if base == "" {
		return ""
	}
	if dir == "." {
		return base
	}
	return filepath.Join(dir, base)
}

var cooldownFileNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeCooldownFileName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	ext := filepath.Ext(name)
	if ext != "" {
		name = strings.TrimSuffix(name, ext)
	}
	name = cooldownFileNameUnsafe.ReplaceAllString(name, "_")
	name = strings.Trim(name, "._-")
	if name == "" {
		return ""
	}
	return name + ".cds"
}

func cooldownAuthFile(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if path := strings.TrimSpace(auth.Attributes["path"]); path != "" {
			return path
		}
	}
	if fileName := strings.TrimSpace(auth.FileName); fileName != "" {
		return fileName
	}
	return ""
}
