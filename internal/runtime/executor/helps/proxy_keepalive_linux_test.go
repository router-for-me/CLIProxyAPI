package helps

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestStampProxyKeepAlive(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errClose := listener.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	conn, err := (&net.Dialer{KeepAlive: -1}).Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errClose := conn.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	if stampProxyKeepAlive(conn) != conn {
		t.Fatal("expected the original TCP connection")
	}
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if errControl := raw.Control(func(fd uintptr) {
		for _, opt := range []struct {
			name             string
			level, key, want int
		}{
			{"SO_KEEPALIVE", unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
			{"TCP_KEEPIDLE", unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 30},
			{"TCP_KEEPINTVL", unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, 5},
			{"TCP_KEEPCNT", unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 4},
		} {
			got, errGet := unix.GetsockoptInt(int(fd), opt.level, opt.key)
			if errGet != nil {
				t.Errorf("%s: %v", opt.name, errGet)
			} else if got != opt.want {
				t.Errorf("%s = %d, want %d", opt.name, got, opt.want)
			}
		}
	}); errControl != nil {
		t.Fatal(errControl)
	}
}
