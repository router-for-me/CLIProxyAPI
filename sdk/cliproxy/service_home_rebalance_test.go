package cliproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// rebalanceAdmissionHome controls subscription migration and the delivery of an issued RPOP.
type rebalanceAdmissionHome struct {
	listener       net.Listener
	target         string
	failoverNodes  string
	dispatchReply  string
	migrate        chan struct{}
	reply          chan struct{}
	stop           chan struct{}
	subscribed     chan []string
	takeoverReply  <-chan string
	enableReply    func() string
	configUpdates  chan string
	pluginTasks    atomic.Bool
	blockNextProbe atomic.Bool
	releases       chan []string
	leaves         chan []string
	releaseACK     <-chan struct{}
	rejectRelease  bool
	issued         chan struct{}
	transportEnded chan struct{}
	rpops          atomic.Int32
	mu             sync.Mutex
	connections    map[net.Conn]struct{}
	workers        sync.WaitGroup
}

func newRebalanceAdmissionHome(t *testing.T, ambiguous bool) *rebalanceAdmissionHome {
	t.Helper()
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	server := &rebalanceAdmissionHome{
		listener: listener,
		migrate:  make(chan struct{}), reply: make(chan struct{}), stop: make(chan struct{}),
		subscribed: make(chan []string, 4), configUpdates: make(chan string, 1), releases: make(chan []string, 4),
		issued: make(chan struct{}), transportEnded: make(chan struct{}),
		connections: make(map[net.Conn]struct{}),
	}
	if !ambiguous {
		server.dispatchReply = "$2\r\n{}\r\n"
	}
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			server.mu.Lock()
			server.connections[conn] = struct{}{}
			server.mu.Unlock()
			server.workers.Add(1)
			go server.serve(conn)
		}
	}()
	t.Cleanup(func() {
		close(server.stop)
		_ = listener.Close()
		<-accepted
		server.mu.Lock()
		for conn := range server.connections {
			_ = conn.Close()
		}
		server.mu.Unlock()
		server.workers.Wait()
	})
	return server
}

