package pluginhost

import (
	"context"
	"fmt"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalpluginhost "github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

// ModelInfo describes a plugin-provided model using public plugin SDK types.
type ModelInfo = pluginapi.ModelInfo

// ThinkingSupport describes plugin-provided thinking controls.
type ThinkingSupport = pluginapi.ThinkingSupport

// OAuthModelAlias defines a model ID alias for OAuth/file-backed auth channels.
type OAuthModelAlias struct {
	Name  string
	Alias string
	Fork  bool
}

// RuntimeConfig is the public plugin host configuration used by embedders.
type RuntimeConfig struct {
	Enabled             bool
	Dir                 string
	AuthDir             string
	ProxyURL            string
	ForceModelPrefix    bool
	OAuthModelAlias     map[string][]OAuthModelAlias
	OAuthExcludedModels map[string][]string
	Configs             map[string]PluginInstanceConfig
}

// PluginInstanceConfig stores host-owned plugin settings and the original plugin YAML subtree.
type PluginInstanceConfig struct {
	Enabled  *bool
	Priority int
	Raw      yaml.Node
}

// AuthModelResult is the public result for per-auth model discovery.
type AuthModelResult struct {
	Provider string
	Models   []ModelInfo
	Auth     *coreauth.Auth
	Handled  bool
	Err      error
}

// RegisteredPluginInfo describes a plugin active in the current host snapshot.
type RegisteredPluginInfo = internalpluginhost.RegisteredPluginInfo

// RegisteredPluginMenu describes a plugin-owned resource menu entry.
type RegisteredPluginMenu = internalpluginhost.RegisteredPluginMenu

// RegisteredPluginManagementRoute describes an active plugin-owned Management API route.
type RegisteredPluginManagementRoute = internalpluginhost.RegisteredPluginManagementRoute

// AuthProviderEntry describes user-facing display metadata for one OAuth login entry.
type AuthProviderEntry = pluginapi.AuthProviderEntry

// Host wraps the internal plugin host behind a public SDK surface.
type Host struct {
	inner *internalpluginhost.Host
}

// New creates a plugin host.
func New() *Host {
	return &Host{inner: internalpluginhost.New()}
}

// ModelCatalogEntry pairs a published model with its currently available providers.
// The Info field accepts *metadata.ModelInfo from sdk/cliproxy/modelcatalog/metadata.
type ModelCatalogEntry = internalregistry.AvailableModelCatalogEntry

// ModelCatalogSource returns available models for a trimmed, lowercase provider
// or the complete catalog for "". Each entry must include its available providers.
// The host filters and orders the snapshot and never falls back on a source error.
type ModelCatalogSource = internalpluginhost.ModelCatalogSource

// SetModelCatalogSource supplies this host's read-only host.model.catalog callback.
// Passing nil restores the CPA registry. The source may be called concurrently.
func (h *Host) SetModelCatalogSource(source ModelCatalogSource) {
	if h != nil && h.inner != nil {
		h.inner.SetModelCatalogSource(source)
	}
}

// ApplyConfig applies plugin runtime configuration.
func (h *Host) ApplyConfig(ctx context.Context, cfg RuntimeConfig) {
	if h == nil || h.inner == nil {
		return
	}
	internalCfg := runtimeConfigToInternalConfig(cfg)
	h.inner.ApplyConfig(ctx, internalCfg)
}

// ShutdownAll unloads every active plugin.
func (h *Host) ShutdownAll() {
	h.ShutdownAllContext(context.Background())
}

// ShutdownAllContext detaches every active plugin and bounds waiting for active calls by ctx.
func (h *Host) ShutdownAllContext(ctx context.Context) {
	if h == nil || h.inner == nil {
		return
	}
	h.inner.ShutdownAllContext(ctx)
}

// PluginBusy reports whether a plugin is active in the host runtime or being loaded.
func (h *Host) PluginBusy(id string) bool {
	return h != nil && h.inner != nil && h.inner.PluginBusy(id)
}

// UnloadPlugin removes one plugin from the active runtime.
// The plugin image itself stays mapped for the lifetime of the process.
func (h *Host) UnloadPlugin(id string) bool {
	return h.UnloadPluginContext(context.Background(), id)
}

// UnloadPluginContext detaches one plugin and bounds waiting for active calls by ctx.
func (h *Host) UnloadPluginContext(ctx context.Context, id string) bool {
	if h == nil || h.inner == nil {
		return false
	}
	return h.inner.UnloadPluginContext(ctx, id)
}

// ParseAuth lets plugin auth providers parse a credential payload.
func (h *Host) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
	if h == nil || h.inner == nil {
		return nil, false, nil
	}
	return h.inner.ParseAuth(ctx, req)
}

