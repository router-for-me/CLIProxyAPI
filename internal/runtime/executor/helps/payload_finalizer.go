package helps

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// PayloadFinalizer applies user rules to a fully prepared business payload.
// Each rebuilt attempt must start from the unconfigured body, not a previous result.
type PayloadFinalizer func([]byte) []byte

var (
	payloadDocProbes        sync.Map
	builtinFinalizerCodePtr atomic.Uintptr
)

func payloadFinalizerKeyPtr(f PayloadFinalizer) uintptr {
	if f == nil {
		return 0
	}
	return reflect.ValueOf(f).Pointer()
}

type payloadDocProbe struct {
	doc             *ojson.Doc
	codexProgram    *codexProgramSource
	root            string
	overriddenPaths []string
	filteredPaths   []string
	trackRules      bool
	mutated         bool
}

// FinalizeDoc applies the finalizer to doc in place without probing custom wrappers.
func (f PayloadFinalizer) FinalizeDoc(doc *ojson.Doc) {
	_, _, _, _ = f.finalizeDocTracked(doc, false, nil)
}

func (f PayloadFinalizer) finalizeDocTracked(doc *ojson.Doc, trackRules bool, program *codexProgramSource) (string, []string, []string, bool) {
	if f == nil || doc == nil {
		return "", nil, nil, false
	}
	if ptr := payloadFinalizerKeyPtr(f); ptr != 0 && ptr == builtinFinalizerCodePtr.Load() {
		var probeBuf [1]byte
		key := &probeBuf[0]
		probe := &payloadDocProbe{doc: doc, trackRules: trackRules, codexProgram: program}
		payloadDocProbes.Store(key, probe)
		_ = f(probeBuf[:0])
		if _, remaining := payloadDocProbes.LoadAndDelete(key); !remaining {
			return probe.root, probe.overriddenPaths, probe.filteredPaths, probe.mutated
		}
	}
	updated := f(doc.Bytes())
	*doc = *ojson.NewDoc(updated)
	return "", nil, nil, true
}

// NewPayloadFinalizer snapshots matching context before built-in request mutations.
func NewPayloadFinalizer(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auths ...*cliproxyauth.Auth) PayloadFinalizer {
	var auth *cliproxyauth.Auth
	if len(auths) > 0 {
		auth = auths[0]
	}
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, nil, req, opts, auth, nil)
}

// NewPayloadFinalizerWithOriginalDoc behaves like NewPayloadFinalizer, but when
// original is empty and no full original snapshot is needed, it inspects
// originalDoc synchronously for lightweight original tools metadata without
// serializing the document.
func NewPayloadFinalizerWithOriginalDoc(cfg *config.Config, executor, model, protocol, root string, original []byte, originalDoc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auths ...*cliproxyauth.Auth) PayloadFinalizer {
	var auth *cliproxyauth.Auth
	if len(auths) > 0 {
		auth = auths[0]
	}
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, originalDoc, req, opts, auth, nil)
}

// NewPayloadFinalizerWithSourceModels includes intermediate resolved model IDs
// when a provider makes a second model selection after alias resolution.
func NewPayloadFinalizerWithSourceModels(cfg *config.Config, executor, model, protocol, root string, original []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sourceModels ...string) PayloadFinalizer {
	return newPayloadFinalizer(cfg, executor, model, protocol, root, original, nil, req, opts, nil, append([]string(nil), sourceModels...))
}

