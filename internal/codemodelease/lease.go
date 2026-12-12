// Package codemodelease holds short-lived, process-local Code Mode approvals.
package codemodelease

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
)

const (
	Lifetime   = 2 * time.Minute
	Capacity   = 1024
	MaxMembers = 16
	maxIDBytes = 1024
)

var (
	ErrInvalidApproval = errors.New("invalid Code Mode approval")
	ErrUnavailable     = errors.New("Code Mode lease unavailable")
	ErrCapacity        = errors.New("Code Mode lease registry full")
)

// LeaseID is an opaque reference to server-owned approval state.
type LeaseID struct{ value [32]byte }

// Encode returns the URL-safe wire representation of id. Treat it as sensitive.
func (id LeaseID) Encode() string { return base64.RawURLEncoding.EncodeToString(id.value[:]) }

// ParseLeaseID checks the wire format only. Use Resolve for authorization.
func ParseLeaseID(encoded string) (LeaseID, error) {
	var id LeaseID
	if len(encoded) != base64.RawURLEncoding.EncodedLen(len(id.value)) || strings.ContainsAny(encoded, "\r\n") {
		return LeaseID{}, ErrUnavailable
	}
	if _, err := base64.RawURLEncoding.Strict().Decode(id.value[:], []byte(encoded)); err != nil || id == (LeaseID{}) {
		return LeaseID{}, ErrUnavailable
	}
	return id, nil
}

type CallerID string

type CredentialID string

type OrganizationID string

// PolicyDigest identifies the entire effective Code Mode policy and feature set.
type PolicyDigest [sha256.Size]byte

// TokenFingerprint identifies the exact OAuth access token without retaining it.
type TokenFingerprint struct{ value [sha256.Size]byte }

// Fingerprint hashes the exact token bytes. An empty token yields an invalid fingerprint.
func Fingerprint(accessToken string) TokenFingerprint {
	if accessToken == "" {
		return TokenFingerprint{}
	}
	return TokenFingerprint{value: sha256.Sum256([]byte(accessToken))}
}

// Scope identifies the organization and effective policy shared by all approved members.
type Scope struct {
	Organization OrganizationID
	Policy       PolicyDigest
}

// PoolResetHeader carries a locally proven quota reset for this lease scope.
const PoolResetHeader = "X-Cliproxy-Code-Mode-Pool-Reset"

// Label identifies the scope on the wire without disclosing the organization ID.
func (s Scope) Label() string {
	h := sha256.New()
	h.Write([]byte(s.Organization))
	h.Write([]byte{0})
	h.Write(s.Policy[:])
	return hex.EncodeToString(h.Sum(nil))
}

// Credential is a server-verified Claude credential snapshot. Populate it from
// the actual selected account and token, not from claims in the client's request.
type Credential struct {
	ID    CredentialID
	Token TokenFingerprint
	Scope Scope
}

// Approval is an immutable, request-local result of Resolve. Do not share it
// across callers. Its zero value never authorizes a credential.
type Approval struct {
	grant *grant
	now   func() time.Time
}

// Scope returns the bound organization and policy for comparison, not as proof
// that the approval is still live. The zero Approval returns the zero Scope.
func (a Approval) Scope() Scope {
	if a.grant == nil {
		return Scope{}
	}
	return a.grant.scope
}

// Allow checks both the candidate's independently verified scope and its exact
// membership in a live approval.
func (a Approval) Allow(candidate Credential) bool {
	return candidate.Scope == a.Scope() && a.Match(candidate.ID, candidate.Token)
}

// Match checks the credential ID and token fingerprint against a live approval.
// Use it when the server has already bound the scope to the exact approved
// token. Check it on each attempt, including failover, with the actual token
// that will be sent. A refreshed token needs a new approval.
func (a Approval) Match(id CredentialID, token TokenFingerprint) bool {
	if a.grant == nil {
		return false
	}
	approved, ok := a.grant.members[id]
	return ok && subtle.ConstantTimeCompare(approved.value[:], token.value[:]) == 1 && a.grant.live(a.now())
}

