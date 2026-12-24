package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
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

func TestRefreshSingleFlight_RequestWaiterRetriesAfterBackgroundDeferral(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	requestJoined := make(chan struct{}, 1)
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if !skipReadiness {
				select {
				case requestJoined <- struct{}{}:
				default:
				}
			}
		},
		nil,
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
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
	backgroundDone := make(chan outcome, 1)
	requestDone := make(chan outcome, 1)

	go func() {
		v, err := group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
		backgroundDone <- outcome{val: v, err: err}
	}()
	<-probeEntered

	go func() {
		v, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		requestDone <- outcome{val: v, err: err}
	}()
	<-requestJoined
	close(probeRelease)

	backgroundOut := <-backgroundDone
	if !errors.Is(backgroundOut.err, ErrRefreshDeferred) {
		t.Fatalf("background outcome = %+v, want ErrRefreshDeferred", backgroundOut)
	}
	requestOut := <-requestDone
	if requestOut.err != nil || requestOut.val != "rotated-token" {
		t.Fatalf("request outcome = %+v, want rotated-token after background deferral", requestOut)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 request-ready follow-up", got)
	}
}

func TestRefreshSingleFlight_CancelledForcedWaiterLetsRequestWaiterRetry(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	requestJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			select {
			case requestJoined <- struct{}{}:
			default:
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
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	backgroundDone := make(chan error, 1)
	go func() {
		_, err := group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
		backgroundDone <- err
	}()
	<-probeEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined

	requestCtx, cancelRequest := context.WithTimeout(WithRequestRefreshReadiness(context.Background()), 2*time.Second)
	defer cancelRequest()
	requestDone := make(chan error, 1)
	var requestVal string
	go func() {
		val, err := group.DoCancellable(requestCtx, "tok", false, checkReadiness, doRefresh)
		requestVal = val
		requestDone <- err
	}()
	<-requestJoined

	close(probeRelease)
	<-forcedWoke
	cancelForced()
	close(forcedRelease)
	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("forced err = %v, want context.Canceled", err)
	}

	if err := <-backgroundDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("background err = %v, want ErrRefreshDeferred", err)
	}
	select {
	case err := <-requestDone:
		if err != nil || requestVal != "rotated-token" {
			t.Fatalf("request outcome = (%q, %v), want rotated-token after forced waiter cancelled", requestVal, err)
		}
	case <-requestCtx.Done():
		t.Fatal("request waiter hung after the forced waiter cancelled")
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 request-ready follow-up", got)
	}
}

func TestRefreshSingleFlight_CancelledRequestWaiterDoesNotStrandFollowUp(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	requestJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	requestWoke := make(chan struct{})
	requestRelease := make(chan struct{})
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			select {
			case requestJoined <- struct{}{}:
			default:
			}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
				return
			}
			select {
			case <-requestWoke:
			default:
				close(requestWoke)
				<-requestRelease
			}
		},
	)

	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	go func() {
		_, _ = group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
	}()
	<-forcedJoined

	requestCtx, cancelRequest := context.WithCancel(WithRequestRefreshReadiness(context.Background()))
	requestDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(requestCtx, "tok", false, checkReadiness, doRefresh)
		requestDone <- err
	}()
	<-requestJoined

	close(probeRelease)
	<-forcedWoke
	<-requestWoke
	close(requestRelease)
	cancelRequest()
	if err := <-requestDone; !errors.Is(err, context.Canceled) {
		close(forcedRelease)
		t.Fatalf("request err = %v, want context.Canceled", err)
	}
	cancelForced()
	close(forcedRelease)

	followCtx, cancelFollow := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFollow()
	_, errFollow := group.DoCancellable(followCtx, "tok", false, checkReadiness, doRefresh)
	if errFollow == nil || errors.Is(errFollow, context.DeadlineExceeded) || errors.Is(errFollow, context.Canceled) {
		t.Fatalf("follow-up background refresh err = %v, want deferred readiness without hanging", errFollow)
	}
	if !errors.Is(errFollow, ErrRefreshDeferred) {
		t.Fatalf("follow-up background refresh err = %v, want ErrRefreshDeferred", errFollow)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after cancelled waiters", got)
	}
}

