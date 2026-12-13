package store

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse/chtest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
)

func TestOpenSchedulesImportOnce(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	job, ok, err := db.Job(ctx, LegacyJob)
	if err != nil || !ok || job.State != "pending" {
		t.Fatalf("legacy job = %+v, %v, %v", job, ok, err)
	}
	cjob, ok, err := db.Job(ctx, CompactionJob)
	if err != nil || !ok || cjob.State != "pending" {
		t.Fatalf("compaction job = %+v, %v, %v", cjob, ok, err)
	}
	if err := db.SetJob(ctx, LegacyJob, "done", "finished"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetJob(ctx, CompactionJob, "done", "finished"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	job, _, err = db.Job(ctx, LegacyJob)
	if err != nil || job.State != "done" {
		t.Fatalf("legacy job = %+v, %v", job, err)
	}
	cjob, _, err = db.Job(ctx, CompactionJob)
	if err != nil || cjob.State != "done" {
		t.Fatalf("compaction job = %+v, %v", cjob, err)
	}
}

func TestRetentionDoesNotAlterUnchangedTTL(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	s, err := Open(ctx, db, 30)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetRetention(ctx, 30); err != nil {
		t.Fatal(err)
	}
	// ClickHouse query logs expose whether startup issued expensive ALTERs.
	if err = db.Conn().Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		t.Fatal(err)
	}
	var n uint64
	err = db.Conn().QueryRow(ctx, "SELECT count() FROM system.query_log WHERE type='QueryFinish' AND startsWith(query, ?)", "ALTER TABLE `"+db.Database()+"`.requests MODIFY TTL").Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("unchanged retention repeated ALTER: %d %v", n, err)
	}
	if err = s.SetRetention(ctx, 31); err != nil {
		t.Fatal(err)
	}
	var engine string
	if err = db.Conn().QueryRow(ctx, "SELECT engine_full FROM system.tables WHERE database=? AND name='requests'", db.Database()).Scan(&engine); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(engine, "31") {
		t.Fatal(engine)
	}
}

