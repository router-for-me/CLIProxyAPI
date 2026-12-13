package compact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clickhouse/chtest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/ingest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/record"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/splice"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/telemetry/store"
)

func payload(seed string, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = seed[i%len(seed)] ^ byte(i*7)
	}
	return out
}

// legacyRecords covers images, encrypted reasoning, thinking signatures, SSE
// response tools, an LF-stripped upstream copy, and nil/{}/populated headers.
func legacyRecords(now time.Time) []*record.Request {
	img := base64.StdEncoding.EncodeToString(payload("png-image", 600))
	enc := base64.StdEncoding.EncodeToString(payload("encrypted-reasoning", 420))
	sig := base64.StdEncoding.EncodeToString(payload("thinking-signature", 330))
	tools := `[{"type":"function","name":"lookup","description":"` + strings.Repeat("Look up a record by id. ", 20) + `","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}]`
	reqBody := `{"model":"gpt-5","stream":true,"tools":` + tools + `,"input":[{"role":"user","content":[{"type":"input_text","text":"describe this"},{"type":"input_image","image_url":"data:image/png;base64,` + img + `"}]},{"type":"reasoning","encrypted_content":"` + enc + `","summary":[]}]}`
	var sse strings.Builder
	sse.WriteString("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"tools\":" + tools + "}}\n\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&sse, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"token %d of the answer\"}\n\n", i)
	}
	sse.WriteString("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"encrypted_content\":\"" + enc + "\"}}\n\n")
	sse.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"tools\":" + tools + "}}\n\n")
	client := []byte(sse.String())
	upstreamImage := []byte(`{"id":"resp_0","object":"response","output":[{"type":"image_generation_call","result":"` + img + `"}]}`)
	claudeBody := `{"model":"claude-opus","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + img + `"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"` + sig + `"},{"type":"text","text":"ok"}]},{"role":"user","content":"again"}]}`
	claudeResp := []byte(`{"type":"message","role":"assistant","content":[{"type":"thinking","thinking":"next","signature":"` + sig + `"},{"type":"text","text":"done"}]}`)
	return []*record.Request{
		{
			RequestID: "req-openai", ProxyRequestID: "proxy-openai", StartedAt: now, FinishedAt: now.Add(time.Second), Method: "POST", URL: "/v1/responses", ClientFormat: "openai-responses",
			ActorKeyID: "actor", SessionID: "session-a", Detail: "full", Source: "live", Status: 200, Streaming: true,
			Headers: map[string][]string{"Content-Type": {"application/json"}, "X-Multi": {"a", "b"}}, ResponseHeaders: map[string][]string{},
			Body: []byte(reqBody), Response: client,
			Attempts: []record.Attempt{
				{Index: 1, StartedAt: now, Method: "POST", URL: "https://upstream.example/v1/responses", UpstreamFormat: "openai-responses", Provider: "codex", Status: 200, Body: []byte(reqBody), Response: bytes.ReplaceAll(client, []byte("\n"), nil)},
				{Index: 2, StartedAt: now.Add(time.Millisecond), Method: "POST", URL: "https://upstream.example/v1/responses", UpstreamFormat: "openai-responses", Provider: "codex", Status: 200, Headers: map[string][]string{"Authorization": {"Bearer ***"}}, ResponseHeaders: map[string][]string{"X-Request-Id": {"up-2"}}, Body: []byte(reqBody), Response: upstreamImage},
			},
		},
		{
			RequestID: "req-claude", ProxyRequestID: "proxy-claude", StartedAt: now.Add(2 * time.Second), Method: "POST", URL: "/v1/messages", ClientFormat: "claude",
			ActorKeyID: "actor", SessionID: "session-b", Detail: "error", Source: "legacy_log", Status: 500,
			Body: []byte(claudeBody), Response: claudeResp,
			Attempts: []record.Attempt{{Index: 1, StartedAt: now.Add(2 * time.Second), Method: "POST", URL: "https://api.example/v1/messages", UpstreamFormat: "claude", Provider: "claude", Status: 500, ResponseHeaders: map[string][]string{}, Body: []byte(claudeBody), Response: claudeResp}},
		},
		{
			RequestID: "req-raw", ProxyRequestID: "proxy-raw", StartedAt: now.Add(3 * time.Second), Method: "GET", URL: "/v1/models",
			Detail: "full", Source: "live", Status: 200, Headers: map[string][]string{"Accept": {"*/*"}}, ResponseHeaders: map[string][]string{"Content-Type": {"application/json"}},
			Body: []byte("not json"), Response: []byte(`{"data":[]}`),
		},
	}
}

