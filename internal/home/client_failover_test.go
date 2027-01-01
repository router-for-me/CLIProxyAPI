package home

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestSubscriberEOFTriesUnvisitedHomesBeforeRetryingSource(t *testing.T) {
	reply := func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "CLUSTER":
			if args[1] == "BALANCE" {
				return "$11\r\n{\"ok\":true}\r\n"
			}
			return "$22\r\n{\"ok\":true,\"nodes\":[]}\r\n"
		case "GET":
			return "$2\r\n{}\r\n"
		case "SUBSCRIBE":
			return "*3\r\n$9\r\nsubscribe\r\n$6\r\nconfig\r\n:1\r\n"
		default:
			return balanceTestRedisReply(args)
		}
	}
	source, _ := newRedisCommandTestClient(t, reply)
	backup, commands := newRedisCommandTestClient(t, reply)
	// These tests exercise explicit disconnects, not short operation deadlines.
	source.testOperationTimeout = homeRedisOperationTimeout
	source.SetManagedLifetime(true)
	source.homeCfg.DisableClusterDiscovery = false
	offline, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	unavailable := clusterNode{IP: "127.0.0.1", Port: offline.Addr().(*net.TCPAddr).Port, ClientCount: 1}
	if errClose := offline.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	// The old source looks cheaper than the only reachable backup.
	source.clusterNodes = []clusterNode{
		{IP: source.homeCfg.Host, Port: source.homeCfg.Port},
		unavailable,
		{IP: backup.homeCfg.Host, Port: backup.homeCfg.Port, ClientCount: 2},
	}
	local, peer := net.Pipe()
	var dials atomic.Int32
	sub := newHomeSubscriptionClient(&redis.Options{
		Protocol: 2, DisableIdentity: true, MaxRetries: -1, DialerRetries: 1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			if dials.Add(1) != 1 {
				return nil, io.EOF
			}
			return local, nil
		},
	})
	go serveRedisCommandTestConn(peer, &redisCommandLog{}, reply)
	lifecycle := config.CredentialConcurrencyConfig{LifecycleConfigRevision: 1}
	errRun := source.RunConfigSubscriberLifetime(t.Context(), func([]byte) error {
		source.mu.Lock()
		old := source.sub
		source.sub = sub
		source.mu.Unlock()
		if errClose := old.Close(); errClose != nil {
			return errClose
		}
		return source.SetLifecycleConfig(lifecycle)
	}, func() {
		if errClose := peer.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	if !errors.Is(errRun, io.EOF) || !source.dispatchFenced.Load() || !source.releaseFenced.Load() {
		t.Fatalf("subscription loss = %v, want fenced EOF", errRun)
	}
	if dials.Load() != 1 {
		t.Errorf("subscription dialed the failed source %d times, want one dial per lifetime", dials.Load())
	}
	source.Close()
	next := source.NewLifetime()
	next.SetManagedLifetime(true)
	t.Cleanup(next.Close)
	if addr, _ := next.addr(); addr != clusterNodeAddress(unavailable) || !source.FastFailover() || next.FastFailover() {
		t.Fatalf("first recovery target = %s, want least loaded standby", addr)
	}
	errGet := next.RunConfigSubscriberLifetime(t.Context(), func([]byte) error { return fmt.Errorf("unexpected config from unavailable standby") }, nil)
	if !errors.Is(errGet, errClusterDiscoveryTransport) || !next.FastFailover() {
		t.Fatalf("standby error = %v", errGet)
	}
	next.Close()
	final := next.NewLifetime()
	final.SetManagedLifetime(true)
	t.Cleanup(final.Close)
	if addr, _ := final.addr(); addr != clusterNodeAddress(source.clusterNodes[2]) {
		t.Fatalf("second recovery target = %s, want untried backup", addr)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ready bool
	errFinal := final.RunConfigSubscriberLifetime(ctx, func([]byte) error { return final.SetLifecycleConfig(lifecycle) }, func() { ready = final.HeartbeatOK(); cancel() })
	if !ready || !errors.Is(errFinal, context.Canceled) {
		t.Fatalf("failed to activate backup: ready=%t err=%v", ready, errFinal)
	}
	if len(final.failedHomes) != 0 || final.FastFailover() {
		t.Fatal("activation did not reset failure history")
	}
	want := []string{"subscribe", redisChannelConfig, "1", "takeover", source.MembershipInstanceID()}
	if got := findRedisCommand(commands.All(), "SUBSCRIBE"); !slices.Equal(got, want) {
		t.Fatalf("subscription = %v, want %v", got, want)
	}
}

func TestRollingRestartBeforeClusterBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(config.HomeConfig{Enabled: true, Host: "seed", Port: 8327})
		client.homeCfg.Host = "peer"
		client.releaseReady = true
		client.clusterNodes = []clusterNode{{IP: "seed", Port: 8327}}
		if ok, addr := client.failoverAfterReconnectFailure(io.EOF); !ok || addr != "seed:8327" {
			t.Fatalf("first failover = %t %q", ok, addr)
		}
		// The seed returned a single-node snapshot while the peer was restarting.
		next := client.NewLifetime()
		next.failedHomes = nil
		next.releaseReady = true
		afterTTL := next.NewLifetime()
		if ok, addr := next.failoverAfterReconnectFailure(io.EOF); !ok || addr != "peer:8327" {
			t.Fatalf("second failover = %t %q, want previous peer", ok, addr)
		}
		if ok, addr := next.NewLifetime().failoverAfterReconnectFailure(io.EOF); ok {
			t.Fatalf("exhausted all targets but switched to %q", addr)
		}
		<-time.After(homeFailoverFallbackTTL)
		if ok, addr := afterTTL.failoverAfterReconnectFailure(io.EOF); ok {
			t.Fatalf("retried expired peer at %q", addr)
		}
	})
}