func (s *rebalanceAdmissionHome) serve(conn net.Conn) {
	defer s.workers.Done()
	s.mu.Lock()
	failoverNodes, dispatchReply := s.failoverNodes, s.dispatchReply
	leaves, rejectRelease := s.leaves, s.rejectRelease
	enableReply := s.enableReply
	s.mu.Unlock()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.connections, conn)
		s.mu.Unlock()
	}()
	reader := bufio.NewReader(conn)
	cancelBound := "5s"
	if failoverNodes != "" || rejectRelease {
		cancelBound = "500ms"
	}
	for {
		args, errRead := readRegistryTestRedisCommand(reader)
		if errRead != nil {
			return
		}
		var reply string
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			reply = "%6\r\n$6\r\nserver\r\n$5\r\nredis\r\n$5\r\nproto\r\n:3\r\n$2\r\nid\r\n:1\r\n$4\r\nmode\r\n$10\r\nstandalone\r\n$4\r\nrole\r\n$6\r\nmaster\r\n$7\r\nmodules\r\n*0\r\n"
		case "GET":
			payload := "credential-concurrency:\n  lifecycle-config-revision: 1\n  cpa-heartbeat-timeout: 10s\n  cpa-cancel-bound: " + cancelBound + "\n"
			if leaves != nil {
				payload += "home-heartbeat-protocol: 1\nhome-membership-leave-protocol: 1\n"
			}
			if args[1] != "config" {
				payload = "[]"
				if args[1] == "plugin-tasks" && s.pluginTasks.Load() {
					payload = `[{"id":1,"operation":"delete","plugin_id":"test-plugin"}]`
				}
			}
			reply = fmt.Sprintf("$%d\r\n%s\r\n", len(payload), payload)
		case "CLUSTER":
			if len(args) == 3 && args[2] == "ENABLE" && enableReply != nil {
				reply = enableReply()
				break
			}
			if args[1] == "LEAVE" && leaves != nil {
				leaves <- args
				_, _ = io.WriteString(conn, "+OK\r\n")
				continue
			}
			payload := `{"ok":true,"nodes":[]}`
			if args[1] == "BALANCE" {
				payload = `{"ok":true}`
			} else if args[1] == "NODES" && failoverNodes != "" {
				payload = failoverNodes
			}
			reply = fmt.Sprintf("$%d\r\n%s\r\n", len(payload), payload)
		case "RPUSH":
			reply = ":1\r\n"
		case "LPUSH":
			if len(args) == 3 && args[1] == "concurrency-release" {
				select {
				case s.releases <- append([]string(nil), args...):
				case <-s.stop:
					return
				}
				s.mu.Lock()
				ack := s.releaseACK
				s.mu.Unlock()
				if ack != nil {
					select {
					case <-ack:
					case <-s.stop:
						return
					}
				}
				if rejectRelease {
					reply = "-ERR release rejected\r\n"
					break
				}
			}
			reply = ":1\r\n"
		case "SUBSCRIBE":
			s.subscribed <- append([]string(nil), args...)
			if len(args) >= 5 && args[3] == "takeover" {
				s.mu.Lock()
				takeover := s.takeoverReply
				s.mu.Unlock()
				if takeover != nil {
					select {
					case failure := <-takeover:
						if failure != "" {
							_, _ = io.WriteString(conn, failure)
							return
						}
					case <-s.stop:
						return
					}
				}
			}
			if _, errWrite := io.WriteString(conn, "*3\r\n$9\r\nsubscribe\r\n$6\r\nconfig\r\n:1\r\n"); errWrite != nil {
				return
			}
			if leaves != nil {
				_, _ = io.WriteString(conn, "*3\r\n$7\r\nmessage\r\n$12\r\nhome-leave/1\r\n$7\r\nreceipt\r\n")
				// A live update cannot renegotiate the subscription's receipt.
				writeRegistryTestMessage(conn, "credential-concurrency:\n  lifecycle-config-revision: 1\n  cpa-heartbeat-timeout: 10s\n  cpa-cancel-bound: "+cancelBound+"\n")
			}
			if failoverNodes != "" {
				select {
				case <-s.migrate:
				case <-s.stop:
				}
				return
			}
			s.mu.Lock()
			target := s.target
			s.mu.Unlock()
			if target != "" {
			updates:
				for {
					select {
					case payload := <-s.configUpdates:
						writeRegistryTestMessage(conn, payload)
					case <-s.migrate:
						break updates
					case <-s.stop:
						return
					}
				}
				host, portText, errSplit := net.SplitHostPort(target)
				if errSplit != nil {
					return
				}
				port, errPort := strconv.Atoi(portText)
				if errPort != nil {
					return
				}
				payload, errJSON := json.Marshal(map[string]any{"id": "admission-plan", "term": 1, "target": map[string]any{"ip": host, "port": port}})
				if errJSON != nil {
					return
				}
				if _, errWrite := io.WriteString(conn, fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$9\r\nrebalance\r\n$%d\r\n%s\r\n", len(payload), payload)); errWrite != nil {
					return
				}
			}
			<-s.stop
			return
		case "PING":
			if s.blockNextProbe.Swap(false) {
				close(s.issued)
				<-s.stop
				return
			}
			reply = "+PONG\r\n"
		case "RPOP":
			if s.rpops.Add(1) != 1 {
				return
			}
			close(s.issued)
			// No more commands are expected on this connection until the old client closes.
			s.workers.Add(1)
			go func() {
				defer s.workers.Done()
				_, _ = reader.ReadByte()
				close(s.transportEnded)
			}()
			select {
			case <-s.reply:
			case <-s.stop:
				return
			}
			if dispatchReply == "" {
				return
			}
			if _, errWrite := io.WriteString(conn, dispatchReply); errWrite != nil {
				return
			}
			select {
			case <-s.transportEnded:
			case <-s.stop:
			}
			return
		default:
			reply = "+OK\r\n"
		}
		if _, errWrite := io.WriteString(conn, reply); errWrite != nil {
			return
		}
	}
}

