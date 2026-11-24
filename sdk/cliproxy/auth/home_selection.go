package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type executionResources struct {
	mu      sync.Mutex
	closed  bool
	closers []func() error
}

type homeAttemptContextKey struct{}

type attemptCancel struct {
	cancel context.CancelFunc
	once   sync.Once
}

func (a *attemptCancel) Cancel() {
	if a == nil || a.cancel == nil {
		return
	}
	a.once.Do(a.cancel)
}

type attemptCancels struct {
	mu      sync.Mutex
	closed  bool
	next    uint64
	cancels map[uint64]*attemptCancel
}

func (a *attemptCancels) Add(cancel context.CancelFunc) (func(), error) {
	return a.addAttempt(&attemptCancel{cancel: cancel})
}

func (a *attemptCancels) addAttempt(attempt *attemptCancel) (func(), error) {
	if a == nil || attempt == nil || attempt.cancel == nil {
		return func() {}, executionregistry.ErrInvalidExecutionResource
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		attempt.Cancel()
		return func() {}, executionregistry.ErrRegistryNotAccepting
	}
	if a.cancels == nil {
		a.cancels = make(map[uint64]*attemptCancel)
	}
	a.next++
	token := a.next
	a.cancels[token] = attempt
	a.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			delete(a.cancels, token)
			a.mu.Unlock()
			attempt.Cancel()
		})
	}, nil
}

func (a *attemptCancels) Close() error {
	return a.close(nil)
}

func (a *attemptCancels) close(preserved *attemptCancel) error {
	if a == nil {
		return nil
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	cancels := a.cancels
	a.cancels = nil
	a.mu.Unlock()

	for _, cancel := range cancels {
		if cancel != preserved {
			cancel.Cancel()
		}
	}
	return nil
}

func (a *attemptCancels) Len() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.cancels)
}

func (r *executionResources) Add(closeFn func() error) error {
	if closeFn == nil {
		return executionregistry.ErrInvalidExecutionResource
	}

	r.mu.Lock()
	if !r.closed {
		r.closers = append(r.closers, closeFn)
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	if errClose := closeFn(); errClose != nil {
		return errors.Join(executionregistry.ErrRegistryNotAccepting, errClose)
	}
	return executionregistry.ErrRegistryNotAccepting
}

func (r *executionResources) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	closers := slices.Clone(r.closers)
	r.closers = nil
	r.mu.Unlock()

	var result error
	for index := len(closers) - 1; index >= 0; index-- {
		result = errors.Join(result, closers[index]())
	}
	return result
}

// HomeDispatchSelection keeps a Home execution scope separate from its auth.
type HomeDispatchSelection struct {
	Auth                       *Auth
	Executor                   ProviderExecutor
	ExecutorPlugin             string
	Provider                   string
	SelectionID                string
	CanonicalSessionID         string
	ParentSessionID            string
	sessionAffinityProvider    string
	sessionAffinityCallerScope string
	sessionAffinityModel       string
	lcpAffinitySessionID       string
	lcpAccessGeneration        uint64
	lcpRouteVersion            uint64
	lcpRouteGrant              string
	lcpSkipOnResultTouch       bool
	lcpPreserveCrossAccountPin bool
	isLCPFork                  bool
	isLCPCompaction            bool
	lcpNodeKind                string
	crossAccount               bool
	modelInfo                  *registry.ModelInfo
	configurationUpdateSupport *bool
	authExecutor               ProviderExecutor

	authMu           sync.RWMutex
	scope            *executionregistry.Scope
	accountedModel   string
	requestRetry     int
	hasRequestRetry  bool
	resources        *executionResources
	attemptCancels   *attemptCancels
	once             sync.Once
	retained         atomic.Bool
	runtimeAuthBound atomic.Bool
	ended            atomic.Bool
	// releaseWaited is set once endHomeSelectionBeforeRedispatch has waited for this
	// selection's release acknowledgement, whether Home acknowledged it or the bound
	// ran out. A wait cut short by the caller's cancellation does not set it.
	releaseWaited    atomic.Bool
	preservedAttempt atomic.Pointer[attemptCancel]
}

