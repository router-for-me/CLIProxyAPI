package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type responsesWebsocketForwardOptions struct {
	preserveCompletionOutput func() bool
	duplexStream             func() bool
	duplexTerminalErrorChunk func(uint64) bool
	toolCacheTurn            *responsesWebsocketToolCacheTurn
	suppressError            func(*interfaces.ErrorMessage) bool
	onDownstreamCommit       func()
	localInterrupt           *responsesLocalInterrupt
	// websocketOwned reports whether this turn runs on an upstream
	// websocket. While true, no interrupt may claim the local HTTP path.
	websocketOwned func() bool
	// canComplete reports whether the upstream producer supports early
	// delivery acknowledgment after writing response.completed.
	canComplete func() bool
	// clientDisconnected reports whether the downstream WebSocket reader closed.
	clientDisconnected func() bool
}

func (h *OpenAIResponsesAPIHandler) forwardResponsesWebsocket(
	c *gin.Context,
	writer *responsesWebsocketWriter,
	cancel handlers.APIHandlerCancelFunc,
	data <-chan []byte,
	errs <-chan *interfaces.ErrorMessage,
	wsTimelineLog websocketTimelineAppender,
	sessionID string,
	options ...responsesWebsocketForwardOptions,
) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
	var opts responsesWebsocketForwardOptions
	if len(options) > 0 {
		opts = options[0]
	}
	toolCacheTurn := opts.toolCacheTurn
	completed := false
	// turnEnded tracks every terminal outcome (success or failure) for the
	// local-interrupt window; completed stays success-only for stream
	// completion bookkeeping.
	turnEnded := false
	responseStarted := false
	var droppedSeq int64
	completedOutput := []byte("[]")
	completedResponseID := ""
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	pendingToolCallIDs := make(map[string]struct{})
	downstreamSessionKey := ""
	if c != nil && c.Request != nil {
		downstreamSessionKey = websocketDownstreamSessionKey(c.Request)
	}

	markDownstreamCommitted := func() {
		if opts.onDownstreamCommit != nil {
			opts.onDownstreamCommit()
		}
	}
	if opts.localInterrupt != nil {
		websocketOwned := opts.websocketOwned != nil && opts.websocketOwned()
		opts.localInterrupt.begin(websocketOwned)
		if websocketOwned {
			defer opts.localInterrupt.endWebsocketTurn()
		}
		defer func() {
			opts.localInterrupt.end()
			// The reader may have claimed a frame in the gap between the
			// last loop iteration and this return. It already logged the
			// frame as locally handled, so answer it here instead of
			// dropping it; otherwise the client waits for a reply that
			// never comes. Frames claimed while the socket or request is
			// already gone need no answer.
			if c.Request.Context().Err() == nil {
				if claimed := opts.localInterrupt.takeClaimed(); claimed != nil {
					markDownstreamCommitted()
					_, _ = writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
						StatusCode: http.StatusBadRequest,
						Error:      errors.New("no active response to interrupt"),
					})
				}
			}
		}()
	}
	localFrames := opts.localInterrupt.framesChan()

	// handleErr ends the turn on a terminal stream error (non-nil errMsg).
	handleErr := func(errMsg *interfaces.ErrorMessage) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
		// Claude can repeat the refusal explanation in a trailing request fault.
		if completed && clienterror.IsClaudePolicyRefusalError(errMsg.Error) {
			errMsg = sanitizeResponsesStreamErrorMessage(errMsg)
		}
		// An idle upstream teardown ends the socket without being an API error.
		if errMsg == nil || !cliproxyexecutor.IsUpstreamWebsocketIdleClose(errMsg.Error) {
			h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
		}
		if opts.suppressError != nil && opts.suppressError(errMsg) {
			cancel(errMsg.Error)
			return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, nil
		}
		markAPIResponseTimestamp(c)
		if matched, errClose := writer.closeForUpstreamError(errMsg.Error); matched {
			cancel(errMsg.Error)
			if errClose != nil {
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errClose
			}
			return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, websocket.ErrCloseSent
		}

		errorPayload, wrote, errTerminate := writeResponsesWebsocketTerminalError(writer, wsTimelineLog, errMsg, nil)
		if wrote {
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				sessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
		}
		cancel(errMsg.Error)
		return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errTerminate
	}

	handleContextDone := func() ([]byte, string, []string, *interfaces.ErrorMessage, error) {
		cause := context.Cause(c.Request.Context())
		if completed && (opts.duplexStream == nil || !opts.duplexStream()) {
			cancel(nil)
		} else if opts.clientDisconnected != nil && opts.clientDisconnected() {
			cancel(context.Canceled)
		} else {
			cancel(cause)
		}
		return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, cause
	}

	var receivedDataChunkSeq uint64
	hasDuplexPairedTerminalError := func() bool {
		if opts.duplexStream == nil || !opts.duplexStream() {
			return false
		}
		if opts.duplexTerminalErrorChunk != nil {
			return opts.duplexTerminalErrorChunk(receivedDataChunkSeq)
		}
		return true
	}

	// waitForDuplexTerminalError waits for a Codex duplex stream producer to
	// deliver its paired terminal StreamChunk.Err (recording credential cooldown
	// synchronously in the auth conductor before sending on errs) prior to
	// canceling the stream context or closing the downstream socket.
	waitForDuplexTerminalError := func(payloadErrMsg *interfaces.ErrorMessage) (*interfaces.ErrorMessage, bool) {
		if !hasDuplexPairedTerminalError() || errs == nil {
			return payloadErrMsg, false
		}
		var reqDone <-chan struct{}
		if c != nil && c.Request != nil {
			reqDone = c.Request.Context().Done()
		}
		for errs != nil {
			select {
			case <-reqDone:
				return payloadErrMsg, true
			case streamErrMsg, ok := <-errs:
				if !ok {
					errs = nil
					break
				}
				if streamErrMsg != nil {
					return streamErrMsg, false
				}
				return payloadErrMsg, false
			case _, ok := <-data:
				if !ok {
					if pendingErrMsg, hasPending := handlers.PendingStreamError(errs); hasPending && pendingErrMsg != nil {
						return pendingErrMsg, false
					}
					return payloadErrMsg, false
				}
			}
		}
		return payloadErrMsg, false
	}

	for {
		select {
		case interruptPayload := <-localFrames:
			if turnEnded {
				// The frame was claimed before the terminal payload landed, so
				// the reader already told the client it was handled locally.
				// The response is over: reject instead of fabricating an
				// incomplete event, and keep waiting for the turn to drain.
				if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
					StatusCode: http.StatusBadRequest,
					Error:      errors.New("no active response to interrupt"),
				}); errWrite != nil {
					cancel(errWrite)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
				}
				continue
			}
			markDownstreamCommitted()
			return completeResponsesWebsocketLocalInterrupt(writer, wsTimelineLog, cancel, interruptPayload, outputItemsByIndex, outputItemsFallback, pendingToolCallIDs)
		case <-c.Request.Context().Done():
			return handleContextDone()
		case errMsg, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errMsg == nil {
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}
			return handleErr(errMsg)
		case chunk, ok := <-data:
			if !ok {
				duplex := opts.duplexStream != nil && opts.duplexStream()
				if duplex || !completed {
					// The stream producers send a terminal error before they close errs and then
					// data, so it is already buffered here. The select picks between the closed
					// data channel and that error at random; take the error. Otherwise a pinned-auth
					// failure that needs a replay close (1012) ends as a plain disconnect (1006),
					// and a duplex stream loses the error its executor reported.
					if pendingErrMsg, hasPending := handlers.PendingStreamError(errs); hasPending {
						return handleErr(pendingErrMsg)
					}
				}
				if duplex {
					// A duplex stream ends with its socket, not an individual response.
					// The data channel may close before select observes its final error.
					_, errClose := writer.closeWithoutError()
					cancel(nil)
					if errClose != nil {
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errClose
					}
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, websocket.ErrCloseSent
				}
				if !completed {
					if c != nil && c.Request != nil && c.Request.Context().Err() != nil {
						return handleContextDone()
					}
					errMsg := &interfaces.ErrorMessage{
						StatusCode: http.StatusRequestTimeout,
						Error:      fmt.Errorf("stream closed before response.completed"),
					}
					h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
					markAPIResponseTimestamp(c)
					_, errClose := writer.closeWithoutError()
					cancel(errMsg.Error)
					if errClose != nil {
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, errClose
					}
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), errMsg, websocket.ErrCloseSent
				}
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}

			receivedDataChunkSeq++
			// A queued local interrupt belongs to an in-flight HTTP turn:
			// consume it before forwarding more upstream payload. Once the
			// turn ended the frame can only be stale, so reject it.
			if opts.localInterrupt != nil {
				if interruptPayload := opts.localInterrupt.takeClaimed(); interruptPayload != nil {
					if !turnEnded {
						markDownstreamCommitted()
						return completeResponsesWebsocketLocalInterrupt(writer, wsTimelineLog, cancel, interruptPayload, outputItemsByIndex, outputItemsFallback, pendingToolCallIDs)
					}
					// The response is over: reject instead of fabricating an
					// incomplete event, then keep forwarding this chunk.
					markDownstreamCommitted()
					if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, &interfaces.ErrorMessage{
						StatusCode: http.StatusBadRequest,
						Error:      errors.New("no active response to interrupt"),
					}); errWrite != nil {
						cancel(errWrite)
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
					}
				}
			}

			payloads := websocketJSONPayloadsFromChunk(chunk)
			sawCompletionEvent := false
			for i := range payloads {
				eventType := ojson.GetBytesNoCopy(payloads[i], "type").String()
				if eventType == "response.subscription_usage" ||
					(eventType == "response.metadata" && !isCodexResponsesClientRequest(c, h.codexExtraUserAgents()...)) {
					if _, okSeq := responsesValidPayloadSequenceNumber(payloads[i]); okSeq {
						droppedSeq++
					}
					continue
				}
				if eventType == "response.created" {
					droppedSeq = 0
					responseStarted = true
					markDownstreamCommitted()
					completed = false
					turnEnded = false
					if opts.localInterrupt != nil {
						opts.localInterrupt.reactivate()
					}
					outputItemsByIndex = make(map[int64][]byte)
					outputItemsFallback = nil
					pendingToolCallIDs = make(map[string]struct{})
				}
				collectResponsesWebsocketOutputItem(payloads[i], outputItemsByIndex, &outputItemsFallback)
				var payloadDoc *ojson.Doc
				if isResponsesWebsocketCompletionEvent(eventType) && (opts.preserveCompletionOutput == nil || !opts.preserveCompletionOutput()) {
					if restoredOutput, okRestore := restoredResponsesWebsocketCompletionOutput(payloads[i], outputItemsByIndex, outputItemsFallback); okRestore {
						payloadDoc = ojson.NewDoc(payloads[i])
						if errSet := payloadDoc.SetRawBytes("response.output", restoredOutput); errSet != nil {
							payloadDoc = nil
						}
					}
				}
				if droppedSeq > 0 && eventType != "response.incomplete" && eventType != wsEventTypeError && eventType != "response.failed" {
					if adjusted, okShift := shiftedResponsesPayloadSequenceNumber(payloads[i], droppedSeq); okShift {
						if payloadDoc == nil {
							payloadDoc = ojson.NewDoc(payloads[i])
						}
						_ = payloadDoc.Set("sequence_number", adjusted)
					}
				}
				if payloadDoc != nil {
					payloads[i] = payloadDoc.Bytes()
				}
				if toolCacheTurn != nil {
					toolCacheTurn.recordResponse(payloads[i])
				} else {
					recordResponsesWebsocketToolCallsFromPayload(downstreamSessionKey, payloads[i])
				}
				recordPendingToolCallIDsFromPayload(pendingToolCallIDs, payloads[i])
				var payloadErrMsg *interfaces.ErrorMessage
				// In Codex duplex mode the executor owns connection termination:
				// payload errors after response.created are recoverable events;
				// StreamChunk.Err still arrives through errs and closes the socket.
				// Known credential quota/cooldown errors are not recoverable on the
				// same socket and must still consult the replay guard.
				if eventType == wsEventTypeError {
					errMsg := responsesWebsocketErrorMessageFromPayload(payloads[i])
					duplex := opts.duplexStream != nil && opts.duplexStream()
					isDuplexTerminalQuota := errMsg != nil && isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) && hasDuplexPairedTerminalError()
					preserveErrorEvent := responseStarted && duplex && !isDuplexTerminalQuota
					if preserveErrorEvent {
						turnEnded = true
						if errMsg != nil && h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
						}
					} else {
						payloadErrMsg = errMsg
						if h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), payloadErrMsg)
						}
						if opts.suppressError != nil && opts.suppressError(payloadErrMsg) {
							if isResponsesWebsocketQuotaOrCooldownError(payloadErrMsg.Error) {
								var ctxDone bool
								payloadErrMsg, ctxDone = waitForDuplexTerminalError(payloadErrMsg)
								if ctxDone {
									return handleContextDone()
								}
							}
							cancel(payloadErrMsg.Error)
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, nil
						}
					}
				} else if isResponsesWebsocketCompletionEvent(eventType) || eventType == "response.incomplete" {
					// response.incomplete ends the turn too. Codex uses it, with
					// reason "interrupted", to acknowledge response.interrupt. Closing
					// the client socket here would block the follow-up request.
					completed = true
					turnEnded = true
					if isResponsesWebsocketCompletionEvent(eventType) {
						sawCompletionEvent = true
					} else {
						var incompleteDoc *ojson.Doc
						if refusalDoc := ojson.NewDoc(payloads[i]); sanitizeResponsesContentFilterRefusalDoc(refusalDoc) {
							incompleteDoc = refusalDoc
						}
						if droppedSeq > 0 {
							if adjusted, okShift := shiftedResponsesPayloadSequenceNumber(payloads[i], droppedSeq); okShift {
								if incompleteDoc == nil {
									incompleteDoc = ojson.NewDoc(payloads[i])
								}
								_ = incompleteDoc.Set("sequence_number", adjusted)
							}
						}
						if incompleteDoc != nil {
							payloads[i] = incompleteDoc.Bytes()
						}
					}
					completedOutput = responseCompletedOutputFromPayload(payloads[i], outputItemsByIndex, outputItemsFallback)
					completedResponseID = responseCompletedIDFromPayload(payloads[i])
				} else if eventType == "response.failed" {
					// A failed response ends the turn without a completion
					// identity; only its local-interrupt window closes.
					// Known credential quota/cooldown errors are not recoverable on
					// the same socket and must still consult the replay guard and
					// route through terminal error normalization.
					errMsg := responsesWebsocketErrorMessageFromPayload(payloads[i])
					duplex := opts.duplexStream != nil && opts.duplexStream()
					if errMsg != nil && isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) && (!duplex || hasDuplexPairedTerminalError()) {
						payloadErrMsg = errMsg
						if h != nil {
							h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), payloadErrMsg)
						}
						if opts.suppressError != nil && opts.suppressError(payloadErrMsg) {
							var ctxDone bool
							payloadErrMsg, ctxDone = waitForDuplexTerminalError(payloadErrMsg)
							if ctxDone {
								return handleContextDone()
							}
							cancel(payloadErrMsg.Error)
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, nil
						}
					} else {
						turnEnded = true
					}
				}
				markAPIResponseTimestamp(c)
				if payloadErrMsg != nil {
					if isResponsesWebsocketQuotaOrCooldownError(payloadErrMsg.Error) {
						var ctxDone bool
						payloadErrMsg, ctxDone = waitForDuplexTerminalError(payloadErrMsg)
						if ctxDone {
							return handleContextDone()
						}
					}
					if matched, errClose := writer.closeForUpstreamError(payloadErrMsg.Error); matched {
						cancel(payloadErrMsg.Error)
						if errClose != nil {
							return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, errClose
						}
						return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, websocket.ErrCloseSent
					}
					errorPayload, wrote, errTerminate := writeResponsesWebsocketTerminalErrorWithSeqShift(writer, wsTimelineLog, payloadErrMsg, payloads[i], droppedSeq)
					if wrote {
						log.Infof(
							"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
							sessionID,
							websocket.TextMessage,
							websocketPayloadEventType(errorPayload),
							websocketPayloadPreview(errorPayload),
						)
					}
					cancel(payloadErrMsg.Error)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), payloadErrMsg, errTerminate
				}
				if droppedSeq > 0 && (eventType == wsEventTypeError || eventType == "response.failed") {
					if shiftedPayload, okShift := shiftResponsesPayloadSequenceNumberBytes(payloads[i], droppedSeq); okShift {
						payloads[i] = shiftedPayload
					}
				}
				// log.Infof(
				// 	"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				// 	sessionID,
				// 	websocket.TextMessage,
				// 	websocketPayloadEventType(payloads[i]),
				// 	websocketPayloadPreview(payloads[i]),
				// )
				if turnEnded && opts.localInterrupt != nil && opts.localInterrupt.isActive() {
					// Stop claiming local interrupts before the client can see
					// the terminal event; a later frame is then rejected by
					// the reader instead of being answered or dropped here.
					// The isActive guard keeps multi-payload chunks from
					// toggling the state back off after response.created
					// reactivated it.
					opts.localInterrupt.deactivate()
				}
				markDownstreamCommitted()
				if errWrite := writeResponsesWebsocketPayload(writer, wsTimelineLog, payloads[i], time.Now()); errWrite != nil {
					log.Warnf(
						"responses websocket: downstream_out write failed id=%s event=%s error=%v",
						sessionID,
						websocketPayloadEventType(payloads[i]),
						errWrite,
					)
					cancel(errWrite)
					return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
				}
			}
			if sawCompletionEvent && (opts.duplexStream == nil || !opts.duplexStream()) && opts.canComplete != nil && opts.canComplete() {
				if pendingErrMsg, hasPending := handlers.PendingStreamError(errs); hasPending {
					return handleErr(pendingErrMsg)
				}
				cancel(nil)
				return completedOutput, completedResponseID, sortedStringSet(pendingToolCallIDs), nil, nil
			}
		}
	}
}