func TestRefreshSingleFlight_RequestNewcomerRetriesAfterForcedCancel(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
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
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	go func() {
		_, _ = group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
	}()
	<-forcedJoined
	close(probeRelease)
	<-forcedWoke

	requestCtx, cancelRequest := context.WithTimeout(WithRequestRefreshReadiness(context.Background()), 2*time.Second)
	defer cancelRequest()
	requestDone := make(chan error, 1)
	var requestVal string
	go func() {
		val, err := group.DoCancellable(requestCtx, "tok", false, checkReadiness, doRefresh)
		requestVal = val
		requestDone <- err
	}()

	cancelForced()
	close(forcedRelease)

	select {
	case err := <-requestDone:
		if err != nil || requestVal != "rotated-token" {
			t.Fatalf("request newcomer outcome = (%q, %v), want rotated-token after forced cancel", requestVal, err)
		}
	case <-requestCtx.Done():
		t.Fatal("request newcomer hung or expired after the forced waiter cancelled")
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 request-ready follow-up", got)
	}
}

func TestRefreshSingleFlight_RequestFollowUpDeferralDoesNotStrandKey(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	requestJoined := make(chan struct{}, 1)
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if !skipReadiness {
				select {
				case requestJoined <- struct{}{}:
				default:
				}
			}
		},
		nil,
	)

	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	requestDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		requestDone <- err
	}()
	<-requestJoined
	close(probeRelease)
	if err := <-requestDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("request follow-up err = %v, want ErrRefreshDeferred", err)
	}

	followCtx, cancelFollow := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFollow()
	_, errFollow := group.DoCancellable(followCtx, "tok", false, checkReadiness, doRefresh)
	if errFollow == nil || errors.Is(errFollow, context.DeadlineExceeded) || errors.Is(errFollow, context.Canceled) {
		t.Fatalf("later background refresh err = %v, want deferred readiness without hanging", errFollow)
	}
	if !errors.Is(errFollow, ErrRefreshDeferred) {
		t.Fatalf("later background refresh err = %v, want ErrRefreshDeferred", errFollow)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after deferred follow-up", got)
	}
}

func TestRefreshSingleFlight_RequestNewcomerFollowUpDeferralDoesNotStrandKey(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	requestJoined := make(chan struct{}, 2)
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if !skipReadiness {
				requestJoined <- struct{}{}
			}
		},
		nil,
	)

	var requestChecks atomic.Int32
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			if requestChecks.Add(1) == 1 {
				close(followEntered)
				<-followRelease
			}
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	firstDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		firstDone <- err
	}()
	<-requestJoined
	close(probeRelease)
	<-followEntered

	secondDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		secondDone <- err
	}()
	<-requestJoined
	close(followRelease)

	if err := <-firstDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("first request follow-up err = %v, want ErrRefreshDeferred", err)
	}
	if err := <-secondDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("request newcomer err = %v, want ErrRefreshDeferred", err)
	}

	followCtx, cancelFollow := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelFollow()
	_, errFollow := group.DoCancellable(followCtx, "tok", false, checkReadiness, doRefresh)
	if errFollow == nil || errors.Is(errFollow, context.DeadlineExceeded) || errors.Is(errFollow, context.Canceled) {
		t.Fatalf("later background refresh err = %v, want deferred readiness without hanging", errFollow)
	}
	if !errors.Is(errFollow, ErrRefreshDeferred) {
		t.Fatalf("later background refresh err = %v, want ErrRefreshDeferred", errFollow)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after deferred newcomer follow-up", got)
	}
}

