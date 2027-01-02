package claude

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"golang.org/x/net/proxy"
)

// fakeClaudeTokenEndpoint counts refresh exchanges and answers profile lookups, so tests can assert how often a refresh grant reached the upstream.
type fakeClaudeTokenEndpoint struct {
	mu       sync.Mutex
	grants   []string
	respond  func(call int, req *http.Request) (*http.Response, error)
	profiles int
}

func (f *fakeClaudeTokenEndpoint) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case RefreshTokenURL:
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			f.mu.Lock()
			f.grants = append(f.grants, ojson.ParseBytes(body).Get("refresh_token").String())
			call := len(f.grants)
			f.mu.Unlock()
			return f.respond(call, req)
		case ProfileURL:
			f.mu.Lock()
			f.profiles++
			f.mu.Unlock()
			return claudeTestResponse(req, http.StatusOK, `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`), nil
		default:
			return nil, errors.New("unexpected OAuth request URL " + req.URL.String())
		}
	})}
}

func (f *fakeClaudeTokenEndpoint) sentGrants() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.grants...)
}

func claudeTestResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}
}

func claudeRotation(access, refresh string) func(int, *http.Request) (*http.Response, error) {
	return func(_ int, req *http.Request) (*http.Response, error) {
		return claudeTestResponse(req, http.StatusOK, `{"access_token":"`+access+`","refresh_token":"`+refresh+`","expires_in":3600}`), nil
	}
}

func newJournalClaudeAuth(endpoint *fakeClaudeTokenEndpoint, journal codex.RefreshJournal) *ClaudeAuth {
	return &ClaudeAuth{httpClient: endpoint.client(), refreshJournal: journal}
}

func readClaudeReceipt(t *testing.T, journal codex.RefreshJournal, refreshToken, accessToken string) ojson.Result {
	t.Helper()
	receipt, errRead := journal.RefreshRead(context.Background(), claudeGrantKey(refreshToken, accessToken))
	if errRead != nil {
		t.Fatal(errRead)
	}
	return ojson.ParseBytes(receipt)
}

func TestClaudeRefreshTwoInstancesShareFileJournalSingleExchange(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	dir := t.TempDir()
	ctx := context.Background()
	endpoint := &fakeClaudeTokenEndpoint{respond: claudeRotation("access-1", "refresh-1")}
	instanceA := newJournalClaudeAuth(endpoint, &codex.FileRefreshJournal{Dir: dir})
	instanceB := newJournalClaudeAuth(endpoint, &codex.FileRefreshJournal{Dir: dir})

	// A peer holding an unfinished claim leaves the grant pending for everyone else.
	peerJournal := &codex.FileRefreshJournal{Dir: dir}
	pendingKey := claudeGrantKey("refresh-pending", "access-pending")
	if claimed, errClaim := peerJournal.RefreshClaim(ctx, pendingKey); errClaim != nil || !claimed {
		t.Fatalf("peer claim: claimed=%v error=%v", claimed, errClaim)
	}
	_, errPending := instanceB.RefreshTokensForCredential(ctx, "refresh-pending", "access-pending", 3)
	var outcome *codex.RefreshOutcomeUnknownError
	if !errors.As(errPending, &outcome) || outcome.Stage != "pending" {
		t.Fatalf("pending peer claim: error=%v, want outcome unknown at stage pending", errPending)
	}

	first, errFirst := instanceA.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
	if errFirst != nil || first.AccessToken != "access-1" || first.RefreshToken != "refresh-1" {
		t.Fatalf("instance A refresh: value=%+v error=%v", first, errFirst)
	}
	second, errSecond := instanceB.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
	if errSecond != nil || second.AccessToken != "access-1" || second.RefreshToken != "refresh-1" {
		t.Fatalf("instance B did not adopt A's receipt: value=%+v error=%v", second, errSecond)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 || grants[0] != "refresh-0" {
		t.Fatalf("upstream refresh grants = %q, want exactly one exchange of refresh-0", grants)
	}
}

func TestClaudeRefreshOmittedRefreshTokenAdvancesKey(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(call int, req *http.Request) (*http.Response, error) {
		access := "access-1"
		if call > 1 {
			access = "access-2"
		}
		return claudeTestResponse(req, http.StatusOK, `{"access_token":"`+access+`","expires_in":3600}`), nil
	}}
	auth := newJournalClaudeAuth(endpoint, codex.NewMemoryRefreshJournal())
	first, errFirst := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if errFirst != nil || first.RefreshToken != "refresh-0" || first.AccessToken != "access-1" {
		t.Fatalf("first refresh: value=%+v error=%v", first, errFirst)
	}
	second, errSecond := auth.RefreshTokensForCredential(ctx, first.RefreshToken, first.AccessToken, 1)
	if errSecond != nil || second.AccessToken != "access-2" {
		t.Fatalf("refresh after an omitted refresh_token reused the old receipt: value=%+v error=%v", second, errSecond)
	}
	if grants := endpoint.sentGrants(); len(grants) != 2 {
		t.Fatalf("upstream refresh grants = %q, want two exchanges", grants)
	}
}

