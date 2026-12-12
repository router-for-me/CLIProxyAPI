package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const copilotRouteKey = "copilot_attempt_route"

type CopilotExecutor struct {
	cfg   *config.Config
	turns *helps.CopilotTurnLinks
	auto  *helps.CopilotAutoRouter
	now   func() time.Time
}

func NewCopilotExecutor(cfg *config.Config) *CopilotExecutor {
	turns := helps.NewCopilotTurnLinks()
	return &CopilotExecutor{cfg: cfg, turns: turns, auto: helps.NewCopilotAutoRouter(turns), now: time.Now}
}

// WithClock changes the clock used to check Auto inference-token expiry.
func (e CopilotExecutor) WithClock(now func() time.Time) *CopilotExecutor {
	if now != nil {
		e.now = now
	}
	return &e
}

// WithConfig preserves pending tool turns across auth reconciliation and config reload.
func (e CopilotExecutor) WithConfig(cfg *config.Config) *CopilotExecutor {
	e.cfg = cfg
	return &e
}

func (*CopilotExecutor) Identifier() string { return copilot.Provider }

type copilotAttemptRoute struct {
	catalog    *copilot.Catalog
	route      copilot.Route
	expiresAt  time.Time
	auto       *helps.CopilotAutoPlan
	credential string
	toolResult bool
}

func (e *CopilotExecutor) PlanRequestRoute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, countOnly bool) (cliproxyexecutor.Options, error) {
	if auth == nil {
		return opts, nil
	}
	plan, err := e.planRoute(ctx, auth, req, opts, countOnly, nil)
	if err != nil {
		return opts, err
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any, 1)
	}
	opts.Metadata[copilotRouteKey] = plan
	return opts, nil
}

func (e *CopilotExecutor) planRoute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, countOnly bool, prepare func(copilotAttemptRoute) error) (copilotAttemptRoute, error) {
	tier := copilot.ModelTier(thinking.ParseSuffix(req.Model).ModelName)
	if tier == "" {
		return e.resolveRoute(auth, req, time.Now()), nil
	}
	if err, ok := opts.Metadata[copilot.ContinuationErrorMetadataKey].(error); ok {
		return copilotAttemptRoute{}, err
	}
	if opts.Alt == "responses/compact" {
		return copilotAttemptRoute{}, statusErr{code: http.StatusBadRequest, msg: "copilot: unsupported Fusion request protocol"}
	}
	catalog := auth.ActiveCopilotCatalog(time.Now())
	if !catalog.HasTier(tier) {
		return copilotAttemptRoute{}, statusErr{code: http.StatusNotFound, msg: "copilot: Fusion tier is unavailable for this account"}
	}
	credential := copilotAutoCredential(auth)
	base, _ := auth.Metadata["base_url"].(string)
	token, _ := auth.Metadata["access_token"].(string)
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := cliproxyauth.ExplicitRequestSessionID(opts.Headers, req.Payload, opts.Metadata)
	homeMode := e.cfg != nil && e.cfg.Home.Enabled
	preview, _ := opts.Metadata[copilotRouteKey].(copilotAttemptRoute)
	var resolved copilotAttemptRoute
	err := e.auto.Plan(ctx, auth.ID, credential, sessionID, catalog, req, opts, countOnly, preview.auto, prepare != nil, homeMode, e.now, func(input copilot.AutoRequest, lookup *copilot.PlanLookup) (copilot.AutoSelection, error) {
		client := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
		finalize := func(doc *ojson.Doc) {
			helps.ApplyPayloadConfigWithRequestDoc(e.cfg, thinking.ParseSuffix(req.Model).ModelName, copilot.Provider, opts.SourceFormat.String(), "", doc, nil, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers)
		}
		var selection copilot.AutoSelection
		var errSelect error
		if tier == copilot.Balance {
			selection, errSelect = copilot.SelectAuto(ctx, client, base, token, catalog, input, e.now, finalize, lookup)
		} else {
			selection, errSelect = copilot.SelectFusion(ctx, client, base, token, catalog, input, e.now, finalize, lookup)
		}
		var status cliproxyexecutor.StatusError
		if errors.As(errSelect, &status) && copilot.IsCredentialStatus(status.StatusCode()) {
			if home := usage.HomeSelectionFromContext(ctx); home != nil {
				model := thinking.ParseSuffix(req.Model).ModelName
				home.ResultModel = model
				reporter := helps.NewExecutorUsageReporter(usage.WithHomeSelection(ctx, *home), e, model, auth)
				reporter.PublishFailure(ctx, errSelect)
			}
		}
		return selection, errSelect
	}, func(auto *helps.CopilotAutoPlan, toolResult bool) error {
		resolved = copilotAttemptRoute{auto: auto, credential: credential, toolResult: toolResult}
		if auto != nil {
			resolved.route = auto.Route()
		} else {
			// Cold token counts are estimates and do not create an Auto session.
			model, endpoint := "gpt-4.1", copilot.Chat
			switch opts.SourceFormat {
			case sdktranslator.FormatClaude:
				model, endpoint = "claude-sonnet-5", copilot.Messages
			case sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex:
				model, endpoint = "gpt-5.1-codex", copilot.Responses
			}
			resolved.route, _ = (copilot.Model{ID: model, Endpoints: []string{endpoint}}).AutoRoute(nil)
		}
		if prepare != nil {
			return prepare(resolved)
		}
		return nil
	})
	return resolved, err
}

