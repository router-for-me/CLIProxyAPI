package compact

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/store"
	log "github.com/sirupsen/logrus"
)

const buckets = 256

// swap rebuilds a content-addressed table under a new sort key. Rows are copied
// into <T>_next in 256 hex key ranges, then a lock-free catch-up copies rows
// added meanwhile, and the cutover repeats the catch-up under the store lock,
// verifies the copy, and exchanges the tables. A table that already has the
// target key finished its exchange, so only the cleanup remains.
func (j *job) swap(ctx context.Context, tableName, targetKey, idCol string) error {
	next := tableName + "_next"
	content := tableName == "transcript_content"
	var sortingKey string
	if err := j.db.Conn().QueryRow(ctx, "SELECT sorting_key FROM system.tables WHERE database = ? AND name = ?", j.db.Database(), tableName).Scan(&sortingKey); err != nil {
		return fmt.Errorf("read %s sorting key: %w", tableName, err)
	}
	if sortingKey == targetKey {
		return j.cleanup(ctx, next, content)
	}
	need, err := j.bytesOnDisk(ctx, tableName, "")
	if err != nil {
		return err
	}
	if err = j.diskGuard(ctx, need); err != nil {
		return err
	}
	if content {
		ready, errExists := j.exists(ctx, sessionsTmp)
		if errExists != nil {
			return errExists
		}
		if !ready || j.cp.Phase == "" {
			// A crash during CREATE ... AS SELECT can leave a partial lookup table.
			if err = j.db.Conn().Exec(ctx, "DROP TABLE IF EXISTS "+j.table(sessionsTmp)+" SYNC"); err != nil {
				return fmt.Errorf("drop %s: %w", sessionsTmp, err)
			}
			query := "CREATE TABLE " + j.table(sessionsTmp) + " ENGINE = MergeTree ORDER BY content_id AS SELECT content_id, argMin(session_id, first_observed_at) AS session_id FROM " + j.table("transcript_entries") + " GROUP BY content_id"
			if err = j.db.Conn().Exec(ctx, query); err != nil {
				return fmt.Errorf("build %s: %w", sessionsTmp, err)
			}
			j.cp.Phase = ""
		}
	}
	liveCols, err := j.columns(ctx, tableName)
	if err != nil {
		return err
	}
	nextCols, err := j.columns(ctx, next)
	if err != nil {
		return err
	}
	if j.cp.Phase == "" || !slices.Equal(liveCols, nextCols) {
		// A missing staging table or one from an older binary restarts the copy.
		if err = j.db.Conn().Exec(ctx, "DROP TABLE IF EXISTS "+j.table(next)+" SYNC"); err != nil {
			return fmt.Errorf("drop %s: %w", next, err)
		}
		ddl, errDDL := store.StagingDDL(j.db, next)
		if errDDL != nil {
			return errDDL
		}
		if err = j.db.Conn().Exec(ctx, ddl); err != nil {
			return fmt.Errorf("create %s: %w", next, err)
		}
		if nextCols, err = j.columns(ctx, next); err != nil {
			return err
		}
		if !slices.Equal(liveCols, nextCols) {
			return fmt.Errorf("%s columns %v do not match %s columns %v", next, nextCols, tableName, liveCols)
		}
		j.cp.Phase, j.cp.Bucket = "copy", 0
		if err = j.save(ctx, "running"); err != nil {
			return err
		}
	}
	names := make([]string, len(liveCols))
	for n, c := range liveCols {
		names[n], _, _ = strings.Cut(c, " ")
	}
	cp := copier{job: j, table: tableName, next: next, idCol: idCol, cols: names, content: content}
	if j.cp.Phase == "copy" {
		// Only the bucket interrupted by a crash can already be partially copied.
		resumed := true
		for ; j.cp.Bucket < buckets; j.cp.Bucket++ {
			if err = ctx.Err(); err != nil {
				return err
			}
			if err = cp.copy(ctx, j.cp.Bucket, resumed); err != nil {
				return err
			}
			resumed = false
			if err = j.hook(tableName + ":bucket"); err != nil {
				return err
			}
			if err = j.save(ctx, "running"); err != nil {
				return err
			}
		}
		j.cp.Phase = "catchup"
		if err = j.save(ctx, "running"); err != nil {
			return err
		}
	}
	if err = cp.copy(ctx, -1, true); err != nil {
		return err
	}
	j.cp.Phase = "cutover"
	if err = j.save(ctx, "running"); err != nil {
		return err
	}
	if err = j.cutover(ctx, cp); err != nil {
		return err
	}
	return j.cleanup(ctx, next, content)
}

// cutover pauses ingest and GC, copies the final delta, verifies, and exchanges.
func (j *job) cutover(ctx context.Context, cp copier) error {
	j.st.Lock()
	defer j.st.Unlock()
	if err := cp.copy(ctx, -1, true); err != nil {
		return err
	}
	var live, staged uint64
	if err := j.db.Conn().QueryRow(ctx, "SELECT (SELECT uniqExact("+cp.idCol+") FROM "+j.table(cp.table)+"), (SELECT uniqExact("+cp.idCol+") FROM "+j.table(cp.next)+")").Scan(&live, &staged); err != nil {
		return fmt.Errorf("verify %s copy: %w", cp.table, err)
	}
	if staged < live {
		return fmt.Errorf("verify %s copy: %s has %d distinct %s, source has %d", cp.table, cp.next, staged, cp.idCol, live)
	}
	if err := j.db.Conn().Exec(ctx, "EXCHANGE TABLES "+j.table(cp.table)+" AND "+j.table(cp.next)); err != nil {
		return fmt.Errorf("exchange %s: %w", cp.table, err)
	}
	log.Infof("telemetry compaction swapped %s (%d distinct ids)", cp.table, staged)
	return j.hook(cp.table + ":exchanged")
}

