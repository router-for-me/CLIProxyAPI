package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// Earlier phases may already have issued tools that the client executed.
// A duplicate tool call or terminal repair failure must stop this request.
type copilotPhaseError struct{ statusErr }

func (copilotPhaseError) IsRequestStop() bool { return true }

func failedCopilotRepair(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	code := http.StatusBadGateway
	var status x.StatusError
	if errors.As(err, &status) {
		code = status.StatusCode()
	}
	return copilotPhaseError{statusErr{code: code, msg: "copilot: Fusion repair failed"}}
}

func (e *CopilotExecutor) ContinuationAuth(req x.Request, opts x.Options) string {
	tier := copilot.ModelTier(thinking.ParseSuffix(req.Model).ModelName)
	if tier == "" {
		return ""
	}
	session := cliproxyauth.ExplicitRequestSessionID(opts.Headers, req.Payload, opts.Metadata)
	return e.auto.ContinuationOwner(tier, session, req, opts)
}

// Buffer speculative answers and tool continuations before committing any
// output. All other selected phases can use the native live response body.
func (e *CopilotExecutor) sendFusionPhase(ctx context.Context, auth *cliproxyauth.Auth, opts x.Options, prepared *copilotPreparedRequest, reporter *helps.UsageReporter, stream, speculative bool) (*http.Response, helps.FusionOutput, error) {
	resp, err := e.send(ctx, auth, opts, prepared, reporter)
	continuation := prepared.auto.HasAnsweredTools()
	if err != nil || (!speculative && !continuation) {
		return resp, helps.FusionOutput{}, err
	}
	defer closeCopilotResponse(resp.Body)
	check := func(data []byte) error {
		if continuation && prepared.auto.RepeatsAnsweredTool(prepared.route.Format, ojson.ParseBytes(data)) {
			return copilotPhaseError{statusErr{code: http.StatusBadGateway, msg: "copilot: Fusion upstream repeated an answered tool call"}}
		}
		return copilotResponseError(data)
	}
	output, err := helps.ReadFusionOutput(ctx, resp.Body, prepared.route.Format, stream, check)
	if err != nil {
		return nil, helps.FusionOutput{}, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(output.Body))
	return resp, output, nil
}

