package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"path"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	log "github.com/sirupsen/logrus"
)

func (s *ObjectTokenStore) localRefreshJournal() *codex.FileRefreshJournal {
	dir := s.spoolRoot
	if dir == "" {
		dir = s.authDir
	}
	return &codex.FileRefreshJournal{Dir: dir}
}

// RefreshClaim requires S3 conditional creation, not a last-writer-wins upload,
// unless single-instance AllowUnconditional mode delegates to the local file journal.
// Backends that reject or ignore If-None-Match fail the capability probe strictly
// before any claim or OAuth request. A claim is never deleted or retried after an
// uncertain PUT response.
func (s *ObjectTokenStore) RefreshClaim(ctx context.Context, key string) (bool, error) {
	if s == nil {
		return false, &codex.RefreshPreSendError{Stage: "claim", Cause: fmt.Errorf("object refresh journal is unavailable")}
	}
	if s.cfg.AllowUnconditional {
		return s.localRefreshJournal().RefreshClaim(ctx, key)
	}
	if s.client == nil {
		return false, &codex.RefreshPreSendError{Stage: "claim", Cause: fmt.Errorf("object refresh journal is unavailable")}
	}
	if errProbe := s.ensureRefreshConditionalCreate(ctx); errProbe != nil {
		return false, &codex.RefreshPreSendError{Stage: "claim-probe", Cause: errProbe}
	}
	claimed, errClaim := s.createRefreshObject(ctx, s.refreshObjectKey(key, "claim"), []byte("pending"))
	if errClaim == nil && claimed {
		s.refreshClaims.Store(key, struct{}{})
	}
	return claimed, errClaim
}

func (s *ObjectTokenStore) RefreshRead(ctx context.Context, key string) ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("object refresh journal is unavailable")
	}
	if s.cfg.AllowUnconditional {
		return s.localRefreshJournal().RefreshRead(ctx, key)
	}
	if s.client == nil {
		return nil, fmt.Errorf("object refresh journal is unavailable")
	}
	object, errGet := s.client.GetObject(ctx, s.cfg.Bucket, s.refreshObjectKey(key, "receipt"), minio.GetObjectOptions{})
	if errGet != nil {
		return nil, errGet
	}
	data, errRead := io.ReadAll(object)
	errClose := object.Close()
	if errRead != nil {
		response := minio.ToErrorResponse(errRead)
		if response.StatusCode == http.StatusNotFound {
			_, errStat := s.client.StatObject(ctx, s.cfg.Bucket, s.refreshObjectKey(key, "claim"), minio.StatObjectOptions{})
			if errStat == nil {
				return []byte(codex.PendingRefreshReceipt), nil
			}
			if minio.ToErrorResponse(errStat).StatusCode == http.StatusNotFound {
				return nil, nil
			}
			return nil, errStat
		}
		return nil, errRead
	}
	return data, errClose
}

func (s *ObjectTokenStore) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	if s == nil {
		return fmt.Errorf("object refresh journal is unavailable")
	}
	if s.cfg.AllowUnconditional {
		return s.localRefreshJournal().RefreshComplete(ctx, key, receipt)
	}
	if s.client == nil {
		return fmt.Errorf("object refresh journal is unavailable")
	}
	s.refreshClaims.Delete(key)
	created, errCreate := s.createRefreshObject(ctx, s.refreshObjectKey(key, "receipt"), receipt)
	if errCreate != nil {
		return errCreate
	}
	if !created {
		return fmt.Errorf("refresh receipt already exists")
	}
	return nil
}

// RefreshRelease deletes a pending claim owned by this store using a single
// unretried HTTP request. Uncertain responses fail closed without retrying so a
// delayed or retried DELETE can never erase a successor claimant's lock.
func (s *ObjectTokenStore) RefreshRelease(ctx context.Context, key string) error {
	if s == nil {
		return fmt.Errorf("object refresh journal is unavailable")
	}
	if s.cfg.AllowUnconditional {
		return s.localRefreshJournal().RefreshRelease(ctx, key)
	}
	if s.client == nil {
		return fmt.Errorf("object refresh journal is unavailable")
	}
	if _, owned := s.refreshClaims.LoadAndDelete(key); !owned {
		return fmt.Errorf("refresh claim is not owned by this store")
	}
	receiptExists, errReceipt := s.headRefreshObject(ctx, s.refreshObjectKey(key, "receipt"))
	if errReceipt != nil {
		return errReceipt
	}
	if receiptExists {
		return fmt.Errorf("refresh receipt already exists")
	}
	return s.deleteRefreshObject(ctx, s.refreshObjectKey(key, "claim"))
}

