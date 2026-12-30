// Package sound serves the experimental, account-bound Codex Sound API.
package sound

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexapps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

type Handler struct {
	manager *auth.Manager
	config  func() *config.Config
	jobs    jobStore
}

func NewHandler(manager *auth.Manager, cfg func() *config.Config) *Handler {
	return &Handler{manager: manager, config: cfg, jobs: jobStore{entries: make(map[string]job), now: time.Now}}
}

func (h *Handler) Generate(c *gin.Context) { h.serve(c, true, false) }
func (h *Handler) Retrieve(c *gin.Context) { h.serve(c, false, false) }
func (h *Handler) Content(c *gin.Context)  { h.serve(c, false, true) }

func (h *Handler) serve(c *gin.Context, create, download bool) {
	cfg := h.config()
	if cfg == nil || !cfg.CodexSound {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	caller, provider := handlers.RequestCallerScope(c), c.GetString("accessProvider")
	if caller == "" || provider == "" {
		reject(c, 401, "authentication_required", "Sound requires an authenticated caller.")
		return
	}
	if h.manager == nil || h.manager.HomeEnabled() {
		reject(c, 503, "sound_unavailable", "Sound requires local Codex OAuth credentials.")
		return
	}

	owner := provider + ":" + caller
	id := c.Param("id")
	var j job
	var body []byte
	var args *ojson.Doc
	if create {
		const limit = 64 << 10
		if maxBytes := c.GetInt64(handlers.MaxRequestBodyBytesContextKey); maxBytes <= 0 || maxBytes > limit {
			c.Set(handlers.MaxRequestBodyBytesContextKey, int64(limit))
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		var err error
		body, err = handlers.ReadRequestBody(c)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				reject(c, 413, "body_too_large", "Sound request is too large.")
			} else {
				reject(c, 400, "invalid_request", "Cannot read Sound request.")
			}
			return
		}
		j.model, args, err = generationArgs(body)
		if err != nil {
			reject(c, 400, "invalid_request", "Use model codex-sound, a prompt of 1–4000 characters, seconds from 0.1 to 180 in 0.1 steps and an optional integer seed.")
			return
		}
		id = "sound_" + uuid.NewString()
		j.owner = owner
		if !h.jobs.reserve(id, owner) {
			reject(c, 429, "sound_job_limit", "Too many recent Sound jobs.")
			return
		}
		defer h.jobs.releaseReservation(id)
	} else {
		var ok bool
		j, ok = h.jobs.lookup(id, owner)
		if !ok {
			reject(c, 404, "sound_not_found", "Sound job not found.")
			return
		}
	}

	opts := executor.Options{Headers: c.Request.Header.Clone(), SourceFormat: "openai", Metadata: map[string]any{
		executor.CallerScopeMetadataKey:    caller,
		executor.RequestPathMetadataKey:    c.Request.URL.Path,
		executor.RequestedModelMetadataKey: j.model,
	}}
	if !create {
		opts.Metadata[executor.PinnedAuthMetadataKey] = j.authID
	}

	// A stale signed URL can be renewed through the same task. Never start a
	// replacement generation, even when the outcome of the first call is unknown.
	if download && j.wavURL != "" {
		err := h.download(c, cfg, j)
		if !errors.Is(err, errExpiredLink) || j.taskID == "" {
			if err != nil {
				writeFailure(c, err)
			}
			return
		}
		j.wavURL = ""
	}
	if j.wavURL == "" {
		if err := h.execute(c, cfg, &j, opts, body, args); err != nil {
			writeFailure(c, err)
			return
		}
		h.jobs.save(id, j)
	}
	if download && j.wavURL != "" {
		if err := h.download(c, cfg, j); err != nil {
			writeFailure(c, err)
		}
		return
	}
	path := "/v1/audio/generations/" + id
	c.Header("Location", path)
	if j.wavURL == "" {
		c.Header("Retry-After", "5")
		c.JSON(http.StatusAccepted, gin.H{"id": id, "model": j.model, "status": "pending"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "model": j.model, "status": "completed", "content_url": path + "/content"})
}

var (
	errNoCredential = errors.New("no eligible Sound credential")
	errExpiredLink  = errors.New("expired Sound download link")
	errDownload     = errors.New("invalid Sound download")
)

// Only discovery may try another credential. No user prompt is sent during
// discovery. Once tools/call starts every exit is final for this request.
func (h *Handler) execute(c *gin.Context, cfg *config.Config, j *job, opts executor.Options, body []byte, args *ojson.Doc) error {
	ctx := auth.WithCodexExtraUserAgentsIfUnset(context.WithValue(c.Request.Context(), "gin", c), cfg.Client.Codex.ExtraUserAgents)
	tool := generateTool
	if args == nil {
		tool = resultTool
		args = ojson.NewDocString(`{}`)
		if j.taskID == "" || args.Set("task_id", j.taskID) != nil {
			return errBadResult
		}
	}
	tried := make(map[string]struct{})
	unavailable := errNoCredential
	limit := h.manager.MaxRetryCredentials()
	for attempts := 0; limit <= 0 || attempts < limit; {
		if err := ctx.Err(); err != nil {
			return err
		}
		a, err := h.manager.SelectCodexSoundAuth(ctx, j.model, cfg.ForceModelPrefix, cfg.OAuthExcludedModels["codex"], opts, tried)
		if err != nil || a == nil || a.ID == "" {
			return unavailable
		}
		if _, seen := tried[a.ID]; seen {
			return unavailable
		}
		tried[a.ID] = struct{}{}
		client, ok := h.client(ctx, cfg, a, opts.Headers, *j)
		if !ok {
			continue
		}
		attempts++
		session, uri, err := discover(ctx, client, tool)
		if errors.Is(err, codexapps.StatusError(http.StatusUnauthorized)) {
			if refreshed, ok := h.manager.RefreshAfterUnauthorized(ctx, a, err, false, opts.Headers); ok {
				replacement, valid := h.client(ctx, cfg, refreshed, opts.Headers, *j)
				if !valid || refreshed.ID != a.ID || replacement.AccountID != client.AccountID {
					return errNoCredential
				}
				a, client = refreshed, replacement
				session, uri, err = discover(ctx, client, tool)
			}
		}
		if err != nil {
			if j.authID == "" && (errors.Is(err, codexapps.StatusError(http.StatusForbidden)) || errors.Is(err, codexapps.StatusError(http.StatusUnauthorized))) {
				unavailable = err
				continue
			}
			return err
		}
		defer session.Close(ctx)
		logging.SetGinCPATraceID(c, a.EnsureIndex())
		finalize := helps.NewPayloadFinalizer(cfg, "codex", auth.CodexSoundModel, "codex-sound", "", body, executor.Request{Model: j.model}, opts, a)
		finalize.FinalizeDoc(args)
		if tool == resultTool {
			task := args.Get("task_id")
			if task.Type != ojson.String || task.String() != j.taskID {
				return errInvalidArgs
			}
		} else if !validGeneration(args) || args.Get("retry_task_id").Exists() {
			return errInvalidArgs
		}
		raw, err := session.Call(ctx, tool, uri, args)
		if err != nil {
			return err
		}
		out, err := parseResult(raw, j.taskID)
		if err != nil {
			return err
		}
		j.authID, j.accountID, j.result = a.ID, client.AccountID, out
		return nil
	}
	return unavailable
}

func (h *Handler) client(ctx context.Context, cfg *config.Config, a *auth.Auth, headers http.Header, j job) (codexapps.Client, bool) {
	token, account, ok := auth.CodexSoundCredentials(ctx, a, headers, j.model, cfg.ForceModelPrefix, cfg.OAuthExcludedModels["codex"])
	if !ok || (j.authID != "" && (a.ID != j.authID || account != j.accountID)) {
		return codexapps.Client{}, false
	}
	client := helps.NewUtlsHTTPClient(h.manager.WithAuthTransport(ctx, a), cfg, a, 0)
	return codexapps.Client{Client: client, Token: token, AccountID: account}, true
}

func discover(ctx context.Context, client codexapps.Client, tool string) (*codexapps.Session, string, error) {
	s, err := client.Open(ctx)
	if err != nil {
		return nil, "", err
	}
	uri, found, err := s.FindTool(ctx, tool)
	if err != nil || !found {
		s.Close(ctx)
		if err == nil {
			err = codexapps.StatusError(http.StatusForbidden)
		}
		return nil, "", err
	}
	return s, uri, nil
}

// Download from the validated storage host with a fresh, unauthenticated GET.
// Stream at most the announced size, without buffering a complete WAV in RAM.
func (h *Handler) download(c *gin.Context, cfg *config.Config, j job) error {
	ctx := auth.WithCodexExtraUserAgentsIfUnset(c.Request.Context(), cfg.Client.Codex.ExtraUserAgents)
	a, ok := h.manager.GetByID(j.authID)
	if !ok {
		return errNoCredential
	}
	client, ok := h.client(ctx, cfg, a, c.Request.Header, j)
	if !ok {
		return errNoCredential
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.wavURL, nil)
	if err != nil {
		return errDownload
	}
	resp, err := client.HTTPClient().Do(req)
	if err != nil {
		return errDownload
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Warn("codex sound: failed to close WAV response")
		}
	}()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		return errExpiredLink
	}
	if resp.StatusCode != http.StatusOK || (resp.ContentLength >= 0 && resp.ContentLength != j.size) {
		return errDownload
	}
	var header [12]byte
	if _, err = io.ReadFull(resp.Body, header[:]); err != nil || string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return errDownload
	}
	c.Header("Content-Type", "audio/wav")
	c.Header("Content-Length", strconv.FormatInt(j.size, 10))
	c.Header("Content-Disposition", `attachment; filename="sound.wav"`)
	c.Header("X-Content-Type-Options", "nosniff")
	if _, err = c.Writer.Write(header[:]); err == nil {
		if _, err = io.CopyN(c.Writer, resp.Body, j.size-int64(len(header))); err != nil && ctx.Err() == nil {
			log.Warn("codex sound: incomplete WAV transfer")
		}
	}
	return nil
}

