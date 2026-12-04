package wsrelay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// HTTPRequest represents a proxied HTTP request delivered to websocket clients.
type HTTPRequest struct {
	Method  string
	URL     string
	Headers http.Header
	Body    []byte
}

// HTTPResponse captures the response relayed back from websocket clients.
// StreamBody retains previously streamed chunk bytes when a terminal
// MessageTypeHTTPResp arrives with its own non-empty Body (for example, an error payload).
type HTTPResponse struct {
	Status     int
	Headers    http.Header
	Body       []byte
	StreamBody []byte
}

// StreamEvent represents a streaming response event from clients.
type StreamEvent struct {
	Type    string
	Payload []byte
	Status  int
	Headers http.Header
	Err     error
}

// NonStream executes a non-streaming HTTP request using the websocket provider.
// When an error occurs after streaming chunks have already been received, the
// accumulated partial HTTPResponse is returned alongside the error so callers
// can inspect already-delivered response metadata such as token usage.
func (m *Manager) NonStream(ctx context.Context, provider string, req *HTTPRequest) (*HTTPResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("wsrelay: request is nil")
	}
	msg := Message{ID: uuid.NewString(), Type: MessageTypeHTTPReq, Payload: encodeRequest(req)}
	respCh, err := m.Send(ctx, provider, msg)
	if err != nil {
		return nil, err
	}
	return consumeNonStreamChannel(ctx, respCh)
}

func consumeNonStreamChannel(ctx context.Context, respCh <-chan Message) (*HTTPResponse, error) {
	var (
		streamMode bool
		streamResp *HTTPResponse
		streamBody bytes.Buffer
	)
	buildStreamResp := func() *HTTPResponse {
		if streamResp == nil {
			streamResp = &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
		} else if streamResp.Headers == nil {
			streamResp.Headers = make(http.Header)
		}
		streamResp.Body = append(streamResp.Body[:0], streamBody.Bytes()...)
		return streamResp
	}
	partialStreamResp := func() *HTTPResponse {
		if !streamMode || streamBody.Len() == 0 {
			return nil
		}
		return buildStreamResp()
	}
	consumeStreamMsg := func(msg Message) {
		switch msg.Type {
		case MessageTypeStreamStart:
			streamMode = true
			streamResp = decodeResponse(msg.Payload)
			if streamResp.Headers == nil {
				streamResp.Headers = make(http.Header)
			}
			streamBody.Reset()
		case MessageTypeStreamChunk:
			if !streamMode {
				streamMode = true
				streamResp = &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
			}
			if chunk := decodeChunk(msg.Payload); len(chunk) > 0 {
				streamBody.Write(chunk)
			}
		case MessageTypeHTTPResp:
			resp := decodeResponse(msg.Payload)
			if len(resp.Body) > 0 && streamBody.Len() == 0 {
				streamMode = true
				streamResp = resp
				streamBody.Reset()
				streamBody.Write(resp.Body)
			}
		}
	}
	drainBuffered := func() {
		for {
			select {
			case bufferedMsg, ok := <-respCh:
				if !ok {
					return
				}
				consumeStreamMsg(bufferedMsg)
			default:
				return
			}
		}
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	for {
		select {
		case <-ctxDone:
			drainBuffered()
			return partialStreamResp(), ctx.Err()
		case msg, ok := <-respCh:
			if !ok {
				if ctx != nil && ctx.Err() != nil {
					return partialStreamResp(), ctx.Err()
				}
				if streamMode {
					return buildStreamResp(), nil
				}
				return nil, errors.New("wsrelay: connection closed during response")
			}
			switch msg.Type {
			case MessageTypeHTTPResp:
				resp := decodeResponse(msg.Payload)
				if streamMode && streamBody.Len() > 0 {
					if len(resp.Body) == 0 {
						resp.Body = append(resp.Body[:0], streamBody.Bytes()...)
					} else {
						resp.StreamBody = append([]byte(nil), streamBody.Bytes()...)
					}
				}
				return resp, nil
			case MessageTypeError:
				return partialStreamResp(), decodeError(msg.Payload)
			case MessageTypeStreamStart, MessageTypeStreamChunk:
				consumeStreamMsg(msg)
			case MessageTypeStreamEnd:
				if !streamMode {
					return &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}, nil
				}
				return buildStreamResp(), nil
			default:
			}
		}
	}
}

