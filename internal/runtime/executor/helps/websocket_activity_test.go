package helps

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestWebsocketActivityDirectionalProgress(t *testing.T) {
	for _, direction := range []string{"read", "write"} {
		for _, pendingPong := range []bool{false, true} {
			name := direction + "/idle"
			if pendingPong {
				name = direction + "/pong"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					local, peer := net.Pipe()
					defer func() { _ = peer.Close() }()
					c := NewWebsocketActivityConn(local)
					defer func() { _ = c.Close() }()
					c.Start(30*time.Second, 10*time.Second)
					c.BeginDataTransfer()
					defer c.EndDataTransfer()
					if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
						t.Fatal(err)
					}
					releasePong := make(chan struct{})
					defer close(releasePong)
					if pendingPong {
						if err := c.QueuePong(func() error { <-releasePong; return net.ErrClosed }); err != nil {
							t.Fatal(err)
						}
					}
					// Virtual time: activity continues longer than both timeout windows.
					for range 5 {
						time.Sleep(9 * time.Second)
						done := make(chan error, 1)
						if direction == "read" {
							go func() { _, err := peer.Write([]byte("x")); done <- err }()
							if _, err := c.Read(make([]byte, 1)); err != nil {
								t.Fatal(err)
							}
						} else {
							go func() { _, err := io.ReadFull(peer, make([]byte, 1)); done <- err }()
							if _, err := c.Write([]byte("x")); err != nil {
								t.Fatal(err)
							}
						}
						if err := <-done; err != nil {
							t.Fatal(err)
						}
					}
					timeout := 30 * time.Second
					if pendingPong {
						timeout = 10 * time.Second
					}
					time.Sleep(timeout - time.Second)
					synctest.Wait()
					c.mu.Lock()
					closed := c.closed
					c.mu.Unlock()
					if closed {
						t.Fatal("connection expired before its full idle window")
					}
					time.Sleep(time.Second)
					synctest.Wait()
					if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatalf("idle error = %v", err)
					}
				})
			})
		}
	}
}

func TestWebsocketActivityPartialUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		c := NewWebsocketActivityConn(local)
		defer func() { _ = c.Close() }()
		c.Start(30*time.Second, 10*time.Second)
		if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{})
		defer close(release)
		if err := c.QueuePong(func() error { <-release; return nil }); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			c.BeginDataTransfer()
			_, err := c.Write(make([]byte, 4*16*1024))
			c.EndDataTransfer()
			done <- err
		}()
		for range 4 {
			time.Sleep(9 * time.Second)
			if _, err := io.ReadFull(peer, make([]byte, 16*1024)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		go func() { _, err := peer.Write([]byte("x")); done <- err }()
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			t.Fatalf("read after a progressing upload: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestWebsocketActivityPongCompletionAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		c := NewWebsocketActivityConn(local)
		c.Start(30*time.Second, 10*time.Second)
		if err := c.QueuePong(func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(11 * time.Second)
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			t.Fatal("completed pong retained the heartbeat timeout")
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if err := c.QueuePong(func() error { return nil }); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("queue after close: %v", err)
		}
		c.mu.Lock()
		expired := c.expired
		c.mu.Unlock()
		if expired {
			t.Fatal("timer ran after explicit close")
		}
	})
}

func TestWebsocketActivityPongCoalescing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		c := NewWebsocketActivityConn(local)
		defer func() { _ = c.Close() }()
		c.Start(30*time.Second, 10*time.Second)
		release := make(chan struct{})
		if err := c.QueuePong(func() error { <-release; return nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		called := 0
		for i := range 100 {
			if err := c.QueuePong(func() error {
				called++
				if i != 99 {
					t.Errorf("unexpected queued pong %d", i)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		close(release)
		synctest.Wait()
		if called != 1 {
			t.Fatalf("queued writes = %d", called)
		}
	})
}

func TestWebsocketActivityStalledWritesExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		c := NewWebsocketActivityConn(local)
		defer func() { _ = c.Close() }()
		c.Start(30*time.Second, 10*time.Second)
		upload := make(chan error, 1)
		pong := make(chan error, 1)
		writeReleased := make(chan struct{})
		go func() {
			_, err := c.Write(make([]byte, 32*1024))
			close(writeReleased)
			upload <- err
		}()
		if err := c.QueuePong(func() error {
			<-writeReleased
			_, err := c.Write([]byte("pong"))
			pong <- err
			return err
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		for _, result := range []<-chan error{upload, pong} {
			select {
			case err := <-result:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("blocked write error: %v", err)
				}
			default:
				t.Fatal("blocked write survived inactivity timeout")
			}
		}
	})
}