func TestClaudeRefreshExpiredReceiptClaimsNextGrant(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(call int, req *http.Request) (*http.Response, error) {
		if call == 1 {
			return claudeRotation("access-1", "refresh-1")(call, req)
		}
		return claudeRotation("access-2", "refresh-2")(call, req)
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	if _, errFirst := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1); errFirst != nil {
		t.Fatal(errFirst)
	}
	// Age the receipt deterministically instead of sleeping past its expiry.
	key := claudeGrantKey("refresh-0", "access-0")
	receipt, errRead := journal.RefreshRead(ctx, key)
	if errRead != nil {
		t.Fatal(errRead)
	}
	doc := ojson.NewDoc(receipt)
	if errSet := doc.Set("value.expired", "2000-01-01T00:00:00Z"); errSet != nil {
		t.Fatal(errSet)
	}
	if errComplete := journal.RefreshComplete(ctx, key, doc.Bytes()); errComplete != nil {
		t.Fatal(errComplete)
	}

	late, errLate := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if errLate != nil || late.AccessToken != "access-2" || late.RefreshToken != "refresh-2" {
		t.Fatalf("late caller did not claim the unused next grant: value=%+v error=%v", late, errLate)
	}
	if grants := endpoint.sentGrants(); len(grants) != 2 || grants[0] != "refresh-0" || grants[1] != "refresh-1" {
		t.Fatalf("upstream refresh grants = %q, want refresh-0 then refresh-1", grants)
	}
}

func TestClaudeRefreshDialFailureReleasesClaim(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(call int, req *http.Request) (*http.Response, error) {
		if call == 1 {
			return nil, &claudeDialError{err: errors.New("claude oauth tls: dial upstream: connection refused")}
		}
		return claudeRotation("access-1", "refresh-1")(call, req)
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	_, errDial := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if !codex.IsRefreshPreSendError(errDial) {
		t.Fatalf("dial failure: error=%v, want pre-send", errDial)
	}
	if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
		t.Fatalf("dial failure kept the claim: receipt=%s", receipt.Raw)
	}
	value, errRetry := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if errRetry != nil || value.AccessToken != "access-1" {
		t.Fatalf("retry after a released claim: value=%+v error=%v", value, errRetry)
	}
}

func TestClaudeRefreshResponseLossKeepsClaim(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(int, *http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset by peer")
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	for attempt := 0; attempt < 2; attempt++ {
		_, errRefresh := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
		if !codex.IsRefreshOutcomeUnknown(errRefresh) {
			t.Fatalf("attempt %d: error=%v, want outcome unknown", attempt, errRefresh)
		}
	}
	if got := readClaudeReceipt(t, journal, "refresh-0", "access-0").Get("stage").String(); got != "transport" {
		t.Fatalf("receipt stage = %q, want transport", got)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("upstream refresh grants = %q, want one exchange", grants)
	}
}

func TestClaudeRefreshRedirectIsOutcomeUnknown(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		resp := claudeTestResponse(req, http.StatusTemporaryRedirect, "")
		resp.Header.Set("Location", RefreshTokenURL)
		return resp, nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	_, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 3)
	if !codex.IsRefreshOutcomeUnknown(errRefresh) {
		t.Fatalf("redirect: error=%v, want outcome unknown", errRefresh)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("redirect was followed: upstream refresh grants = %q", grants)
	}
}

func TestClaudeRefresh5xxKeepsClaimNoRetry(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		return claudeTestResponse(req, http.StatusServiceUnavailable, `{"error":"overloaded"}`), nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	_, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 3)
	if !codex.IsRefreshOutcomeUnknown(errRefresh) {
		t.Fatalf("5xx: error=%v, want outcome unknown", errRefresh)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("5xx was retried: upstream refresh grants = %q", grants)
	}
	if got := readClaudeReceipt(t, journal, "refresh-0", "access-0").Get("stage").String(); got == "" {
		t.Fatal("5xx released the claim")
	}
}

