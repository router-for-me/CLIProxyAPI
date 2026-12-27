package wire

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

// Shape caches the mapping for extension records. Local-only objects must never cross the ABI.
type field struct {
	name  string
	index []int
	omit  bool
}
type shape struct {
	fields []field
	byName map[string][]int
}

var shapes sync.Map

func fields(t reflect.Type) *shape {
	if s, ok := shapes.Load(t); ok {
		return s.(*shape)
	}
	s := &shape{byName: make(map[string][]int)}
	for _, sf := range reflect.VisibleFields(t) {
		if !sf.IsExported() || sf.Anonymous || sf.Name == "HTTPClient" || sf.Name == "Handler" || sf.Type.Kind() == reflect.Chan || sf.Type.Kind() == reflect.Func {
			continue
		}
		name, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		s.fields = append(s.fields, field{name, sf.Index, strings.Contains(opts, "omitempty")})
		s.byName[name] = sf.Index
		s.byName[sf.Name] = sf.Index
	}
	shapes.Store(t, s)
	return s
}
func failure(err error) *pb.Failure {
	var detail *pluginabi.Error
	if !errors.As(err, &detail) || detail == nil {
		detail = pluginabi.NewError("plugin_error", err.Error())
	}
	return &pb.Failure{Code: &detail.Code, Message: &detail.Message, Retryable: &detail.Retryable, HttpStatus: proto.Int32(int32(detail.HTTPStatus)), RetryAfterSeconds: proto.Int64(int64(detail.RetryAfterSeconds)), CredentialScoped: &detail.CredentialScoped}
}
func fromFailure(e *pb.Failure) *pluginabi.Error {
	return &pluginabi.Error{Code: e.GetCode(), Message: e.GetMessage(), Retryable: e.GetRetryable(), HTTPStatus: int(e.GetHttpStatus()), RetryAfterSeconds: int(e.GetRetryAfterSeconds()), CredentialScoped: e.GetCredentialScoped()}
}
func Encode(key Key, kind uint32, src any) (*Frame, error) {
	return EncodeMessage(key, kind, src, &pb.Message{})
}
func EncodeMessage(key Key, kind uint32, src any, msg *pb.Message) (*Frame, error) {
	if !key.Valid() || msg == nil {
		return nil, ErrInvalid
	}
	f := &Frame{Key: key, Kind: kind}
	var meta proto.Message = msg
	if kind == Failure {
		e, ok := src.(error)
		if !ok || e == nil {
			return nil, ErrInvalid
		}
		meta = failure(e)
	} else if kind != Request && kind != Success {
		return nil, ErrInvalid
	} else if src != nil {
		val, err := f.pack(reflect.ValueOf(src), 0)
		if err != nil {
			return nil, err
		}
		msg.Fields = val.GetObject()
		if msg.Fields == nil {
			return nil, ErrInvalid
		}
	}
	raw, err := proto.Marshal(meta)
	if err != nil {
		return nil, err
	}
	f.Meta = raw
	return f, nil
}
func (f *Frame) pack(v reflect.Value, depth int) (*pb.Value, error) {
	return f.packValue(v, depth, false)
}

