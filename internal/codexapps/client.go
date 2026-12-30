// Package codexapps implements the ChatGPT-hosted Codex Apps MCP transport.
package codexapps

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

const (
	URL                 = "https://chatgpt.com/backend-api/ps/mcp"
	maxMCPResponseBytes = 64 << 20
	maxErrorBodyBytes   = 512
	mcpProtocolVersion  = "2025-06-18"
	mcpClientName       = "codex-mcp-client"
	mcpClientVersion    = "0.177.4"
	productSKU          = "codex"
	originator          = "codex_cli_rs"
)

// Client is bound to a single Codex OAuth identity.
type Client struct {
	Client    *http.Client
	Token     string
	AccountID string
}

// StatusError deliberately omits upstream bodies and signed resource URLs.
type StatusError int

func (e StatusError) StatusCode() int { return int(e) }
func (e StatusError) Error() string   { return fmt.Sprintf("Codex Apps HTTP status %d", e) }

// HTTPClient never follows redirects, so credentials and signed URLs cannot leak to another origin.
func (r Client) HTTPClient() *http.Client {
	client := http.Client{}
	if r.Client != nil {
		client = *r.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func (r Client) SetAuthHeaders(header http.Header) {
	header.Set("Authorization", "Bearer "+strings.TrimSpace(r.Token))
	if accountID := strings.TrimSpace(r.AccountID); accountID != "" {
		header.Set("ChatGPT-Account-ID", accountID)
	}
}

// Open creates a single-use session. The caller must close it with the original context.
func (r Client) Open(ctx context.Context) (*Session, error) {
	if strings.TrimSpace(r.Token) == "" || strings.TrimSpace(r.AccountID) == "" {
		return nil, errors.New("codexapps: missing OAuth identity")
	}
	s := &Session{remote: r, client: r.HTTPClient()}
	if err := s.initialize(ctx); err != nil {
		s.Close(ctx)
		return nil, err
	}
	return s, nil
}

// FindTool checks entitlement before a potentially billable call. Only the
// selected tool's routing metadata is retained from the account's catalog.
func (s *Session) FindTool(ctx context.Context, name string) (uri string, found bool, err error) {
	var cursor string
	for page := 0; page < 32; page++ {
		req := ojson.NewDocString(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		if cursor != "" {
			if err := req.Set("params.cursor", cursor); err != nil {
				return "", false, err
			}
		}
		result, err := s.request(ctx, req.Bytes(), "2")
		if err != nil {
			return "", false, err
		}
		tools := ojson.GetBytesNoCopy(result, "tools")
		if !tools.IsArray() {
			return "", false, errors.New("codexapps: invalid tools/list response")
		}
		for _, tool := range tools.Array() {
			if tool.Get("name").String() == name {
				return tool.Get("_meta._codex_apps.resource_uri").String(), true, nil
			}
		}
		next := ojson.GetBytes(result, "nextCursor").String()
		if next == "" {
			return "", false, nil
		}
		if next == cursor {
			break
		}
		cursor = next
	}
	return "", false, errors.New("codexapps: incomplete tool catalog")
}

// Call frames finalized arguments. Never replay a tool call on transport errors.
func (s *Session) Call(ctx context.Context, name, resourceURI string, args *ojson.Doc) ([]byte, error) {
	call := ojson.NewDocString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`)
	if err := call.Set("params.name", name); err != nil {
		return nil, err
	}
	if resourceURI != "" {
		if err := setAll(call,
			"params._meta._codex_apps.resource_uri", resourceURI,
			"params._meta._codex_apps.contains_mcp_source", true,
			"params._meta._codex_apps.call_id", "call_"+uuid.NewString(),
		); err != nil {
			return nil, err
		}
	}
	if err := call.SetRawBytes("params.arguments", args.Bytes()); err != nil {
		return nil, err
	}

	return s.request(ctx, call.Bytes(), "1")
}

func closeBody(resp *http.Response) {
	if err := resp.Body.Close(); err != nil {
		log.Warn("codexapps: failed to close response body")
	}
}

type Session struct {
	remote    Client
	client    *http.Client
	sessionID string
	protocol  string
}

func (s *Session) initialize(ctx context.Context) error {
	init := ojson.NewDocString(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"capabilities":{}}}`)
	if err := setAll(init,
		"params.protocolVersion", mcpProtocolVersion,
		"params.clientInfo.name", mcpClientName,
		"params.clientInfo.title", "Codex",
		"params.clientInfo.version", mcpClientVersion,
	); err != nil {
		return err
	}
	result, err := s.request(ctx, init.Bytes(), "0")
	if err != nil {
		return err
	}
	s.protocol = ojson.GetBytes(result, "protocolVersion").String()
	if s.protocol == "" {
		return errors.New("codexapps: MCP initialize response has no protocolVersion")
	}
	_, err = s.post(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "")
	return err
}

// request posts one JSON-RPC request and returns its result.
func (s *Session) request(ctx context.Context, body []byte, id string) ([]byte, error) {
	message, err := s.post(ctx, body, id)
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, errors.New("codexapps: MCP server accepted a request without a response")
	}
	if rpcErr := ojson.GetBytes(message, "error"); rpcErr.Exists() {
		return nil, fmt.Errorf("codexapps: MCP error %d", rpcErr.Get("code").Int())
	}
	result := ojson.GetBytes(message, "result")
	if !result.Exists() {
		return nil, errors.New("codexapps: MCP response has no result")
	}
	return []byte(result.Raw), nil
}

// post sends one message using the streamable HTTP transport. For requests it
// returns the response message whose id matches; server notifications and
// requests interleaved on the event stream are skipped.
func (s *Session) post(ctx context.Context, body []byte, id string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, URL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("codexapps: build MCP request: %w", err)
	}
	s.setHeaders(req.Header)
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codexapps: MCP request: %w", err)
	}
	defer closeBody(resp)
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" && s.sessionID == "" {
		s.sessionID = session
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, StatusError(resp.StatusCode)
	}
	if id == "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, nil
	}
	body2 := &limitedReader{r: resp.Body, remaining: maxMCPResponseBytes}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	switch mediaType {
	case "text/event-stream":
		return readEventStream(body2, id)
	case "application/json":
		payload, errRead := io.ReadAll(body2)
		if errRead != nil {
			return nil, fmt.Errorf("codexapps: read MCP response: %w", errRead)
		}
		if !isResponseFor(payload, id) {
			return nil, errors.New("codexapps: MCP response id does not match the request")
		}
		return payload, nil
	default:
		return nil, fmt.Errorf("codexapps: unexpected MCP response content type %q", mediaType)
	}
}

