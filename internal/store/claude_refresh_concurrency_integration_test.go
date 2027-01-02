package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const claudeConcurrencyAuthID = "claude-shared.json"

// claudeTokenEndpoint stands in for Anthropic's OAuth control plane. It records every refresh grant it receives and can hold the first exchange open so a test can act while that grant is claimed but not yet answered.
type claudeTokenEndpoint struct {
	mu      sync.Mutex
	grants  []string
	arrived chan struct{}
	release chan struct{}
	once    sync.Once
}

func newClaudeTokenEndpoint() *claudeTokenEndpoint {
	return &claudeTokenEndpoint{arrived: make(chan struct{}), release: make(chan struct{})}
}

func (e *claudeTokenEndpoint) sentGrants() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.grants...)
}

func (e *claudeTokenEndpoint) context(ctx context.Context) context.Context {
	return claudeauth.WithOAuthHTTPClient(ctx, &http.Client{Transport: claudeEndpointRoundTripper{endpoint: e}})
}

type claudeEndpointRoundTripper struct {
	endpoint *claudeTokenEndpoint
}

func (rt claudeEndpointRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	e := rt.endpoint
	switch req.URL.String() {
	case claudeauth.RefreshTokenURL:
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		grant := ojson.ParseBytes(body).Get("refresh_token").String()
		e.mu.Lock()
		e.grants = append(e.grants, grant)
		call := len(e.grants)
		e.mu.Unlock()
		if call == 1 {
			e.once.Do(func() { close(e.arrived) })
			select {
			case <-e.release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		// Each grant rotates to the next numbered pair: refresh-0 yields access-1 and refresh-1, and so on.
		next := strings.TrimPrefix(grant, "refresh-")
		var index int
		if _, errScan := fmt.Sscanf(next, "%d", &index); errScan != nil {
			return nil, errScan
		}
		return claudeEndpointResponse(req, fmt.Sprintf(`{"access_token":"access-%d","refresh_token":"refresh-%d","expires_in":3600}`, index+1, index+1)), nil
	case claudeauth.ProfileURL:
		return claudeEndpointResponse(req, `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`), nil
	default:
		return nil, errors.New("unexpected OAuth request URL " + req.URL.String())
	}
}

func claudeEndpointResponse(req *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}
}

// claudeInstance is one CLIProxyAPI instance: its own store object and local mirror over the shared database, its own manager and its own executor.
type claudeInstance struct {
	store   *PostgresStore
	manager *cliproxyauth.Manager
}

func newClaudeInstance(t *testing.T, ctx context.Context, db *sql.DB) *claudeInstance {
	t.Helper()
	spool := t.TempDir()
	store := &PostgresStore{
		db:         db,
		cfg:        PostgresStoreConfig{ConfigTable: defaultConfigTable, AuthTable: defaultAuthTable, CooldownTable: defaultCooldownTable},
		spoolRoot:  spool,
		configPath: filepath.Join(spool, "config", "config.yaml"),
		authDir:    filepath.Join(spool, "auths"),
	}
	store.cooldownStore = &postgresCooldownStateStore{store: store}
	if errSchema := store.EnsureSchema(ctx); errSchema != nil {
		t.Fatal(errSchema)
	}
	manager := cliproxyauth.NewManager(store, nil, nil)
	manager.RegisterExecutor(executor.NewClaudeExecutor(&config.Config{}))
	return &claudeInstance{store: store, manager: manager}
}

func (i *claudeInstance) load(t *testing.T, ctx context.Context) {
	t.Helper()
	if errLoad := i.manager.Load(ctx); errLoad != nil {
		t.Fatal(errLoad)
	}
	if _, ok := i.manager.GetByID(claudeConcurrencyAuthID); !ok {
		t.Fatalf("instance did not load %s", claudeConcurrencyAuthID)
	}
}

func (i *claudeInstance) tokens(t *testing.T) (string, string) {
	t.Helper()
	auth, ok := i.manager.GetByID(claudeConcurrencyAuthID)
	if !ok {
		t.Fatalf("instance lost %s", claudeConcurrencyAuthID)
	}
	access, _ := auth.Metadata["access_token"].(string)
	refresh, _ := auth.Metadata["refresh_token"].(string)
	return access, refresh
}

func storedClaudeRefreshToken(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var refresh string
	if errQuery := db.QueryRowContext(ctx, "SELECT content->>'refresh_token' FROM "+defaultAuthTable+" WHERE id = $1", claudeConcurrencyAuthID).Scan(&refresh); errQuery != nil {
		t.Fatal(errQuery)
	}
	return refresh
}

// claudeIntegrationGrantKey mirrors the Claude grant key so the test can age a receipt in the shared journal. If the key derivation changes, RefreshRead returns nothing and the test fails rather than passing vacuously.
func claudeIntegrationGrantKey(refreshToken, accessToken string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("claude\x00"+claudeauth.ClientID+"\x00"+refreshToken+"\x00"+accessToken)))
}