type rebalanceAdmissionForwarder struct {
	bound    chan *home.Client
	detached chan *home.Client
}

func (f *rebalanceAdmissionForwarder) Bind(client *home.Client) { f.bound <- client }
func (f *rebalanceAdmissionForwarder) Deactivate(client *home.Client) {
	if client != nil {
		f.detached <- client
	}
}
func (f *rebalanceAdmissionForwarder) Stop() {}

func awaitRebalanceEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("rebalance synchronization event did not arrive")
		var zero T
		return zero
	}
}

func rebalanceAssignedReply() string {
	const assigned = `{"concurrency":{"accounted":true,"credential_id":"cred-1","model":"test-model"},"auth_index":"cred-1","auth":{"id":"cred-1","provider":"test-provider"}}`
	return fmt.Sprintf("$%d\r\n%s\r\n", len(assigned), assigned)
}

func TestServiceDispatchDuringRebalanceRegistrationRetry(t *testing.T) {
	source := newRebalanceAdmissionHome(t, false)
	blocked := make(chan struct{})
	var attempts atomic.Int32
	source.mu.Lock()
	source.dispatchReply = rebalanceAssignedReply()
	source.enableReply = func() string {
		switch attempts.Add(1) {
		case 1:
			return "-ERR rebalance_enable_busy\r\n"
		case 2:
			close(blocked)
		}
		// The subscriber must drain on shutdown without waiting for this RPC.
		<-source.stop
		return ""
	}
	source.mu.Unlock()
	close(source.reply)

	ctx, cancel := context.WithCancel(t.Context())
	forwarder := &rebalanceAdmissionForwarder{bound: make(chan *home.Client, 4), detached: make(chan *home.Client, 4)}
	service := newRegistryTestService(t, source.listener)
	service.cfg.Home.DisableClusterDiscovery = false
	service.homeLogForwarder = forwarder
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(service.cfg)
	t.Cleanup(manager.StopAutoRefresh)
	service.coreManager = manager
	service.runCancel = cancel
	service.startHomeSubscriber(ctx)
	t.Cleanup(func() {
		cancel()
		awaitRebalanceEvent(t, service.homeSupervisor.done)
		home.ClearCurrent()
	})
	awaitRebalanceEvent(t, source.subscribed)
	client := awaitRebalanceEvent(t, forwarder.bound)
	awaitRebalanceEvent(t, blocked)
	if !client.DispatchReady() || !manager.WaitForHomeDispatch(ctx) {
		t.Fatal("registration retry blocked the published dispatch bundle")
	}
	manager.RegisterExecutor(rebindModelsTestExecutor{
		provider: "test-provider",
		execute: func(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			return cliproxyexecutor.Response{Payload: []byte("{}")}, nil
		},
	})
	if _, errExecute := manager.Execute(ctx, []string{"test-provider"}, cliproxyexecutor.Request{Model: "test-model"}, cliproxyexecutor.Options{}); errExecute != nil {
		t.Fatal(errExecute)
	}
	awaitRebalanceEvent(t, source.releases)
	if source.rpops.Load() != 1 || attempts.Load() != 2 || len(source.subscribed) != 0 || len(forwarder.detached) != 0 {
		t.Fatal("registration retry repeated a dispatch or replaced the subscriber")
	}
}

func TestServiceFailoverSettlesIssuedDispatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      string
		blockProbe bool
		blockRPop  bool
		recover    bool
		wantCode   string
		ambiguous  bool
	}{
		{name: "assigned", reply: rebalanceAssignedReply()},
		{name: "brief disconnect", recover: true, reply: rebalanceAssignedReply()},
		{name: "empty", reply: "$-1\r\n", wantCode: "auth_not_found"},
		{name: "disconnect", wantCode: "home_unavailable", ambiguous: true},
		{name: "blocked RPOP", blockRPop: true, wantCode: "home_unavailable", ambiguous: true},
		{name: "blocked probe", blockProbe: true, wantCode: "home_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newRebalanceAdmissionHome(t, false)
			target := newRebalanceAdmissionHome(t, false)
			nodes, errMarshal := json.Marshal(map[string]any{"ok": true, "nodes": []map[string]any{
				{"ip": "127.0.0.1", "port": source.listener.Addr().(*net.TCPAddr).Port},
				{"ip": "127.0.0.1", "port": target.listener.Addr().(*net.TCPAddr).Port, "client_count": 1},
			}})
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}
			source.mu.Lock()
			source.failoverNodes = string(nodes)
			source.dispatchReply = tc.reply
			source.mu.Unlock()

			ctx, cancel := context.WithCancel(t.Context())
			forwarder := &rebalanceAdmissionForwarder{bound: make(chan *home.Client, 4), detached: make(chan *home.Client, 4)}
			service := newRegistryTestService(t, source.listener)
			service.cfg.Home.DisableClusterDiscovery = false
			service.homeLogForwarder = forwarder
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(service.cfg)
			t.Cleanup(manager.StopAutoRefresh)
			service.coreManager = manager
			service.runCancel = cancel
			service.startHomeSubscriber(ctx)
			t.Cleanup(func() {
				cancel()
				awaitRebalanceEvent(t, service.homeSupervisor.done)
				home.ClearCurrent()
			})
			client := awaitRebalanceEvent(t, forwarder.bound)
			awaitRebalanceEvent(t, source.subscribed)
			registry := manager.HomeExecutionRegistry()
			pending, errBegin := registry.BeginDispatch()
			if errBegin != nil {
				t.Fatal(errBegin)
			}
			active, errInstall := registry.Install(pending, executionregistry.ScopeSpec{RequestID: "unrelated"})
			if errInstall != nil {
				t.Fatal(errInstall)
			}
			t.Cleanup(func() { active.End("cleanup") })
			var drained atomic.Bool
			if errBind := active.Bind(func() error {
				drained.Store(true)
				go active.End("drained")
				return nil
			}); errBind != nil {
				t.Fatal(errBind)
			}

			manager.RegisterExecutor(rebindModelsTestExecutor{
				provider: "test-provider",
				execute: func(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
					return cliproxyexecutor.Response{Payload: []byte("{}")}, nil
				},
			})
			source.blockNextProbe.Store(tc.blockProbe)
			result := make(chan error, 1)
			go func() {
				_, errExecute := manager.Execute(ctx, []string{"test-provider"}, cliproxyexecutor.Request{Model: "test-model"}, cliproxyexecutor.Options{})
				result <- errExecute
			}()
			awaitRebalanceEvent(t, source.issued)
			destination := target
			if tc.recover {
				// Only the first subscription should disconnect.
				source.mu.Lock()
				source.failoverNodes = ""
				source.mu.Unlock()
				destination = source
			} else if errClose := source.listener.Close(); errClose != nil {
				t.Fatal(errClose)
			}
			close(source.migrate) // The outstanding command connection stays open.
			if detached := awaitRebalanceEvent(t, forwarder.detached); detached != client {
				t.Fatal("detached the wrong lifetime")
			}
			if _, errLate := client.RPopAuth(ctx, "late", "", nil, 1); !errors.Is(errLate, home.ErrDispatchFenced) {
				t.Fatalf("late dispatch = %v, want fenced", errLate)
			}
			if !tc.blockRPop && !tc.blockProbe {
				close(source.reply)
			}
			errResult := awaitRebalanceEvent(t, result)
			var dispatchErr *coreauth.Error
			if tc.wantCode == "" {
				if errResult != nil {
					t.Fatalf("assigned dispatch failed: %v", errResult)
				}
			} else if !errors.As(errResult, &dispatchErr) || dispatchErr.Code != tc.wantCode {
				t.Fatalf("dispatch = %v, want %s", errResult, tc.wantCode)
			}
			if client.AmbiguousDispatch() != tc.ambiguous {
				t.Fatalf("ambiguous=%v, want %v", client.AmbiguousDispatch(), tc.ambiguous)
			}
			if ctx.Err() != nil {
				t.Fatal("dispatch settlement stopped the service")
			}
			subscription := awaitRebalanceEvent(t, destination.subscribed)
			next := awaitRebalanceEvent(t, forwarder.bound)
			if next == client || !next.HeartbeatOK() || next.MembershipInstanceID() != client.MembershipInstanceID() {
				t.Fatal("failed to recover with the original instance ID")
			}
			wantRPop := int32(1)
			if tc.blockProbe {
				wantRPop = 0
			}
			if source.rpops.Load() != wantRPop || target.rpops.Load() != 0 {
				t.Fatalf("unexpected dispatch count: source=%d standby=%d", source.rpops.Load(), target.rpops.Load())
			}
			takeover := len(subscription) == 5 && subscription[3] == "takeover"
			retained := manager.HomeExecutionRegistry() == registry
			wantTakeover := !tc.ambiguous
			if takeover != wantTakeover || drained.Load() != tc.ambiguous || retained != wantTakeover {
				t.Fatalf("takeover=%t drained=%t registry retained=%t", takeover, drained.Load(), retained)
			}
			if tc.wantCode == "" {
				release := awaitRebalanceEvent(t, destination.releases)
				var frame home.ConcurrencyReleaseFrame
				if errDecode := json.Unmarshal([]byte(release[2]), &frame); errDecode != nil ||
					frame.CredentialID != "cred-1" || frame.Model != "test-model" || frame.ReleaseSeq != 1 {
					t.Fatalf("release after reconnect = %v, error = %v", frame, errDecode)
				}
			}
		})
	}
}