func copilotAutoCredential(auth *cliproxyauth.Auth) string {
	base, _ := auth.Metadata["base_url"].(string)
	return fmt.Sprintf("%s\x00%d\x00%d\x00%s\x00%s", auth.ID, auth.RegistrationEpoch, auth.CredentialVersion, base, cliproxyauth.AccessTokenSHA256(auth))
}

func (e *CopilotExecutor) resolveRoute(auth *cliproxyauth.Auth, req cliproxyexecutor.Request, now time.Time) copilotAttemptRoute {
	model := strings.TrimPrefix(thinking.ParseSuffix(req.Model).ModelName, copilot.ModelPrefix)
	if e.cfg != nil && e.cfg.Home.Enabled {
		var catalog *copilot.Catalog
		if auth != nil && auth.CopilotCatalog != nil {
			catalog = auth.ActiveCopilotCatalog(now)
			if catalog == nil {
				return copilotAttemptRoute{}
			}
		}
		info, _ := cliproxyauth.ResolvedModelInfo(req)
		route, _ := catalog.HomeRoute(model, info)
		return copilotAttemptRoute{catalog: catalog, route: route, expiresAt: catalog.ExpiresAt()}
	}
	catalog := auth.ActiveCopilotCatalog(now)
	route, _ := catalog.Route(model)
	return copilotAttemptRoute{catalog: catalog, route: route, expiresAt: catalog.ExpiresAt()}
}

func (*CopilotExecutor) RequestToFormat(_ cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	plan, _ := opts.Metadata[copilotRouteKey].(copilotAttemptRoute)
	return plan.route.Format
}

func (e *CopilotExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "copilot: missing auth record"}
	}
	githubToken, _ := auth.Metadata["refresh_token"].(string)
	if githubToken == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "copilot: missing GitHub credential; sign in again"}
	}
	client := helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 30*time.Second)
	token, err := copilot.Exchange(ctx, client, githubToken)
	if err != nil {
		return nil, err
	}
	base, err := token.API()
	if err != nil {
		return nil, err
	}
	updated := auth.Clone()
	previousBase, _ := updated.Metadata["base_url"].(string)
	updated.Metadata["access_token"] = token.Value
	updated.Metadata["base_url"] = base
	updated.Metadata["expired"] = time.Unix(token.ExpiresAt, 0).UTC().Format(time.RFC3339)
	// Directory discovery runs in the service-owned Copilot queue, never in
	// the shared credential refresh workers. An origin change revokes old routes.
	if previousBase != base && updated.CopilotCatalog != nil {
		updated.CopilotCatalog = copilot.UnavailableCatalog
	}
	return updated, nil
}