func TestClaudeRefreshConcurrentInstances(t *testing.T) {
	db := startIntegrationPostgres(t)
	ctx := context.Background()
	endpoint := newClaudeTokenEndpoint()

	instanceA := newClaudeInstance(t, ctx, db)
	instanceB := newClaudeInstance(t, ctx, db)
	// Instances C and D start alongside A and B but stay idle until after A's rotation, so they still hold the original tokens when they next refresh.
	instanceC := newClaudeInstance(t, ctx, db)
	instanceD := newClaudeInstance(t, ctx, db)
	// Instance E also stays idle, then records ordinary request results.
	instanceE := newClaudeInstance(t, ctx, db)

	// One near-expiry login: the access token is still valid, so every instance schedules its refresh at the same lead time.
	login := &cliproxyauth.Auth{
		ID: claudeConcurrencyAuthID, FileName: claudeConcurrencyAuthID, Provider: "claude", Status: cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"type": "claude", "email": "user@example.com", "access_token": "access-0", "refresh_token": "refresh-0",
			"expired": time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	if _, errSave := instanceA.store.Save(cliproxyauth.WithAuthCreationIntent(ctx), login); errSave != nil {
		t.Fatal(errSave)
	}
	for _, instance := range []*claudeInstance{instanceA, instanceB, instanceC, instanceD, instanceE} {
		instance.load(t, ctx)
	}

	type refreshResult struct {
		auth *cliproxyauth.Auth
		err  error
	}
	resultA := make(chan refreshResult, 1)
	go func() {
		auth, errRefresh := instanceA.manager.ForceRefreshAuth(endpoint.context(ctx), claudeConcurrencyAuthID)
		resultA <- refreshResult{auth: auth, err: errRefresh}
	}()
	// A's exchange has reached the upstream, so its claim is committed in Postgres.
	<-endpoint.arrived

	_, errPending := instanceB.manager.ForceRefreshAuth(endpoint.context(ctx), claudeConcurrencyAuthID)
	if !errors.Is(errPending, claudeauth.ErrClaudeRefreshDeferred) {
		t.Fatalf("instance B during A's exchange: error=%v, want a deferral to A's pending claim", errPending)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("instance B sent the grant while A held the claim: grants=%q", grants)
	}

	close(endpoint.release)
	if result := <-resultA; result.err != nil {
		t.Fatalf("instance A refresh: %v", result.err)
	}
	if _, errAdopt := instanceB.manager.ForceRefreshAuth(endpoint.context(ctx), claudeConcurrencyAuthID); errAdopt != nil {
		t.Fatalf("instance B adopting A's receipt: %v", errAdopt)
	}
	// C was idle throughout A's rotation and now refreshes with the old tokens.
	if _, errDelayed := instanceC.manager.ForceRefreshAuth(endpoint.context(ctx), claudeConcurrencyAuthID); errDelayed != nil {
		t.Fatalf("delayed instance C adopting A's receipt: %v", errDelayed)
	}

	if grants := endpoint.sentGrants(); len(grants) != 1 || grants[0] != "refresh-0" {
		t.Fatalf("upstream refresh grants = %q, want exactly one exchange of refresh-0", grants)
	}
	for name, instance := range map[string]*claudeInstance{"A": instanceA, "B": instanceB, "C": instanceC} {
		if access, refresh := instance.tokens(t); access != "access-1" || refresh != "refresh-1" {
			t.Fatalf("instance %s holds %s/%s, want access-1/refresh-1", name, access, refresh)
		}
	}
	if stored := storedClaudeRefreshToken(t, ctx, db); stored != "refresh-1" {
		t.Fatalf("shared store refresh_token = %q, want refresh-1", stored)
	}

	// E still holds the original tokens. Recording a request result or a metadata
	// entry must not write them back over A's rotation in the shared store.
	instanceE.manager.MarkResult(ctx, cliproxyauth.Result{AuthID: claudeConcurrencyAuthID, Provider: "claude", Model: "claude-sonnet-4-5", Success: true})
	if stored := storedClaudeRefreshToken(t, ctx, db); stored != "refresh-1" {
		t.Fatalf("MarkResult on delayed instance E wrote %q back over the rotated refresh-1", stored)
	}
	instanceE.manager.PersistMetadataEntry(ctx, claudeConcurrencyAuthID, 0, "organization_name", "Org", nil)
	if stored := storedClaudeRefreshToken(t, ctx, db); stored != "refresh-1" {
		t.Fatalf("PersistMetadataEntry on delayed instance E wrote %q back over the rotated refresh-1", stored)
	}

	// D wakes only after A's new access token has expired. The receipt still names A's unused refresh-1, so D claims and sends that grant, never refresh-0.
	key := claudeIntegrationGrantKey("refresh-0", "access-0")
	receipt, errRead := instanceA.store.RefreshRead(ctx, key)
	if errRead != nil || len(receipt) == 0 {
		t.Fatalf("read A's receipt: receipt=%q error=%v", receipt, errRead)
	}
	aged := ojson.NewDoc(receipt)
	if errSet := aged.Set("value.expired", "2000-01-01T00:00:00Z"); errSet != nil {
		t.Fatal(errSet)
	}
	// The journal API never rewrites a completed receipt, so age it in place.
	if _, errAge := db.ExecContext(ctx, "UPDATE "+instanceA.store.refreshTable()+" SET receipt = $2 WHERE id = $1", key, aged.Bytes()); errAge != nil {
		t.Fatal(errAge)
	}
	if _, errExpired := instanceD.manager.ForceRefreshAuth(endpoint.context(ctx), claudeConcurrencyAuthID); errExpired != nil {
		t.Fatalf("delayed instance D after the receipt expired: %v", errExpired)
	}
	if grants := endpoint.sentGrants(); len(grants) != 2 || grants[0] != "refresh-0" || grants[1] != "refresh-1" {
		t.Fatalf("upstream refresh grants = %q, want refresh-0 then refresh-1", grants)
	}
	if access, refresh := instanceD.tokens(t); access != "access-2" || refresh != "refresh-2" {
		t.Fatalf("instance D holds %s/%s, want access-2/refresh-2", access, refresh)
	}
	if stored := storedClaudeRefreshToken(t, ctx, db); stored != "refresh-2" {
		t.Fatalf("shared store refresh_token = %q, want refresh-2", stored)
	}
}
