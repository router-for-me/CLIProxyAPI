package native

import (
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

func TestV2ReviewFailureCommit(t *testing.T) {
	k := wire.Key{Direction: wire.Host, ID: 7}
	for _, rc := range []int32{0, 3} {
		ticket := Begin(k, func(f *wire.Frame) error { return wire.Decode(f, nil) })
		status := Reply(ticket, func() (*wire.Frame, error) {
			return wire.Encode(k, wire.Failure, &pluginabi.Error{Code: "quota", Message: "limited", HTTPStatus: 429, Retryable: true, RetryAfterSeconds: 3, CredentialScoped: true})
		})
		err := Finish(ticket, rc)
		var detail *pluginabi.Error
		if status != 0 || err == nil || errors.As(err, &detail) != (rc == 0) || rc == 0 && (!detail.CredentialScoped || !detail.Retryable || detail.HTTPStatus != 429 || detail.RetryAfterSeconds != 3) {
			t.Errorf("rc=%d status=%d error=%v", rc, status, err)
		}
	}
	id := Begin(k, nil)
	if Reply(id, func() (*wire.Frame, error) { return &wire.Frame{Kind: wire.Failure, Meta: []byte{255}}, nil }) == 0 || Finish(id, 0) == nil {
		t.Fatal("accepted invalid failure")
	}
}