func TestMigration0008Idempotent(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	data, err := migrations.ReadFile("migrations/0008_storage_v2.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := strings.ReplaceAll(string(data), "{database}", "`"+db.Database()+"`")
	var b strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, ";") {
			b.WriteString(strings.TrimSuffix(trimmed, ";"))
			if stmt := strings.TrimSpace(b.String()); stmt != "" {
				if err := db.Conn().Exec(ctx, stmt); err != nil {
					t.Fatalf("re-run 0008 statement failed: %v\nSQL: %s", err, stmt)
				}
			}
			b.Reset()
		} else {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	if stmt := strings.TrimSpace(b.String()); stmt != "" {
		if err := db.Conn().Exec(ctx, stmt); err != nil {
			t.Fatalf("re-run 0008 trailing statement failed: %v\nSQL: %s", err, stmt)
		}
	}
}

func TestStagingDDLMatchesLiveSchema(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := StagingDDL(db, "nonexistent"); err == nil {
		t.Fatal("expected error for unknown staging table")
	}

	type colSpec struct {
		name string
		typ  string
	}
	loadCols := func(tbl string) []colSpec {
		t.Helper()
		rows, err := db.Conn().Query(ctx, "SELECT name, type FROM system.columns WHERE database = ? AND table = ? ORDER BY position", db.Database(), tbl)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var cols []colSpec
		for rows.Next() {
			var c colSpec
			if err := rows.Scan(&c.name, &c.typ); err != nil {
				t.Fatal(err)
			}
			cols = append(cols, c)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return cols
	}

	pairs := [][2]string{
		{"transcript_content", "transcript_content_next"},
		{"transcript_entries", "transcript_entries_next"},
	}
	for _, p := range pairs {
		ddl, err := StagingDDL(db, p[1])
		if err != nil {
			t.Fatalf("StagingDDL(%s): %v", p[1], err)
		}
		if err := db.Conn().Exec(ctx, ddl); err != nil {
			t.Fatalf("exec staging DDL %s: %v", p[1], err)
		}
		liveCols := loadCols(p[0])
		stagingCols := loadCols(p[1])
		if !reflect.DeepEqual(liveCols, stagingCols) {
			t.Fatalf("column mismatch between %s and %s:\nlive:    %+v\nstaging: %+v", p[0], p[1], liveCols, stagingCols)
		}
	}
}

func TestHeadersEncodeAndPick(t *testing.T) {
	// nil headers
	m, legacy := EncodeHeaders(nil)
	if m != nil || legacy != "null" {
		t.Fatalf("EncodeHeaders(nil) = (%v, %q), want (nil, \"null\")", m, legacy)
	}
	if got := PickHeaders(m, legacy); got != nil {
		t.Fatalf("PickHeaders(nil, \"null\") = %#v, want nil", got)
	}

	// empty non-nil headers
	m, legacy = EncodeHeaders(map[string][]string{})
	if m != nil || legacy != "{}" {
		t.Fatalf("EncodeHeaders({}) = (%v, %q), want (nil, \"{}\")", m, legacy)
	}
	gotEmpty := PickHeaders(m, legacy)
	if gotEmpty == nil || len(gotEmpty) != 0 {
		t.Fatalf("PickHeaders(nil, \"{}\") = %#v, want non-nil empty map", gotEmpty)
	}

	// populated headers
	want := map[string][]string{"Content-Type": {"application/json"}, "X-Multi": {"a", "b"}}
	m, legacy = EncodeHeaders(want)
	if legacy != "" || !reflect.DeepEqual(m, want) {
		t.Fatalf("EncodeHeaders(populated) = (%#v, %q)", m, legacy)
	}
	if got := PickHeaders(m, legacy); !reflect.DeepEqual(got, want) {
		t.Fatalf("PickHeaders(populated) = %#v, want %#v", got, want)
	}

	// legacy fallback when map is empty
	if got := PickHeaders(map[string][]string{}, `{"X-Legacy":["v1"]}`); !reflect.DeepEqual(got, map[string][]string{"X-Legacy": {"v1"}}) {
		t.Fatalf("PickHeaders legacy fallback = %#v", got)
	}
	if got := PickHeaders(nil, ""); got != nil {
		t.Fatalf("PickHeaders(nil, \"\") = %#v, want nil", got)
	}
}

func TestRequestHeadersV2AndLegacy(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	reqTbl := table(db, "requests")
	attTbl := table(db, "attempts")

	// v2 request with populated request headers, empty non-nil response headers, and nil attempt response headers
	reqMap, reqLeg := EncodeHeaders(map[string][]string{"Authorization": {"Bearer ***"}})
	respMap, respLeg := EncodeHeaders(map[string][]string{})
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+reqTbl+" (request_id,proxy_request_id,started_at,method,url,path,client_format,model,stream,status,actor_key_id,session_id,detail,source,transport,request_headers,response_headers,request_header_map,response_header_map,envelope_content_id,response_id,response_body,response_body_bytes,response_truncated,websocket_timeline,errors,request_body_raw,ingested_at,storage_version) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-v2", "proxy-v2", now, "POST", "/v1/responses", "/v1/responses", "openai", "gpt-5", false, uint16(200), "actor", "sess", "full", "live", "http",
		reqLeg, respLeg, reqMap, respMap, "", "", "", uint64(0), false, "", []string{}, "", now, uint8(2),
	); err != nil {
		t.Fatal(err)
	}
	attReqMap, attReqLeg := EncodeHeaders(map[string][]string{"X-Up": {"1"}})
	attRespMap, attRespLeg := EncodeHeaders(nil)
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+attTbl+" (request_id,attempt_index,request_started_at,started_at,method,url,upstream_format,provider,auth_id,auth_label,auth_type,transport,request_headers,request_header_map,envelope_content_id,request_body_raw,status,response_headers,response_header_map,response_body,response_body_bytes,response_truncated,websocket_timeline,errors,response_id,storage_version) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-v2", uint32(1), now, now, "POST", "https://api.example/v1", "openai", "codex", "a1", "l1", "oauth", "http",
		attReqLeg, attReqMap, "", "", uint16(200), attRespLeg, attRespMap, "", uint64(0), false, "", []string{}, "", uint8(2),
	); err != nil {
		t.Fatal(err)
	}

	// client_to_cpa -> populated map
	d, err := RequestHeaders(ctx, db, "proxy-v2", "client_to_cpa")
	if err != nil || len(d.Blocks) != 1 || !reflect.DeepEqual(d.Blocks[0].Headers, map[string][]string{"Authorization": {"Bearer ***"}}) {
		t.Fatalf("client_to_cpa = %+v, err=%v", d, err)
	}
	// cpa_to_client -> empty non-nil map must still produce a block
	d, err = RequestHeaders(ctx, db, "proxy-v2", "cpa_to_client")
	if err != nil || len(d.Blocks) != 1 || d.Blocks[0].Headers == nil || len(d.Blocks[0].Headers) != 0 {
		t.Fatalf("cpa_to_client = %+v, err=%v", d, err)
	}
	// cpa_to_provider -> populated attempt map
	d, err = RequestHeaders(ctx, db, "proxy-v2", "cpa_to_provider")
	if err != nil || len(d.Blocks) != 1 || !reflect.DeepEqual(d.Blocks[0].Headers, map[string][]string{"X-Up": {"1"}}) {
		t.Fatalf("cpa_to_provider = %+v, err=%v", d, err)
	}
	// provider_to_cpa -> nil headers must drop the block
	d, err = RequestHeaders(ctx, db, "proxy-v2", "provider_to_cpa")
	if err != nil || len(d.Blocks) != 0 {
		t.Fatalf("provider_to_cpa = %+v, err=%v (want 0 blocks)", d, err)
	}
}

