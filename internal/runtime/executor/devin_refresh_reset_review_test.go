package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	devinauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/devin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestDevinRefreshClearsOmittedQuotaDeadlines(t *testing.T) {
	var plan, user, body []byte
	for _, field := range []protowire.Number{14, 15} {
		plan = protowire.AppendTag(plan, field, protowire.VarintType)
		plan = protowire.AppendVarint(plan, 0)
	}
	user = protowire.AppendTag(user, 13, protowire.BytesType)
	user = protowire.AppendBytes(user, plan)
	body = protowire.AppendTag(body, 1, protowire.BytesType)
	body = protowire.AppendBytes(body, user)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != devinauth.DevinGetUserStatusPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/proto")
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	for _, delay := range []time.Duration{-time.Hour, time.Hour} {
		old := time.Now().Add(delay).Format(time.RFC3339)
		a := &cliproxyauth.Auth{ID: t.Name(), Provider: "devin", Attributes: map[string]string{"api_key": "devin-test-session", "base_url": srv.URL}, Quota: cliproxyauth.QuotaState{ObservedAt: time.Now().Add(-time.Minute), Signals: map[string]string{"daily_quota_remaining_percent": "80%", "weekly_quota_remaining_percent": "60%", "daily_quota_reset_at": old, "weekly_quota_reset_at": old}}}
		updated, err := NewDevinExecutor(&config.Config{}).Refresh(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		for _, prefix := range []string{"daily_quota_", "weekly_quota_"} {
			if got := updated.Quota.Signals[prefix+"reset_at"]; got != "" {
				t.Errorf("omitted %sreset_at retained %q", prefix, got)
			}
			if got := updated.Quota.Signals[prefix+"remaining_percent"]; got != "0%" {
				t.Errorf("fresh %sremaining_percent=%q", prefix, got)
			}
			if a.Quota.Signals[prefix+"reset_at"] != old {
				t.Fatal("refresh mutated original auth")
			}
		}
	}
}
