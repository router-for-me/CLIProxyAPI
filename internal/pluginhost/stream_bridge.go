package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type streamBridge struct {
	next    atomic.Uint64
	mu      sync.Mutex
	streams map[string]*streamBridgeStream
}

const streamBridgeBufferSize = 16

var errStreamBridgeClosed = errors.New("stream is not open")

type streamBridgeStream struct {
	gate          *streamGate
	pluginID      string
	ownerInstance *hostCallbackInstance
	collector     *helps.PluginUsageMeasurementCollector
	chunks        chan pluginapi.ExecutorStreamChunk
	emits         chan streamBridgeEmit
	closes        chan streamBridgeClose
	closed        chan struct{}
	finished      chan struct{}
	abort         chan struct{}
	closeOnce     sync.Once
	abortOnce     sync.Once
}

type streamBridgeEmit struct {
	ctx   context.Context
	chunk pluginapi.ExecutorStreamChunk
	done  chan error
}

type streamBridgeClose struct {
	err          error
	measurements []pluginapi.UsageMeasurement
	result       chan error
}

type rpcStreamEmitRequest struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
	Error    string `json:"error,omitempty"`
	// ErrorDetail optionally carries the structured plugin error (status, code,
	// retry-after). It takes precedence over Error when present.
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
	// UsageMeasurements optionally attaches upstream-metered usage values observed with this chunk.
	UsageMeasurements []pluginapi.UsageMeasurement `json:"usage_measurements,omitempty"`
}

type rpcStreamCloseRequest struct {
	StreamID string `json:"stream_id"`
	Error    string `json:"error,omitempty"`
	// ErrorDetail optionally carries the structured plugin error (status, code,
	// retry-after). It takes precedence over Error when present.
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
	// UsageMeasurements optionally attaches upstream-metered usage values known at stream close.
	UsageMeasurements []pluginapi.UsageMeasurement `json:"usage_measurements,omitempty"`
}

// rpcStreamError builds the error reported to the client for a plugin stream
// failure. A structured detail keeps the HTTP status and retry metadata that a
// plain message cannot carry.
func rpcStreamError(message string, detail *pluginabi.Error) error {
	if detail != nil {
		text := strings.TrimSpace(detail.Message)
		if text == "" {
			text = strings.TrimSpace(message)
		}
		if text == "" {
			text = "plugin stream failed"
		}
		return rpcError{
			Code:              strings.TrimSpace(detail.Code),
			message:           text,
			statusCode:        detail.HTTPStatus,
			retryAfterSeconds: detail.RetryAfterSeconds,
			credentialScoped:  detail.CredentialScoped,
		}
	}
	if message != "" {
		return fmt.Errorf("%s", message)
	}
	return nil
}

func newStreamBridge() *streamBridge {
	return &streamBridge{streams: make(map[string]*streamBridgeStream)}
}

func newStreamBridgeStream(pluginID string, ownerInstance *hostCallbackInstance, collector *helps.PluginUsageMeasurementCollector) *streamBridgeStream {
	stream := &streamBridgeStream{
		pluginID:      strings.TrimSpace(pluginID),
		ownerInstance: ownerInstance,
		collector:     collector,
		chunks:        make(chan pluginapi.ExecutorStreamChunk),
		emits:         make(chan streamBridgeEmit),
		closes:        make(chan streamBridgeClose),
		closed:        make(chan struct{}),
		finished:      make(chan struct{}),
		abort:         make(chan struct{}),
	}
	go stream.run()
	return stream
}

