package wire

import (
	"reflect"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

// Projection is generated from the host's declared business records. Fields refer to the local record only.
type Projection func(any, func(string, any)) bool

func EncodeRecord(k Key, kind uint32, src any, project Projection) (*Frame, error) {
	v := reflect.ValueOf(src)
	if !k.Valid() || project == nil || !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
		return nil, ErrInvalid
	}
	if v.Kind() != reflect.Pointer {
		p := reflect.New(v.Type())
		p.Elem().Set(v)
		src = p.Interface()
	}
	f := &Frame{Key: k, Kind: kind}
	r := new(pb.Record)
	var err error
	if !project(src, func(name string, ptr any) {
		if err != nil {
			return
		}
		var item *pb.Value
		switch x := ptr.(type) {
		case *string:
			item = &pb.Value{Kind: &pb.Value_Text{Text: *x}}
		case *bool:
			item = &pb.Value{Kind: &pb.Value_Boolean{Boolean: *x}}
		case *[]byte:
			if *x == nil {
				return
			}
			item = &pb.Value{Kind: &pb.Value_Segment{Segment: f.add(*x)}}
		default:
			item, err = f.pack(reflect.ValueOf(ptr).Elem(), 1)
		}
		if err == nil && !item.GetNull() {
			r.Fields = append(r.Fields, &pb.Field{Name: &name, Value: item})
		}
	}) {
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	f.Meta, err = proto.Marshal(&pb.Message{Fields: r})
	return f, err
}
func DecodeRecord(f *Frame, msg *pb.Message, dst any, project Projection, borrow bool) error {
	if f == nil || msg == nil || project == nil {
		return ErrInvalid
	}
	dstValue := reflect.ValueOf(dst)
	if dstValue.Kind() != reflect.Pointer || dstValue.IsNil() {
		return ErrInvalid
	}
	dstValue.Elem().SetZero()
	idx := make(map[string]*pb.Value, len(msg.GetFields().GetFields()))
	for _, field := range msg.GetFields().GetFields() {
		name := field.GetName()
		if _, ok := idx[name]; ok {
			return ErrInvalid
		}
		idx[name] = field.GetValue()
	}
	var err error
	if !project(dst, func(name string, ptr any) {
		x, ok := idx[name]
		if !ok || err != nil {
			return
		}
		err = f.unpack(x, reflect.ValueOf(ptr).Elem(), borrow, 1)
	}) {
		return ErrInvalid
	}
	return err
}
