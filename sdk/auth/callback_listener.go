package auth

import (
	"net"
	"strconv"
)

// listenOAuthCallback opens a local OAuth callback listener. It binds IPv4 loopback unless host is
// set, for example to 0.0.0.0 when the login runs in a container with a published callback port.
func listenOAuthCallback(host string, port int) (net.Listener, error) {
	if host == "" {
		return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	return net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}