func (s *ObjectTokenStore) refreshObjectKey(key, kind string) string {
	return path.Join(s.cfg.Prefix, "codex-refresh", key, kind)
}

func newSingleAttemptObjectTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		cloned := base.Clone()
		cloned.DisableKeepAlives = true
		return cloned
	}
	return &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
	}
}

func (s *ObjectTokenStore) singleAttemptObjectRequest(ctx context.Context, method, key string, headers http.Header, data []byte) (*http.Response, error) {
	presignedURL, errPresign := s.client.PresignHeader(ctx, method, s.cfg.Bucket, key, time.Minute, nil, headers)
	if errPresign != nil {
		return nil, fmt.Errorf("sign object store %s: %w", method, errPresign)
	}
	var body io.Reader
	if data != nil {
		body = bytes.NewReader(data)
	}
	req, errRequest := http.NewRequestWithContext(ctx, method, presignedURL.String(), body)
	if errRequest != nil {
		return nil, fmt.Errorf("create object store %s request", method)
	}
	if len(headers) > 0 {
		req.Header = headers
	}
	transport := newSingleAttemptObjectTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client.Do(req)
}

func (s *ObjectTokenStore) createRefreshObject(ctx context.Context, key string, data []byte) (bool, error) {
	headers := http.Header{"If-None-Match": []string{"*"}}
	// The bundled minio PutObjectOptions quotes "*" as an ETag; use signed
	// headers to send the actual HTTP wildcard, not the literal ETag "*".
	resp, errDo := s.singleAttemptObjectRequest(ctx, http.MethodPut, key, headers, data)
	if errDo != nil {
		return false, fmt.Errorf("conditional refresh journal write outcome unknown")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warnf("close refresh journal response: %v", errClose)
		}
	}()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("conditional refresh journal write returned HTTP %d", resp.StatusCode)
	}
	return true, nil
}

func (s *ObjectTokenStore) headRefreshObject(ctx context.Context, key string) (bool, error) {
	resp, errDo := s.singleAttemptObjectRequest(ctx, http.MethodHead, key, nil, nil)
	if errDo != nil {
		return false, fmt.Errorf("refresh journal receipt check outcome unknown")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warnf("close refresh journal head response: %v", errClose)
		}
	}()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	return false, fmt.Errorf("refresh journal receipt check returned HTTP %d", resp.StatusCode)
}

func (s *ObjectTokenStore) deleteRefreshObject(ctx context.Context, key string) error {
	resp, errDo := s.singleAttemptObjectRequest(ctx, http.MethodDelete, key, nil, nil)
	if errDo != nil {
		return fmt.Errorf("refresh journal claim delete outcome unknown")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warnf("close refresh journal delete response: %v", errClose)
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("refresh journal claim delete returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *ObjectTokenStore) ensureRefreshConditionalCreate(ctx context.Context) error {
	s.refreshProbeMu.Lock()
	defer s.refreshProbeMu.Unlock()
	if s.refreshProbeReady {
		return nil
	}
	// Cache only positive evidence. A temporary storage outage must not
	// permanently reject new authorizations after the backend recovers.
	if errProbe := s.probeRefreshConditionalCreate(ctx); errProbe != nil {
		return errProbe
	}
	s.refreshProbeReady = true
	return nil
}

func (s *ObjectTokenStore) probeRefreshConditionalCreate(ctx context.Context) error {
	nonce := make([]byte, 32)
	if _, errRand := rand.Read(nonce); errRand != nil {
		return errRand
	}
	key := s.refreshObjectKey(fmt.Sprintf("probe-%x", nonce), "claim")
	first, errFirst := s.createRefreshObject(ctx, key, []byte("probe"))
	if errFirst != nil {
		return fmt.Errorf("refresh journal conditional-create probe failed: %w (for single-instance deployments on S3 backends without conditional PUT support, set OBJECTSTORE_ALLOW_UNCONDITIONAL=true)", errFirst)
	}
	if !first {
		return fmt.Errorf("refresh journal conditional-create probe rejected with precondition failed")
	}
	defer func() {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCleanup()
		if errRemove := s.client.RemoveObject(cleanupCtx, s.cfg.Bucket, key, minio.RemoveObjectOptions{}); errRemove != nil {
			log.Warnf("remove refresh journal capability probe: %v", errRemove)
		}
	}()
	second, errSecond := s.createRefreshObject(ctx, key, []byte("probe"))
	if errSecond != nil {
		return errSecond
	}
	if second {
		return fmt.Errorf("object backend does not enforce conditional creation; refresh refused (for single-instance deployments on S3 backends without conditional PUT support, set OBJECTSTORE_ALLOW_UNCONDITIONAL=true)")
	}
	return nil
}
