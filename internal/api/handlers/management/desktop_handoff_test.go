package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/lifecycle"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func serveSupervisor(t *testing.T, fn gin.HandlerFunc, body, remoteAddr string, supervisor bool) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.RemoteAddr = remoteAddr
	if supervisor {
		c.Set(managementSupervisorKey, true)
	}
	fn(c)
	return rec
}

func TestHandoffAndClaimContract(t *testing.T) {
	shutdownCh := make(chan struct{}, 1)
	watcher := lifecycle.NewParentWatcher(func() { shutdownCh <- struct{}{} })
	t.Cleanup(watcher.Cancel)

	h := newDesktopUsageHandler(t, "")
	h.SetParentWatcher(watcher)
	oldPass := strings.Repeat("a", MinSupervisorPasswordLength)
	newPass := strings.Repeat("b", MinSupervisorPasswordLength)
	h.SetSupervisorPassword(oldPass)

	// Non-loopback handoff and claim must be rejected.
	if rec := serveSupervisor(t, h.HandoffServer, `{}`, "203.0.113.7:4000", true); rec.Code != http.StatusForbidden {
		t.Fatalf("remote handoff status = %d, want 403", rec.Code)
	}
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, `{}`, "203.0.113.7:4000"); rec.Code != http.StatusForbidden {
		t.Fatalf("remote claim status = %d, want 403", rec.Code)
	}

	// Non-supervisor management key must be rejected with 403.
	if rec := serveSupervisor(t, h.HandoffServer, `{}`, "127.0.0.1:4000", false); rec.Code != http.StatusForbidden {
		t.Fatalf("non-supervisor handoff status = %d, want 403", rec.Code)
	}

	// Claim before handoff fails with uniform 401.
	noLeaseRec := serveDesktop(t, h.ClaimServer, http.MethodPost, fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":%d}`, strings.Repeat("x", 64), newPass, os.Getpid()), "127.0.0.1:4000")
	if noLeaseRec.Code != http.StatusUnauthorized {
		t.Fatalf("claim without lease status = %d, want 401", noLeaseRec.Code)
	}

	// Invalid handoff payloads return 400.
	for _, body := range []string{`{"grace_ms":-1}`, `{not-json`} {
		if rec := serveSupervisor(t, h.HandoffServer, body, "127.0.0.1:4000", true); rec.Code != http.StatusBadRequest {
			t.Fatalf("handoff %s status = %d, want 400", body, rec.Code)
		}
	}

	// Empty body generates a 64-hex token and uses DefaultHandoffGraceMs.
	rec := serveSupervisor(t, h.HandoffServer, ``, "127.0.0.1:4000", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("handoff status = %d body=%s", rec.Code, rec.Body.String())
	}
	var handoffResp struct {
		Status       string `json:"status"`
		HandoffToken string `json:"handoff_token"`
		GraceMs      int64  `json:"grace_ms"`
		ExpiresAt    string `json:"expires_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &handoffResp); err != nil {
		t.Fatalf("decode handoff: %v", err)
	}
	if handoffResp.Status != "handoff_pending" || len(handoffResp.HandoffToken) != 64 || handoffResp.GraceMs != DefaultHandoffGraceMs || handoffResp.ExpiresAt == "" {
		t.Fatalf("unexpected handoff response: %+v", handoffResp)
	}

	// Wrong token returns the same uniform 401 message without consuming the lease.
	wrongTokenRec := serveDesktop(t, h.ClaimServer, http.MethodPost, fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":%d}`, strings.Repeat("0", 64), newPass, os.Getpid()), "127.0.0.1:4000")
	if wrongTokenRec.Code != http.StatusUnauthorized || wrongTokenRec.Body.String() != noLeaseRec.Body.String() {
		t.Fatalf("wrong token status=%d body=%s, want same 401 body=%s", wrongTokenRec.Code, wrongTokenRec.Body.String(), noLeaseRec.Body.String())
	}

	// Invalid supervisor_password or parent_pid returns 400 without consuming lease.
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":"short","parent_pid":%d}`, handoffResp.HandoffToken, os.Getpid()), "127.0.0.1:4000"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short password status = %d, want 400", rec.Code)
	}
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":0}`, handoffResp.HandoffToken, newPass), "127.0.0.1:4000"); rec.Code != http.StatusBadRequest {
		t.Fatalf("zero parent_pid status = %d, want 400", rec.Code)
	}

	// Unwatchable (non-existent) PID returns 409 and keeps the lease active for retry.
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":999999999}`, handoffResp.HandoffToken, newPass), "127.0.0.1:4000"); rec.Code != http.StatusConflict {
		t.Fatalf("unwatchable parent_pid status = %d, want 409", rec.Code)
	}

	// Valid claim succeeds, rotates password, re-arms parent watch, and consumes token.
	claimBody := fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":%d}`, handoffResp.HandoffToken, newPass, os.Getpid())
	rec = serveDesktop(t, h.ClaimServer, http.MethodPost, claimBody, "127.0.0.1:4000")
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status = %d body=%s", rec.Code, rec.Body.String())
	}
	if allowed, _, _ := h.AuthenticateManagementKey("127.0.0.1", true, oldPass); allowed {
		t.Fatal("old supervisor password still accepted after claim")
	}
	if allowed, status, msg := h.AuthenticateManagementKey("127.0.0.1", true, newPass); !allowed {
		t.Fatalf("new supervisor password rejected: status=%d msg=%q", status, msg)
	}

	// Single-use: replaying the same token must fail with 401.
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, claimBody, "127.0.0.1:4000"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed claim status = %d, want 401", rec.Code)
	}
}