func newPayloadFinalizer(cfg *config.Config, executor, model, protocol, root string, original []byte, originalDoc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, auth *cliproxyauth.Auth, sourceModels []string) PayloadFinalizer {
	requestedModel := PayloadRequestedModel(opts, req.Model)
	requestPath := PayloadRequestPath(opts)
	headers := opts.Headers.Clone()
	hasMatchingAny, hasMatchingDefault := payloadRuleMatchSummary(cfg, model, protocol, opts.SourceFormat.String(), requestedModel, headers, sourceModels...)
	var source []byte
	var toolsState originalToolsState
	if hasMatchingDefault {
		source = append([]byte(nil), original...)
	} else if hasMatchingAny &&
		isCodexTargetExecutor(executor) &&
		ResolveCodexDisableImageGenerationMode(cfg, auth) == config.DisableImageGenerationOff {
		toolsPath := buildPayloadPath(root, "tools")
		if len(original) > 0 {
			toolsState = inspectOriginalToolsBytes(original, toolsPath)
		} else if originalDoc != nil && originalDoc.Len() > 0 {
			toolsState = inspectOriginalToolsDoc(originalDoc, toolsPath)
		}
	}
	var formatCallback func(string)
	if opts.Metadata != nil {
		formatCallback, _ = opts.Metadata[cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey].(func(string))
	}
	fn := PayloadFinalizer(func(body []byte) []byte {
		if len(body) == 0 && cap(body) == 1 {
			key := &body[:1][0]
			if v, ok := payloadDocProbes.LoadAndDelete(key); ok {
				if probe, okProbe := v.(*payloadDocProbe); okProbe && probe != nil && probe.doc != nil {
					probe.root = root
					hooks := payloadRuleHooks{codexProgram: probe.codexProgram}
					if probe.trackRules {
						hooks.onOverride = func(overriddenPath string) {
							probe.overriddenPaths = append(probe.overriddenPaths, overriddenPath)
						}
						hooks.onFilter = func(filteredPath string) {
							probe.filteredPaths = append(probe.filteredPaths, filteredPath)
						}
					}
					_, probe.mutated = applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooksAndTools(cfg, executor, model, protocol, opts.SourceFormat.String(), root, probe.doc, source, toolsState, requestedModel, requestPath, headers, auth, sourceModels, hooks)
					if formatCallback != nil {
						formatCallback(strings.Clone(strings.TrimSpace(probe.doc.Get(buildPayloadPath(root, "response_format")).String())))
					}
				}
				return nil
			}
		}
		doc := ojson.NewDoc(body)
		_, mutated := applyPayloadConfigWithTrackedPathsForExecutorAndAuthDocWithHooksAndTools(cfg, executor, model, protocol, opts.SourceFormat.String(), root, doc, source, toolsState, requestedModel, requestPath, headers, auth, sourceModels, payloadRuleHooks{})
		out := body
		if mutated {
			out = doc.Bytes()
		}
		if formatCallback != nil {
			formatCallback(strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(out, buildPayloadPath(root, "response_format")).String())))
		}
		return out
	})
	builtinFinalizerCodePtr.Store(payloadFinalizerKeyPtr(fn))
	return fn
}

type payloadFinalizerKey struct{}

type payloadFinalizerState struct {
	finalize        PayloadFinalizer
	mu              sync.RWMutex
	root            string
	overriddenPaths []string
	filteredPaths   []string
	mutated         bool
}

// WithPayloadFinalizer carries the final barrier through shared request builders.
func WithPayloadFinalizer(ctx context.Context, finalize PayloadFinalizer) context.Context {
	return context.WithValue(ctx, payloadFinalizerKey{}, &payloadFinalizerState{finalize: finalize})
}

// FinalizePayload runs immediately before serialization or transport framing.
func FinalizePayload(ctx context.Context, body []byte) []byte {
	if ctx == nil {
		return body
	}
	if state, ok := ctx.Value(payloadFinalizerKey{}).(*payloadFinalizerState); ok && state != nil && state.finalize != nil {
		return state.finalize(body)
	}
	return body
}

// FinalizePayloadDoc runs immediately before serialization or transport framing,
// mutating doc in place and recording which payload paths matched Payload.Override
// and Payload.Filter rules during this single rule-engine pass.
func FinalizePayloadDoc(ctx context.Context, doc *ojson.Doc) {
	finalizePayloadDoc(ctx, doc, nil)
}