func (s *streamBridgeStream) run() {
	defer func() {
		s.markClosed()
		close(s.chunks)
		close(s.finished)
	}()

	queue := make([]pluginapi.ExecutorStreamChunk, 0, streamBridgeBufferSize)
	for {
		var emitC <-chan streamBridgeEmit
		if len(queue) < streamBridgeBufferSize {
			emitC = s.emits
		}
		var outputC chan pluginapi.ExecutorStreamChunk
		var next pluginapi.ExecutorStreamChunk
		if len(queue) > 0 {
			outputC = s.chunks
			next = queue[0]
		}

		select {
		case <-s.abort:
			return
		case request := <-s.closes:
			s.markClosed()
			var closeMeasurements []pluginapi.UsageMeasurement
			var closeErr error
			if len(request.measurements) > 0 {
				if s.collector != nil {
					// Record close measurements in stream order before acknowledging close
					// so a post-terminal disconnect/abort cannot drop accepted measurements,
					// and reject closes arriving after the usage record was already finalized.
					if !s.collector.Observe(s.pluginID, request.measurements) {
						closeErr = errStreamBridgeClosed
					}
				} else {
					closeMeasurements = clonePluginUsageMeasurements(request.measurements)
				}
			}
			request.result <- closeErr
			if request.err != nil || len(closeMeasurements) > 0 {
				queue = append(queue, pluginapi.ExecutorStreamChunk{
					Err:               request.err,
					UsageMeasurements: closeMeasurements,
				})
			}
			for len(queue) > 0 {
				select {
				case <-s.abort:
					return
				case s.chunks <- queue[0]:
					queue = queue[1:]
				}
			}
			return
		case request := <-emitC:
			if err := request.ctx.Err(); err != nil {
				request.done <- err
				continue
			}
			if s.ownerInstance != nil && s.ownerInstance.closed.Load() {
				request.done <- errStreamBridgeClosed
				continue
			}
			chunk := request.chunk
			if s.collector != nil && len(chunk.UsageMeasurements) > 0 {
				// Record emitted measurements in stream order before acknowledging emit,
				// rejecting measurements once the execution's usage record is finalized.
				if !s.collector.Observe(s.pluginID, chunk.UsageMeasurements) {
					request.done <- errStreamBridgeClosed
					continue
				}
				chunk.UsageMeasurements = nil
			}
			if chunk.Err != nil || len(chunk.Payload) > 0 || len(chunk.UsageMeasurements) > 0 {
				// The native caller waits for the acknowledgement. Borrow until the queue accepts this frame.
				if s.gate != nil {
					chunk.Payload = bytes.Clone(chunk.Payload)
				}
				queue = append(queue, chunk)
			}
			request.done <- nil
		case outputC <- next:
			queue = queue[1:]
		}
	}
}

func (s *streamBridgeStream) markClosed() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() { close(s.closed) })
}

func (s *streamBridgeStream) abortStream() {
	if s == nil {
		return
	}
	s.abortOnce.Do(func() {
		if s.gate != nil {
			s.gate.Abort()
		}
		s.markClosed()
		close(s.abort)
	})
}

