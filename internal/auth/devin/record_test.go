package devin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
)

func TestCreateAuthRecord(t *testing.T) {
	for _, profileAvailable := range []bool{true, false} {
		t.Run(map[bool]string{true: "profile", false: "quota fallback"}[profileAvailable], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v3/self":
					if r.Header.Get("Authorization") != "Bearer devin-session-token$eyJ.test.token" {
						t.Error("profile request missing normalized session token")
					}
					if !profileAvailable {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(`{"user_name":"profile-user","user_id":"profile-id","org_id":"profile-org"}`))
				case DevinGetUserStatusPath:
					_, _ = w.Write(buildMockUserStatusResponse())
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			svc := NewDevinAuthService(server.Client())
			svc.apiBaseURL = server.URL
			svc.serverBaseURL = server.URL
			record, errRecord := svc.CreateAuthRecord(context.Background(), "eyJ.test.token")
			if errRecord != nil {
				t.Fatal(errRecord)
			}
			wantName := "profile-user"
			wantID := "profile-id"
			if !profileAvailable {
				wantName = "testuser"
				wantID = "user-id-456"
			}
			if record.Provider != "devin" || record.FileName == "" || record.ID != record.FileName {
				t.Fatalf("unexpected record identity: %s %s", record.Provider, record.FileName)
			}
			if record.Label != "Devin ("+wantName+" - testuser@example.com)" {
				t.Fatalf("unexpected display label: %q", record.Label)
			}
			for key, want := range map[string]string{
				"api_key":       "devin-session-token$eyJ.test.token",
				"session_token": "devin-session-token$eyJ.test.token",
				"user_id":       wantID,
				"auth_kind":     "oauth", "user_name": wantName, "email": "testuser@example.com", "plan": "Pro",
			} {
				if record.Attributes[key] != want || record.Metadata[key] != want {
					t.Errorf("field %s differs between credential attributes and metadata", key)
				}
			}
			if record.Quota.Signals["daily_quota_remaining_percent"] != "100%" || record.Quota.Signals["weekly_quota_remaining_percent"] != "50%" || record.Quota.Signals["daily_quota_reset_at"] == "" {
				t.Fatalf("unexpected quota signals: %v", record.Quota.Signals)
			}
		})
	}
}

func TestCreateAuthRecordUsesUserID(t *testing.T) {
	identity := func(id, org, name, token string) string {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v3/self" {
				_ = json.NewEncoder(w).Encode(map[string]string{"user_id": id, "org_id": org, "user_name": name})
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()
		svc := NewDevinAuthService(server.Client())
		svc.apiBaseURL, svc.serverBaseURL = server.URL, server.URL
		record, err := svc.CreateAuthRecord(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		if record.ID != record.FileName || record.ID == "" || record.FileName != filepath.Base(record.FileName) ||
			strings.ContainsAny(record.FileName, `/\`) || len(record.FileName) > 200 {
			t.Fatalf("invalid auth identity: %q, %q", record.ID, record.FileName)
		}
		return record.ID
	}
	first := identity("account-a", "work", "Shared", "eyJ.first.token")
	if strings.EqualFold(first, identity("account-b", "work", "Shared", "eyJ.second.token")) {
		t.Error("different users with the same display name share a file")
	}
	if first == identity("account-a", "personal", "Shared", "eyJ.second.token") {
		t.Error("different organizations share a file")
	}
	if first != identity("account-a", "work", "Renamed", "eyJ.new.token") {
		t.Error("renaming a user and renewing the token changed the auth ID")
	}
	if identity("", "work", "Shared", "eyJ.first.token") == identity("  ", "work", "Shared", "eyJ.second.token") {
		t.Error("display name used as identity without a user ID")
	}
	for _, id := range []string{"../../outside/file", `..\outside\file`, strings.Repeat("x", 300)} {
		identity(id, "", "", "eyJ.first.token")
	}
	if _, errRecord := NewDevinAuthService(nil).CreateAuthRecord(context.Background(), ""); errRecord == nil {
		t.Fatal("empty token accepted")
	}
}