func TestClaudeRefresh429ReleasesClaimAndBlocks(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		resp := claudeTestResponse(req, http.StatusTooManyRequests, `{"error":"rate_limited"}`)
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	_, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 3)
	if !codex.IsRefreshPreSendError(errRefresh) || !strings.Contains(errRefresh.Error(), "status 429") {
		t.Fatalf("429: error=%v, want a pre-send error naming status 429", errRefresh)
	}
	if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
		t.Fatalf("429 kept the claim: receipt=%s", receipt.Raw)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("429 was retried: upstream refresh grants = %q", grants)
	}
	if blocked := claudeRefreshBlockedUntil("refresh-0"); blocked.IsZero() {
		t.Fatal("429 did not block the refresh token")
	}
}

func TestClaudeRefreshAccountOnHoldPreservedInRejectionReceipt(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		return claudeTestResponse(req, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"account_on_hold","error_uri":"https://claude.ai/restricted?ref=TS-secret"}`), nil
	}}
	first := newJournalClaudeAuth(endpoint, journal)
	_, errFirst := first.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
	var firstHTTPErr *refreshHTTPError
	if !errors.As(errFirst, &firstHTTPErr) || firstHTTPErr.StatusCode() != http.StatusBadRequest || firstHTTPErr.ErrorCode() != "account_on_hold" {
		t.Fatalf("first refresh error=%v, want status 400 account_on_hold", errFirst)
	}
	receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0")
	if got := receipt.Get("rejected").String(); got != "status 400 account_on_hold" {
		t.Fatalf("receipt rejected=%q, want %q", got, "status 400 account_on_hold")
	}
	if strings.Contains(receipt.Raw, "TS-secret") || strings.Contains(receipt.Raw, "error_uri") {
		t.Fatalf("receipt leaked response text: %s", receipt.Raw)
	}
	second := newJournalClaudeAuth(endpoint, journal)
	_, errSecond := second.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
	var secondHTTPErr *refreshHTTPError
	if !errors.As(errSecond, &secondHTTPErr) || secondHTTPErr.StatusCode() != http.StatusBadRequest || secondHTTPErr.ErrorCode() != "account_on_hold" {
		t.Fatalf("second refresh error=%v, want status 400 account_on_hold", errSecond)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("account_on_hold grant was sent %d times, want 1", len(grants))
	}
}

func TestClaudeRefreshInvalidGrantRecordedAsRejection(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		return claudeTestResponse(req, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"private diagnostic text"}`), nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	if _, errRefresh := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3); errRefresh == nil || !strings.Contains(errRefresh.Error(), "invalid_grant") {
		t.Fatalf("invalid_grant: error=%v", errRefresh)
	}
	receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0")
	if got := receipt.Get("rejected").String(); got != "status 400 invalid_grant" {
		t.Fatalf("rejected receipt = %q, want status 400 invalid_grant", got)
	}
	if strings.Contains(receipt.Raw, "private diagnostic text") {
		t.Fatalf("receipt leaked response body text: %s", receipt.Raw)
	}
	_, errLate := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
	if errLate == nil || !strings.Contains(errLate.Error(), "token refresh rejected: status 400 invalid_grant") {
		t.Fatalf("late caller error = %v", errLate)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("rejected grant was sent again: upstream refresh grants = %q", grants)
	}
}

func TestClaudeRefreshTokenExpiredStaysTerminal(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		return claudeTestResponse(req, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Refresh token expired"}`), nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	if _, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 1); errRefresh == nil {
		t.Fatal("expired refresh token returned no error")
	}
	if got := readClaudeReceipt(t, journal, "refresh-0", "access-0").Get("rejected").String(); got != "status 400 refresh_token_expired" {
		t.Fatalf("rejected receipt = %q, want status 400 refresh_token_expired", got)
	}
}

func TestClaudeRefreshBlockedUntilDoesNotClaim(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	endpoint := &fakeClaudeTokenEndpoint{respond: claudeRotation("access-1", "refresh-1")}
	auth := newJournalClaudeAuth(endpoint, journal)
	setClaudeRefreshBlockedUntil("refresh-0", time.Now().Add(time.Hour))
	if _, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 3); errRefresh == nil {
		t.Fatal("blocked refresh token returned no error")
	}
	if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
		t.Fatalf("blocked refresh claimed the grant: receipt=%s", receipt.Raw)
	}
	if grants := endpoint.sentGrants(); len(grants) != 0 {
		t.Fatalf("blocked refresh reached the upstream: %q", grants)
	}
}