func completeResponsesWebsocketLocalInterrupt(
	writer *responsesWebsocketWriter,
	wsTimelineLog websocketTimelineAppender,
	cancel handlers.APIHandlerCancelFunc,
	payload []byte,
	outputItemsByIndex map[int64][]byte,
	outputItemsFallback [][]byte,
	pendingToolCallIDs map[string]struct{},
) ([]byte, string, []string, *interfaces.ErrorMessage, error) {
	responseID := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response_id").String()))
	output := responseCompletedOutputFromPayload([]byte(`{"response":{"output":[]}}`), outputItemsByIndex, outputItemsFallback)
	incompleteDoc := ojson.NewDoc([]byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"interrupted"}}}`))
	if errSet := incompleteDoc.Set("response.id", responseID); errSet != nil {
		cancel(errSet)
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errSet
	}
	if errSet := incompleteDoc.SetRawBytes("response.output", output); errSet != nil {
		cancel(errSet)
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errSet
	}
	cancel(context.Canceled)
	if errWrite := writeResponsesWebsocketPayload(writer, wsTimelineLog, incompleteDoc.Bytes(), time.Now()); errWrite != nil {
		return output, responseID, sortedStringSet(pendingToolCallIDs), nil, errWrite
	}
	return output, responseID, sortedStringSet(pendingToolCallIDs), nil, nil
}

func responsesWebsocketErrorStatus(errMsg *interfaces.ErrorMessage) int {
	if errMsg == nil {
		return 0
	}
	if errMsg.StatusCode > 0 {
		return errMsg.StatusCode
	}
	return clienterror.HTTPStatusFromError(errMsg.Error)
}

// shouldExposeResponsesUpstreamError reports whether a terminal upstream error
// must reach the downstream client.
//
// Request-shape failures, permanent auth or TOS-suspension failures, terminal
// 429 quota or model-cooldown failures, and terminal upstream overload failures
// (service_unavailable_error / server_is_overloaded, where credential failover
// has already exhausted all eligible candidates) are exposed so the client can
// surface the final error and honour retry-after instead of reconnecting in a
// loop. Other transient credential and transport failures stay silent so the
// client reconnects with a full context resend.
func shouldExposeResponsesUpstreamError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	if coreauth.IsTerminalAuthError(errMsg.Error) ||
		coreauth.IsExplicitSchedulerRejection(errMsg.Error) ||
		isResponsesWebsocketTOSViolationError(errMsg) {
		return true
	}
	status := responsesWebsocketErrorStatus(errMsg)
	if status == http.StatusTooManyRequests ||
		isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) ||
		isResponsesWebsocketOverloadError(errMsg) {
		return true
	}
	return clienterror.IsRequestFault(status, errMsg.Error)
}

func isResponsesWebsocketTOSViolationError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil || errMsg.Error == nil {
		return false
	}
	if coreauth.IsTOSViolationError(errMsg.Error) {
		return true
	}
	if responsesWebsocketErrorStatus(errMsg) != http.StatusForbidden {
		return false
	}
	type tosViolationMarker interface {
		IsTerminalTOSViolation() bool
	}
	var marker tosViolationMarker
	if errors.As(errMsg.Error, &marker) && marker != nil && marker.IsTerminalTOSViolation() {
		return true
	}
	type errorCoder interface {
		ErrorCode() string
	}
	var ec errorCoder
	if errors.As(errMsg.Error, &ec) && ec != nil && strings.EqualFold(strings.TrimSpace(ec.ErrorCode()), "tos_violation") {
		return true
	}
	body := responsesWebsocketErrorBody(errMsg.Error)
	if body == "" {
		return false
	}
	if matched, _, _ := coreauth.ParseStructuredTOSViolationBody([]byte(body)); matched {
		return true
	}
	if ojson.Valid(body) {
		for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
			if strings.EqualFold(strings.TrimSpace(ojson.Get(body, path).String()), "tos_violation") {
				return true
			}
		}
	}
	return false
}

func responsesWebsocketErrorBody(err error) string {
	if err == nil {
		return ""
	}
	body := strings.TrimSpace(err.Error())
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	return body
}

func isResponsesWebsocketOverloadJSONBody(body string) bool {
	if body == "" || !ojson.Valid(body) {
		return false
	}
	for _, path := range []string{"error.type", "type", "response.error.type", "body.error.type"} {
		if strings.EqualFold(strings.TrimSpace(ojson.Get(body, path).String()), "service_unavailable_error") {
			return true
		}
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		if strings.EqualFold(strings.TrimSpace(ojson.Get(body, path).String()), "server_is_overloaded") {
			return true
		}
	}
	return false
}

const responsesWebsocketCanonicalOverloadMessage = "Our servers are currently overloaded. Please try again later."

const responsesWebsocketCanonicalOverloadBody = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","code":"server_is_overloaded"}}`

