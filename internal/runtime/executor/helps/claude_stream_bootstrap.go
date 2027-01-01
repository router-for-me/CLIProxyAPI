package helps

import (
	"bufio"
	"bytes"
	"context"
	"io"

	"github.com/MoeForge/moego/ojson"
)

// Budgets for the Claude stream bootstrap hold. They match the Codex bootstrap
// budgets; the hold has no time bound.
const (
	claudeBootstrapMaxLines   = 48
	claudeBootstrapMaxBytes   = 1 << 20
	claudeBootstrapReaderSize = 64 << 10
)

// ClaudeStreamBootstrap is what ReadClaudeStreamBootstrap read from the start of a
// Claude SSE stream.
type ClaudeStreamBootstrap struct {
	// Stream yields the whole stream, held bytes first, exactly as the body would have.
	Stream io.Reader
	// Held is every byte read before ReadClaudeStreamBootstrap returned.
	Held []byte
	// RateLimit is the payload of a rate_limit_error event that arrived before any
	// generating event, or nil.
	RateLimit []byte
}

// ReadClaudeStreamBootstrap reads the events that carry no output yet (message_start,
// ping, comments, and a text or thinking content_block_start that is still empty)
// from the start of body. It stops at the first other event, at the line or byte
// budget, or when body ends or fails. A rate_limit_error event among the held events
// is reported in RateLimit: nothing has reached the client yet, so the caller can
// fail over instead of forwarding it.
//
// The list is closed on purpose. Anything else, including tool_use, server_tool_use
// and web_search_tool_result block starts, ends the hold, since failing over after
// those would repeat work.
func ReadClaudeStreamBootstrap(body io.Reader) ClaudeStreamBootstrap {
	source := &claudeBootstrapSource{body: body}
	reader := bufio.NewReaderSize(source, claudeBootstrapReaderSize)
	var held bytes.Buffer
	var event bytes.Buffer
	var errRead error
	var rateLimit []byte
	for lines := 0; lines < claudeBootstrapMaxLines && held.Len() < claudeBootstrapMaxBytes; lines++ {
		var line []byte
		line, errRead = reader.ReadSlice('\n')
		held.Write(line)
		event.Write(line)
		if errRead == nil && len(bytes.TrimSpace(line)) != 0 {
			continue
		}
		// An event ends at its blank line, or at the end of the body: a rate limit can be
		// the last event, sent without its blank line.
		var holdable bool
		holdable, rateLimit = classifyClaudeBootstrapEvent(event.Bytes())
		event.Reset()
		if errRead != nil || !holdable {
			break
		}
	}
	// Replay what bufio read ahead too, then the body itself, so the read buffer is not
	// kept for the rest of the stream.
	heldLen := held.Len()
	buffered, _ := reader.Peek(reader.Buffered())
	held.Write(buffered)
	replay := held.Bytes()
	var stream io.Reader
	if source.err != nil {
		stream = &claudeBootstrapEndedReplay{data: replay, err: source.err}
	} else {
		stream = io.MultiReader(bytes.NewReader(replay), body)
	}
	return ClaudeStreamBootstrap{Stream: stream, Held: replay[:heldLen:heldLen], RateLimit: rateLimit}
}

// PublishFailure records err with the model and usage the held events reported, as the
// stream loop does for an error that arrives later.
func (b ClaudeStreamBootstrap) PublishFailure(ctx context.Context, reporter *UsageReporter, err error) {
	var streamUsage StreamUsageBuffer
	var event []byte
	for _, line := range bytes.SplitAfter(b.Held, []byte("\n")) {
		reporter.ObserveResponseModel(line)
		streamUsage.ObserveClaudeStream(line)
		event = append(event, line...)
		if len(bytes.TrimSpace(line)) == 0 {
			streamUsage.ObserveClaudeSSEEvent(event)
			event = event[:0]
		}
	}
	streamUsage.PublishFailure(ctx, reporter, err)
}

// claudeBootstrapSource remembers the error that ended body. bufio keeps an error that
// came with data to itself until that data is consumed.
type claudeBootstrapSource struct {
	body io.Reader
	err  error
}

func (s *claudeBootstrapSource) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if err != nil {
		s.err = err
	}
	return n, err
}

// claudeBootstrapEndedReplay replays a body that already ended. The error comes with the
// last bytes, since the caller stops reading at message_stop and would miss a later one.
type claudeBootstrapEndedReplay struct {
	data []byte
	err  error
}

func (r *claudeBootstrapEndedReplay) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) > 0 {
		return n, nil
	}
	return n, r.err
}

// classifyClaudeBootstrapEvent reports whether one complete SSE event can be held,
// or returns its payload when it is a rate_limit_error.
func classifyClaudeBootstrapEvent(rawEvent []byte) (bool, []byte) {
	var data [][]byte
	named := false
	for _, line := range bytes.Split(rawEvent, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		switch {
		case len(trimmed) == 0 || trimmed[0] == ':':
			// Blank lines and comments carry nothing.
		case bytes.HasPrefix(trimmed, []byte("data:")):
			if payload := bytes.TrimSpace(trimmed[len("data:"):]); len(payload) > 0 {
				data = append(data, payload)
			}
		case isSSEControlLine(trimmed):
			named = true
		default:
			return false, nil
		}
	}
	if len(data) == 0 {
		// Comments and blank lines are held; a named event without data is unknown.
		return !named, nil
	}
	payload := bytes.Join(data, []byte("\n"))
	if !ojson.ValidBytes(payload) {
		return false, nil
	}
	root := ojson.ParseBytes(payload)
	switch root.Get("type").String() {
	case "message_start", "ping":
		return true, nil
	case "content_block_start":
		block := root.Get("content_block")
		switch block.Get("type").String() {
		case "text":
			return block.Get("text").String() == "", nil
		case "thinking":
			return block.Get("thinking").String() == "" && block.Get("signature").String() == "", nil
		}
	case "error":
		if root.Get("error.type").String() == "rate_limit_error" {
			return false, payload
		}
	}
	return false, nil
}
