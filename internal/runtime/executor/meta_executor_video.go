package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// createVideo submits a native JSON job, without translating the prompt into a Responses request.
func (e *MetaExecutor) createVideo(ctx context.Context, credential *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (out cliproxyexecutor.Response, err error) {
	if req.Model != registry.MetaVideoModelID {
		return out, statusErr{code: http.StatusBadRequest, msg: "unsupported Meta video model"}
	}
	selected, err := e.ensureAuth(ctx, credential)
	if err != nil {
		return out, err
	}
	reporter := helps.NewExecutorUsageReporter(ctx, e, req.Model, selected)
	defer reporter.TrackFailure(ctx, &err)
	doc := ojson.NewDoc(req.Payload)
	helps.SetStringIfDifferentDoc(doc, "model", req.Model)
	helps.NewPayloadFinalizer(e.cfg, e.Identifier(), req.Model, "meta", "", req.Payload, req, opts, selected).FinalizeDoc(doc)
	if doc.Get("model").String() != registry.MetaVideoModelID {
		return out, statusErr{code: http.StatusBadRequest, msg: "invalid model after Meta video payload rules"}
	}
	payload := doc.Bytes()
	base, token := metaCreds(selected)
	target := strings.TrimRight(base, "/") + "/videos"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return out, err
	}
	applyMetaAPIHeaders(request, selected, token, false, opts.Headers)
	client := reporter.TrackHTTPClient(helps.NewMetaHTTPClient(ctx, e.cfg, selected, token, helps.MetaTransportLaneRelay, 0))
	// A redirect or ambiguous failure must never replay a billable POST.
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(request)
	if err != nil {
		return out, statusErr{code: http.StatusBadGateway, msg: "Meta video submission failed, check job status before retrying", requestScoped: true, requestStop: true}
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("meta video: close response: %v", errClose)
		}
	}()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, statusErr{code: http.StatusBadGateway, msg: "incomplete Meta video response", requestScoped: true, requestStop: true}
	}
	if (resp.StatusCode >= 300 && resp.StatusCode < 400) || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
		return out, statusErr{code: http.StatusBadGateway, msg: "ambiguous Meta video submission result", requestScoped: true, requestStop: true}
	}
	if resp.StatusCode == http.StatusForbidden {
		// A denied submission must not be retried against a different billing account.
		return out, statusErr{code: resp.StatusCode, msg: string(data), requestScoped: true, requestStop: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, wrapMetaUpstreamError(resp.StatusCode, data)
	}
	reporter.EnsurePublished(ctx)
	return cliproxyexecutor.Response{Payload: data, Headers: resp.Header.Clone()}, nil
}
