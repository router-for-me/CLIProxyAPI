package home

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	registrationLockReply       = "-ERR rebalance_enable_busy\r\n"
	legacyRegistrationLockReply = "-ERR ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)\r\n"
)

func TestRegistrationRetriesWithoutReplacingSubscription(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	blocked, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	client, commands := newRedisCommandTestClient(t, func(args []string) string {
		switch {
		case len(args) >= 3 && args[2] == "ENABLE":
			switch attempts.Add(1) {
			case 1:
				return legacyRegistrationLockReply
			case 2:
				return registrationLockReply
			case 3:
				close(blocked)
				select {
				case <-release:
				case <-ctx.Done():
					return ""
				}
			}
		case strings.EqualFold(args[0], "RPOP"):
			return "$2\r\n{}\r\n"
		}
		return failoverTestReply(args)
	})
	client.SetManagedLifetime(true)
	client.homeCfg.DisableClusterDiscovery = false
	client.testOperationTimeout = homeRedisOperationTimeout
	apply := func([]byte) error {
		return client.SetLifecycleConfig(config.CredentialConcurrencyConfig{LifecycleConfigRevision: 1})
	}
	ready := false
	errRun := client.RunConfigSubscriberLifetime(ctx, apply, func() {
		ready = true
		defer cancel()
		select {
		case <-blocked:
		case <-ctx.Done():
			t.Fatal("did not retry registration")
		}
		client.mu.Lock()
		reporting, registered := client.balance.reporting, client.balance.registered
		client.mu.Unlock()
		if reporting == nil || registered || !client.DispatchReady() {
			t.Fatal("pending registration did not preserve dispatch with claims disabled")
		}
		for range 3 {
			if errUpdate := client.handleSubscriptionPayload(ctx, redisChannelCluster, `{"ok":true,"nodes":[]}`, nil); errUpdate != nil {
				t.Fatal(errUpdate)
			}
		}
		if errClaim := client.executeClusterRebalance(ctx, []byte(`{"id":"p","term":1,"target":{"ip":"other","port":1}}`)); errClaim != nil {
			t.Fatal(errClaim)
		}
		if errLatency := client.reportClusterLatency(ctx, client.latency, time.Now()); errLatency != nil {
			t.Fatal(errLatency)
		}
		if _, errPop := client.RPopAuth(ctx, "test-model", "", nil, 1); errPop != nil {
			t.Fatal(errPop)
		}
		close(release)
		select {
		case <-reporting:
		case <-ctx.Done():
			t.Fatal("successful registration was not acknowledged")
		}
		if !client.DispatchReady() || !client.balance.registered || client.balance.reporting != nil {
			t.Fatal("retry did not finish on the original lifetime")
		}
	})
	if !ready || !errors.Is(errRun, context.Canceled) || attempts.Load() != 3 ||
		commands.CountCommandKey("CLUSTER", "BALANCE") != 3 || commands.CountCommandKey("SUBSCRIBE", "config") != 1 {
		t.Fatalf("err=%v ready=%t attempts=%d commands=%v", errRun, ready, attempts.Load(), commands.All())
	}
}

func TestRegistrationOnlyDefersExplicitEnableLockRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
		result            bool
	}{
		{"identity", "-ERR controlled connection required\r\n", "controlled connection required", false},
		{"other timeout", "-ERR ERROR: canceling statement due to statement timeout (SQLSTATE 57014)\r\n", "57014", false},
		{"malformed", "$1\r\n{\r\n", "decode Home rebalance ENABLE", false},
		{"unrelated code", "-ERR unknown rejection (SQLSTATE 55P03)\r\n", "unknown rejection", false},
		{"enable before pending result", registrationLockReply, "register Home rebalance", true},
		{"pending result", "$11\r\n{\"ok\":true}\r\n", "report Home rebalance result", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newRedisCommandTestClient(t, func(args []string) string {
				if len(args) >= 3 {
					switch args[2] {
					case "ENABLE":
						return tc.reply
					case "RESULT":
						return registrationLockReply
					}
				}
				return failoverTestReply(args)
			})
			enableBalanceTestClient(client)
			client.testOperationTimeout = homeRedisOperationTimeout
			client.balance.registered = false
			if tc.result {
				client.balance.request.ID, client.balance.result = "previous", "failed"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := false
			errRun := client.RunConfigSubscriberLifetime(ctx, func([]byte) error { return nil }, func() { ready = true; cancel() })
			if errRun == nil || !strings.Contains(errRun.Error(), tc.want) || ready || client.DispatchReady() || !client.dispatchFenced.Load() || !client.releaseFenced.Load() {
				t.Fatalf("unexpected registration fallback: ready=%t err=%v", ready, errRun)
			}
			if tc.result && client.balance.result != "failed" {
				t.Fatal("pending result lost")
			}
		})
	}
}

func TestRegistrationRetryFailureAndCancellation(t *testing.T) {
	for _, mode := range []string{"rejected", "EOF", "cancel", "cluster push"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			var attempts atomic.Int32
			client, _ := newRedisCommandTestClient(t, func(args []string) string {
				if mode == "cluster push" && strings.EqualFold(args[0], "SUBSCRIBE") {
					const nodes = `{"ok":true,"nodes":[]}`
					return failoverTestReply(args) + fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$7\r\ncluster\r\n$%d\r\n%s\r\n", len(nodes), nodes)
				}
				if len(args) >= 3 && args[2] == "ENABLE" {
					attempt := attempts.Add(1)
					if mode == "cluster push" {
						if attempt == 1 {
							return "$12\r\n{\"ok\":false}\r\n"
						}
						attempt--
					}
					if attempt == 1 {
						return registrationLockReply
					}
					switch mode {
					case "cancel":
						cancel()
						return ""
					case "EOF":
						return ""
					default:
						return "-ERR controlled connection required\r\n"
					}
				}
				return failoverTestReply(args)
			})
			enableBalanceTestClient(client)
			client.testOperationTimeout = homeRedisOperationTimeout
			client.balance.registered = false
			ready := false
			errRun := client.RunConfigSubscriberLifetime(ctx, func([]byte) error { return nil }, func() { ready = true })
			if !ready || client.DispatchReady() || client.balance.reporting != nil || errRun == nil || errors.Is(errRun, context.DeadlineExceeded) {
				t.Fatalf("ready=%t attempts=%d err=%v", ready, attempts.Load(), errRun)
			}
			switch mode {
			case "cancel":
				if !errors.Is(errRun, context.Canceled) || client.releaseFenced.Load() {
					t.Fatalf("shutdown lost final releases: %v", errRun)
				}
			case "EOF":
				if !errors.Is(errRun, io.EOF) {
					t.Fatalf("transport error lost: %v", errRun)
				}
			default:
				if !strings.Contains(errRun.Error(), "controlled connection required") || !client.releaseFenced.Load() {
					t.Fatalf("rejection did not fence: %v", errRun)
				}
			}
			want := int32(2)
			if mode == "cluster push" {
				want++
			}
			if attempts.Load() != want {
				t.Fatalf("enable attempts=%d, want %d", attempts.Load(), want)
			}
		})
	}
}