func finalizePayloadDoc(ctx context.Context, doc *ojson.Doc, program *codexProgramSource) {
	if doc == nil || ctx == nil {
		return
	}
	if state, ok := ctx.Value(payloadFinalizerKey{}).(*payloadFinalizerState); ok && state != nil && state.finalize != nil {
		root, overriddenPaths, filteredPaths, mutated := state.finalize.finalizeDocTracked(doc, true, program)
		state.mu.Lock()
		state.root = root
		state.overriddenPaths = overriddenPaths
		state.filteredPaths = filteredPaths
		state.mutated = mutated
		state.mu.Unlock()
	}
}

// PayloadFinalizerMutated reports whether the most recent FinalizePayloadDoc call
// on ctx modified the document.
func PayloadFinalizerMutated(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	state, ok := ctx.Value(payloadFinalizerKey{}).(*payloadFinalizerState)
	if !ok || state == nil {
		return false
	}
	state.mu.RLock()
	mutated := state.mutated
	state.mu.RUnlock()
	return mutated
}

func payloadFinalizerPathsMatch(ctx context.Context, path string, selectOverride bool, includeAncestors bool) bool {
	if ctx == nil {
		return false
	}
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	state, ok := ctx.Value(payloadFinalizerKey{}).(*payloadFinalizerState)
	if !ok || state == nil {
		return false
	}
	state.mu.RLock()
	root := state.root
	paths := state.filteredPaths
	if selectOverride {
		paths = state.overriddenPaths
	}
	state.mu.RUnlock()
	target := buildPayloadPath(root, path)
	if target == "" {
		return false
	}
	for _, recorded := range paths {
		if recorded == target || (includeAncestors && strings.HasPrefix(target, recorded+".")) {
			return true
		}
	}
	return false
}

// PayloadFiltersPath reports whether a matching Payload.Filter rule evaluated
// during the most recent FinalizePayloadDoc call on ctx targeted path (or an
// ancestor container of path) under the finalizer's configured root.
func PayloadFiltersPath(ctx context.Context, path string) bool {
	return payloadFinalizerPathsMatch(ctx, path, false, true)
}

// PayloadFiltersExactPath reports whether a matching Payload.Filter rule
// evaluated during the most recent FinalizePayloadDoc call on ctx explicitly
// targeted path (without matching ancestor containers) under the finalizer's
// configured root.
func PayloadFiltersExactPath(ctx context.Context, path string) bool {
	return payloadFinalizerPathsMatch(ctx, path, false, false)
}

// PayloadOverridesPath reports whether a matching Payload.Override or
// Payload.OverrideRaw rule evaluated during the most recent FinalizePayloadDoc
// call on ctx targeted path (or an ancestor container of path) under the
// finalizer's configured root.
func PayloadOverridesPath(ctx context.Context, path string) bool {
	return payloadFinalizerPathsMatch(ctx, path, true, true)
}

// PayloadOverridesPathOrDescendant reports whether a matching Payload.Override
// or Payload.OverrideRaw rule evaluated during the most recent FinalizePayloadDoc
// call on ctx targeted path, an ancestor container of path, or a descendant
// path under path (such as an array index like "enabledCreditTypes.0").
func PayloadOverridesPathOrDescendant(ctx context.Context, path string) bool {
	if PayloadOverridesPath(ctx, path) {
		return true
	}
	root, paths := payloadOverriddenPaths(ctx)
	path = strings.TrimSpace(path)
	if path == "" || len(paths) == 0 {
		return false
	}
	target := buildPayloadPath(root, path)
	if target == "" {
		return false
	}
	prefix := target + "."
	for _, recorded := range paths {
		if strings.HasPrefix(recorded, prefix) {
			return true
		}
	}
	return false
}

func payloadOverriddenPaths(ctx context.Context) (string, []string) {
	if ctx == nil {
		return "", nil
	}
	state, ok := ctx.Value(payloadFinalizerKey{}).(*payloadFinalizerState)
	if !ok || state == nil {
		return "", nil
	}
	state.mu.RLock()
	root := state.root
	paths := append([]string(nil), state.overriddenPaths...)
	state.mu.RUnlock()
	return root, paths
}