type grant struct {
	caller        CallerID
	scope         Scope
	members       map[CredentialID]TokenFingerprint
	proofDeadline time.Time
	expiresAt     time.Time
}

func (g *grant) live(now time.Time) bool {
	return now.Before(g.expiresAt) && now.Before(g.proofDeadline)
}

// Registry is an in-memory lease registry. Use NewRegistry to construct it.
// A Registry must not be copied after first use.
type Registry struct {
	mu       sync.Mutex
	leases   map[LeaseID]*grant
	capacity int
	now      func() time.Time
	entropy  io.Reader
}

func NewRegistry() *Registry { return newRegistry(Capacity, time.Now, rand.Reader) }

func newRegistry(capacity int, now func() time.Time, entropy io.Reader) *Registry {
	return &Registry{leases: make(map[LeaseID]*grant), capacity: capacity, now: now, entropy: entropy}
}

// Issue records a grant for an authenticated local caller and one or more
// explicitly approved Claude credentials. The caller must supply trusted scope
// and token evidence. Credentials must have distinct IDs and share one scope.
// expiresAt must be the earliest member proof or token deadline. It must be
// in the future and is clamped to at most Lifetime from issuance.
// Expired entries are reclaimed before admission; live leases are never evicted.
func (r *Registry) Issue(caller CallerID, credentials []Credential, expiresAt time.Time) (LeaseID, error) {
	if !validID(string(caller)) || len(credentials) == 0 || len(credentials) > MaxMembers {
		return LeaseID{}, ErrInvalidApproval
	}
	scope := credentials[0].Scope
	if !validID(string(scope.Organization)) || scope.Policy == (PolicyDigest{}) {
		return LeaseID{}, ErrInvalidApproval
	}
	members := make(map[CredentialID]TokenFingerprint, len(credentials))
	for _, credential := range credentials {
		if !validID(string(credential.ID)) || credential.Token == (TokenFingerprint{}) || credential.Scope != scope {
			return LeaseID{}, ErrInvalidApproval
		}
		if _, exists := members[credential.ID]; exists {
			return LeaseID{}, ErrInvalidApproval
		}
		members[CredentialID(strings.Clone(string(credential.ID)))] = credential.Token
	}
	scope.Organization = OrganizationID(strings.Clone(string(scope.Organization)))

	r.mu.Lock()
	defer r.mu.Unlock()
	pruneAt := r.now()
	if !pruneAt.Before(expiresAt) {
		return LeaseID{}, ErrInvalidApproval
	}
	for id, existing := range r.leases {
		if !existing.live(pruneAt) {
			delete(r.leases, id)
		}
	}
	if len(r.leases) >= r.capacity {
		return LeaseID{}, ErrCapacity
	}
	var id LeaseID
	if _, err := io.ReadFull(r.entropy, id.value[:]); err != nil || id == (LeaseID{}) || r.leases[id] != nil {
		return LeaseID{}, ErrUnavailable
	}
	now := r.now()
	ttl := min(expiresAt.Sub(now), Lifetime)
	if ttl <= 0 {
		return LeaseID{}, ErrInvalidApproval
	}
	r.leases[id] = &grant{
		caller:        CallerID(strings.Clone(string(caller))),
		scope:         scope,
		members:       members,
		proofDeadline: expiresAt,
		expiresAt:     now.Add(ttl),
	}
	return id, nil
}

// Resolve authenticates the binding to caller and checks expiration. Unknown,
// expired, and wrong-caller leases are indistinguishable to the caller.
func (r *Registry) Resolve(id LeaseID, caller CallerID) (Approval, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.leases[id]
	if !ok {
		return Approval{}, ErrUnavailable
	}
	if !g.live(r.now()) {
		delete(r.leases, id)
		return Approval{}, ErrUnavailable
	}
	if g.caller != caller {
		return Approval{}, ErrUnavailable
	}
	return Approval{grant: g, now: r.now}, nil
}

func validID(s string) bool { return len(s) > 0 && len(s) <= maxIDBytes }
