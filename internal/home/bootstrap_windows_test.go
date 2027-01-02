package home

import (
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestBootstrapActualConnectionRefused(t *testing.T) {
	listener, errListen := net.Listen("tcp4", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	address := listener.Addr().String()
	if errClose := listener.Close(); errClose != nil {
		t.Fatal(errClose)
	}

	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, errDial := dialer.DialContext(t.Context(), "tcp4", address)
	if errDial == nil {
		_ = conn.Close()
		t.Fatal("unexpected connection to closed listener")
	}
	if !errors.Is(errDial, windows.WSAECONNREFUSED) {
		t.Fatalf("expected WSAECONNREFUSED, got %v", errDial)
	}
	if !transientBootstrapError(errDial) {
		t.Fatalf("connection refusal classified as permanent: %v", errDial)
	}
}

func TestBootstrapWindowsTransportErrors(t *testing.T) {
	for _, err := range []error{windows.WSAECONNRESET, windows.WSAECONNABORTED, windows.WSAENETUNREACH,
		windows.WSAEHOSTUNREACH, windows.WSAETIMEDOUT, windows.WSAESHUTDOWN, windows.ERROR_BROKEN_PIPE} {
		if !transientBootstrapError(&net.OpError{Op: "read", Err: err}) {
			t.Errorf("unexpected permanent error: %v", err)
		}
	}
	for _, err := range []error{windows.WSAEACCES, windows.WSAEINVAL} {
		if transientBootstrapError(&net.OpError{Op: "dial", Err: err}) {
			t.Errorf("unexpected retryable error: %v", err)
		}
	}
}