func isResponsesWebsocketAllCoolingOverloadError(err error) bool {
	if err == nil || !coreauth.HasTrustedRetryDeadline(err) {
		return false
	}
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil ||
		!strings.EqualFold(strings.TrimSpace(authErr.Code), "auth_unavailable") {
		return false
	}
	for cur := errors.Unwrap(err); cur != nil; cur = errors.Unwrap(cur) {
		if candidate := responsesWebsocketErrorBody(cur); isResponsesWebsocketOverloadJSONBody(candidate) {
			return true
		}
		var innerAuthErr *coreauth.Error
		if errors.As(cur, &innerAuthErr) && innerAuthErr != nil {
			if msg := strings.TrimSpace(innerAuthErr.Message); isResponsesWebsocketOverloadJSONBody(msg) {
				return true
			}
		}
	}
	return false
}

func isResponsesWebsocketOverloadError(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil || errMsg.Error == nil {
		return false
	}
	if isResponsesWebsocketOverloadJSONBody(responsesWebsocketErrorBody(errMsg.Error)) {
		return true
	}
	return isResponsesWebsocketAllCoolingOverloadError(errMsg.Error)
}

func responsesWebsocketOverloadCloseReason(errMsg *interfaces.ErrorMessage, payload []byte) string {
	if errMsg != nil && isResponsesWebsocketAllCoolingOverloadError(errMsg.Error) {
		return responsesWebsocketCanonicalOverloadMessage
	}
	if len(payload) > 0 && ojson.ValidBytes(payload) {
		if msg := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.message").String()); msg != "" {
			return msg
		}
	}
	if errMsg != nil && errMsg.Error != nil {
		body := responsesWebsocketErrorBody(errMsg.Error)
		if body != "" && ojson.Valid(body) {
			for _, path := range []string{"error.message", "response.error.message", "body.error.message", "message"} {
				if msg := strings.TrimSpace(ojson.Get(body, path).String()); msg != "" {
					return msg
				}
			}
		}
	}
	return "server is overloaded"
}

