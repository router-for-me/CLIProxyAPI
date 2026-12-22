package wire

import (
	"fmt"
	"net/http"
	"reflect"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

type Handler func(*Call) (*Result, error)
type Message struct {
	Meta     proto.Message
	Segments [][]byte
}
type Result struct {
	Message
	Data      any
	ReuseBody bool
	Mode      pb.StreamMode
}
type InvokeFunc func(*Frame, func(*Frame) error) error
type HostClient struct{ invoke InvokeFunc }
type Call struct {
	frame *Frame
	host  HostClient
}

func (c *Call) HostClient() HostClient                   { return c.host }
func (c *Call) Method() string                           { return c.frame.Key.Name() }
func (c *Call) Segment(ref *pb.SegmentRef) (View, error) { return Resolve(c.frame, ref) }
func (c *Call) Decode(dst any) error                     { return Decode(c.frame, dst) }

// Borrow fills a synchronous request projection. Byte fields are immutable and expire on return.
func (c *Call) Borrow(dst any) error { return DecodeBorrowed(c.frame, dst) }
func Handle(f *Frame, invoke InvokeFunc, h Handler) (*Frame, error) {
	if f == nil || f.Key.Direction != Plugin || f.Kind != Request || !f.Key.Valid() || h == nil {
		return nil, ErrInvalid
	}
	r, e := h(&Call{frame: f, host: HostClient{invoke}})
	if e != nil {
		return Encode(f.Key, Failure, e)
	}
	if r == nil {
		r = &Result{}
	}
	msg := new(pb.Message)
	if r.ReuseBody {
		if !AllowReuse(f.Key, "Body") {
			return nil, ErrInvalid
		}
		msg.ReuseBody = proto.Bool(true)
	}
	if r.Mode != 0 {
		msg.StreamMode = r.Mode.Enum()
	}
	if r.Meta != nil {
		metadata, ok := r.Meta.(*pb.Message)
		if !ok || metadata == nil || r.Data != nil {
			return nil, ErrInvalid
		}
		if r.Mode != 0 || r.ReuseBody {
			metadata = proto.Clone(metadata).(*pb.Message)
			if r.Mode != 0 {
				metadata.StreamMode = msg.StreamMode
			}
			if r.ReuseBody {
				metadata.ReuseBody = msg.ReuseBody
			}
		}
		data, err := proto.Marshal(metadata)
		if err != nil {
			return nil, err
		}
		return &Frame{Key: f.Key, Kind: Success, Meta: data, Segments: r.Segments}, nil
	}
	return EncodeMessage(f.Key, Success, r.Data, msg)
}

// HTTPRequest is the public callback projection. The HTTP client and operation
// tokens are optional for standalone requests.
type HTTPRequest struct {
	HTTPClientID   string                     `json:"http_client_id,omitempty"`
	HostCallbackID string                     `json:"host_callback_id,omitempty"`
	OperationID    string                     `json:"operation_id,omitempty"`
	Method         string                     `json:"method,omitempty"`
	URL            string                     `json:"url,omitempty"`
	Headers        http.Header                `json:"headers,omitempty"`
	Body           []byte                     `json:"body,omitempty"`
	WireProfile    *pluginapi.HTTPWireProfile `json:"wire_profile,omitempty"`
}

// Do sends a typed host request. Only an independent producer may wait for stream activation.
func (h HostClient) Do(method string, in, out any, wait bool) error {
	k, ok := Lookup(Host, method)
	if !ok || h.invoke == nil {
		return fmt.Errorf("unavailable host method %s", method)
	}
	msg := new(pb.Message)
	if wait {
		msg.WaitForActivation = proto.Bool(true)
	}
	if k.ID == 1 || k.ID == 2 {
		if ptr, ok := in.(*pluginapi.HTTPRequest); ok {
			if ptr == nil {
				return ErrInvalid
			}
			in = *ptr
		}
		if r, ok := in.(pluginapi.HTTPRequest); ok {
			in = HTTPRequest{Method: r.Method, URL: r.URL, Headers: r.Headers, Body: r.Body, WireProfile: r.WireProfile}
		}
	}
	f, e := EncodeMessage(k, Request, in, msg)
	if e != nil {
		return e
	}
	if out == nil {
		out = &struct{}{}
	}
	target := reflect.ValueOf(out)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		return ErrInvalid
	}
	staged := reflect.New(target.Type().Elem())
	if err := h.invoke(f, func(reply *Frame) error { return Decode(reply, staged.Interface()) }); err != nil {
		return err
	}
	target.Elem().Set(staged.Elem())
	return nil
}
func (h HostClient) Invoke(k Key, input *Message) (*Result, error) {
	if h.invoke == nil || k.Direction != Host || !k.Valid() || input == nil {
		return nil, ErrInvalid
	}
	meta, err := proto.Marshal(input.Meta)
	if err != nil {
		return nil, err
	}
	result := new(Result)
	err = h.invoke(&Frame{Key: k, Kind: Request, Meta: meta, Segments: input.Segments}, func(f *Frame) error {
		if f.Kind == Failure {
			return Decode(f, nil)
		}
		msg, e := f.Message()
		if e != nil {
			return e
		}
		result.Meta = msg
		for _, s := range f.Segments {
			result.Segments = append(result.Segments, append([]byte{}, s...))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
