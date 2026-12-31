package home

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strconv"
	"sync/atomic"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

const maxHomeAICodeTokenResponseBytes = 64 << 10

var errHomeAICodeTokenResponseLimit = errors.New("home: aicode-token response exceeds size limit")

// boundedAICodeTokenGET uses the existing Home dialer and Redis authentication
// handshake. A dedicated connection bounds the read-only GET before go-redis
// allocates a buffer from the declared bulk length.
func boundedAICodeTokenGET(ctx context.Context, template *redis.Options, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, homeRefreshOperationTimeout)
	defer cancel()
	options := cloneRedisOptions(template)
	options.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	options.MaxRetries = -1
	options.PoolSize = 1
	options.MinIdleConns = 0
	baseDialer := options.Dialer
	if baseDialer == nil {
		baseDialer = redis.NewDialer(options)
	}
	var ready atomic.Bool
	options.Dialer = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		conn, errDial := baseDialer(dialCtx, network, address)
		if errDial != nil {
			return nil, errDial
		}
		return &boundedAICodeTokenConn{Conn: newPluginSyncCancelableConn(ctx, conn), ready: &ready}, nil
	}
	onConnect := options.OnConnect
	options.OnConnect = func(connectCtx context.Context, conn *redis.Conn) error {
		if onConnect != nil {
			if errConnect := onConnect(connectCtx, conn); errConnect != nil {
				return errConnect
			}
		}
		ready.Store(true)
		return nil
	}
	client := redis.NewClient(options)
	raw, errGet := client.Get(ctx, key).Bytes()
	errClose := client.Close()
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}
	return raw, errors.Join(errGet, errClose)
}

type boundedAICodeTokenConn struct {
	net.Conn
	ready  *atomic.Bool
	reader *bufio.Reader
}

func (c *boundedAICodeTokenConn) Read(p []byte) (int, error) {
	if !c.ready.Load() {
		// Prevent read-ahead into the checked reply during the Redis handshake.
		return c.Conn.Read(p[:min(len(p), 1)])
	}
	if c.reader == nil {
		c.reader = bufio.NewReader(c.Conn)
		// Inspect the first line without consuming any bytes for go-redis.
		for size := 1; ; size++ {
			line, errPeek := c.reader.Peek(size)
			if errors.Is(errPeek, bufio.ErrBufferFull) {
				return 0, errHomeAICodeTokenResponseLimit
			}
			if errPeek != nil {
				return 0, errPeek
			}
			if line[size-1] != '\n' {
				continue
			}
			if size < 3 || line[size-2] != '' {
				return 0, errors.New("home: invalid aicode-token RESP reply")
			}
			switch line[0] {
			case '$', '=', '!':
				n, errLength := strconv.ParseInt(string(line[1:size-2]), 10, 64)
				if errLength != nil || n > maxHomeAICodeTokenResponseBytes || (n < 0 && !(n == -1 && line[0] == '$')) {
					return 0, errHomeAICodeTokenResponseLimit
				}
			case '+', '-', '_':
			default:
				return 0, errors.New("home: invalid aicode-token RESP reply type")
			}
			break
		}
	}
	return c.reader.Read(p)
}