func TestFastFailoverRequiresTransportLoss(t *testing.T) {
	for _, tc := range []struct {
		err       error
		ambiguous bool
	}{
		{errors.New("ERR CPA certificate is already owned by an active membership"), false},
		{errors.New("ERR membership_takeover_unavailable"), false},
		{net.ErrClosed, false},
		{io.EOF, true},
	} {
		client := New(config.HomeConfig{Enabled: true, Host: "seed", Port: 8327})
		client.clusterNodes = []clusterNode{{IP: "peer", Port: 8327}}
		client.ambiguousDispatch.Store(tc.ambiguous)
		if ok, addr := client.failoverAfterReconnectFailure(tc.err); ok || client.FastFailover() {
			t.Fatalf("unexpected fast failover to %q on %v (ambiguous=%t)", addr, tc.err, tc.ambiguous)
		}
	}
}

func TestMembershipConflictKeepsReachableHome(t *testing.T) {
	client, _ := newRedisCommandTestClient(t, func(args []string) string {
		if strings.EqualFold(args[0], "CLUSTER") {
			const nodes = `{"ok":true,"nodes":[{"ip":"third","port":8327}]}`
			return fmt.Sprintf("$%d\r\n%s\r\n", len(nodes), nodes)
		}
		return balanceTestRedisReply(args)
	})
	client.testOperationTimeout = homeRedisOperationTimeout
	client.homeCfg.DisableClusterDiscovery = false
	current, _ := client.addr()
	conflict := errors.New("ERR CPA certificate is already owned by an active membership")
	for range homeReconnectFailoverThreshold + 1 {
		if ok, addr := client.failoverAfterReconnectFailure(conflict); ok || client.FastFailover() {
			t.Fatalf("ownership conflict switched to %q", addr)
		}
		client.Close()
		client = client.NewLifetime()
		t.Cleanup(client.Close)
		if switched, errRefresh := client.refreshClusterNodes(t.Context()); switched || errRefresh != nil {
			t.Fatalf("discovery did not retain %q during conflict: switched=%t err=%v", current, switched, errRefresh)
		}
	}
	if ok, addr := client.failoverAfterReconnectFailure(io.ErrUnexpectedEOF); !ok || addr != "third:8327" {
		t.Fatalf("transport failure after conflict = %t %q", ok, addr)
	}
}
