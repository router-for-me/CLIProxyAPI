package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

const modelID = "vibe-code"

type agentPrompter interface {
	prompt(context.Context, string, func(string) error) (agentReply, error)
}

type openAIHandler struct {
	token string
	agent agentPrompter
	slots chan struct{}
}

type chatRequest struct {
	Model         string        `json:"model"`
	Messages      []chatMessage `json:"messages"`
	Stream        bool          `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type chatMessage struct {
	Role         string            `json:"role"`
	Name         string            `json:"name,omitempty"`
	Content      json.RawMessage   `json:"content"`
	ToolCalls    []json.RawMessage `json:"tool_calls"`
	FunctionCall *json.RawMessage  `json:"function_call"`
}

type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

type completion struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Created int64            `json:"created"`
	Model   string           `json:"model"`
	Choices []map[string]any `json:"choices"`
	Usage   map[string]any   `json:"usage,omitempty"`
}

func (h *openAIHandler) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": modelID, "object": "model", "created": 0, "owned_by": "mistral"},
			},
		})
	})
	mux.HandleFunc("POST /v1/chat/completions", h.chat)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		kind, supplied, _ := strings.Cut(req.Header.Get("Authorization"), " ")
		if !strings.EqualFold(kind, "Bearer") || subtle.ConstantTimeCompare([]byte(supplied), []byte(h.token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, apiError{"A valid Vibe bridge token is required", "invalid_request_error", "invalid_api_key"})
			return
		}
		mux.ServeHTTP(w, req)
	})
}

func (h *openAIHandler) chat(w http.ResponseWriter, req *http.Request) {
	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, invalidRequest("Content-Type must be application/json"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 4<<20))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, invalidRequest("Request body exceeds 4 MiB"))
		} else {
			writeError(w, http.StatusBadRequest, invalidRequest("Could not read the request body"))
		}
		return
	}
	request, prompt, err := parseChatRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, invalidRequest(err.Error()))
		return
	}
	if request.Model != modelID {
		writeError(w, http.StatusNotFound, apiError{"The Vibe bridge model is vibe-code", "invalid_request_error", "model_not_found"})
		return
	}

	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		writeError(w, http.StatusTooManyRequests, apiError{"The Vibe bridge is handling its maximum number of concurrent requests", "rate_limit_error", "bridge_busy"})
		return
	}

	response := completion{
		ID: "chatcmpl-" + uuid.NewString(), Object: "chat.completion", Created: time.Now().Unix(), Model: modelID,
	}
	if request.Stream {
		h.stream(w, req.Context(), prompt, request.StreamOptions.IncludeUsage, response)
		return
	}
	var text strings.Builder
	reply, err := h.agent.prompt(req.Context(), prompt, func(delta string) error {
		_, errWrite := text.WriteString(delta)
		return errWrite
	})
	finish, err := finishReason(reply, err)
	if err != nil {
		status, problem := agentFailure(err)
		writeError(w, status, problem)
		return
	}
	response.Choices = []map[string]any{{
		"index": 0, "message": map[string]string{"role": "assistant", "content": text.String()}, "finish_reason": finish,
	}}
	response.Usage = openAIUsage(reply.Usage)
	writeJSON(w, http.StatusOK, response)
}

func (h *openAIHandler) stream(w http.ResponseWriter, ctx context.Context, prompt string, includeUsage bool, chunk completion) {
	chunk.Object = "chat.completion.chunk"
	started := false
	controller := http.NewResponseController(w)
	event := func(value any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
			return err
		}
		return controller.Flush()
	}
	choice := func(delta map[string]string, finish any) error {
		chunk.Choices = []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}
		return event(chunk)
	}
	start := func() error {
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		return choice(map[string]string{"role": "assistant"}, nil)
	}
	reply, err := h.agent.prompt(ctx, prompt, func(delta string) error {
		if !started {
			if errStart := start(); errStart != nil {
				return errStart
			}
		}
		return choice(map[string]string{"content": delta}, nil)
	})
	finish, err := finishReason(reply, err)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		status, problem := agentFailure(err)
		if started {
			_ = event(map[string]apiError{"error": problem})
		} else {
			writeError(w, status, problem)
		}
		return
	}
	if !started && start() != nil {
		return
	}
	if choice(map[string]string{}, finish) != nil {
		return
	}
	if includeUsage && reply.Usage != nil {
		chunk.Choices = []map[string]any{}
		chunk.Usage = openAIUsage(reply.Usage)
		if event(chunk) != nil {
			return
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = controller.Flush()
}

func finishReason(reply agentReply, err error) (string, error) {
	if err != nil {
		return "", err
	}
	switch reply.StopReason {
	case "end_turn", "refusal":
		return "stop", nil
	case "max_tokens", "max_turn_requests":
		return "length", nil
	default:
		return "", errors.New("Vibe did not complete the prompt turn")
	}
}

func openAIUsage(usage *agentUsage) map[string]any {
	if usage == nil {
		return nil
	}
	converted := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      usage.TotalTokens,
	}
	if usage.CachedReadTokens > 0 {
		converted["prompt_tokens_details"] = map[string]int{"cached_tokens": usage.CachedReadTokens}
	}
	return converted
}

func agentFailure(err error) (int, apiError) {
	var rpc *acpError
	if errors.As(err, &rpc) {
		switch rpc.Code {
		case -32000:
			return http.StatusBadGateway, apiError{"Sign in with your Mistral account in the official Vibe CLI first", "server_error", "vibe_auth_required"}
		case -31001:
			if rpc.Data.Reason == "usage_limit" {
				return http.StatusTooManyRequests, apiError{"The Vibe allowance is exhausted", "insufficient_quota", "insufficient_quota"}
			}
			return http.StatusTooManyRequests, apiError{"Vibe is rate limited", "rate_limit_error", "rate_limit_exceeded"}
		case -31004:
			return http.StatusBadRequest, apiError{"The conversation exceeds the Vibe model's context window", "invalid_request_error", "context_length_exceeded"}
		}
	}
	return http.StatusBadGateway, apiError{"The Vibe ACP agent could not complete the request", "server_error", "vibe_agent_error"}
}

func invalidRequest(message string) apiError {
	return apiError{message, "invalid_request_error", "invalid_request"}
}

func writeError(w http.ResponseWriter, status int, problem apiError) {
	writeJSON(w, status, map[string]apiError{"error": problem})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
