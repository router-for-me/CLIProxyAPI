// Package compact rewrites legacy telemetry rows into the storage-v2 layout.
//
// The job is online and resumable: every step is idempotent and records its
// progress in the cpa_jobs checkpoint, so a crash at any point resumes from the
// last saved partition or bucket. Steps run in order:
//
//  1. requests: splice response blobs and tools, move headers into map columns.
//  2. attempts: derive upstream responses from the client response or splice them.
//  3. contexts: OPTIMIZE request_contexts so new codecs apply to existing parts.
//  4. entries: swap transcript_entries to the session-ordered sort key.
//  5. content: swap transcript_content to the kind/session sort key, splicing blobs.
package compact

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/store"
	log "github.com/sirupsen/logrus"
)

// ErrWaitingForDisk reports that a step needs more free ClickHouse disk space.
// Callers retry later; the checkpoint is preserved.
var ErrWaitingForDisk = errors.New("telemetry compaction waiting for disk")

const (
	stepRequests = "requests"
	stepAttempts = "attempts"
	stepContexts = "contexts"
	stepEntries  = "entries"
	stepContent  = "content"
	stepDone     = "done"

	storageVersion = uint8(1)
	sessionsTmp    = "transcript_content_sessions_tmp"
)

var steps = []string{stepRequests, stepAttempts, stepContexts, stepEntries, stepContent}

// Options configures one compaction run. Zero batch limits use the defaults.
type Options struct {
	RetentionDays int
	MinFreeBytes  uint64
	BatchRows     int
	BatchBytes    int
	// Hook runs at named checkpoints and aborts the run when it returns an
	// error. Tests use it to inject crashes and concurrent writes.
	Hook func(point string) error
}

type checkpoint struct {
	Step            string   `json:"step"`
	PartitionsDone  []string `json:"partitions_done"`
	Bucket          int      `json:"bucket"`
	Phase           string   `json:"phase"`
	Rows            int64    `json:"rows"`
	VerifyFallbacks int64    `json:"verify_fallbacks"`
	Error           string   `json:"error"`
	Attempts        int      `json:"attempts"`
}

// Status is the management health projection of the compaction job.
type Status struct {
	State           string `json:"state"`
	Step            string `json:"step,omitempty"`
	Phase           string `json:"phase,omitempty"`
	PartitionsDone  int    `json:"partitions_done"`
	Bucket          int    `json:"bucket"`
	Rows            int64  `json:"rows"`
	VerifyFallbacks int64  `json:"verify_fallbacks"`
	Attempts        int    `json:"attempts"`
	Reason          string `json:"reason,omitempty"`
}

// JobStatus reads the compaction checkpoint. It returns nil when the job does not exist.
func JobStatus(ctx context.Context, db *clickhouse.DB) (*Status, error) {
	job, found, err := db.Job(ctx, store.CompactionJob)
	if err != nil || !found {
		return nil, err
	}
	var cp checkpoint
	if job.Detail != "" {
		if err = json.Unmarshal([]byte(job.Detail), &cp); err != nil {
			return &Status{State: job.State, Reason: job.Detail}, nil
		}
	}
	return &Status{State: job.State, Step: cp.Step, Phase: cp.Phase, PartitionsDone: len(cp.PartitionsDone), Bucket: cp.Bucket, Rows: cp.Rows, VerifyFallbacks: cp.VerifyFallbacks, Attempts: cp.Attempts, Reason: cp.Error}, nil
}

type job struct {
	st   *store.Store
	db   *clickhouse.DB
	opts Options
	cp   checkpoint
	// knownBlobs and knownContent skip repeated existence checks within one run.
	knownBlobs   map[string]bool
	knownContent map[string]bool
}

