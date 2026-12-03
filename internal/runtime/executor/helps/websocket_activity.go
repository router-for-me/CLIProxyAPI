package helps

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// WebsocketActivityConn measures progress below TLS and WebSocket framing, so
// partial messages and uploads refresh liveness before a whole message completes.
type WebsocketActivityConn struct {
	net.Conn
	mu                           sync.Mutex
	idle, heartbeat              time.Duration
	last                         time.Time
	timer                        *time.Timer
	dataTransfers                atomic.Int32
	closed, expired, pongRunning bool
	queuedPong                   func() error
}

func NewWebsocketActivityConn(conn net.Conn) *WebsocketActivityConn {
	return &WebsocketActivityConn{Conn: conn}
}

// Start runs only after the handshake, leaving handshake deadlines unchanged.
func (c *WebsocketActivityConn) Start(idle, heartbeat time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.idle, c.heartbeat, c.last = idle, heartbeat, time.Now()
	c.timer = time.AfterFunc(idle, c.expire)
}

func (c *WebsocketActivityConn) resetLocked() {
	if c.timer == nil || c.closed {
		return
	}
	timeout := c.idle
	if c.pongRunning {
		timeout = c.heartbeat
	}
	c.timer.Reset(max(0, time.Until(c.last.Add(timeout))))
}

// BeginDataTransfer and EndDataTransfer bracket a data message read or a
// chunked upload. Reads and writes can overlap on the same connection.
func (c *WebsocketActivityConn) BeginDataTransfer() { c.dataTransfers.Add(1) }
func (c *WebsocketActivityConn) EndDataTransfer()   { c.dataTransfers.Add(-1) }

func (c *WebsocketActivityConn) progress(n int, err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired {
		return os.ErrDeadlineExceeded
	}
	if n > 0 {
		c.last = time.Now()
		// Keep a partial transfer alive even when it spans a full read deadline.
		// Between messages the session decides whether a heartbeat may renew it.
		if c.timer != nil && c.dataTransfers.Load() > 0 {
			_ = c.Conn.SetReadDeadline(c.last.Add(c.idle))
		}
		c.resetLocked()
	}
	return err
}

func (c *WebsocketActivityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, c.progress(n, err)
}

func (c *WebsocketActivityConn) Write(p []byte) (int, error) {
	total := 0
	// Bound each transport write so completed parts of a large upload count as
	// progress, even when the outer TLS/WebSocket write is still pending.
	for len(p) > 0 {
		size := min(len(p), 16*1024)
		n, err := c.Conn.Write(p[:size])
		total += n
		err = c.progress(n, err)
		if err != nil {
			return total, err
		}
		if n != size {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

func (c *WebsocketActivityConn) expire() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	timeout := c.idle
	if c.pongRunning {
		timeout = c.heartbeat
	}
	if time.Since(c.last) < timeout {
		c.resetLocked()
		c.mu.Unlock()
		return
	}
	c.expired, c.closed = true, true
	c.timer.Stop()
	c.mu.Unlock()
	_ = c.Conn.Close()
}

func (c *WebsocketActivityConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.queuedPong = nil
	if c.timer != nil {
		c.timer.Stop()
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

// QueuePong keeps the reader running while a control write waits for the data
// writer. At most one worker and one pending (latest) Pong are retained.
func (c *WebsocketActivityConn) QueuePong(write func() error) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return net.ErrClosed
	}
	c.queuedPong = write
	if c.pongRunning {
		c.mu.Unlock()
		return nil
	}
	c.pongRunning = true
	c.resetLocked()
	c.mu.Unlock()
	go c.writePongs()
	return nil
}

func (c *WebsocketActivityConn) writePongs() {
	for {
		c.mu.Lock()
		write := c.queuedPong
		c.queuedPong = nil
		if c.closed || write == nil {
			c.pongRunning = false
			c.resetLocked()
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		if err := write(); err != nil {
			_ = c.Close()
			return
		}
	}
}

// WebsocketActivity follows TLS wrappers to the tracked transport.
func WebsocketActivity(conn *websocket.Conn) *WebsocketActivityConn {
	if conn == nil {
		return nil
	}
	raw := conn.NetConn()
	for raw != nil {
		if activity, ok := raw.(*WebsocketActivityConn); ok {
			return activity
		}
		wrapper, ok := raw.(interface{ NetConn() net.Conn })
		if !ok {
			return nil
		}
		raw = wrapper.NetConn()
	}
	return nil
}

func WriteWebsocketPong(conn *websocket.Conn, write func() error) error {
	if activity := WebsocketActivity(conn); activity != nil {
		return activity.QueuePong(write)
	}
	return write()
}
