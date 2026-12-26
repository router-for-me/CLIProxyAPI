package auth

import (
	"fmt"
	"testing"
)

func TestWeightedPoolState_AdvanceMemberAndSyncDynamicSemantics(t *testing.T) {
	st := &weightedPoolState{route: "r", dynamic: true}

	// Initial insert of odd keys.
	var oddIDs []string
	var oddW []int64
	var oddV []weightedAuthVersion
	for i := 1; i < 40; i += 2 {
		oddIDs = append(oddIDs, fmt.Sprintf("auth-%03d", i))
		oddW = append(oddW, int64(i))
		oddV = append(oddV, weightedAuthVersion{regEpoch: 1, regGen: 1})
	}
	st.syncDynamicMembers(oddIDs, oddW, oddV)
	if len(st.members) != len(oddIDs) {
		t.Fatalf("len(members) = %d, want %d", len(st.members), len(oddIDs))
	}

	// Prepend + interleave + append new keys while bumping regEpoch on one existing key.
	var allIDs []string
	var allW []int64
	var allV []weightedAuthVersion
	for i := 0; i < 45; i++ {
		id := fmt.Sprintf("auth-%03d", i)
		allIDs = append(allIDs, id)
		allW = append(allW, int64(i+1))
		epoch := uint64(1)
		if i == 7 {
			epoch = 2
		}
		allV = append(allV, weightedAuthVersion{regEpoch: epoch, regGen: 1})
	}
	prevEpoch7 := st.members[3].epoch
	st.syncDynamicMembers(allIDs, allW, allV)
	if len(st.members) != len(allIDs) {
		t.Fatalf("len(members) after merge = %d, want %d", len(st.members), len(allIDs))
	}
	for i, id := range allIDs {
		if st.members[i].id != id {
			t.Fatalf("members[%d].id = %q, want %q", i, st.members[i].id, id)
		}
		if st.members[i].weight != allW[i] {
			t.Fatalf("members[%d].weight = %d, want %d", i, st.members[i].weight, allW[i])
		}
	}
	if st.members[7].epoch <= prevEpoch7 {
		t.Fatalf("expected bumped regEpoch to allocate a fresh member epoch, got %d <= %d", st.members[7].epoch, prevEpoch7)
	}

	// Duplicate IDs in sorted slice preserve last-write-wins behavior without creating duplicate members.
	dupIDs := []string{"auth-000", "auth-000", "auth-new", "auth-new"}
	dupW := []int64{1, 9, 2, 5}
	dupV := []weightedAuthVersion{
		{regEpoch: 1, regGen: 1},
		{regEpoch: 1, regGen: 3},
		{regEpoch: 1, regGen: 1},
		{regEpoch: 2, regGen: 1},
	}
	st.syncDynamicMembers(dupIDs, dupW, dupV)
	idx0, ok0 := st.findMember("auth-000")
	if !ok0 || st.members[idx0].weight != 9 || st.members[idx0].regGen != 3 {
		t.Fatalf("duplicate existing member = %+v (ok=%v), want weight=9 regGen=3", st.members[idx0], ok0)
	}
	idxNew, okNew := st.findMember("auth-new")
	if !okNew || st.members[idxNew].weight != 5 || st.members[idxNew].regEpoch != 2 {
		t.Fatalf("duplicate inserted member = %+v (ok=%v), want weight=5 regEpoch=2", st.members[idxNew], okNew)
	}
	for i := 1; i < len(st.members); i++ {
		if st.members[i].id <= st.members[i-1].id {
			t.Fatalf("members not strictly sorted at %d: %q <= %q", i, st.members[i].id, st.members[i-1].id)
		}
	}

	// Sparse galloping search matches findMember for every probe key.
	probes := []string{"auth-000", "auth-001", "auth-019", "auth-030", "auth-044", "auth-045", "auth-new", "zzz"}
	cursor := 0
	for _, probe := range probes {
		wantIdx, wantOK := st.findMember(probe)
		gotIdx, gotOK := st.advanceMember(cursor, probe)
		if gotIdx != wantIdx || gotOK != wantOK {
			t.Fatalf("advanceMember(%d, %q) = (%d, %v), want (%d, %v)", cursor, probe, gotIdx, gotOK, wantIdx, wantOK)
		}
		cursor = gotIdx
	}
}

func TestWeightedPoolState_PruneDynamicMembersPreservesInFlightAndPresent(t *testing.T) {
	total := maxSmoothWeightedStateEntries + 20
	ids := make([]string, total)
	weights := make([]int64, total)
	versions := make([]weightedAuthVersion, total)
	for i := 0; i < total; i++ {
		ids[i] = fmt.Sprintf("auth-%04d", i)
		weights[i] = 1
		versions[i] = weightedAuthVersion{regEpoch: 1, regGen: 1}
	}
	st := &weightedPoolState{route: "r", dynamic: true}
	st.syncDynamicMembers(ids, weights, versions)
	st.peak = 4
	// Mark an absent member as in-flight; it must survive pruning.
	st.members[5].inFlight = 1
	present := []string{ids[0], ids[10], ids[total-1]}
	st.pruneDynamicMembers(present)

	want := []string{ids[0], ids[5], ids[10], ids[total-1]}
	if len(st.members) != len(want) {
		t.Fatalf("len(members) after prune = %d, want %d", len(st.members), len(want))
	}
	for i, w := range want {
		if st.members[i].id != w {
			t.Fatalf("members[%d].id = %q, want %q", i, st.members[i].id, w)
		}
	}
}

func TestWeightedRoundRobinSelector_LargeOrderEvictionAndForget(t *testing.T) {
	sel := &WeightedRoundRobinSelector{maxKeys: 3}
	a := []*Auth{{ID: "shared", RegistrationEpoch: 1, Generation: 1}}
	ids := []string{"shared"}
	weights := []int64{1}
	versions := []weightedAuthVersion{{regEpoch: 1, regGen: 1}}

	sel.mu.Lock()
	_, r1 := sel.reserveDynamicPoolLocked("k1", "k1", a, weights, ids, versions, "")
	_, r2 := sel.reserveDynamicPoolLocked("k2", "k2", a, weights, ids, versions, "")
	_, r3 := sel.reserveDynamicPoolLocked("k3", "k3", a, weights, ids, versions, "")
	// Keep k1 in-flight; k2 should be evicted first when k4 enters.
	r2.state.inFlight = 0
	r3.state.inFlight = 0
	_, r4 := sel.reserveDynamicPoolLocked("k4", "k4", a, weights, ids, versions, "")
	if sel.largeStates["k2"] != nil {
		sel.mu.Unlock()
		t.Fatalf("expected idle oldest pool k2 to be evicted before in-flight k1")
	}
	if sel.largeStates["k1"] == nil || sel.largeStates["k3"] == nil || sel.largeStates["k4"] == nil {
		sel.mu.Unlock()
		t.Fatalf("expected k1, k3, k4 to remain in largeStates")
	}
	if sel.largeOrder.Len() != 3 {
		sel.mu.Unlock()
		t.Fatalf("largeOrder.Len() = %d, want 3", sel.largeOrder.Len())
	}
	r1.state.inFlight = 0
	r4.state.inFlight = 0
	sel.mu.Unlock()

	sel.ForgetAuth("shared")
	sel.mu.Lock()
	defer sel.mu.Unlock()
	if len(sel.largeStates) != 0 || sel.largeOrder.Len() != 0 {
		t.Fatalf("expected ForgetAuth to clear largeStates (%d) and largeOrder (%d)", len(sel.largeStates), sel.largeOrder.Len())
	}
}