type rebalanceWaitContext struct {
	context.Context
	onWait func()
}

func (c rebalanceWaitContext) Done() <-chan struct{} {
	c.onWait()
	return c.Context.Done()
}

func TestServicePlannedRebalanceKeepsAdmissionDuringRollback(t *testing.T) {
	source := newRebalanceAdmissionHome(t, false)
	target := newRebalanceAdmissionHome(t, false)
	fail := make(chan string, 1)
	fail <- "-ERR statement timeout\r\n"
	target.mu.Lock()
	target.takeoverReply = fail
	target.mu.Unlock()
	ack := make(chan string)
	allowRollback := sync.OnceFunc(func() { close(ack) })
	defer allowRollback()
	source.mu.Lock()
	source.target = target.listener.Addr().String()
	source.takeoverReply = ack
	source.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	forwarder := &rebalanceAdmissionForwarder{bound: make(chan *home.Client, 4), detached: make(chan *home.Client, 4)}
	service := newRegistryTestService(t, source.listener)
	service.cfg.Home.DisableClusterDiscovery = false
	service.homeLogForwarder = forwarder
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(service.cfg)
	t.Cleanup(manager.StopAutoRefresh)
	service.coreManager = manager
	service.runCancel = cancel
	service.startHomeSubscriber(ctx)
	t.Cleanup(func() {
		cancel()
		awaitRebalanceEvent(t, service.homeSupervisor.done)
		home.ClearCurrent()
	})
	first := awaitRebalanceEvent(t, forwarder.bound)
	awaitRebalanceEvent(t, source.subscribed)
	registry := manager.HomeExecutionRegistry()
	close(source.migrate)
	awaitRebalanceEvent(t, target.subscribed)
	subscription := awaitRebalanceEvent(t, source.subscribed)
	source.mu.Lock()
	source.target = ""
	source.mu.Unlock()
	if len(subscription) < 5 || subscription[3] != "takeover" || subscription[4] != first.MembershipInstanceID() {
		t.Fatalf("source did not require the same membership: %v", subscription)
	}

	// Release the source ACK only after a request already beyond the ordinary
	// outage budget enters the wait. No timer or scheduling race is needed.
	request := rebalanceWaitContext{
		Context: home.WithReconnectStart(ctx, time.Now().Add(-700*time.Millisecond)),
		onWait:  allowRollback,
	}
	if !manager.WaitForHomeDispatch(request) {
		t.Fatal("an in-progress safe rollback lost the planned admission budget")
	}
	recovered := awaitRebalanceEvent(t, forwarder.bound)
	if first == recovered || first.DispatchReady() || !recovered.DispatchReady() || manager.HomeExecutionRegistry() != registry {
		t.Fatal("rollback did not publish a fresh source lifetime with the existing registry")
	}
}