func (j *job) cleanup(ctx context.Context, next string, content bool) error {
	drop := []string{next}
	if content {
		drop = append(drop, sessionsTmp)
	}
	for _, name := range drop {
		if err := j.db.Conn().Exec(ctx, "DROP TABLE IF EXISTS "+j.table(name)+" SYNC"); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	return nil
}

func (j *job) exists(ctx context.Context, tableName string) (bool, error) {
	var n uint64
	if err := j.db.Conn().QueryRow(ctx, "SELECT count() FROM system.tables WHERE database = ? AND name = ?", j.db.Database(), tableName).Scan(&n); err != nil {
		return false, fmt.Errorf("check %s: %w", tableName, err)
	}
	return n > 0, nil
}

// columns returns "name type" for each stored column in position order.
func (j *job) columns(ctx context.Context, tableName string) ([]string, error) {
	rows, err := j.db.Conn().Query(ctx, "SELECT name, type FROM system.columns WHERE database = ? AND table = ? AND default_kind NOT IN ('MATERIALIZED', 'ALIAS', 'EPHEMERAL') ORDER BY position", j.db.Database(), tableName)
	if err != nil {
		return nil, fmt.Errorf("read %s columns: %w", tableName, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name, typ string
		if err = rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		out = append(out, name+" "+typ)
	}
	return out, rows.Err()
}

type copier struct {
	job                *job
	table, next, idCol string
	cols               []string
	content            bool
}

// copy moves one hex bucket, or every row when bucket is negative. With
// excludeCopied it skips ids already in the staging table.
func (c copier) copy(ctx context.Context, bucket int, excludeCopied bool) error {
	var conds []string
	var args []any
	if bucket > 0 {
		conds, args = append(conds, c.idCol+" >= ?"), append(args, fmt.Sprintf("%02x", bucket))
	}
	if bucket >= 0 && bucket < buckets-1 {
		conds, args = append(conds, c.idCol+" < ?"), append(args, fmt.Sprintf("%02x", bucket+1))
	}
	rangeCond := "1"
	if len(conds) > 0 {
		rangeCond = strings.Join(conds, " AND ")
	}
	where := rangeCond
	if excludeCopied {
		where += " AND " + c.idCol + " NOT IN (SELECT " + c.idCol + " FROM " + c.job.table(c.next) + " WHERE " + rangeCond + ")"
		args = append(args, args...)
	}
	if !c.content {
		cols := strings.Join(c.cols, ",")
		query := "INSERT INTO " + c.job.table(c.next) + " (" + cols + ") SELECT " + cols + " FROM " + c.job.table(c.table) + " FINAL WHERE " + where
		if err := c.job.db.Conn().Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("copy %s bucket %d: %w", c.table, bucket, err)
		}
		return nil
	}
	rows, err := c.job.db.Conn().Query(ctx, "SELECT "+strings.Join(c.cols, ",")+" FROM "+c.job.table(c.table)+" FINAL WHERE "+where, args...)
	if err != nil {
		return fmt.Errorf("read %s bucket %d: %w", c.table, bucket, err)
	}
	defer func() { _ = rows.Close() }()
	var batch []*genericRow
	size := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := c.job.transformContent(ctx, batch); err != nil {
			return err
		}
		if err := c.job.insertRows(ctx, c.next, batch); err != nil {
			return err
		}
		c.job.cp.Rows += int64(len(batch))
		batch, size = nil, 0
		return c.job.hook(c.table + ":flush")
	}
	err = scanRows(rows, func(r *genericRow) (bool, error) {
		batch = append(batch, r)
		size += len(r.str("raw"))
		if len(batch) >= c.job.opts.BatchRows || size >= c.job.opts.BatchBytes {
			return true, flush()
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("copy %s bucket %d: %w", c.table, bucket, err)
	}
	return flush()
}

// transformContent splices blobs out of legacy content and fills the first
// session from the lookup table. Rows that already reference blobs are v2.
func (j *job) transformContent(ctx context.Context, batch []*genericRow) error {
	var lookup []string
	for _, r := range batch {
		if r.str("session_id") == "" {
			lookup = append(lookup, r.str("content_id"))
		}
	}
	sessions := map[string]string{}
	if len(lookup) > 0 {
		rows, err := j.db.Conn().Query(ctx, "SELECT content_id, session_id FROM "+j.table(sessionsTmp)+" WHERE content_id IN (?)", lookup)
		if err != nil {
			return fmt.Errorf("read content sessions: %w", err)
		}
		for rows.Next() {
			var id, session string
			if err = rows.Scan(&id, &session); err != nil {
				_ = rows.Close()
				return err
			}
			sessions[id] = session
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	var blobs []splice.Blob
	for _, r := range batch {
		if r.str("session_id") == "" {
			r.set("session_id", sessions[r.str("content_id")])
		}
		if ids, _ := r.get("blob_ids").([]string); len(ids) > 0 {
			continue
		}
		enc := splice.EncodeDocument([]byte(r.str("raw")))
		if len(enc.IDs) == 0 {
			continue
		}
		r.set("raw", string(enc.Body))
		r.set("blob_ids", enc.IDs)
		r.set("blob_offsets", enc.Offsets)
		blobs = append(blobs, enc.Blobs...)
	}
	return j.ensureBlobs(ctx, blobs)
}
