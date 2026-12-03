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
	"time"

	"github.com/MoeForge/moego/json"
)

type vibeAgent struct {
	binary string
	model  string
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
	Code int `json:"code"`
	Data struct {
		Reason string `json:"reason"`
	} `json:"data"`
}

func (e *acpError) Error() string { return fmt.Sprintf("Vibe ACP error %d", e.Code) }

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

func (a *vibeAgent) prompt(ctx context.Context, text string, emit func(string) error) (agentReply, error) {
	var reply agentReply
	dir, err := os.MkdirTemp("", "vibe-bridge-")
	if err != nil {
		return reply, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := exec.CommandContext(ctx, a.binary)
	cmd.Dir = dir
	cmd.Env = vibeEnvironment(os.Environ())
	in, err := cmd.StdinPipe()
	if err != nil {
		return reply, err
	}
	defer func() { _ = in.Close() }()
	cmd.Cancel = in.Close
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return reply, err
	}
	defer func() { _ = out.Close() }()
	if err = cmd.Start(); err != nil {
		return reply, fmt.Errorf("start vibe-acp: %w", err)
	}
	defer func() {
		_ = in.Close()
		// Give Vibe a chance to clean up its session after stdin closes.
		kill := time.AfterFunc(time.Second, func() { _ = cmd.Process.Kill() })
		defer kill.Stop()
		_ = cmd.Wait()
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
	if a.model != "" {
		err = rpc.call("session/set_config_option", map[string]string{
			"sessionId": session.ID, "configId": "model", "value": a.model,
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
		if event.SessionID == session.ID && event.Update.Kind == "agent_message_chunk" &&
			event.Update.Content.Type == "text" && event.Update.Content.Text != "" {
			return emit(event.Update.Content.Text)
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
		switch {
		case message.Method != "" && len(message.ID) > 0 && string(message.ID) != "null":
			if err := c.answerAgent(message); err != nil {
				return err
			}
		case message.Method == "session/update" && update != nil:
			if err := update(message.Params); err != nil {
				return err
			}
		case message.Method == "" && string(message.ID) == id:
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

func vibeEnvironment(parent []string) []string {
	env := make([]string, 0, len(parent)+7)
	for _, entry := range parent {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, "MISTRAL_API_KEY") || strings.EqualFold(name, "VIBE_BRIDGE_TOKEN") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		`VIBE_DISABLED_TOOLS=["*"]`,
		`VIBE_DISABLED_SKILLS=["*"]`,
		"VIBE_ENABLE_MCP=false",
		"VIBE_ENABLE_CONNECTORS=false",
		"VIBE_ENABLE_AUTO_APPROVE=false",
		"VIBE_DEFAULT_APPROVAL_POLICY=ask",
		"VIBE_OUTSIDE_WORKDIR=deny",
	)
}
