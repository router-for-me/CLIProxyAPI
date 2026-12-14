package maintenance

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	backenddto "github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/backend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/importer"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

var ErrBackupInvalid = errors.New("analytics backup is invalid")

type Store interface {
	IntegrityCheck(context.Context) error
	Checkpoint(context.Context) error
	Reindex(context.Context) error
	Backup(context.Context, string) (backenddto.BackupManifest, error)
	VerifyBackup(context.Context, string, string) (backenddto.BackupManifest, error)
	Restore(context.Context, string, string) error
	PreviewPurgeByKeyID(context.Context, string) (int64, error)
	PurgeByKeyID(context.Context, string) (int64, error)
	RollbackImport(context.Context, string) (int64, error)
	ApplyRetention(context.Context, time.Time, int) (backenddto.RetentionResult, error)
	ApplyRetentionPolicy(context.Context, time.Time, time.Time, int) (backenddto.RetentionResult, error)
	Reprice(context.Context, backenddto.RepriceOptions, func(int, string)) (backenddto.RepriceResult, error)
	IdentityKeyArray() [32]byte
	WriteImportBatch(context.Context, []model.Event, string) (int64, error)
	LoadImportCheckpoint(context.Context, string) ([]byte, bool, error)
	SaveImportCheckpoint(context.Context, string, string, string, int64, int, []byte, bool, [5]int64) error
	StartNewIdentityEpoch(context.Context) (backenddto.EpochResult, error)
}

