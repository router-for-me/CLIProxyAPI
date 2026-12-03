package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// readEventWithID returns the next SSE event id, name, and data, skipping comments.
func readEventWithID(t *testing.T, reader *bufio.Reader) (string, string, string) {
	t.Helper()
	var id, name, data string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "" && name != "":
			return id, name, data
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}

// readEvent returns the next SSE event name and data, skipping comments.
func readEvent(t *testing.T, reader *bufio.Reader) (string, string) {
	_, name, data := readEventWithID(t, reader)
	return name, data
}

// openDesktopEvents connects to the event stream and consumes the "ready" event.
func openDesktopEvents(t *testing.T, manager *coreauth.Manager) *bufio.Reader {
	t.Helper()
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := management.NewHandler(cfg, path, manager)
	h.SetSupervisorPassword("0123456789abcdef0123456789abcdef")
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	srv := httptest.NewServer(s.engine)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v8/management/usage/events", nil)
	req.Header.Set("Authorization", "Bearer 0123456789abcdef0123456789abcdef")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status=%d content-type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	if name, _ := readEvent(t, reader); name != "ready" {
		t.Fatalf("first event = %q, want ready", name)
	}
	return reader
}

func TestDesktopEventsStreamsUsageLookups(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: "a", Provider: "claude", Attributes: map[string]string{"runtime_only": "true"}}); err != nil {
		t.Fatal(err)
	}
	reader := openDesktopEvents(t, manager)
	if !manager.ObserveQuotaLookup("a", http.Header{"Anthropic-Ratelimit-Unified-7d_sonnet-Utilization": {"0.5"}}, time.Now()) {
		t.Fatal("lookup not recorded")
	}
	if name, _ := readEvent(t, reader); name != "usage" {
		t.Fatalf("event = %q, want usage", name)
	}
}