// Stream executes a streaming HTTP request and returns channel with stream events.
func (m *Manager) Stream(ctx context.Context, provider string, req *HTTPRequest) (<-chan StreamEvent, error) {
	if req == nil {
		return nil, fmt.Errorf("wsrelay: request is nil")
	}
	msg := Message{ID: uuid.NewString(), Type: MessageTypeHTTPReq, Payload: encodeRequest(req)}
	respCh, err := m.Send(ctx, provider, msg)
	if err != nil {
		return nil, err
	}
	out := make(chan StreamEvent, pendingChannelBuffer)
	go func() {
		defer close(out)
		defer func() {
			// Pop at most one buffered message on early exit so any deferred
			// terminal error sender waiting on a full respCh unblocks promptly.
			select {
			case <-respCh:
			default:
			}
		}()
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		send := func(ev StreamEvent) bool {
			select {
			case out <- ev:
				return true
			default:
			}
			select {
			case <-ctxDone:
				return false
			case out <- ev:
				return true
			}
		}
		drainBuffered := func() {
			for {
				select {
				case bufferedMsg, ok := <-respCh:
					if !ok {
						return
					}
					var ev StreamEvent
					switch bufferedMsg.Type {
					case MessageTypeStreamStart:
						resp := decodeResponse(bufferedMsg.Payload)
						ev = StreamEvent{Type: MessageTypeStreamStart, Status: resp.Status, Headers: resp.Headers}
					case MessageTypeStreamChunk:
						ev = StreamEvent{Type: MessageTypeStreamChunk, Payload: decodeChunk(bufferedMsg.Payload)}
					case MessageTypeHTTPResp:
						resp := decodeResponse(bufferedMsg.Payload)
						ev = StreamEvent{Type: MessageTypeHTTPResp, Status: resp.Status, Headers: resp.Headers, Payload: resp.Body}
					case MessageTypeError:
						ev = StreamEvent{Type: MessageTypeError, Err: decodeError(bufferedMsg.Payload)}
					case MessageTypeStreamEnd:
						ev = StreamEvent{Type: MessageTypeStreamEnd}
					default:
						continue
					}
					select {
					case out <- ev:
					default:
						return
					}
					if bufferedMsg.Type == MessageTypeHTTPResp || bufferedMsg.Type == MessageTypeError || bufferedMsg.Type == MessageTypeStreamEnd {
						return
					}
				default:
					return
				}
			}
		}
		for {
			select {
			case <-ctxDone:
				drainBuffered()
				return
			case msg, ok := <-respCh:
				if !ok {
					_ = send(StreamEvent{Err: errors.New("wsrelay: stream closed")})
					return
				}
				switch msg.Type {
				case MessageTypeStreamStart:
					resp := decodeResponse(msg.Payload)
					if okSend := send(StreamEvent{Type: MessageTypeStreamStart, Status: resp.Status, Headers: resp.Headers}); !okSend {
						return
					}
				case MessageTypeStreamChunk:
					chunk := decodeChunk(msg.Payload)
					if okSend := send(StreamEvent{Type: MessageTypeStreamChunk, Payload: chunk}); !okSend {
						return
					}
				case MessageTypeStreamEnd:
					_ = send(StreamEvent{Type: MessageTypeStreamEnd})
					return
				case MessageTypeError:
					_ = send(StreamEvent{Type: MessageTypeError, Err: decodeError(msg.Payload)})
					return
				case MessageTypeHTTPResp:
					resp := decodeResponse(msg.Payload)
					_ = send(StreamEvent{Type: MessageTypeHTTPResp, Status: resp.Status, Headers: resp.Headers, Payload: resp.Body})
					return
				default:
				}
			}
		}
	}()
	return out, nil
}

func encodeRequest(req *HTTPRequest) map[string]any {
	headers := make(map[string]any, len(req.Headers))
	for key, values := range req.Headers {
		copyValues := make([]string, len(values))
		copy(copyValues, values)
		headers[key] = copyValues
	}
	return map[string]any{
		"method":  req.Method,
		"url":     req.URL,
		"headers": headers,
		"body":    string(req.Body),
		"sent_at": time.Now().UTC().Format(time.RFC3339Nano),
	}
}

func decodeResponse(payload map[string]any) *HTTPResponse {
	if payload == nil {
		return &HTTPResponse{Status: http.StatusBadGateway, Headers: make(http.Header)}
	}
	resp := &HTTPResponse{Status: http.StatusOK, Headers: make(http.Header)}
	if status, ok := payload["status"].(float64); ok {
		resp.Status = int(status)
	}
	if headers, ok := payload["headers"].(map[string]any); ok {
		for key, raw := range headers {
			switch v := raw.(type) {
			case []any:
				for _, item := range v {
					if str, ok := item.(string); ok {
						resp.Headers.Add(key, str)
					}
				}
			case []string:
				for _, str := range v {
					resp.Headers.Add(key, str)
				}
			case string:
				resp.Headers.Set(key, v)
			}
		}
	}
	if body, ok := payload["body"].(string); ok {
		resp.Body = []byte(body)
	}
	return resp
}

func decodeChunk(payload map[string]any) []byte {
	if payload == nil {
		return nil
	}
	if data, ok := payload["data"].(string); ok {
		return []byte(data)
	}
	return nil
}

func decodeError(payload map[string]any) error {
	if payload == nil {
		return errors.New("wsrelay: unknown error")
	}
	message, _ := payload["error"].(string)
	status := 0
	if v, ok := payload["status"].(float64); ok {
		status = int(v)
	}
	if message == "" {
		message = "wsrelay: upstream error"
	}
	return fmt.Errorf("%s (status=%d)", message, status)
}
