package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
	log "github.com/sirupsen/logrus"
)

//go:embed staging/*.sql
var stagingFiles embed.FS

// StagingDDL returns the CREATE TABLE DDL for a storage-v2 staging table
// with {database} substituted using the same quoting convention as migrations.
func StagingDDL(db *clickhouse.DB, tableName string) (string, error) {
	switch tableName {
	case "transcript_content_next", "transcript_entries_next":
	default:
		return "", fmt.Errorf("unknown staging table %q", tableName)
	}
	data, err := stagingFiles.ReadFile("staging/" + tableName + ".sql")
	if err != nil {
		return "", fmt.Errorf("read staging ddl %s: %w", tableName, err)
	}
	return strings.TrimSpace(strings.ReplaceAll(string(data), "{database}", "`"+db.Database()+"`")), nil
}

// PickHeaders resolves headers from the typed map column when populated,
// falling back to the legacy JSON string column (preserving nil vs empty map).
func PickHeaders(m map[string][]string, legacy string) map[string][]string {
	if len(m) > 0 {
		return m
	}
	if legacy == "" {
		return nil
	}
	var h map[string][]string
	if err := json.Unmarshal([]byte(legacy), &h); err != nil {
		return nil
	}
	return h
}

// EncodeHeaders splits headers into the v2 map column and the legacy JSON column
// so that nil, empty non-nil map, and populated maps round-trip distinctly.
func EncodeHeaders(h map[string][]string) (m map[string][]string, legacy string) {
	if len(h) > 0 {
		return h, ""
	}
	if h != nil {
		return nil, "{}"
	}
	return nil, "null"
}

func uniqueStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func loadBlobs(ctx context.Context, db *clickhouse.DB, ids []string) (map[string][]byte, error) {
	ids = uniqueStrings(ids)
	out := make(map[string][]byte, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Conn().Query(ctx, "SELECT blob_id,encoding,data FROM "+table(db, "transcript_blobs")+" WHERE blob_id IN (?)", ids)
	if err != nil {
		return nil, fmt.Errorf("load transcript blobs: %w", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			log.WithError(errClose).Warn("close transcript blob rows")
		}
	}()
	for rows.Next() {
		var id, encStr, data string
		if err = rows.Scan(&id, &encStr, &data); err != nil {
			return nil, fmt.Errorf("scan transcript blob: %w", err)
		}
		if _, ok := out[id]; ok {
			continue
		}
		enc, errParse := splice.ParseEncoding(encStr)
		if errParse != nil {
			return nil, fmt.Errorf("blob %s: %w", id, errParse)
		}
		out[id] = splice.Text(enc, []byte(data))
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate transcript blobs: %w", err)
	}
	return out, nil
}

func makeResolver(blobs, tools map[string][]byte) splice.Resolver {
	return splice.Resolver{
		Blob: func(id string) ([]byte, error) {
			b, ok := blobs[id]
			if !ok {
				return nil, fmt.Errorf("missing blob %s: %w", id, ErrNotFound)
			}
			return b, nil
		},
		Tools: func(id string) ([]byte, error) {
			t, ok := tools[id]
			if !ok {
				return nil, fmt.Errorf("missing tools %s: %w", id, ErrNotFound)
			}
			return t, nil
		},
	}
}

// LoadContent batch-loads transcript_content rows without FINAL and restores
// any spliced blob placeholders from transcript_blobs in one query.
func LoadContent(ctx context.Context, db *clickhouse.DB, ids []string) (map[string][]byte, error) {
	ids = uniqueStrings(ids)
	out := make(map[string][]byte, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Conn().Query(ctx, "SELECT content_id,raw,blob_ids,blob_offsets FROM "+table(db, "transcript_content")+" WHERE content_id IN (?)", ids)
	if err != nil {
		return nil, fmt.Errorf("load transcript content: %w", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			log.WithError(errClose).Warn("close transcript content rows")
		}
	}()
	type contentRow struct {
		raw     string
		blobIDs []string
		offsets []uint32
	}
	pending := make(map[string]contentRow, len(ids))
	var allBlobIDs []string
	for rows.Next() {
		var contentID, raw string
		var blobIDs []string
		var offsets []uint32
		if err = rows.Scan(&contentID, &raw, &blobIDs, &offsets); err != nil {
			return nil, fmt.Errorf("scan transcript content: %w", err)
		}
		if _, alreadyDone := out[contentID]; alreadyDone {
			continue
		}
		if len(blobIDs) == 0 && len(offsets) == 0 {
			delete(pending, contentID)
			out[contentID] = []byte(raw)
			continue
		}
		if _, exists := pending[contentID]; !exists {
			pending[contentID] = contentRow{raw: raw, blobIDs: blobIDs, offsets: offsets}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate transcript content: %w", err)
	}
	if len(pending) == 0 {
		return out, nil
	}
	for _, row := range pending {
		allBlobIDs = append(allBlobIDs, row.blobIDs...)
	}
	blobs, err := loadBlobs(ctx, db, allBlobIDs)
	if err != nil {
		return nil, err
	}
	resolver := makeResolver(blobs, nil)
	for contentID, row := range pending {
		decoded, errDecode := splice.Decode([]byte(row.raw), row.blobIDs, row.offsets, resolver)
		if errDecode != nil {
			return nil, fmt.Errorf("decode transcript content %s: %w", contentID, errDecode)
		}
		out[contentID] = decoded
	}
	return out, nil
}

func decodePayload(ctx context.Context, db *clickhouse.DB, stored []byte, refIDs []string, refOffsets []uint32) ([]byte, error) {
	if len(refIDs) == 0 && len(refOffsets) == 0 {
		return append([]byte(nil), stored...), nil
	}
	blobIDs, toolIDs, err := splice.Split(stored, refIDs, refOffsets)
	if err != nil {
		return nil, err
	}
	blobs, err := loadBlobs(ctx, db, blobIDs)
	if err != nil {
		return nil, err
	}
	tools, err := LoadContent(ctx, db, toolIDs)
	if err != nil {
		return nil, err
	}
	return splice.Decode(stored, refIDs, refOffsets, makeResolver(blobs, tools))
}

func verifyResponseBytes(body []byte, expected uint64, storageVersion uint8) error {
	if storageVersion > 0 && uint64(len(body)) != expected {
		return fmt.Errorf("decoded response length %d does not match response_body_bytes %d", len(body), expected)
	}
	return nil
}

// ResponseBody loads and decodes a single client (attempt == 0) or upstream
// (attempt > 0) response body, resolving spliced blobs/tools and derived bases.
func ResponseBody(ctx context.Context, db *clickhouse.DB, requestID string, attempt int) ([]byte, error) {
	if attempt == 0 {
		var body string
		var bodyBytes uint64
		var refIDs []string
		var refOffsets []uint32
		var storageVersion uint8
		query := "SELECT response_body,response_body_bytes,response_ref_ids,response_ref_offsets,storage_version FROM " + table(db, "requests") + " FINAL WHERE request_id = ? ORDER BY started_at DESC LIMIT 1 SETTINGS use_skip_indexes_if_final=1"
		err := db.Conn().QueryRow(ctx, query, requestID).Scan(&body, &bodyBytes, &refIDs, &refOffsets, &storageVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		decoded, err := decodePayload(ctx, db, []byte(body), refIDs, refOffsets)
		if err != nil {
			return nil, fmt.Errorf("decode request %s response: %w", requestID, err)
		}
		if err = verifyResponseBytes(decoded, bodyBytes, storageVersion); err != nil {
			return nil, fmt.Errorf("request %s: %w", requestID, err)
		}
		return decoded, nil
	}
	var body, baseStr string
	var bodyBytes uint64
	var refIDs []string
	var refOffsets []uint32
	var prefix, suffix uint32
	var storageVersion uint8
	query := "SELECT response_body,response_body_bytes,response_ref_ids,response_ref_offsets,response_base,response_base_prefix,response_base_suffix,storage_version FROM " + table(db, "attempts") + " FINAL WHERE request_id = ? AND attempt_index = ? LIMIT 1 SETTINGS use_skip_indexes_if_final=1"
	err := db.Conn().QueryRow(ctx, query, requestID, uint32(attempt)).Scan(&body, &bodyBytes, &refIDs, &refOffsets, &baseStr, &prefix, &suffix, &storageVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	base, err := splice.ParseBase(baseStr)
	if err != nil {
		return nil, fmt.Errorf("request %s attempt %d: %w", requestID, attempt, err)
	}
	hunk, err := decodePayload(ctx, db, []byte(body), refIDs, refOffsets)
	if err != nil {
		return nil, fmt.Errorf("decode request %s attempt %d response: %w", requestID, attempt, err)
	}
	out := hunk
	if base != splice.BaseInline {
		client, errClient := ResponseBody(ctx, db, requestID, 0)
		if errClient != nil {
			return nil, fmt.Errorf("load client base for request %s attempt %d: %w", requestID, attempt, errClient)
		}
		out, err = (splice.Derived{Base: base, Prefix: prefix, Suffix: suffix, Hunk: hunk}).Apply(client)
		if err != nil {
			return nil, fmt.Errorf("apply derived base for request %s attempt %d: %w", requestID, attempt, err)
		}
	}
	if err = verifyResponseBytes(out, bodyBytes, storageVersion); err != nil {
		return nil, fmt.Errorf("request %s attempt %d: %w", requestID, attempt, err)
	}
	return out, nil
}

// ClientResponses batch-loads and decodes client response bodies for all given request IDs.
func ClientResponses(ctx context.Context, db *clickhouse.DB, requestIDs []string) (map[string][]byte, error) {
	requestIDs = uniqueStrings(requestIDs)
	out := make(map[string][]byte, len(requestIDs))
	if len(requestIDs) == 0 {
		return out, nil
	}
	rows, err := db.Conn().Query(ctx, "SELECT request_id,response_body,response_body_bytes,response_ref_ids,response_ref_offsets,storage_version FROM "+table(db, "requests")+" FINAL WHERE request_id IN (?)", requestIDs)
	if err != nil {
		return nil, fmt.Errorf("load client responses: %w", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			log.WithError(errClose).Warn("close client response rows")
		}
	}()
	type respRow struct {
		id             string
		body           []byte
		bodyBytes      uint64
		refIDs         []string
		refOffsets     []uint32
		storageVersion uint8
	}
	var fetched []respRow
	var allBlobIDs, allToolIDs []string
	for rows.Next() {
		var r respRow
		var body string
		if err = rows.Scan(&r.id, &body, &r.bodyBytes, &r.refIDs, &r.refOffsets, &r.storageVersion); err != nil {
			return nil, fmt.Errorf("scan client response: %w", err)
		}
		r.body = []byte(body)
		if len(r.refIDs) > 0 || len(r.refOffsets) > 0 {
			blobIDs, toolIDs, errSplit := splice.Split(r.body, r.refIDs, r.refOffsets)
			if errSplit != nil {
				return nil, fmt.Errorf("split request %s response refs: %w", r.id, errSplit)
			}
			allBlobIDs = append(allBlobIDs, blobIDs...)
			allToolIDs = append(allToolIDs, toolIDs...)
		}
		fetched = append(fetched, r)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate client responses: %w", err)
	}
	blobs, err := loadBlobs(ctx, db, allBlobIDs)
	if err != nil {
		return nil, err
	}
	tools, err := LoadContent(ctx, db, allToolIDs)
	if err != nil {
		return nil, err
	}
	resolver := makeResolver(blobs, tools)
	for _, r := range fetched {
		decoded, errDecode := splice.Decode(r.body, r.refIDs, r.refOffsets, resolver)
		if errDecode != nil {
			return nil, fmt.Errorf("decode request %s response: %w", r.id, errDecode)
		}
		if err = verifyResponseBytes(decoded, r.bodyBytes, r.storageVersion); err != nil {
			return nil, fmt.Errorf("request %s: %w", r.id, err)
		}
		out[r.id] = decoded
	}
	return out, nil
}
