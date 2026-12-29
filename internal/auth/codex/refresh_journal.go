package codex

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// RefreshJournal records consumption before sending a refresh grant. Claims never
// expire: an absent response is not evidence that the provider did not rotate it.
// Implementations must atomically create claims in the authoritative store, not
// a disposable local mirror. Receipts contain credentials and require the same
// protection as the credential store. Complete is called only by the claimant.
// RefreshClaim may return a *RefreshPreSendError only when it knows no claim
// exists in the store; all other claim errors fail closed as outcome unknown.
const PendingRefreshReceipt = `{"stage":"pending"}`

type RefreshJournal interface {
	RefreshClaim(context.Context, string) (bool, error)
	RefreshRead(context.Context, string) ([]byte, error)
	RefreshComplete(context.Context, string, []byte) error
	RefreshRelease(context.Context, string) error
}

// RefreshPreSendError reports a failure that occurred strictly before any
// refresh request bytes could be sent to the token endpoint.
type RefreshPreSendError struct {
	Stage string
	Cause error
}

func (e *RefreshPreSendError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("token refresh failed before send (%s): %v", e.Stage, e.Cause)
	}
	return "token refresh failed before send: " + e.Stage
}

func (e *RefreshPreSendError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsRefreshPreSendError reports whether err occurred strictly before sending
// the refresh grant, including wrapped partition errors when all failed
// partitions failed before send.
func IsRefreshPreSendError(err error) bool {
	if err == nil || IsRefreshOutcomeUnknown(err) {
		return false
	}
	var partitions interface {
		OuterRefreshError() error
		SIWCRefreshError() error
	}
	if errors.As(err, &partitions) && partitions != nil {
		outerErr := partitions.OuterRefreshError()
		siwcErr := partitions.SIWCRefreshError()
		if outerErr == nil && siwcErr == nil {
			return false
		}
		if outerErr != nil && !IsRefreshPreSendError(outerErr) {
			return false
		}
		if siwcErr != nil && !IsRefreshPreSendError(siwcErr) {
			return false
		}
		return true
	}
	var preSend *RefreshPreSendError
	return errors.As(err, &preSend)
}

const maxRefreshFailureDiagnosticBodyBytes = 256 * 1024

// RefreshFailureDiagnostic records the raw failure cause and any HTTP response
// observed during a failed OAuth refresh inside the protected refresh journal
// receipt for post-mortem diagnosis and manual credential recovery.
type RefreshFailureDiagnostic struct {
	OccurredAt    string      `json:"occurred_at,omitempty"`
	GrantSHA256   string      `json:"grant_sha256,omitempty"`
	ClientID      string      `json:"client_id,omitempty"`
	Error         string      `json:"error,omitempty"`
	StatusCode    int         `json:"status_code,omitempty"`
	RequestID     string      `json:"request_id,omitempty"`
	Headers       http.Header `json:"headers,omitempty"`
	BytesReceived *int64      `json:"bytes_received,omitempty"`
	Body          string      `json:"body,omitempty"`
	BodyBase64    string      `json:"body_base64,omitempty"`
	BodyTruncated bool        `json:"body_truncated,omitempty"`
}

func newRefreshFailureDiagnostic(cause error, resp *http.Response, body []byte) *RefreshFailureDiagnostic {
	diag := &RefreshFailureDiagnostic{
		OccurredAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if cause != nil {
		diag.Error = cause.Error()
	}
	if resp != nil {
		diag.StatusCode = resp.StatusCode
		if reqID := strings.TrimSpace(resp.Header.Get("x-request-id")); reqID != "" {
			diag.RequestID = reqID
		} else if reqID := strings.TrimSpace(resp.Header.Get("openai-request-id")); reqID != "" {
			diag.RequestID = reqID
		}
		if len(resp.Header) > 0 {
			diag.Headers = resp.Header.Clone()
		}
		received := int64(len(body))
		diag.BytesReceived = &received
		captured := body
		if len(captured) > maxRefreshFailureDiagnosticBodyBytes {
			captured = captured[:maxRefreshFailureDiagnosticBodyBytes]
			diag.BodyTruncated = true
		}
		if len(captured) > 0 {
			if utf8.Valid(captured) {
				diag.Body = string(captured)
			} else {
				diag.BodyBase64 = base64.StdEncoding.EncodeToString(captured)
			}
		}
	}
	return diag
}

func finalizeRefreshFailureDiagnostic(base *RefreshFailureDiagnostic, cause error, grantSHA256, clientID string) *RefreshFailureDiagnostic {
	var diag RefreshFailureDiagnostic
	if base != nil {
		diag = *base
		if base.Headers != nil {
			diag.Headers = base.Headers.Clone()
		}
		if base.BytesReceived != nil {
			received := *base.BytesReceived
			diag.BytesReceived = &received
		}
	}
	if diag.OccurredAt == "" {
		diag.OccurredAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if diag.Error == "" && cause != nil {
		diag.Error = cause.Error()
	}
	diag.GrantSHA256 = grantSHA256
	diag.ClientID = clientID
	return &diag
}

type refreshRejectedError struct {
	Cause      error
	Diagnostic *RefreshFailureDiagnostic
}

func (e *refreshRejectedError) Error() string {
	if e == nil || e.Cause == nil {
		return ""
	}
	return e.Cause.Error()
}

func (e *refreshRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// RefreshOutcomeUnknownError preserves the stage without exposing transport URLs,
// response bodies, or credentials in diagnostic messages.
type RefreshOutcomeUnknownError struct {
	Stage      string
	Cause      error
	Diagnostic *RefreshFailureDiagnostic
}

func (e *RefreshOutcomeUnknownError) Error() string {
	return "refresh_outcome_unknown: " + e.Stage + "; reconcile the refresh result or sign in again"
}

func (e *RefreshOutcomeUnknownError) Unwrap() error { return e.Cause }

// IsRefreshOutcomeUnknown also recognizes wrapped partition errors.
func IsRefreshOutcomeUnknown(err error) bool {
	var outcome *RefreshOutcomeUnknownError
	return errors.As(err, &outcome)
}

type refreshJournalContextKey struct{}

// WithRefreshJournal binds refresh attempts to their authoritative credential store.
func WithRefreshJournal(ctx context.Context, journal RefreshJournal) context.Context {
	return context.WithValue(ctx, refreshJournalContextKey{}, journal)
}

// SetRefreshJournal configures the journal for callers outside the auth manager.
func (o *CodexAuth) SetRefreshJournal(journal RefreshJournal) { o.refreshJournal = journal }

func refreshGrantKey(clientID, token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(clientID+"\x00"+token)))
}

// LegacyOuterGrantClaim returns only metadata fences tied to this exact grant.
func LegacyOuterGrantClaim(metadata map[string]any) string {
	token, _ := metadata["refresh_token"].(string)
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	outcomes, _ := metadata["codex_refresh_outcomes"].(map[string]any)
	outer, _ := outcomes["outer"].(map[string]any)
	key, _ := outer["grant_sha256"].(string)
	stage, _ := outer["stage"].(string)
	if stage != "" && key == refreshGrantKey(ClientID, token) {
		return key
	}
	return ""
}

// PreserveLegacyClaim reserves an ambiguous historic grant while preserving any completed receipt.
func (o *CodexAuth) PreserveLegacyClaim(ctx context.Context, metadata map[string]any) error {
	key := LegacyOuterGrantClaim(metadata)
	if key == "" {
		return nil
	}
	_, err := o.journal(ctx).RefreshClaim(ctx, key)
	if err != nil {
		return &RefreshOutcomeUnknownError{Stage: "legacy-claim", Cause: err}
	}
	return nil
}

func (o *CodexAuth) journal(ctx context.Context) RefreshJournal {
	if journal, ok := ctx.Value(refreshJournalContextKey{}).(RefreshJournal); ok && journal != nil {
		return journal
	}
	if o.refreshJournal != nil {
		return o.refreshJournal
	}
	return &processRefreshJournal
}

// journalRefresh returns a saved successful receipt to late callers. An incomplete
// claim is deliberately not reclaimed, even after a crash or a storage timeout.
func journalRefresh[T any](ctx context.Context, journal RefreshJournal, clientID, grant string, run func() (T, error), decode func(ojson.Result) (T, error)) (T, error) {
	var zero T
	key := refreshGrantKey(clientID, grant)
	claimed, errClaim := journal.RefreshClaim(ctx, key)
	if errClaim != nil {
		if IsRefreshPreSendError(errClaim) {
			return zero, errClaim
		}
		return zero, &RefreshOutcomeUnknownError{Stage: "claim", Cause: errClaim}
	}
	if !claimed {
		var value T
		var expires string
		seen := make(map[string]bool)
		for len(seen) < 1024 {
			if seen[key] {
				return zero, &RefreshOutcomeUnknownError{Stage: "receipt-cycle"}
			}
			seen[key] = true
			receipt, errRead := journal.RefreshRead(ctx, key)
			if errRead != nil {
				return zero, &RefreshOutcomeUnknownError{Stage: "receipt-read", Cause: errRead}
			}
			if len(receipt) == 0 {
				if len(seen) > 1 {
					return usableRefreshReceipt(value, expires)
				}
				return zero, &RefreshPreSendError{Stage: "claim-released"}
			}
			if !ojson.ValidBytes(receipt) {
				return zero, &RefreshOutcomeUnknownError{Stage: "pending"}
			}
			doc := ojson.ParseBytes(receipt)
			if stage := doc.Get("stage").String(); stage != "" {
				return zero, &RefreshOutcomeUnknownError{Stage: stage}
			}
			if code := doc.Get("rejected").String(); code != "" {
				return zero, fmt.Errorf("token refresh rejected: %s", code)
			}
			var errDecode error
			value, errDecode = decode(doc.Get("value"))
			if errDecode != nil {
				return zero, &RefreshOutcomeUnknownError{Stage: "receipt-decode", Cause: errDecode}
			}
			expires = doc.Get("value.expired").String()
			nextGrant := doc.Get("value.refresh_token").String()
			if nextGrant == "" || refreshGrantKey(clientID, nextGrant) == key {
				return usableRefreshReceipt(value, expires)
			}
			key = refreshGrantKey(clientID, nextGrant)
		}
		return zero, &RefreshOutcomeUnknownError{Stage: "receipt-chain-limit"}
	}

	value, errRun := run()
	completeCtx, cancelComplete := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancelComplete()
	if errRun != nil && IsRefreshPreSendError(errRun) {
		if errRelease := journal.RefreshRelease(completeCtx, key); errRelease != nil {
			return zero, errors.Join(errRun, &RefreshOutcomeUnknownError{Stage: "claim-release", Cause: errRelease})
		}
		return zero, errRun
	}
	doc := ojson.NewDoc(nil)
	var errSet error
	if errRun == nil {
		errSet = doc.Set("value", value)
	} else {
		var outcome *RefreshOutcomeUnknownError
		if errors.As(errRun, &outcome) {
			errSet = doc.Set("stage", outcome.Stage)
			if errSet == nil {
				diag := finalizeRefreshFailureDiagnostic(outcome.Diagnostic, outcome.Cause, key, clientID)
				if rawDiag, errMarshal := json.Marshal(diag); errMarshal != nil {
					errSet = errMarshal
				} else {
					errSet = doc.SetRawBytes("failure", rawDiag)
				}
			}
		} else {
			errSet = doc.Set("rejected", refreshRejectionCode(errRun))
			if errSet == nil {
				var rejected *refreshRejectedError
				var baseDiag *RefreshFailureDiagnostic
				cause := errRun
				if errors.As(errRun, &rejected) && rejected != nil {
					baseDiag = rejected.Diagnostic
					if rejected.Cause != nil {
						cause = rejected.Cause
					}
				}
				diag := finalizeRefreshFailureDiagnostic(baseDiag, cause, key, clientID)
				if rawDiag, errMarshal := json.Marshal(diag); errMarshal != nil {
					errSet = errMarshal
				} else {
					errSet = doc.SetRawBytes("failure", rawDiag)
				}
			}
		}
	}
	if errSet != nil {
		return zero, &RefreshOutcomeUnknownError{Stage: "receipt-encode", Cause: errSet}
	}
	// Use an independent acquisition context for the receipt, just as for the
	// exchange itself. Caller cancellation must not discard a successful rotation.
	if errComplete := journal.RefreshComplete(completeCtx, key, doc.Bytes()); errComplete != nil {
		return zero, errors.Join(errRun, &RefreshOutcomeUnknownError{Stage: "receipt-write", Cause: errComplete})
	}
	return value, errRun
}

func usableRefreshReceipt[T any](value T, expires string) (T, error) {
	expiry, errParse := time.Parse(time.RFC3339, expires)
	if errParse != nil || !expiry.After(time.Now()) {
		var zero T
		return zero, &RefreshOutcomeUnknownError{Stage: "receipt-expired", Cause: errParse}
	}
	return value, nil
}

func decodeRefreshReceipt(value ojson.Result) (*CodexTokenData, error) {
	if !value.IsObject() || value.Get("access_token").String() == "" || value.Get("expired").String() == "" {
		return nil, fmt.Errorf("invalid refresh receipt")
	}
	return &CodexTokenData{
		AccessToken:  value.Get("access_token").String(),
		RefreshToken: value.Get("refresh_token").String(),
		IDToken:      value.Get("id_token").String(),
		AccountID:    value.Get("account_id").String(),
		Email:        value.Get("email").String(),
		Expire:       value.Get("expired").String(),
		PlanType:     value.Get("plan_type").String(),
	}, nil
}

func decodeSIWCRefreshReceipt(value ojson.Result) (*CodexSIWCTokenData, error) {
	if !value.IsObject() || value.Get("access_token").String() == "" || value.Get("refresh_token").String() == "" || value.Get("client_id").String() == "" {
		return nil, fmt.Errorf("invalid SIWC refresh receipt")
	}
	scope := value.Get("scope").String()
	return &CodexSIWCTokenData{
		AccessToken:       value.Get("access_token").String(),
		RefreshToken:      value.Get("refresh_token").String(),
		IDToken:           value.Get("id_token").String(),
		ClientID:          value.Get("client_id").String(),
		Scope:             scope,
		Scopes:            strings.Fields(scope),
		Expire:            value.Get("expired").String(),
		ExpiresAt:         value.Get("expires_at").String(),
		EarliestRefreshAt: value.Get("earliest_refresh_at").Value(),
		LastRefresh:       value.Get("last_refresh").String(),
		DeviceID:          value.Get("device_id").String(),
	}, nil
}

func refreshRejectionCode(err error) string {
	raw := strings.ToLower(err.Error())
	for _, code := range []string{"refresh_token_reused", "refresh_token_expired", "refresh_token_invalidated", "token_revoked", "invalid_grant", "invalid_client"} {
		if strings.Contains(raw, code) {
			return code
		}
	}
	return "401 unauthorized"
}

// Direct SDK callers without a configured store still cannot replay an unresolved
// grant in this process. Server and utility callers attach a durable journal.
type memoryRefreshJournal struct {
	mu       sync.Mutex
	receipts map[string][]byte
}

var processRefreshJournal memoryRefreshJournal

func (j *memoryRefreshJournal) RefreshClaim(_ context.Context, key string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.receipts == nil {
		j.receipts = make(map[string][]byte)
	}
	if _, exists := j.receipts[key]; exists {
		return false, nil
	}
	j.receipts[key] = nil
	return true, nil
}

func (j *memoryRefreshJournal) RefreshRead(_ context.Context, key string) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	receipt, exists := j.receipts[key]
	if exists && receipt == nil {
		return []byte(PendingRefreshReceipt), nil
	}
	return append([]byte(nil), receipt...), nil
}

func (j *memoryRefreshJournal) RefreshComplete(_ context.Context, key string, receipt []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.receipts[key] = append([]byte(nil), receipt...)
	return nil
}

func (j *memoryRefreshJournal) RefreshRelease(_ context.Context, key string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	receipt, exists := j.receipts[key]
	if !exists {
		return nil
	}
	if receipt != nil {
		return fmt.Errorf("refresh receipt already exists")
	}
	delete(j.receipts, key)
	return nil
}

type refreshBodyReadTracker struct {
	body     io.ReadCloser
	readSeen *atomic.Bool
}

func (r *refreshBodyReadTracker) Read(p []byte) (int, error) {
	r.readSeen.Store(true)
	return r.body.Read(p)
}

func (r *refreshBodyReadTracker) Close() error {
	if r.body == nil {
		return nil
	}
	return r.body.Close()
}

type refreshCountingConn struct {
	net.Conn
	inFlight atomic.Int64
	written  atomic.Int64
	closed   atomic.Bool
}

func (c *refreshCountingConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	n, errWrite := c.Conn.Write(p)
	if n > 0 {
		c.written.Add(int64(n))
	}
	return n, errWrite
}

func (c *refreshCountingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func (c *refreshCountingConn) zeroBytesWrittenSince(startWritten int64) bool {
	if c == nil {
		return false
	}
	_ = c.Close()
	// Any in-flight Write may have already transmitted bytes without updating written yet.
	if c.inFlight.Load() != 0 {
		return false
	}
	return c.written.Load() == startWritten
}

func cloneIsolatedRefreshTransport(base http.RoundTripper, activeConn *atomic.Pointer[refreshCountingConn]) (*http.Transport, bool) {
	if base == nil {
		base = http.DefaultTransport
	}
	baseTransport, ok := base.(*http.Transport)
	if !ok || baseTransport == nil {
		return nil, false
	}
	cloned := baseTransport.Clone()
	// Refresh requests must not reuse stale idle connections from the shared pool
	// or retain idle sockets after completion, while keeping DisableKeepAlives false
	// so HTTP/1.1 requests omit "Connection: close".
	cloned.MaxIdleConnsPerHost = -1
	cloned.DisableKeepAlives = false

	// Preserve custom TLS dialers and HTTP/2-only configs verbatim: wrapping a custom
	// *tls.Conn breaks net/http's ALPN type assertion and counts plaintext rather than
	// wire bytes, and HTTP/2 control frames can also write independently of requests.
	hasCustomTLSDialer := cloned.DialTLSContext != nil || cloned.DialTLS != nil
	canTrackHTTP1Wire := !hasCustomTLSDialer && (cloned.Protocols == nil || cloned.Protocols.HTTP1())
	if !canTrackHTTP1Wire {
		return cloned, true
	}

	if cloned.TLSClientConfig != nil && len(cloned.TLSClientConfig.NextProtos) > 0 {
		filtered := make([]string, 0, len(cloned.TLSClientConfig.NextProtos))
		for _, proto := range cloned.TLSClientConfig.NextProtos {
			if proto != "h2" {
				filtered = append(filtered, proto)
			}
		}
		if len(filtered) == 0 {
			// Caller explicitly restricted ALPN to HTTP/2 only; keep transport intact.
			return cloned, true
		}
		tlsCfg := cloned.TLSClientConfig.Clone()
		tlsCfg.NextProtos = filtered
		cloned.TLSClientConfig = tlsCfg
	}

	var http1Only http.Protocols
	http1Only.SetHTTP1(true)
	cloned.Protocols = &http1Only
	cloned.ForceAttemptHTTP2 = false
	cloned.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)

	wrapConn := func(conn net.Conn, errDial error) (net.Conn, error) {
		if errDial != nil || conn == nil {
			return conn, errDial
		}
		tracked := &refreshCountingConn{Conn: conn}
		activeConn.Store(tracked)
		return tracked, nil
	}
	if cloned.DialContext != nil {
		baseDialContext := cloned.DialContext
		cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := baseDialContext(ctx, network, addr)
			return wrapConn(conn, errDial)
		}
	} else if cloned.Dial != nil {
		baseDial := cloned.Dial
		cloned.Dial = func(network, addr string) (net.Conn, error) {
			conn, errDial := baseDial(network, addr)
			return wrapConn(conn, errDial)
		}
	} else {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := dialer.DialContext(ctx, network, addr)
			return wrapConn(conn, errDial)
		}
	}
	return cloned, true
}