// HttpRequest only sends the inference credential to the account's trusted origin.
func (e *CopilotExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	authorizedReq, errPrepare := e.prepareAuthorizedRequest(ctx, auth, req)
	if errPrepare != nil {
		return nil, errPrepare
	}
	return e.doHTTPRequest(authorizedReq.Context(), auth, authorizedReq, nil)
}

func (e *CopilotExecutor) prepareAuthorizedRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Request, error) {
	if req == nil || req.URL == nil || auth == nil {
		return nil, fmt.Errorf("copilot: missing request or auth record")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	base, _ := auth.Metadata["base_url"].(string)
	base = strings.TrimRight(base, "/")
	token, _ := auth.Metadata["access_token"].(string)
	if token == "" || !copilot.TrustedAPI(base) {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "copilot: missing usable credentials"}
	}
	if req.URL.Scheme+"://"+req.URL.Host != base || req.URL.User != nil {
		return nil, fmt.Errorf("copilot: refusing to send a credential to a different origin")
	}
	req = req.Clone(ctx)
	req.Host = ""
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

func (e *CopilotExecutor) doHTTPRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request, reporter *helps.UsageReporter) (*http.Response, error) {
	client := *helps.NewProxyAwareHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if reporter != nil {
		return reporter.TrackHTTPClient(&client).Do(req)
	}
	return client.Do(req)
}

type copilotPreparedRequest struct {
	grok                *helps.CopilotGrokResponses
	cachedToolReply     *helps.CopilotToolReply
	finishToolRetry     helps.CopilotToolFinish
	responseTranslators *sdktranslator.Registry
	route               copilot.Route
	turn                helps.CopilotTurn
	input               helps.CopilotTurnInput
	capture             *helps.CopilotChatCapture
	responsesCapture    *helps.CopilotResponsesCapture
	messagesCapture     *helps.CopilotMessagesCapture
	responsesInput      ojson.Result
	fusionInput         []byte // The publicly replayable input used for this draft.
	auto                *helps.CopilotAutoPlan
	replayLinks         *helps.CopilotTurnLinks
	replayAuth          string
	replayOpts          cliproxyexecutor.Options
	original, body      []byte
}

// Fusion Responses clients get function_call item IDs rebuilt from call_id.
// Grok restores its own tool items, so their IDs are left as restored.
func (p copilotPreparedRequest) rebuildsFunctionItemIDs(client sdktranslator.Format) bool {
	return p.auto != nil && p.grok == nil && p.route.Format == sdktranslator.FormatOpenAIResponse && client == sdktranslator.FormatOpenAIResponse
}

func (e *CopilotExecutor) prepare(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream, countOnly bool) (copilotPreparedRequest, error) {
	if auth == nil {
		return copilotPreparedRequest{}, statusErr{code: http.StatusUnauthorized, msg: "copilot: missing auth record"}
	}
	if copilot.ModelTier(thinking.ParseSuffix(req.Model).ModelName) != "" {
		var prepared copilotPreparedRequest
		_, errPlan := e.planRoute(ctx, auth, req, opts, countOnly, func(resolved copilotAttemptRoute) error {
			var err error
			var finish helps.CopilotToolFinish
			if resolved.toolResult {
				prepared.cachedToolReply, finish, err = e.auto.BeginToolRetry(ctx, resolved.auto, req, opts, stream)
				if prepared.cachedToolReply != nil || err != nil {
					return err
				}
			}
			prepared, err = e.prepareRoute(ctx, auth, req, opts, stream, countOnly, resolved)
			if err != nil && finish != nil {
				_ = finish(nil, false)
			} else {
				prepared.finishToolRetry = finish
			}
			return err
		})
		return prepared, errPlan
	}
	now := time.Now()
	// Re-resolve concrete routes against the current account allowlist.
	resolved := e.resolveRoute(auth, req, now)
	if plan, planned := opts.Metadata[copilotRouteKey].(copilotAttemptRoute); planned {
		if plan.route.Endpoint != resolved.route.Endpoint {
			return copilotPreparedRequest{}, statusErr{code: http.StatusNotFound, msg: "copilot: model route changed after refresh"}
		}
		if plan.catalog == resolved.catalog && !plan.expiresAt.IsZero() && !now.Before(plan.expiresAt) {
			return copilotPreparedRequest{}, statusErr{code: http.StatusNotFound, msg: "copilot: expired model route"}
		}
	}
	return e.prepareRoute(ctx, auth, req, opts, stream, countOnly, resolved)
}

