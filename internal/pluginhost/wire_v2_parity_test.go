package pluginhost

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"google.golang.org/protobuf/proto"
)

// Populate nested DTOs without introducing live credentials, network clients or handlers.
func sampleFields(v reflect.Value, depth int) {
	if depth > 12 || !v.CanSet() {
		return
	}
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(time.Unix(1, 2).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		sampleFields(v.Elem(), depth+1)
	case reflect.Struct:
		for i := range v.NumField() {
			sampleFields(v.Field(i), depth+1)
		}
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(3)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.25)
	case reflect.String:
		v.SetString("test")
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		k := reflect.New(v.Type().Key()).Elem()
		value := reflect.New(v.Type().Elem()).Elem()
		sampleFields(k, depth+1)
		sampleFields(value, depth+1)
		v.SetMapIndex(k, value)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte("{}"))
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		sampleFields(v.Index(0), depth+1)
	case reflect.Interface:
		if v.NumMethod() == 0 {
			v.Set(reflect.ValueOf("sample"))
		}
	}
}
func TestV2PopulatedMethodParity(t *testing.T) {
	for k, m := range binaryMethods {
		for i, newRecord := range []func() any{m.request, m.result} {
			src, dst, legacy := newRecord(), newRecord(), newRecord()
			sampleFields(reflect.ValueOf(src).Elem(), 0)
			frame, err := encodeV2(k, uint32(i+1), src)
			if err == nil {
				err = decodeV2(frame, dst)
			}
			if err != nil || !reflect.DeepEqual(src, dst) {
				t.Errorf("%s %T: binary round trip: %v", k.Name(), src, err)
				continue
			}
			raw, err := json.Marshal(src)
			if err == nil {
				err = json.Unmarshal(raw, legacy)
			}
			if err != nil || !reflect.DeepEqual(dst, legacy) {
				t.Errorf("%s %T: legacy mismatch: %v", k.Name(), src, err)
			}
		}
	}
}
func TestV2TransformFastPath(t *testing.T) {
	for _, body := range [][]byte{nil, {}, bytes.Repeat([]byte{1}, 65536)} {
		for _, in := range []any{pluginapi.RequestTransformRequest{FromFormat: "☃", Stream: true, Body: body}, pluginapi.ResponseTransformRequest{OriginalRequest: body, TranslatedRequest: body, Body: body, Model: string(bytes.Repeat([]byte("a"), 256))}} {
			k := wire.Key{Direction: wire.Plugin, ID: 28}
			if _, ok := in.(pluginapi.ResponseTransformRequest); ok {
				k.ID = 35
			}
			a, err := encodeV2(k, wire.Request, in)
			if err != nil {
				t.Fatal(err)
			}
			b, err := wire.EncodeRecord(k, wire.Request, in, binaryFields)
			if err != nil {
				t.Fatal(err)
			}
			x, e := a.Message()
			y, _ := b.Message()
			if e != nil || !proto.Equal(x, y) || !reflect.DeepEqual(a.Segments, b.Segments) {
				t.Fatal(k, e)
			}
		}
	}
}
func TestV2CancelDoesNotBorrowReusedCallerBody(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	src := []byte("stable")
	c := newGuardedPluginClient(testBinaryClient{func(f *wire.Frame, consume func(*wire.Frame) error) error {
		close(started)
		<-release
		if len(f.Segments) != 1 || string(f.Segments[0]) != "stable" {
			t.Error("caller changed in-flight input")
		}
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = callPlugin[pluginapi.PayloadResponse](ctx, c, "request.translate", pluginapi.RequestTransformRequest{Body: src})
	}()
	<-started
	cancel()
	<-done
	clear(src)
	close(release)
	c.Shutdown()
}

func TestV2UsageOmitsDefaultValues(t *testing.T) {
	k, _ := wire.Lookup(wire.Plugin, "usage.handle")
	n := int64(0)
	src := pluginapi.UsageRecord{Provider: "provider", Detail: pluginapi.UsageDetail{TextInputTokens: &n}}
	f, err := encodeV2(k, wire.Request, src)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := f.Message()
	if err != nil || len(msg.GetFields().GetFields()) != 2 {
		t.Fatal("default fields inflated usage record", err)
	}
	var dst pluginapi.UsageRecord
	if err = decodeV2(f, &dst); err != nil || !reflect.DeepEqual(src, dst) {
		t.Fatal("lost explicit zero", err)
	}
}
