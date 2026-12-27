package wire

import (
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestV2BindingVectors(t *testing.T) {
	k := Key{Host, 7}
	f, e := Encode(k, Failure, &pluginabi.Error{Code: "credential_quota", Message: "busy", HTTPStatus: 429, RetryAfterSeconds: 12, CredentialScoped: true})
	if e != nil {
		t.Fatal(e)
	}
	var out pluginabi.Error
	var got *pluginabi.Error
	if err := Decode(f, &out); !errors.As(err, &got) || got.HTTPStatus != 429 || got.RetryAfterSeconds != 12 || !got.CredentialScoped {
		t.Fatalf("lost error detail: %+v", got)
	}
}

func TestV2HostDoesNotPublishRejectedResult(t *testing.T) {
	var out struct{ Body []byte }
	out.Body = []byte("before")
	h := HostClient{invoke: func(in *Frame, consume func(*Frame) error) error {
		reply, err := Encode(in.Key, Success, struct{ Body []byte }{[]byte("staged")})
		if err != nil {
			t.Fatal(err)
		}
		if err = consume(reply); err != nil {
			t.Fatal(err)
		}
		return ErrInvalid
	}}
	if err := h.Do("host.http.do", struct{}{}, &out, false); err == nil || string(out.Body) != "before" {
		t.Fatal(err, string(out.Body))
	}
}
func TestV2ExpiredCall(t *testing.T) {
	f, err := Encode(Key{Plugin, 24}, Request, struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	f.Expire()
	if err = Decode(f, &struct{}{}); !errors.Is(err, ErrExpired) {
		t.Fatal(err)
	}
}
