package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

type vibeAgent struct {
	binary string
	model  string
}

type promptOptions struct {
	MaxTokens int
}

type chunkKind uint8

const (
	chunkText chunkKind = iota
	chunkThought
)

type agentChunk struct {
	Kind chunkKind
	Text string
}

type agentReply struct {
	StopReason string      `json:"stopReason"`
	Usage      *agentUsage `json:"usage"`
}

type agentUsage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	TotalTokens      int `json:"totalTokens"`
	CachedReadTokens int `json:"cachedReadTokens"`
}

type acpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Reason string `json:"reason"`
	} `json:"data"`
}

func (e *acpError) Error() string {
	if msg := strings.TrimSpace(e.Message); msg != "" {
		return fmt.Sprintf("Vibe ACP error %d: %s", e.Code, msg)
	}
	return fmt.Sprintf("Vibe ACP error %d", e.Code)
}

type acpMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *acpError       `json:"error"`
}

type acpConnection struct {
	in   io.Writer
	out  *bufio.Scanner
	next int
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	overflow := len(b.buf) + len(p) - b.max
	if overflow > 0 {
		b.buf = append(b.buf[:0], b.buf[overflow:]...)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

func (a *vibeAgent) prompt(ctx context.Context, text string, opts promptOptions, emit func(agentChunk) error) (reply agentReply, err error) {
	dir, err := os.MkdirTemp("", "vibe-bridge-")
	if err != nil {
		return reply, err
	}
	defer func() {
		if errRemove := os.RemoveAll(dir); errRemove != nil {
			log.WithError(errRemove).WithField("dir", dir).Error("remove temporary Vibe workspace")
		}
	}()

	cmd := exec.CommandContext(ctx, a.binary)
	cmd.Dir = dir
	cmd.Env = vibeEnvironment(os.Environ(), a.model)
	stderr := &tailBuffer{max: 8192}
	cmd.Stderr = stderr

	in, err := cmd.StdinPipe()
	if err != nil {
		return reply, err
	}
	var closeInOnce sync.Once
	closeIn := func() {
		closeInOnce.Do(func() {
			if errClose := in.Close(); errClose != nil && !errors.Is(errClose, os.ErrClosed) {
				log.WithError(errClose).Warn("close Vibe ACP stdin pipe")
			}
		})
	}
	defer closeIn()

	cmd.Cancel = func() error {
		closeIn()
		return nil
	}
	cmd.WaitDelay = time.Second

	out, err := cmd.StdoutPipe()
	if err != nil {
		return reply, err
	}
	if err = cmd.Start(); err != nil {
		if errClose := out.Close(); errClose != nil && !errors.Is(errClose, os.ErrClosed) {
			log.WithError(errClose).Warn("close Vibe ACP stdout pipe after start failure")
		}
		return reply, fmt.Errorf("start vibe-acp: %w", err)
	}
	defer func() {
		closeIn()
		// Give Vibe a chance to clean up its session after stdin closes.
		kill := time.AfterFunc(time.Second, func() {
			if errKill := cmd.Process.Kill(); errKill != nil && !errors.Is(errKill, os.ErrProcessDone) {
				log.WithError(errKill).Warn("kill lingering Vibe ACP process")
			}
		})
		defer kill.Stop()
		if errWait := cmd.Wait(); errWait != nil && ctx.Err() == nil && err == nil {
			log.WithError(errWait).Debug("Vibe ACP exited with non-zero status after prompt")
		}
		if err != nil && ctx.Err() == nil {
			if detail := stderr.String(); detail != "" {
				log.WithField("stderr", detail).Warn("Vibe ACP stderr output")
			}
		}
	}()

	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	rpc := &acpConnection{in: in, out: scanner}
	var initialized struct {
		ProtocolVersion int `json:"protocolVersion"`
		AgentInfo       struct {
			Name string `json:"name"`
		} `json:"agentInfo"`
	}
	if err = rpc.call("initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]string{"name": "cliproxyapi-vibe-bridge", "version": "0.1.0"},
	}, &initialized, nil); err != nil {
		return reply, err
	}
	if initialized.ProtocolVersion != 1 || initialized.AgentInfo.Name != "@mistralai/mistral-vibe" {
		return reply, errors.New("the executable did not identify itself as the official Vibe ACP agent on protocol v1")
	}

	var session struct {
		ID string `json:"sessionId"`
	}
	if err = rpc.call("session/new", map[string]any{
		"cwd": dir, "mcpServers": []any{},
	}, &session, nil); err != nil {
		return reply, err
	}
	if session.ID == "" {
		return reply, errors.New("Vibe did not return a session ID")
	}
	if opts.MaxTokens > 0 {
		err = rpc.call("session/set_config_option", map[string]string{
			"sessionId": session.ID,
			"configId":  "max_tokens",
			"value":     strconv.Itoa(opts.MaxTokens),
		}, nil, nil)
		if err != nil {
			return reply, err
		}
	}
	err = rpc.call("session/prompt", map[string]any{
		"sessionId": session.ID,
		"prompt":    []map[string]string{{"type": "text", "text": text}},
	}, &reply, func(raw json.RawMessage) error {
		var event struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if errDecode := json.Unmarshal(raw, &event); errDecode != nil {
			return errors.New("invalid Vibe session update")
		}
		if event.SessionID != session.ID || event.Update.Content.Type != "text" || event.Update.Content.Text == "" {
			return nil
		}
		switch event.Update.Kind {
		case "agent_message_chunk":
			return emit(agentChunk{Kind: chunkText, Text: event.Update.Content.Text})
		case "agent_thought_chunk":
			return emit(agentChunk{Kind: chunkThought, Text: event.Update.Content.Text})
		}
		return nil
	})
	return reply, err
}

func (c *acpConnection) call(method string, params any, result any, update func(json.RawMessage) error) error {
	c.next++
	id := strconv.Itoa(c.next)
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": c.next, "method": method, "params": params}); err != nil {
		return err
	}
	for c.out.Scan() {
		var message acpMessage
		if err := json.Unmarshal(c.out.Bytes(), &message); err != nil {
			return errors.New("invalid JSON from Vibe ACP")
		}
		trimmedID := strings.TrimSpace(string(message.ID))
		switch {
		case message.Method != "" && trimmedID != "" && trimmedID != "null":
			if err := c.answerAgent(message); err != nil {
				return err
			}
		case message.Method == "session/update" && update != nil:
			if err := update(message.Params); err != nil {
				return err
			}
		case message.Method == "" && trimmedID == id:
			if message.Error != nil {
				return message.Error
			}
			if len(message.Result) == 0 {
				return errors.New("Vibe ACP response is missing its result")
			}
			if result != nil && json.Unmarshal(message.Result, result) != nil {
				return errors.New("invalid Vibe ACP result")
			}
			return nil
		}
	}
	if err := c.out.Err(); err != nil {
		return fmt.Errorf("read Vibe ACP: %w", err)
	}
	return errors.New("Vibe ACP exited before completing " + method)
}