func (e *CopilotExecutor) prepareRoute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream, countOnly bool, resolved copilotAttemptRoute) (copilotPreparedRequest, error) {
	route := resolved.route
	if route.Format == "" {
		return copilotPreparedRequest{}, statusErr{code: http.StatusNotFound, msg: "copilot: no supported endpoint for this model and account"}
	}
	baseModel := route.Info.ID
	from, to := opts.SourceFormat, route.Format
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	if from == sdktranslator.FormatOpenAIDecisions || to == sdktranslator.FormatOpenAIDecisions {
		if from != to || responseFormat != to || stream || countOnly || opts.Stream {
			return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: Decisions requires the non-streaming Decisions protocol"}
		}
		doc := ojson.NewDoc(req.Payload)
		if errSet := doc.Set("model", baseModel); errSet != nil {
			return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: invalid Decisions payload"}
		}
		original := opts.OriginalRequest
		if len(original) == 0 {
			original = req.Payload
		}
		helps.ApplyPayloadConfigWithRequestForExecutorDoc(e.cfg, e.Identifier(), baseModel, to.String(), from.String(), "", doc, original, helps.PayloadRequestedModel(opts, req.Model), helps.PayloadRequestPath(opts), opts.Headers, copilot.ModelPrefix+baseModel)
		if mode := doc.Get("stream"); mode.Exists() && mode.Type != ojson.False {
			return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: Decisions does not support streaming"}
		}
		return copilotPreparedRequest{route: route, body: doc.Bytes(), input: helps.CopilotTurnInput{Initiator: "user"}}, nil
	}
	requestTranslators := helps.CopilotTranslationRegistry(from, to)
	responseTranslators := helps.CopilotTranslationRegistry(responseFormat, to)
	hasResponse := responseTranslators.HasNonStreamResponseTransformer
	if stream {
		hasResponse = responseTranslators.HasStreamResponseTransformer
	}
	if opts.Alt == "responses/compact" || (from != to && !requestTranslators.HasRequestTransformer(from, to)) || (!countOnly && to != responseFormat && !hasResponse(responseFormat, to)) {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: unsupported request or response protocol for this model"}
	}
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	turnMode := helps.CopilotFixedModel
	if resolved.credential != "" {
		turnMode = helps.CopilotAutoInference
	}
	input := helps.ParseCopilotTurnInput(req.Payload, from, turnMode)
	working, translationOriginal := req.Payload, original
	replayAuth, replayOpts := auth.ID, opts
	if resolved.auto != nil {
		replayAuth, replayOpts = resolved.auto.ReplayOptions(opts)
		var err error
		working, err = e.auto.PrepareHistory(ctx, resolved.auto, req.Payload, from)
		if err != nil {
			return copilotPreparedRequest{}, err
		}
		if bytes.Equal(original, req.Payload) {
			translationOriginal = working
		} else if translationOriginal, err = e.auto.PrepareHistory(ctx, resolved.auto, original, from); err != nil {
			return copilotPreparedRequest{}, err
		}
	} else if (from == sdktranslator.FormatOpenAIResponse || from == sdktranslator.FormatCodex) && to != sdktranslator.FormatOpenAIResponse && ojson.GetBytesNoCopy(working, "previous_response_id").String() != "" {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: this model cannot resolve previous_response_id; resend the full conversation history without previous_response_id"}
	}
	var publicInput ojson.Result
	var fusionInput []byte
	step := resolved.auto.Step()
	if resolved.auto != nil && !countOnly && (from == sdktranslator.FormatOpenAIResponse || from == sdktranslator.FormatCodex) {
		// Record the client's Responses input before phase prompts or model-specific
		// tool schema normalization so cross-model continuations replay original schemas.
		publicInput = ojson.GetBytesNoCopy(working, "input")
	}
	if step.Role == "draft" && !countOnly {
		fusionInput = working
	}
	if step.Role == "revision" || step.Role == "repair" {
		if !publicInput.Exists() {
			publicInput = ojson.GetBytesNoCopy(working, "input")
		}
		var err error
		if bytes.Equal(working, translationOriginal) {
			working, err = resolved.auto.PhaseHistory(working, from)
			translationOriginal = working
		} else {
			working, err = resolved.auto.PhaseHistory(working, from)
			if err == nil {
				translationOriginal, err = resolved.auto.PhaseHistory(translationOriginal, from)
			}
		}
		if err != nil {
			return copilotPreparedRequest{}, err
		}
	}
	if to == sdktranslator.FormatOpenAI {
		ctx = context.WithValue(ctx, common.InlineChatToolMediaKey{}, true)
	}
	// Defer Copilot Responses integer-type normalization to the final payload
	// barrier so model rewrites in payload rules and replayable history see the
	// client's original schemas.
	deferCodexIntNorm := to == sdktranslator.FormatOpenAIResponse
	originalTo, body, updatesChanged, err := helps.TranslateCopilotRequestPair(ctx, requestTranslators, opts.Headers, e.cfg, from, to, baseModel, translationOriginal, working, stream, deferCodexIntNorm)
	if err != nil {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: err.Error()}
	}
	doc := ojson.NewDoc(body)
	if errSet := doc.Set("model", baseModel); errSet != nil {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: invalid request payload"}
	}
	thinkingReq := req
	if step.Role != "" {
		thinkingReq.Model = route.Info.ID
		if step.Effort != "" {
			thinkingReq.Model += "(" + step.Effort + ")"
		} else {
			thinking.StripThinkingFieldsDoc(doc, to.String())
			thinkingReq.Payload = thinking.StripThinkingConfig(req.Payload, from.String())
		}
	}
	if errThinking := helps.ApplyCopilotThinking(requestTranslators, doc, route, thinkingReq, opts, stream, updatesChanged); errThinking != nil {
		return copilotPreparedRequest{}, errThinking
	}
	source := ojson.ParseBytes(working)
	helps.NormalizeCopilotRequest(doc, route, from, source, stream)
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	var sourceModelIDs []string
	if (resolved.catalog != nil || resolved.credential != "") && strings.HasPrefix(req.Model, copilot.ModelPrefix) {
		sourceModelIDs = []string{thinking.ParseSuffix(req.Model).ModelName}
	}
	draft := step.Role == "draft"
	canReplay := draft || to == sdktranslator.FormatOpenAI && from != to || to == sdktranslator.FormatOpenAIResponse && from == sdktranslator.FormatOpenAI
	modelMayChange := (canReplay || route.GrokResponses) && helps.CopilotPayloadMayWrite(e.cfg, baseModel, requestedModel, from.String(), to.String(), opts.Headers, sourceModelIDs, "model")
	canReplay = canReplay && !modelMayChange
	replayLinks := e.turns
	if resolved.auto != nil && (canReplay || route.GrokResponses && !modelMayChange ||
		to == sdktranslator.FormatOpenAIResponse && from == sdktranslator.FormatClaude ||
		to == sdktranslator.FormatClaude && (from == sdktranslator.FormatOpenAI || draft)) {
		var errReplay error
		replayLinks, errReplay = e.turns.ReplayForPlan(ctx, resolved.auto, replayAuth)
		if errReplay != nil {
			return copilotPreparedRequest{}, errReplay
		}
	}
	var restored bool
	var grok *helps.CopilotGrokResponses
	var responsesCapture *helps.CopilotResponsesCapture
	if to == sdktranslator.FormatOpenAI {
		input.RelayChatToolMedia(doc)
		input.UniqueChatToolIDs(doc, from == sdktranslator.FormatClaude && baseModel == "kimi-k3")
		if canReplay {
			restored = replayLinks.RestoreChatReplay(doc, replayAuth, replayOpts, input)
		}
	}
	if to == sdktranslator.FormatOpenAIResponse {
		helps.NormalizeCopilotSystemPrompt(doc, route, from, source)
		if (draft || route.GrokResponses) && resolved.auto != nil && !publicInput.Exists() {
			// previous_response_id must expand to the public transcript on the next turn.
			publicInput = doc.Get("input")
		}
		if route.GrokResponses {
			authScope := replayAuth
			if modelMayChange {
				authScope = ""
			}
			// Private replay matches the same function names that appeared on the wire.
			grok = replayLinks.PrepareGrokResponses(doc, authScope, replayOpts)
		}
		if canReplay && from != sdktranslator.FormatClaude {
			_, restored = replayLinks.RestoreResponsesReplay(doc, replayAuth, replayOpts, ojson.Result{})
		} else if from == sdktranslator.FormatClaude && !helps.CopilotPayloadMayWrite(e.cfg, baseModel, requestedModel, from.String(), to.String(), opts.Headers, sourceModelIDs, "model", "input", "instructions", "conversation", "previous_response_id") {
			// No later payload rule can retarget this history. Bind the capture
			// to both the client transcript and the restored upstream input.
			responsesCapture, restored = replayLinks.RestoreResponsesReplay(doc, replayAuth, replayOpts, source)
			if countOnly || responseFormat != sdktranslator.FormatClaude {
				responsesCapture = nil
			}
		}
	}
	var messagesCapture *helps.CopilotMessagesCapture
	if to == sdktranslator.FormatClaude {
		if (from == sdktranslator.FormatOpenAI || draft) && !helps.CopilotPayloadMayWrite(e.cfg, baseModel, requestedModel, from.String(), to.String(), opts.Headers, sourceModelIDs, "model", "messages", "system") {
			// Derive the prefix before rolling cache breakpoints. No matching payload rule can rewrite this history.
			var chat ojson.Result
			if from == sdktranslator.FormatOpenAI {
				chat = source
			}
			messagesCapture, restored = replayLinks.PrepareMessagesReplay(doc, chat, replayAuth, replayOpts, draft)
			if countOnly || (!draft && responseFormat != sdktranslator.FormatOpenAI) {
				messagesCapture = nil
			}
		}
		if shouldEnsureCacheControlDoc(doc, false, false, req.Payload, original) {
			// Unlike Claude Code, Copilot also marks tools when a system prefix exists.
			injectToolsCacheControlDoc(doc)
			injectSystemCacheControlDoc(doc)
			injectMessagesCacheControlDoc(doc)
		}
		stripPromptCacheOptionsDoc(doc)
	}
	// Rebuild each continuation from the input before user rules. Otherwise a
	// replacement or positional filter on the stored prefix would run again.
	var responsesInput ojson.Result
	if resolved.auto != nil && !countOnly && (responseFormat == sdktranslator.FormatOpenAIResponse || responseFormat == sdktranslator.FormatCodex) {
		switch {
		case publicInput.Exists() || step.Role == "revision" || step.Role == "repair" || (draft || route.GrokResponses) && to == sdktranslator.FormatOpenAIResponse:
			responsesInput = publicInput
		case to == sdktranslator.FormatOpenAIResponse:
			responsesInput = doc.Get("input")
		case from == sdktranslator.FormatOpenAIResponse || from == sdktranslator.FormatCodex:
			responsesInput = source.Get("input")
		}
	}
	if resolved.auto != nil {
		// Fusion can select models that reject explicit sampling controls.
		_ = doc.Delete("temperature")
		_ = doc.Delete("top_p")
		_ = doc.Delete("top_k")
	}
	helps.ApplyCopilotPayloadConfigDoc(e.cfg, e.Identifier(), baseModel, to.String(), from.String(), "", doc, originalTo, requestedModel, helps.PayloadRequestPath(opts), opts.Headers, grok, sourceModelIDs...)
	if !countOnly && to == sdktranslator.FormatOpenAI && strings.HasPrefix(strings.ToLower(doc.Get("model").String()), "gemini-") {
		if count := doc.Get("tools.#").Int(); count > 512 {
			return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: fmt.Sprintf("copilot: Gemini received %d tools after translation, exceeding the limit of 512 on the Copilot Chat route; reduce enabled tools/MCP servers, or use Codex Code Mode (tool_mode=\"code_mode_only\") if supported by your client", count)}
		}
	}
	if grok != nil && grok.MissingRequiredTool(doc) {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: Grok tool_choice requires a tool that is unavailable on this route"}
	}
	if resolved.auto != nil && !countOnly && (doc.Get("model").Type != ojson.String || doc.Get("model").String() != baseModel) {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: payload rules cannot change the selected Fusion model"}
	}
	if (step.Role == "critic" || step.Role == "escalation") && doc.Get("tools.0").Exists() {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: the Fusion reviewer has no workspace tool executor"}
	}
	if restored && (doc.Get("model").Type != ojson.String || doc.Get("model").String() != baseModel) {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: private replay cannot be sent to a different model"}
	}
	if !countOnly && doc.Get("stream").Bool() != stream {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: "copilot: payload stream mode does not match the requested response mode"}
	}
	if !countOnly && !stream && to == sdktranslator.FormatClaude && route.NonStreamingOutput > 0 && doc.Get("max_tokens").Int() > int64(route.NonStreamingOutput) {
		return copilotPreparedRequest{}, statusErr{code: http.StatusBadRequest, msg: fmt.Sprintf("copilot: max_tokens exceeds this model's non-streaming limit of %d; lower max_tokens or enable streaming", route.NonStreamingOutput)}
	}
	return copilotPreparedRequest{grok: grok, responseTranslators: responseTranslators, route: route, input: input, original: original, body: doc.Bytes(), messagesCapture: messagesCapture, responsesCapture: responsesCapture, responsesInput: responsesInput, fusionInput: fusionInput, auto: resolved.auto, replayLinks: replayLinks, replayAuth: replayAuth, replayOpts: replayOpts}, nil
}

