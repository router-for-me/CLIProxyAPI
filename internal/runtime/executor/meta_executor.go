package executor

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var (
	_ cliproxyauth.ProviderExecutor    = (*MetaExecutor)(nil)
	_ cliproxyauth.RequestAuthPreparer = (*MetaExecutor)(nil)
)

// Captured from Muse Code 1.4.14-R7309.1 (build dec7d7497fecdad135ec5835a8161dbc92e55b58)
// on linux-x86_64. Header parity alone does not satisfy subscription-key
// attestation for tool-bearing requests; see helps.EnsureMetaMuseToolNamespace.
const (
	metaClientVersion = "1.4.14"
	metaClientBuild   = "dec7d7497fecdad135ec5835a8161dbc92e55b58"
	metaClientSurface = "tbh:exec"
)

func metaUserAgent() string {
	goos := runtime.GOOS
	if goos == "darwin" {
		goos = "macos"
	}
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	return fmt.Sprintf("muse-build/%s (non-interactive; %s-%s; build %s)", metaClientVersion, goos, arch, metaClientBuild)
}

// MetaExecutor implements the cliproxyauth.ProviderExecutor for Meta Muse models (api.meta.ai).
type MetaExecutor struct {
	cfg *config.Config
}

// NewMetaExecutor constructs a new Meta executor.
func NewMetaExecutor(cfg *config.Config) *MetaExecutor {
	return &MetaExecutor{cfg: cfg}
}

// Identifier returns the provider identifier "meta".
func (e *MetaExecutor) Identifier() string {
	return "meta"
}

// PrepareRequest injects Meta credentials into the outgoing HTTP request.
func (e *MetaExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	_, token := metaCreds(auth)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Del("Authorization")
	}
	applyMetaClientIdentity(req)

	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Meta credentials into the request and executes it.
func (e *MetaExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("meta executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	enriched, err := e.ensureAuth(ctx, auth)
	if err != nil {
		return nil, err
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, enriched); err != nil {
		return nil, err
	}
	_, token := metaCreds(enriched)
	httpClient := helps.NewMetaHTTPClient(ctx, e.cfg, enriched, token, helps.MetaTransportLaneRelay, 0)
	resp, errDo := httpClient.Do(httpReq)
	if errDo == nil && resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		helps.CloseMetaAuthIdleTransports(enriched, token)
	}
	return resp, errDo
}

// Refresh mints an API key from a DCA token if needed.
func (e *MetaExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	log.Debugf("meta executor: refresh called")
	if refreshed, handled, err := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		return refreshed, err
	}
	if auth == nil {
		return nil, statusErr{code: http.StatusInternalServerError, msg: "meta executor: auth is nil"}
	}

	dcaToken := extractDCAToken(auth)
	if dcaToken == "" {
		if _, token := metaCreds(auth); token != "" {
			return auth, nil
		}
		return nil, statusErr{
			code: http.StatusUnauthorized,
			msg:  "meta executor: missing API key or DCA token",
		}
	}

	return sdkauth.RefreshMeta(ctx, e.cfg, auth, dcaToken, nil)
}

// ShouldPrepareRequestAuth reports true when a Meta auth has a DCA token but no usable API key.
func (e *MetaExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil || cliproxyauth.IsConfigAPIKeyAuth(auth) || cliproxyauth.IsExplicitAPIKeyAuth(auth) {
		return false
	}
	_, token := metaCreds(auth)
	return token == "" && extractDCAToken(auth) != ""
}

// PrepareRequestAuth exchanges the DCA token for an API key before request execution,
// allowing the conductor to atomically install and persist the credential in the manager.
func (e *MetaExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil || !e.ShouldPrepareRequestAuth(auth) {
		return auth, nil
	}
	return e.Refresh(ctx, auth)
}

func (e *MetaExecutor) ensureAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{
			code: http.StatusUnauthorized,
			msg:  "meta executor: missing auth",
		}
	}

	_, token := metaCreds(auth)
	if token == "" {
		if dcaToken := extractDCAToken(auth); dcaToken != "" {
			refreshed, err := e.Refresh(ctx, auth)
			if err != nil {
				return nil, err
			}
			auth = refreshed
			_, token = metaCreds(auth)
		}
	}

	if token == "" {
		if cliproxyauth.IsConfigAPIKeyAuth(auth) {
			return nil, statusErr{
				code: http.StatusUnauthorized,
				msg:  "meta executor: meta-api-key requires a valid API key (DCA tokens require OAuth storage)",
			}
		}
		if cliproxyauth.IsExplicitAPIKeyAuth(auth) {
			return nil, statusErr{
				code: http.StatusUnauthorized,
				msg:  "meta executor: api-key credential requires a valid API key (DCA tokens require OAuth storage)",
			}
		}
		return nil, statusErr{
			code: http.StatusUnauthorized,
			msg:  "meta executor: missing API key or access token",
		}
	}

	return e.enrichAuth(auth), nil
}

func (e *MetaExecutor) enrichAuth(auth *cliproxyauth.Auth) *cliproxyauth.Auth {
	baseURL, token := metaCreds(auth)
	var cloned *cliproxyauth.Auth
	if auth != nil {
		cloned = auth.Clone()
	} else {
		cloned = &cliproxyauth.Auth{
			Provider: "meta",
		}
	}
	if cloned.Attributes == nil {
		cloned.Attributes = make(map[string]string)
	}
	if strings.TrimSpace(cloned.Attributes["base_url"]) == "" {
		cloned.Attributes["base_url"] = baseURL
	}
	if strings.TrimSpace(cloned.Attributes["api_key"]) == "" {
		cloned.Attributes["api_key"] = token
	}
	if _, hasHeader := cloned.Attributes["header:User-Agent"]; !hasHeader {
		cloned.Attributes["header:User-Agent"] = metaUserAgent()
	}
	return cloned
}

func extractDCAToken(a *cliproxyauth.Auth) string { return sdkauth.MetaDCAToken(a) }

func metaCreds(a *cliproxyauth.Auth) (baseURL, token string) { return sdkauth.MetaCredentials(a) }

func parseMetaRetryAfter(statusCode int, errorBody []byte, now time.Time) *time.Duration {
	if (statusCode != http.StatusTooManyRequests && statusCode != http.StatusNotFound) || len(errorBody) == 0 {
		return nil
	}
	if resetsAt := ojson.GetBytesNoCopy(errorBody, "error.resets_at").Int(); resetsAt > 0 {
		resetAtTime := time.Unix(resetsAt, 0)
		if resetAtTime.After(now) {
			retryAfter := resetAtTime.Sub(now)
			return &retryAfter
		}
	}
	return nil
}

type metaRateLimitError struct {
	statusErr
	credentialScoped bool
}

func (e metaRateLimitError) Unwrap() error {
	return e.statusErr
}

func (e metaRateLimitError) IsCredentialScoped() bool {
	return e.credentialScoped
}

func isMetaSubscriptionQuota(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests || len(body) == 0 {
		return false
	}
	msg := strings.ToLower(ojson.GetBytesNoCopy(body, "error.message").String())
	code := strings.ToLower(ojson.GetBytesNoCopy(body, "error.code").String())
	if strings.Contains(msg, "subscription quota") || strings.Contains(msg, "quota exhausted") {
		return true
	}
	if (code == "rate_limit_exceeded" || strings.Contains(code, "quota")) && ojson.GetBytesNoCopy(body, "error.resets_at").Exists() {
		return true
	}
	return false
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *MetaExecutor) SupportsApplyPatch() bool { return e != nil }
