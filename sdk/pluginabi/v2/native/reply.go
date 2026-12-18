package native

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

var replies sync.Map
var sequence atomic.Uint64

type slot struct {
	sync.Mutex
	key          wire.Key
	used, closed bool
	err          error
	business     *pluginabi.Error
	consume      func(*wire.Frame) error
}

func Begin(k wire.Key, consume func(*wire.Frame) error) uint64 {
	id := sequence.Add(1)
	replies.Store(id, &slot{key: k, consume: consume})
	return id
}
func Reply(ticket uint64, read func() (*wire.Frame, error)) (rc int32) {
	value, ok := replies.Load(ticket)
	if !ok {
		return 1
	}
	s := value.(*slot)
	s.Lock()
	defer s.Unlock()
	if s.closed || s.used {
		s.err = wire.ErrInvalid
		return 1
	}
	s.used = true
	defer func() {
		if recover() != nil {
			s.err = wire.ErrInvalid
			rc = 1
		}
	}()
	f, err := read()
	if err != nil || f == nil || (f.Kind != wire.Success && f.Kind != wire.Failure) {
		s.err = wire.ErrInvalid
		return 1
	}
	defer f.Expire()
	f.Key = s.key
	if f.Kind == wire.Failure {
		// A well-formed business failure is a successful transport reply.
		if errDecode := wire.Decode(f, nil); !errors.As(errDecode, &s.business) {
			s.err = wire.ErrInvalid
		}
	} else if s.consume != nil {
		s.err = s.consume(f)
	}
	if s.err != nil {
		return 1
	}
	return 0
}
func Finish(ticket uint64, rc int32) error {
	x, ok := replies.LoadAndDelete(ticket)
	if !ok {
		return wire.ErrExpired
	}
	s := x.(*slot)
	s.Lock()
	defer s.Unlock()
	s.closed = true
	if s.err != nil {
		return s.err
	}
	if rc != 0 {
		return fmt.Errorf("native call %s failed: %d", s.key.Name(), rc)
	}
	if s.business != nil {
		return s.business
	}
	if !s.used && !s.key.Void() {
		return fmt.Errorf("missing native reply to %s", s.key.Name())
	}
	return nil
}