// ParseAuths lets plugin auth providers expand one credential payload into multiple auth records.
func (h *Host) ParseAuths(ctx context.Context, req pluginapi.AuthParseRequest) ([]*coreauth.Auth, bool, error) {
	if h == nil || h.inner == nil {
		return nil, false, nil
	}
	return h.inner.ParseAuths(ctx, req)
}

// ParseAuthsWithDefaultAuthDir parses plugin auth records using defaultAuthDir when AuthData.ID is empty.
func (h *Host) ParseAuthsWithDefaultAuthDir(ctx context.Context, req pluginapi.AuthParseRequest, defaultAuthDir string) ([]*coreauth.Auth, bool, error) {
	if h == nil || h.inner == nil {
		return nil, false, nil
	}
	return h.inner.ParseAuthsWithDefaultAuthDir(ctx, req, defaultAuthDir)
}

// ModelsForAuth lets plugin model providers discover auth-bound models.
func (h *Host) ModelsForAuth(ctx context.Context, auth *coreauth.Auth) AuthModelResult {
	if h == nil || h.inner == nil {
		return AuthModelResult{}
	}
	result := h.inner.ModelsForAuth(ctx, auth)
	return AuthModelResult{
		Provider: result.Provider,
		Models:   registryModelsToPluginModels(result.Models),
		Auth:     result.Auth,
		Handled:  result.Handled,
		Err:      result.Err,
	}
}

// StaticExecutorModels reads a plugin's static catalog without registering request routes.
func (h *Host) StaticExecutorModels(ctx context.Context, id, version string) ([]ModelInfo, error) {
	if h == nil || h.inner == nil {
		return nil, fmt.Errorf("plugin host is unavailable")
	}
	return h.inner.StaticExecutorModels(ctx, id, version)
}

// ModelsForProvider returns static models registered for a provider by plugins.
func (h *Host) ModelsForProvider(provider string) []ModelInfo {
	if h == nil || h.inner == nil {
		return nil
	}
	return registryModelsToPluginModels(h.inner.ModelsForProvider(provider))
}

// CanRefreshAuth reports whether a live auth provider matches this credential.
func (h *Host) CanRefreshAuth(auth *coreauth.Auth) bool {
	return h != nil && h.inner != nil && h.inner.CanRefreshAuth(auth)
}

// RefreshAuth lets plugin auth providers refresh a credential.
func (h *Host) RefreshAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, bool, error) {
	if h == nil || h.inner == nil {
		return nil, false, nil
	}
	return h.inner.RefreshAuth(ctx, auth)
}

// AuthProviderIdentifiers returns the provider identifiers handled by active auth-provider plugins.
func (h *Host) AuthProviderIdentifiers() []string {
	if h == nil || h.inner == nil {
		return nil
	}
	return h.inner.AuthProviderIdentifiers()
}

// HasAuthProvider reports whether an active plugin handles provider auth for provider.
func (h *Host) HasAuthProvider(provider string) bool {
	return h != nil && h.inner != nil && h.inner.HasAuthProvider(provider)
}

// SameAuthProvider reports whether two provider keys belong to the same active auth-provider plugin.
func (h *Host) SameAuthProvider(providerA, providerB string) bool {
	return h != nil && h.inner != nil && h.inner.SameAuthProvider(providerA, providerB)
}

// StartLogin starts a provider login flow through an active auth-provider plugin.
func (h *Host) StartLogin(ctx context.Context, provider string, baseURL string, metadata ...map[string]any) (pluginapi.AuthLoginStartResponse, bool, error) {
	if h == nil || h.inner == nil {
		return pluginapi.AuthLoginStartResponse{}, false, nil
	}
	return h.inner.StartLogin(ctx, provider, baseURL, metadata...)
}

// PollLogin polls a provider login flow through an active auth-provider plugin.
func (h *Host) PollLogin(ctx context.Context, provider, state string, metadata ...map[string]any) (pluginapi.AuthLoginPollResponse, bool, error) {
	if h == nil || h.inner == nil {
		return pluginapi.AuthLoginPollResponse{}, false, nil
	}
	return h.inner.PollLogin(ctx, provider, state, metadata...)
}

