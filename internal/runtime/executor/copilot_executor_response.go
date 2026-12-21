package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CopilotExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result cliproxyexecutor.Response, err error) {
	prepared, err := e.prepare(ctx, auth, req, opts, false, false)
	if err != nil {
		return result, err
	}
	if reply := prepared.cachedToolReply; reply != nil {
		result = reply.Response
		result.Headers, result.Payload = result.Headers.Clone(), bytes.Clone(result.Payload)
		return result, nil
	}
	upstreamComplete := false
	if finish := prepared.finishToolRetry; finish != nil {
		defer func() {
			if err != nil {
				_ = finish(nil, upstreamComplete)
				return
			}
			saved := result
			saved.Headers, saved.Payload = saved.Headers.Clone(), bytes.Clone(saved.Payload)
			if errFinish := finish(&helps.CopilotToolReply{Response: saved}, true); errFinish != nil {
				result, err = cliproxyexecutor.Response{}, errFinish
			}
		}()
	}
	prepared, resp, reporter, err := e.openCopilotResponse(ctx, auth, req, opts, prepared, false)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	defer reporter.TrackFailure(ctx, &err)
	defer closeCopilotResponse(resp.Body)
	const maxResponse = 64 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	bodyTruncated := len(body) > maxResponse
	logBody := body
	if bodyTruncated {
		logBody = body[:maxResponse]
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, prepared.auto.Redact(logBody))
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	if bodyTruncated || !ojson.ValidBytes(body) {
		errInvalid := statusErr{code: http.StatusBadGateway, msg: "copilot: invalid upstream JSON response"}
		helps.RecordAPIResponseError(ctx, e.cfg, errInvalid)
		return cliproxyexecutor.Response{}, errInvalid
	}
	if failure := copilotResponseError(body); failure != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, failure)
		return cliproxyexecutor.Response{}, failure
	}
	upstreamComplete = true
	if prepared.route.Format == sdktranslator.FormatOpenAIDecisions {
		// Copilot reports the underlying chat model. Attribute usage to the selected Decisions model.
		reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
		return cliproxyexecutor.Response{Payload: body, Headers: resp.Header.Clone()}, nil
	}
	format := cliproxyexecutor.ResponseFormatOrSource(opts)
	if prepared.rebuildsFunctionItemIDs(format) {
		var functionIDs helps.CopilotFunctionItemIDs
		body = functionIDs.Rewrite(body)
	}
	var state any
	translatedBody := body
	if prepared.grok != nil {
		doc := ojson.NewDoc(body)
		if errRestore := prepared.grok.RestoreResponse(doc); errRestore != nil {
			failure := statusErr{code: http.StatusBadGateway, msg: "copilot: " + errRestore.Error()}
			helps.RecordAPIResponseError(ctx, e.cfg, failure)
			return cliproxyexecutor.Response{}, failure
		}
		translatedBody = doc.Bytes()
	}
	if prepared.route.Format == sdktranslator.FormatOpenAI && format != prepared.route.Format {
		prepared.capture.Observe(ojson.ParseBytes(body))
		translatedBody = helps.CopilotVisibleChatReasoning(body, false)
	}
	if prepared.route.Format == sdktranslator.FormatOpenAIResponse && format == sdktranslator.FormatClaude {
		translatedBody = helps.CopilotVisibleResponsesForClaude(translatedBody)
	}
	out := prepared.responseTranslators.TranslateNonStream(ctx, prepared.route.Format, format, req.Model, prepared.original, prepared.body, translatedBody, &state)
	if len(out) == 0 || helps.ApplyPatchTranslationError(state) != nil {
		errTranslate := statusErr{code: http.StatusBadGateway, msg: "copilot: unable to translate upstream response"}
		helps.RecordAPIResponseError(ctx, e.cfg, errTranslate)
		return cliproxyexecutor.Response{}, errTranslate
	}
	if prepared.responsesCapture != nil {
		prepared.responsesCapture.Observe(ojson.ParseBytes(body), ojson.GetBytesNoCopy(out, "content"))
	}
	if prepared.messagesCapture != nil {
		prepared.messagesCapture.Observe(ojson.GetBytesNoCopy(body, "content"))
	}
	if errReplay := prepared.replayLinks.FlushReplay(ctx); errReplay != nil {
		return cliproxyexecutor.Response{}, errReplay
	}
	if format == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	root := ojson.ParseBytes(body)
	var delivery helps.CopilotDelivery
	if prepared.responsesInput.Exists() {
		public := ojson.ParseBytes(out)
		if errObserve := e.auto.ObserveResponse(ctx, &delivery, prepared.auto, prepared.responsesInput, public, public.Get("output")); errObserve != nil {
			return cliproxyexecutor.Response{}, errObserve
		}
	}
	if errObserve := e.auto.ObserveDelivery(ctx, &delivery, prepared.auto, prepared.turn, prepared.route.Format, root); errObserve != nil {
		return cliproxyexecutor.Response{}, errObserve
	}
	if prepared.auto != nil && (format != prepared.route.Format || prepared.grok != nil) {
		if errObserve := e.auto.ObserveDelivery(ctx, &delivery, prepared.auto, prepared.turn, format, ojson.ParseBytes(out)); errObserve != nil {
			return cliproxyexecutor.Response{}, errObserve
		}
	}
	reporter.ObserveResponseModel(body)
	if prepared.route.Format == sdktranslator.FormatClaude {
		reporter.Publish(ctx, helps.ParseClaudeUsage(body))
	} else {
		reporter.Publish(ctx, helps.ParseOpenAIUsage(body))
	}
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header.Clone(), Incomplete: ojson.GetBytesNoCopy(body, "status").String() == "incomplete"}, nil
}