// downgrade rewrites ingested rows into the exact pre-v2 layout: inline
// responses, JSON headers, unspliced content without sessions, and no blobs.
func downgrade(t *testing.T, ctx context.Context, db *clickhouse.DB) {
	t.Helper()
	legacyHeaders := func(r *genericRow, legacyCol, mapCol string) {
		m, _ := r.get(mapCol).(map[string][]string)
		b, err := json.Marshal(store.PickHeaders(m, r.str(legacyCol)))
		if err != nil {
			t.Fatal(err)
		}
		r.set(legacyCol, string(b))
		r.set(mapCol, map[string][]string{})
	}
	rewrite := func(table string, edit func(*genericRow)) {
		rows, err := db.Conn().Query(ctx, "SELECT * FROM `"+db.Database()+"`."+table+" FINAL")
		if err != nil {
			t.Fatal(err)
		}
		var all []*genericRow
		err = scanRows(rows, func(r *genericRow) (bool, error) { all = append(all, r); return true, nil })
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range all {
			edit(r)
		}
		j := &job{db: db}
		if err = j.insertRows(ctx, table, all); err != nil {
			t.Fatal(err)
		}
	}
	response := func(r *genericRow, attempt int) {
		body, err := store.ResponseBody(ctx, db, r.str("request_id"), attempt)
		if err != nil {
			t.Fatal(err)
		}
		r.set("response_body", string(body))
		r.set("response_body_bytes", uint64(len(body)))
		r.set("response_ref_ids", []string{})
		r.set("response_ref_offsets", []uint32{})
		r.set("storage_version", uint8(0))
	}
	var contents = map[string][]byte{}
	var attemptBodies = map[string]string{}
	{
		rows, err := db.Conn().Query(ctx, "SELECT request_id, attempt_index FROM `"+db.Database()+"`.attempts FINAL")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			var idx uint32
			if err = rows.Scan(&id, &idx); err != nil {
				t.Fatal(err)
			}
			body, errBody := store.ResponseBody(ctx, db, id, int(idx))
			if errBody != nil {
				t.Fatal(errBody)
			}
			attemptBodies[fmt.Sprint(id, idx)] = string(body)
		}
		_ = rows.Close()
		var ids []string
		if err = db.Conn().QueryRow(ctx, "SELECT groupArray(content_id) FROM `"+db.Database()+"`.transcript_content FINAL").Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if contents, err = store.LoadContent(ctx, db, ids); err != nil {
			t.Fatal(err)
		}
	}
	rewrite("attempts", func(r *genericRow) {
		legacyHeaders(r, "request_headers", "request_header_map")
		legacyHeaders(r, "response_headers", "response_header_map")
		body := attemptBodies[fmt.Sprint(r.str("request_id"), r.get("attempt_index"))]
		r.set("response_body", body)
		r.set("response_body_bytes", uint64(len(body)))
		r.set("response_ref_ids", []string{})
		r.set("response_ref_offsets", []uint32{})
		r.set("response_base", "inline")
		r.set("response_base_prefix", uint32(0))
		r.set("response_base_suffix", uint32(0))
		r.set("storage_version", uint8(0))
	})
	rewrite("requests", func(r *genericRow) {
		legacyHeaders(r, "request_headers", "request_header_map")
		legacyHeaders(r, "response_headers", "response_header_map")
		response(r, 0)
	})
	rewrite("transcript_content", func(r *genericRow) {
		r.set("raw", string(contents[r.str("content_id")]))
		r.set("session_id", "")
		r.set("blob_ids", []string{})
		r.set("blob_offsets", []uint32{})
	})
	for _, stmt := range []string{"TRUNCATE TABLE {db}.transcript_blobs", "OPTIMIZE TABLE {db}.requests FINAL", "OPTIMIZE TABLE {db}.attempts FINAL", "OPTIMIZE TABLE {db}.transcript_content FINAL"} {
		if err := db.Conn().Exec(ctx, strings.ReplaceAll(stmt, "{db}", "`"+db.Database()+"`")); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[uint64](t, ctx, db, "SELECT count() FROM {db}.transcript_content WHERE length(blob_ids) > 0 OR session_id != ''"); n != 0 {
		t.Fatalf("%d content rows were not downgraded", n)
	}
}

