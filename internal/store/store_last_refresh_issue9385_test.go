package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestExternalStoresResolveAuthKindAndPreserveLastRefreshOnNoteEdit_Issue9385(t *testing.T) {
	wantRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)
	runtimeRefresh := time.Date(2026, time.December, 28, 4, 0, 0, 0, time.UTC)

	initialBytes := []byte(`{"type":"codex","email":"store@example.com","access_token":"same-at","refresh_token":"same-rt","last_refresh":"` + wantRefresh.Format(time.RFC3339) + `"}`)
	editedBytes := []byte(`{"type":"codex","email":"store@example.com","access_token":"same-at","refresh_token":"same-rt","last_refresh":"` + wantRefresh.Format(time.RFC3339) + `","note":"operator-note"}`)

	loaders := []struct {
		name string
		load func(t *testing.T, dir, filePath string) *cliproxyauth.Auth
	}{
		{
			name: "gitstore",
			load: func(t *testing.T, dir, filePath string) *cliproxyauth.Auth {
				t.Helper()
				s := NewGitTokenStore("", "", "", "")
				auth, errRead := s.readAuthFile(filePath, dir)
				if errRead != nil {
					t.Fatalf("GitTokenStore.readAuthFile() error = %v", errRead)
				}
				return auth
			},
		},
		{
			name: "objectstore",
			load: func(t *testing.T, dir, filePath string) *cliproxyauth.Auth {
				t.Helper()
				s := &ObjectTokenStore{}
				auth, errRead := s.readAuthFile(filePath, dir)
				if errRead != nil {
					t.Fatalf("ObjectTokenStore.readAuthFile() error = %v", errRead)
				}
				return auth
			},
		},
	}

	for _, tc := range loaders {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			filePath := filepath.Join(dir, "codex-store.json")
			if errWrite := os.WriteFile(filePath, initialBytes, 0o600); errWrite != nil {
				t.Fatalf("WriteFile(initial) error = %v", errWrite)
			}

			loaded := tc.load(t, dir, filePath)
			if !loaded.LastRefreshedAt.Equal(wantRefresh) {
				t.Fatalf("%s LastRefreshedAt = %v, want %v", tc.name, loaded.LastRefreshedAt, wantRefresh)
			}
			if gotKind := loaded.Attributes[cliproxyauth.AttributeAuthKind]; gotKind != cliproxyauth.AuthKindOAuth {
				t.Fatalf("%s AttributeAuthKind = %q, want %q", tc.name, gotKind, cliproxyauth.AuthKindOAuth)
			}

			// Simulate an in-memory refresh advancing LastRefreshedAt, followed by a watcher note-only reload.
			loaded.LastRefreshedAt = runtimeRefresh
			loaded.NextRefreshAfter = runtimeRefresh.Add(2 * time.Hour)
			m := cliproxyauth.NewManager(nil, nil, nil)
			if _, errReg := m.Register(context.Background(), loaded); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			if errWrite := os.WriteFile(filePath, editedBytes, 0o600); errWrite != nil {
				t.Fatalf("WriteFile(edited) error = %v", errWrite)
			}
			synthAuths, errSynth := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{
				Config:      &config.Config{AuthDir: dir},
				AuthDir:     dir,
				Now:         time.Now(),
				IDGenerator: synthesizer.NewStableIDGenerator(),
			}, filePath, editedBytes)
			if errSynth != nil || len(synthAuths) != 1 {
				t.Fatalf("SynthesizeAuthFile() = (%v, %v), want 1 auth", synthAuths, errSynth)
			}
			synthAuths[0].BindFileSnapshot(filePath, editedBytes)

			updated, errUpd := m.Update(context.Background(), synthAuths[0])
			if errUpd != nil {
				t.Fatalf("Update() error = %v", errUpd)
			}
			if !updated.LastRefreshedAt.Equal(runtimeRefresh) {
				t.Fatalf("%s note-only update LastRefreshedAt = %v, want preserved %v", tc.name, updated.LastRefreshedAt, runtimeRefresh)
			}
			if !updated.NextRefreshAfter.Equal(runtimeRefresh.Add(2 * time.Hour)) {
				t.Fatalf("%s note-only update NextRefreshAfter = %v, want preserved %v", tc.name, updated.NextRefreshAfter, runtimeRefresh.Add(2*time.Hour))
			}
		})
	}
}

var pgAuthListTestDriverID atomic.Uint64

type pgAuthListTestRow struct {
	id        string
	content   string
	createdAt time.Time
	updatedAt time.Time
}