func applyHomeSelectionSessionMetadata(base map[string]any, selection *HomeDispatchSelection) map[string]any {
	if selection == nil {
		return base
	}
	_, hasDispatchedCanonical := base[homeDispatchedCanonicalSessionIDMetadataKey]
	if selection.CanonicalSessionID == "" && selection.lcpAffinitySessionID == "" && !selection.crossAccount && !hasDispatchedCanonical {
		return base
	}
	meta := make(map[string]any, len(base)+15)
	for k, v := range base {
		meta[k] = v
	}
	if selection.CanonicalSessionID != "" {
		meta[cliproxyexecutor.CanonicalSessionIDMetadataKey] = selection.CanonicalSessionID
		meta[homeDispatchedCanonicalSessionIDMetadataKey] = selection.CanonicalSessionID
		if selection.ParentSessionID != "" && selection.ParentSessionID != selection.CanonicalSessionID {
			meta[cliproxyexecutor.ParentSessionIDMetadataKey] = selection.ParentSessionID
		} else {
			delete(meta, cliproxyexecutor.ParentSessionIDMetadataKey)
		}
	} else {
		delete(meta, homeDispatchedCanonicalSessionIDMetadataKey)
	}
	if selection.lcpAffinitySessionID != "" {
		meta[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = selection.lcpAffinitySessionID
		if selection.sessionAffinityCallerScope != "" {
			meta[cliproxyexecutor.CallerScopeMetadataKey] = selection.sessionAffinityCallerScope
		}
		if selection.sessionAffinityProvider != "" {
			meta[cliproxyexecutor.SessionAffinityProviderMetadataKey] = selection.sessionAffinityProvider
		}
		if selection.sessionAffinityModel != "" {
			meta[cliproxyexecutor.SessionAffinityModelMetadataKey] = selection.sessionAffinityModel
		}
		if selection.lcpAccessGeneration > 0 {
			meta[cliproxyexecutor.LCPAccessGenerationMetadataKey] = selection.lcpAccessGeneration
		} else {
			delete(meta, cliproxyexecutor.LCPAccessGenerationMetadataKey)
		}
		if selection.lcpRouteVersion > 0 {
			meta[homeLCPRouteVersionMetadataKey] = selection.lcpRouteVersion
		} else {
			delete(meta, homeLCPRouteVersionMetadataKey)
		}
		if selection.lcpRouteGrant != "" {
			meta[homeLCPRouteGrantMetadataKey] = selection.lcpRouteGrant
		} else {
			delete(meta, homeLCPRouteGrantMetadataKey)
		}
		if selection.lcpSkipOnResultTouch {
			meta[lcpSkipOnResultTouchMetadataKey] = true
		} else {
			delete(meta, lcpSkipOnResultTouchMetadataKey)
		}
		if selection.lcpPreserveCrossAccountPin {
			meta[homeLCPPreserveCrossAccountPinMetadataKey] = true
		} else {
			delete(meta, homeLCPPreserveCrossAccountPinMetadataKey)
		}
		if selection.isLCPFork {
			meta[cliproxyexecutor.IsForkMetadataKey] = true
		} else {
			delete(meta, cliproxyexecutor.IsForkMetadataKey)
		}
		if selection.isLCPCompaction {
			meta[cliproxyexecutor.IsCompactionMetadataKey] = true
		} else {
			delete(meta, cliproxyexecutor.IsCompactionMetadataKey)
		}
		if selection.lcpNodeKind != "" {
			meta[cliproxyexecutor.NodeKindMetadataKey] = selection.lcpNodeKind
		} else {
			delete(meta, cliproxyexecutor.NodeKindMetadataKey)
		}
	}
	if selection.crossAccount {
		meta[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
	}
	return meta
}

func newHomeDispatchSelection(auth *Auth, executor ProviderExecutor, provider string, scope *executionregistry.Scope) (*HomeDispatchSelection, error) {
	if scope == nil {
		return nil, fmt.Errorf("Home dispatch selection has no execution scope")
	}

	resources := &executionResources{}
	attemptCancels := &attemptCancels{}
	selection := &HomeDispatchSelection{
		Auth:           auth,
		Executor:       executor,
		Provider:       strings.TrimSpace(provider),
		scope:          scope,
		resources:      resources,
		attemptCancels: attemptCancels,
	}
	if errBind := resources.Add(func() error { return attemptCancels.close(selection.preservedAttempt.Load()) }); errBind != nil {
		_ = attemptCancels.Close()
		scope.End("attempt_cancel_bind_failed")
		return nil, errBind
	}
	if errBind := scope.Bind(resources.Close); errBind != nil {
		_ = resources.Close()
		scope.End("resource_controller_bind_failed")
		return nil, errBind
	}
	return selection, nil
}

// Bind adds a resource to be closed when this selection ends or drains.
func (s *HomeDispatchSelection) Bind(closeFn func() error) error {
	if s == nil || s.resources == nil {
		if closeFn != nil {
			_ = closeFn()
		}
		return fmt.Errorf("Home dispatch selection has no execution resources")
	}
	return s.resources.Add(closeFn)
}

// AttemptContext creates a selection-owned context and returns its release function.
func (s *HomeDispatchSelection) AttemptContext(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	if s == nil || s.attemptCancels == nil {
		cancelAttempt()
		return nil, func() {}, fmt.Errorf("Home dispatch selection has no attempt cancels")
	}
	attempt := &attemptCancel{cancel: cancelAttempt}
	release, errAdd := s.attemptCancels.addAttempt(attempt)
	if errAdd != nil {
		cancelAttempt()
		return nil, func() {}, errAdd
	}
	return context.WithValue(attemptCtx, homeAttemptContextKey{}, attempt), release, nil
}

// Retain transfers selection ownership from a request to an execution session.
func (s *HomeDispatchSelection) Retain() {
	if s == nil || s.ended.Load() {
		return
	}
	s.retained.Store(true)
}

// Retained reports whether an executor transferred this selection to a session.
func (s *HomeDispatchSelection) Retained() bool {
	return s != nil && s.retained.Load() && !s.ended.Load()
}

// Active reports whether the selection has not ended.
func (s *HomeDispatchSelection) Active() bool {
	return s != nil && !s.ended.Load()
}

// End closes all bound resources and releases the Home execution scope once.
func (s *HomeDispatchSelection) End(reason string) {
	_ = s.EndWithRelease(reason)
}

// EndWebsocketTurn releases a selection whose websocket was lost while the attempt of ctx
// still has to deliver the turn error: that attempt is not cancelled. Its own release
// (or the request context) ends it.
func (s *HomeDispatchSelection) EndWebsocketTurn(ctx context.Context, reason string) {
	if s == nil {
		return
	}
	if ctx != nil {
		if attempt, ok := ctx.Value(homeAttemptContextKey{}).(*attemptCancel); ok {
			s.preservedAttempt.Store(attempt)
		}
	}
	s.End(reason)
}

// EndWithRelease closes all bound resources and returns the Home release ticket.
func (s *HomeDispatchSelection) EndWithRelease(reason string) *executionregistry.ReleaseTicket {
	if s == nil {
		return nil
	}
	var ticket *executionregistry.ReleaseTicket
	s.once.Do(func() {
		s.ended.Store(true)
		if s.scope != nil {
			ticket = s.scope.EndWithRelease(strings.TrimSpace(reason))
		}
	})
	if ticket != nil || s.scope == nil {
		return ticket
	}
	return s.scope.EndWithRelease("")
}

// ReplaceAuth updates the selection after Home returns refreshed credentials.
func (s *HomeDispatchSelection) ReplaceAuth(auth *Auth) {
	if s == nil || auth == nil {
		return
	}
	updated := auth.Clone()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	preserveHomeRoutingAttributes(updated, s.Auth)
	s.Auth = updated
}

func preserveHomeRoutingAttributes(updated, previous *Auth) {
	if updated == nil || previous == nil {
		return
	}
	if updated.Attributes == nil {
		updated.Attributes = make(map[string]string)
	}
	for _, key := range []string{homeUpstreamModelAttributeKey, homeForceMappingAttributeKey, homeOriginalAliasAttributeKey} {
		if value := strings.TrimSpace(previous.Attributes[key]); value != "" {
			updated.Attributes[key] = value
		}
	}
}

// CloneAuth returns a standalone auth copy without the selection handle.
func (s *HomeDispatchSelection) CloneAuth() *Auth {
	if s == nil {
		return nil
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	if s.Auth == nil {
		return nil
	}
	return s.Auth.Clone()
}

// CloneAuthForRoute returns an auth copy adapted for a retained canonical route.
func (s *HomeDispatchSelection) CloneAuthForRoute(routeModel string) *Auth {
	auth := s.CloneAuth()
	if auth == nil || !s.Retained() {
		return auth
	}
	return cloneRetainedHomeAuthForRoute(auth, routeModel)
}

func cloneRetainedHomeAuthForRoute(auth *Auth, routeModel string) *Auth {
	if auth == nil || auth.Attributes == nil {
		return auth
	}
	upstreamModel := strings.TrimSpace(auth.Attributes[homeUpstreamModelAttributeKey])
	if upstreamModel == "" {
		return auth
	}
	upstreamBase, _ := splitRecognizedHomeReasoningSuffix(upstreamModel)
	_, routeSuffix := splitRecognizedHomeReasoningSuffix(routeModel)
	auth.Attributes[homeUpstreamModelAttributeKey] = upstreamBase + routeSuffix
	if strings.EqualFold(strings.TrimSpace(auth.Attributes[homeForceMappingAttributeKey]), "true") {
		auth.Attributes[homeOriginalAliasAttributeKey] = strings.TrimSpace(rewriteModelForAuth(routeModel, auth))
	}
	return auth
}

func splitRecognizedHomeReasoningSuffix(model string) (string, string) {
	model = strings.Trim(model, asciiWhitespace)
	if !strings.HasSuffix(model, ")") {
		return model, ""
	}
	open := strings.LastIndexByte(model, '(')
	if open < 0 || !recognizedHomeConcurrencySuffix(model[open+1:len(model)-1]) {
		return model, ""
	}
	base := strings.Trim(model[:open], asciiWhitespace)
	if base == "" {
		return model, ""
	}
	return base, model[open:]
}