func TestLoadContentResponsesAndRequestV2(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	if _, err := Open(ctx, db, 30); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Build base64 payloads >= MinPayload (256 chars)
	rawBytes1 := bytes.Repeat([]byte("binary-payload-1-"), 30)
	b64Std := base64.StdEncoding.EncodeToString(rawBytes1)
	rawBytes2 := bytes.Repeat([]byte("url-payload-2-?!~"), 30)
	b64URL := base64.RawURLEncoding.EncodeToString(rawBytes2)

	// 1. Test LoadContent with spliced blob + legacy content
	docOrig := []byte(`{"role":"user","image":"data:image/png;base64,` + b64Std + `"}`)
	encDoc := splice.EncodeDocument(docOrig)
	if len(encDoc.Blobs) != 1 {
		t.Fatalf("expected 1 blob in doc, got %d", len(encDoc.Blobs))
	}
	for _, b := range encDoc.Blobs {
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "transcript_blobs")+" (blob_id,encoding,data,bytes,first_observed_at) VALUES (?,?,?,?,?)",
			b.ID, b.Encoding.String(), string(b.Data), uint64(len(splice.Text(b.Encoding, b.Data))), now,
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at,session_id,blob_ids,blob_offsets) VALUES (?,?,?,?,?,?,?,?,?)",
		"cid-spliced", "element", string(encDoc.Body), "", uint64(len(docOrig)), now, "sess-1", encDoc.IDs, encDoc.Offsets,
	); err != nil {
		t.Fatal(err)
	}
	legacyRaw := []byte(`{"role":"assistant","text":"plain"}`)
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at) VALUES (?,?,?,?,?,?)",
		"cid-legacy", "element", string(legacyRaw), "plain", uint64(len(legacyRaw)), now,
	); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadContent(ctx, db, []string{"cid-spliced", "cid-legacy", "cid-spliced"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded["cid-spliced"], docOrig) {
		t.Fatalf("LoadContent spliced mismatch: got %q, want %q", loaded["cid-spliced"], docOrig)
	}
	if !bytes.Equal(loaded["cid-legacy"], legacyRaw) {
		t.Fatalf("LoadContent legacy mismatch: got %q, want %q", loaded["cid-legacy"], legacyRaw)
	}

	// 2. Build v2 client response with tools + blob + >= 4096 bytes for derived attempts
	toolsJSON := `[{"type":"function","name":"tool_alpha","description":"` + strings.Repeat("describe-tool-", 25) + `"}]`
	paddingLines := strings.Repeat("data: {\"chunk\":\"hello world streaming line\"}\n", 120)
	clientOrig := []byte("data: {\"object\":\"response\",\"tools\":" + toolsJSON + ",\"blob\":\"" + b64URL + "\"}\n" + paddingLines)
	encClient := splice.EncodeResponse(clientOrig)
	if len(encClient.Blobs) != 1 || len(encClient.Tools) != 1 {
		t.Fatalf("expected 1 blob and 1 tools in client response, got blobs=%d tools=%d", len(encClient.Blobs), len(encClient.Tools))
	}
	for _, b := range encClient.Blobs {
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "transcript_blobs")+" (blob_id,encoding,data,bytes,first_observed_at) VALUES (?,?,?,?,?)",
			b.ID, b.Encoding.String(), string(b.Data), uint64(len(splice.Text(b.Encoding, b.Data))), now,
		); err != nil {
			t.Fatal(err)
		}
	}
	for _, tl := range encClient.Tools {
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at,session_id) VALUES (?,?,?,?,?,?,?)",
			tl.ID, "tools", string(tl.Raw), "", uint64(len(tl.Raw)), now, "sess-1",
		); err != nil {
			t.Fatal(err)
		}
	}

	reqHMap, reqHLeg := EncodeHeaders(map[string][]string{"X-Client": {"yes"}})
	respHMap, respHLeg := EncodeHeaders(map[string][]string{"Content-Type": {"text/event-stream"}})
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "requests")+" (request_id,proxy_request_id,started_at,method,url,path,client_format,model,stream,status,actor_key_id,session_id,detail,source,transport,request_headers,response_headers,request_header_map,response_header_map,envelope_content_id,response_id,response_body,response_body_bytes,response_ref_ids,response_ref_offsets,response_truncated,websocket_timeline,errors,request_body_raw,ingested_at,storage_version) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-1", "proxy-1", now, "POST", "/v1/responses", "/v1/responses", "openai", "gpt-5", true, uint16(500), "actor", "sess-1", "error", "live", "http",
		reqHLeg, respHLeg, reqHMap, respHMap, "", "", string(encClient.Body), uint64(len(clientOrig)), encClient.IDs, encClient.Offsets, false, "", []string{"boom"}, "{}", now, uint8(2),
	); err != nil {
		t.Fatal(err)
	}

	// Attempt 1: derived from request (BaseRequest)
	att1Orig := bytes.Replace(clientOrig, []byte("hello world"), []byte("HELLO WORLD"), 1)
	d1, ok := splice.Derive(att1Orig, clientOrig)
	if !ok || d1.Base != splice.BaseRequest {
		t.Fatalf("expected BaseRequest derivation, got ok=%v base=%v", ok, d1.Base)
	}
	// Attempt 2: derived from request without LF (BaseRequestWithoutLF)
	att2Orig := bytes.ReplaceAll(clientOrig, []byte{'\n'}, nil)
	d2, ok := splice.Derive(att2Orig, clientOrig)
	if !ok || d2.Base != splice.BaseRequestWithoutLF {
		t.Fatalf("expected BaseRequestWithoutLF derivation, got ok=%v base=%v", ok, d2.Base)
	}
	// Attempt 3: inline v2 attempt with blob
	att3Orig := []byte(`{"error":"upstream failed","detail":"` + b64Std + `"}`)
	encAtt3 := splice.EncodeResponse(att3Orig)
	if len(encAtt3.Blobs) != 1 {
		t.Fatalf("expected 1 blob in attempt 3, got %d", len(encAtt3.Blobs))
	}

	insertAttempt := func(idx uint32, body []byte, origLen uint64, refIDs []string, refOffsets []uint32, base splice.Base, prefix, suffix uint32) {
		t.Helper()
		aHMap, aHLeg := EncodeHeaders(map[string][]string{"X-Attempt": {"ok"}})
		aRHMap, aRHLeg := EncodeHeaders(map[string][]string{"X-Resp": {"up"}})
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "attempts")+" (request_id,attempt_index,request_started_at,started_at,method,url,upstream_format,provider,auth_id,auth_label,auth_type,transport,request_headers,request_header_map,envelope_content_id,request_body_raw,status,response_headers,response_header_map,response_body,response_body_bytes,response_ref_ids,response_ref_offsets,response_base,response_base_prefix,response_base_suffix,response_truncated,websocket_timeline,errors,response_id,storage_version) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			"req-1", idx, now, now, "POST", "https://api.example/v1", "openai", "codex", "a1", "l1", "oauth", "http",
			aHLeg, aHMap, "", "{}", uint16(500), aRHLeg, aRHMap, string(body), origLen, refIDs, refOffsets, base.String(), prefix, suffix, false, "", []string{}, "", uint8(2),
		); err != nil {
			t.Fatal(err)
		}
	}
	insertAttempt(1, d1.Hunk, uint64(len(att1Orig)), nil, nil, d1.Base, d1.Prefix, d1.Suffix)
	insertAttempt(2, d2.Hunk, uint64(len(att2Orig)), nil, nil, d2.Base, d2.Prefix, d2.Suffix)
	insertAttempt(3, encAtt3.Body, uint64(len(att3Orig)), encAtt3.IDs, encAtt3.Offsets, splice.BaseInline, 0, 0)

	// Legacy v0 request
	legacyResp := []byte(`{"legacy":true}`)
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "requests")+" (request_id,proxy_request_id,started_at,method,url,path,client_format,model,stream,status,actor_key_id,session_id,detail,source,transport,request_headers,response_headers,envelope_content_id,response_id,response_body,response_truncated,websocket_timeline,errors,request_body_raw,ingested_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-v0", "proxy-v0", now.Add(-time.Second), "POST", "/v1/chat", "/v1/chat", "openai", "gpt-4", false, uint16(500), "actor", "sess-0", "error", "live", "http",
		`{"X-Old":["1"]}`, `{"X-Old-Resp":["2"]}`, "", "", string(legacyResp), false, "", []string{}, "{}", now,
	); err != nil {
		t.Fatal(err)
	}

	// Verify ResponseBody
	for attempt, want := range map[int][]byte{0: clientOrig, 1: att1Orig, 2: att2Orig, 3: att3Orig} {
		got, err := ResponseBody(ctx, db, "req-1", attempt)
		if err != nil {
			t.Fatalf("ResponseBody(req-1, %d): %v", attempt, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("ResponseBody(req-1, %d) mismatch: got len %d, want len %d", attempt, len(got), len(want))
		}
	}
	if _, err := ResponseBody(ctx, db, "missing", 0); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// Verify ClientResponses
	batch, err := ClientResponses(ctx, db, []string{"req-1", "req-v0", "req-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(batch["req-1"], clientOrig) || !bytes.Equal(batch["req-v0"], legacyResp) {
		t.Fatalf("ClientResponses mismatch: req-1 len=%d, req-v0=%q", len(batch["req-1"]), batch["req-v0"])
	}

	// Verify Request()
	rec, err := Request(ctx, db, "req-1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rec.Headers, map[string][]string{"X-Client": {"yes"}}) {
		t.Fatalf("Request headers = %#v", rec.Headers)
	}
	if !reflect.DeepEqual(rec.ResponseHeaders, map[string][]string{"Content-Type": {"text/event-stream"}}) {
		t.Fatalf("Request response headers = %#v", rec.ResponseHeaders)
	}
	if !bytes.Equal(rec.Response, clientOrig) {
		t.Fatalf("Request.Response mismatch: got len %d, want len %d", len(rec.Response), len(clientOrig))
	}
	if len(rec.Attempts) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(rec.Attempts))
	}
	for i, want := range [][]byte{att1Orig, att2Orig, att3Orig} {
		if !bytes.Equal(rec.Attempts[i].Response, want) {
			t.Fatalf("Attempt %d response mismatch: got len %d, want len %d", i+1, len(rec.Attempts[i].Response), len(want))
		}
	}

	recV0, err := Request(ctx, db, "req-v0")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recV0.Headers, map[string][]string{"X-Old": {"1"}}) || !bytes.Equal(recV0.Response, legacyResp) {
		t.Fatalf("legacy Request mismatch: %+v", recV0)
	}

	// Verify ErrorLogs() uses response_body_bytes and header maps
	logs, err := ErrorLogs(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 error logs, got %d", len(logs))
	}
	if logs[0].Name != "error-req-1.log" || logs[0].Size < int64(len(clientOrig)+len(att1Orig)+len(att2Orig)+len(att3Orig)) {
		t.Fatalf("unexpected v2 ErrorLog entry: %+v", logs[0])
	}
	if logs[1].Name != "error-req-v0.log" || logs[1].Size <= 0 {
		t.Fatalf("unexpected v0 ErrorLog entry: %+v", logs[1])
	}
}

