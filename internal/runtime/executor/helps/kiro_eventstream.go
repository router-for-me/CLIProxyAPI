package helps

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// KiroEvent is one decoded Amazon EventStream message from the Kiro runtime.
type KiroEvent struct {
	// EventType is the :event-type header (e.g. assistantResponseEvent).
	EventType string
	// ExceptionType is the :exception-type header for exception frames.
	ExceptionType string
	// MessageType is the :message-type header (event, exception, error).
	MessageType string
	// ErrorCode and ErrorMessage carry the headers of :message-type error frames.
	ErrorCode    string
	ErrorMessage string
	// Payload is the JSON body of the frame.
	Payload []byte
}

const (
	kiroFramePreludeLen = 12
	kiroFrameMinLen     = kiroFramePreludeLen + 4
	// kiroFrameMaxLen bounds allocation for corrupt length prefixes.
	kiroFrameMaxLen = 16 << 20
)

// KiroEventReader decodes Amazon EventStream frames from a byte stream.
// Frames may span any number of underlying reads.
type KiroEventReader struct {
	r io.Reader
}

// NewKiroEventReader wraps r.
func NewKiroEventReader(r io.Reader) *KiroEventReader {
	return &KiroEventReader{r: r}
}

// Next returns the next frame. It returns io.EOF at a clean frame boundary and
// io.ErrUnexpectedEOF when the stream ends inside a frame.
func (d *KiroEventReader) Next() (KiroEvent, error) {
	var prelude [kiroFramePreludeLen]byte
	if _, err := io.ReadFull(d.r, prelude[:]); err != nil {
		return KiroEvent{}, err
	}
	totalLen := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return KiroEvent{}, errors.New("kiro eventstream: prelude checksum mismatch")
	}
	if totalLen < kiroFrameMinLen || totalLen > kiroFrameMaxLen || uint64(headersLen) > uint64(totalLen-kiroFrameMinLen) {
		return KiroEvent{}, fmt.Errorf("kiro eventstream: invalid frame lengths total=%d headers=%d", totalLen, headersLen)
	}
	frame := make([]byte, totalLen)
	copy(frame, prelude[:])
	if _, err := io.ReadFull(d.r, frame[kiroFramePreludeLen:]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return KiroEvent{}, err
	}
	crcAt := totalLen - 4
	if crc32.ChecksumIEEE(frame[:crcAt]) != binary.BigEndian.Uint32(frame[crcAt:]) {
		return KiroEvent{}, errors.New("kiro eventstream: message checksum mismatch")
	}
	headersEnd := kiroFramePreludeLen + headersLen
	ev := KiroEvent{Payload: frame[headersEnd:crcAt]}
	if err := parseKiroEventHeaders(frame[kiroFramePreludeLen:headersEnd], &ev); err != nil {
		return KiroEvent{}, err
	}
	return ev, nil
}

// parseKiroEventHeaders reads the string pseudo-headers and skips other value types.
func parseKiroEventHeaders(b []byte, ev *KiroEvent) error {
	for len(b) > 0 {
		nameLen := int(b[0])
		if len(b) < 1+nameLen+1 {
			return errors.New("kiro eventstream: truncated header name")
		}
		name := string(b[1 : 1+nameLen])
		valueType := b[1+nameLen]
		b = b[2+nameLen:]
		var size int
		switch valueType {
		case 0, 1: // bool true / false
			size = 0
		case 2: // byte
			size = 1
		case 3: // int16
			size = 2
		case 4: // int32
			size = 4
		case 5, 8: // int64, timestamp
			size = 8
		case 9: // uuid
			size = 16
		case 6, 7: // bytes, string
			if len(b) < 2 {
				return errors.New("kiro eventstream: truncated header value length")
			}
			size = 2 + int(binary.BigEndian.Uint16(b[:2]))
		default:
			return fmt.Errorf("kiro eventstream: unknown header value type %d", valueType)
		}
		if len(b) < size {
			return errors.New("kiro eventstream: truncated header value")
		}
		if valueType == 7 {
			value := string(b[2:size])
			switch name {
			case ":event-type":
				ev.EventType = value
			case ":exception-type":
				ev.ExceptionType = value
			case ":message-type":
				ev.MessageType = value
			case ":error-code":
				ev.ErrorCode = value
			case ":error-message":
				ev.ErrorMessage = value
			}
		}
		b = b[size:]
	}
	return nil
}