func (e *CopilotExecutor) send(ctx context.Context, auth *cliproxyauth.Auth, opts cliproxyexecutor.Options, prepared *copilotPreparedRequest, reporter *helps.UsageReporter) (*http.Response, error) {
	base, _ := auth.Metadata["base_url"].(string)
	if !copilot.TrustedAPI(base) {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "copilot: missing trusted API endpoint"}
	}
	upstreamURL := strings.TrimRight(base, "/") + prepared.route.Endpoint
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(prepared.body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	input := prepared.input
	wire := ojson.ParseBytes(prepared.body)
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	draft := prepared.auto.Step().Role == "draft"
	if prepared.route.Format == sdktranslator.FormatOpenAI && (draft || responseFormat != sdktranslator.FormatOpenAI) {
		prepared.capture = prepared.replayLinks.NewChatCapture(prepared.replayAuth, prepared.replayOpts, wire)
	}
	if prepared.route.Format == sdktranslator.FormatOpenAIResponse && (responseFormat == sdktranslator.FormatOpenAI || draft && responseFormat != sdktranslator.FormatClaude) {
		prepared.responsesCapture = prepared.replayLinks.NewResponsesCapture(prepared.replayAuth, prepared.replayOpts, wire)
	}
	if prepared.auto != nil {
		if !prepared.auto.ValidAt(e.now()) {
			return nil, copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "turn token expired; submit a new user turn"}
		}
		prepared.turn = prepared.auto.Turn()
		if token := prepared.auto.SessionToken(); token != "" {
			httpReq.Header.Set("Copilot-Session-Token", token)
		}
	} else {
		prepared.turn = e.turns.Resolve(auth.ID, input, opts, prepared.route.Format, wire)
	}
	helps.SetCopilotInferenceHeaders(httpReq.Header, prepared.route, wire, input.Initiator, prepared.turn)
	if role := prepared.auto.Step().Role; role == "critic" || role == "escalation" {
		httpReq.Header.Set("X-Interaction-Type", "conversation-agent")
		httpReq.Header.Set("X-Interaction-Id", httpReq.Header.Get("X-Client-Session-Id"))
	}
	reporter.SetUpstreamModel(prepared.route.Info.ID)
	reporter.SetTranslatedRequestMetadata(prepared.body, prepared.route.Format.String())
	authorizedReq, errPrepare := e.prepareAuthorizedRequest(ctx, auth, httpReq)
	if errPrepare != nil {
		return nil, errPrepare
	}
	authType, authValue := auth.AccountInfo()
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       upstreamURL,
		Method:    http.MethodPost,
		Headers:   authorizedReq.Header.Clone(),
		Body:      prepared.auto.Redact(prepared.body),
		Provider:  e.Identifier(),
		AuthID:    auth.ID,
		AuthLabel: auth.Label,
		AuthType:  authType,
		AuthValue: authValue,
	})
	resp, errDo := e.doHTTPRequest(authorizedReq.Context(), auth, authorizedReq, reporter)
	if errDo != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDo)
		return nil, errDo
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	body, errDecode := helps.DecodeResponseBody(resp.Body, resp.Header)
	if errDecode != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errDecode)
		return nil, statusErr{code: http.StatusBadGateway, msg: "copilot: invalid upstream content encoding"}
	}
	resp.Body = body
	resp.Header.Del("Copilot-Session-Token")
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer closeCopilotResponse(resp.Body)
		payload, errRead := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		payload = prepared.auto.Redact(payload)
		helps.AppendAPIResponseChunk(ctx, e.cfg, payload)
		if errRead != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errRead)
		}
		return nil, newOpenAICompatStatusError(resp.StatusCode, resp.Header, payload)
	}
	return resp, nil
}

