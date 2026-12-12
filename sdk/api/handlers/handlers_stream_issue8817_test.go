package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue8817StreamTruncatedMarkerErr struct{}

func (issue8817StreamTruncatedMarkerErr) Error() string           { return "upstream stream ended early" }
func (issue8817StreamTruncatedMarkerErr) StatusCode() int         { return http.StatusBadGateway }
func (issue8817StreamTruncatedMarkerErr) IsStreamTruncated() bool { return true }

type issue8817TOSPoolPausedMarkerErr struct{}

func (issue8817TOSPoolPausedMarkerErr) Error() string {
	return "antigravity pool paused after TOS_VIOLATION"
}
func (issue8817TOSPoolPausedMarkerErr) StatusCode() int                  { return http.StatusServiceUnavailable }
func (issue8817TOSPoolPausedMarkerErr) IsAntigravityTOSPoolPaused() bool { return true }

type issue8817UnclassifiedUnauthorizedMarkerErr struct{}

func (issue8817UnclassifiedUnauthorizedMarkerErr) Error() string                    { return "unclassified 401" }
func (issue8817UnclassifiedUnauthorizedMarkerErr) StatusCode() int                  { return http.StatusUnauthorized }
func (issue8817UnclassifiedUnauthorizedMarkerErr) IsUnclassifiedUnauthorized() bool { return true }

func TestIssue8817_BootstrapRetryBlockedForTerminalAndNonReplayableStreamErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "terminal_auth_error",
			err: coreauth.NewTerminalAuthError(&coreauth.Error{
				Code:       "auth_unavailable",
				Message:    "no auth available",
				Retryable:  false,
				HTTPStatus: http.StatusServiceUnavailable,
			}, errors.New("token refresh failed with status 401")),
		},
		{
			name: "stream_truncated_error_code",
			err: &coreauth.Error{
				Code:       coreauth.ErrorCodeStreamTruncated,
				Message:    "stream ended without terminal frame",
				HTTPStatus: http.StatusBadGateway,
			},
		},
		{
			name: "stream_truncated_interface_marker",
			err:  issue8817StreamTruncatedMarkerErr{},
		},
		{
			name: "antigravity_tos_pool_paused_error_code",
			err: &coreauth.Error{
				Code:       coreauth.ErrorCodeAntigravityTOSPoolPaused,
				Message:    "antigravity pool paused after TOS_VIOLATION",
				HTTPStatus: http.StatusServiceUnavailable,
			},
		},
		{
			name: "antigravity_tos_pool_paused_interface_marker",
			err:  issue8817TOSPoolPausedMarkerErr{},
		},
		{
			name: "unclassified_unauthorized_error_code",
			err: &coreauth.Error{
				Code:       coreauth.ErrorCodeUnclassifiedUnauthorized,
				Message:    "unclassified unauthorized body",
				HTTPStatus: http.StatusUnauthorized,
			},
		},
		{
			name: "unclassified_unauthorized_interface_marker",
			err:  issue8817UnclassifiedUnauthorizedMarkerErr{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executor := &bootstrapStreamExecutor{stream: func(_ context.Context, call int) (*coreexecutor.StreamResult, error) {
				chunks := make(chan coreexecutor.StreamChunk, 2)
				if call == 1 {
					// Emit an incomplete Responses SSE fragment so readStreamBootstrap returns
					// the stream and handlers_stream.go receives tc.err via readInitialStreamChunks.
					chunks <- coreexecutor.StreamChunk{Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",")}
					chunks <- coreexecutor.StreamChunk{Err: tc.err}
				} else {
					chunks <- coreexecutor.StreamChunk{Payload: []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")}
				}
				close(chunks)
				return &coreexecutor.StreamResult{Chunks: chunks}, nil
			}}
			handler, _ := registerBootstrapExecutor(t, executor)

			dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(
				context.Background(),
				"openai-response",
				"bootstrap-model",
				[]byte(`{"model":"bootstrap-model"}`),
				"",
			)
			var gotData []byte
			if dataChan != nil {
				for chunk := range dataChan {
					gotData = append(gotData, chunk...)
				}
			}
			var gotErr *interfaces.ErrorMessage
			for msg := range errChan {
				if msg != nil {
					gotErr = msg
				}
			}
			if executor.Calls() != 1 {
				t.Fatalf("executor.Calls() = %d, want 1 (bootstrap retry must not replay %s)", executor.Calls(), tc.name)
			}
			if len(gotData) != 0 {
				t.Fatalf("dataChan emitted %q, want empty", string(gotData))
			}
			if gotErr == nil {
				t.Fatalf("errChan delivered nil error, want %s error", tc.name)
			}
		})
	}
}