func TestHandoffGraceBoundsAndExpiryAutoExit(t *testing.T) {
	shutdownCh := make(chan struct{}, 1)
	watcher := lifecycle.NewParentWatcher(func() { shutdownCh <- struct{}{} })
	t.Cleanup(watcher.Cancel)

	h := newDesktopUsageHandler(t, "")
	h.SetParentWatcher(watcher)

	// Over-max grace is bounded to MaxHandoffGraceMs.
	rec := serveSupervisor(t, h.HandoffServer, `{"grace_ms":9999999}`, "127.0.0.1:4000", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("over-max handoff status = %d", rec.Code)
	}
	var capped struct {
		GraceMs int64 `json:"grace_ms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &capped); err != nil {
		t.Fatal(err)
	}
	if capped.GraceMs != MaxHandoffGraceMs {
		t.Fatalf("grace_ms = %d, want %d", capped.GraceMs, MaxHandoffGraceMs)
	}

	// Short grace expires into graceful shutdown and clears the pending token.
	rec = serveSupervisor(t, h.HandoffServer, `{"grace_ms":100}`, "127.0.0.1:4000", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("short handoff status = %d", rec.Code)
	}
	var shortResp struct {
		HandoffToken string `json:"handoff_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &shortResp); err != nil {
		t.Fatal(err)
	}
	select {
	case <-shutdownCh:
	case <-time.After(5 * time.Second):
		t.Fatal("expired handoff lease did not trigger shutdown")
	}
	// Claim after expiry must fail with 401.
	claimBody := fmt.Sprintf(`{"handoff_token":%q,"supervisor_password":%q,"parent_pid":%d}`, shortResp.HandoffToken, strings.Repeat("c", 32), os.Getpid())
	if rec := serveDesktop(t, h.ClaimServer, http.MethodPost, claimBody, "127.0.0.1:4000"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("claim after expiry status = %d, want 401", rec.Code)
	}
	// Handoff after shutdown started returns 503.
	if rec := serveSupervisor(t, h.HandoffServer, `{}`, "127.0.0.1:4000", true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("handoff during shutdown status = %d, want 503", rec.Code)
	}
}

func TestDesktopEventHubRingBufferEpochAndEviction(t *testing.T) {
	hub := newDesktopEventHub(4)

	// Buffer events even with zero subscribers.
	for i := 1; i <= 3; i++ {
		hub.HandleUsage(context.Background(), coreusage.Record{RequestID: fmt.Sprintf("r-%d", i), RequestedAt: time.Now()})
	}

	// Per-boot epoch prevents cross-restart ID collisions.
	if _, ok := hub.parseEventID("deadbeef00000000-1"); ok {
		t.Fatal("parsed event ID from a different boot epoch")
	}
	if seq, ok := hub.parseEventID(hub.formatEventID(2)); !ok || seq != 2 {
		t.Fatalf("parseEventID(own) = (%d, %v), want (2, true)", seq, ok)
	}

	// Reconnect from 0 replays all 3 in order.
	_, replay, startCursor, needResync, unsub := hub.subscribe(0, true)
	unsub()
	if needResync || startCursor != 0 || len(replay) != 3 {
		t.Fatalf("from 0: replay=%d startCursor=%d needResync=%v", len(replay), startCursor, needResync)
	}
	if replay[0].id != 1 || replay[1].id != 2 || replay[2].id != 3 {
		t.Fatalf("unexpected replay IDs: %+v", replay)
	}

	// Reconnect at current ID replays nothing and does not resync.
	_, replay, startCursor, needResync, unsub = hub.subscribe(3, true)
	unsub()
	if needResync || startCursor != 3 || len(replay) != 0 {
		t.Fatalf("at head: replay=%d startCursor=%d needResync=%v", len(replay), startCursor, needResync)
	}

	// Push 3 more events (IDs 4, 5, 6); ring of capacity 4 retains IDs 3, 4, 5, 6.
	for i := 4; i <= 6; i++ {
		hub.HandleUsage(context.Background(), coreusage.Record{RequestID: fmt.Sprintf("r-%d", i), RequestedAt: time.Now()})
	}

	// Cursor at 2 (next needed is 3 == oldestID) replays 3, 4, 5, 6 cleanly.
	_, replay, startCursor, needResync, unsub = hub.subscribe(2, true)
	unsub()
	if needResync || startCursor != 2 || len(replay) != 4 || replay[0].id != 3 || replay[3].id != 6 {
		t.Fatalf("at ring edge: replay=%d startCursor=%d needResync=%v", len(replay), startCursor, needResync)
	}

	// Cursor at 1 (next needed is 2 < oldestID 3) fell behind ring -> resync.
	_, replay, startCursor, needResync, unsub = hub.subscribe(1, true)
	unsub()
	if !needResync || startCursor != 6 || len(replay) != 0 {
		t.Fatalf("behind ring: replay=%d startCursor=%d needResync=%v", len(replay), startCursor, needResync)
	}

	// Cursor ahead of server -> resync.
	_, replay, startCursor, needResync, unsub = hub.subscribe(99, true)
	unsub()
	if !needResync || startCursor != 6 || len(replay) != 0 {
		t.Fatalf("ahead of head: replay=%d startCursor=%d needResync=%v", len(replay), startCursor, needResync)
	}
}