func StoreOperations(database Store) map[string]Operation {
	return map[string]Operation{
		"abandon_legacy_import": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			reason, err := stringOption(options, "reason")
			if err != nil {
				return nil, err
			}
			reason = strings.TrimSpace(reason)
			if reason == "" {
				return nil, fmt.Errorf("legacy import abandonment requires a reason")
			}
			abandoner, ok := database.(interface {
				AbandonLegacyImport(context.Context, string) error
			})
			if !ok {
				return nil, fmt.Errorf("legacy import abandonment is unsupported by this backend")
			}
			progress(50, "abandon_legacy_import")
			if err = abandoner.AbandonLegacyImport(ctx, reason); err != nil {
				return nil, err
			}
			return map[string]any{"state": "abandoned", "reason": reason}, nil
		},
		"reprice": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			selected, ok := options["range"].(model.Range)
			if !ok {
				return nil, fmt.Errorf("maintenance option range is required")
			}
			dryRun, err := boolOption(options, "dry_run", false)
			if err != nil {
				return nil, err
			}
			resume, err := boolOption(options, "resume", false)
			if err != nil {
				return nil, err
			}
			chunkSize, err := intOption(options, "chunk_size", 500, 1, 10_000)
			if err != nil {
				return nil, err
			}
			checkpoint, _ := options["checkpoint"].(string)
			var matched, processed, updated int64
			var effectiveStart time.Time
			var retainedCutoff *time.Time
			historyComplete := true
			var diff backenddto.RepriceDiff
			for {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				result, errReprice := database.Reprice(ctx, backenddto.RepriceOptions{
					Range: selected, DryRun: dryRun, Resume: resume,
					ChunkSize: chunkSize, ResumeCheckpoint: checkpoint, Matched: matched,
				}, nil)
				if errReprice != nil {
					return nil, errReprice
				}
				matched = result.Matched
				processed += result.Processed
				updated += result.Updated
				for _, change := range result.Changes {
					if errDiff := diff.Add(change); errDiff != nil {
						return nil, errDiff
					}
				}
				checkpoint = result.Checkpoint
				effectiveStart = result.EffectiveStart
				retainedCutoff = result.RetainedCutoff
				historyComplete = result.HistoryComplete
				percent := 0
				if matched > 0 {
					percent = min(95, int(processed*95/matched))
				}
				progress(percent, "raw_reprice|"+checkpoint)
				if result.Completed {
					summary := map[string]any{
						"matched": matched, "processed": processed, "updated": updated, "checkpoint": checkpoint,
						"completed": true, "dry_run": dryRun, "effective_start": effectiveStart,
						"retained_cutoff": retainedCutoff, "history_complete": historyComplete,
					}
					if errSummary := addRepriceChangeSummary(summary, diff.Changes()); errSummary != nil {
						return nil, errSummary
					}
					// Retained rollups have no raw events to reprice, but their
					// models can still merge under the current aliases.
					if merger, okMerger := database.(rollupModelMerger); okMerger {
						progress(97, "rollup_merge|"+checkpoint)
						merge, errMerge := merger.MergeRollupModels(ctx, selected, dryRun)
						if errMerge != nil {
							return nil, errMerge
						}
						summary["rollup_changes"] = merge.Changes[:min(len(merge.Changes), maxRepriceChangeRows)]
						summary["rollup_change_groups"] = len(merge.Changes)
						summary["rollup_buckets"] = merge.Buckets
						summary["rollups_merged"] = merge.Merged
					}
					return summary, nil
				}
				resume = false
			}
		},
		"integrity_check": func(ctx context.Context, _ map[string]any, progress ProgressFunc) (map[string]any, error) {
			progress(50, "integrity_check")
			if err := database.IntegrityCheck(ctx); err != nil {
				return nil, err
			}
			return map[string]any{"integrity": "ok"}, nil
		},
		"checkpoint": func(ctx context.Context, _ map[string]any, progress ProgressFunc) (map[string]any, error) {
			progress(50, "wal_checkpoint")
			return map[string]any{"checkpoint": "complete"}, database.Checkpoint(ctx)
		},
		"reindex": func(ctx context.Context, _ map[string]any, progress ProgressFunc) (map[string]any, error) {
			progress(50, "reindex")
			return map[string]any{"reindex": "complete"}, database.Reindex(ctx)
		},
		"backup": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			path, err := stringOption(options, "path")
			if err != nil {
				return nil, err
			}
			progress(20, "online_backup")
			manifest, err := database.Backup(ctx, path)
			if err != nil {
				return nil, err
			}
			backupID, err := backenddto.BackupID(manifest)
			if err != nil {
				return nil, err
			}
			progress(90, "verify_backup")
			return map[string]any{"backup_id": backupID, "database_sha256": manifest.DatabaseSHA256, "identity_epoch": manifest.IdentityEpoch}, nil
		},
		"restore": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			path, err := stringOption(options, "path")
			if err != nil {
				return nil, err
			}
			manifest, err := stringOption(options, "manifest")
			if err != nil {
				return nil, err
			}
			backupID, err := stringOption(options, "backup_id")
			if err != nil {
				return nil, err
			}
			progress(20, "verify_backup")
			verified, err := database.VerifyBackup(ctx, path, manifest)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrBackupInvalid, err)
			}
			expectedID, err := backenddto.BackupID(verified)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrBackupInvalid, err)
			}
			if backupID != expectedID {
				return nil, fmt.Errorf("%w: backup ID does not match the verified manifest", ErrBackupInvalid)
			}
			if err := database.Restore(ctx, path, manifest); err != nil {
				return nil, err
			}
			progress(90, "restore")
			return map[string]any{"backup_id": backupID, "restored": true}, nil
		},
		"purge_key": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			keyID, err := stringOption(options, "key_id")
			if err != nil {
				return nil, err
			}
			previewRows, err := database.PreviewPurgeByKeyID(ctx, keyID)
			if err != nil {
				return nil, err
			}
			batchID := purgePreviewBatchID(database.IdentityKeyArray(), keyID, previewRows)
			preview, _ := options["preview"].(bool)
			if preview {
				progress(90, "purge_preview_complete")
				return map[string]any{"batch_id": batchID, "preview": true, "rows": previewRows}, nil
			}
			confirmed, _ := options["confirmed"].(bool)
			providedBatchID, err := stringOption(options, "batch_id")
			if !confirmed || err != nil || !hmac.Equal([]byte(providedBatchID), []byte(batchID)) {
				return nil, fmt.Errorf("purge requires a matching preview batch ID and explicit confirmation")
			}
			backupPath, err := stringOption(options, "backup_path")
			if err != nil {
				return nil, fmt.Errorf("purge requires a backup path: %w", err)
			}
			progress(20, "backup")
			manifest, err := database.Backup(ctx, backupPath)
			if err != nil {
				return nil, err
			}
			backupID, err := backenddto.BackupID(manifest)
			if err != nil {
				return nil, err
			}
			progress(60, "purge")
			removed, err := database.PurgeByKeyID(ctx, keyID)
			if err == nil {
				progress(90, "purge_complete")
			}
			return map[string]any{"batch_id": batchID, "backup_id": backupID, "removed_rows": removed}, err
		},
		"rollback_import": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			batchID, err := stringOption(options, "batch_id")
			if err != nil {
				return nil, err
			}
			progress(50, "rollback_import")
			removed, err := database.RollbackImport(ctx, batchID)
			if err == nil {
				progress(90, "rollback_complete")
			}
			return map[string]any{"removed_rows": removed, "reconciled": err == nil}, err
		},
		"import_cpauk": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			path, err := stringOption(options, "path")
			if err != nil {
				return nil, err
			}
			dryRun, err := boolOption(options, "dry_run", false)
			if err != nil {
				return nil, err
			}
			resume, err := boolOption(options, "resume", false)
			if err != nil {
				return nil, err
			}
			storeCredential, err := boolOption(options, "store_credential", false)
			if err != nil {
				return nil, err
			}
			rollbackOnFailure, err := boolOption(options, "rollback_on_failure", false)
			if err != nil {
				return nil, err
			}
			chunkSize, err := intOption(options, "chunk_size", 500, 1, 10_000)
			if err != nil {
				return nil, err
			}
			batchID, _ := options["batch_id"].(string)
			backupPath, _ := options["backup_path"].(string)
			progress(10, "open_source")
			source, err := importer.OpenCPAUKV115Source(ctx, path)
			if err != nil {
				return nil, err
			}
			worker := importer.Importer{Destination: database,
				Transform: importer.NewCPAUKV115Transformer(database.IdentityKeyArray(), storeCredential)}
			progress(20, "verified_backup")
			result, err := worker.RunWithBackup(ctx, source, importer.Options{
				BatchID: batchID, DryRun: dryRun, Resume: resume, ChunkSize: chunkSize,
			}, backupPath)
			if err != nil && rollbackOnFailure && result.BatchID != "" {
				if _, rollbackErr := database.RollbackImport(context.Background(), result.BatchID); rollbackErr != nil {
					return nil, fmt.Errorf("import failed: %v; rollback failed: %w", err, rollbackErr)
				}
			}
			if err != nil {
				return nil, err
			}
			progress(95, "reconcile")
			return map[string]any{"batch_id": result.BatchID, "dry_run": result.DryRun,
				"rows_read": result.RowsRead, "transformed": result.Transformed, "inserted": result.Inserted,
				"skipped": result.Skipped, "rejected": result.Rejected, "reconciled": result.Reconciled}, nil
		},
		"retention": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			cutoffText, err := stringOption(options, "raw_cutoff")
			if err != nil {
				cutoffText, err = stringOption(options, "cutoff")
			}
			if err != nil {
				return nil, err
			}
			cutoff, err := time.Parse(time.RFC3339Nano, cutoffText)
			if err != nil {
				return nil, fmt.Errorf("parse retention cutoff: %w", err)
			}
			var hourlyCutoff time.Time
			if value, ok := options["hourly_cutoff"].(string); ok && value != "" {
				hourlyCutoff, err = time.Parse(time.RFC3339Nano, value)
				if err != nil {
					return nil, fmt.Errorf("parse hourly retention cutoff: %w", err)
				}
				hourlyCutoff = hourlyCutoff.UTC()
			}
			progress(10, "hourly_rollup")
			result, err := database.ApplyRetentionPolicy(ctx, cutoff.UTC(), hourlyCutoff, 1000)
			if err == nil {
				progress(90, "retention_complete")
			}
			return map[string]any{"deleted_rows": result.DeletedRows, "rolled_up_rows": result.RolledUpRows,
				"daily_rolled_up_rows": result.DailyRolledUpRows, "deleted_hourly_rows": result.DeletedHourlyRows}, err
		},
		"repair": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			action, err := stringOption(options, "action")
			if err != nil {
				return nil, err
			}
			progress(40, action)
			switch action {
			case "integrity_check":
				err = database.IntegrityCheck(ctx)
			case "checkpoint":
				err = database.Checkpoint(ctx)
			case "reindex":
				err = database.Reindex(ctx)
			default:
				return nil, fmt.Errorf("unsupported repair action %q", action)
			}
			return map[string]any{"action": action, "repaired": err == nil}, err
		},
		"start_new_identity_epoch": func(ctx context.Context, options map[string]any, progress ProgressFunc) (map[string]any, error) {
			confirmed, err := boolOption(options, "confirmed", false)
			if err != nil {
				return nil, err
			}
			if !confirmed {
				return nil, fmt.Errorf("identity epoch recovery requires explicit confirmation")
			}
			progress(20, "archive_identity_epoch")
			result, err := database.StartNewIdentityEpoch(ctx)
			if err != nil {
				return nil, err
			}
			progress(90, "identity_epoch_complete")
			return map[string]any{"identity_epoch": result.IdentityEpoch,
				"archived_database": result.ArchivedDB, "archived_identity_key": result.ArchivedKey}, nil
		},
	}
}

