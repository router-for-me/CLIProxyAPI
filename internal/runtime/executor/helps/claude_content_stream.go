package helps

import (
	"bytes"
	"sort"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// Bound in-flight reconstruction independently of each caller's replay cache.
const (
	maxClaudeStreamBlocks = 512
	maxClaudeStreamBytes  = 8 << 20
)

type claudeStreamBlock struct {
	raw                  []byte
	text                 strings.Builder
	thinking             strings.Builder
	signature            strings.Builder
	input                strings.Builder
	textInitialized      bool
	thinkingInitialized  bool
	signatureInitialized bool
	hasInputDelta        bool
	finished             bool
}

// ClaudeContentStream reconstructs a Messages API response's content blocks for replay.
// Its zero value is ready for one stream.
type ClaudeContentStream struct {
	blocks        map[int]*claudeStreamBlock
	observed      bool
	complete      bool
	UpstreamError bool // An explicit upstream error, distinct from incomplete or unsupported data.
	abandoned     bool
	bytesUsed     int
}

// ObserveSSE reads complete SSE lines, including multiple events in a single chunk.
func (a *ClaudeContentStream) ObserveSSE(chunk []byte) {
	for line := range bytes.SplitSeq(chunk, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		if !ojson.ValidBytes(payload) {
			a.abandon()
			continue
		}
		a.ObserveEvent(util.ParseGJSONBytesNoCopy(payload))
	}
}

// ObserveEvent accepts the decoded data of one Messages API event.
func (a *ClaudeContentStream) ObserveEvent(root ojson.Result) {
	switch root.Get("type").String() {
	case "message_start":
		a.observed = true
	case "content_block_start":
		if !a.abandoned {
			a.observeBlockStart(root)
		}
	case "content_block_delta":
		if !a.abandoned {
			a.observeBlockDelta(root)
		}
	case "content_block_stop":
		if !a.abandoned {
			a.finishBlock(int(root.Get("index").Int()))
		}
	case "message_stop":
		a.complete = true
	case "error":
		a.UpstreamError = true
		a.abandon()
	}
}

func (a *ClaudeContentStream) observeBlockStart(root ojson.Result) {
	index := int(root.Get("index").Int())
	block := root.Get("content_block")
	if !block.IsObject() || len(a.blocks) >= maxClaudeStreamBlocks {
		a.abandon()
		return
	}
	if _, exists := a.blocks[index]; exists {
		a.abandon()
		return
	}
	if !a.reserveBytes(len(block.Raw)) {
		return
	}
	if a.blocks == nil {
		a.blocks = make(map[int]*claudeStreamBlock)
	}
	a.blocks[index] = &claudeStreamBlock{raw: []byte(block.Raw)}
}

func (a *ClaudeContentStream) observeBlockDelta(root ojson.Result) {
	index := int(root.Get("index").Int())
	block, ok := a.blocks[index]
	if !ok {
		a.abandon()
		return
	}
	delta := root.Get("delta")
	switch delta.Get("type").String() {
	case "text_delta":
		a.appendBlockText(block, &block.text, &block.textInitialized, "text", delta.Get("text").String())
	case "thinking_delta":
		a.appendBlockText(block, &block.thinking, &block.thinkingInitialized, "thinking", delta.Get("thinking").String())
	case "signature_delta":
		a.appendBlockText(block, &block.signature, &block.signatureInitialized, "signature", delta.Get("signature").String())
	case "input_json_delta":
		suffix := delta.Get("partial_json").String()
		if a.reserveBytes(len(suffix)) {
			block.input.WriteString(suffix)
			block.hasInputDelta = true
		}
	default:
		a.abandon()
	}
}

func (a *ClaudeContentStream) appendBlockText(block *claudeStreamBlock, builder *strings.Builder, initialized *bool, path, suffix string) {
	if !*initialized {
		initial := ojson.GetBytesNoCopy(block.raw, path).String()
		if !a.reserveBytes(len(initial)) {
			return
		}
		builder.WriteString(initial)
		*initialized = true
	}
	if a.reserveBytes(len(suffix)) {
		builder.WriteString(suffix)
	}
}

func (a *ClaudeContentStream) finishBlock(index int) {
	block, ok := a.blocks[index]
	if !ok {
		a.abandon()
		return
	}
	if block.hasInputDelta && !ojson.Valid(block.input.String()) {
		a.abandon()
		return
	}
	block.finished = true
}

func (a *ClaudeContentStream) reserveBytes(count int) bool {
	if count < 0 || a.bytesUsed > maxClaudeStreamBytes-count {
		a.abandon()
		return false
	}
	a.bytesUsed += count
	return true
}

func (a *ClaudeContentStream) abandon() {
	a.abandoned = true
	a.blocks = nil
	a.bytesUsed = 0
}

// Content returns the ordered blocks only after the complete message was received.
func (a *ClaudeContentStream) Content() ([]byte, bool) {
	if !a.observed || !a.complete || a.UpstreamError || a.abandoned {
		return nil, false
	}
	indexes := make([]int, 0, len(a.blocks))
	for index := range a.blocks {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	parts := make([][]byte, 0, len(indexes))
	for _, index := range indexes {
		block := a.blocks[index]
		if !block.finished {
			a.abandon()
			return nil, false
		}
		if !block.textInitialized && !block.thinkingInitialized && !block.signatureInitialized && !block.hasInputDelta {
			parts = append(parts, block.raw)
			continue
		}
		blockDoc := ojson.NewDoc(block.raw)
		var errSet error
		if block.textInitialized {
			errSet = blockDoc.Set("text", block.text.String())
		}
		if errSet == nil && block.thinkingInitialized {
			errSet = blockDoc.Set("thinking", block.thinking.String())
		}
		if errSet == nil && block.signatureInitialized {
			errSet = blockDoc.Set("signature", block.signature.String())
		}
		if errSet == nil && block.hasInputDelta {
			errSet = blockDoc.SetRawBytes("input", []byte(block.input.String()))
		}
		if errSet != nil {
			a.abandon()
			return nil, false
		}
		parts = append(parts, blockDoc.Bytes())
	}
	content := JoinRawJSONArray(parts)
	if len(content) > maxClaudeStreamBytes {
		a.abandon()
		return nil, false
	}
	return content, true
}
