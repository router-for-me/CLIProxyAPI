package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// codexDuplexConnectionError keeps a connection failure from cooling the shared
// credential. The socket still fails visibly; no reconnect or replay is attempted.
// Auth/quota failures from the initial handshake retain the normal policy.
type codexDuplexConnectionError struct{ cause error }

func (e *codexDuplexConnectionError) Error() string         { return e.cause.Error() }
func (e *codexDuplexConnectionError) Unwrap() error         { return e.cause }
func (e *codexDuplexConnectionError) IsRequestScoped() bool { return true }

// streamCodexDuplex owns the already authenticated socket until downstream
// disconnect. A response terminal event is not a connection terminal event:
// accepted steering may produce a successor or wait for client tool results.
// There is no redial, credential selection, local acknowledgement, or replay
// in this path. Only the upstream can take ownership of a steering submission.
func (e *CodexWebsocketsExecutor) streamCodexDuplex(
	ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options,
	sess *codexWebsocketSession, conn *websocket.Conn, readCh chan codexWebsocketRead,
	input <-chan cliproxyexecutor.WebsocketInput, initial *codexWebsocketPrepared,
	initialReporter *helps.UsageReporter, effortUpdate string, headers http.Header, unlock func(),
) *cliproxyexecutor.StreamResult {
	streamCtx, cancel := context.WithCancel(ctx)
	// Duplex successors bypass dispatch, including automatic steering responses.
	// Reader usage reporting uses ctx so post-cancel failure publishing still has
	// request metadata; writer-side local HTTP calls derive from streamCtx so an
	// upstream websocket disconnect cancels in-flight HTTP compaction immediately.
	followupCtx := ctx
	writerFollowupCtx := streamCtx
	if selection := coreusage.HomeSelectionFromContext(ctx); selection != nil {
		reusedSelection := *selection
		reusedSelection.Reused = true
		followupCtx = coreusage.WithHomeSelection(ctx, reusedSelection)
		writerFollowupCtx = coreusage.WithHomeSelection(streamCtx, reusedSelection)
	}
	turnUsageContext := func(base context.Context, native *bool) context.Context {
		if native == nil {
			return base
		}
		return coreusage.WithIsNativeKey(base, *native)
	}
	// Chunks leave the executor. Keep their attribution independent of retained turn settings.
	frame := func(payload []byte, native *bool) cliproxyexecutor.StreamChunk {
		chunk := cliproxyexecutor.StreamChunk{Payload: payload}
		if native != nil {
			chunk.NativeKeyUsage = new(*native)
		}
		return chunk
	}
	out := make(chan cliproxyexecutor.StreamChunk)
	// This first frame was successfully written by ExecuteStream before handoff.
	log.Infof("codex websockets: request forwarded session=%s auth=%s url=%s event=response.create", sess.sessionID, auth.ID, initial.wsURL)
	type writerFailure struct {
		err                    error
		preserveClassification bool
	}
	writeErrors := make(chan writerFailure, 1)
	// Explicit creates have their own request settings. Automatic successors
	// inherit the preceding response settings, just as they do upstream.
	var metadataMu sync.Mutex
	pending := []*codexWebsocketPrepared{initial}
	// Serialize explicit creates against steering continuations. A response.created
	// alone does not identify whether upstream created it automatically.
	type codexSteerSubmission struct {
		parent, eventID string
		nativeKeyUsage  *bool
	}
	// successorID is set once the response that consumes the steer has started; the steer
	// stays outstanding until that response ends.
	type codexAcceptedSteer struct {
		codexSteerSubmission
		successorID string
		order       uint64
	}
	var acceptanceOrder uint64
	var unacknowledgedSteers []codexSteerSubmission
	acceptedSteers := make(map[string]codexAcceptedSteer)
	current := initial
	var currentSessionReceipt helps.CodexInstructionReceipt
	responseID := ""
	latestTurnResponseID := ""
	responseSettings := make(map[string]*codexWebsocketPrepared)
	steeringSettings := make(map[string]*codexWebsocketPrepared)
	var responseOrder []string
	firstResponse := true
	responseActive := false
	terminalDeliveryPending := false
	localCompactionDeliveredAny := false
	localCompactionItems := make(map[string]string)
	var localCompactionOrder []string
	storeResponseSettingsLocked := func(id string, snapshot *codexWebsocketPrepared) {
		if id == "" || snapshot == nil {
			return
		}
		responseSettings[id] = snapshot
		responseOrder = append(responseOrder, id)
		if len(responseOrder) > 16 {
			delete(responseSettings, responseOrder[0])
			responseOrder = responseOrder[1:]
		}
	}
	releaseSteeringSettings := func(parent string) {
		for _, target := range unacknowledgedSteers {
			if target.parent == parent {
				return
			}
		}
		for _, target := range acceptedSteers {
			if target.parent == parent {
				return
			}
		}
		delete(steeringSettings, parent)
	}
	removeAcceptedSteer := func(id string) {
		parent := acceptedSteers[id].parent
		delete(acceptedSteers, id)
		releaseSteeringSettings(parent)
	}
	waitingParent := ""
	automaticActive := false
	stateChanged := make(chan struct{}, 1)
	wakeWriter := func() {
		select {
		case stateChanged <- struct{}{}:
		default:
		}
	}
	waitFor := func(ready func() bool) bool {
		for {
			metadataMu.Lock()
			ok := ready()
			metadataMu.Unlock()
			if ok {
				return streamCtx.Err() == nil
			}
			select {
			case <-stateChanged:
			case <-streamCtx.Done():
				return false
			}
		}
	}
	// Do not consume follow-ups until bootstrap succeeds. A rejected initial
	// request may retry on another credential using the same input channel.
	inputReady := make(chan struct{})
	writerDone := make(chan struct{})
	var pendingCreates [][]byte
	// Only the writer mutates this; the loss path reads it after joining writerDone.
	// A message the writer took from input but neither sent nor queued was never written.
	var consumedPayload []byte
	readyForCreate := func() bool {
		metadataMu.Lock()
		defer metadataMu.Unlock()
		if len(unacknowledgedSteers) > 0 || automaticActive {
			return false
		}
		for _, accepted := range acceptedSteers {
			if accepted.successorID == "" && accepted.parent != waitingParent {
				return false
			}
		}
		return true
	}
	go func() {
		defer close(writerDone)
		failWithClassification := func(err error, preserveClassification bool) {
			select {
			case writeErrors <- writerFailure{err: err, preserveClassification: preserveClassification}:
			default:
			}
			cancel()
		}
		fail := func(err error) { failWithClassification(err, false) }
		// Local replies belong to the input being processed by this writer.
		var writerNative *bool
		emitDuplexError := func(status int, errType, code, param, message, eventID string) bool {
			errBody := map[string]string{
				"type":    errType,
				"message": message,
			}
			if code != "" {
				errBody["code"] = code
			}
			if param != "" {
				errBody["param"] = param
			}
			if eventID != "" {
				errBody["event_id"] = eventID
			}
			payload, _ := json.Marshal(map[string]any{
				"type":   "error",
				"status": status,
				"error":  errBody,
			})
			// Reader cleanup joins this writer before closing out. Cancellation must
			// also release a local error blocked behind a disconnected downstream.
			select {
			case out <- frame(payload, writerNative):
				consumedPayload = nil
				return true
			case <-streamCtx.Done():
				return false
			}
		}
		reject := func(message string) bool {
			return emitDuplexError(http.StatusBadRequest, "invalid_request_error", "", "", message, "")
		}
		rejectPreviousResponseNotFound := func(eventID string) bool {
			return emitDuplexError(
				http.StatusConflict,
				"invalid_request_error",
				"previous_response_not_found",
				"previous_response_id",
				"Previous response is not available on this websocket; resend the full conversation input without previous_response_id",
				eventID,
			)
		}
		initialModel := ""
		if initial != nil {
			initialModel = strings.TrimSpace(ojson.GetBytesNoCopy(initial.originalPayload, "model").String())
		}
		boundModel := helps.PayloadRequestedModel(opts, initialModel)
		if boundModel == "" {
			boundModel = req.Model
		}
		authorizePayload := func(payload []byte, forceBoundModel bool) (native *bool, allowed bool, keepOpen bool) {
			authPayload := payload
			explicitModel := strings.TrimSpace(ojson.GetBytesNoCopy(authPayload, "model").String())
			if boundModel != "" && json.Valid(authPayload) && (forceBoundModel || explicitModel == "" || explicitModel == req.Model) {
				if withModel, errSet := ojson.SetBytes(bytes.Clone(authPayload), "model", boundModel); errSet == nil {
					authPayload = withModel
				}
			}
			native, errPayload, errAuth := cliproxyexecutor.AuthorizeWebsocketTurnWithUsage(streamCtx, authPayload)
			if errAuth != nil {
				fail(errAuth)
				return nil, false, false
			}
			if len(errPayload) > 0 {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: errPayload}:
					consumedPayload = nil
					return nil, false, true
				case <-streamCtx.Done():
					return nil, false, false
				}
			}
			writerNative = native
			return native, true, true
		}
		finalBeforeHeaders := func(current, intercepted http.Header, clear []string) http.Header {
			if intercepted != nil {
				if len(intercepted) == 0 {
					return nil
				}
				return intercepted.Clone()
			}
			if len(current) == 0 {
				return nil
			}
			out := current.Clone()
			for _, key := range clear {
				out.Del(key)
			}
			if len(out) == 0 {
				return nil
			}
			return out
		}
		mergeAfterHeaders := func(current, updates http.Header, clear []string) http.Header {
			if updates == nil && len(clear) == 0 {
				if len(current) == 0 {
					return nil
				}
				return current.Clone()
			}
			out := http.Header{}
			if len(current) > 0 {
				out = current.Clone()
			}
			for _, key := range clear {
				out.Del(key)
			}
			for key, values := range updates {
				out.Del(key)
				for _, value := range values {
					out.Add(key, value)
				}
			}
			if len(out) == 0 {
				return nil
			}
			return out
		}
		rejectTerminated := func(resp cliproxyexecutor.RequestAfterAuthInterceptResponse) bool {
			status := resp.StatusCode
			if status < 400 || status > 599 {
				status = http.StatusForbidden
			}
			msg := "request terminated by plugin"
			if len(resp.ResponseBody) > 0 {
				if parsed := strings.TrimSpace(ojson.GetBytesNoCopy(resp.ResponseBody, "error.message").String()); parsed != "" {
					msg = parsed
				} else if trimmed := strings.TrimSpace(string(resp.ResponseBody)); trimmed != "" {
					msg = trimmed
				}
			}
			payload, _ := json.Marshal(map[string]any{
				"type": "error", "status": status,
				"error": map[string]string{"type": "invalid_request_error", "message": msg},
			})
			select {
			case out <- frame(payload, writerNative):
				consumedPayload = nil
				return true
			case <-streamCtx.Done():
				return false
			}
		}
		interceptTurnPayload := func(turnCtx context.Context, payload []byte, baseHeaders http.Header) ([]byte, http.Header, bool, bool) {
			if opts.RequestBeforeAuthInterceptor == nil && opts.RequestAfterAuthInterceptor == nil {
				return payload, baseHeaders, true, true
			}
			curHeaders := baseHeaders
			if curHeaders != nil {
				curHeaders = curHeaders.Clone()
			}
			interceptReq := cliproxyexecutor.RequestAfterAuthInterceptRequest{
				SourceFormat:   opts.SourceFormat,
				Model:          req.Model,
				RequestedModel: boundModel,
				Stream:         true,
				Headers:        curHeaders,
				Body:           payload,
				Metadata:       opts.Metadata,
			}
			if opts.RequestBeforeAuthInterceptor != nil {
				resp := opts.RequestBeforeAuthInterceptor(turnCtx, interceptReq)
				curHeaders = finalBeforeHeaders(curHeaders, resp.Headers, resp.ClearHeaders)
				if len(resp.Body) > 0 {
					payload = resp.Body
					interceptReq.Body = payload
				}
				interceptReq.Headers = curHeaders
				if resp.Terminate {
					return payload, curHeaders, false, rejectTerminated(resp)
				}
			}
			if opts.RequestAfterAuthInterceptor != nil {
				interceptReq.ToFormat = sdktranslator.FromString("codex")
				resp := opts.RequestAfterAuthInterceptor(turnCtx, interceptReq)
				curHeaders = mergeAfterHeaders(curHeaders, resp.Headers, resp.ClearHeaders)
				if len(resp.Body) > 0 {
					payload = resp.Body
				}
				if resp.Terminate {
					return payload, curHeaders, false, rejectTerminated(resp)
				}
			}
			return payload, curHeaders, true, true
		}
		processCreatePayload := func(payload []byte) bool {
			consumedPayload = payload
			native, allowed, keepOpen := authorizePayload(payload, false)
			if !allowed {
				return keepOpen
			}
			eventID := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String()))
			metadataMu.Lock()
			isAppend := ojson.GetBytesNoCopy(payload, "type").String() == "response.append"
			prevID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
			if isAppend && prevID == "" && latestTurnResponseID != "" {
				prevID = latestTurnResponseID
				payload, _ = ojson.SetBytes(payload, "previous_response_id", prevID)
			}
			localCompactionItem, hasLocalCompactionParent := localCompactionItems[prevID]
			wrongParent := false
			for _, accepted := range acceptedSteers {
				if accepted.successorID == "" && prevID != waitingParent {
					wrongParent = true
				}
			}
			metadataMu.Unlock()
			if wrongParent {
				if !reject("response.create must continue the response waiting for required input") {
					return false
				}
				return true
			}
			if prevID != "" && !hasLocalCompactionParent && helps.RecognizedResponsesCompactionResponseID(prevID) {
				return rejectPreviousResponseNotFound(eventID)
			}
			model := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "model").String())
			if model != "" && model != req.Model && model != boundModel {
				fail(cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError())
				return false
			}
			var turnHeaders http.Header
			turnCtx := turnUsageContext(streamCtx, native)
			payload, turnHeaders, allowed, keepOpen = interceptTurnPayload(turnCtx, payload, opts.Headers)
			if !allowed {
				return keepOpen
			}
			model = req.Model
			if model == "" {
				model = boundModel
			}
			createDoc := ojson.NewDoc(payload)
			_ = createDoc.Set("model", model)
			metadataMu.Lock()
			parentSettings := responseSettings[prevID]
			metadataMu.Unlock()
			managed := helps.HasCodexSessionInstructionMarker(createDoc, opts.SourceFormat) || (parentSettings != nil && parentSettings.sessionInstructions.Managed())
			if (isAppend || hasLocalCompactionParent) && !managed && !createDoc.Get("instructions").Exists() {
				// Inherit normalized settings before user rules, not the previous final body.
				var instructions string
				if parentSettings != nil {
					instructions = parentSettings.unconfiguredInstructions
				}
				// Preserve the legacy fallback only when the parent has neither a caller
				// value nor a final field (including a built-in empty or payload default).
				// Inspect final presence only; never inherit the configured text.
				if instructions == "" && initial != nil &&
					(parentSettings == nil || !ojson.GetBytesNoCopy(parentSettings.clientBody, "instructions").Exists()) {
					instructions = initial.unconfiguredInstructions
				}
				if instructions != "" {
					_ = createDoc.SetRaw("instructions", instructions)
				}
			}
			if hasLocalCompactionParent {
				existingInput := createDoc.Get("input")
				rebuiltItems := make([]string, 0, 2)
				rebuiltItems = append(rebuiltItems, localCompactionItem)
				switch {
				case existingInput.IsArray():
					for _, item := range existingInput.Array() {
						rebuiltItems = append(rebuiltItems, item.Raw)
					}
				case existingInput.Type == ojson.String:
					message := ojson.NewDocString(`{"type":"message","role":"user"}`)
					_ = message.Set("content", existingInput.String())
					rebuiltItems = append(rebuiltItems, message.String())
				case existingInput.Exists():
					return emitDuplexError(http.StatusBadRequest, "invalid_request_error", "", "input", "input must be a string or an array", eventID)
				}
				_ = createDoc.SetRaw("input", "["+strings.Join(rebuiltItems, ",")+"]")
				_ = createDoc.Delete("previous_response_id")
				_ = createDoc.Set("type", "response.create")
				isAppend = false
				prevID = ""
			}
			payload = createDoc.Bytes()
			nextReq, nextOpts := req, opts
			// Dispatch already resolved aliases to the bound upstream execution model.
			// The client model above is only used for authorization and consistency.
			nextReq.Model = req.Model
			nextReq.Payload = payload
			nextOpts.OriginalRequest = payload
			nextOpts.Headers = turnHeaders
			turnBaseModel := thinking.ParseSuffix(nextReq.Model).ModelName
			if turnIsCompat := e.resolveCodexModelIsCompat(auth, nextReq, turnBaseModel); e.shouldCompactCompatResponsesTrigger(turnIsCompat, nextReq, nextOpts) {
				if _, errExpand := e.expandCodexResponsesCompaction(turnCtx, auth, &nextReq, &nextOpts, turnBaseModel); errExpand != nil {
					expandStatus := http.StatusBadRequest
					var statusHolder interface{ StatusCode() int }
					if errors.As(errExpand, &statusHolder) && statusHolder.StatusCode() > 0 {
						expandStatus = statusHolder.StatusCode()
					}
					return emitDuplexError(expandStatus, "invalid_request_error", "", "", errExpand.Error(), eventID)
				}
				if prevID != "" || isAppend {
					return rejectPreviousResponseNotFound(eventID)
				}
				if !helps.HasResponsesCompactionConversationInput(nextReq.Payload) {
					return emitDuplexError(http.StatusBadRequest, "invalid_request_error", "", "", "local summary compaction requires non-empty conversation input", eventID)
				}
				if !waitFor(func() bool {
					ready := !firstResponse && !responseActive && !terminalDeliveryPending && len(pending) == 0 && len(unacknowledgedSteers) == 0 && !automaticActive
					if e.duplexStateObserver != nil {
						e.duplexStateObserver("compaction_wait", ready)
					}
					return ready
				}) {
					return false
				}
				if !cliproxyexecutor.WebsocketAuthEnabled(streamCtx, auth.ID) {
					fail(fmt.Errorf("websocket credential is no longer enabled"))
					return false
				}
				// Build business settings snapshot from the turn request (before summary
				// prompt preparation strips tools/fields) so subsequent response.append
				// or synthetic-parent continuations inherit this turn's instructions.
				snapshotDoc := ojson.NewDoc([]byte("{}"))
				if reasoning := ojson.GetBytesNoCopy(nextReq.Payload, "reasoning"); reasoning.Exists() {
					_ = snapshotDoc.SetRawBytes("reasoning", []byte(reasoning.Raw))
				}
				if inst := ojson.GetBytesNoCopy(nextReq.Payload, "instructions"); inst.Exists() {
					_ = snapshotDoc.SetRawBytes("instructions", []byte(inst.Raw))
				} else if initial != nil && initial.unconfiguredInstructions != "" {
					_ = snapshotDoc.SetRaw("instructions", initial.unconfiguredInstructions)
				}
				if serviceTier := ojson.GetBytesNoCopy(nextReq.Payload, "service_tier"); serviceTier.Exists() {
					_ = snapshotDoc.SetRawBytes("service_tier", []byte(serviceTier.Raw))
				}
				compactionSettings := &codexWebsocketPrepared{
					nativeKeyUsage:           native,
					to:                       sdktranslator.FromString("codex"),
					clientBody:               snapshotDoc.Bytes(),
					unconfiguredInstructions: strings.Clone(snapshotDoc.Get("instructions").Raw),
				}
				metadataMu.Lock()
				localCompactionDeliveredAny = false
				metadataMu.Unlock()
				compactionResp, errCompact := e.CodexExecutor.executeCodexResponsesCompaction(turnUsageContext(writerFollowupCtx, native), auth, nextReq, nextOpts)
				if errCompact != nil {
					if streamCtx.Err() != nil {
						return false
					}
					var statusHolder interface{ StatusCode() int }
					status := http.StatusBadGateway
					if errors.As(errCompact, &statusHolder) && statusHolder.StatusCode() > 0 {
						status = statusHolder.StatusCode()
					}
					var requestScoped interface{ IsRequestScoped() bool }
					isRequestScoped := errors.As(errCompact, &requestScoped) && requestScoped.IsRequestScoped()
					if !isRequestScoped && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests) {
						failWithClassification(errCompact, true)
						return false
					}
					errType := "server_error"
					if status >= 400 && status < 500 {
						errType = "invalid_request_error"
					}
					return emitDuplexError(status, errType, "", "", errCompact.Error(), eventID)
				}
				chunks, errChunks := helps.BuildResponsesCompactionStreamChunksFromResponse(turnBaseModel, compactionResp.Payload)
				if errChunks != nil {
					return emitDuplexError(http.StatusBadGateway, "server_error", "", "", errChunks.Error(), eventID)
				}
				compactedRespID := ""
				compactedItemRaw := ""
				for i := len(chunks) - 1; i >= 0; i-- {
					for _, line := range bytes.Split(chunks[i], []byte("\n")) {
						trimmedLine := bytes.TrimSpace(line)
						if !bytes.HasPrefix(trimmedLine, dataTag) {
							continue
						}
						eventData := bytes.TrimSpace(trimmedLine[len(dataTag):])
						if ojson.GetBytesNoCopy(eventData, "type").String() == "response.completed" {
							compactedRespID = strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "response.id").String()))
							compactedItemRaw = strings.Clone(ojson.GetBytesNoCopy(eventData, "response.output.0").Raw)
							break
						}
					}
					if compactedRespID != "" {
						break
					}
				}
				if compactedRespID != "" && compactedItemRaw != "" {
					metadataMu.Lock()
					latestTurnResponseID = compactedRespID
					waitingParent = ""
					storeResponseSettingsLocked(compactedRespID, compactionSettings)
					localCompactionItems[compactedRespID] = compactedItemRaw
					localCompactionOrder = append(localCompactionOrder, compactedRespID)
					if len(localCompactionOrder) > 16 {
						delete(localCompactionItems, localCompactionOrder[0])
						localCompactionOrder = localCompactionOrder[1:]
					}
					metadataMu.Unlock()
					sess.clearDuplexWaitingParent(conn)
				}
				for idx, chunk := range chunks {
					select {
					case out <- frame(chunk, native):
						if idx == 0 {
							metadataMu.Lock()
							localCompactionDeliveredAny = true
							metadataMu.Unlock()
						}
					case <-streamCtx.Done():
						return false
					}
				}
				metadataMu.Lock()
				localCompactionDeliveredAny = false
				metadataMu.Unlock()
				consumedPayload = nil
				return true
			}
			prepared, errPrepare := e.prepareCodexWebsocketStream(turnCtx, auth, nextReq, nextOpts, sess)
			if errPrepare != nil {
				if cliproxyexecutor.IsUpstreamWebsocketTurnError(errPrepare) {
					return rejectPreviousResponseNotFound(eventID)
				}
				var compactionErr *helps.CompactionHookError
				if errors.As(errPrepare, &compactionErr) {
					status := compactionErr.StatusCode()
					errType := "invalid_request_error"
					if status >= 500 {
						errType = "server_error"
					}
					return emitDuplexError(status, errType, "", "", compactionErr.Error(), eventID)
				}
				if status := helps.CodexSessionInstructionErrorStatus(errPrepare); status != 0 {
					errType := "invalid_request_error"
					if status >= 500 {
						errType = "server_error"
					}
					return emitDuplexError(status, errType, "", "", errPrepare.Error(), eventID)
				}
				fail(errPrepare)
				return false
			}
			if errConn := prepared.sessionInstructions.OnConnection(conn); errConn != nil {
				return rejectPreviousResponseNotFound(eventID)
			}
			if prepared.wsURL != initial.wsURL {
				fail(cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError())
				return false
			}
			payload = frameCodexWebsocketRequestBody(prepared.clientBody)
			metadataMu.Lock()
			if len(pending) >= 16 {
				metadataMu.Unlock()
				fail(fmt.Errorf("too many outstanding response.create requests"))
				return false
			}
			prepared.nativeKeyUsage = native
			prepared.sessionReceipt = sess.sessionInstructions.Sent(conn, prepared.sessionInstructions)
			pending = append(pending, prepared)
			consumedPayload = nil // pending owns it now, including a possibly partial write
			metadataMu.Unlock()
			if prepared.optimizeMultiAgentV2 || prepared.multiAgentV2Conflict {
				sess.setMultiAgentV2Optimized(conn, prepared.optimizeMultiAgentV2 && !prepared.multiAgentV2Conflict)
			}
			if !cliproxyexecutor.WebsocketAuthEnabled(streamCtx, auth.ID) {
				fail(fmt.Errorf("websocket credential is no longer enabled"))
				return false
			}
			helps.RecordAPIWebsocketRequest(streamCtx, e.cfg, helps.UpstreamRequestLog{
				URL: initial.wsURL, Method: "WEBSOCKET", Body: prepared.sessionInstructions.LogBody(payload), Provider: e.Identifier(), AuthID: auth.ID,
			})
			if !sess.beginDuplexCreate(conn) {
				extendCodexWebsocketReadDeadline(conn)
			}
			if errWrite := writeCodexWebsocketMessage(sess, conn, payload); errWrite != nil {
				fail(mapCodexWebsocketWriteError(sess, conn, errWrite))
				return false
			}
			log.Infof("codex websockets: request forwarded session=%s auth=%s url=%s event=%s", sess.sessionID, auth.ID, initial.wsURL, ojson.GetBytesNoCopy(payload, "type").String())
			return true
		}
		flushPendingCreates := func() bool {
			for len(pendingCreates) > 0 && readyForCreate() {
				item := pendingCreates[0]
				pendingCreates = pendingCreates[1:]
				consumedPayload = item
				if !processCreatePayload(item) {
					return false
				}
			}
			return true
		}
		select {
		case <-streamCtx.Done():
			return
		case <-inputReady:
		}
		for {
			if !flushPendingCreates() {
				return
			}
			select {
			case <-streamCtx.Done():
				return
			case <-stateChanged:
				if !flushPendingCreates() {
					return
				}
				continue
			case message, ok := <-input:
				if !ok {
					fail(context.Canceled)
					return
				}
				if message.Err != nil {
					fail(message.Err)
					return
				}
				if !cliproxyexecutor.WebsocketAuthEnabled(streamCtx, auth.ID) {
					// A fresh client connection can select an enabled credential. Do not send
					// this frame on a disabled account or replay it on a different socket.
					fail(fmt.Errorf("websocket credential is no longer enabled"))
					return
				}
				payload := message.Payload
				consumedPayload = payload
				writerNative = nil
				if !json.Valid(payload) {
					if !reject("invalid websocket request JSON") {
						return
					}
					continue
				}
				switch ojson.GetBytesNoCopy(payload, "type").String() {
				case "response.steer":
					native, allowed, keepOpen := authorizePayload(payload, true)
					if !allowed {
						if !keepOpen {
							return
						}
						continue
					}
					var steerHeaders http.Header
					turnCtx := turnUsageContext(streamCtx, native)
					payload, steerHeaders, allowed, keepOpen = interceptTurnPayload(turnCtx, payload, opts.Headers)
					if !allowed {
						if !keepOpen {
							return
						}
						continue
					}
					// Steering carries business input but must not inherit response.create defaults.
					steerReq := req
					steerReq.Payload = payload
					steerOpts := opts
					steerOpts.OriginalRequest = payload
					steerOpts.Headers = steerHeaders
					steerBaseModel := thinking.ParseSuffix(req.Model).ModelName
					steerIsCompat, errExpand := e.expandCodexResponsesCompaction(turnCtx, auth, &steerReq, &steerOpts, steerBaseModel)
					if errExpand != nil {
						var compactionErr *helps.CompactionHookError
						if errors.As(errExpand, &compactionErr) {
							steerEventID := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(steerReq.Payload, "event_id").String()))
							status := compactionErr.StatusCode()
							errType := "invalid_request_error"
							if status >= 500 {
								errType = "server_error"
							}
							if !emitDuplexError(status, errType, "", "", compactionErr.Error(), steerEventID) {
								return
							}
							continue
						}
						fail(compactionExpandError(errExpand))
						return
					}
					if steerIsCompat && helps.HasResponsesCompactionTrigger(steerReq.Payload) {
						steerEventID := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(steerReq.Payload, "event_id").String()))
						if !emitDuplexError(http.StatusBadRequest, "invalid_request_error", "", "", "compaction_trigger is not supported in response.steer", steerEventID) {
							return
						}
						continue
					}
					steerDoc := ojson.NewDoc(steerReq.Payload)
					helps.StripCodexSessionInstructionMarker(steerDoc, opts.SourceFormat)
					if codexUseSIWCForRequest(ctx, auth, steerHeaders) {
						thinking.StripConfigurationUpdatesDoc(steerDoc)
					}
					steerCtx := helps.WithPayloadFinalizer(turnCtx, helps.NewPayloadFinalizer(e.cfg, "codex-websockets", thinking.ParseSuffix(req.Model).ModelName, "codex", "", steerReq.Payload, steerReq, steerOpts, auth))
					helps.FinalizePayloadDoc(steerCtx, steerDoc)
					_ = steerDoc.Set("type", "response.steer")
					parent := strings.Clone(steerDoc.Get("previous_response_id").String())
					steerEventID := strings.Clone(steerDoc.Get("event_id").String())
					payload = steerDoc.Bytes()
					if errMarker := helps.ValidateCodexSessionInstructionMarker(payload, opts.SourceFormat); errMarker != nil {
						if !reject(errMarker.Error()) {
							return
						}
						continue
					}
					metadataMu.Lock()
					settings := responseSettings[parent]
					metadataMu.Unlock()
					if settings == nil {
						if !waitFor(func() bool { return len(pending) == 0 }) {
							return
						}
						metadataMu.Lock()
						settings = responseSettings[parent]
						metadataMu.Unlock()
					}
					if sess.sessionInstructions.Armed() && (settings == nil || !settings.sessionInstructions.AllowsControl(payload, steerReq, steerOpts)) {
						if !rejectPreviousResponseNotFound(steerEventID) {
							return
						}
						continue
					}
					metadataMu.Lock()
					unacknowledgedSteers = append(unacknowledgedSteers, codexSteerSubmission{parent: parent, eventID: steerEventID, nativeKeyUsage: native})
					consumedPayload = nil
					if settings != nil {
						steeringSettings[parent] = settings
					}
					metadataMu.Unlock()
					// Control frames bypass response.create translations and built-in defaults.
					// Except for SIWC configuration_update stripping, unknown fields and unsupported
					// input are left to upstream validation.
					if !cliproxyexecutor.WebsocketAuthEnabled(streamCtx, auth.ID) {
						fail(fmt.Errorf("websocket credential is no longer enabled"))
						return
					}
					helps.RecordAPIWebsocketRequest(streamCtx, e.cfg, helps.UpstreamRequestLog{
						URL: initial.wsURL, Method: "WEBSOCKET", Body: payload, Provider: e.Identifier(), AuthID: auth.ID,
					})
					if !sess.beginDuplexSteer(conn) {
						extendCodexWebsocketReadDeadline(conn)
					}
					if errWrite := writeCodexWebsocketMessage(sess, conn, payload); errWrite != nil {
						fail(mapCodexWebsocketWriteError(sess, conn, errWrite))
						return
					}
					log.Infof("codex websockets: request forwarded session=%s auth=%s url=%s event=response.steer", sess.sessionID, auth.ID, initial.wsURL)
					continue

				case "response.create", "response.append":
					if len(pendingCreates) == 0 && readyForCreate() {
						if !processCreatePayload(payload) {
							return
						}
					} else {
						if len(pendingCreates) >= 16 {
							fail(fmt.Errorf("too many outstanding response.create requests"))
							return
						}
						pendingCreates = append(pendingCreates, payload)
						consumedPayload = nil
					}
					continue

				default:
					if !reject(fmt.Sprintf("unsupported websocket request type: %s", ojson.GetBytesNoCopy(payload, "type").String())) {
						return
					}
					continue
				}
			}
		}
	}()
	go func() {
		defer close(out)
		defer func() {
			cancel()
			// Close releases a writer blocked in the network, then join it before
			// releasing the execution session. No goroutine outlives its socket.
			e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "duplex_closed", nil)
			<-writerDone
			sess.clearActive(conn, readCh)
			unlock()
		}()
		send := func(chunk cliproxyexecutor.StreamChunk) bool {
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		reporter := initialReporter
		responseCtx := ctx
		outputItems := make(map[int64][]byte)
		var outputFallback [][]byte
		// A business rejection followed by EOF with nothing outstanding stays terminal.
		terminalBusinessRejection := false
		for {
			kind, payload, errRead := readCodexWebsocketMessage(streamCtx, sess, conn, readCh)
			if errRead != nil {
				preserveClassification := false
				select {
				case failure := <-writeErrors:
					errRead = failure.err
					preserveClassification = failure.preserveClassification
				default:
				}
				if ctx.Err() == nil {
					var connectionErr error = &codexDuplexConnectionError{cause: errRead}
					if preserveClassification {
						// HTTP business failures must retain credential/cooldown policy.
						connectionErr = errRead
					}
					if lost := codexWebsocketTurnTransportError(errRead); !preserveClassification && cliproxyexecutor.IsUpstreamWebsocketTurnError(lost) {
						// Stop and join the writer first: after that nothing else is sent
						// upstream and the outcome of every operation is known.
						cancel()
						<-writerDone
						metadataMu.Lock()
						idle := !firstResponse && !responseActive && len(pending) == 0 && len(unacknowledgedSteers) == 0 && len(acceptedSteers) == 0 && len(pendingCreates) == 0 && len(consumedPayload) == 0
						turnErr := &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: errRead, Idle: idle}
						if firstResponse || responseActive {
							turnErr.EventID = strings.Clone(ojson.GetBytesNoCopy(current.originalPayload, "event_id").String())
						}
						abandon := func(payload []byte, notSent bool) {
							if eventID := strings.Clone(ojson.GetBytesNoCopy(payload, "event_id").String()); eventID != "" {
								turnErr.Abandoned = append(turnErr.Abandoned, &cliproxyexecutor.UpstreamWebsocketTurnError{EventID: eventID, NotSent: notSent})
							}
						}
						for _, prepared := range pending {
							if !(firstResponse && prepared == initial) { // the initial create owns the turn error
								abandon(prepared.originalPayload, false)
							}
						}
						for _, steer := range unacknowledgedSteers {
							if steer.eventID != "" {
								turnErr.Abandoned = append(turnErr.Abandoned, &cliproxyexecutor.UpstreamWebsocketTurnError{EventID: steer.eventID})
							}
						}
						acceptedIDs := make([]string, 0, len(acceptedSteers))
						for id := range acceptedSteers {
							acceptedIDs = append(acceptedIDs, id)
						}
						sort.Strings(acceptedIDs)
						for _, id := range acceptedIDs {
							if eventID := acceptedSteers[id].eventID; eventID != "" {
								turnErr.Abandoned = append(turnErr.Abandoned, &cliproxyexecutor.UpstreamWebsocketTurnError{EventID: eventID})
							}
						}
						for _, queued := range pendingCreates {
							abandon(queued, true)
						}
						abandon(consumedPayload, !localCompactionDeliveredAny)
						if !firstResponse && !responseActive && len(consumedPayload) > 0 && len(turnErr.Abandoned) == 0 && !localCompactionDeliveredAny {
							turnErr.NotSent = true
						}
						if !firstResponse && !responseActive && len(turnErr.Abandoned) > 0 {
							// No running turn owns the loss: the correlated errors report it.
							turnErr.Idle = true
						}
						known := terminalBusinessRejection && !responseActive && len(pending) == 0 && len(unacknowledgedSteers) == 0 && len(acceptedSteers) == 0 && len(pendingCreates) == 0 && len(consumedPayload) == 0
						metadataMu.Unlock()
						if known {
							// Already forwarded; EOF only ends the finished operation. Drop the loss marker.
							connectionErr = &codexDuplexConnectionError{cause: errors.Unwrap(errRead)}
						} else {
							if sess != nil {
								sess.markTerminalError(conn, turnErr)
								e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "upstream_disconnected", turnErr)
							}
							connectionErr = turnErr
						}
					}
					reporter.PublishFailure(ctx, connectionErr)
					send(cliproxyexecutor.StreamChunk{Err: connectionErr})
				}
				return
			}
			if kind != websocket.TextMessage {
				continue
			}
			payload = bytes.TrimSpace(payload)
			eventType := helps.CodexResponseEventType(payload)
			if eventType == "error" && strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String()) == "" {
				doc := ojson.NewDoc(payload)
				_ = doc.Set("type", eventType)
				payload = doc.Bytes()
			}
			metadataMu.Lock()
			establishing := firstResponse && eventType == "response.created"
			metadataMu.Unlock()
			if eventType == "response.created" {
				metadataMu.Lock()
				parent := strings.Clone(ojson.GetBytesNoCopy(payload, "response.previous_response_id").String())
				if parent == "" {
					parent = responseID
				}
				if !firstResponse && len(pending) == 0 {
					settings := steeringSettings[parent]
					if settings == nil {
						settings = responseSettings[parent]
					}
					if settings == nil {
						metadataMu.Unlock()
						connectionErr := &codexDuplexConnectionError{cause: fmt.Errorf("automatic successor has no retained parent settings")}
						reporter.PublishFailure(ctx, connectionErr)
						send(cliproxyexecutor.StreamChunk{Err: connectionErr})
						return
					}
					current = settings
				}
				createdResponseID := strings.Clone(ojson.GetBytesNoCopy(payload, "response.id").String())
				var latest codexAcceptedSteer
				for id, accepted := range acceptedSteers {
					if accepted.parent == parent && accepted.successorID == "" {
						if accepted.order > latest.order {
							latest = accepted
						}
						accepted.successorID = createdResponseID
						acceptedSteers[id] = accepted
					}
				}
				waitingParent = ""
				currentSessionReceipt = helps.CodexInstructionReceipt{}
				if len(pending) == 1 && !responseActive && !automaticActive && len(unacknowledgedSteers) == 0 && len(acceptedSteers) == 0 {
					currentSessionReceipt = pending[0].sessionReceipt
					currentSessionReceipt.Observe(payload)
				}
				automatic := !firstResponse && len(pending) == 0
				automaticActive = automatic
				if len(pending) > 0 {
					current, pending = pending[0], pending[1:]
				} else if automatic && latest.nativeKeyUsage != nil {
					// Only accepted steering can change an automatic successor's attribution.
					successor := *current
					successor.nativeKeyUsage = latest.nativeKeyUsage
					current = &successor
				}
				responseID = createdResponseID
				latestTurnResponseID = createdResponseID
				// Retain final settings for automatic-successor accounting, and the independent
				// unconfigured instructions for explicit rebuilds. Drop history and credentials.
				// In-flight steering pins its parent's settings independently of this window.
				snapshot := *current
				snapshot.originalPayload, snapshot.wsHeaders = nil, nil
				snapshotDoc := ojson.NewDoc([]byte("{}"))
				if reasoning := ojson.GetBytesNoCopy(current.clientBody, "reasoning"); reasoning.Exists() {
					_ = snapshotDoc.SetRawBytes("reasoning", []byte(reasoning.Raw))
				}
				if inst := ojson.GetBytesNoCopy(current.clientBody, "instructions"); inst.Exists() {
					_ = snapshotDoc.SetRawBytes("instructions", []byte(inst.Raw))
				}
				if serviceTier := ojson.GetBytesNoCopy(current.clientBody, "service_tier"); serviceTier.Exists() {
					_ = snapshotDoc.SetRawBytes("service_tier", []byte(serviceTier.Raw))
				}
				snapshot.clientBody = snapshotDoc.Bytes()
				storeResponseSettingsLocked(responseID, &snapshot)
				firstResponse = false
				responseActive = true
				releaseSteeringSettings(parent)
				metadataMu.Unlock()
				wakeWriter()
				if !establishing {
					responseCtx = turnUsageContext(ctx, current.nativeKeyUsage)
					reporter = helps.NewExecutorUsageReporter(turnUsageContext(followupCtx, current.nativeKeyUsage), e, req.Model, auth)
					reporter.Upstream.ObserveWebsocket(initial.wsURL)
					reporter.SetCodexWebsocketMetadata(current.clientBody)
					if automatic {
						effortUpdate = reporter.InheritCodexEffort(sess.parentEffort(parent))
					} else {
						effortUpdate = sess.inheritEffort(reporter, current.clientBody)
					}
					reporter.StartResponseTTFT()
				}
				outputItems = make(map[int64][]byte)
				outputFallback = nil
			}
			observeCodexTokenEvent(reporter, payload)
			helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
			// A steer or a rejected create can own a frame without replacing the active response.
			observe := func(eventCtx context.Context) {
				helps.EmitWebSocketResponseEvent(eventCtx, opts, auth, e.Identifier(), req.Model, payload)
			}
			// Steering acknowledgements, pending notifications and failures are opaque:
			// preserve their IDs, input, sequence numbers and event types byte-for-byte.
			if strings.HasPrefix(eventType, "response.steer.") {
				id := strings.Clone(ojson.GetBytesNoCopy(payload, "steer.id").String())
				parent := strings.Clone(ojson.GetBytesNoCopy(payload, "steer.previous_response_id").String())
				metadataMu.Lock()
				if parent == "" {
					parent = responseID
				}
				consumeSubmission := func() codexSteerSubmission {
					for i, target := range unacknowledgedSteers {
						if target.parent == parent || target.parent == "" {
							unacknowledgedSteers = append(unacknowledgedSteers[:i], unacknowledgedSteers[i+1:]...)
							return target
						}
					}
					return codexSteerSubmission{}
				}
				steerNative := acceptedSteers[id].nativeKeyUsage
				switch eventType {
				case "response.steer.accepted":
					submission := consumeSubmission()
					steerNative = submission.nativeKeyUsage
					submission.parent = parent
					acceptanceOrder++
					acceptedSteers[id] = codexAcceptedSteer{codexSteerSubmission: submission, order: acceptanceOrder}
				case "response.steer.failed":
					if _, accepted := acceptedSteers[id]; accepted {
						removeAcceptedSteer(id)
					} else {
						steerNative = consumeSubmission().nativeKeyUsage
					}
					releaseSteeringSettings(parent)
				case "response.steer.pending":
					// Tool results may already be waiting in the writer. No automatic
					// successor can start until an explicit continuation supplies them.
					waitingParent = parent
				}
				metadataMu.Unlock()
				if steerNative == nil {
					steerNative = current.nativeKeyUsage
				}
				observe(turnUsageContext(ctx, steerNative))
				wakeWriter()
				if !send(frame(payload, steerNative)) {
					return
				}
				continue
			}
			metadataMu.Lock()
			isInitialResponse := firstResponse
			metadataMu.Unlock()
			eventPrepared, eventReporter := current, reporter
			eventCtx := responseCtx
			if !isInitialResponse && (eventType == "error" || eventType == "response.failed") {
				var credentialErr error
				if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
					credentialErr = wsErr
				} else if streamErr, _, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
					credentialErr = streamErr
				}
				var status interface{ StatusCode() int }
				credentialFailure := errors.As(credentialErr, &status) &&
					(status.StatusCode() == http.StatusUnauthorized || status.StatusCode() == http.StatusForbidden || status.StatusCode() == http.StatusTooManyRequests)
				failedID := ojson.GetBytesNoCopy(payload, "response.id").String()
				if failedID == "" {
					failedID = ojson.GetBytesNoCopy(payload, "response_id").String()
				}
				metadataMu.Lock()
				// A failure for the running response must not consume a queued create.
				// A rejection before response.created instead owns the oldest pending
				// create, including its reasoning replay scope.
				currentFailure := failedID != "" && failedID == responseID
				ambiguous := failedID == "" && ((len(pending) > 0 && responseActive) || len(unacknowledgedSteers) > 0)
				if len(pending) > 0 && !currentFailure && !ambiguous {
					eventPrepared = pending[0]
					eventCtx = turnUsageContext(ctx, eventPrepared.nativeKeyUsage)
					eventReporter = helps.NewExecutorUsageReporter(turnUsageContext(followupCtx, eventPrepared.nativeKeyUsage), e, req.Model, auth)
					eventReporter.Upstream.ObserveWebsocket(initial.wsURL)
					eventReporter.SetCodexWebsocketMetadata(eventPrepared.clientBody)
					sess.inheritEffort(eventReporter, eventPrepared.clientBody)
					if !credentialFailure {
						pending = pending[1:]
						terminalDeliveryPending = true
					}
				} else if !ambiguous && !credentialFailure {
					responseActive = false
					automaticActive = false
					terminalDeliveryPending = true
				}
				interrupted := responseActive && eventReporter != reporter
				metadataMu.Unlock()
				if credentialFailure {
					// Preserve account cooldown and stop the socket even when the frame has no clear owner.
					observe(eventCtx)
					eventReporter.PublishFailure(eventCtx, credentialErr)
					if interrupted {
						// Closing the socket also ends the active response before its terminal event.
						reporter.PublishFailure(responseCtx, credentialErr)
					}
					chunk := frame(payload, eventPrepared.nativeKeyUsage)
					chunk.PairedTerminalError = true
					if send(chunk) {
						send(cliproxyexecutor.StreamChunk{Err: credentialErr})
					}
					return
				}
				wakeWriter()
				if ambiguous {
					observe(responseCtx)
					// Without a response ID, assigning this failure could corrupt
					// either request. Preserve the event and fail the socket without
					// guessing a scope, replaying input, or cooling the credential.
					connectionErr := &codexDuplexConnectionError{cause: fmt.Errorf("cannot associate websocket failure with a response or pending create")}
					reporter.PublishFailure(ctx, connectionErr)
					if send(frame(payload, current.nativeKeyUsage)) {
						send(cliproxyexecutor.StreamChunk{Err: connectionErr})
					}
					return
				}
			}
			observe(eventCtx)
			restoreMultiAgent := !eventPrepared.multiAgentV2Conflict && (eventPrepared.optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))
			payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgent)
			// Parse and invalidate replay for every rejected request, using the
			// metadata that belongs to this event. Only the first rejection can
			// enter conductor bootstrap retry; later failures stay on this socket.
			var terminalErr, replayErr error
			if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
				terminalErr = wsErr
				replayErr = clearCodexReasoningReplayOnWebsocketError(ctx, eventPrepared.replayScope, payload)
			} else if streamErr, body, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
				terminalErr = streamErr
				replayErr = clearCodexReasoningReplayOnInvalidSignature(ctx, eventPrepared.replayScope, streamErr.StatusCode(), body)
			}
			if replayErr != nil {
				helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", replayErr)
				eventReporter.PublishFailure(ctx, replayErr)
				send(cliproxyexecutor.StreamChunk{Err: replayErr})
				return
			}
			if terminalErr != nil {
				var status interface{ StatusCode() int }
				terminalBusinessRejection = errors.As(terminalErr, &status) && status.StatusCode() == http.StatusBadRequest
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", terminalErr)
				eventReporter.PublishFailure(ctx, terminalErr)
				if isInitialResponse {
					send(cliproxyexecutor.StreamChunk{Err: terminalErr})
					return
				}
			}
			if eventType == "response.output_item.done" {
				collectCodexOutputItemDone(payload, outputItems, &outputFallback)
			}
			if isCodexTerminalEventType(eventType) {
				endedID := ojson.GetBytesNoCopy(payload, "response.id").String()
				if endedID == "" {
					endedID = ojson.GetBytesNoCopy(payload, "response_id").String()
				}
				metadataMu.Lock()
				if responseActive && endedID != "" && endedID == responseID {
					currentSessionReceipt.Observe(payload)
				}
				if endedID == "" && !responseActive {
					// An id-less failure that ended the running response.
					endedID = responseID
				}
				// A steer is complete once the response that consumed it has ended.
				for id, accepted := range acceptedSteers {
					if endedID != "" && accepted.successorID == endedID {
						removeAcceptedSteer(id)
					}
				}
				metadataMu.Unlock()
			}
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				terminalBusinessRejection = false
				metadataMu.Lock()
				responseActive = false
				automaticActive = false
				terminalDeliveryPending = true
				metadataMu.Unlock()
				sess.rememberEffort(payload, effortUpdate)
				payload = normalizeCodexWebsocketCompletion(payload)
				if !current.preserveNativeOutput {
					payload = patchCodexCompletedOutput(payload, outputItems, outputFallback)
				}
				if eventType != "response.incomplete" {
					cacheCodexReasoningReplayFromCompleted(current.replayScope, payload)
				}
				if detail, ok := helps.ParseCodexUsageWithOutputItems(payload, outputItems, outputFallback); ok {
					reporter.Publish(ctx, detail)
				} else {
					reporter.EnsurePublished(ctx)
				}
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, current.clientBody, payload, outputItems, outputFallback)
				if e.duplexStateObserver != nil {
					e.duplexStateObserver("terminal_pending", false)
				}
			}
			chunk := frame(helps.EnsureResponsesUsageDetails(payload), eventPrepared.nativeKeyUsage)
			chunk.Incomplete = eventType == "response.incomplete"
			if !send(chunk) {
				return
			}
			if isCodexTerminalEventType(eventType) {
				metadataMu.Lock()
				terminalDeliveryPending = false
				metadataMu.Unlock()
				wakeWriter()
			}
			if establishing {
				// Deliver response.created before any locally generated error so the
				// downstream handler also observes successful bootstrap first.
				close(inputReady)
			}
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}
}

func isCodexTerminalEventType(eventType string) bool {
	switch eventType {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
		return true
	}
	return false
}
