package home

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
	log "github.com/sirupsen/logrus"
)

// BootstrapConfig is only for the private startup client. Runtime subscribers
// use their supervisor's retry policy and must not nest another retry loop.
func (c *Client) BootstrapConfig(ctx context.Context) ([]byte, error) {
	return retryBootstrap(ctx, "config", func(ctx context.Context) ([]byte, error) {
		raw, errGet := c.GetConfig(ctx)
		if ctx.Err() == nil && transientBootstrapError(errGet) {
			c.closeBootstrapPools()
			c.markReconnectFailure("bootstrap", errGet)
		}
		return raw, errGet
	})
}

// BootstrapPluginSync retries only the read of the plan, never the installation.
func (c *Client) BootstrapPluginSync(ctx context.Context, request pluginstore.PluginSyncRequest) (pluginstore.PluginSyncResponse, error) {
	return retryBootstrap(ctx, "plugin sync", func(ctx context.Context) (pluginstore.PluginSyncResponse, error) {
		return c.GetPluginSync(ctx, request)
	})
}

// IsTransientSubscriptionError only selects the startup backoff. It never
// authorizes repeating a command or claiming an existing membership.
func IsTransientSubscriptionError(err error) bool {
	if IsMembershipConflictError(err) || IsMembershipTakeoverUnavailableError(err) {
		return true
	}
	var reply redis.Error
	if errors.As(err, &reply) {
		return isRebalanceLockReply(reply)
	}
	return transientBootstrapError(err)
}

// Do not retry every discovery error. It can wrap local TLS configuration
// errors, and Home can give a definitive rejection of our identity.
func transientBootstrapError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTemporary || dns.IsTimeout
	}
	var reply redis.Error
	if errors.As(err, &reply) {
		return reply.Error() == "ERR runtime not ready"
	}
	return isTimeoutError(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) ||
		transientWinsockError(err)
}

// retryBootstrap shares the caller's startup budget across all attempts.
// Only use it for reads or a dial before the first byte of a write.
func retryBootstrap[T any](ctx context.Context, operation string, run func(context.Context) (T, error)) (T, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var zero T
	start := time.Now()
	delay := 200 * time.Millisecond
	for attempt := 1; ; attempt++ {
		if errContext := ctx.Err(); errContext != nil {
			return zero, errContext
		}
		value, errRun := run(ctx)
		if errRun == nil {
			if attempt > 1 {
				log.Infof("Home bootstrap %s recovered: attempts=%d elapsed=%s", operation, attempt, time.Since(start))
			}
			return value, nil
		}
		if !transientBootstrapError(errRun) || ctx.Err() != nil {
			return zero, errRun
		}
		wait := delay/2 + rand.N(delay/2)
		log.Warnf("Home bootstrap %s unavailable: attempt=%d elapsed=%s retry_in=%s error=%v", operation, attempt, time.Since(start), wait, errRun)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, fmt.Errorf("Home bootstrap %s after %d attempts: %w (last error: %v)", operation, attempt, ctx.Err(), errRun)
		case <-timer.C:
		}
		delay = min(2*delay, 2*time.Second)
	}
}
