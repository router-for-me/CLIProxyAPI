package helps

import (
	"crypto/tls"
	"net/http"
	"reflect"
	"unsafe"

	log "github.com/sirupsen/logrus"
)

var (
	httpTransportPtrType = reflect.TypeOf((*http.Transport)(nil))
	roundTripperType     = reflect.TypeOf((*http.RoundTripper)(nil)).Elem()
)

// insecureTLSConfig returns a cloned TLS config with certificate verification disabled.
func insecureTLSConfig(base *tls.Config) *tls.Config {
	var out *tls.Config
	if base != nil {
		out = base.Clone()
	} else {
		out = &tls.Config{}
	}
	out.InsecureSkipVerify = true
	return out
}

// ApplyInsecureTLS configures a freshly built transport to skip certificate
// verification while preserving its existing TLS settings.
func ApplyInsecureTLS(transport *http.Transport) {
	if transport == nil {
		return
	}
	transport.TLSClientConfig = insecureTLSConfig(transport.TLSClientConfig)
}

// WithInsecureTLS returns a RoundTripper that skips TLS certificate verification
// without mutating shared transports. Standard *http.Transport values are cloned;
// common wrappers around an *http.Transport are cloned recursively. If a custom
// RoundTripper cannot be configured, the setting is surfaced in the log instead
// of being silently ignored.
func WithInsecureTLS(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if transport, ok := rt.(*http.Transport); ok {
		if transport == nil {
			return rt
		}
		cloned := transport.Clone()
		ApplyInsecureTLS(cloned)
		return cloned
	}
	if cloned, ok := cloneRoundTripperWithInsecureTLS(reflect.ValueOf(rt), 0); ok {
		if wrapped, okCast := cloned.Interface().(http.RoundTripper); okCast {
			return wrapped
		}
	}
	log.Warnf("insecure TLS: custom RoundTripper %T cannot be configured; preserving it unchanged", rt)
	return rt
}

func cloneRoundTripperWithInsecureTLS(v reflect.Value, depth int) (reflect.Value, bool) {
	if !v.IsValid() || depth > 16 {
		return v, false
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		updated, changed := cloneRoundTripperWithInsecureTLS(v.Elem(), depth+1)
		if !changed || !updated.Type().AssignableTo(v.Type()) {
			return v, false
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(updated)
		return out, true
	case reflect.Pointer:
		if v.IsNil() {
			return v, false
		}
		if v.Type() == httpTransportPtrType {
			transport := v.Interface().(*http.Transport)
			cloned := transport.Clone()
			ApplyInsecureTLS(cloned)
			return reflect.ValueOf(cloned), true
		}
		if v.Elem().Kind() != reflect.Struct {
			return v, false
		}
		elem, changed := cloneRoundTripperStruct(v.Elem(), depth+1)
		if !changed {
			return v, false
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(elem)
		return out, true
	case reflect.Struct:
		return cloneRoundTripperStruct(v, depth)
	default:
		return v, false
	}
}

func cloneRoundTripperStruct(v reflect.Value, depth int) (reflect.Value, bool) {
	if !v.CanAddr() {
		addressable := reflect.New(v.Type()).Elem()
		addressable.Set(v)
		v = addressable
	}
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	changed := false
	for i := range v.NumField() {
		fieldInfo := v.Type().Field(i)
		if !fieldMayHoldRoundTripper(fieldInfo.Type) {
			continue
		}
		field := readableValue(v.Field(i))
		updated, fieldChanged := cloneRoundTripperWithInsecureTLS(field, depth+1)
		if !fieldChanged {
			continue
		}
		setReflectValue(out.Field(i), updated)
		changed = true
	}
	return out, changed
}

func fieldMayHoldRoundTripper(t reflect.Type) bool {
	if t.Implements(roundTripperType) {
		return true
	}
	return t.Kind() != reflect.Pointer && t.Kind() != reflect.Interface &&
		reflect.PointerTo(t).Implements(roundTripperType)
}

func readableValue(v reflect.Value) reflect.Value {
	if v.CanInterface() {
		return v
	}
	return reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
}

func setReflectValue(dst, src reflect.Value) {
	if !dst.CanSet() {
		dst = reflect.NewAt(dst.Type(), unsafe.Pointer(dst.UnsafeAddr())).Elem()
	}
	dst.Set(src)
}