// Both entry points commit the selected wire response through the same public
// translation and replay machinery. Nothing from a speculative review enters it.
func (e *CopilotExecutor) openCopilotResponse(ctx context.Context, auth *cliproxyauth.Auth, req x.Request, opts x.Options, prepared copilotPreparedRequest, stream bool) (copilotPreparedRequest, *http.Response, *helps.UsageReporter, error) {
	reporter := e.copilotUsageReporter(ctx, auth, req.Model, prepared)
	isDraft := prepared.auto.Step().Role == "draft"
	resp, draft, err := e.sendFusionPhase(ctx, auth, opts, &prepared, reporter, stream, isDraft)
	if !isDraft {
		if err != nil {
			reporter.PublishFailure(ctx, err)
			if prepared.auto.Step().Role == "repair" {
				err = failedCopilotRepair(ctx, err)
			}
		}
		return prepared, resp, reporter, err
	}
	plan := prepared.auto
	if err != nil {
		reporter.PublishFailure(ctx, err)
	}
	if ctx.Err() != nil {
		return prepared, nil, nil, ctx.Err()
	}
	pattern := plan.Pattern()
	if err != nil {
		var stopped copilotPhaseError
		if errors.As(err, &stopped) {
			return prepared, nil, nil, err
		}
		var status x.StatusError
		if errors.As(err, &status) {
			switch status.StatusCode() {
			case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
				return prepared, nil, nil, err
			}
		}
		if pattern != "cascade" {
			return prepared, nil, nil, err
		}
	}
	if draft.Tools && err == nil {
		// Capture native history before projecting the tool batch for the client.
		// Responses also needs the public projection to identify the next request.
		var original helps.CopilotResponsesOutput
		var draftBlocks *helps.ClaudeContentStream
		if prepared.capture != nil {
			prepared.capture.DraftTools = true
		}
		if prepared.messagesCapture != nil {
			prepared.messagesCapture.DraftTools = true
			if stream {
				draftBlocks = &helps.ClaudeContentStream{}
			}
		}
		public := draft.ToolBody(prepared.route.Format, stream, func(event ojson.Result) {
			switch {
			case prepared.responsesCapture != nil:
				if output := original.Observe(event); output.Exists() {
					prepared.responsesCapture.DraftOutput = output
				}
			case draftBlocks != nil:
				draftBlocks.ObserveEvent(event)
			case prepared.messagesCapture != nil:
				prepared.messagesCapture.Observe(event.Get("content"))
			case prepared.capture != nil:
				prepared.capture.Observe(event)
			}
		})
		if draftBlocks != nil {
			if content, ok := draftBlocks.Content(); ok {
				prepared.messagesCapture.Observe(ojson.ParseBytes(content))
			}
		}
		// Observing the filtered response again would mark the original as ambiguous.
		prepared.capture, prepared.messagesCapture = nil, nil
		resp.Body = io.NopCloser(bytes.NewReader(public))
		return prepared, resp, reporter, nil
	}
	// Review the same expanded public input the draft received, even if an
	// unrelated response has since displaced the replay cache entry.
	review, draftMessages := plan.NewFusionReview(prepared.fusionInput, opts.SourceFormat, draft.Text)
	var verdict, failure string
	if err != nil {
		failure = "primary_call_failed"
	} else {
		verdict, err = e.reviewFusion(ctx, auth, req, opts, plan, review)
		if err != nil {
			failure = "judge_call_failed"
		}
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return prepared, nil, nil, errCtx
	}
	handoff, errHandoff := review.Handoff(pattern, verdict, failure)
	if errHandoff != nil {
		return prepared, nil, nil, errHandoff
	}
	if handoff == "" {
		return prepared, resp, reporter, nil
	}
	handoff = "<current_datetime>" + e.now().Format("2006-01-02T15:04:05.000-07:00") + "</current_datetime>\n\n" + handoff
	final := plan.NextPhase(2, handoff, draftMessages)
	next, errPrep := e.prepareRoute(ctx, auth, req, opts, stream, false, copilotAttemptRoute{auto: final, route: final.Route(), credential: copilotAutoCredential(auth)})
	if errPrep != nil {
		if pattern == "critique" && ctx.Err() == nil {
			return prepared, resp, reporter, nil
		}
		return next, nil, nil, failedCopilotRepair(ctx, errPrep)
	}
	finalReporter := e.copilotUsageReporter(ctx, auth, req.Model, next)
	// A failed revision keeps the completed draft, including late stream failures.
	nextResp, _, errFinal := e.sendFusionPhase(ctx, auth, opts, &next, finalReporter, stream, pattern == "critique")
	if errFinal != nil && pattern == "critique" && ctx.Err() == nil {
		finalReporter.PublishFailure(ctx, errFinal)
		log.WithField("reason", "revision_failed").Debug("Copilot Fusion kept the draft")
		return prepared, resp, reporter, nil
	}
	if draft.Body != nil {
		publishCopilotPhase(ctx, prepared.route.Format, stream, draft, reporter)
	}
	if errFinal != nil {
		finalReporter.PublishFailure(ctx, errFinal)
		if pattern == "cascade" {
			errFinal = failedCopilotRepair(ctx, errFinal)
		}
	}
	return next, nextResp, finalReporter, errFinal
}

func (e *CopilotExecutor) reviewFusion(ctx context.Context, auth *cliproxyauth.Auth, req x.Request, opts x.Options, plan *helps.CopilotAutoPlan, review helps.FusionReview) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	payload, err := review.Request(plan.Pattern())
	if err != nil {
		return "", err
	}
	req.Payload = payload
	opts.SourceFormat, opts.ResponseFormat, opts.OriginalRequest = translator.FormatOpenAI, translator.FormatOpenAI, payload
	reviewer := plan.NextPhase(1, "", 0)
	prepared, err := e.prepareRoute(ctx, auth, req, opts, false, false, copilotAttemptRoute{auto: reviewer, route: reviewer.Route(), credential: copilotAutoCredential(auth)})
	if err != nil {
		return "", err
	}
	reporter := e.copilotUsageReporter(ctx, auth, req.Model, prepared)
	res, err := e.send(ctx, auth, opts, &prepared, reporter)
	if err != nil {
		reporter.PublishFailure(ctx, err)
		return "", err
	}
	defer closeCopilotResponse(res.Body)
	output, err := helps.ReadFusionOutput(ctx, res.Body, prepared.route.Format, false, copilotResponseError)
	if err != nil {
		reporter.PublishFailure(ctx, err)
		return "", err
	}
	publishCopilotPhase(ctx, prepared.route.Format, false, output, reporter)
	if output.Tools {
		return "", nil
	}
	return output.Text, nil
}

func publishCopilotPhase(ctx context.Context, format translator.Format, stream bool, output helps.FusionOutput, reporter *helps.UsageReporter) {
	if stream {
		if !output.Usage.Publish(ctx, reporter) {
			reporter.EnsurePublished(ctx)
		}
		return
	}
	reporter.ObserveResponseModel(output.Body)
	if format == translator.FormatClaude {
		reporter.Publish(ctx, helps.ParseClaudeUsage(output.Body))
	} else {
		reporter.Publish(ctx, helps.ParseOpenAIUsage(output.Body))
	}
}