func TestRefreshSingleFlight_ForcedWaiterUpgradesRequestFollowUp(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	requestJoined := make(chan struct{}, 1)
	forcedJoined := make(chan struct{}, 1)
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			select {
			case requestJoined <- struct{}{}:
			default:
			}
		},
		nil,
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			close(followEntered)
			<-followRelease
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	requestDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		requestDone <- err
	}()
	<-requestJoined
	close(probeRelease)
	<-followEntered

	forcedDone := make(chan error, 1)
	var forcedVal string
	go func() {
		val, err := group.Do(context.Background(), "tok", true, checkReadiness, doRefresh)
		forcedVal = val
		forcedDone <- err
	}()
	<-forcedJoined
	close(followRelease)

	if err := <-requestDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("request follow-up err = %v, want ErrRefreshDeferred", err)
	}
	if err := <-forcedDone; err != nil || forcedVal != "rotated-token" {
		t.Fatalf("forced waiter outcome = (%q, %v), want rotated-token after request follow-up deferred", forcedVal, err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 forced upgrade", got)
	}
}

func TestRefreshSingleFlight_ForcedWaiterFollowsPromotionFromUnstartedJoin(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	requestJoined := make(chan struct{}, 1)
	requestWoke := make(chan struct{})
	requestRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	forcedRelease := make(chan struct{})
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				select {
				case forcedJoined <- struct{}{}:
					<-forcedRelease
				default:
				}
				return
			}
			select {
			case requestJoined <- struct{}{}:
			default:
			}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				return
			}
			select {
			case <-requestWoke:
			default:
				close(requestWoke)
				<-requestRelease
			}
		},
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			close(followEntered)
			<-followRelease
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	requestDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		requestDone <- err
	}()
	<-requestJoined
	close(probeRelease)
	<-requestWoke

	forcedDone := make(chan error, 1)
	var forcedVal string
	go func() {
		val, err := group.Do(context.Background(), "tok", true, checkReadiness, doRefresh)
		forcedVal = val
		forcedDone <- err
	}()
	<-forcedJoined
	close(requestRelease)
	<-followEntered
	close(forcedRelease)
	close(followRelease)

	if err := <-requestDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("request follow-up err = %v, want ErrRefreshDeferred", err)
	}
	if err := <-forcedDone; err != nil || forcedVal != "rotated-token" {
		t.Fatalf("forced waiter outcome = (%q, %v), want rotated-token after unstarted join", forcedVal, err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 forced upgrade", got)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after forced promotion", got)
	}
}