func TestClaudeRefreshUsesContextHTTPClient(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	endpoint := &fakeClaudeTokenEndpoint{respond: claudeRotation("access-1", "refresh-1")}
	auth := &ClaudeAuth{
		httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("default client must not be used")
		})},
		refreshJournal: codex.NewMemoryRefreshJournal(),
	}
	ctx := WithOAuthHTTPClient(context.Background(), endpoint.client())
	value, errRefresh := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if errRefresh != nil || value.AccessToken != "access-1" || value.AccountUUID == "" {
		t.Fatalf("context client refresh: value=%+v error=%v", value, errRefresh)
	}
}

type failingClaudeDialer struct{}

func (failingClaudeDialer) Dial(_, _ string) (net.Conn, error) {
	return nil, errors.New("connection refused")
}

// closingClaudeDialer returns a connection whose peer is already closed, so the
// TLS handshake fails after the TCP connection succeeds.
type closingClaudeDialer struct{}

func (closingClaudeDialer) Dial(_, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	if errClose := serverConn.Close(); errClose != nil {
		return nil, errClose
	}
	return clientConn, nil
}

func TestClaudeRefreshRealTransportDialAndHandshakeFailuresArePreSend(t *testing.T) {
	for name, dialer := range map[string]proxy.Dialer{"dial": failingClaudeDialer{}, "handshake": closingClaudeDialer{}} {
		t.Run(name, func(t *testing.T) {
			resetClaudeRefreshState()
			t.Cleanup(resetClaudeRefreshState)
			roundTripper := &utlsRoundTripper{dialer: dialer, sessionCache: claudeOAuthSessionCache("")}
			roundTripper.transport = &http.Transport{DialTLSContext: roundTripper.dialTLSContext}
			journal := codex.NewMemoryRefreshJournal()
			auth := &ClaudeAuth{httpClient: &http.Client{Transport: roundTripper}, refreshJournal: journal}
			_, errRefresh := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 1)
			if !codex.IsRefreshPreSendError(errRefresh) {
				t.Fatalf("%s failure through net/http: error=%v, want pre-send", name, errRefresh)
			}
			if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
				t.Fatalf("%s failure kept the claim: receipt=%s", name, receipt.Raw)
			}
		})
	}
}

func TestClaudeRefreshStandardClientPreSendErrorReleasesClaim(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	journal := codex.NewMemoryRefreshJournal()
	standardClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			},
		},
	}
	endpoint := &fakeClaudeTokenEndpoint{respond: claudeRotation("access-1", "refresh-1")}
	auth := newJournalClaudeAuth(endpoint, journal)
	ctx := WithOAuthHTTPClient(context.Background(), standardClient)
	_, errRefresh := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	if !codex.IsRefreshPreSendError(errRefresh) || codex.IsRefreshOutcomeUnknown(errRefresh) {
		t.Fatalf("standard client dial error = %v, want pre-send without unknown outcome", errRefresh)
	}
	if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
		t.Fatalf("standard client pre-send failure kept the claim: receipt=%s", receipt.Raw)
	}

	recovered, errRecovered := auth.RefreshTokensForCredential(context.Background(), "refresh-0", "access-0", 1)
	if errRecovered != nil || recovered == nil || recovered.AccessToken != "access-1" {
		t.Fatalf("retry after standard client pre-send failure = (%+v, %v), want access-1", recovered, errRecovered)
	}
}

func TestClaudeRefreshExpiredReceiptRespectsNextGrantCooldown(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	ctx := context.Background()
	journal := codex.NewMemoryRefreshJournal()
	firstKey := claudeGrantKey("refresh-0", "access-0")
	claimed, errClaim := journal.RefreshClaim(ctx, firstKey)
	if errClaim != nil || !claimed {
		t.Fatalf("RefreshClaim: claimed=%v err=%v", claimed, errClaim)
	}
	expiredAt := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	receipt := []byte(`{"value":{"access_token":"access-1","refresh_token":"refresh-1","expired":"` + expiredAt + `"}}`)
	if errComplete := journal.RefreshComplete(ctx, firstKey, receipt); errComplete != nil {
		t.Fatalf("RefreshComplete: %v", errComplete)
	}

	endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
		resp := claudeTestResponse(req, http.StatusTooManyRequests, `{"error":"rate_limit_error"}`)
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	}}
	auth := newJournalClaudeAuth(endpoint, journal)
	if _, errFirst := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1); errFirst == nil {
		t.Fatal("expected 429 error on refresh-1")
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 || grants[0] != "refresh-1" {
		t.Fatalf("first sent grants = %v, want [refresh-1]", grants)
	}
	if nextReceipt := readClaudeReceipt(t, journal, "refresh-1", "access-1"); nextReceipt.Exists() {
		t.Fatalf("429 on refresh-1 kept the claim: receipt=%s", nextReceipt.Raw)
	}

	_, errSecond := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 1)
	var httpErr *refreshHTTPError
	if !errors.As(errSecond, &httpErr) || httpErr.status != http.StatusTooManyRequests {
		t.Fatalf("second error = %v, want 429 refreshHTTPError", errSecond)
	}
	if grants := endpoint.sentGrants(); len(grants) != 1 {
		t.Fatalf("second call ignored refresh-1 cooldown: sent grants = %v", grants)
	}
	if nextReceipt := readClaudeReceipt(t, journal, "refresh-1", "access-1"); nextReceipt.Exists() {
		t.Fatalf("blocked refresh-1 claimed the grant: receipt=%s", nextReceipt.Raw)
	}
}