func writeFailure(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errDownload), errors.Is(err, errExpiredLink):
		reject(c, 502, "sound_download_failed", "Unable to download the generated WAV.")
	case errors.Is(err, errNoCredential), errors.Is(err, codexapps.StatusError(http.StatusUnauthorized)):
		reject(c, 503, "sound_unavailable", "No eligible local Codex OAuth account is available for Sound.")
	case errors.Is(err, errBlocked):
		reject(c, 400, "content_policy_violation", "Sound blocked this request.")
	case errors.Is(err, errInvalidArgs):
		reject(c, 400, "invalid_payload", "The configured payload is invalid for this Sound operation.")
	case errors.Is(err, codexapps.StatusError(http.StatusForbidden)):
		reject(c, 403, "sound_access_denied", "Sound is unavailable for the selected account or workspace.")
	case errors.Is(err, codexapps.StatusError(http.StatusTooManyRequests)):
		reject(c, 429, "sound_rate_limit", "Sound usage limit reached.")
	case errors.Is(err, codexapps.StatusError(http.StatusNotFound)):
		reject(c, 404, "sound_not_found", "Sound resource not found.")
	default:
		reject(c, 502, "sound_upstream_error", "Sound did not return a usable result. Generation may have started. Do not automatically resubmit.")
	}
}

func reject(c *gin.Context, status int, code, message string) {
	c.Header("X-Should-Retry", "false")
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"code": code, "message": message, "type": "sound_error", "retryable": false}})
}