func TestGCStorageV2(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	s, err := Open(ctx, db, 30)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.AddDate(0, 0, -60)

	// Insert 4 old blobs: 3 referenced (by content, request, attempt) and 1 orphan
	for _, id := range []string{"blob-content", "blob-req", "blob-att", "blob-orphan"} {
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "transcript_blobs")+" (blob_id,encoding,data,bytes,first_observed_at) VALUES (?,?,?,?,?)",
			id, "std", "data", uint64(4), old,
		); err != nil {
			t.Fatal(err)
		}
	}
	// Insert content rows:
	// - cid-kept-blob: recent content referencing blob-content
	// - cid-req-tool: old tools content referenced by requests.response_ref_ids
	// - cid-att-tool: old tools content referenced by attempts.response_ref_ids
	// - cid-orphan: old unreferenced content
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at,blob_ids,blob_offsets) VALUES (?,?,?,?,?,?,?,?)",
		"cid-kept-blob", "element", "raw", "", uint64(3), now, []string{"blob-content"}, []uint32{0},
	); err != nil {
		t.Fatal(err)
	}
	for _, cid := range []string{"cid-req-tool", "cid-att-tool", "cid-orphan"} {
		if err := db.Conn().Exec(ctx,
			"INSERT INTO "+table(db, "transcript_content")+" (content_id,kind,raw,text,bytes,first_observed_at) VALUES (?,?,?,?,?,?)",
			cid, "tools", "[]", "", uint64(2), old,
		); err != nil {
			t.Fatal(err)
		}
	}
	// Request referencing blob-req and cid-req-tool
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "requests")+" (request_id,proxy_request_id,started_at,method,url,path,client_format,model,stream,status,actor_key_id,session_id,detail,source,transport,request_headers,response_headers,envelope_content_id,response_id,response_body,response_ref_ids,response_truncated,websocket_timeline,errors,request_body_raw,ingested_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-gc", "proxy-gc", now, "POST", "/v1", "/v1", "openai", "gpt-5", false, uint16(200), "actor", "sess", "full", "live", "http",
		"", "", "", "", "", []string{"blob-req", "cid-req-tool"}, false, "", []string{}, "", now,
	); err != nil {
		t.Fatal(err)
	}
	// Attempt referencing blob-att and cid-att-tool
	if err := db.Conn().Exec(ctx,
		"INSERT INTO "+table(db, "attempts")+" (request_id,attempt_index,request_started_at,started_at,method,url,upstream_format,provider,auth_id,auth_label,auth_type,transport,request_headers,envelope_content_id,request_body_raw,status,response_headers,response_body,response_ref_ids,response_truncated,websocket_timeline,errors,response_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"req-gc", uint32(1), now, now, "POST", "https://api.example/v1", "openai", "codex", "a1", "l1", "oauth", "http",
		"", "", "", uint16(200), "", "", []string{"blob-att", "cid-att-tool"}, false, "", []string{}, "",
	); err != nil {
		t.Fatal(err)
	}

	countIDs := func(tbl, col string) map[string]bool {
		t.Helper()
		rows, err := db.Conn().Query(ctx, "SELECT "+col+" FROM "+table(db, tbl))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out[id] = true
		}
		return out
	}

	// 1. GC must skip while transcript_content_next exists
	ddl, err := StagingDDL(db, "transcript_content_next")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Conn().Exec(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if blobs := countIDs("transcript_blobs", "blob_id"); !blobs["blob-orphan"] {
		t.Fatal("GC deleted blob while transcript_content_next existed")
	}
	if err := db.Conn().Exec(ctx, "DROP TABLE "+table(db, "transcript_content_next")+" SYNC"); err != nil {
		t.Fatal(err)
	}

	// 2. GC must skip while transcript_entries_next exists
	ddl, err = StagingDDL(db, "transcript_entries_next")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Conn().Exec(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if content := countIDs("transcript_content", "content_id"); !content["cid-orphan"] {
		t.Fatal("GC deleted content while transcript_entries_next existed")
	}
	if err := db.Conn().Exec(ctx, "DROP TABLE "+table(db, "transcript_entries_next")+" SYNC"); err != nil {
		t.Fatal(err)
	}

	// 3. With no staging tables, GC deletes orphans and preserves all referenced rows
	if err := s.GC(ctx, 30); err != nil {
		t.Fatal(err)
	}
	blobs := countIDs("transcript_blobs", "blob_id")
	for _, kept := range []string{"blob-content", "blob-req", "blob-att"} {
		if !blobs[kept] {
			t.Fatalf("GC deleted referenced blob %s; remaining=%v", kept, blobs)
		}
	}
	if blobs["blob-orphan"] {
		t.Fatalf("GC failed to delete orphan blob; remaining=%v", blobs)
	}
	content := countIDs("transcript_content", "content_id")
	for _, kept := range []string{"cid-kept-blob", "cid-req-tool", "cid-att-tool"} {
		if !content[kept] {
			t.Fatalf("GC deleted referenced content %s; remaining=%v", kept, content)
		}
	}
	if content["cid-orphan"] {
		t.Fatalf("GC failed to delete orphan content; remaining=%v", content)
	}
}
