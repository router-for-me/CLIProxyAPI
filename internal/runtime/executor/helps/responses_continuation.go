package helps

import (
	"context"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const responsesFullReplayRequiredBody = `{"error":{"message":"previous_response_id is not supported for this model over HTTP; resend the full conversation input without previous_response_id","type":"invalid_request_error","code":"full_replay_required","param":"previous_response_id"}}`

// ResponsesFullReplayRequiredError rejects an OpenAI Responses continuation
// that the selected executor cannot forward. Its message is the complete
// client-visible error body, so code and param survive rendering. The request,
// not the credential, is at fault: it must not cool down or rotate credentials.
type ResponsesFullReplayRequiredError struct{}

func (ResponsesFullReplayRequiredError) Error() string         { return responsesFullReplayRequiredBody }
func (ResponsesFullReplayRequiredError) StatusCode() int       { return http.StatusBadRequest }
func (ResponsesFullReplayRequiredError) IsRequestScoped() bool { return true }

// RejectUnforwardedResponsesContinuation rejects an OpenAI Responses request
// that names previous_response_id on a route that would drop it. Executors
// call it with the payload they are about to translate, after every
// interceptor has run.
//
// A downstream WebSocket turn reaching this point is being served over HTTP
// (for example an auto executor's HTTP fallback); the WebSocket handler strips
// the pointer from the turns it merges into full history, so a remaining
// pointer means the history is missing. Such turns get the WebSocket replay
// contract, which keeps the socket open; HTTP requests get
// ResponsesFullReplayRequiredError.
func RejectUnforwardedResponsesContinuation(ctx context.Context, opts cliproxyexecutor.Options, payload []byte) error {
	if opts.SourceFormat != sdktranslator.FormatOpenAIResponse {
		return nil
	}
	if strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String()) == "" {
		return nil
	}
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return &cliproxyexecutor.UpstreamWebsocketTurnError{
			FullContextRequired: true,
			EventID:             strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String())),
		}
	}
	return ResponsesFullReplayRequiredError{}
}
