package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *CodexExecutor) executeDecisions(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	model := thinking.ParseSuffix(req.Model).ModelName
	if !auth.AllowsCodexDecisions(model) {
		return resp, statusErr{code: http.StatusNotFound, msg: "Codex OAuth credential does not support Decisions for this model"}
	}
	token, _ := codexCredsForRequest(ctx, auth, opts.Headers)
	if strings.TrimSpace(token) == "" {
		return resp, statusErr{code: http.StatusUnauthorized, msg: "Codex OAuth credential has no access token"}
	}

	protocol := sdktranslator.FormatOpenAIDecisions.String()
	doc := ojson.NewDoc(req.Payload)
	helps.SetStringIfDifferentDoc(doc, "model", model)
	helps.ApplyPayloadConfigWithRequestForExecutorDoc(e.cfg, e.Identifier(), model, protocol, protocol, "", doc, opts.OriginalRequest, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
	if doc.Get("model").String() != model {
		return resp, statusErr{code: http.StatusBadRequest, msg: "Decisions payload rules cannot change the selected Codex model"}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/decisions", bytes.NewReader(doc.Bytes()))
	if err != nil {
		return resp, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	httpReq.Header.Set("Content-Type", "application/json")

	reporter := helps.NewExecutorUsageReporter(ctx, e, model, auth)
	defer reporter.TrackFailure(ctx, &err)
	client := reporter.TrackHTTPClient(helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0))
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	upstream, err := client.Do(httpReq)
	if err != nil {
		return resp, err
	}
	defer func() {
		if errClose := upstream.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("codex decisions: close response body")
		}
	}()
	body, err := io.ReadAll(upstream.Body)
	if err != nil {
		return resp, err
	}
	if upstream.StatusCode < http.StatusOK || upstream.StatusCode >= http.StatusMultipleChoices {
		status := upstream.StatusCode
		failure := statusErr{code: status, msg: string(body)}
		headers := make(http.Header)
		if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
			failure.retryAfter = parseRetryAfterHeader(upstream.Header, time.Now())
			if failure.retryAfter != nil {
				headers.Set("Retry-After", upstream.Header.Get("Retry-After"))
			}
		}
		return resp, codexDecisionsError{statusErrWithHeaders{statusErr: failure, headers: headers}}
	}
	reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	return cliproxyexecutor.Response{Payload: body, Headers: upstream.Header.Clone()}, nil
}

type codexDecisionsError struct{ statusErrWithHeaders }

func (e codexDecisionsError) SafeResponseHeaders() http.Header { return e.Headers() }

func (e codexDecisionsError) ErrorCode() string {
	switch e.StatusCode() {
	case http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return cliproxyauth.ErrorCodeCodexDecisionsUnavailable
	default:
		return e.statusErr.ErrorCode()
	}
}
