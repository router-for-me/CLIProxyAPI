package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/record"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/transcript"
)

var ErrNotFound = errors.New("telemetry request not found")

type ErrorLog struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
}

func table(db *clickhouse.DB, name string) string { return "`" + db.Database() + "`." + name }

func ErrorLogs(ctx context.Context, db *clickhouse.DB) ([]ErrorLog, error) {
	// Report uncompressed payload bytes in one query. The downloaded legacy
	// rendering adds section framing, so its final byte length can differ.
	query := "WITH error_requests AS (SELECT * FROM " + table(db, "requests") + " FINAL WHERE detail='error') " +
		"SELECT r.request_id,r.started_at,r.response_body_bytes+length(r.request_body_raw)+length(r.request_headers)+if(empty(r.request_header_map),0,length(toJSONString(r.request_header_map)))+length(r.response_headers)+if(empty(r.response_header_map),0,length(toJSONString(r.response_header_map)))+length(r.websocket_timeline)+ifNull(c.bytes,0)+ifNull(a.bytes,0) " +
		"FROM error_requests r LEFT JOIN (" +
		"SELECT x.request_id,sum(c.bytes) AS bytes FROM (SELECT request_id,arrayJoin(content_ids) AS content_id FROM " + table(db, "request_contexts") + " FINAL WHERE request_id IN (SELECT request_id FROM error_requests)) x " +
		"INNER JOIN (SELECT content_id,bytes FROM " + table(db, "transcript_content") + " FINAL) c ON x.content_id=c.content_id GROUP BY x.request_id) c ON r.request_id=c.request_id " +
		"LEFT JOIN (SELECT request_id,sum(response_body_bytes+length(request_body_raw)+length(request_headers)+if(empty(request_header_map),0,length(toJSONString(request_header_map)))+length(response_headers)+if(empty(response_header_map),0,length(toJSONString(response_header_map)))+length(websocket_timeline)) AS bytes FROM " + table(db, "attempts") + " FINAL WHERE request_id IN (SELECT request_id FROM error_requests) GROUP BY request_id) a ON r.request_id=a.request_id ORDER BY r.started_at DESC"
	rows, err := db.Conn().Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ErrorLog{}
	for rows.Next() {
		var id string
		var at time.Time
		var size uint64
		if err = rows.Scan(&id, &at, &size); err != nil {
			return nil, err
		}
		out = append(out, ErrorLog{Name: "error-" + id + ".log", Size: int64(size), Modified: at.Unix()})
	}
	return out, rows.Err()
}

