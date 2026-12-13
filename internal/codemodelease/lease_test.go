package codemodelease

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

const caller CallerID = "local-user"

func credential(id CredentialID, token string) Credential {
	return Credential{
		ID: id, Token: Fingerprint(token),
		Scope: Scope{Organization: "org", Policy: sha256.Sum256([]byte("effective policy and features"))},
	}
}

func fixture(capacity int) (*Registry, *time.Time) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var entropy bytes.Buffer
	for i := 1; i <= 32; i++ {
		entropy.Write(bytes.Repeat([]byte{byte(i)}, 32))
	}
	return newRegistry(capacity, func() time.Time { return now }, &entropy), &now
}

func issue(t *testing.T, r *Registry, deadline time.Time, members ...Credential) LeaseID {
	t.Helper()
	id, err := r.Issue(caller, members, deadline)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestApprovalBindsCallerAndExactMembers(t *testing.T) {
	r, now := fixture(2)
	a, b := credential("account-a", "token-a"), credential("account-b", "token-b")
	members := []Credential{a, b}
	id := issue(t, r, now.Add(time.Minute), members...)
	members[1] = credential("unapproved", "token-b")

	roundTrip, err := ParseLeaseID(id.Encode())
	if err != nil || roundTrip != id {
		t.Fatal("issued ID did not round-trip")
	}
	for _, otherCaller := range []CallerID{"", "different-user"} {
		if denied, err := r.Resolve(roundTrip, otherCaller); !errors.Is(err, ErrUnavailable) || denied.Match(a.ID, a.Token) {
			t.Fatal("lease resolved for the wrong caller")
		}
	}
	approval, err := r.Resolve(roundTrip, caller)
	if err != nil {
		t.Fatal(err)
	}
	if approval.Scope() != a.Scope {
		t.Fatal("resolved scope differs from approved scope")
	}
	for _, member := range []Credential{a, b} {
		if !approval.Allow(member) || !approval.Match(member.ID, member.Token) {
			t.Errorf("approved member %q denied", member.ID)
		}
	}
	for _, denied := range []Credential{
		credential(a.ID, "rotated-token"), credential(a.ID, "token-a "),
		credential(a.ID, "token-b"), credential(b.ID, "token-a"), members[1],
	} {
		if approval.Allow(denied) || approval.Match(denied.ID, denied.Token) {
			t.Errorf("incorrect ID and token pair allowed for %q", denied.ID)
		}
	}
	otherOrg, otherPolicy := a, a
	otherOrg.Scope.Organization = "other-org"
	otherPolicy.Scope.Policy[0] ^= 1
	if approval.Allow(otherOrg) || approval.Allow(otherPolicy) || (Approval{}).Allow(a) {
		t.Fatal("unapproved scope allowed")
	}
}

func TestIssueRejectsInvalidApprovals(t *testing.T) {
	r, now := fixture(1)
	a := credential("account-a", "token-a")
	otherOrg, otherPolicy, noOrg, noPolicy := credential("account-b", "token-b"), credential("account-b", "token-b"), a, a
	otherOrg.Scope.Organization = "other-org"
	otherPolicy.Scope.Policy[0] ^= 1
	noOrg.Scope.Organization = ""
	noPolicy.Scope.Policy = PolicyDigest{}
	validUntil := now.Add(time.Minute)
	for _, tc := range []struct {
		name     string
		caller   CallerID
		members  []Credential
		deadline time.Time
	}{
		{"missing caller", "", []Credential{a}, validUntil},
		{"oversized caller", CallerID(strings.Repeat("a", maxIDBytes+1)), []Credential{a}, validUntil},
		{"no members", caller, nil, validUntil},
		{"too many members", caller, make([]Credential, MaxMembers+1), validUntil},
		{"missing credential ID", caller, []Credential{credential("", "token")}, validUntil},
		{"missing fingerprint", caller, []Credential{credential(a.ID, "")}, validUntil},
		{"duplicate ID", caller, []Credential{a, credential(a.ID, "token-b")}, validUntil},
		{"mixed organizations", caller, []Credential{a, otherOrg}, validUntil},
		{"mixed policies", caller, []Credential{a, otherPolicy}, validUntil},
		{"missing organization", caller, []Credential{noOrg}, validUntil},
		{"missing policy", caller, []Credential{noPolicy}, validUntil},
		{"missing deadline", caller, []Credential{a}, time.Time{}},
		{"deadline is now", caller, []Credential{a}, *now},
		{"deadline passed", caller, []Credential{a}, now.Add(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if id, err := r.Issue(tc.caller, tc.members, tc.deadline); !errors.Is(err, ErrInvalidApproval) || id != (LeaseID{}) {
				t.Fatalf("expected invalid approval, got %v", err)
			}
		})
	}
	issue(t, r, validUntil, a)
}

func TestApprovalExpiresAndIssueReclaimsCapacity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		proofTTL time.Duration
		leaseTTL time.Duration
	}{
		{"proof deadline wins", 20 * time.Second, 20 * time.Second},
		{"lease lifetime wins", 10 * time.Minute, Lifetime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, now := fixture(1)
			member := credential("account-a", "token-a")
			expiry := now.Add(tc.leaseTTL)
			id := issue(t, r, now.Add(tc.proofTTL), member)
			*now = expiry.Add(-time.Nanosecond)
			if _, err := r.Issue(caller, []Credential{member}, now.Add(time.Minute)); !errors.Is(err, ErrCapacity) {
				t.Fatalf("expected full registry, got %v", err)
			}
			approval, err := r.Resolve(id, caller)
			if err != nil || !approval.Match(member.ID, member.Token) {
				t.Fatal("live lease was expired or evicted")
			}
			*now = expiry
			if approval.Match(member.ID, member.Token) || approval.Allow(member) {
				t.Fatal("previously resolved approval allowed an attempt at deadline")
			}
			if next := issue(t, r, now.Add(time.Minute), member); next == id {
				t.Fatal("new lease reused the old ID")
			}
			if _, err := r.Resolve(id, caller); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("expired lease resolves: %v", err)
			}
		})
	}
}