// AuthDataToCoreAuth converts plugin auth data into a host auth record.
func (h *Host) AuthDataToCoreAuth(data pluginapi.AuthData, path, fileName string) *coreauth.Auth {
	if h == nil || h.inner == nil {
		return nil
	}
	return h.inner.AuthDataToCoreAuth(data, path, fileName)
}

// PickAuth lets a scheduler plugin choose an auth candidate.
func (h *Host) PickAuth(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if h == nil || h.inner == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return h.inner.PickAuth(ctx, req)
}

// HasScheduler reports whether any active plugin provides a scheduler.
func (h *Host) HasScheduler() bool {
	return h != nil && h.inner != nil && h.inner.HasScheduler()
}

// HasSessionBindingAdvisor reports whether any active plugin advises native session affinity
// new/replacement bindings without acting as a full scheduler.
func (h *Host) HasSessionBindingAdvisor() bool {
	return h != nil && h.inner != nil && h.inner.HasSessionBindingAdvisor()
}

// AdviseSessionBinding asks active session-binding advisor plugins for a preferred candidate ID
// when native session affinity creates or replaces a binding.
func (h *Host) AdviseSessionBinding(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	if h == nil || h.inner == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return h.inner.AdviseSessionBinding(ctx, req)
}

// AdviseSessionBindingWithOutcome asks active session-binding advisor plugins for a preferred
// candidate ID and optionally returns a private single-use reporter for the originating advisor
// when it opted into outcome notifications.
func (h *Host) AdviseSessionBindingWithOutcome(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(result string, selectionID string), error) {
	if h == nil || h.inner == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil, nil
	}
	return h.inner.AdviseSessionBindingWithOutcome(ctx, req)
}

// HasSessionBindingRestorer reports whether any active non-scheduler plugin opts into
// post-restart native explicit session binding restore and no full scheduler is active.
func (h *Host) HasSessionBindingRestorer() bool {
	return h != nil && h.inner != nil && h.inner.HasSessionBindingRestorer()
}

// LookupSessionBindingRestore asks active opted-in restorer plugins for a persisted
// pre-restart candidate suggestion on an eligible explicit session miss.
func (h *Host) LookupSessionBindingRestore(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool), error) {
	if h == nil || h.inner == nil {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}
	return h.inner.LookupSessionBindingRestore(ctx, req)
}

// ObserveSessionBindingCommitted notifies active opted-in restorer plugins about a
// confirmed, committed explicit session binding.
func (h *Host) ObserveSessionBindingCommitted(event pluginapi.SessionBindingRestoreEvent, stillValid func() bool) {
	if h == nil || h.inner == nil {
		return
	}
	h.inner.ObserveSessionBindingCommitted(event, stillValid)
}

// ReleaseSessionBindingRestore notifies active opted-in restorer plugins that an explicit
// session or credential release occurred so persisted hints are invalidated.
func (h *Host) ReleaseSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) {
	if h == nil || h.inner == nil {
		return
	}
	h.inner.ReleaseSessionBindingRestore(ctx, event)
}

// SchedulerWantsAcrossPriorities reports whether any active scheduler opted into receiving
// candidates across all priority tiers.
func (h *Host) SchedulerWantsAcrossPriorities() bool {
	return h != nil && h.inner != nil && h.inner.SchedulerWantsAcrossPriorities()
}

// SchedulerWantsAllPriorityCandidates reports whether PickAuth needs candidates across all
// priority tiers, including when multiple active schedulers may chain across excluded tiers.
func (h *Host) SchedulerWantsAllPriorityCandidates() bool {
	return h != nil && h.inner != nil && h.inner.SchedulerWantsAllPriorityCandidates()
}

// HasSchedulerContinuity reports whether the active scheduler supports bounded continuity evaluation.
func (h *Host) HasSchedulerContinuity() bool {
	return h != nil && h.inner != nil && h.inner.HasSchedulerContinuity()
}

// EvaluateSchedulerContinuity invokes the active scheduler plugin's Continuity callback.
func (h *Host) EvaluateSchedulerContinuity(ctx context.Context, req pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, bool, error) {
	if h == nil || h.inner == nil {
		return pluginapi.SchedulerContinuityResponse{}, false, nil
	}
	return h.inner.EvaluateSchedulerContinuity(ctx, req)
}

// RegisteredPlugins returns active plugin metadata from the current runtime snapshot.
func (h *Host) RegisteredPlugins() []RegisteredPluginInfo {
	if h == nil || h.inner == nil {
		return nil
	}
	return h.inner.RegisteredPlugins()
}

