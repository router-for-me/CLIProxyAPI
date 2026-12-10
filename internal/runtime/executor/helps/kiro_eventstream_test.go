package helps

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"testing"
	"testing/iotest"
)

type kiroTestHeader struct{ name, value string }

// encodeKiroTestFrame builds an Amazon EventStream frame with string headers.
func encodeKiroTestFrame(headers []kiroTestHeader, payload string) []byte {
	var hb bytes.Buffer
	for _, h := range headers {
		hb.WriteByte(byte(len(h.name)))
		hb.WriteString(h.name)
		hb.WriteByte(7)
		_ = binary.Write(&hb, binary.BigEndian, uint16(len(h.value)))
		hb.WriteString(h.value)
	}
	total := 12 + hb.Len() + len(payload) + 4
	frame := make([]byte, 0, total)
	frame = binary.BigEndian.AppendUint32(frame, uint32(total))
	frame = binary.BigEndian.AppendUint32(frame, uint32(hb.Len()))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame[:8]))
	frame = append(frame, hb.Bytes()...)
	frame = append(frame, payload...)
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}

func kiroTestEvent(eventType, payload string) []byte {
	return encodeKiroTestFrame([]kiroTestHeader{{":message-type", "event"}, {":event-type", eventType}, {":content-type", "application/json"}}, payload)
}

func TestKiroEventReaderDecodesFramesAcrossSplitReads(t *testing.T) {
	stream := append(kiroTestEvent("assistantResponseEvent", `{"content":"Hel"}`), kiroTestEvent("assistantResponseEvent", `{"content":"lo"}`)...)
	stream = append(stream, kiroTestEvent("meteringEvent", `{"usage":0.5}`)...)

	reader := NewKiroEventReader(iotest.OneByteReader(bytes.NewReader(stream)))
	var got []string
	for {
		ev, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ev.EventType+" "+string(ev.Payload))
	}
	want := []string{`assistantResponseEvent {"content":"Hel"}`, `assistantResponseEvent {"content":"lo"}`, `meteringEvent {"usage":0.5}`}
	if len(got) != len(want) {
		t.Fatalf("events = %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestKiroEventReaderSkipsNonStringHeaders(t *testing.T) {
	var hb bytes.Buffer
	hb.WriteByte(4)
	hb.WriteString("flag")
	hb.WriteByte(0) // bool true, no value bytes
	hb.WriteByte(3)
	hb.WriteString("num")
	hb.WriteByte(4) // int32
	_ = binary.Write(&hb, binary.BigEndian, int32(7))
	name := ":event-type"
	hb.WriteByte(byte(len(name)))
	hb.WriteString(name)
	hb.WriteByte(7)
	_ = binary.Write(&hb, binary.BigEndian, uint16(len("toolUseEvent")))
	hb.WriteString("toolUseEvent")
	payload := `{}`
	total := 12 + hb.Len() + len(payload) + 4
	frame := binary.BigEndian.AppendUint32(nil, uint32(total))
	frame = binary.BigEndian.AppendUint32(frame, uint32(hb.Len()))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame[:8]))
	frame = append(append(frame, hb.Bytes()...), payload...)
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))

	ev, err := NewKiroEventReader(bytes.NewReader(frame)).Next()
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventType != "toolUseEvent" {
		t.Fatalf("event type = %q", ev.EventType)
	}
}

func TestKiroEventReaderExceptionFrame(t *testing.T) {
	frame := encodeKiroTestFrame([]kiroTestHeader{{":message-type", "exception"}, {":exception-type", "ThrottlingException"}}, `{"message":"slow down"}`)
	ev, err := NewKiroEventReader(bytes.NewReader(frame)).Next()
	if err != nil {
		t.Fatal(err)
	}
	if ev.ExceptionType != "ThrottlingException" || ev.MessageType != "exception" {
		t.Fatalf("event = %+v", ev)
	}
	_, errHandle := NewKiroClaudeConverter("m", 0).Handle(ev)
	var upstream *KiroUpstreamError
	if !errors.As(errHandle, &upstream) || upstream.Type != "ThrottlingException" || upstream.Message != "slow down" {
		t.Fatalf("Handle error = %v", errHandle)
	}
}

func TestKiroEventReaderTruncatedAndCorrupt(t *testing.T) {
	frame := kiroTestEvent("assistantResponseEvent", `{"content":"x"}`)
	if _, err := NewKiroEventReader(bytes.NewReader(frame[:len(frame)-3])).Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated frame err = %v, want ErrUnexpectedEOF", err)
	}
	corrupt := bytes.Clone(frame)
	corrupt[len(corrupt)-6] ^= 0xff
	if _, err := NewKiroEventReader(bytes.NewReader(corrupt)).Next(); err == nil {
		t.Fatal("corrupt frame decoded without error")
	}
	if _, err := NewKiroEventReader(bytes.NewReader(nil)).Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream err = %v, want EOF", err)
	}
}