func (s *streamBridgeStream) emit(ctx context.Context, chunk pluginapi.ExecutorStreamChunk) error {
	if s == nil {
		return errStreamBridgeClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	request := streamBridgeEmit{
		ctx:   ctx,
		chunk: chunk,
		done:  make(chan error, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closed:
		return errStreamBridgeClosed
	case s.emits <- request:
	}
	return <-request.done
}

func (s *streamBridgeStream) matchesCaller(callerPluginID string, callerInstance *hostCallbackInstance) bool {
	if s == nil {
		return false
	}
	return s.pluginID == strings.TrimSpace(callerPluginID) && s.ownerInstance == callerInstance
}

func (s *streamBridgeStream) closeWithErrorAndMeasurements(err error, measurements []pluginapi.UsageMeasurement) bool {
	if s == nil {
		return false
	}
	request := streamBridgeClose{
		err:          err,
		measurements: clonePluginUsageMeasurements(measurements),
		result:       make(chan error, 1),
	}
	select {
	case <-s.finished:
		return false
	case s.closes <- request:
	}
	select {
	case closeErr := <-request.result:
		return closeErr == nil
	case <-s.finished:
		select {
		case closeErr := <-request.result:
			return closeErr == nil
		default:
			return false
		}
	}
}

func (b *streamBridge) open(ctx context.Context) (string, <-chan pluginapi.ExecutorStreamChunk, func()) {
	return b.openWithMeasurements(ctx, "", nil, nil)
}

func (b *streamBridge) openWithMeasurements(ctx context.Context, pluginID string, ownerInstance *hostCallbackInstance, collector *helps.PluginUsageMeasurementCollector) (string, <-chan pluginapi.ExecutorStreamChunk, func()) {
	return b.openGated(ctx, pluginID, ownerInstance, collector, nil)
}
func (b *streamBridge) openGated(ctx context.Context, pluginID string, ownerInstance *hostCallbackInstance, collector *helps.PluginUsageMeasurementCollector, gate *streamGate) (string, <-chan pluginapi.ExecutorStreamChunk, func()) {
	if b == nil {
		chunks := make(chan pluginapi.ExecutorStreamChunk)
		close(chunks)
		return "", chunks, func() {}
	}
	id := strconv.FormatUint(b.next.Add(1), 10)
	stream := newStreamBridgeStream(pluginID, ownerInstance, collector)
	stream.gate = gate
	if gate != nil {
		gate.owner = ownerInstance
	}
	b.mu.Lock()
	if ownerInstance != nil && ownerInstance.closed.Load() {
		stream.abortStream()
	} else {
		b.streams[id] = stream
	}
	b.mu.Unlock()
	cleanup := func() {
		b.mu.Lock()
		if b.streams[id] == stream {
			delete(b.streams, id)
		}
		b.mu.Unlock()
		stream.abortStream()
	}
	if ctx != nil && ctx.Done() != nil {
		// Abort streams canceled before ExecuteStream can install cleanupWhenStreamDone.
		go func() {
			select {
			case <-ctx.Done():
				cleanup()
			case <-stream.finished:
			}
		}()
	}
	return id, stream.chunks, cleanup
}

func (b *streamBridge) emit(ctx context.Context, id string, chunk pluginapi.ExecutorStreamChunk) error {
	return b.emitForCaller(ctx, "", nil, id, chunk)
}

func (b *streamBridge) emitForCaller(ctx context.Context, callerPluginID string, callerInstance *hostCallbackInstance, id string, chunk pluginapi.ExecutorStreamChunk) error {
	if b == nil || id == "" {
		return fmt.Errorf("stream id is required")
	}
	b.mu.Lock()
	stream := b.streams[id]
	b.mu.Unlock()
	if stream == nil || !stream.matchesCaller(callerPluginID, callerInstance) {
		return fmt.Errorf("stream %s is not open", id)
	}
	if err := stream.emit(ctx, chunk); err != nil {
		if errors.Is(err, errStreamBridgeClosed) {
			return fmt.Errorf("stream %s is not open", id)
		}
		return err
	}
	return nil
}

func (b *streamBridge) close(id string, errorMessage string) {
	b.closeWithError(id, rpcStreamError(errorMessage, nil))
}

func (b *streamBridge) closeWithError(id string, err error) {
	_ = b.closeForCaller("", nil, id, err, nil)
}

func (b *streamBridge) closeForCaller(callerPluginID string, callerInstance *hostCallbackInstance, id string, err error, measurements []pluginapi.UsageMeasurement) error {
	if b == nil || id == "" {
		if len(measurements) > 0 {
			return fmt.Errorf("stream id is required")
		}
		return nil
	}
	b.mu.Lock()
	stream := b.streams[id]
	if stream == nil {
		b.mu.Unlock()
		if len(measurements) > 0 {
			return fmt.Errorf("stream %s is not open", id)
		}
		return nil
	}
	if !stream.matchesCaller(callerPluginID, callerInstance) {
		b.mu.Unlock()
		return fmt.Errorf("stream %s is not open", id)
	}
	delete(b.streams, id)
	b.mu.Unlock()
	accepted := stream.closeWithErrorAndMeasurements(err, measurements)
	if !accepted && len(measurements) > 0 {
		return fmt.Errorf("stream %s is not open", id)
	}
	return nil
}