type snapshot struct {
	request []byte
	headers map[string]store.RequestHeaderDetail
	value   *record.Request
}

func takeSnapshots(t *testing.T, ctx context.Context, db *clickhouse.DB, recs []*record.Request) map[string]snapshot {
	t.Helper()
	out := map[string]snapshot{}
	for _, r := range recs {
		got, err := store.Request(ctx, db, r.RequestID)
		if err != nil {
			t.Fatalf("Request(%s): %v", r.RequestID, err)
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		s := snapshot{request: b, value: got, headers: map[string]store.RequestHeaderDetail{}}
		for _, hop := range []string{"client_to_cpa", "cpa_to_client", "cpa_to_provider", "provider_to_cpa"} {
			if s.headers[hop], err = store.RequestHeaders(ctx, db, r.ProxyRequestID, hop); err != nil {
				t.Fatalf("RequestHeaders(%s, %s): %v", r.RequestID, hop, err)
			}
		}
		out[r.RequestID] = s
	}
	return out
}

func scalar[T any](t *testing.T, ctx context.Context, db *clickhouse.DB, query string, args ...any) T {
	t.Helper()
	var v T
	if err := db.Conn().QueryRow(ctx, strings.ReplaceAll(query, "{db}", "`"+db.Database()+"`"), args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

func TestCompactionGolden(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	st, err := store.Open(ctx, db, 30)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	recs := legacyRecords(now)
	// Each record ingests separately so legacy rows span several parts.
	ing := ingest.New(st, t.TempDir(), 0, 30)
	for _, r := range recs {
		if err = ing.IngestRecords(ctx, []*record.Request{r}); err != nil {
			t.Fatal(err)
		}
	}
	downgrade(t, ctx, db)
	if n := scalar[uint64](t, ctx, db, "SELECT count() FROM {db}.requests FINAL WHERE storage_version = 0"); n != uint64(len(recs)) {
		t.Fatalf("legacy request rows = %d", n)
	}
	before := takeSnapshots(t, ctx, db, recs)

	// The live row arrives while transcript_content is being copied.
	liveDoc := []byte(`{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,` + base64.StdEncoding.EncodeToString(payload("live-jpeg", 500)) + `"}]}`)
	liveEnc := splice.EncodeDocument(liveDoc)
	liveID := "00" + splice.ID(liveDoc)[2:]
	insertLive := func() error {
		for _, b := range liveEnc.Blobs {
			if err := db.Conn().Exec(ctx, "INSERT INTO `"+db.Database()+"`.transcript_blobs (blob_id,encoding,data,bytes,first_observed_at) VALUES (?,?,?,?,?)", b.ID, b.Encoding.String(), string(b.Data), uint64(len(splice.Text(b.Encoding, b.Data))), now); err != nil {
				return err
			}
		}
		return db.Conn().Exec(ctx, "INSERT INTO `"+db.Database()+"`.transcript_content (content_id,kind,raw,text,bytes,first_observed_at,session_id,blob_ids,blob_offsets) VALUES (?,?,?,?,?,?,?,?,?)", liveID, "element", string(liveEnc.Body), "", uint64(len(liveDoc)), now, "session-live", liveEnc.IDs, liveEnc.Offsets)
	}

	crash := errors.New("injected crash")
	type plan struct {
		point string
		nth   int
		live  bool
	}
	runs := []plan{
		{point: "requests:batch", nth: 1},
		{point: "attempts:batch", nth: 2},
		{point: "transcript_entries:bucket", nth: 3},
		{point: "transcript_entries:exchanged", nth: 1},
		{point: "transcript_content:flush", nth: 1},
		{point: "transcript_content:exchanged", nth: 1, live: true},
		{},
	}
	for n, p := range runs {
		seen := map[string]int{}
		liveDone := false
		opts := Options{RetentionDays: 30, BatchRows: 2, Hook: func(point string) error {
			seen[point]++
			if p.live && !liveDone && point == "transcript_content:bucket" {
				liveDone = true
				if err := insertLive(); err != nil {
					return err
				}
			}
			if point == p.point && seen[point] == p.nth {
				return crash
			}
			return nil
		}}
		err = RunJob(ctx, st, opts)
		if p.point == "" {
			if err != nil {
				t.Fatalf("final run: %v", err)
			}
			break
		}
		if !errors.Is(err, crash) {
			t.Fatalf("run %d (%s): err = %v, want injected crash", n, p.point, err)
		}
		if p.live && !liveDone {
			t.Fatal("live row was not inserted during the content copy")
		}
		job, _, errJob := db.Job(ctx, store.CompactionJob)
		if errJob != nil || job.State != "failed" || !strings.Contains(job.Detail, "injected crash") {
			t.Fatalf("run %d job = %+v, %v", n, job, errJob)
		}
	}

	job, _, err := db.Job(ctx, store.CompactionJob)
	if err != nil || job.State != "done" {
		t.Fatalf("job = %+v, %v", job, err)
	}
	var cp checkpoint
	if err = json.Unmarshal([]byte(job.Detail), &cp); err != nil || cp.Step != stepDone || cp.Attempts != len(runs) || cp.Error != "" {
		t.Fatalf("checkpoint = %+v, %v", cp, err)
	}

	after := takeSnapshots(t, ctx, db, recs)
	for id, b := range before {
		a := after[id]
		if !bytes.Equal(a.request, b.request) {
			t.Errorf("%s Request changed:\nbefore %s\nafter  %s", id, b.request, a.request)
		}
		if !reflect.DeepEqual(a.value, b.value) {
			t.Errorf("%s Request value changed:\nbefore %#v\nafter  %#v", id, b.value, a.value)
		}
		if !reflect.DeepEqual(a.headers, b.headers) {
			t.Errorf("%s RequestHeaders changed:\nbefore %#v\nafter  %#v", id, b.headers, a.headers)
		}
	}
	if got := after["req-openai"].value; len(got.Attempts) != 2 || !bytes.Equal(got.Response, recs[0].Response) || !bytes.Equal(got.Attempts[0].Response, recs[0].Attempts[0].Response) || !bytes.Equal(got.Attempts[1].Response, recs[0].Attempts[1].Response) {
		t.Fatal("openai responses do not match the captured bytes")
	}

	for tbl, key := range map[string]string{"transcript_entries": "session_id, first_observed_at, entry_id", "transcript_content": "kind, session_id, first_observed_at, content_id"} {
		if got := scalar[string](t, ctx, db, "SELECT sorting_key FROM system.tables WHERE database = ? AND name = ?", db.Database(), tbl); got != key {
			t.Errorf("%s sorting key = %q, want %q", tbl, got, key)
		}
	}
	if n := scalar[uint64](t, ctx, db, "SELECT count() FROM system.tables WHERE database = ? AND (name LIKE '%\\_next' OR name LIKE '%\\_tmp')", db.Database()); n != 0 {
		t.Fatalf("%d staging tables remain", n)
	}
	for _, tbl := range []string{"requests", "attempts"} {
		if n := scalar[uint64](t, ctx, db, "SELECT countIf(storage_version != 1) FROM {db}."+tbl+" FINAL"); n != 0 {
			t.Errorf("%s has %d rows without storage_version 1", tbl, n)
		}
	}
	if base := scalar[string](t, ctx, db, "SELECT toString(response_base) FROM {db}.attempts FINAL WHERE request_id = 'req-openai' AND attempt_index = 1"); base != "request_without_lf" {
		t.Errorf("LF-stripped attempt base = %q", base)
	}
	if n := scalar[uint64](t, ctx, db, "SELECT length(response_ref_ids) FROM {db}.requests FINAL WHERE request_id = 'req-openai'"); n < 2 {
		t.Errorf("client response refs = %d, want tools and blob references", n)
	}
	if v := scalar[string](t, ctx, db, "SELECT request_headers FROM {db}.requests FINAL WHERE request_id = 'req-claude'"); v != "null" {
		t.Errorf("nil header sentinel = %q", v)
	}
	if v := scalar[string](t, ctx, db, "SELECT response_headers FROM {db}.requests FINAL WHERE request_id = 'req-openai'"); v != "{}" {
		t.Errorf("empty header sentinel = %q", v)
	}
	rows, uniq := scalar[uint64](t, ctx, db, "SELECT count() FROM {db}.transcript_blobs FINAL"), scalar[uint64](t, ctx, db, "SELECT uniqExact(blob_id) FROM {db}.transcript_blobs")
	if rows == 0 || rows != uniq {
		t.Errorf("transcript_blobs rows=%d distinct=%d", rows, uniq)
	}
	img := base64.StdEncoding.EncodeToString(payload("png-image", 600))
	if n := scalar[uint64](t, ctx, db, "SELECT count() FROM {db}.transcript_blobs FINAL WHERE blob_id = ?", splice.ID([]byte(img))); n != 1 {
		t.Errorf("shared image blob rows = %d", n)
	}
	if n := scalar[uint64](t, ctx, db, "SELECT countIf(position(raw, ?) > 0) FROM {db}.transcript_content", img[:64]); n != 0 {
		t.Errorf("%d content rows still inline the image", n)
	}
	// Content reached only through request_contexts has no entry and keeps an empty session.
	if n := scalar[uint64](t, ctx, db, "SELECT countIf(session_id = '') FROM {db}.transcript_content FINAL WHERE content_id IN (SELECT content_id FROM {db}.transcript_entries)"); n != 0 {
		t.Errorf("%d entry content rows lack a session", n)
	}
	if n := scalar[uint64](t, ctx, db, "SELECT count() FROM {db}.transcript_content FINAL WHERE session_id = 'session-a'"); n == 0 {
		t.Error("no content row was attributed to session-a")
	}
	content, err := store.LoadContent(ctx, db, []string{liveID})
	if err != nil || !bytes.Equal(content[liveID], liveDoc) {
		t.Fatalf("live content = %q, %v", content[liveID], err)
	}
	if s := scalar[string](t, ctx, db, "SELECT session_id FROM {db}.transcript_content FINAL WHERE content_id = ?", liveID); s != "session-live" {
		t.Errorf("live content session = %q", s)
	}

	// A finished job is a no-op.
	if err = RunJob(ctx, st, Options{RetentionDays: 30, Hook: func(string) error { return crash }}); err != nil {
		t.Fatal(err)
	}
}

func TestCompactionWaitsForDisk(t *testing.T) {
	ctx := context.Background()
	db := chtest.New(t)
	st, err := store.Open(ctx, db, 30)
	if err != nil {
		t.Fatal(err)
	}
	err = RunJob(ctx, st, Options{RetentionDays: 30, MinFreeBytes: 1 << 62})
	if !errors.Is(err, ErrWaitingForDisk) {
		t.Fatalf("err = %v", err)
	}
	status, err := JobStatus(ctx, db)
	if err != nil || status == nil || status.State != "running" || status.Step == stepDone || !strings.Contains(status.Reason, "waiting for disk: need") {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if err = RunJob(ctx, st, Options{RetentionDays: 30}); err != nil {
		t.Fatal(err)
	}
	if status, err = JobStatus(ctx, db); err != nil || status.State != "done" {
		t.Fatalf("status = %+v, %v", status, err)
	}
}