func TestDesktopEventsStreamsUsageRecords(t *testing.T) {
	reader := openDesktopEvents(t, nil)

	coreusage.PublishRecord(context.Background(), coreusage.Record{
		RequestID: "req-1", SelectionID: "sel-1", Provider: "claude", Model: "claude-x", AuthIndex: "3",
		Failed: true, Fail: coreusage.Failure{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"type":"rate_limit_error","message":"slow down"}}`},
		Latency: 1500 * time.Millisecond, RequestedAt: time.Now(),
	})
	name, data := readEvent(t, reader)
	if name != "request" {
		t.Fatalf("event = %q, want request", name)
	}
	var got map[string]any
	if errJSON := json.Unmarshal([]byte(data), &got); errJSON != nil {
		t.Fatalf("data: %v", errJSON)
	}
	if got["selection_id"] != "sel-1" || got["auth_index"] != "3" || got["status_code"] != float64(429) || got["latency_ms"] != float64(1500) || got["error"] == "" {
		t.Fatalf("event = %v", got)
	}
}

func TestDesktopEventsLastEventIDReplayAndResync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	const pass = "0123456789abcdef0123456789abcdef"
	h := management.NewHandler(cfg, path, nil)
	h.SetSupervisorPassword(pass)
	s := &Server{cfg: cfg, engine: gin.New(), mgmt: h}
	s.managementRoutesEnabled.Store(true)
	s.registerManagementRoutes()
	srv := httptest.NewServer(s.engine)
	t.Cleanup(srv.Close)

	connect := func(lastEventID string) (*bufio.Reader, func()) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v8/management/usage/events", nil)
		req.Header.Set("Authorization", "Bearer "+pass)
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		resp, errDo := http.DefaultClient.Do(req)
		if errDo != nil {
			cancel()
			t.Fatalf("connect: %v", errDo)
		}
		if resp.StatusCode != http.StatusOK {
			cancel()
			_ = resp.Body.Close()
			t.Fatalf("status=%d", resp.StatusCode)
		}
		return bufio.NewReader(resp.Body), func() {
			cancel()
			_ = resp.Body.Close()
		}
	}

	// First connection receives initial cursor on ready and one live event, then disconnects.
	r1, close1 := connect("")
	_, name, _ := readEventWithID(t, r1)
	if name != "ready" {
		t.Fatalf("first event = %q, want ready", name)
	}
	coreusage.PublishRecord(context.Background(), coreusage.Record{RequestID: "replay-0", Provider: "claude", Model: "m", RequestedAt: time.Now()})
	cursorID, name, _ := readEventWithID(t, r1)
	if name != "request" || cursorID == "" {
		t.Fatalf("got id=%q event=%q", cursorID, name)
	}
	close1()

	// Publish three requests while zero SSE subscribers are connected.
	for _, reqID := range []string{"replay-1", "replay-2", "replay-3"} {
		coreusage.PublishRecord(context.Background(), coreusage.Record{RequestID: reqID, Provider: "claude", Model: "m", RequestedAt: time.Now()})
	}

	// Reconnect with Last-Event-ID: must replay replay-1, replay-2, replay-3 in order, then live replay-4.
	r2, close2 := connect(cursorID)
	defer close2()
	readyID, name, _ := readEventWithID(t, r2)
	if name != "ready" || readyID != cursorID {
		t.Fatalf("reconnect ready: id=%q event=%q want id=%q", readyID, name, cursorID)
	}
	for _, wantReqID := range []string{"replay-1", "replay-2", "replay-3"} {
		id, ev, data := readEventWithID(t, r2)
		if ev != "request" || id == "" {
			t.Fatalf("replayed event: id=%q event=%q", id, ev)
		}
		var payload map[string]any
		if errJSON := json.Unmarshal([]byte(data), &payload); errJSON != nil {
			t.Fatal(errJSON)
		}
		if payload["request_id"] != wantReqID {
			t.Fatalf("replayed request_id = %v, want %s", payload["request_id"], wantReqID)
		}
	}
	coreusage.PublishRecord(context.Background(), coreusage.Record{RequestID: "replay-4", Provider: "claude", Model: "m", RequestedAt: time.Now()})
	_, ev, data := readEventWithID(t, r2)
	if ev != "request" || !strings.Contains(data, `"replay-4"`) {
		t.Fatalf("live after replay: event=%q data=%s", ev, data)
	}

	// Invalid, mismatched-epoch, or future Last-Event-ID emits resync.
	epoch := strings.SplitN(cursorID, "-", 2)[0]
	for _, badID := range []string{"not-a-number", "0000000000000000-1", epoch + "-999999999"} {
		rBad, closeBad := connect(badID)
		_, ev1, _ := readEventWithID(t, rBad)
		_, ev2, _ := readEventWithID(t, rBad)
		closeBad()
		if ev1 != "ready" || ev2 != "resync" {
			t.Fatalf("Last-Event-ID %q -> %q, %q; want ready, resync", badID, ev1, ev2)
		}
	}

	// Live channel burst (> 256 events, < 1024 ring size) recovers from the replay ring without loss or resync.
	rBurst, closeBurst := connect("")
	defer closeBurst()
	_, ev, _ = readEventWithID(t, rBurst)
	if ev != "ready" {
		t.Fatalf("burst ready = %q", ev)
	}
	const burstCount = 300
	for i := range burstCount {
		coreusage.PublishRecord(context.Background(), coreusage.Record{RequestID: "burst-" + strconv.Itoa(i), Provider: "claude", Model: "m", RequestedAt: time.Now()})
	}
	for i := range burstCount {
		_, evBurst, dataBurst := readEventWithID(t, rBurst)
		if evBurst != "request" {
			t.Fatalf("burst[%d] event = %q, want request (should recover from ring buffer without resync)", i, evBurst)
		}
		var payload map[string]any
		if errJSON := json.Unmarshal([]byte(dataBurst), &payload); errJSON != nil {
			t.Fatal(errJSON)
		}
		want := "burst-" + strconv.Itoa(i)
		if payload["request_id"] != want {
			t.Fatalf("burst[%d] request_id = %v, want %s", i, payload["request_id"], want)
		}
	}
}