func TestServicePlannedRebalanceFencesAdmissionAndSettlesResponseProcessing(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprintf("ambiguous=%v", ambiguous), func(t *testing.T) {
			source := newRebalanceAdmissionHome(t, ambiguous)
			target := newRebalanceAdmissionHome(t, false)
			source.mu.Lock()
			source.target = target.listener.Addr().String()
			source.mu.Unlock()
			forwarder := &rebalanceAdmissionForwarder{bound: make(chan *home.Client, 4), detached: make(chan *home.Client, 4)}
			previousStart := startHomeLogForwarder
			startHomeLogForwarder = func(int) homeLogForwarder { return forwarder }
			t.Cleanup(func() { startHomeLogForwarder = previousStart })
			service := newRegistryTestService(t, source.listener)
			service.cfg.Home.DisableClusterDiscovery = false
			ctx, cancel := context.WithCancel(context.Background())
			service.runCancel = cancel
			service.startHomeSubscriber(ctx)
			t.Cleanup(func() {
				cancel()
				awaitRebalanceEvent(t, service.homeSupervisor.done)
				home.ClearCurrent()
			})
			client := awaitRebalanceEvent(t, forwarder.bound)
			t.Cleanup(client.Close)
			service.homeMu.Lock()
			registry := service.homeRegistry
			service.homeMu.Unlock()
			if registry == nil || !client.HeartbeatOK() {
				t.Fatal("source lifetime was not published healthy")
			}
			activePending, errBegin := registry.BeginDispatch()
			if errBegin != nil {
				t.Fatal(errBegin)
			}
			active, errInstall := registry.Install(activePending, executionregistry.ScopeSpec{RequestID: "already-running"})
			if errInstall != nil {
				t.Fatal(errInstall)
			}
			t.Cleanup(func() { active.End("test cleanup") })
			drained := make(chan struct{})
			var drainOnce sync.Once
			if errBind := active.Bind(func() error {
				drainOnce.Do(func() { close(drained) })
				go active.End("unsafe replacement")
				return nil
			}); errBind != nil {
				t.Fatal(errBind)
			}
			pending, errBegin := registry.BeginDispatch()
			if errBegin != nil {
				t.Fatal(errBegin)
			}
			processResponse := make(chan struct{})
			var processOnce sync.Once
			t.Cleanup(func() { processOnce.Do(func() { close(processResponse) }) })
			response := make(chan error, 1)
			processed := make(chan error, 1)
			go func() {
				defer pending.End()
				raw, errDispatch := client.RPopAuth(ctx, "test-model", "", nil, 1)
				response <- errDispatch
				<-processResponse
				if home.IsAmbiguousDispatchError(errDispatch) {
					// Match conductor ordering: record ambiguity before releasing the pending token.
					client.AbortAmbiguousDispatch()
				}
				if errDispatch != nil {
					processed <- errDispatch
					return
				}
				if string(raw) != "{}" {
					processed <- fmt.Errorf("dispatch response = %q", raw)
					return
				}
				scope, errScope := registry.Install(pending, executionregistry.ScopeSpec{RequestID: "newly-dispatched"})
				if errScope == nil {
					// Keep this execution running across migration, without a model completion barrier.
					errScope = scope.Bind(func() error {
						drainOnce.Do(func() { close(drained) })
						go scope.End("unsafe replacement")
						return nil
					})
				}
				processed <- errScope
			}()
			awaitRebalanceEvent(t, source.issued)
			close(source.migrate)
			// Observe the admission fence without issuing network traffic or adding sleeps.
			fenceDeadline := time.NewTimer(5 * time.Second)
			defer fenceDeadline.Stop()
			for {
				_, errFence := client.RPopAuth(ctx, "", "", nil, 1)
				if errors.Is(errFence, home.ErrDispatchFenced) {
					break
				}
				select {
				case <-fenceDeadline.C:
					t.Fatal("planned migration did not fence admission before settling pending dispatches")
				default:
					runtime.Gosched()
				}
			}
			select {
			case <-source.transportEnded:
				t.Fatal("migration closed an issued dispatch before its response arrived")
			case <-target.subscribed:
				t.Fatal("migration completed before the pending dispatch settled")
			case <-drained:
				t.Fatal("planned migration canceled an active execution")
			default:
			}
			close(source.reply)
			errResponse := awaitRebalanceEvent(t, response)
			if home.IsAmbiguousDispatchError(errResponse) != ambiguous || (!ambiguous && errResponse != nil) {
				t.Fatalf("issued RPOP response = %v", errResponse)
			}
			select {
			case <-target.subscribed:
				t.Fatal("Home sending credentials was treated as completed CPA response processing")
			default:
			}
			processOnce.Do(func() { close(processResponse) })
			errProcessed := awaitRebalanceEvent(t, processed)
			if home.IsAmbiguousDispatchError(errProcessed) != ambiguous || (!ambiguous && errProcessed != nil) {
				t.Fatalf("dispatch processing = %v", errProcessed)
			}
			if detached := awaitRebalanceEvent(t, forwarder.detached); detached != client {
				t.Fatal("migration detached the wrong lifetime")
			}
			subscription := awaitRebalanceEvent(t, target.subscribed)
			next := awaitRebalanceEvent(t, forwarder.bound)
			service.homeMu.Lock()
			nextRegistry := service.homeRegistry
			service.homeMu.Unlock()
			if next == client || !next.HeartbeatOK() {
				t.Fatal("replacement lifetime was not published")
			}
			if ambiguous {
				awaitRebalanceEvent(t, drained)
				if !client.AmbiguousDispatch() || registry == nextRegistry || strings.Contains(strings.Join(subscription, " "), "takeover") {
					t.Fatalf("unsafe replacement preserved registry or takeover: subscription=%#v", subscription)
				}
			} else {
				if registry != nextRegistry || len(subscription) < 4 || subscription[3] != "takeover" {
					t.Fatalf("safe migration did not preserve registry and takeover: %#v", subscription)
				}
				select {
				case <-drained:
					t.Fatal("safe migration drained an active model execution")
				default:
				}
				// A stale request may register after migration's empty pending-set observation.
				late, errLateBegin := registry.BeginDispatch()
				if errLateBegin != nil {
					t.Fatal(errLateBegin)
				}
				_, errLate := client.RPopAuth(ctx, "late-model", "", nil, 1)
				late.End()
				if !errors.Is(errLate, home.ErrDispatchFenced) || source.rpops.Load() != 1 {
					t.Fatalf("stale request issued a new RPOP: error=%v count=%d", errLate, source.rpops.Load())
				}
			}
		})
	}
}
