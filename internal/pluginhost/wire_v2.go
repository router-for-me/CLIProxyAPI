package pluginhost

import (
	"errors"
	"reflect"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:generate go run ./internal/genwire

type rpcPatchInput struct{ Body []byte }
type binaryMethod struct{ request, result func() any }

func newBinaryRecord[T any]() any { return new(T) }
func encodeV2(k wire.Key, kind uint32, src any) (*wire.Frame, error) {
	if _, ok := binaryMethods[k]; !ok {
		return nil, wire.ErrInvalid
	}
	if kind == wire.Failure {
		return wire.Encode(k, kind, src)
	}
	if kind == wire.Request && k.Direction == wire.Plugin {
		switch t := src.(type) {
		case pluginapi.UsageRecord:
			// Usage has many optional counters. Preserve explicit zero pointers and empty collections.
			return wire.EncodeRecord(k, kind, src, func(record any, visit func(string, any)) bool {
				return binaryFields(record, func(name string, ptr any) {
					if !reflect.ValueOf(ptr).Elem().IsZero() {
						visit(name, ptr)
					}
				})
			})
		case pluginapi.RequestTransformRequest:
			return encodeTransform(k, t.FromFormat, t.ToFormat, t.Model, t.Stream, nil, nil, t.Body)
		case pluginapi.ResponseTransformRequest:
			return encodeTransform(k, t.FromFormat, t.ToFormat, t.Model, t.Stream, t.OriginalRequest, t.TranslatedRequest, t.Body)
		}
	}
	return wire.EncodeRecord(k, kind, src, binaryFields)
}
func decodeV2(f *wire.Frame, dst any) error {
	if f.Kind == wire.Failure {
		err := wire.Decode(f, nil)
		var detail *pluginabi.Error
		if errors.As(err, &detail) {
			return rpcStreamError("plugin call failed", detail)
		}
		return err
	}
	msg, err := f.Message()
	if err != nil {
		return err
	}
	return decodeRecord(f, msg, dst)
}
func decodeRecord(f *wire.Frame, msg *pb.Message, dst any) error {
	return wire.DecodeRecord(f, msg, dst, binaryFields, false)
}
