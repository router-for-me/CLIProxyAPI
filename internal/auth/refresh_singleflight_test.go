package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestRefreshSingleFlight_StaggeredForcedWaitersShareSingleFollowUp(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	joined := make(chan struct{}, 2)
	secondWoke := make(chan struct{})
	secondRelease := make(chan struct{})

	var wakeCount atomic.Int32
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				joined <- struct{}{}
			}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness && wakeCount.Add(1) == 2 {
				close(secondWoke)
				<-secondRelease
			}
		},
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(context.Context) error {
		close(probeEntered)
		<-probeRelease
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	type outcome struct {
		val string
		err error
	}
	normalDone := make(chan outcome, 1)
	forced1Done := make(chan outcome, 1)
	forced2Done := make(chan outcome, 1)

	go func() {
		v, err := group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
		normalDone <- outcome{val: v, err: err}
	}()
	<-probeEntered

	go func() {
		v, err := group.Do(context.Background(), "tok", true, checkReadiness, doRefresh)
		forced1Done <- outcome{val: v, err: err}
	}()
	<-joined

	go func() {
		v, err := group.Do(context.Background(), "tok", true, checkReadiness, doRefresh)
		forced2Done <- outcome{val: v, err: err}
	}()
	<-joined

	close(probeRelease)

	normalOut := <-normalDone
	if !errors.Is(normalOut.err, ErrRefreshDeferred) {
		t.Fatalf("normal outcome = %+v, want ErrRefreshDeferred", normalOut)
	}

	// Wait for the first forced waiter to completely finish its follow-up refresh and exit singleflight,
	// while the second forced waiter is still paused right after waking from the deferred flight.
	<-secondWoke
	var firstOut outcome
	var secondChan chan outcome
	select {
	case firstOut = <-forced1Done:
		secondChan = forced2Done
	case firstOut = <-forced2Done:
		secondChan = forced1Done
	}
	if firstOut.err != nil || firstOut.val != "rotated-token" {
		close(secondRelease)
		t.Fatalf("first forced outcome = %+v, want rotated-token", firstOut)
	}
	if got := group.InFlightCount(); got != 0 {
		close(secondRelease)
		t.Fatalf("InFlightCount after first forced caller completed = %d, want 0", got)
	}

	// Release the staggered second forced waiter after the key has already left the in-flight map.
	close(secondRelease)
	secondOut := <-secondChan
	if secondOut.err != nil || secondOut.val != "rotated-token" {
		t.Fatalf("second forced outcome = %+v, want rotated-token", secondOut)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
}

func TestRefreshSingleFlight_CancelledForcedWaiterCleansUpUnstartedPromotion(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	newNormalJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})

	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
			} else {
				newNormalJoined <- struct{}{}
			}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
			}
		},
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(context.Context) error {
		close(probeEntered)
		<-probeRelease
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "should-not-run", nil
	}

	normalDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(context.Background(), "tok", false, checkReadiness, doRefresh)
		normalDone <- err
	}()
	<-probeEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined

	close(probeRelease)
	if err := <-normalDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("leader err = %v, want ErrRefreshDeferred", err)
	}
	<-forcedWoke

	// While the promoted follow-up flight is installed but not yet started, a normal newcomer joins it.
	newcomerDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(context.Background(), "tok", false, checkReadiness, doRefresh)
		newcomerDone <- err
	}()
	<-newNormalJoined

	// Cancel the sole forced waiter before it starts the promoted flight.
	cancelForced()
	close(forcedRelease)

	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("forced err = %v, want context.Canceled", err)
	}
	if err := <-newcomerDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("newcomer err = %v, want ErrRefreshDeferred", err)
	}
	if got := refreshCalls.Load(); got != 0 {
		t.Fatalf("refreshCalls = %d, want 0", got)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0", got)
	}
}