type failingReadCloser struct {
	err error
}

func (r failingReadCloser) Read([]byte) (int, error) {
	return 0, r.err
}

func (r failingReadCloser) Close() error {
	return nil
}

func TestClaudeRefresh429WithUnreadableBodyReleasesClaimAndBlocks(t *testing.T) {
	cases := []struct {
		name  string
		build func(*http.Request) *http.Response
	}{
		{
			name: "truncated body",
			build: func(req *http.Request) *http.Response {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       failingReadCloser{err: io.ErrUnexpectedEOF},
					Header:     http.Header{"Retry-After": []string{"60"}},
					Request:    req,
				}
			},
		},
		{
			name: "invalid gzip body",
			build: func(req *http.Request) *http.Response {
				resp := claudeTestResponse(req, http.StatusTooManyRequests, "not-valid-gzip")
				resp.Header.Set("Content-Encoding", "gzip")
				resp.Header.Set("Retry-After", "60")
				return resp
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetClaudeRefreshState()
			t.Cleanup(resetClaudeRefreshState)
			ctx := context.Background()
			journal := codex.NewMemoryRefreshJournal()
			rotate := false
			endpoint := &fakeClaudeTokenEndpoint{respond: func(_ int, req *http.Request) (*http.Response, error) {
				if rotate {
					return claudeTestResponse(req, http.StatusOK, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":3600}`), nil
				}
				return tc.build(req), nil
			}}
			auth := newJournalClaudeAuth(endpoint, journal)

			_, errFirst := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
			if !codex.IsRefreshPreSendError(errFirst) || !strings.Contains(errFirst.Error(), "status 429") {
				t.Fatalf("first error=%v, want pre-send error naming status 429", errFirst)
			}
			if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
				t.Fatalf("429 with %s kept the claim: receipt=%s", tc.name, receipt.Raw)
			}
			if grants := endpoint.sentGrants(); len(grants) != 1 || grants[0] != "refresh-0" {
				t.Fatalf("first sent grants=%v, want [refresh-0]", grants)
			}
			if blocked := claudeRefreshBlockedUntil("refresh-0"); blocked.IsZero() {
				t.Fatalf("429 with %s did not record cooldown", tc.name)
			}

			_, errSecond := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
			var httpErr *refreshHTTPError
			if !errors.As(errSecond, &httpErr) || httpErr.status != http.StatusTooManyRequests {
				t.Fatalf("second error=%v, want 429 refreshHTTPError", errSecond)
			}
			if grants := endpoint.sentGrants(); len(grants) != 1 {
				t.Fatalf("second call ignored cooldown: sent grants=%v", grants)
			}
			if receipt := readClaudeReceipt(t, journal, "refresh-0", "access-0"); receipt.Exists() {
				t.Fatalf("blocked refresh claimed the grant: receipt=%s", receipt.Raw)
			}

			clearClaudeRefreshBlockedUntil("refresh-0")
			rotate = true
			rotated, errRecover := auth.RefreshTokensForCredential(ctx, "refresh-0", "access-0", 3)
			if errRecover != nil {
				t.Fatalf("recovery after cooldown cleared failed: %v", errRecover)
			}
			if rotated == nil || rotated.AccessToken != "access-1" || rotated.RefreshToken != "refresh-1" {
				t.Fatalf("rotated=%+v, want access-1/refresh-1", rotated)
			}
			if grants := endpoint.sentGrants(); len(grants) != 2 || grants[1] != "refresh-0" {
				t.Fatalf("sent grants after recovery=%v, want second attempt with refresh-0", grants)
			}
		})
	}
}