func isResponsesWebsocketQuotaOrCooldownError(err error) bool {
	if err == nil {
		return false
	}
	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mcm modelCooldownMarker
	if errors.As(err, &mcm) && mcm != nil && mcm.IsModelCooldown() {
		return true
	}
	var authErr *coreauth.Error
	if errors.As(err, &authErr) && authErr != nil && strings.EqualFold(strings.TrimSpace(authErr.Code), "model_cooldown") {
		return true
	}
	body := strings.TrimSpace(err.Error())
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var responseBody responseBodyProvider
	if errors.As(err, &responseBody) && responseBody != nil && len(responseBody.ResponseBody()) > 0 {
		body = strings.TrimSpace(string(responseBody.ResponseBody()))
	}
	if body == "" || !ojson.Valid(body) {
		return false
	}
	for _, path := range []string{"error.type", "type", "error_type", "response.error.type", "response.error_type", "body.error.type", "body.error_type"} {
		switch strings.ToLower(strings.TrimSpace(ojson.Get(body, path).String())) {
		case "usage_limit_reached", "model_cooldown":
			return true
		}
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		switch strings.ToLower(strings.TrimSpace(ojson.Get(body, path).String())) {
		case "usage_limit_reached", "model_cooldown", "subscription_sharing_usage_limit_exceeded":
			return true
		}
	}
	return false
}

func isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload []byte) bool {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	for _, path := range []string{"error.code", "code", "response.error.code", "body.error.code"} {
		if strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(payload, path).String()), "subscription_sharing_usage_limit_exceeded") {
			return true
		}
	}
	return false
}

func writeResponsesWebsocketTerminalError(
	writer *responsesWebsocketWriter,
	wsTimelineLog websocketTimelineAppender,
	errMsg *interfaces.ErrorMessage,
	payload []byte,
) ([]byte, bool, error) {
	return writeResponsesWebsocketTerminalErrorWithSeqShift(writer, wsTimelineLog, errMsg, payload, 0)
}

func writeResponsesWebsocketTerminalErrorWithSeqShift(
	writer *responsesWebsocketWriter,
	wsTimelineLog websocketTimelineAppender,
	errMsg *interfaces.ErrorMessage,
	payload []byte,
	droppedSeq int64,
) ([]byte, bool, error) {
	if !shouldExposeResponsesUpstreamError(errMsg) {
		// Keep the upstream reason in the request-log timeline even though the client
		// only observes a closed connection, otherwise silent failures are
		// undiagnosable after the fact.
		if wsTimelineLog != nil && errMsg != nil {
			appendWebsocketTimelineDisconnect(wsTimelineLog, errMsg.Error, time.Now())
		}
		_, errClose := writer.closeWithoutError()
		if errClose != nil {
			return nil, false, errClose
		}
		return nil, false, websocket.ErrCloseSent
	}

	isOverload := isResponsesWebsocketOverloadError(errMsg)
	if len(payload) == 0 {
		var errBuild error
		payload, errBuild = buildResponsesWebsocketErrorPayload(errMsg)
		if errBuild != nil {
			if isOverload {
				_, _ = writer.closeWithCloseFrame(websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, nil))
			} else {
				_, _ = writer.closeWithoutError()
			}
			return nil, false, errBuild
		}
	} else if normalizedPayload, errNorm := normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift(payload, errMsg, droppedSeq); errNorm == nil {
		payload = normalizedPayload
	}

	var wrote bool
	var errClose error
	if isOverload {
		wrote, errClose = writer.closeWithPayloadAndCloseFrame(payload, websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, payload))
	} else {
		wrote, errClose = writer.closeWithPayload(payload)
	}
	if wrote && wsTimelineLog != nil {
		wsTimelineLog.Append("response", payload, time.Now())
	}
	if errClose != nil {
		return payload, wrote, errClose
	}
	return payload, wrote, websocket.ErrCloseSent
}

func shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg *interfaces.ErrorMessage) bool {
	switch responsesWebsocketErrorStatus(errMsg) {
	case http.StatusUnauthorized, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func shouldReleaseResponsesWebsocketPinnedAuth(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return false
	}
	switch responsesWebsocketErrorStatus(errMsg) {
	case http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusTooManyRequests,
		http.StatusRequestTimeout,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
	}
	if errMsg.Error != nil {
		msg := strings.ToLower(errMsg.Error.Error())
		switch {
		case strings.Contains(msg, "stream closed before response.completed"),
			strings.Contains(msg, "previous_response_not_found"),
			strings.Contains(msg, "ws_failed"),
			strings.Contains(msg, "upstream stream closed before first payload"),
			strings.Contains(msg, "empty_stream"):
			return true
		}
	}
	return false
}

func collectResponsesWebsocketOutputItem(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback *[][]byte) {
	var fieldsBuf [3]ojson.Result
	fields := ojson.GetManyBytesNoCopy(fieldsBuf[:0], payload, "type", "item", "output_index")
	if fields[0].String() != "response.output_item.done" {
		return
	}
	item := fields[1]
	if !item.Exists() || !item.IsObject() {
		return
	}
	outputIndex := fields[2]
	if outputIndex.Exists() {
		outputItemsByIndex[outputIndex.Int()] = bytes.Clone([]byte(item.Raw))
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, bytes.Clone([]byte(item.Raw)))
}

func restoredResponsesWebsocketCompletionOutput(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) ([]byte, bool) {
	output := ojson.GetBytesNoCopy(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		return reconcileResponsesWebsocketCompletionToolCalls(output, outputItemsByIndex, outputItemsFallback)
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return nil, false
	}
	return responseCompletedOutputFromPayload(payload, outputItemsByIndex, outputItemsFallback), true
}

func restoreResponsesWebsocketCompletionOutput(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	restoredOutput, okRestore := restoredResponsesWebsocketCompletionOutput(payload, outputItemsByIndex, outputItemsFallback)
	if !okRestore {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if errSet := doc.SetRawBytes("response.output", restoredOutput); errSet != nil {
		return payload
	}
	return doc.Bytes()
}

func reconcileResponsesWebsocketCompletionToolCalls(output ojson.Result, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) ([]byte, bool) {
	collectedToolCalls := make(map[string]json.RawMessage)
	recordCollectedToolCall := func(raw []byte) {
		item := util.ParseGJSONBytesNoCopy(raw)
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		collectedToolCalls[callID] = append(json.RawMessage(nil), raw...)
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})
	for _, index := range indexes {
		recordCollectedToolCall(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		recordCollectedToolCall(item)
	}
	if len(collectedToolCalls) == 0 {
		return nil, false
	}

	items := output.Array()
	reconciled := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		raw := json.RawMessage(item.Raw)
		if isResponsesToolCallType(item.Get("type").String()) {
			callID := strings.TrimSpace(item.Get("call_id").String())
			if collected, ok := collectedToolCalls[callID]; ok && !bytes.Equal(raw, collected) {
				raw = collected
				changed = true
			}
		}
		reconciled = append(reconciled, raw)
	}
	if !changed {
		return nil, false
	}

	marshaledOutput, errMarshal := json.Marshal(reconciled)
	if errMarshal != nil {
		return nil, false
	}
	return marshaledOutput, true
}

func isCompleteResponsesWebsocketToolCall(item ojson.Result) bool {
	if !item.Exists() || !item.IsObject() {
		return false
	}
	callID := item.Get("call_id")
	name := item.Get("name")
	if callID.Type != ojson.String || strings.TrimSpace(callID.String()) == "" || name.Type != ojson.String || strings.TrimSpace(name.String()) == "" {
		return false
	}

	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call":
		arguments := item.Get("arguments")
		return arguments.Exists() && arguments.Type == ojson.String
	case "custom_tool_call":
		input := item.Get("input")
		return input.Exists() && input.Type == ojson.String
	default:
		return false
	}
}

func responseCompletedOutputFromPayload(payload []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	output := ojson.GetBytesNoCopy(payload, "response.output")
	if output.Exists() && output.IsArray() && len(output.Array()) > 0 {
		return bytes.Clone([]byte(output.Raw))
	}
	if len(outputItemsByIndex) == 0 && len(outputItemsFallback) == 0 {
		return []byte("[]")
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for index := range outputItemsByIndex {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})

	items := make([]json.RawMessage, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	appendCollectedItem := func(raw []byte) {
		item := util.ParseGJSONBytesNoCopy(raw)
		if isResponsesToolCallType(item.Get("type").String()) && !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		items = append(items, append(json.RawMessage(nil), raw...))
	}
	for _, index := range indexes {
		appendCollectedItem(outputItemsByIndex[index])
	}
	for _, item := range outputItemsFallback {
		appendCollectedItem(item)
	}

	marshaledOutput, errMarshal := json.Marshal(items)
	if errMarshal != nil {
		return []byte("[]")
	}
	return marshaledOutput
}

func responseCompletedIDFromPayload(payload []byte) string {
	return strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.id").String()))
}

func recordPendingToolCallIDsFromPayload(pending map[string]struct{}, payload []byte) {
	if pending == nil || len(payload) == 0 {
		return
	}
	var fieldsBuf [2]ojson.Result
	fields := ojson.GetManyBytesNoCopy(fieldsBuf[:0], payload, "item", "response.output")
	updatePendingToolCallIDsFromItem(pending, fields[0])
	output := fields[1]
	if output.IsArray() {
		for _, item := range output.Array() {
			updatePendingToolCallIDsFromItem(pending, item)
		}
	}
}

func updatePendingToolCallIDsFromItem(pending map[string]struct{}, item ojson.Result) {
	if pending == nil || !item.Exists() {
		return
	}
	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call", "custom_tool_call":
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		callID := strings.Clone(strings.TrimSpace(item.Get("call_id").String()))
		pending[callID] = struct{}{}
	case "function_call_output", "custom_tool_call_output":
		callID := strings.TrimSpace(item.Get("call_id").String())
		if callID != "" {
			delete(pending, callID)
		}
	}
}

func sortedStringSet(values map[string]struct{}) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func websocketJSONPayloadsFromChunk(chunk []byte) [][]byte {
	payloads := make([][]byte, 0, 2)
	lines := bytes.Split(chunk, []byte("\n"))
	for i := range lines {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || bytes.HasPrefix(line, []byte("event:")) {
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			line = bytes.TrimSpace(line[len("data:"):])
		}
		if len(line) == 0 || bytes.Equal(line, []byte(wsDoneMarker)) {
			continue
		}
		if json.Valid(line) {
			payloads = append(payloads, bytes.Clone(line))
		}
	}

	if len(payloads) > 0 {
		return payloads
	}

	trimmed := bytes.TrimSpace(chunk)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		trimmed = bytes.TrimSpace(trimmed[len("data:"):])
	}
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte(wsDoneMarker)) && json.Valid(trimmed) {
		payloads = append(payloads, bytes.Clone(trimmed))
	}
	return payloads
}