func TestResolveRejectsExpiredLeaseBeforePruning(t *testing.T) {
	r, now := fixture(1)
	member := credential("account-a", "token-a")
	deadline := now.Add(time.Second)
	id := issue(t, r, deadline, member)
	*now = deadline
	approval, err := r.Resolve(id, caller)
	if !errors.Is(err, ErrUnavailable) || approval.Match(member.ID, member.Token) {
		t.Fatalf("lease resolved at deadline before pruning: %v", err)
	}
}

func TestRegistryConcurrentAdmission(t *testing.T) {
	const capacity = 4
	r, now := fixture(capacity)
	deadline := now.Add(time.Minute)
	member := credential("account-a", "token-a")
	var workers sync.WaitGroup
	accepted := make(chan LeaseID, 12)
	for range cap(accepted) {
		workers.Go(func() {
			id, err := r.Issue(caller, []Credential{member}, deadline)
			if errors.Is(err, ErrCapacity) {
				return
			}
			if err != nil {
				t.Errorf("issue: %v", err)
				return
			}
			approval, err := r.Resolve(id, caller)
			if err != nil || !approval.Match(member.ID, member.Token) {
				t.Errorf("issued lease did not authorize member: %v", err)
			}
			accepted <- id
		})
	}
	workers.Wait()
	close(accepted)
	ids := make(map[LeaseID]struct{})
	for id := range accepted {
		if _, duplicate := ids[id]; duplicate {
			t.Fatal("registry issued duplicate lease IDs")
		}
		ids[id] = struct{}{}
	}
	if len(ids) != capacity {
		t.Fatalf("admitted %d distinct leases; want %d", len(ids), capacity)
	}
}