func value(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// Request retrieves a record and reconstructs each request body from its exact context content.
func Request(ctx context.Context, db *clickhouse.DB, id string) (*record.Request, error) {
	var r record.Request
	var first, finished *time.Time
	var reqHeaders, respHeaders, envelope, raw, response, timeline string
	var reqHeaderMap, respHeaderMap map[string][]string
	var status uint16
	var respBytes uint64
	var respRefIDs []string
	var respRefOffsets []uint32
	var storageVersion uint8
	q := "SELECT request_id,proxy_request_id,started_at,first_chunk_at,finished_at,method,url,client_format,transport,actor_key_id,session_id,detail,source,request_headers,response_headers,request_header_map,response_header_map,envelope_content_id,request_body_raw,status,response_body,response_body_bytes,response_ref_ids,response_ref_offsets,response_truncated,websocket_timeline,errors,storage_version FROM " + table(db, "requests") + " FINAL WHERE "
	scan := func(query string, args ...any) error {
		return db.Conn().QueryRow(ctx, q+query, args...).Scan(&r.RequestID, &r.ProxyRequestID, &r.StartedAt, &first, &finished, &r.Method, &r.URL, &r.ClientFormat, &r.Transport, &r.ActorKeyID, &r.SessionID, &r.Detail, &r.Source, &reqHeaders, &respHeaders, &reqHeaderMap, &respHeaderMap, &envelope, &raw, &status, &response, &respBytes, &respRefIDs, &respRefOffsets, &r.ResponseTruncated, &timeline, &r.Errors, &storageVersion)
	}
	err := scan("request_id = ? ORDER BY started_at DESC LIMIT 1 SETTINGS use_skip_indexes_if_final=1", id)
	if errors.Is(err, sql.ErrNoRows) {
		err = scan("request_id = ? OR endsWith(request_id, ?) OR proxy_request_id = ? ORDER BY (request_id = ?) DESC, started_at DESC LIMIT 1", id, id, id, id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.FirstChunkAt = value(first)
	r.FinishedAt = value(finished)
	r.Headers = PickHeaders(reqHeaderMap, reqHeaders)
	r.ResponseHeaders = PickHeaders(respHeaderMap, respHeaders)
	r.Status = int(status)
	r.WebsocketTimeline = []byte(timeline)
	if envelope == "" {
		r.Body = []byte(raw)
	} else {
		r.Body, err = rebuild(ctx, db, r.RequestID, 0, transcript.Format(r.ClientFormat), envelope)
		if err != nil {
			return nil, err
		}
	}
	rows, err := db.Conn().Query(ctx, "SELECT attempt_index,started_at,response_at,method,url,upstream_format,transport,provider,auth_id,auth_label,auth_type,request_headers,request_header_map,envelope_content_id,request_body_raw,status,response_headers,response_header_map,response_body,response_body_bytes,response_ref_ids,response_ref_offsets,response_base,response_base_prefix,response_base_suffix,response_truncated,websocket_timeline,errors,storage_version FROM "+table(db, "attempts")+" FINAL WHERE request_id=? ORDER BY attempt_index", r.RequestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type pending struct {
		index          int
		envelope, raw  string
		resp           []byte
		respBytes      uint64
		refIDs         []string
		refOffsets     []uint32
		base           splice.Base
		basePrefix     uint32
		baseSuffix     uint32
		storageVersion uint8
	}
	var pendingAttempts []pending
	var allBlobIDs, allToolIDs []string
	reqRespBytes := []byte(response)
	if len(respRefIDs) > 0 || len(respRefOffsets) > 0 {
		blobIDs, toolIDs, errSplit := splice.Split(reqRespBytes, respRefIDs, respRefOffsets)
		if errSplit != nil {
			return nil, fmt.Errorf("split request %s response refs: %w", r.RequestID, errSplit)
		}
		allBlobIDs = append(allBlobIDs, blobIDs...)
		allToolIDs = append(allToolIDs, toolIDs...)
	}
	for rows.Next() {
		var a record.Attempt
		var idx uint32
		var at *time.Time
		var h, rh, env, body, resp, ws, baseStr string
		var hMap, rhMap map[string][]string
		var code uint16
		var aRespBytes uint64
		var aRefIDs []string
		var aRefOffsets []uint32
		var basePrefix, baseSuffix uint32
		var aStorageVersion uint8
		if err = rows.Scan(&idx, &a.StartedAt, &at, &a.Method, &a.URL, &a.UpstreamFormat, &a.Transport, &a.Provider, &a.AuthID, &a.AuthLabel, &a.AuthType, &h, &hMap, &env, &body, &code, &rh, &rhMap, &resp, &aRespBytes, &aRefIDs, &aRefOffsets, &baseStr, &basePrefix, &baseSuffix, &a.ResponseTruncated, &ws, &a.Errors, &aStorageVersion); err != nil {
			return nil, err
		}
		base, errBase := splice.ParseBase(baseStr)
		if errBase != nil {
			return nil, fmt.Errorf("request %s attempt %d: %w", r.RequestID, idx, errBase)
		}
		a.Index = int(idx)
		a.ResponseAt = value(at)
		a.Headers = PickHeaders(hMap, h)
		a.ResponseHeaders = PickHeaders(rhMap, rh)
		a.Status = int(code)
		a.WebsocketTimeline = []byte(ws)
		respRaw := []byte(resp)
		if len(aRefIDs) > 0 || len(aRefOffsets) > 0 {
			blobIDs, toolIDs, errSplit := splice.Split(respRaw, aRefIDs, aRefOffsets)
			if errSplit != nil {
				return nil, fmt.Errorf("split request %s attempt %d response refs: %w", r.RequestID, idx, errSplit)
			}
			allBlobIDs = append(allBlobIDs, blobIDs...)
			allToolIDs = append(allToolIDs, toolIDs...)
		}
		pendingAttempts = append(pendingAttempts, pending{
			index:          len(r.Attempts),
			envelope:       env,
			raw:            body,
			resp:           respRaw,
			respBytes:      aRespBytes,
			refIDs:         aRefIDs,
			refOffsets:     aRefOffsets,
			base:           base,
			basePrefix:     basePrefix,
			baseSuffix:     baseSuffix,
			storageVersion: aStorageVersion,
		})
		r.Attempts = append(r.Attempts, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	blobs, err := loadBlobs(ctx, db, allBlobIDs)
	if err != nil {
		return nil, err
	}
	tools, err := LoadContent(ctx, db, allToolIDs)
	if err != nil {
		return nil, err
	}
	resolver := makeResolver(blobs, tools)

	r.Response, err = splice.Decode(reqRespBytes, respRefIDs, respRefOffsets, resolver)
	if err != nil {
		return nil, fmt.Errorf("decode request %s response: %w", r.RequestID, err)
	}
	if err = verifyResponseBytes(r.Response, respBytes, storageVersion); err != nil {
		return nil, fmt.Errorf("request %s: %w", r.RequestID, err)
	}

	for _, p := range pendingAttempts {
		a := &r.Attempts[p.index]
		hunk, errDecode := splice.Decode(p.resp, p.refIDs, p.refOffsets, resolver)
		if errDecode != nil {
			return nil, fmt.Errorf("decode request %s attempt %d response: %w", r.RequestID, a.Index, errDecode)
		}
		if p.base != splice.BaseInline {
			a.Response, err = (splice.Derived{
				Base:   p.base,
				Prefix: p.basePrefix,
				Suffix: p.baseSuffix,
				Hunk:   hunk,
			}).Apply(r.Response)
			if err != nil {
				return nil, fmt.Errorf("apply derived base for request %s attempt %d: %w", r.RequestID, a.Index, err)
			}
		} else {
			a.Response = hunk
		}
		if err = verifyResponseBytes(a.Response, p.respBytes, p.storageVersion); err != nil {
			return nil, fmt.Errorf("request %s attempt %d: %w", r.RequestID, a.Index, err)
		}
		if p.envelope == "" {
			a.Body = []byte(p.raw)
		} else {
			a.Body, err = rebuild(ctx, db, r.RequestID, a.Index, transcript.Format(a.UpstreamFormat), p.envelope)
			if err != nil {
				return nil, err
			}
		}
	}
	return &r, nil
}

func rebuild(ctx context.Context, db *clickhouse.DB, id string, attempt int, f transcript.Format, envelopeID string) ([]byte, error) {
	var ids []string
	err := db.Conn().QueryRow(ctx, "SELECT content_ids FROM "+table(db, "request_contexts")+" FINAL WHERE request_id=? AND attempt_index=? LIMIT 1 SETTINGS use_skip_indexes_if_final=1", id, uint32(attempt)).Scan(&ids)
	if err != nil {
		return nil, fmt.Errorf("read transcript context: %w", err)
	}
	wanted := append(append([]string{}, ids...), envelopeID)
	content, err := LoadContent(ctx, db, wanted)
	if err != nil {
		return nil, err
	}
	envelope, ok := content[envelopeID]
	if !ok {
		return nil, fmt.Errorf("read transcript envelope %s: %w", envelopeID, ErrNotFound)
	}
	raws := make([][]byte, len(ids))
	for n, contentID := range ids {
		var ok bool
		raws[n], ok = content[contentID]
		if !ok {
			return nil, fmt.Errorf("read transcript content %s: %w", contentID, ErrNotFound)
		}
	}
	out, err := transcript.Rebuild(f, envelope, raws)
	if err != nil {
		return nil, fmt.Errorf("rebuild %s: %w", strings.TrimSpace(id), err)
	}
	return out, nil
}