func (e *CopilotExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	prepared, err := e.prepare(ctx, auth, req, opts, true, false)
	if err != nil {
		return nil, err
	}
	if reply := prepared.cachedToolReply; reply != nil {
		return reply.Stream(ctx), nil
	}
	finish := prepared.finishToolRetry
	upstreamComplete := false
	if finish != nil {
		defer func() {
			if finish != nil && err != nil {
				_ = finish(nil, upstreamComplete)
			}
		}()
	}
	prepared, resp, reporter, err := e.openCopilotResponse(ctx, auth, req, opts, prepared, true)
	if err != nil {
		return nil, err
	}
	defer reporter.TrackFailure(ctx, &err)
	streamLogger := helps.BindAPIResponseStreamLogger(ctx, e.cfg)
	out := make(chan cliproxyexecutor.StreamChunk)
	go e.copilotStream(ctx, req, opts, prepared, resp.Body, reporter, streamLogger, out)
	if finish != nil {
		// Tool continuations already buffer the selected upstream phase. Finish
		// capturing its public frames before the first client can disconnect.
		upstreamComplete = true
		reply := &helps.CopilotToolReply{Response: cliproxyexecutor.Response{Headers: resp.Header.Clone()}}
		for chunk := range out {
			if chunk.Err != nil {
				return nil, chunk.Err
			}
			chunk.Payload = bytes.Clone(chunk.Payload)
			reply.Chunks = append(reply.Chunks, chunk)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		errFinish := finish(reply, true)
		finish = nil
		if errFinish != nil {
			return nil, errFinish
		}
		return reply.Stream(ctx), nil
	}
	return &cliproxyexecutor.StreamResult{Headers: resp.Header.Clone(), Chunks: out}, nil
}

func (e *CopilotExecutor) copilotUsageReporter(ctx context.Context, auth *cliproxyauth.Auth, requestedModel string, prepared copilotPreparedRequest) *helps.UsageReporter {
	model := thinking.ParseSuffix(requestedModel).ModelName
	if prepared.auto != nil {
		physical := prepared.route.Info.ID
		if home := usage.HomeSelectionFromContext(ctx); home != nil {
			home.ResultModel = model
			ctx = usage.WithHomeSelection(ctx, *home)
			physical = copilot.ModelPrefix + physical
		}
		model = physical
	}
	return helps.NewExecutorUsageReporter(ctx, e, model, auth)
}

func (e *CopilotExecutor) copilotStream(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, prepared copilotPreparedRequest, body io.ReadCloser, reporter *helps.UsageReporter, streamLogger *helps.APIResponseStreamLogger, out chan<- cliproxyexecutor.StreamChunk) {
	defer close(out)
	defer closeCopilotResponse(body)
	scanner := helps.NewCodexSSEScanner(ctx, body, 16<<20)
	scanner.SetOnLine(func(rawLine []byte) {
		streamLogger.AppendChunk(prepared.auto.Redact(rawLine))
	})
	from, to := prepared.route.Format, cliproxyexecutor.ResponseFormatOrSource(opts)
	nativeSSE := from == to && from != sdktranslator.FormatOpenAI
	var functionIDs helps.CopilotFunctionItemIDs
	rebuildIDs := prepared.rebuildsFunctionItemIDs(to)
	var state any
	var usage helps.StreamUsageBuffer
	usage.SetRequestPayload(prepared.body)
	inputTokens := helps.NewClaudeInputTokenState(opts.SourceFormat, from, to, prepared.original)
	translationOriginal := prepared.original
	if from == sdktranslator.FormatOpenAI && to == sdktranslator.FormatClaude && ojson.GetBytesNoCopy(translationOriginal, "stream").Type != ojson.True {
		// ExecuteStream determines the response mode even if the caller reused a non-streaming body.
		// Set the hint only on the response translator's view of the request.
		doc := ojson.NewDoc(translationOriginal)
		_ = doc.Set("stream", true)
		translationOriginal = doc.Bytes()
	}
	var publicOutput helps.CopilotResponsesOutput
	// Keep streaming text live. Hold tool frames when the client needs private
	// replay captured at the end of the upstream tool batch, and hold Responses
	// terminals and subsequent chunks until continuation bindings are published.
	holdTools := prepared.replayLinks.HasSharedReplay() && (prepared.capture != nil ||
		prepared.responsesCapture != nil || prepared.messagesCapture != nil || prepared.grok != nil)
	delivery := helps.CopilotDelivery{HoldBindings: holdTools}
	var held []cliproxyexecutor.StreamChunk
	var heldBytes int
	var holdTerminal bool
	forward := func(chunk cliproxyexecutor.StreamChunk) bool {
		select {
		case <-ctx.Done():
			return false
		case out <- chunk:
			return true
		}
	}
	fail := func(err error) {
		streamLogger.RecordError(err)
		usage.PublishFailure(ctx, reporter, err)
		forward(cliproxyexecutor.StreamChunk{Err: err})
	}
	emit := func(chunk cliproxyexecutor.StreamChunk) bool {
		if prepared.auto != nil {
			var errPublish error
			helps.IterateStreamLines(chunk.Payload, func(line []byte) {
				if errPublish != nil {
					return
				}
				data := helps.ExtractStreamJSONPayload(line)
				if len(data) == 0 {
					return
				}
				event := ojson.ParseBytes(data)
				if delivery.HoldBindings {
					switch event.Get("type").String() {
					case "response.completed", "response.incomplete":
						holdTerminal = true
					}
				}
				if prepared.responsesInput.Exists() {
					output := publicOutput.Observe(event)
					switch event.Get("type").String() {
					case "response.completed", "response.incomplete":
						errPublish = e.auto.ObserveResponse(ctx, &delivery, prepared.auto, prepared.responsesInput, event.Get("response"), output)
					}
				}
				if errPublish == nil && (from != to || prepared.grok != nil) {
					errPublish = e.auto.ObserveDelivery(ctx, &delivery, prepared.auto, prepared.turn, to, event)
				}
			})
			if errPublish != nil {
				fail(errPublish)
				return false
			}
		}
		if holdTerminal || holdTools && delivery.ToolCalls {
			heldBytes += len(chunk.Payload) + 64
			if heldBytes > 64<<20 {
				fail(statusErr{code: http.StatusBadGateway, msg: "copilot: stream exceeds replay buffer limit"})
				return false
			}
			chunk.Payload = bytes.Clone(chunk.Payload)
			held = append(held, chunk)
			return true
		}
		return forward(chunk)
	}
	var signedBlocks *helps.ClaudeContentStream
	if prepared.messagesCapture != nil {
		signedBlocks = &helps.ClaudeContentStream{}
	}
	var visibleClaude *helps.ClaudeContentStream
	if prepared.responsesCapture != nil && to == sdktranslator.FormatClaude {
		visibleClaude = &helps.ClaudeContentStream{}
	}
	var terminal, terminalDelivered, chatFinished bool
	defer func() {
		if errCtx := ctx.Err(); errCtx != nil && !terminalDelivered {
			if model := usage.ResponseModel(); model != "" {
				reporter.SetUpstreamModel(model)
			}
			if !usage.PublishFailure(ctx, reporter, errCtx) {
				reporter.PublishFailure(ctx, errCtx)
			}
		}
	}()
	for scanner.Scan() {
		line := scanner.Bytes()
		data, dataLine := bytes.CutPrefix(line, []byte("data:"))
		if !dataLine {
			continue
		}
		data = bytes.TrimSpace(data)
		if len(data) == 0 {
			continue
		}
		done := bytes.Equal(data, []byte("[DONE]"))
		if !done && !ojson.ValidBytes(data) {
			fail(statusErr{code: http.StatusBadGateway, msg: "copilot: invalid SSE data"})
			return
		}
		if !done {
			if errEvent := copilotResponseError(data); errEvent != nil {
				fail(errEvent)
				return
			}
			if rebuildIDs {
				data = functionIDs.Rewrite(data)
			}
		}
		typ := ojson.GetBytesNoCopy(data, "type").String()
		switch from {
		case sdktranslator.FormatOpenAI:
			usage.ObserveOpenAIStream(line)
			chatFinished = chatFinished || ojson.GetBytesNoCopy(data, "choices.0.finish_reason").String() != ""
			terminal = done
		case sdktranslator.FormatClaude:
			usage.ObserveClaudeStream(line)
			terminal = typ == "message_stop"
		case sdktranslator.FormatOpenAIResponse:
			usage.ObserveResponsesStream(data)
			terminal = typ == "response.completed" || typ == "response.incomplete"
		}
		events := [][]byte{data}
		grokEvent := prepared.grok != nil && !done
		if grokEvent {
			var errRestore error
			events, errRestore = prepared.grok.RestoreStream(data)
			if errRestore != nil {
				fail(statusErr{code: http.StatusBadGateway, msg: "copilot: " + errRestore.Error()})
				return
			}
		} else if from == sdktranslator.FormatOpenAI && to != from && !done {
			prepared.capture.Observe(ojson.ParseBytes(data))
			events[0] = helps.CopilotVisibleChatReasoning(data, true)
		}
		frames := events[:0]
		for _, event := range events {
			var frame []byte
			if nativeSSE {
				eventType := ojson.GetBytesNoCopy(event, "type").String()
				if eventType == "" {
					continue
				}
				frame = common.SSEEventData(eventType, event)
			} else if from != to || !done {
				if from == sdktranslator.FormatOpenAIResponse && to == sdktranslator.FormatClaude {
					event = helps.CopilotVisibleResponsesForClaude(event)
					if event == nil {
						continue
					}
				}
				if grokEvent || !bytes.Equal(event, data) {
					frame = append([]byte("data: "), event...)
				} else {
					frame = bytes.Clone(line)
				}
			} else {
				continue
			}
			frames = append(frames, frame)
		}
		if len(frames) == 0 && !done {
			continue
		}
		var chunks [][]byte
		for _, frame := range frames {
			translated := prepared.responseTranslators.TranslateStream(ctx, from, to, req.Model, translationOriginal, prepared.body, frame, &state)
			if helps.ApplyPatchTranslationError(state) != nil {
				fail(statusErr{code: http.StatusBadGateway, msg: "copilot: unable to translate upstream tool call"})
				return
			}
			if !nativeSSE {
				translated = inputTokens.FinalizeTranslatedUsage(ctx, to, translated, &state)
			}
			chunks = append(chunks, translated...)
		}
		if !done {
			event := ojson.ParseBytes(data)
			if prepared.responsesCapture != nil {
				var content ojson.Result
				if visibleClaude != nil {
					for _, chunk := range chunks {
						visibleClaude.ObserveSSE(chunk)
					}
					if terminal {
						if raw, ok := visibleClaude.Content(); ok {
							content = ojson.ParseBytes(raw)
						}
					}
				}
				prepared.responsesCapture.Observe(event, content)
			}
			if signedBlocks != nil {
				signedBlocks.ObserveEvent(event)
				if terminal {
					if content, complete := signedBlocks.Content(); complete {
						prepared.messagesCapture.Observe(ojson.ParseBytes(content))
					}
				}
			}
			if errReplay := prepared.replayLinks.FlushReplay(ctx); errReplay != nil {
				fail(errReplay)
				return
			}
			if errObserve := e.auto.ObserveDelivery(ctx, &delivery, prepared.auto, prepared.turn, from, event); errObserve != nil {
				fail(errObserve)
				return
			}
		}
		for _, chunk := range chunks {
			if len(chunk) > 0 && !bytes.Equal(bytes.TrimSpace(chunk), []byte("[DONE]")) && !emit(cliproxyexecutor.StreamChunk{Payload: chunk}) {
				return
			}
		}
		if terminal {
			break
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		fail(errScan)
		return
	}
	if !terminal && ctx.Err() == nil && from == sdktranslator.FormatOpenAI && chatFinished {
		if to != from {
			for _, chunk := range prepared.responseTranslators.TranslateStream(ctx, from, to, req.Model, translationOriginal, prepared.body, []byte("data: [DONE]"), &state) {
				if len(chunk) != 0 && !emit(cliproxyexecutor.StreamChunk{Payload: chunk}) {
					return
				}
			}
		}
		terminal = true
	}
	if !terminal {
		if ctx.Err() == nil {
			fail(statusErr{code: http.StatusBadGateway, msg: "copilot: upstream stream ended before a terminal event"})
		}
		return
	}
	if errPublish := delivery.Publish(ctx, prepared.auto); errPublish != nil {
		fail(errPublish)
		return
	}
	for _, chunk := range held {
		if !forward(chunk) {
			return
		}
	}
	terminalDelivered = true
	if model := usage.ResponseModel(); model != "" {
		reporter.SetUpstreamModel(model)
	}
	if !usage.Publish(ctx, reporter) {
		reporter.EnsurePublished(ctx)
	}
}

func copilotResponseError(body []byte) error {
	root := ojson.ParseBytes(body)
	var code string
	failure := root.Get("error")
	if !failure.Exists() || failure.Type == ojson.Null {
		failure = root.Get("response.error")
	}
	typ := root.Get("type").String()
	if (!failure.Exists() || failure.Type == ojson.Null) && typ != "error" && typ != "response.failed" && root.Get("status").String() != "failed" {
		return nil
	}
	code = failure.Get("code").String()
	if code == "" {
		code = root.Get("code").String()
	}
	if code == "rate_limit_exceeded" || failure.Get("type").String() == "rate_limit_error" {
		return statusErr{code: http.StatusTooManyRequests, msg: "copilot: upstream rate limit"}
	}
	return statusErr{code: http.StatusBadGateway, msg: "copilot: upstream reported a generation error"}
}
