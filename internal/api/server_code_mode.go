package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodelease"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodepolicy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const codeModeTokenHeader = "X-CLIProxy-Code-Mode-Token"

type codeModeProof struct {
	member codemodelease.Credential
	proof  codemodepolicy.Proof
}

type codeModeBroker struct {
	manager *coreauth.Manager
	verify  func(context.Context, codemodepolicy.Credential) (codemodepolicy.Proof, error)
	leases  *codemodelease.Registry

	mu      sync.Mutex
	proofs  []codeModeProof
	filling chan struct{}
	refresh time.Time
	enabled bool
}

func newCodeModeBroker(manager *coreauth.Manager) *codeModeBroker {
	return &codeModeBroker{manager: manager, leases: codemodelease.NewRegistry(),
		verify: codemodepolicy.NewVerifier(nil).Verify}
}

func (b *codeModeBroker) refreshProofs(ctx context.Context) {
	b.mu.Lock()
	if !b.enabled || time.Now().Before(b.refresh) || b.filling != nil {
		b.mu.Unlock()
		return
	}
	done := make(chan struct{})
	b.filling = done
	b.mu.Unlock()

	auths := b.manager.List()
	slices.SortFunc(auths, func(a, z *coreauth.Auth) int {
		if a.ID < z.ID {
			return -1
		}
		if a.ID > z.ID {
			return 1
		}
		return 0
	})
	batch, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make(chan codeModeProof, codemodelease.MaxMembers)
	var wg sync.WaitGroup
	n := 0
	for _, a := range auths {
		token := coreauth.CodeModeCredential(a)
		if token == "" {
			continue
		}
		account, _ := a.Metadata["account_uuid"].(string)
		org, _ := a.Metadata["organization_uuid"].(string)
		expiry, ok := a.OuterAccessTokenExpirationTime()
		if !ok || !time.Now().Add(30*time.Second).Before(expiry) || org == "" || account == "" {
			continue
		}
		n++
		wg.Go(func() {
			proof, err := b.verify(batch, codemodepolicy.Credential{
				AccessToken: token, Account: account, Organization: org, ExpiresAt: expiry,
			})
			if err != nil {
				return
			}
			member := codemodelease.Credential{
				ID: codemodelease.CredentialID(a.ID), Token: codemodelease.Fingerprint(token),
				Scope: codemodelease.Scope{Organization: codemodelease.OrganizationID(org), Policy: sha256.Sum256(proof.Policy)},
			}
			results <- codeModeProof{member: member, proof: proof}
		})
		if n == codemodelease.MaxMembers {
			break
		}
	}
	wg.Wait()
	close(results)
	proofs := make([]codeModeProof, 0, len(results))
	for p := range results {
		proofs = append(proofs, p)
	}
	slices.SortFunc(proofs, func(a, z codeModeProof) int {
		if a.member.ID < z.member.ID {
			return -1
		}
		if a.member.ID > z.member.ID {
			return 1
		}
		return 0
	})
	b.mu.Lock()
	b.proofs = proofs
	b.refresh = time.Now().Add(15 * time.Second)
	b.filling = nil
	close(done)
	b.mu.Unlock()
}

func (b *codeModeBroker) run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.refreshProofs(ctx)
		}
	}
}

func codeModeCaller(c *gin.Context) codemodelease.CallerID {
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return ""
	}
	principal := coreusage.APIKeyFromContext(c.Request.Context())
	if principal == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(principal))
	return codemodelease.CallerID(hex.EncodeToString(hash[:]))
}

func codeModeScopeLabel(scope codemodelease.Scope) string {
	h := sha256.New()
	h.Write([]byte(scope.Organization))
	h.Write([]byte{0})
	h.Write(scope.Policy[:])
	return hex.EncodeToString(h.Sum(nil))
}

func codeModeReplyError(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"type": code, "message": message}})
}