type pgAuthListTestDriver struct {
	rows []pgAuthListTestRow
}

type pgAuthListTestConn struct {
	rows []pgAuthListTestRow
}

type pgAuthListTestRows struct {
	rows  []pgAuthListTestRow
	index int
}

func (d *pgAuthListTestDriver) Open(string) (driver.Conn, error) {
	return &pgAuthListTestConn{rows: d.rows}, nil
}

func (c *pgAuthListTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *pgAuthListTestConn) Close() error { return nil }

func (c *pgAuthListTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *pgAuthListTestConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &pgAuthListTestRows{rows: c.rows}, nil
}

func (r *pgAuthListTestRows) Columns() []string {
	return []string{"id", "content", "created_at", "updated_at"}
}

func (r *pgAuthListTestRows) Close() error { return nil }

func (r *pgAuthListTestRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.index]
	r.index++
	dest[0] = row.id
	dest[1] = row.content
	dest[2] = row.createdAt
	dest[3] = row.updatedAt
	return nil
}

func TestPostgresStoreListRestoresLastRefreshFromMetadata_Issue9385(t *testing.T) {
	canonicalRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)
	aliasRefresh := time.Date(2026, time.December, 28, 3, 15, 0, 0, time.UTC)
	rowUpdatedAt := time.Date(2026, time.December, 29, 9, 0, 0, 0, time.UTC)

	driverName := fmt.Sprintf("pg-auth-list-issue9385-%d", pgAuthListTestDriverID.Add(1))
	sql.Register(driverName, &pgAuthListTestDriver{
		rows: []pgAuthListTestRow{
			{
				id:        "codex-canonical.json",
				content:   `{"type":"codex","email":"a@example.com","access_token":"at-a","refresh_token":"rt-a","last_refresh":"` + canonicalRefresh.Format(time.RFC3339) + `"}`,
				createdAt: canonicalRefresh,
				updatedAt: rowUpdatedAt,
			},
			{
				id:        "codex-alias.json",
				content:   `{"type":"codex","email":"b@example.com","access_token":"at-b","refresh_token":"rt-b","lastRefresh":"` + aliasRefresh.Format(time.RFC3339) + `"}`,
				createdAt: aliasRefresh,
				updatedAt: rowUpdatedAt,
			},
			{
				id:        "codex-missing.json",
				content:   `{"type":"codex","email":"c@example.com","access_token":"at-c","refresh_token":"rt-c"}`,
				createdAt: canonicalRefresh,
				updatedAt: rowUpdatedAt,
			},
		},
	})
	db, errOpen := sql.Open(driverName, "")
	if errOpen != nil {
		t.Fatalf("sql.Open() error = %v", errOpen)
	}
	t.Cleanup(func() {
		if errClose := db.Close(); errClose != nil {
			t.Errorf("db.Close() error = %v", errClose)
		}
	})

	dir := t.TempDir()
	s := &PostgresStore{
		db:      db,
		authDir: dir,
		cfg: PostgresStoreConfig{
			Schema:    "public",
			AuthTable: "auth_store",
		},
	}
	auths, errList := s.List(context.Background())
	if errList != nil {
		t.Fatalf("PostgresStore.List() error = %v", errList)
	}
	if len(auths) != 3 {
		t.Fatalf("PostgresStore.List() len = %d, want 3", len(auths))
	}
	byID := make(map[string]*cliproxyauth.Auth, len(auths))
	for _, a := range auths {
		byID[a.ID] = a
	}

	if a := byID["codex-canonical.json"]; a == nil || !a.LastRefreshedAt.Equal(canonicalRefresh) || a.Attributes[cliproxyauth.AttributeAuthKind] != cliproxyauth.AuthKindOAuth {
		t.Fatalf("canonical row = %+v, want LastRefreshedAt=%v auth_kind=oauth", a, canonicalRefresh)
	}
	if a := byID["codex-alias.json"]; a == nil || !a.LastRefreshedAt.Equal(aliasRefresh) || a.Attributes[cliproxyauth.AttributeAuthKind] != cliproxyauth.AuthKindOAuth {
		t.Fatalf("alias row = %+v, want LastRefreshedAt=%v auth_kind=oauth", a, aliasRefresh)
	}
	if a := byID["codex-missing.json"]; a == nil || !a.LastRefreshedAt.IsZero() {
		t.Fatalf("missing row LastRefreshedAt = %v, want zero (must not fabricate from row updated_at %v)", a, rowUpdatedAt)
	}
}