// RunJob runs or resumes the storage-v2 compaction. It returns nil once the
// job is done, ErrWaitingForDisk when disk space is short, or another error
// after recording it in the checkpoint.
func RunJob(ctx context.Context, st *store.Store, opts Options) error {
	if opts.RetentionDays <= 0 {
		return fmt.Errorf("telemetry compaction retention must be positive")
	}
	if opts.BatchRows <= 0 {
		opts.BatchRows = 500
	}
	if opts.BatchBytes <= 0 {
		opts.BatchBytes = 64 << 20
	}
	db := st.DB()
	row, found, err := db.Job(ctx, store.CompactionJob)
	if err != nil || !found || row.State == "done" {
		return err
	}
	if row.State != "pending" && row.State != "running" && row.State != "failed" {
		return nil
	}
	j := &job{st: st, db: db, opts: opts, knownBlobs: map[string]bool{}, knownContent: map[string]bool{}}
	if row.Detail != "" {
		if err = json.Unmarshal([]byte(row.Detail), &j.cp); err != nil {
			return fmt.Errorf("telemetry compaction checkpoint: %w", err)
		}
	}
	if j.cp.Step == "" {
		j.cp.Step = stepRequests
	}
	j.cp.Attempts++
	j.cp.Error = ""
	if err = j.save(ctx, "running"); err != nil {
		return err
	}
	for j.cp.Step != stepDone {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch j.cp.Step {
		case stepRequests:
			err = j.partitions(ctx, "requests", j.rewriteRequests)
		case stepAttempts:
			err = j.partitions(ctx, "attempts", j.rewriteAttempts)
		case stepContexts:
			err = j.partitions(ctx, "request_contexts", nil)
		case stepEntries:
			err = j.swap(ctx, "transcript_entries", "session_id, first_observed_at, entry_id", "entry_id")
		case stepContent:
			err = j.swap(ctx, "transcript_content", "kind, session_id, first_observed_at, content_id", "content_id")
		default:
			err = fmt.Errorf("unknown compaction step %q", j.cp.Step)
		}
		if err != nil {
			return j.fail(ctx, err)
		}
		next := stepDone
		if n := slices.Index(steps, j.cp.Step); n >= 0 && n+1 < len(steps) {
			next = steps[n+1]
		}
		j.cp.Step, j.cp.PartitionsDone, j.cp.Bucket, j.cp.Phase = next, nil, 0, ""
		if err = j.save(ctx, "running"); err != nil {
			return err
		}
		log.Infof("telemetry compaction advanced to step %s", next)
	}
	return j.save(ctx, "done")
}

func (j *job) save(ctx context.Context, state string) error {
	b, err := json.Marshal(j.cp)
	if err != nil {
		return err
	}
	return j.db.SetJob(ctx, store.CompactionJob, state, string(b))
}

// fail records the error. Disk waits keep the running state; other errors mark
// the job failed so health reports them, and the next run resumes the checkpoint.
func (j *job) fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	j.cp.Error = err.Error()
	state := "failed"
	if errors.Is(err, ErrWaitingForDisk) {
		state = "running"
	}
	if errSave := j.save(ctx, state); errSave != nil {
		return errors.Join(err, errSave)
	}
	return err
}

func (j *job) hook(point string) error {
	if j.opts.Hook == nil {
		return nil
	}
	return j.opts.Hook(point)
}

func (j *job) table(name string) string { return "`" + j.db.Database() + "`." + name }

// diskGuard requires the step's source bytes plus the configured reserve to be free.
func (j *job) diskGuard(ctx context.Context, need uint64) error {
	var free uint64
	if err := j.db.Conn().QueryRow(ctx, "SELECT min(free_space) FROM system.disks WHERE type != 'Web'").Scan(&free); err != nil {
		return fmt.Errorf("telemetry compaction disk check: %w", err)
	}
	if free < need+j.opts.MinFreeBytes {
		return fmt.Errorf("%w: need %d bytes free, have %d", ErrWaitingForDisk, need+j.opts.MinFreeBytes, free)
	}
	return nil
}

func (j *job) bytesOnDisk(ctx context.Context, tableName, partitionID string) (uint64, error) {
	query := "SELECT sum(bytes_on_disk) FROM system.parts WHERE database = ? AND table = ? AND active"
	args := []any{j.db.Database(), tableName}
	if partitionID != "" {
		query += " AND partition_id = ?"
		args = append(args, partitionID)
	}
	var n uint64
	if err := j.db.Conn().QueryRow(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("measure %s: %w", tableName, err)
	}
	return n, nil
}

