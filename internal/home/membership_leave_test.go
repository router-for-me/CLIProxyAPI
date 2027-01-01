package home

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestMembershipLeaveNegotiation(t *testing.T) {
	for _, mode := range []string{"supported", "old Home", "downgrade", "missing receipt", "ambiguous", "aborted reply"} {
		t.Run(mode, func(t *testing.T) {
			var subscriptions atomic.Int32
			client, commands := newRedisCommandTestClient(t, func(args []string) string {
				switch strings.ToUpper(args[0]) {
				case "GET":
					cfg := "home-heartbeat-protocol: 1\n"
					if mode != "old Home" {
						cfg += "home-membership-leave-protocol: 1\n"
					}
					return fmt.Sprintf("$%d\r\n%s\r\n", len(cfg), cfg)
				case "SUBSCRIBE":
					if subscriptions.Add(1) == 1 && mode == "downgrade" {
						return "-ERR wrong number of arguments for 'subscribe' command\r\n"
					}
					reply := "*3\r\n$9\r\nsubscribe\r\n$6\r\nconfig\r\n:1\r\n"
					if mode != "missing receipt" {
						// An unsolicited receipt must not enable leave for a legacy socket.
						reply += "*3\r\n$7\r\nmessage\r\n$12\r\nhome-leave/1\r\n$6\r\nopaque\r\n"
					}
					return reply + "*3\r\n$7\r\nmessage\r\n$6\r\nconfig\r\n$2\r\n{}\r\n"
				case "CLUSTER":
					if mode == "aborted reply" {
						return "-ERR do not log opaque\r\n"
					}
					return "+OK\r\n"
				}
				return balanceTestRedisReply(args)
			})
			client.SetManagedLifetime(true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errRun := client.RunConfigSubscriberLifetime(ctx, func(raw []byte) error {
				if string(raw) == "{}" {
					cancel()
					return nil
				}
				return client.SetLifecycleConfig(config.CredentialConcurrencyConfig{LifecycleConfigRevision: 1})
			}, nil)
			if !errors.Is(errRun, context.Canceled) {
				t.Fatalf("subscription failed: %v", errRun)
			}
			if mode == "ambiguous" {
				client.AbortAmbiguousDispatch()
			}
			if next := client.NewLifetime(); next.leaveToken != "" {
				t.Fatal("replacement inherited a receipt")
			}
			errLeave := client.LeaveMembership(t.Context())
			if mode == "aborted reply" {
				if errLeave == nil || strings.Contains(errLeave.Error(), "opaque") {
					t.Fatal("failed leave did not redact its reply")
				}
			} else if errLeave != nil {
				t.Fatal(errLeave)
			}
			if errAgain := client.LeaveMembership(t.Context()); errAgain != nil {
				t.Fatal(errAgain)
			}
			var attempts, leaves int
			for _, args := range commands.All() {
				switch strings.ToUpper(args[0]) {
				case "SUBSCRIBE":
					want := []string{"config", "1", client.MembershipInstanceID(), clientHeartbeatV1}
					if mode != "old Home" && attempts == 0 {
						want = append(want, membershipLeaveV1)
					}
					if !slices.Equal(args[1:], want) {
						t.Fatalf("unexpected subscription parameters: %v", args)
					}
					attempts++
				case "CLUSTER":
					if !slices.Equal(args[1:], []string{"LEAVE", "opaque"}) {
						t.Fatal("incorrect leave command")
					}
					leaves++
				}
			}
			wantAttempts := 1
			if mode == "downgrade" {
				wantAttempts++
			}
			if attempts != wantAttempts {
				t.Fatalf("unexpected number of subscriptions: %d", attempts)
			}
			if want := mode == "supported" || mode == "aborted reply"; leaves > 1 || (leaves == 1) != want {
				t.Fatalf("unexpected number of leave commands: %d", leaves)
			}
		})
	}
}

func TestMembershipLeaveRequiresStoppedOwner(t *testing.T) {
	for name, change := range map[string]func(*Client){
		"unmanaged":        func(c *Client) { c.managed = false },
		"unconfirmed":      func(c *Client) { c.releaseReady = false },
		"legacy":           func(c *Client) { c.legacyMembership = true },
		"live heartbeat":   func(c *Client) { c.heartbeatOK.Store(true) },
		"accepting":        func(c *Client) { c.dispatchFenced.Store(false) },
		"release fenced":   func(c *Client) { c.releaseFenced.Store(true) },
		"takeover":         func(c *Client) { c.markMembershipTakeoverEligible() },
		"migration":        func(c *Client) { c.balance.moving = true },
		"rollback":         func(c *Client) { c.balance.returning = true },
		"outstanding plan": func(c *Client) { c.balance.request.ID = "plan" },
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{managed: true, releaseReady: true, leaveToken: "receipt"}
			c.FenceDispatch()
			change(c)
			if errLeave := c.LeaveMembership(t.Context()); errLeave != nil || c.leaveToken == "" {
				t.Fatal("unsafe lifetime attempted to leave")
			}
		})
	}
}

func TestMembershipLeaveCancellationInterruptsBlockedReply(t *testing.T) {
	received := make(chan struct{})
	unblock := make(chan struct{})
	client, _ := newRedisCommandTestClient(t, func(args []string) string {
		if strings.EqualFold(args[0], "CLUSTER") {
			close(received)
			<-unblock
			return "+OK\r\n"
		}
		return balanceTestRedisReply(args)
	})
	defer close(unblock)
	client.testOperationTimeout = time.Minute
	client.managed, client.releaseReady, client.leaveToken = true, true, "receipt"
	client.FenceDispatch()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.LeaveMembership(ctx) }()
	select {
	case <-received:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("no leave command")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("reported success without an acknowledgement")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not interrupt a stalled leave")
	}
}