func (b *codeModeBroker) current(member codemodelease.Credential) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	return slices.ContainsFunc(b.proofs, func(proof codeModeProof) bool {
		return proof.member == member && now.Before(proof.proof.ExpiresAt)
	})
}

func (b *codeModeBroker) lease(c *gin.Context) {
	caller := codeModeCaller(c)
	if caller == "" {
		codeModeReplyError(c, http.StatusForbidden, "code_mode_local_only", "Code Mode approval requires an authenticated local caller.")
		return
	}
	c.Header("Cache-Control", "no-store")
	if b.manager == nil || b.manager.HomeEnabled() {
		codeModeReplyError(c, http.StatusServiceUnavailable, "code_mode_unavailable", "No local Claude OAuth route is available.")
		return
	}
	requested := c.Query("scope")
	if requested != "" {
		if _, err := hex.DecodeString(requested); len(requested) != 64 || err != nil {
			codeModeReplyError(c, http.StatusBadRequest, "invalid_code_mode_scope", "Invalid Code Mode scope.")
			return
		}
	}
	model := c.Query("model")
	if len(model) > 256 {
		codeModeReplyError(c, http.StatusBadRequest, "invalid_code_mode_model", "Invalid Code Mode model.")
		return
	}
	b.mu.Lock()
	b.enabled = true
	pending := b.filling
	ready := slices.ContainsFunc(b.proofs, func(p codeModeProof) bool {
		return time.Now().Add(time.Second).Before(p.proof.ExpiresAt) &&
			(requested == "" || requested == codeModeScopeLabel(p.member.Scope))
	})
	b.mu.Unlock()
	if !ready {
		if pending != nil {
			select {
			case <-c.Request.Context().Done():
				return
			case <-pending:
			}
		} else {
			b.refreshProofs(c.Request.Context())
		}
	}
	b.mu.Lock()
	proofs := b.proofs
	b.mu.Unlock()
	var members []codemodelease.Credential
	var policy json.RawMessage
	var expires time.Time
	for _, candidate := range proofs {
		if !time.Now().Add(time.Second).Before(candidate.proof.ExpiresAt) {
			continue
		}
		a, _ := b.manager.GetByID(string(candidate.member.ID))
		if codemodelease.Fingerprint(coreauth.CodeModeCredential(a)) != candidate.member.Token ||
			!b.manager.CodeModeSupportsModel(a, model) {
			continue
		}
		scope := codeModeScopeLabel(candidate.member.Scope)
		if requested != "" && scope != requested {
			continue
		}
		requested = scope
		members = append(members, candidate.member)
		if expires.IsZero() || candidate.proof.ExpiresAt.Before(expires) {
			policy, expires = candidate.proof.Policy, candidate.proof.ExpiresAt
		}
	}
	id, err := b.leases.Issue(caller, members, expires)
	if err != nil {
		codeModeReplyError(c, http.StatusServiceUnavailable, "code_mode_approval_unavailable",
			"No Claude OAuth account has current Code Mode approval for this scope.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": id.Encode(), "scope": requested, "policy": policy, "expiresAt": expires.UnixMilli()})
}

func (b *codeModeBroker) restrict(c *gin.Context) {
	headers := c.Request.Header.Values(codeModeTokenHeader)
	if len(headers) == 0 {
		return
	}
	c.Request.Header.Del(codeModeTokenHeader)
	if len(headers) == 1 && b.manager != nil {
		caller := codeModeCaller(c)
		if id, err := codemodelease.ParseLeaseID(headers[0]); caller != "" && err == nil {
			if approval, err := b.leases.Resolve(id, caller); err == nil {
				c.Request = c.Request.WithContext(b.manager.WithCodeModeApproval(c.Request.Context(), approval, b.current))
				return
			}
		}
	}
	codeModeReplyError(c, http.StatusServiceUnavailable, "code_mode_approval_unavailable",
		"Code Mode approval expired or is not valid for this caller.")
}