func isTypedPreConnectRefreshError(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr != nil {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr != nil && opErr.Op == "dial"
}

type refreshCloseIdleBody struct {
	io.ReadCloser
	once      sync.Once
	closeIdle func()
}

func (b *refreshCloseIdleBody) Close() error {
	errClose := b.ReadCloser.Close()
	if b.closeIdle != nil {
		b.once.Do(b.closeIdle)
	}
	return errClose
}

// doRefreshRequest forbids 307/308 redirects from silently replaying a POST body
// and classifies errors that occurred strictly before any request bytes left the
// process.
func (o *CodexAuth) doRefreshRequest(req *http.Request) (*http.Response, error) {
	var sawPreConn, sawConnReady, sawBodyRead atomic.Bool
	var haveStartWritten atomic.Bool
	var startWritten atomic.Int64
	var activeConn atomic.Pointer[refreshCountingConn]
	if req != nil {
		// Prevent net/http.Transport from internally replaying the POST body across connections.
		req.GetBody = nil
		if req.Body != nil && req.Body != http.NoBody {
			req.Body = &refreshBodyReadTracker{body: req.Body, readSeen: &sawBodyRead}
		}
		trace := &httptrace.ClientTrace{
			GetConn:           func(string) { sawPreConn.Store(true) },
			DNSStart:          func(httptrace.DNSStartInfo) { sawPreConn.Store(true) },
			ConnectStart:      func(string, string) { sawPreConn.Store(true) },
			TLSHandshakeStart: func() { sawPreConn.Store(true) },
			GotConn: func(info httptrace.GotConnInfo) {
				sawConnReady.Store(true)
				if !info.Reused {
					if tracked := activeConn.Load(); tracked != nil && tracked.inFlight.Load() == 0 {
						startWritten.Store(tracked.written.Load())
						haveStartWritten.Store(true)
					}
				}
			},
			WroteHeaderField: func(string, []string) { sawConnReady.Store(true) },
			WroteHeaders:     func() { sawConnReady.Store(true) },
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					sawConnReady.Store(true)
				}
			},
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	}
	var client http.Client
	if o != nil && o.httpClient != nil {
		client = *o.httpClient
	}
	var isolated *http.Transport
	if cloned, okIsolated := cloneIsolatedRefreshTransport(client.Transport, &activeConn); okIsolated {
		isolated = cloned
		client.Transport = isolated
	}
	closeIsolated := true
	defer func() {
		if closeIsolated && isolated != nil {
			isolated.CloseIdleConnections()
		}
	}()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, errDo := client.Do(req)
	if errDo != nil {
		if !sawConnReady.Load() && !sawBodyRead.Load() && (sawPreConn.Load() || isTypedPreConnectRefreshError(errDo)) {
			return nil, &RefreshPreSendError{Stage: "connect", Cause: errDo}
		}
		if haveStartWritten.Load() {
			if tracked := activeConn.Load(); tracked.zeroBytesWrittenSince(startWritten.Load()) {
				return nil, &RefreshPreSendError{Stage: "write-zero", Cause: errDo}
			}
		}
		return nil, &RefreshOutcomeUnknownError{Stage: "transport", Cause: errDo}
	}
	if isolated != nil && resp != nil && resp.Body != nil {
		closeIsolated = false
		resp.Body = &refreshCloseIdleBody{
			ReadCloser: resp.Body,
			closeIdle:  isolated.CloseIdleConnections,
		}
	}
	return resp, nil
}