func purgePreviewBatchID(identityKey [32]byte, keyID string, rows int64) string {
	digest := hmac.New(sha256.New, identityKey[:])
	_, _ = digest.Write([]byte("cpa-analytics-purge-preview-v1\x00"))
	_, _ = digest.Write([]byte(keyID))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write([]byte(strconv.FormatInt(rows, 10)))
	return "purge-" + hex.EncodeToString(digest.Sum(nil))
}

func stringOption(options map[string]any, name string) (string, error) {
	value, ok := options[name].(string)
	if !ok || value == "" {
		return "", fmt.Errorf("maintenance option %s is required", name)
	}
	return value, nil
}

func boolOption(options map[string]any, name string, fallback bool) (bool, error) {
	value, exists := options[name]
	if !exists {
		return fallback, nil
	}
	result, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("maintenance option %s must be boolean", name)
	}
	return result, nil
}

func intOption(options map[string]any, name string, fallback, minimum, maximum int) (int, error) {
	value, exists := options[name]
	if !exists {
		return fallback, nil
	}
	var result int
	switch typed := value.(type) {
	case int:
		result = typed
	case float64:
		result = int(typed)
		if float64(result) != typed {
			return 0, fmt.Errorf("maintenance option %s must be an integer", name)
		}
	default:
		return 0, fmt.Errorf("maintenance option %s must be an integer", name)
	}
	if result < minimum || result > maximum {
		return 0, fmt.Errorf("maintenance option %s must be between %d and %d", name, minimum, maximum)
	}
	return result, nil
}

// rollupModelMerger is implemented by stores that keep retained rollups.
type rollupModelMerger interface {
	MergeRollupModels(context.Context, model.Range, bool) (backenddto.RollupModelMergeResult, error)
}

// maxRepriceChangeRows bounds the before/after rows kept in a job result; the
// totals still cover every changed event.
const maxRepriceChangeRows = 100

// addRepriceChangeSummary reports what a reprice would change (dry run) or
// changed: totals across all changed events and the largest change groups.
func addRepriceChangeSummary(summary map[string]any, changes []backenddto.RepriceChange) error {
	var events int64
	var before, after model.NanoUSD
	var err error
	for _, change := range changes {
		events += change.Events
		if before, err = backenddto.AddNanoUSD(before, change.BeforeCost); err != nil {
			return err
		}
		if after, err = backenddto.AddNanoUSD(after, change.AfterCost); err != nil {
			return err
		}
	}
	summary["changed_events"] = events
	summary["before_cost_usd"] = before
	summary["after_cost_usd"] = after
	summary["change_groups"] = len(changes)
	summary["changes"] = changes[:min(len(changes), maxRepriceChangeRows)]
	return nil
}