// Open metadata carries data, never host objects, methods or error strings.
func (f *Frame) packValue(v reflect.Value, depth int, extension bool) (*pb.Value, error) {
	if depth > 48 {
		return nil, ErrInvalid
	}
	for v.IsValid() && (v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer) {
		if v.IsNil() {
			v = reflect.Value{}
			break
		}
		if extension && (v.Kind() == reflect.Pointer || v.Type().Implements(reflect.TypeFor[error]())) {
			return nil, ErrInvalid
		}
		if e, ok := v.Interface().(error); ok && v.Type() != reflect.TypeFor[*pluginabi.Error]() && !extension {
			return &pb.Value{Kind: &pb.Value_Error{Error: failure(e)}}, nil
		}
		v = v.Elem()
		depth++
		if depth > 48 {
			return nil, ErrInvalid
		}
	}
	out := new(pb.Value)
	if !v.IsValid() || ((v.Kind() == reflect.Slice || v.Kind() == reflect.Map) && v.IsNil()) {
		out.Kind = &pb.Value_Null{Null: true}
		return out, nil
	}
	if extension && (v.Kind() == reflect.Struct || v.Type().Implements(reflect.TypeFor[error]())) {
		return nil, ErrInvalid
	}
	switch v.Kind() {
	case reflect.Bool:
		out.Kind = &pb.Value_Boolean{Boolean: v.Bool()}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		out.Kind = &pb.Value_Integer{Integer: v.Int()}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		out.Kind = &pb.Value_Unsigned{Unsigned: v.Uint()}
	case reflect.Float32, reflect.Float64:
		n := v.Float()
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, ErrInvalid
		}
		out.Kind = &pb.Value_Number{Number: n}
	case reflect.String:
		out.Kind = &pb.Value_Text{Text: v.String()}
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			out.Kind = &pb.Value_Segment{Segment: f.add(v.Bytes())}
			break
		}
		list := &pb.List{Values: make([]*pb.Value, v.Len())}
		for i := range v.Len() {
			x, e := f.packValue(v.Index(i), depth+1, extension)
			if e != nil {
				return nil, e
			}
			list.Values[i] = x
		}
		out.Kind = &pb.Value_List{List: list}
	case reflect.Struct, reflect.Map:
		if v.Type() == reflect.TypeFor[time.Time]() {
			raw, err := v.Interface().(time.Time).MarshalBinary()
			if err != nil {
				return nil, err
			}
			out.Kind = &pb.Value_Timestamp{Timestamp: raw}
			break
		}
		record := new(pb.Record)
		add := func(name string, x reflect.Value) error {
			item, err := f.packValue(x, depth+1, extension)
			if err != nil {
				return fmt.Errorf("field %s: %w", name, err)
			}
			record.Fields = append(record.Fields, &pb.Field{Name: &name, Value: item})
			return nil
		}
		if v.Kind() == reflect.Struct {
			for _, sf := range fields(v.Type()).fields {
				x, err := v.FieldByIndexErr(sf.index)
				if err != nil || sf.omit && x.IsZero() {
					continue
				}
				if errAdd := add(sf.name, x); errAdd != nil {
					return nil, errAdd
				}
			}
		} else {
			if v.Type().Key().Kind() != reflect.String {
				return nil, ErrInvalid
			}
			// A top-level map may be an explicit SDK record, not an extension.
			extension = extension || depth > 0 && v.Type().Elem() == reflect.TypeFor[any]()
			it := v.MapRange()
			for it.Next() {
				start := len(f.Segments)
				if err := add(it.Key().String(), it.Value()); err != nil {
					if v.Type().Elem() == reflect.TypeFor[any]() {
						clear(f.Segments[start:])
						f.Segments = f.Segments[:start]
						continue
					}
					return nil, err
				}
			}
		}
		out.Kind = &pb.Value_Object{Object: record}
	default:
		return nil, fmt.Errorf("%w: unsupported %s", ErrInvalid, v.Kind())
	}
	return out, nil
}