func (s *Session) setHeaders(header http.Header) {
	s.remote.SetAuthHeaders(header)
	header.Set("X-OpenAI-Product-Sku", productSKU)
	header.Set("originator", originator)
	if s.sessionID != "" {
		header.Set("Mcp-Session-Id", s.sessionID)
	}
	if s.protocol != "" {
		header.Set("MCP-Protocol-Version", s.protocol)
	}
}

// Close ends the server session without detaching from caller cancellation.
func (s *Session) Close(ctx context.Context) {
	if s.sessionID == "" || ctx.Err() != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, URL, nil)
	if err != nil {
		return
	}
	s.setHeaders(req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	closeBody(resp)
}

func readEventStream(body io.Reader, id string) ([]byte, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMCPResponseBytes)
	var (
		data      bytes.Buffer
		hasData   bool
		eventName string
	)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasData && (eventName == "" || eventName == "message") && isResponseFor(data.Bytes(), id) {
				return append([]byte(nil), data.Bytes()...), nil
			}
			data.Reset()
			hasData = false
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		case "event":
			eventName = value
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("codexapps: read MCP event stream: %w", err)
	}
	if hasData && (eventName == "" || eventName == "message") && isResponseFor(data.Bytes(), id) {
		return append([]byte(nil), data.Bytes()...), nil
	}
	return nil, errors.New("codexapps: MCP event stream ended without a response")
}

func isResponseFor(message []byte, id string) bool {
	parsed := ojson.ParseBytes(message)
	if parsed.Get("method").Exists() {
		return false
	}
	return strings.TrimSpace(parsed.Get("id").Raw) == id && (parsed.Get("result").Exists() || parsed.Get("error").Exists())
}

func setAll(doc *ojson.Doc, pairs ...any) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		path, _ := pairs[i].(string)
		if err := doc.Set(path, pairs[i+1]); err != nil {
			return fmt.Errorf("codexapps: build request field %s: %w", path, err)
		}
	}
	return nil
}

type limitedReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, fmt.Errorf("response exceeds %d bytes", maxMCPResponseBytes)
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}