func closeCopilotResponse(body io.Closer) {
	if err := body.Close(); err != nil {
		log.Debug("copilot: failed to close upstream response")
	}
}

func (e *CopilotExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	prepared, err := e.prepare(ctx, auth, req, opts, false, true)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var count int64
	if prepared.route.Format == sdktranslator.FormatClaude {
		count, err = helps.CountClaudeInputTokens(prepared.body)
	} else {
		enc, errTokenizer := helps.TokenizerForModel(prepared.route.Info.ID)
		if errTokenizer != nil {
			return cliproxyexecutor.Response{}, errTokenizer
		}
		if prepared.route.Format == sdktranslator.FormatOpenAIResponse {
			count, err = countCodexInputTokens(enc, prepared.body)
		} else {
			count, err = helps.CountOpenAIChatTokens(enc, prepared.body)
		}
	}
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var payload []byte
	switch cliproxyexecutor.ResponseFormatOrSource(opts) {
	case sdktranslator.FormatGemini:
		payload = common.GeminiTokenCountJSON(count)
	case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse:
		payload = common.ClaudeInputTokensJSON(count)
	default:
		payload = helps.BuildOpenAIUsageJSON(count)
	}
	return cliproxyexecutor.Response{Payload: payload, Headers: http.Header{"X-Cpa-Token-Count": {"estimated"}}}, nil
}