func buildResponsesWebsocketErrorPayload(errMsg *interfaces.ErrorMessage) ([]byte, error) {
	status := http.StatusInternalServerError
	errText := http.StatusText(status)
	if errMsg != nil {
		if code := responsesWebsocketErrorStatus(errMsg); code > 0 {
			status = code
			errText = http.StatusText(status)
		}
		if !coreauth.HasExplicitSchedulerHTTPStatus(errMsg.Error) && isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) && (status <= 0 || status >= http.StatusInternalServerError) {
			status = http.StatusTooManyRequests
			errText = http.StatusText(status)
		}
		if errMsg.Error != nil && strings.TrimSpace(errMsg.Error.Error()) != "" {
			errText = errMsg.Error.Error()
		}
	}

	var errCause error
	if errMsg != nil {
		errCause = errMsg.Error
	}
	body := handlers.BuildErrorResponseBodyWithError(status, errText, errCause)
	if isResponsesWebsocketAllCoolingOverloadError(errCause) {
		// Return a canonical sanitized overload error object rather than copying
		// a raw historical error payload captured from another caller's request.
		body = []byte(responsesWebsocketCanonicalOverloadBody)
	}
	payloadDoc := ojson.NewDoc([]byte(`{}`))
	if errSet := payloadDoc.Set("type", wsEventTypeError); errSet != nil {
		return nil, errSet
	}
	if errSet := payloadDoc.Set("status", status); errSet != nil {
		return nil, errSet
	}

	trustedDeadline := false
	var safeHeaders http.Header
	if errMsg != nil {
		headersDoc := ojson.NewDoc([]byte(`{}`))
		hasHeaders := false
		seenHeaders := make(map[string]struct{})
		trustedDeadline = coreauth.HasTrustedRetryDeadline(errMsg.Error)
		safeHeaders = coreauth.SafeResponseHeaders(errMsg.Error)
		addHeader := func(key, value string, skipTrustedRetryAfter bool) error {
			key = strings.TrimSpace(key)
			value = strings.TrimSpace(value)
			if key == "" || value == "" {
				return nil
			}
			canonical := http.CanonicalHeaderKey(key)
			if skipTrustedRetryAfter && trustedDeadline && isResponsesWebsocketRetryAfterHeader(canonical) {
				return nil
			}
			if _, exists := seenHeaders[canonical]; exists {
				return nil
			}
			headerPath := strings.ReplaceAll(strings.ReplaceAll(key, `\\`, `\\\\`), ".", `\\.`)
			if errSet := headersDoc.Set(headerPath, value); errSet != nil {
				return errSet
			}
			seenHeaders[canonical] = struct{}{}
			hasHeaders = true
			return nil
		}
		for key, values := range safeHeaders {
			if len(values) == 0 {
				continue
			}
			if errSet := addHeader(key, values[0], false); errSet != nil {
				return nil, errSet
			}
		}
		for key, values := range errMsg.Addon {
			if len(values) == 0 {
				continue
			}
			if errSet := addHeader(key, values[0], true); errSet != nil {
				return nil, errSet
			}
		}
		if len(body) > 0 && json.Valid(body) {
			var errHeader error
			for _, path := range []string{"headers", "error.headers", "response.error.headers"} {
				headersNode := ojson.GetBytesNoCopy(body, path)
				if !headersNode.Exists() || !headersNode.IsObject() {
					continue
				}
				headersNode.ForEach(func(key, value ojson.Result) bool {
					name := strings.TrimSpace(key.String())
					if !isResponsesWebsocketRetryAfterHeader(http.CanonicalHeaderKey(name)) {
						return true
					}
					var val string
					switch value.Type {
					case ojson.String:
						val = value.String()
					case ojson.Number, ojson.True, ojson.False:
						val = value.Raw
					default:
						return true
					}
					if errSet := addHeader(name, val, true); errSet != nil {
						errHeader = errSet
						return false
					}
					return true
				})
				if errHeader != nil {
					return nil, errHeader
				}
			}
		}
		if hasHeaders {
			if errSet := payloadDoc.SetRawBytes("headers", headersDoc.Bytes()); errSet != nil {
				return nil, errSet
			}
		}
	}

	isTOS := isResponsesWebsocketTOSViolationError(errMsg)
	hasErrorField := false
	var errObjBytes []byte
	if len(body) > 0 && json.Valid(body) {
		if extracted, ok := extractResponsesWebsocketErrorObject(body); ok {
			errObjBytes = extracted
			if isTOS {
				errObjBytes = []byte(util.RedactCredentialSecrets(string(errObjBytes)))
			}
			if errSet := payloadDoc.SetRawBytes("error", errObjBytes); errSet != nil {
				return nil, errSet
			}
			if trustedDeadline {
				if errReconcile := reconcileResponsesWebsocketErrorRetryAfterDoc(payloadDoc, errObjBytes, safeHeaders); errReconcile != nil {
					return nil, errReconcile
				}
			}
			if errNorm := normalizeResponsesWebsocketErrorCodeDoc(payloadDoc, errObjBytes); errNorm != nil {
				return nil, errNorm
			}
			hasErrorField = true
		}
	}

	if !hasErrorField {
		if errSet := payloadDoc.Set("error.type", "server_error"); errSet != nil {
			return nil, errSet
		}
		if errSet := payloadDoc.Set("error.message", errText); errSet != nil {
			return nil, errSet
		}
	}

	if isTOS {
		if errTOS := applyResponsesWebsocketTOSViolationDoc(payloadDoc, errCause, body, errObjBytes, errText); errTOS != nil {
			return nil, errTOS
		}
	}

	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if errMsg != nil && errors.As(errMsg.Error, &turnErr) && turnErr.EventID != "" {
		if errSet := payloadDoc.Set("error.event_id", turnErr.EventID); errSet != nil {
			return nil, errSet
		}
	}
	return payloadDoc.Bytes(), nil
}

func isResponsesWebsocketRetryAfterHeader(canonical string) bool {
	return canonical == "Retry-After" || canonical == "Retry-After-Ms"
}

func responsesWebsocketTrustedHeaderValue(headers http.Header, canonicalTarget string) string {
	if len(headers) == 0 {
		return ""
	}
	if val := strings.TrimSpace(headers.Get(canonicalTarget)); val != "" {
		return val
	}
	for key, values := range headers {
		if len(values) == 0 || http.CanonicalHeaderKey(strings.TrimSpace(key)) != canonicalTarget {
			continue
		}
		if val := strings.TrimSpace(values[0]); val != "" {
			return val
		}
	}
	return ""
}

// reconcileResponsesWebsocketErrorRetryAfterDoc reconciles nested Retry-After
// and Retry-After-Ms entries inside the copied error.headers object with the
// pool's trusted retry decision so downstream clients (such as Codex CLI) do
// not observe stale single-credential backoff hints after pool reconciliation.
func reconcileResponsesWebsocketErrorRetryAfterDoc(payloadDoc *ojson.Doc, errObjRaw []byte, trusted http.Header) error {
	headersNode := ojson.GetBytesNoCopy(errObjRaw, "headers")
	if !headersNode.Exists() || !headersNode.IsObject() {
		return nil
	}
	var staleKeys []string
	remaining := 0
	headersNode.ForEach(func(key, _ ojson.Result) bool {
		name := key.String()
		if isResponsesWebsocketRetryAfterHeader(http.CanonicalHeaderKey(strings.TrimSpace(name))) {
			staleKeys = append(staleKeys, name)
		} else {
			remaining++
		}
		return true
	})
	if len(staleKeys) == 0 {
		return nil
	}

	retryAfter := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After")
	retryAfterMs := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After-Ms")
	if remaining == 0 && retryAfter == "" && retryAfterMs == "" {
		return payloadDoc.Delete("error.headers")
	}

	for _, name := range staleKeys {
		escaped := strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), ".", `\.`)
		if errDel := payloadDoc.Delete("error.headers." + escaped); errDel != nil {
			return errDel
		}
	}
	if retryAfter != "" {
		if errSet := payloadDoc.Set("error.headers.retry-after", retryAfter); errSet != nil {
			return errSet
		}
	}
	if retryAfterMs != "" {
		if errSet := payloadDoc.Set("error.headers.retry-after-ms", retryAfterMs); errSet != nil {
			return errSet
		}
	}
	return nil
}