func TestRefreshSingleFlight_CancelledNewcomerKeepsOriginalForcedWaiter(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	newcomerJoined := make(chan struct{}, 1)
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			select {
			case newcomerJoined <- struct{}{}:
			default:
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
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	forcedDone := make(chan error, 1)
	var forcedVal string
	go func() {
		val, err := group.Do(context.Background(), "tok", true, checkReadiness, doRefresh)
		forcedVal = val
		forcedDone <- err
	}()
	<-forcedJoined
	close(probeRelease)
	<-forcedWoke

	newcomerCtx, cancelNewcomer := context.WithCancel(WithRequestRefreshReadiness(context.Background()))
	newcomerDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(newcomerCtx, "tok", false, checkReadiness, doRefresh)
		newcomerDone <- err
	}()
	<-newcomerJoined
	cancelNewcomer()
	if err := <-newcomerDone; !errors.Is(err, context.Canceled) {
		close(forcedRelease)
		t.Fatalf("newcomer err = %v, want context.Canceled", err)
	}
	close(forcedRelease)

	if err := <-forcedDone; err != nil || forcedVal != "rotated-token" {
		t.Fatalf("forced waiter outcome = (%q, %v), want rotated-token after newcomer cancelled", forcedVal, err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 forced refresh", got)
	}
}

func TestRefreshSingleFlight_PromotedLeaderDoesNotStrandForcedPromotion(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	originalJoined := make(chan struct{}, 1)
	originalWoke := make(chan struct{})
	originalRelease := make(chan struct{})
	newcomerJoined := make(chan struct{}, 1)
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	var requestJoins atomic.Int32
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			if requestJoins.Add(1) == 1 {
				originalJoined <- struct{}{}
				return
			}
			newcomerJoined <- struct{}{}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
				return
			}
			select {
			case <-originalWoke:
			default:
				close(originalWoke)
				<-originalRelease
			}
		},
	)

	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			close(followEntered)
			<-followRelease
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	originalCtx, cancelOriginal := context.WithCancel(WithRequestRefreshReadiness(context.Background()))
	originalDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(originalCtx, "tok", false, checkReadiness, doRefresh)
		originalDone <- err
	}()
	<-originalJoined
	close(probeRelease)
	<-originalWoke

	newcomerDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		newcomerDone <- err
	}()
	<-newcomerJoined
	<-followEntered
	cancelOriginal()
	close(originalRelease)
	if err := <-originalDone; !errors.Is(err, context.Canceled) {
		close(followRelease)
		t.Fatalf("original waiter err = %v, want context.Canceled", err)
	}

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined
	close(followRelease)
	if err := <-newcomerDone; !errors.Is(err, ErrRefreshDeferred) {
		cancelForced()
		close(forcedRelease)
		t.Fatalf("newcomer follow-up err = %v, want ErrRefreshDeferred", err)
	}
	<-forcedWoke
	cancelForced()
	close(forcedRelease)
	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("forced waiter err = %v, want context.Canceled", err)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after promoted leader and forced waiter left", got)
	}

	backgroundDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(context.Background(), "tok", false, checkReadiness, doRefresh)
		backgroundDone <- err
	}()
	select {
	case err := <-backgroundDone:
		if !errors.Is(err, ErrRefreshDeferred) {
			t.Fatalf("later background refresh err = %v, want ErrRefreshDeferred", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("later background refresh hung on a stranded promotion")
	}
}

func TestRefreshSingleFlight_LiveOriginalWaiterRetriesAfterForcedCancel(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	originalJoined := make(chan struct{}, 1)
	originalWoke := make(chan struct{})
	originalRelease := make(chan struct{})
	newcomerJoined := make(chan struct{}, 1)
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	var requestJoins atomic.Int32
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			if requestJoins.Add(1) == 1 {
				originalJoined <- struct{}{}
				return
			}
			newcomerJoined <- struct{}{}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
				return
			}
			select {
			case <-originalWoke:
			default:
				close(originalWoke)
				<-originalRelease
			}
		},
	)

	var refreshCalls atomic.Int32
	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			select {
			case <-followEntered:
			default:
				close(followEntered)
				<-followRelease
				return ErrRefreshDeferred
			}
			return nil
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		refreshCalls.Add(1)
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	originalDone := make(chan error, 1)
	var originalVal string
	go func() {
		val, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		originalVal = val
		originalDone <- err
	}()
	<-originalJoined
	close(probeRelease)
	<-originalWoke

	newcomerDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		newcomerDone <- err
	}()
	<-newcomerJoined
	<-followEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined
	close(followRelease)
	if err := <-newcomerDone; !errors.Is(err, ErrRefreshDeferred) {
		cancelForced()
		close(forcedRelease)
		close(originalRelease)
		t.Fatalf("newcomer follow-up err = %v, want ErrRefreshDeferred", err)
	}
	<-forcedWoke
	cancelForced()
	close(forcedRelease)
	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		close(originalRelease)
		t.Fatalf("forced waiter err = %v, want context.Canceled", err)
	}
	close(originalRelease)

	if err := <-originalDone; err != nil || originalVal != "rotated-token" {
		t.Fatalf("original waiter outcome = (%q, %v), want rotated-token after forced cancel", originalVal, err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1 request-ready retry", got)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after original waiter retry", got)
	}
}

