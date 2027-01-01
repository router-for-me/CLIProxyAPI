package cliproxy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
)

func TestServiceMembershipLeaveAfterFinalRelease(t *testing.T) {
	for _, mode := range []string{"signal", "shutdown", "shutdown canceled", "release rejected", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			server := newRebalanceAdmissionHome(t, false)
			ack := make(chan struct{})
			var ackOnce sync.Once
			unblock := func() { ackOnce.Do(func() { close(ack) }) }
			leaves := make(chan []string, 4)
			server.mu.Lock()
			server.leaves, server.releaseACK = leaves, ack
			server.rejectRelease = mode == "release rejected"
			server.mu.Unlock()
			service := newRegistryTestService(t, server.listener)
			staged := make(chan struct{})
			var stages atomic.Int32
			service.homeConfigStageHook = func() {
				if stages.Add(1) == 2 {
					close(staged)
				}
			}
			ctx, cancel := context.WithCancelCause(context.Background())
			service.startHomeSubscriber(ctx)
			supervisor := service.homeSupervisor
			t.Cleanup(func() {
				unblock()
				cancel(nil)
				awaitRebalanceEvent(t, supervisor.done)
				home.ClearCurrent()
			})
			args := awaitRebalanceEvent(t, server.subscribed)
			if len(args) != 6 || !slices.Equal(args[4:], []string{"home-heartbeat/1", "home-leave/1"}) {
				t.Fatal("membership leave was not negotiated")
			}
			awaitRebalanceEvent(t, staged)
			service.homeMu.Lock()
			registry := service.homeRegistry
			service.homeMu.Unlock()
			if registry == nil {
				t.Fatal("service did not publish the acknowledged membership")
			}
			pending, errBegin := registry.BeginDispatch()
			if errBegin != nil {
				t.Fatal(errBegin)
			}
			scope, errInstall := registry.Install(pending, executionregistry.ScopeSpec{
				RequestID: "final", CredentialID: "cred", Model: "model", Accounted: true,
			})
			if errInstall != nil {
				t.Fatal(errInstall)
			}
			if errBind := scope.Bind(func() error {
				go scope.End("drain")
				return nil
			}); errBind != nil {
				t.Fatal(errBind)
			}
			stopped := make(chan error, 1)
			shutdownCtx, cancelShutdown := context.WithCancel(t.Context())
			defer cancelShutdown()
			switch mode {
			case "signal", "release rejected":
				// signal.NotifyContext may provide a cause distinct from context.Canceled.
				cancel(errors.New("signal: terminated"))
			case "shutdown", "shutdown canceled":
				go func() { stopped <- service.Shutdown(shutdownCtx) }()
			case "replacement":
				supervisor.cancel()
			}
			awaitRebalanceEvent(t, server.releases)
			select {
			case <-leaves:
				t.Fatal("left before final release was acknowledged")
			case <-supervisor.done:
				t.Fatal("subscriber exited before final release was acknowledged")
			default:
			}
			if mode == "shutdown canceled" {
				cancelShutdown()
			}
			unblock()
			awaitRebalanceEvent(t, supervisor.done)
			if mode == "shutdown" || mode == "shutdown canceled" {
				if errStop := awaitRebalanceEvent(t, stopped); errStop != nil && !errors.Is(errStop, shutdownCtx.Err()) {
					t.Fatal(errStop)
				}
			}
			if mode == "signal" || mode == "shutdown" {
				if got := awaitRebalanceEvent(t, leaves); !slices.Equal(got, []string{"CLUSTER", "LEAVE", "receipt"}) {
					t.Fatal("shutdown did not use the subscription receipt")
				}
			}
			if len(leaves) != 0 {
				t.Fatal("unexpected or repeated membership leave")
			}
		})
	}
}