func runtimeConfigToInternalConfig(cfg RuntimeConfig) *internalconfig.Config {
	out := &internalconfig.Config{
		SDKConfig: internalconfig.SDKConfig{
			ProxyURL:         cfg.ProxyURL,
			ForceModelPrefix: cfg.ForceModelPrefix,
		},
		AuthDir:             cfg.AuthDir,
		OAuthExcludedModels: cloneStringSliceMap(cfg.OAuthExcludedModels),
		OAuthModelAlias:     oauthModelAliasToInternal(cfg.OAuthModelAlias),
		Plugins: internalconfig.PluginsConfig{
			Enabled: cfg.Enabled,
			Dir:     cfg.Dir,
			Configs: pluginConfigsToInternal(cfg.Configs),
		},
	}
	out.NormalizePluginsConfig()
	out.SanitizeOAuthModelAlias()
	return out
}

func pluginConfigsToInternal(in map[string]PluginInstanceConfig) map[string]internalconfig.PluginInstanceConfig {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]internalconfig.PluginInstanceConfig, len(in))
	for id, item := range in {
		out[id] = internalconfig.PluginInstanceConfig{
			Enabled:  item.Enabled,
			Priority: item.Priority,
			Raw:      *deepCopyYAMLNode(&item.Raw),
		}
	}
	return out
}

func oauthModelAliasToInternal(in map[string][]OAuthModelAlias) map[string][]internalconfig.OAuthModelAlias {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]internalconfig.OAuthModelAlias, len(in))
	for provider, aliases := range in {
		if len(aliases) == 0 {
			continue
		}
		items := make([]internalconfig.OAuthModelAlias, 0, len(aliases))
		for _, alias := range aliases {
			items = append(items, internalconfig.OAuthModelAlias{
				Name:  alias.Name,
				Alias: alias.Alias,
				Fork:  alias.Fork,
			})
		}
		out[provider] = items
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func registryModelsToPluginModels(models []*internalregistry.ModelInfo) []ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		out = append(out, registryModelToPluginModel(model))
	}
	return out
}

func registryModelToPluginModel(model *internalregistry.ModelInfo) ModelInfo {
	if model == nil {
		return ModelInfo{}
	}
	return ModelInfo{
		ID:                         model.ID,
		Object:                     model.Object,
		Created:                    model.Created,
		OwnedBy:                    model.OwnedBy,
		Type:                       model.Type,
		DisplayName:                model.DisplayName,
		Name:                       model.Name,
		Version:                    model.Version,
		Description:                model.Description,
		InputTokenLimit:            int64(model.InputTokenLimit),
		OutputTokenLimit:           int64(model.OutputTokenLimit),
		SupportedGenerationMethods: cloneStringSlice(model.SupportedGenerationMethods),
		ContextLength:              int64(model.ContextLength),
		MaxCompletionTokens:        int64(model.MaxCompletionTokens),
		SupportedParameters:        cloneStringSlice(model.SupportedParameters),
		SupportedInputModalities:   cloneStringSlice(model.SupportedInputModalities),
		SupportedOutputModalities:  cloneStringSlice(model.SupportedOutputModalities),
		Thinking:                   thinkingSupportToPlugin(model.Thinking),
		SupportsDecisions:          model.SupportsDecisions,
		UserDefined:                model.UserDefined,
	}
}

func thinkingSupportToPlugin(thinking *internalregistry.ThinkingSupport) *ThinkingSupport {
	if thinking == nil {
		return nil
	}
	return &ThinkingSupport{
		Min:            thinking.Min,
		Max:            thinking.Max,
		ZeroAllowed:    thinking.ZeroAllowed,
		DynamicAllowed: thinking.DynamicAllowed,
		DisableType:    thinking.DisableType,
		Levels:         cloneStringSlice(thinking.Levels),
	}
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

func cloneStringSliceMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, values := range in {
		out[key] = cloneStringSlice(values)
	}
	return out
}

func deepCopyYAMLNode(node *yaml.Node) *yaml.Node {
	if node == nil {
		return &yaml.Node{}
	}
	copyNode := *node
	if len(node.Content) > 0 {
		copyNode.Content = make([]*yaml.Node, 0, len(node.Content))
		for _, child := range node.Content {
			copyNode.Content = append(copyNode.Content, deepCopyYAMLNode(child))
		}
	}
	return &copyNode
}
