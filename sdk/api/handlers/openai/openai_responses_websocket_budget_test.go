package openai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestResponsesWebSocketBudgetMaxConnectionsAndRelease(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{MaxConnections: 2})

	if err := b.AcquireConnection("token-a"); err != nil {
		t.Fatalf("first AcquireConnection failed: %v", err)
	}
	if err := b.AcquireConnection("token-b"); err != nil {
		t.Fatalf("second AcquireConnection failed: %v", err)
	}
	if err := b.AcquireConnection("token-c"); err == nil {
		t.Fatal("expected third AcquireConnection to be rejected")
	}

	snap := b.Snapshot()
	if snap.ActiveConnections != 2 || snap.CapacityRejected != 1 {
		t.Fatalf("unexpected snapshot after rejection: %+v", snap)
	}

	b.ReleaseConnection("token-a")
	b.ReleaseConnection("token-b")

	snap = b.Snapshot()
	if snap.ActiveConnections != 0 {
		t.Fatalf("expected ActiveConnections=0 after release, got %d", snap.ActiveConnections)
	}

	if err := b.AcquireConnection("token-c"); err != nil {
		t.Fatalf("AcquireConnection after release failed: %v", err)
	}
	b.ReleaseConnection("token-c")
	if got := b.Snapshot().ActiveConnections; got != 0 {
		t.Fatalf("expected ActiveConnections=0, got %d", got)
	}
}

func TestResponsesWebSocketBudgetPerTokenIsolation(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{
		MaxConnections:         10,
		MaxConnectionsPerToken: 1,
	})

	if err := b.AcquireConnection("token-a"); err != nil {
		t.Fatalf("token-a first acquire failed: %v", err)
	}
	if err := b.AcquireConnection("token-a"); err == nil {
		t.Fatal("expected token-a second acquire to be rejected")
	}
	if err := b.AcquireConnection("token-b"); err != nil {
		t.Fatalf("token-b acquire should be isolated from token-a: %v", err)
	}

	snap := b.Snapshot()
	if snap.ActiveConnections != 2 || snap.CapacityRejected != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	b.ReleaseConnection("token-a")
	if err := b.AcquireConnection("token-a"); err != nil {
		t.Fatalf("token-a re-acquire after release failed: %v", err)
	}
	b.ReleaseConnection("token-a")
	b.ReleaseConnection("token-b")
	if got := b.Snapshot().ActiveConnections; got != 0 {
		t.Fatalf("expected ActiveConnections=0, got %d", got)
	}
}

func TestResponsesWebSocketBudgetMaxSessionsAndRelease(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{MaxSessions: 2})

	if err := b.AcquireSession(); err != nil {
		t.Fatalf("first AcquireSession failed: %v", err)
	}
	if err := b.AcquireSession(); err != nil {
		t.Fatalf("second AcquireSession failed: %v", err)
	}
	if err := b.AcquireSession(); err == nil {
		t.Fatal("expected third AcquireSession to be rejected")
	}

	snap := b.Snapshot()
	if snap.ActiveSessions != 2 || snap.CapacityRejected != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	b.ReleaseSession()
	b.ReleaseSession()
	if got := b.Snapshot().ActiveSessions; got != 0 {
		t.Fatalf("expected ActiveSessions=0, got %d", got)
	}

	if err := b.AcquireSession(); err != nil {
		t.Fatalf("AcquireSession after release failed: %v", err)
	}
	b.ReleaseSession()
}

func TestResponsesWebSocketBudgetTranscriptBytes(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{MaxTranscriptBytes: 100})

	if err := b.UpdateTranscriptBytes(60); err != nil {
		t.Fatalf("first growth failed: %v", err)
	}
	if err := b.UpdateTranscriptBytes(50); err == nil {
		t.Fatal("expected growth exceeding budget to fail")
	}
	snap := b.Snapshot()
	if snap.TranscriptBytes != 60 || snap.BudgetRejected != 1 {
		t.Fatalf("unexpected snapshot after rejected growth: %+v", snap)
	}

	if err := b.UpdateTranscriptBytes(-40); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	if err := b.UpdateTranscriptBytes(80); err != nil {
		t.Fatalf("growth after release failed: %v", err)
	}
	if got := b.Snapshot().TranscriptBytes; got != 100 {
		t.Fatalf("expected TranscriptBytes=100, got %d", got)
	}

	if err := b.UpdateTranscriptBytes(-100); err != nil {
		t.Fatalf("final release failed: %v", err)
	}
	if got := b.Snapshot().TranscriptBytes; got != 0 {
		t.Fatalf("expected TranscriptBytes=0, got %d", got)
	}
}

func TestResponsesWebSocketBudgetUnlimitedDefaults(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{})

	for i := 0; i < 50; i++ {
		if err := b.AcquireConnection("token-same"); err != nil {
			t.Fatalf("AcquireConnection %d failed under unlimited defaults: %v", i, err)
		}
		if err := b.AcquireSession(); err != nil {
			t.Fatalf("AcquireSession %d failed under unlimited defaults: %v", i, err)
		}
		if err := b.UpdateTranscriptBytes(1024 * 1024); err != nil {
			t.Fatalf("UpdateTranscriptBytes %d failed under unlimited defaults: %v", i, err)
		}
	}

	snap := b.Snapshot()
	if snap.ActiveConnections != 50 || snap.ActiveSessions != 50 || snap.CapacityRejected != 0 || snap.BudgetRejected != 0 {
		t.Fatalf("unexpected snapshot under unlimited defaults: %+v", snap)
	}
	if snap.TranscriptBytes != 50*1024*1024 {
		t.Fatalf("unexpected TranscriptBytes: %d", snap.TranscriptBytes)
	}
}

func TestResponsesWebSocketBudgetStructured429ErrorJSON(t *testing.T) {
	b := newResponsesWebSocketBudget(config.ResponsesWebSocketConfig{MaxConnections: 0, MaxSessions: 1})
	if err := b.AcquireSession(); err != nil {
		t.Fatalf("initial AcquireSession failed: %v", err)
	}
	err := b.AcquireSession()
	if err == nil {
		t.Fatal("expected rejection error")
	}
	budgetErr, ok := err.(*responsesWebSocketBudgetError)
	if !ok {
		t.Fatalf("expected *responsesWebSocketBudgetError, got %T", err)
	}
	if budgetErr.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("expected status 429, got %d", budgetErr.StatusCode())
	}
	raw, errMarshal := budgetErr.jsonPayload()
	if errMarshal != nil {
		t.Fatalf("jsonPayload failed: %v", errMarshal)
	}

	var decoded struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal error JSON failed: %v", errUnmarshal)
	}
	if decoded.Type != "error" || decoded.Status != 429 || decoded.Error.Type != "rate_limit_error" || decoded.Error.Code != "rate_limit" || strings.TrimSpace(decoded.Error.Message) == "" {
		t.Fatalf("unexpected structured 429 payload: %s", string(raw))
	}
}