// Decode obtains owned output. Only the transport may opt into a borrowed projection.
func Decode(f *Frame, dst any) error         { return decode(f, dst, false) }
func DecodeBorrowed(f *Frame, dst any) error { return decode(f, dst, true) }
func decode(f *Frame, dst any, borrow bool) error {
	if f == nil {
		return ErrInvalid
	}
	if f.Kind == Failure {
		var fail pb.Failure
		if err := proto.Unmarshal(f.Meta, &fail); err != nil {
			return err
		}
		return fromFailure(&fail)
	}
	msg, err := f.Message()
	if err != nil {
		return err
	}
	return DecodeFields(f, msg, dst, borrow)
}
func DecodeFields(f *Frame, msg *pb.Message, dst any, borrow bool) error {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return ErrInvalid
	}
	v = v.Elem()
	v.SetZero()
	if msg.Fields == nil {
		return nil
	}
	return f.unpack(&pb.Value{Kind: &pb.Value_Object{Object: msg.Fields}}, v, borrow, 0)
}
func (f *Frame) unpack(x *pb.Value, v reflect.Value, borrow bool, depth int) error {
	if x == nil || depth > 48 {
		return ErrInvalid
	}
	if _, ok := x.Kind.(*pb.Value_Null); ok {
		v.SetZero()
		return nil
	}
	for v.Kind() == reflect.Pointer {
		v.Set(reflect.New(v.Type().Elem()))
		v = v.Elem()
	}
	if v.Kind() == reflect.Interface && v.NumMethod() == 0 {
		var t reflect.Type
		switch x.Kind.(type) {
		case *pb.Value_Integer:
			t = reflect.TypeFor[int64]()
		case *pb.Value_Unsigned:
			t = reflect.TypeFor[uint64]()
		case *pb.Value_Number:
			t = reflect.TypeFor[float64]()
		case *pb.Value_Text:
			t = reflect.TypeFor[string]()
		case *pb.Value_Boolean:
			t = reflect.TypeFor[bool]()
		case *pb.Value_Segment:
			t = reflect.TypeFor[[]byte]()
		case *pb.Value_Timestamp:
			t = reflect.TypeFor[time.Time]()
		case *pb.Value_Object:
			t = reflect.TypeFor[map[string]any]()
		case *pb.Value_List:
			t = reflect.TypeFor[[]any]()
		case *pb.Value_Error:
			v.Set(reflect.ValueOf(fromFailure(x.GetError())))
			return nil
		default:
			return ErrInvalid
		}
		a := reflect.New(t).Elem()
		if err := f.unpack(x, a, borrow, depth+1); err != nil {
			return err
		}
		v.Set(a)
		return nil
	}
	switch item := x.Kind.(type) {
	case *pb.Value_Segment:
		view, err := Resolve(f, item.Segment)
		if err != nil {
			return err
		}
		if v.Type() == reflect.TypeFor[View]() {
			v.Set(reflect.ValueOf(view))
			return nil
		}
		if v.Kind() != reflect.Slice || v.Type().Elem().Kind() != reflect.Uint8 {
			return ErrInvalid
		}
		b := f.Segments[view.i][view.start:view.end:view.end]
		if !borrow {
			b = bytes.Clone(b)
		}
		v.SetBytes(b)
	case *pb.Value_Text:
		if v.Kind() != reflect.String {
			return ErrInvalid
		}
		v.SetString(item.Text)
	case *pb.Value_Boolean:
		if v.Kind() != reflect.Bool {
			return ErrInvalid
		}
		v.SetBool(item.Boolean)
	case *pb.Value_Integer, *pb.Value_Unsigned:
		n := x.GetInteger()
		u := x.GetUnsigned()
		if _, signed := x.Kind.(*pb.Value_Integer); signed {
			u = uint64(n)
		} else {
			n = int64(u)
		}
		switch v.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if v.OverflowInt(n) || x.GetUnsigned() > math.MaxInt64 {
				return ErrInvalid
			}
			v.SetInt(n)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if x.GetInteger() < 0 || v.OverflowUint(u) {
				return ErrInvalid
			}
			v.SetUint(u)
		default:
			return ErrInvalid
		}
	case *pb.Value_Number:
		if (v.Kind() != reflect.Float32 && v.Kind() != reflect.Float64) || v.OverflowFloat(item.Number) || math.IsNaN(item.Number) || math.IsInf(item.Number, 0) {
			return ErrInvalid
		}
		v.SetFloat(item.Number)
	case *pb.Value_Timestamp:
		if v.Type() != reflect.TypeFor[time.Time]() {
			return ErrInvalid
		}
		return v.Addr().Interface().(*time.Time).UnmarshalBinary(item.Timestamp)
	case *pb.Value_Error:
		if v.Type() == reflect.TypeFor[pluginabi.Error]() {
			v.Set(reflect.ValueOf(*fromFailure(item.Error)))
			return nil
		}
		if v.Type() != reflect.TypeFor[error]() {
			return ErrInvalid
		}
		v.Set(reflect.ValueOf(fromFailure(item.Error)))
	case *pb.Value_List:
		if v.Kind() != reflect.Slice {
			return ErrInvalid
		}
		n := len(item.List.Values)
		v.Set(reflect.MakeSlice(v.Type(), n, n))
		for i, y := range item.List.Values {
			if err := f.unpack(y, v.Index(i), borrow, depth+1); err != nil {
				return err
			}
		}
	case *pb.Value_Object:
		if v.Kind() == reflect.Map && v.Type().Key().Kind() == reflect.String {
			v.Set(reflect.MakeMapWithSize(v.Type(), len(item.Object.Fields)))
		} else if v.Kind() != reflect.Struct {
			return ErrInvalid
		}
		for _, e := range item.Object.Fields {
			name := e.GetName()
			var dest reflect.Value
			if v.Kind() == reflect.Map {
				dest = reflect.New(v.Type().Elem()).Elem()
			} else {
				idx, ok := fields(v.Type()).byName[name]
				if !ok {
					continue
				}
				var err error
				dest, err = v.FieldByIndexErr(idx)
				if err != nil {
					return ErrInvalid
				}
			}
			if err := f.unpack(e.Value, dest, borrow, depth+1); err != nil {
				return fmt.Errorf("field %s: %w", name, err)
			}
			if v.Kind() == reflect.Map {
				v.SetMapIndex(reflect.ValueOf(name).Convert(v.Type().Key()), dest)
			}
		}
	default:
		return ErrInvalid
	}
	return nil
}
