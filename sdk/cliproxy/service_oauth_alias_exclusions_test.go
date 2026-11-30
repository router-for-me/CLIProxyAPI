package cliproxy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type oauthAliasExclusionExecutor struct {
	serviceTestPluginExecutor
	provider string
	models   []string
}

func (e *oauthAliasExclusionExecutor) Identifier() string { return e.provider }

func (e *oauthAliasExclusionExecutor) Execute(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.models = append(e.models, req.Model)
	return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed","output_text":"allowed"}`)}, nil
}

func (e *oauthAliasExclusionExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.models = append(e.models, req.Model)
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"status":"completed","output_text":"allowed"}`)}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *oauthAliasExclusionExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.models = append(e.models, req.Model)
	return cliproxyexecutor.Response{Payload: []byte(`{"total_tokens":42}`)}, nil
}

func executeOAuthAliasRequest(ctx context.Context, manager *coreauth.Manager, provider, route, mode string) error {
	req := cliproxyexecutor.Request{Model: route}
	switch mode {
	case "stream":
		result, err := manager.ExecuteStream(ctx, []string{provider}, req, cliproxyexecutor.Options{Stream: true})
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	case "count":
		_, err := manager.ExecuteCount(ctx, []string{provider}, req, cliproxyexecutor.Options{})
		return err
	default:
		_, err := manager.Execute(ctx, []string{provider}, req, cliproxyexecutor.Options{})
		return err
	}
}

func TestRegisterModelsForAuth_OAuthAliasExclusions(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	for _, publisher := range []string{"native", "antigravity", "plugin"} {
		for _, aliasScope := range []string{"global", "credential"} {
			for _, exclusionScope := range []string{"global", "credential"} {
				for _, tc := range []struct {
					name           string
					rule           string
					prefix         string
					wantAlias      bool
					fork           bool
					excludesSource bool
					collision      bool
					forcePrefix    bool
				}{
					{name: "canonical alias", rule: "my-model"},
					{name: "prefixed alias", rule: "tenant/my-model"},
					{name: "wildcard alias", rule: "tenant/my-*"},
					{name: "case and whitespace", rule: " TENANT/MY-MODEL "},
					{name: "published prefix", prefix: "tenant/", rule: "tenant//my-model"},
					{name: "normalized prefix", prefix: " /TENANT/ ", rule: "tenant/my-model"},
					{name: "different prefix", rule: "other/my-model", wantAlias: true},
					{name: "canonical source", rule: "$source", excludesSource: true},
					{name: "prefixed source", rule: "tenant/$source", excludesSource: true},
					{name: "fork preserves source", rule: "tenant/my-model", fork: true},
					{name: "fork excluded source", rule: "$source", fork: true, excludesSource: true},
					{name: "excluded first source owns duplicate alias", rule: "$source", excludesSource: true, collision: true},
					{name: "forced prefix", rule: "tenant/my-model", forcePrefix: true},
				} {
					t.Run(publisher+"/aliases="+aliasScope+"/exclusions="+exclusionScope+"/"+tc.name, func(t *testing.T) {
						provider, sourceID, allowedID := "meta", "muse-spark-1.3", "muse-spark-1.1"
						if publisher == "antigravity" {
							provider = "antigravity"
							models := registry.GetAntigravityModels()
							if len(models) < 2 {
								t.Fatal("need two Antigravity source models")
							}
							sourceID, allowedID = models[0].ID, models[1].ID
						} else if publisher == "plugin" {
							provider, sourceID, allowedID = "alias-exclusion-fixture", "model-a", "model-b"
						}
						prefix := tc.prefix
						if prefix == "" {
							prefix = "tenant"
						}
						aliases := []config.OAuthModelAlias{
							{Name: sourceID, Alias: "my-model", Fork: tc.fork},
							{Name: allowedID, Alias: "allowed-model"},
						}
						if tc.collision {
							aliases = append(aliases, config.OAuthModelAlias{Name: allowedID, Alias: "my-model"})
						}
						cfg := &config.Config{}
						cfg.ForceModelPrefix = tc.forcePrefix
						auth := &coreauth.Auth{
							ID:         t.Name(),
							Provider:   provider,
							Prefix:     prefix,
							Status:     coreauth.StatusActive,
							Attributes: map[string]string{"auth_kind": "oauth"},
							Metadata: map[string]any{
								"access_token":  "token-" + t.Name(),
								"refresh_token": "grant-" + t.Name(),
								"project_id":    "project-alias-exclusion",
							},
						}
						if aliasScope == "global" {
							cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{provider: aliases}
							cfg.SanitizeOAuthModelAlias()
						} else {
							raw, err := json.Marshal(aliases)
							if err != nil {
								t.Fatal(err)
							}
							auth.Attributes["model_aliases"] = string(raw)
						}
						manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
						manager.SetConfig(cfg)
						manager.SetOAuthModelAlias(cfg.OAuthModelAlias)
						manager.SetRetryConfig(0, 0, 1)
						executor := &oauthAliasExclusionExecutor{provider: provider}
						manager.RegisterExecutor(executor)
						var err error
						auth, err = manager.Register(t.Context(), auth)
						if err != nil {
							t.Fatal(err)
						}
						svc := &Service{cfg: cfg, coreManager: manager}
						reg := GlobalModelRegistry()
						t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
						if publisher == "plugin" {
							host := pluginhost.New()
							svc.pluginHost = host
							modelProvider := &exclusionFenceModelProvider{provider: provider, onModels: func() pluginapi.ModelResponse {
								return pluginapi.ModelResponse{Provider: provider, Models: []pluginapi.ModelInfo{{ID: sourceID}, {ID: allowedID}}}
							}}
							pluginID := t.Name()
							host.RegisterPluginForTest(pluginID, pluginapi.Plugin{Capabilities: pluginapi.Capabilities{ModelProvider: modelProvider}})
							host.RegisterModels(t.Context(), reg)
							t.Cleanup(func() { reg.UnregisterClient("plugin:" + pluginID + ":" + provider) })
						}
						publish := func() {
							t.Helper()
							if publisher == "antigravity" {
								key := svc.antigravityCapabilityKey(auth)
								hints := antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{sourceID: {}, allowedID: {}}, revision: 1}
								antigravityCapabilityMu.Lock()
								antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{hints: hints, expiresAt: time.Now().Add(time.Hour)}
								antigravityCapabilityMu.Unlock()
							}
							svc.registerModelsForAuth(t.Context(), auth)
							svc.WaitAntigravityProbes()
						}
						assertRoute := func(id string, want bool) {
							t.Helper()
							if got := reg.ClientSupportsModel(auth.ID, id); got != want {
								t.Fatalf("route %q published=%t, want %t; catalog=%v", id, got, want, reg.GetModelsForClient(auth.ID))
							}
						}
						publishedPrefix := strings.TrimSpace(prefix) + "/"
						publish()
						assertRoute("my-model", !tc.forcePrefix)
						assertRoute(publishedPrefix+"my-model", true)
						assertRoute(publishedPrefix+"allowed-model", true)
						rule := strings.ReplaceAll(tc.rule, "$source", sourceID)
						if exclusionScope == "global" {
							cfg.OAuthExcludedModels = map[string][]string{provider: {rule}}
						} else {
							updated := auth.Clone()
							updated.Attributes["excluded_models"] = rule
							auth, err = manager.Update(t.Context(), updated)
							if err != nil {
								t.Fatal(err)
							}
						}
						manager.SetConfig(cfg)
						publish()
						assertRoute("my-model", tc.wantAlias && !tc.forcePrefix)
						assertRoute(publishedPrefix+"my-model", tc.wantAlias)
						assertRoute("allowed-model", !tc.forcePrefix)
						assertRoute(publishedPrefix+"allowed-model", true)
						assertRoute(sourceID, tc.fork && !tc.excludesSource && !tc.forcePrefix)
						assertRoute(publishedPrefix+sourceID, tc.fork && !tc.excludesSource)
						wantSource := sourceID
						for _, model := range reg.GetModelsForClient(auth.ID) {
							if model.ID == publishedPrefix+"my-model" && model.OAuthAliasSource != wantSource {
								t.Fatalf("shared alias uses source %q, want %q", model.OAuthAliasSource, wantSource)
							}
						}
						// Another account can still advertise this route globally.
						// Its availability must not bypass this credential's exclusions.
						witness := t.Name() + "/other-account"
						reg.RegisterClient(witness, provider, []*ModelInfo{{ID: "my-model"}, {ID: publishedPrefix + "my-model"}})
						t.Cleanup(func() { reg.UnregisterClient(witness) })
						routes := []string{publishedPrefix + "my-model"}
						if !tc.forcePrefix {
							routes = append(routes, "my-model")
						}
						for _, mode := range []string{"generate", "stream", "count"} {
							for _, route := range routes {
								before := len(executor.models)
								err := executeOAuthAliasRequest(t.Context(), manager, provider, route, mode)
								if !tc.wantAlias {
									if err == nil || len(executor.models) != before {
										t.Fatalf("%s excluded route %q reached executor: err=%v, models=%v", mode, route, err, executor.models)
									}
								} else if err != nil || len(executor.models) != before+1 || executor.models[before] != wantSource {
									t.Fatalf("%s allowed route %q failed: err=%v, models=%v, want source=%s", mode, route, err, executor.models, wantSource)
								}
							}
							before := len(executor.models)
							if err := executeOAuthAliasRequest(t.Context(), manager, provider, publishedPrefix+"allowed-model", mode); err != nil || len(executor.models) != before+1 || executor.models[before] != allowedID {
								t.Fatalf("%s unrelated allowed alias failed: err=%v, models=%v", mode, err, executor.models)
							}
						}
					})
				}
			}
		}
	}
}