// partitions rewrites each active partition, then OPTIMIZEs it so old parts
// merge away. A nil rewrite only re-merges the partition.
func (j *job) partitions(ctx context.Context, tableName string, rewrite func(context.Context, string) error) error {
	rows, err := j.db.Conn().Query(ctx, "SELECT DISTINCT partition_id FROM system.parts WHERE database = ? AND table = ? AND active ORDER BY partition_id", j.db.Database(), tableName)
	if err != nil {
		return fmt.Errorf("list %s partitions: %w", tableName, err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if slices.Contains(j.cp.PartitionsDone, id) {
			continue
		}
		need, err := j.bytesOnDisk(ctx, tableName, id)
		if err != nil {
			return err
		}
		if err = j.diskGuard(ctx, need); err != nil {
			return err
		}
		if rewrite != nil {
			if err = rewrite(ctx, id); err != nil {
				return err
			}
		}
		if err = j.db.Conn().Exec(ctx, "OPTIMIZE TABLE "+j.table(tableName)+" PARTITION ID '"+id+"' FINAL"); err != nil {
			return fmt.Errorf("optimize %s partition %s: %w", tableName, id, err)
		}
		j.cp.PartitionsDone = append(j.cp.PartitionsDone, id)
		if err = j.save(ctx, "running"); err != nil {
			return err
		}
	}
	return nil
}

// genericRow holds every stored column of one row, so re-inserts keep columns
// this package does not transform, including ones added by later migrations.
type genericRow struct {
	cols   []string
	index  map[string]int
	values []any
}

func (r *genericRow) get(name string) any    { return r.values[r.index[name]] }
func (r *genericRow) set(name string, v any) { r.values[r.index[name]] = v }
func (r *genericRow) str(name string) string { s, _ := r.get(name).(string); return s }

// scanRows streams a query into generic rows. visit returns false to stop early.
func scanRows(rows driver.Rows, visit func(*genericRow) (bool, error)) error {
	types := rows.ColumnTypes()
	cols := rows.Columns()
	index := make(map[string]int, len(cols))
	for n, c := range cols {
		index[c] = n
	}
	for rows.Next() {
		ptrs := make([]any, len(types))
		for n, t := range types {
			ptrs[n] = reflect.New(t.ScanType()).Interface()
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		values := make([]any, len(ptrs))
		for n, p := range ptrs {
			values[n] = reflect.ValueOf(p).Elem().Interface()
		}
		more, err := visit(&genericRow{cols: cols, index: index, values: values})
		if err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

func (j *job) insertRows(ctx context.Context, tableName string, rows []*genericRow) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := j.db.Conn().PrepareBatch(ctx, "INSERT INTO "+j.table(tableName)+" ("+strings.Join(rows[0].cols, ",")+")")
	if err != nil {
		return fmt.Errorf("prepare %s: %w", tableName, err)
	}
	for _, r := range rows {
		if err = batch.Append(r.values...); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("append %s: %w", tableName, err)
		}
	}
	if err = batch.Send(); err != nil {
		return fmt.Errorf("write %s: %w", tableName, err)
	}
	return nil
}

// convertHeaders moves a legacy JSON header column into the v2 map column.
// Rows whose JSON would not read back identically keep the legacy encoding.
func (j *job) convertHeaders(r *genericRow, legacyCol, mapCol string) {
	legacy := r.str(legacyCol)
	h := store.PickHeaders(nil, legacy)
	for _, v := range h {
		if len(v) == 0 {
			j.cp.VerifyFallbacks++
			r.set(mapCol, map[string][]string{})
			return
		}
	}
	m, sentinel := store.EncodeHeaders(h)
	if m == nil {
		m = map[string][]string{}
	}
	r.set(mapCol, m)
	r.set(legacyCol, sentinel)
}

// encodeResponse splices a response body and stores its references.
func (r *genericRow) encodeResponse(body []byte, enc splice.Encoded) {
	r.set("response_body", string(enc.Body))
	r.set("response_body_bytes", uint64(len(body)))
	r.set("response_ref_ids", append([]string{}, enc.IDs...))
	r.set("response_ref_offsets", append([]uint32{}, enc.Offsets...))
}

// rewriteBatches repeatedly selects legacy rows until none remain in the
// partition. Each batch holds the store lock so live ingest cannot interleave.
func (j *job) rewriteBatches(ctx context.Context, tableName, timeCol, keyExpr, partitionID string, transform func(context.Context, []*genericRow) error) error {
	seen := map[string]bool{}
	query := fmt.Sprintf("SELECT *, toString(%s) AS _compact_key FROM %s FINAL WHERE _partition_id = ? AND storage_version = 0 AND %s >= now() - INTERVAL %d DAY ORDER BY _compact_key LIMIT %d", keyExpr, j.table(tableName), timeCol, j.opts.RetentionDays, j.opts.BatchRows)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done, err := func() (bool, error) {
			j.st.Lock()
			defer j.st.Unlock()
			rows, err := j.db.Conn().Query(ctx, query, partitionID)
			if err != nil {
				return false, fmt.Errorf("read %s: %w", tableName, err)
			}
			var batch []*genericRow
			size := 0
			err = scanRows(rows, func(r *genericRow) (bool, error) {
				key := r.str("_compact_key")
				if seen[key] {
					return false, fmt.Errorf("%s row %s was not rewritten", tableName, key)
				}
				seen[key] = true
				size += len(r.str("response_body"))
				batch = append(batch, r)
				return size < j.opts.BatchBytes, nil
			})
			_ = rows.Close()
			if err != nil {
				return false, err
			}
			if len(batch) == 0 {
				return true, nil
			}
			for _, r := range batch {
				n := r.index["_compact_key"]
				r.cols, r.values = r.cols[:n], r.values[:n]
			}
			if err = transform(ctx, batch); err != nil {
				return false, err
			}
			if err = j.insertRows(ctx, tableName, batch); err != nil {
				return false, err
			}
			j.cp.Rows += int64(len(batch))
			return false, nil
		}()
		if err != nil || done {
			return err
		}
		if err = j.hook(tableName + ":batch"); err != nil {
			return err
		}
	}
}

func (j *job) rewriteRequests(ctx context.Context, partitionID string) error {
	return j.rewriteBatches(ctx, "requests", "started_at", "request_id", partitionID, func(ctx context.Context, batch []*genericRow) error {
		var blobs []splice.Blob
		var tools []pendingContent
		for _, r := range batch {
			j.convertHeaders(r, "request_headers", "request_header_map")
			j.convertHeaders(r, "response_headers", "response_header_map")
			body := []byte(r.str("response_body"))
			enc := splice.EncodeResponse(body)
			r.encodeResponse(body, enc)
			r.set("storage_version", storageVersion)
			at, _ := r.get("started_at").(time.Time)
			blobs = append(blobs, enc.Blobs...)
			for _, t := range enc.Tools {
				tools = append(tools, pendingContent{id: t.ID, raw: t.Raw, at: at, session: r.str("session_id")})
			}
		}
		return j.ensureReferences(ctx, blobs, tools)
	})
}

func (j *job) rewriteAttempts(ctx context.Context, partitionID string) error {
	return j.rewriteBatches(ctx, "attempts", "request_started_at", "(request_id, attempt_index)", partitionID, func(ctx context.Context, batch []*genericRow) error {
		ids := make([]string, len(batch))
		for n, r := range batch {
			ids[n] = r.str("request_id")
		}
		clients, err := store.ClientResponses(ctx, j.db, ids)
		if err != nil {
			return err
		}
		var blobs []splice.Blob
		var tools []pendingContent
		for _, r := range batch {
			j.convertHeaders(r, "request_headers", "request_header_map")
			j.convertHeaders(r, "response_headers", "response_header_map")
			body := []byte(r.str("response_body"))
			r.set("storage_version", storageVersion)
			if client, ok := clients[r.str("request_id")]; ok {
				if d, ok := splice.Derive(body, client); ok {
					r.encodeResponse(body, splice.Encoded{Body: d.Hunk})
					r.set("response_base", d.Base.String())
					r.set("response_base_prefix", d.Prefix)
					r.set("response_base_suffix", d.Suffix)
					continue
				}
			}
			enc := splice.EncodeResponse(body)
			r.encodeResponse(body, enc)
			r.set("response_base", splice.BaseInline.String())
			r.set("response_base_prefix", uint32(0))
			r.set("response_base_suffix", uint32(0))
			at, _ := r.get("request_started_at").(time.Time)
			blobs = append(blobs, enc.Blobs...)
			for _, t := range enc.Tools {
				tools = append(tools, pendingContent{id: t.ID, raw: t.Raw, at: at})
			}
		}
		return j.ensureReferences(ctx, blobs, tools)
	})
}

type pendingContent struct {
	id, session string
	raw         []byte
	at          time.Time
}

// missing returns the IDs not yet stored in a content-addressed table.
func (j *job) missing(ctx context.Context, tableName, col string, ids []string, known map[string]bool) (map[string]bool, error) {
	var lookup []string
	for _, id := range ids {
		if !known[id] && !slices.Contains(lookup, id) {
			lookup = append(lookup, id)
		}
	}
	out := map[string]bool{}
	if len(lookup) == 0 {
		return out, nil
	}
	for _, id := range lookup {
		out[id] = true
	}
	rows, err := j.db.Conn().Query(ctx, "SELECT DISTINCT "+col+" FROM "+j.table(tableName)+" WHERE "+col+" IN (?)", lookup)
	if err != nil {
		return nil, fmt.Errorf("check %s: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		delete(out, id)
		known[id] = true
	}
	return out, rows.Err()
}

// remember bounds the per-run existence caches.
func remember(known map[string]bool, id string) {
	if len(known) > 1<<16 {
		clear(known)
	}
	known[id] = true
}

// ensureReferences writes blobs and tools content before the rows referencing them.
func (j *job) ensureReferences(ctx context.Context, blobs []splice.Blob, tools []pendingContent) error {
	var contentRows [][]any
	if len(tools) > 0 {
		ids := make([]string, len(tools))
		for n, t := range tools {
			ids[n] = t.id
		}
		missing, err := j.missing(ctx, "transcript_content", "content_id", ids, j.knownContent)
		if err != nil {
			return err
		}
		for _, t := range tools {
			if !missing[t.id] {
				continue
			}
			delete(missing, t.id)
			enc := splice.EncodeDocument(t.raw)
			blobs = append(blobs, enc.Blobs...)
			contentRows = append(contentRows, []any{t.id, "tools", string(enc.Body), "", uint64(len(t.raw)), t.at, t.session, append([]string{}, enc.IDs...), append([]uint32{}, enc.Offsets...)})
		}
	}
	if err := j.ensureBlobs(ctx, blobs); err != nil {
		return err
	}
	if len(contentRows) == 0 {
		return nil
	}
	batch, err := j.db.Conn().PrepareBatch(ctx, "INSERT INTO "+j.table("transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at,session_id,blob_ids,blob_offsets)")
	if err != nil {
		return fmt.Errorf("prepare tools content: %w", err)
	}
	for _, row := range contentRows {
		if err = batch.Append(row...); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("append tools content: %w", err)
		}
	}
	if err = batch.Send(); err != nil {
		return fmt.Errorf("write tools content: %w", err)
	}
	for _, row := range contentRows {
		remember(j.knownContent, row[0].(string))
	}
	return nil
}

func (j *job) ensureBlobs(ctx context.Context, blobs []splice.Blob) error {
	if len(blobs) == 0 {
		return nil
	}
	ids := make([]string, len(blobs))
	for n, b := range blobs {
		ids[n] = b.ID
	}
	missing, err := j.missing(ctx, "transcript_blobs", "blob_id", ids, j.knownBlobs)
	if err != nil || len(missing) == 0 {
		return err
	}
	batch, err := j.db.Conn().PrepareBatch(ctx, "INSERT INTO "+j.table("transcript_blobs")+" (blob_id,encoding,data,bytes,first_observed_at)")
	if err != nil {
		return fmt.Errorf("prepare transcript blobs: %w", err)
	}
	now := time.Now().UTC()
	for _, b := range blobs {
		if !missing[b.ID] {
			continue
		}
		delete(missing, b.ID)
		if err = batch.Append(b.ID, b.Encoding.String(), string(b.Data), uint64(len(b.Data)), now); err != nil {
			_ = batch.Abort()
			return fmt.Errorf("append transcript blob: %w", err)
		}
	}
	if err = batch.Send(); err != nil {
		return fmt.Errorf("write transcript blobs: %w", err)
	}
	for _, id := range ids {
		remember(j.knownBlobs, id)
	}
	return nil
}
