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

	"github.com/MoeForge/moego/json"
	"github.com/redis/go-redis/v9"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func failoverTestReply(args []string) string {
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

func TestSubscriberEOFTriesUnvisitedHomesBeforeRetryingSource(t *testing.T) {
	source, _ := newRedisCommandTestClient(t, failoverTestReply)
	backup, commands := newRedisCommandTestClient(t, failoverTestReply)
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
	go serveRedisCommandTestConn(peer, &redisCommandLog{}, failoverTestReply)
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

func TestSubscriberRegistrationFailureRetainsFailedHomes(t *testing.T) {
	for _, operation := range []string{"ENABLE", "RESULT"} {
		t.Run(operation, func(t *testing.T) {
			standby, _ := newRedisCommandTestClient(t, func(args []string) string {
				if len(args) >= 3 && args[2] == operation {
					return ""
				}
				return failoverTestReply(args)
			})
			healthy, _ := newRedisCommandTestClient(t, failoverTestReply)
			source := New(config.HomeConfig{Enabled: true, Host: "seed", Port: 8327})
			source.homeCfg.Host = "source"
			source.releaseReady = true
			source.clusterNodes = []clusterNode{
				{IP: "source", Port: 8327},
				{IP: standby.homeCfg.Host, Port: standby.homeCfg.Port, ClientCount: 1},
				{IP: healthy.homeCfg.Host, Port: healthy.homeCfg.Port, ClientCount: 2},
			}
			if operation == "RESULT" {
				source.balance.request.ID, source.balance.result = "pending", "failed"
			}
			if ok, addr := source.failoverAfterReconnectFailure(io.EOF); !ok || addr != clusterNodeAddress(source.clusterNodes[1]) {
				t.Fatalf("first target = %s, want standby", addr)
			}
			source.Close()
			client := source.NewLifetime()
			client.SetManagedLifetime(true)
			apply := func([]byte) error {
				return client.SetLifecycleConfig(config.CredentialConcurrencyConfig{LifecycleConfigRevision: 1})
			}
			errRun := client.RunConfigSubscriberLifetime(t.Context(), apply, func() { t.Error("published before registration") })
			client.Close()
			if !errors.Is(errRun, io.EOF) || !client.FastFailover() {
				t.Fatalf("failed %s = %v, want transport failover", operation, errRun)
			}
			if client.previousHome.IP != "source" {
				t.Fatalf("failed %s replaced the last working Home with %q", operation, client.previousHome.IP)
			}
			client = client.NewLifetime()
			t.Cleanup(client.Close)
			if addr, _ := client.addr(); addr != clusterNodeAddress(source.clusterNodes[2]) {
				t.Fatalf("target after %s = %s, want the untried Home", operation, addr)
			}
			client.SetManagedLifetime(true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errRun = client.RunConfigSubscriberLifetime(ctx, apply, cancel)
			if !errors.Is(errRun, context.Canceled) || len(client.failedHomes) != 0 || client.balance.result != "" {
				t.Fatalf("recovery = %v, failed Homes=%v, pending result=%q", errRun, client.failedHomes, client.balance.result)
			}
		})
	}
}

func TestSubscriberReconsidersSourceAfterStandbyErrors(t *testing.T) {
	for _, failure := range []string{"GET", "config apply", "ENABLE"} {
		t.Run(failure, func(t *testing.T) {
			client, _ := newRedisCommandTestClient(t, func([]string) string { return "" })
			client.homeCfg.DisableClusterDiscovery = false
			client.testOperationTimeout = homeRedisOperationTimeout
			seedAddr, _ := client.addr()
			// The previous source looks idle in the latest discovery response.
			nodes, errMarshal := json.Marshal(clusterNodesEnvelope{OK: true, Nodes: []clusterNode{
				{IP: client.homeCfg.Host, Port: client.homeCfg.Port},
			}})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			standby, _ := newRedisCommandTestClient(t, func(args []string) string {
				if len(args) >= 2 && args[1] == "NODES" {
					return fmt.Sprintf("$%d\r\n%s\r\n", len(nodes), nodes)
				}
				if failure == "GET" && strings.EqualFold(args[0], "GET") ||
					failure == "ENABLE" && len(args) >= 3 && args[2] == "ENABLE" {
					return "-ERR runtime not ready\r\n"
				}
				return failoverTestReply(args)
			})
			client.clusterNodes = []clusterNode{{IP: standby.homeCfg.Host, Port: standby.homeCfg.Port}}
			switched, standbyAddr := client.failoverAfterReconnectFailure(io.EOF)
			client.Close()
			if !switched {
				t.Fatal("did not select the standby")
			}
			for attempt := 1; attempt <= homeReconnectFailoverThreshold; attempt++ {
				client = client.NewLifetime()
				client.SetManagedLifetime(true)
				errRun := client.RunConfigSubscriberLifetime(t.Context(), func([]byte) error {
					if failure == "config apply" {
						// An EOF in the local callback is not a transport error.
						return io.ErrUnexpectedEOF
					}
					return client.SetLifecycleConfig(config.CredentialConcurrencyConfig{LifecycleConfigRevision: 1})
				}, nil)
				client.Close()
				if failure == "config apply" {
					if !errors.Is(errRun, io.ErrUnexpectedEOF) {
						t.Fatalf("lost callback error: %v", errRun)
					}
				} else if errRun == nil || !strings.Contains(errRun.Error(), "runtime not ready") {
					t.Fatalf("unexpected error: %v", errRun)
				}
				want := standbyAddr
				if attempt == homeReconnectFailoverThreshold {
					want = seedAddr
				}
				if addr, _ := client.addr(); addr != want || client.FastFailover() {
					t.Fatalf("attempt %d: target=%s fast=%t, want %s with ordinary backoff", attempt, addr, client.FastFailover(), want)
				}
			}
		})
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

func TestReconnectProbeUsesServingPeerAndKeepsStandbyPinned(t *testing.T) {
	peer, commands := newRedisCommandTestClient(t, failoverTestReply)
	peer.testOperationTimeout = homeRedisOperationTimeout
	peer.seedHost, peer.seedPort = "seed", 8327
	peer.homeCfg.DisableClusterDiscovery = false
	peer.releaseReady = true
	peer.markMembershipTakeoverEligible()
	serving, _ := peer.addr()
	if ok, target := peer.failoverAfterReconnectFailure(io.EOF); !ok || target != "seed:8327" {
		t.Fatalf("unexpected standby: %s", target)
	}
	peer.Close()
	probe := peer.ReconnectProbe()
	if probe == nil {
		t.Fatal("missing probe for unexpected disconnect")
	}
	preferred := probe(t.Context())
	if preferred == nil {
		t.Fatal("PONG did not select the previous Home")
	}
	t.Cleanup(preferred.Close)
	if got, _ := preferred.addr(); got != serving || preferred.MembershipInstanceID() != peer.MembershipInstanceID() ||
		recoveryState(preferred.recoveryState.Load()) != recoveryStateSwitchingTakeover || preferred.failedHomes[serving] {
		t.Fatalf("unexpected source recovery: %s", got)
	}
	if preferred.DispatchReady() || preferred.releaseReady || peer.DispatchReady() {
		t.Fatal("probe bypassed full subscription activation")
	}
	if got, _ := peer.NewLifetime().addr(); got != "seed:8327" || !peer.failedHomes[serving] {
		t.Fatalf("probe modified fallback state: %s", got)
	}
	for _, name := range []string{"GET", "SUBSCRIBE", "RPOP"} {
		if cmd := findRedisCommand(commands.All(), name); cmd != nil {
			t.Fatalf("probe issued %s", name)
		}
	}
	if cmd := findRedisCommand(commands.All(), "PING"); len(cmd) != 1 {
		t.Fatalf("expected an independent PING, got %v", cmd)
	}
}

func TestReconnectProbeSkipsUnsafeOrUnprovenHomes(t *testing.T) {
	for _, name := range []string{"bootstrap", "timeout", "legacy", "ambiguous", "disabled", "no standby", "failed handoff"} {
		t.Run(name, func(t *testing.T) {
			client := New(config.HomeConfig{Enabled: true, Host: "seed", Port: 8327})
			client.releaseReady = name != "bootstrap"
			client.homeCfg.DisableClusterDiscovery = name == "disabled"
			client.legacyMembership = name == "legacy"
			if name != "no standby" {
				client.clusterNodes = []clusterNode{{IP: "peer", Port: 8327}}
			}
			err := io.EOF
			switch name {
			case "timeout":
				err = context.DeadlineExceeded
			case "failed handoff":
				err = &rebalancePreflightError{target: "other:8327", probe: io.EOF, report: io.EOF}
			}
			client.failoverAfterReconnectFailure(err)
			if name == "ambiguous" {
				client.AbortAmbiguousDispatch()
			}
			if client.ReconnectProbe() != nil {
				t.Fatal("unexpected reconnect probe")
			}
		})
	}
}

func TestReconnectProbeCancellationClosesStalledTLSHandshake(t *testing.T) {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	defer func() { _ = listener.Close() }()
	client := New(config.HomeConfig{
		Enabled: true, Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
		TLS: config.HomeTLSConfig{Enable: true},
	})
	client.clusterNodes = []clusterNode{{IP: "peer", Port: 8327}}
	client.releaseReady = true
	client.markMembershipTakeoverEligible()
	client.testOperationTimeout = 30 * time.Second
	client.failoverAfterReconnectFailure(io.EOF)
	probe := client.ReconnectProbe()
	if probe == nil {
		t.Fatal("missing probe")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan *Client, 1)
	go func() { result <- probe(ctx) }()
	conn, errAccept := listener.Accept()
	if errAccept != nil {
		t.Fatal(errAccept)
	}
	defer func() { _ = conn.Close() }()
	// Wait for ClientHello and leave the handshake incomplete.
	if _, errRead := io.ReadFull(conn, make([]byte, 1)); errRead != nil {
		t.Fatal(errRead)
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	cancel()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled probe retained a TLS handshake connection")
	}
	if candidate := <-result; candidate != nil {
		t.Fatal("canceled handshake selected a candidate")
	}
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