func applyResponsesWebsocketTOSViolationDoc(payloadDoc *ojson.Doc, errCause error, rawBody []byte, errObjRaw []byte, fallbackMsg string) error {
	if errSet := payloadDoc.Set("error.code", "tos_violation"); errSet != nil {
		return errSet
	}
	errType := ""
	msg := ""
	existingAppeal := ""
	if len(errObjRaw) > 0 {
		var fieldsBuf [3]ojson.Result
		fields := ojson.GetManyBytesNoCopy(fieldsBuf[:0], errObjRaw, "type", "message", "appeal_url")
		errType = strings.Clone(strings.TrimSpace(fields[0].String()))
		msg = strings.Clone(strings.TrimSpace(fields[1].String()))
		existingAppeal = strings.Clone(strings.TrimSpace(fields[2].String()))
	}
	if errType == "" || errType == "server_error" {
		if errSet := payloadDoc.Set("error.type", "permission_error"); errSet != nil {
			return errSet
		}
	}
	if errSet := payloadDoc.Set("error.retryable", false); errSet != nil {
		return errSet
	}

	appealURL, _ := coreauth.TOSAppealMetadata(errCause)
	if appealURL == "" && len(rawBody) > 0 {
		_, appealURL, _ = coreauth.ParseStructuredTOSViolationBody(rawBody)
	}
	if appealURL == "" && len(errObjRaw) > 0 {
		_, appealURL, _ = coreauth.ParseStructuredTOSViolationBody(errObjRaw)
	}
	if appealURL == "" {
		appealURL = existingAppeal
	}
	appealURL = strings.TrimSpace(util.RedactCredentialSecrets(appealURL))
	if appealURL != "" && appealURL != existingAppeal {
		if errSet := payloadDoc.Set("error.appeal_url", appealURL); errSet != nil {
			return errSet
		}
	}

	if msg == "" {
		msg = strings.TrimSpace(fallbackMsg)
		if msg == "" || ojson.Valid(msg) {
			msg = "account suspended for TOS_VIOLATION"
		}
	}
	msg = strings.TrimSpace(util.RedactCredentialSecrets(msg))
	if appealURL != "" && !strings.Contains(msg, appealURL) {
		msg = msg + " (appeal: " + appealURL + ")"
	}
	if errSet := payloadDoc.Set("error.message", msg); errSet != nil {
		return errSet
	}
	return nil
}

// extractResponsesWebsocketErrorObject extracts an error JSON object from an
// upstream error body, unwrapping response.error envelopes and Google-style
// single-element arrays when needed.
func extractResponsesWebsocketErrorObject(body []byte) ([]byte, bool) {
	errorNode := ojson.GetBytesNoCopy(body, "error")
	if errorNode.Exists() {
		if errorNode.IsObject() {
			return []byte(errorNode.Raw), true
		}
		return nil, false
	}
	respErrorNode := ojson.GetBytesNoCopy(body, "response.error")
	if respErrorNode.Exists() && respErrorNode.IsObject() {
		return []byte(respErrorNode.Raw), true
	}
	root := util.ParseGJSONBytesNoCopy(body)
	if root.IsObject() {
		return body, true
	}
	if root.IsArray() && len(root.Array()) == 1 {
		firstError := ojson.GetBytesNoCopy(body, "0.error")
		if firstError.Exists() && firstError.IsObject() {
			return []byte(firstError.Raw), true
		}
		firstRespError := ojson.GetBytesNoCopy(body, "0.response.error")
		if firstRespError.Exists() && firstRespError.IsObject() {
			return []byte(firstRespError.Raw), true
		}
	}
	return nil, false
}

// resolvedResponsesWebsocketErrorCode inspects an error object's code field and
// returns whether it must be rewritten to conform to the OpenAI Responses
// WebSocket schema (string or null), along with the replacement string (empty
// means the field should be deleted).
func resolvedResponsesWebsocketErrorCode(errObjRaw []byte) (string, bool) {
	codeNode := ojson.GetBytesNoCopy(errObjRaw, "code")
	if !codeNode.Exists() || codeNode.Type == ojson.String || codeNode.Type == ojson.Null {
		return "", false
	}

	statusNode := ojson.GetBytesNoCopy(errObjRaw, "status")
	if statusNode.Type == ojson.String {
		if statusStr := strings.TrimSpace(statusNode.String()); statusStr != "" {
			return statusStr, true
		}
	}
	if codeNode.Type == ojson.Number || codeNode.Type == ojson.True || codeNode.Type == ojson.False {
		return strings.TrimSpace(codeNode.Raw), true
	}
	return "", true
}

// normalizeResponsesWebsocketErrorCodeDoc mutates error.code directly on the
// outer payloadDoc so the frame is serialized only once at exit.
func normalizeResponsesWebsocketErrorCodeDoc(payloadDoc *ojson.Doc, errObjRaw []byte) error {
	normalizedCode, needsRewrite := resolvedResponsesWebsocketErrorCode(errObjRaw)
	if !needsRewrite {
		return nil
	}
	if normalizedCode != "" {
		return payloadDoc.Set("error.code", normalizedCode)
	}
	return payloadDoc.Delete("error.code")
}

func normalizeResponsesWebsocketErrorPayload(payload []byte) ([]byte, error) {
	return normalizeResponsesWebsocketTerminalErrorPayload(payload, nil)
}

func normalizeResponsesWebsocketTerminalErrorPayload(payload []byte, errMsg *interfaces.ErrorMessage) ([]byte, error) {
	return normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift(payload, errMsg, 0)
}

// reconcileResponsesWebsocketHeadersObjectDoc reconciles Retry-After and
// Retry-After-Ms keys inside the JSON headers object at docPath (such as
// "headers", "body.headers", or "body.error.headers") against trusted.
// When createIfMissing is true, the headers object is created if trusted
// contains a retry header; otherwise only existing objects containing
// retry-after entries are reconciled.
func reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc *ojson.Doc, payload []byte, docPath string, trusted http.Header, createIfMissing bool) error {
	retryAfter := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After")
	retryAfterMs := responsesWebsocketTrustedHeaderValue(trusted, "Retry-After-Ms")

	retryAfterKey := "retry-after"
	retryAfterMsKey := "retry-after-ms"
	if docPath == "headers" {
		retryAfterKey = "Retry-After"
		retryAfterMsKey = "Retry-After-Ms"
	}

	headersNode := ojson.GetBytesNoCopy(payload, docPath)
	if !headersNode.Exists() || !headersNode.IsObject() {
		if !createIfMissing || (retryAfter == "" && retryAfterMs == "") {
			return nil
		}
		if headersNode.Exists() {
			if errDel := payloadDoc.Delete(docPath); errDel != nil {
				return errDel
			}
		}
		if retryAfter != "" {
			if errSet := payloadDoc.Set(docPath+"."+retryAfterKey, retryAfter); errSet != nil {
				return errSet
			}
		}
		if retryAfterMs != "" {
			if errSet := payloadDoc.Set(docPath+"."+retryAfterMsKey, retryAfterMs); errSet != nil {
				return errSet
			}
		}
		return nil
	}

	var staleKeys []string
	remaining := 0
	headersNode.ForEach(func(key, _ ojson.Result) bool {
		name := key.String()
		if isResponsesWebsocketRetryAfterHeader(http.CanonicalHeaderKey(strings.TrimSpace(name))) {
			staleKeys = append(staleKeys, name)
		} else {
			remaining++
		}
		return true
	})

	if !createIfMissing && len(staleKeys) == 0 {
		return nil
	}

	if remaining == 0 && retryAfter == "" && retryAfterMs == "" {
		if len(staleKeys) == 0 {
			return nil
		}
		return payloadDoc.Delete(docPath)
	}

	for _, name := range staleKeys {
		escaped := strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), ".", `\.`)
		if errDel := payloadDoc.Delete(docPath + "." + escaped); errDel != nil {
			return errDel
		}
	}
	if retryAfter != "" {
		if errSet := payloadDoc.Set(docPath+"."+retryAfterKey, retryAfter); errSet != nil {
			return errSet
		}
	}
	if retryAfterMs != "" {
		if errSet := payloadDoc.Set(docPath+"."+retryAfterMsKey, retryAfterMs); errSet != nil {
			return errSet
		}
	}
	return nil
}

func normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift(payload []byte, errMsg *interfaces.ErrorMessage, droppedSeq int64) ([]byte, error) {
	if len(payload) == 0 || !json.Valid(payload) {
		return payload, nil
	}
	adjustedSeq, okSeqShift := shiftedResponsesPayloadSequenceNumber(payload, droppedSeq)
	isTOS := isResponsesWebsocketTOSViolationError(errMsg)
	trustedDeadline := false
	var safeHeaders http.Header
	var poolResetDeadline time.Time
	hasPoolReset := false
	if errMsg != nil && errMsg.Error != nil {
		trustedDeadline = coreauth.HasTrustedRetryDeadline(errMsg.Error)
		if trustedDeadline {
			safeHeaders = coreauth.SafeResponseHeaders(errMsg.Error)
		}
		poolResetDeadline, hasPoolReset = coreauth.PoolCooldownResetDeadline(errMsg.Error)
	}
	errorNode := ojson.GetBytesNoCopy(payload, "error")
	var rawErr []byte
	promotedFromResponse := false
	if errorNode.Exists() && errorNode.IsObject() {
		rawErr = []byte(errorNode.Raw)
	} else if respErrorNode := ojson.GetBytesNoCopy(payload, "response.error"); respErrorNode.Exists() && respErrorNode.IsObject() {
		rawErr = []byte(respErrorNode.Raw)
		promotedFromResponse = true
	} else if isTOS || isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload) {
		return buildResponsesWebsocketErrorPayload(errMsg)
	} else {
		if !okSeqShift && !trustedDeadline && !hasPoolReset {
			return payload, nil
		}
		payloadDoc := ojson.NewDoc(payload)
		if hasPoolReset {
			if _, errReset := coreauth.ReconcilePoolCooldownResetDoc(payloadDoc, poolResetDeadline, time.Now()); errReset != nil {
				return nil, errReset
			}
		}
		if trustedDeadline {
			if errHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "headers", safeHeaders, true); errHeaders != nil {
				return nil, errHeaders
			}
			if errBodyHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "body.headers", safeHeaders, false); errBodyHeaders != nil {
				return nil, errBodyHeaders
			}
			if errBodyErrHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "body.error.headers", safeHeaders, false); errBodyErrHeaders != nil {
				return nil, errBodyErrHeaders
			}
		}
		if okSeqShift {
			if errSet := payloadDoc.Set("sequence_number", adjustedSeq); errSet != nil {
				return nil, errSet
			}
		}
		return payloadDoc.Bytes(), nil
	}
	needsStatus429 := isResponsesWebsocketSubscriptionSharingUsageLimitPayload(payload) &&
		int(ojson.GetBytesNoCopy(payload, "status").Int()) != http.StatusTooManyRequests
	_, needsCodeRewrite := resolvedResponsesWebsocketErrorCode(rawErr)
	if !needsCodeRewrite && !isTOS && !promotedFromResponse && !needsStatus429 && !okSeqShift && !trustedDeadline && !hasPoolReset {
		return payload, nil
	}
	payloadDoc := ojson.NewDoc(payload)
	if promotedFromResponse {
		if errSet := payloadDoc.Set("type", wsEventTypeError); errSet != nil {
			return nil, errSet
		}
		if errDel := payloadDoc.Delete("response"); errDel != nil {
			return nil, errDel
		}
	}
	if isTOS {
		redactedErr := []byte(util.RedactCredentialSecrets(string(rawErr)))
		if promotedFromResponse || !bytes.Equal(redactedErr, rawErr) {
			rawErr = redactedErr
			if errSet := payloadDoc.SetRawBytes("error", rawErr); errSet != nil {
				return nil, errSet
			}
		}
	} else if promotedFromResponse {
		if errSet := payloadDoc.SetRawBytes("error", rawErr); errSet != nil {
			return nil, errSet
		}
	}
	if needsStatus429 {
		if errSet := payloadDoc.Set("status", http.StatusTooManyRequests); errSet != nil {
			return nil, errSet
		}
	} else if promotedFromResponse && int(ojson.GetBytesNoCopy(payload, "status").Int()) <= 0 && errMsg != nil && errMsg.StatusCode > 0 {
		if errSet := payloadDoc.Set("status", errMsg.StatusCode); errSet != nil {
			return nil, errSet
		}
	}
	if needsCodeRewrite {
		if errNorm := normalizeResponsesWebsocketErrorCodeDoc(payloadDoc, rawErr); errNorm != nil {
			return nil, errNorm
		}
	}
	if isTOS {
		var errCause error
		if errMsg != nil {
			errCause = errMsg.Error
		}
		if errTOS := applyResponsesWebsocketTOSViolationDoc(payloadDoc, errCause, payload, rawErr, ""); errTOS != nil {
			return nil, errTOS
		}
	}
	if hasPoolReset {
		if _, errReset := coreauth.ReconcilePoolCooldownResetDoc(payloadDoc, poolResetDeadline, time.Now()); errReset != nil {
			return nil, errReset
		}
	}
	if trustedDeadline {
		if errHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "headers", safeHeaders, true); errHeaders != nil {
			return nil, errHeaders
		}
		if errNested := reconcileResponsesWebsocketErrorRetryAfterDoc(payloadDoc, rawErr, safeHeaders); errNested != nil {
			return nil, errNested
		}
		if errBodyHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "body.headers", safeHeaders, false); errBodyHeaders != nil {
			return nil, errBodyHeaders
		}
		if errBodyErrHeaders := reconcileResponsesWebsocketHeadersObjectDoc(payloadDoc, payload, "body.error.headers", safeHeaders, false); errBodyErrHeaders != nil {
			return nil, errBodyErrHeaders
		}
	}
	if okSeqShift {
		if errSet := payloadDoc.Set("sequence_number", adjustedSeq); errSet != nil {
			return nil, errSet
		}
	}
	return payloadDoc.Bytes(), nil
}

func writeResponsesWebsocketError(writer *responsesWebsocketWriter, wsTimelineLog websocketTimelineAppender, errMsg *interfaces.ErrorMessage) ([]byte, error) {
	payload, errBuild := buildResponsesWebsocketErrorPayload(errMsg)
	if errBuild != nil {
		return nil, errBuild
	}
	return payload, writeResponsesWebsocketPayload(writer, wsTimelineLog, payload, time.Now())
}