func (c *acpConnection) send(message any) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	_, err = c.in.Write(append(raw, '\n'))
	return err
}

func (c *acpConnection) answerAgent(message acpMessage) error {
	response := map[string]any{"jsonrpc": "2.0", "id": message.ID}
	if message.Method == "session/request_permission" {
		response["result"] = map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}
	} else {
		response["error"] = map[string]any{"code": -32601, "message": "Client method unavailable"}
	}
	return c.send(response)
}

func vibeEnvironment(parent []string, model string) []string {
	env := make([]string, 0, len(parent)+7)
	for _, entry := range parent {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, "MISTRAL_API_KEY") ||
			strings.EqualFold(name, "VIBE_BRIDGE_TOKEN") ||
			(model != "" && strings.EqualFold(name, "VIBE_ACTIVE_MODEL")) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		`VIBE_DISABLED_TOOLS=["*"]`,
		`VIBE_DISABLED_SKILLS=["*"]`,
		"VIBE_ENABLE_MCP=false",
		"VIBE_ENABLE_CONNECTORS=false",
		"VIBE_ENABLE_AUTO_APPROVE=false",
		"VIBE_OUTSIDE_WORKDIR=deny",
	)
	if model != "" {
		env = append(env, "VIBE_ACTIVE_MODEL="+model)
	}
	return env
}