func TestRefreshSingleFlight_OriginalLeaderDoesNotStrandForcedPromotion(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	originalJoined := make(chan struct{}, 1)
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			select {
			case originalJoined <- struct{}{}:
			default:
			}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
			}
		},
	)

	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			close(followEntered)
			<-followRelease
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	originalDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		originalDone <- err
	}()
	<-originalJoined
	close(probeRelease)
	<-followEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined
	close(followRelease)
	<-forcedWoke
	cancelForced()
	close(forcedRelease)
	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("forced waiter err = %v, want context.Canceled", err)
	}
	if err := <-originalDone; !errors.Is(err, ErrRefreshDeferred) {
		t.Fatalf("original follow-up err = %v, want ErrRefreshDeferred", err)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after original leader and forced waiter left", got)
	}

	backgroundDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(context.Background(), "tok", false, checkReadiness, doRefresh)
		backgroundDone <- err
	}()
	select {
	case err := <-backgroundDone:
		if !errors.Is(err, ErrRefreshDeferred) {
			t.Fatalf("later background refresh err = %v, want ErrRefreshDeferred", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("later background refresh hung on a stranded promotion")
	}
}

func TestRefreshSingleFlight_LastAncestorCancelCleansDescendantPromotion(t *testing.T) {
	var group RefreshSingleFlight[string]
	t.Cleanup(group.Clear)

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	followEntered := make(chan struct{})
	followRelease := make(chan struct{})
	originalJoined := make(chan struct{}, 1)
	originalWoke := make(chan struct{})
	originalRelease := make(chan struct{})
	newcomerJoined := make(chan struct{}, 1)
	forcedJoined := make(chan struct{}, 1)
	forcedWoke := make(chan struct{})
	forcedRelease := make(chan struct{})
	var requestJoins atomic.Int32
	group.SetTestHooks(
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				forcedJoined <- struct{}{}
				return
			}
			if requestJoins.Add(1) == 1 {
				originalJoined <- struct{}{}
				return
			}
			newcomerJoined <- struct{}{}
		},
		func(_ string, skipReadiness bool) {
			if skipReadiness {
				close(forcedWoke)
				<-forcedRelease
				return
			}
			select {
			case <-originalWoke:
			default:
				close(originalWoke)
				<-originalRelease
			}
		},
	)

	checkReadiness := func(ctx context.Context) error {
		if HasRequestRefreshReadiness(ctx) {
			close(followEntered)
			<-followRelease
			return ErrRefreshDeferred
		}
		select {
		case <-probeEntered:
		default:
			close(probeEntered)
			<-probeRelease
		}
		return ErrRefreshDeferred
	}
	doRefresh := func(context.Context) (string, error) {
		return "rotated-token", nil
	}

	go func() {
		_, _ = group.Do(context.Background(), "tok", false, checkReadiness, doRefresh)
	}()
	<-probeEntered

	originalCtx, cancelOriginal := context.WithCancel(WithRequestRefreshReadiness(context.Background()))
	originalDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(originalCtx, "tok", false, checkReadiness, doRefresh)
		originalDone <- err
	}()
	<-originalJoined
	close(probeRelease)
	<-originalWoke

	newcomerDone := make(chan error, 1)
	go func() {
		_, err := group.Do(WithRequestRefreshReadiness(context.Background()), "tok", false, checkReadiness, doRefresh)
		newcomerDone <- err
	}()
	<-newcomerJoined
	<-followEntered

	forcedCtx, cancelForced := context.WithCancel(context.Background())
	forcedDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(forcedCtx, "tok", true, checkReadiness, doRefresh)
		forcedDone <- err
	}()
	<-forcedJoined
	close(followRelease)
	if err := <-newcomerDone; !errors.Is(err, ErrRefreshDeferred) {
		cancelForced()
		close(forcedRelease)
		cancelOriginal()
		close(originalRelease)
		t.Fatalf("newcomer follow-up err = %v, want ErrRefreshDeferred", err)
	}
	<-forcedWoke
	cancelForced()
	close(forcedRelease)
	if err := <-forcedDone; !errors.Is(err, context.Canceled) {
		cancelOriginal()
		close(originalRelease)
		t.Fatalf("forced waiter err = %v, want context.Canceled", err)
	}

	cancelOriginal()
	close(originalRelease)
	if err := <-originalDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("original waiter err = %v, want context.Canceled", err)
	}
	if got := group.InFlightCount(); got != 0 {
		t.Fatalf("InFlightCount = %d, want 0 after last ancestor waiter cancelled", got)
	}

	backgroundDone := make(chan error, 1)
	go func() {
		_, err := group.DoCancellable(context.Background(), "tok", false, checkReadiness, doRefresh)
		backgroundDone <- err
	}()
	select {
	case err := <-backgroundDone:
		if !errors.Is(err, ErrRefreshDeferred) {
			t.Fatalf("later background refresh err = %v, want ErrRefreshDeferred", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("later background refresh hung on a stranded descendant promotion")
	}
}
