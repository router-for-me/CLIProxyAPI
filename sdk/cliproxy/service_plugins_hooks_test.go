package cliproxy

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestSyncPluginRuntimeConfigSkipsTranslatorHooksWhenDisabled(t *testing.T) {
	t.Cleanup(func() {
		sdktranslator.SetPluginHooks(nil)
	})

	t.Run("disabled_plugins_does_not_register_hooks", func(t *testing.T) {
		sdktranslator.SetPluginHooks(nil)
		host := pluginhost.New()
		service := &Service{
			cfg:         &config.Config{},
			coreManager: coreauth.NewManager(nil, nil, nil),
			pluginHost:  host,
		}

		if ok := service.syncPluginRuntimeConfig(context.Background()); !ok {
			t.Fatal("syncPluginRuntimeConfig() = false, want true")
		}
		if sdktranslator.HasPluginHooks() {
			t.Fatal("sdktranslator.HasPluginHooks() = true when plugins are disabled, want false")
		}
	})

	t.Run("reload_disabling_plugins_clears_hooks", func(t *testing.T) {
		sdktranslator.SetPluginHooks(nil)
		host := pluginhost.New()
		enabledCfg := &config.Config{}
		enabledCfg.Plugins.Enabled = true
		enabledCfg.Plugins.Dir = t.TempDir()
		service := &Service{
			cfg:         enabledCfg,
			coreManager: coreauth.NewManager(nil, nil, nil),
			pluginHost:  host,
		}

		if ok := service.syncPluginRuntimeConfig(context.Background()); !ok {
			t.Fatal("syncPluginRuntimeConfig(enabled) = false, want true")
		}
		wantEnabledHooks := pluginhost.SupportPluginHeaderValue() == "1"
		if got := sdktranslator.HasPluginHooks(); got != wantEnabledHooks {
			t.Fatalf("sdktranslator.HasPluginHooks() while enabled = %v, want %v", got, wantEnabledHooks)
		}

		disabledCfg := &config.Config{}
		disabledCfg.Plugins.Enabled = false
		disabledCfg.Plugins.Dir = t.TempDir()
		if ok := service.syncPluginRuntimeConfigForConfig(context.Background(), disabledCfg); !ok {
			t.Fatal("syncPluginRuntimeConfigForConfig(disabled) = false, want true")
		}
		if sdktranslator.HasPluginHooks() {
			t.Fatal("sdktranslator.HasPluginHooks() = true after disabling plugins on reload, want false")
		}
	})

	t.Run("unsupported_build_does_not_register_hooks", func(t *testing.T) {
		prevSupport := supportPluginHeaderValue
		supportPluginHeaderValue = func() string { return "0" }
		t.Cleanup(func() {
			supportPluginHeaderValue = prevSupport
		})

		sdktranslator.SetPluginHooks(pluginhost.New())
		host := pluginhost.New()
		enabledCfg := &config.Config{}
		enabledCfg.Plugins.Enabled = true
		enabledCfg.Plugins.Dir = t.TempDir()
		service := &Service{
			cfg:         enabledCfg,
			coreManager: coreauth.NewManager(nil, nil, nil),
			pluginHost:  host,
		}

		if ok := service.syncPluginRuntimeConfig(context.Background()); !ok {
			t.Fatal("syncPluginRuntimeConfig() = false, want true")
		}
		if sdktranslator.HasPluginHooks() {
			t.Fatal("sdktranslator.HasPluginHooks() = true on unsupported plugin build, want false")
		}
	})

	t.Run("nil_plugin_host_clears_hooks", func(t *testing.T) {
		sdktranslator.SetPluginHooks(pluginhost.New())
		service := &Service{
			cfg:         &config.Config{},
			coreManager: coreauth.NewManager(nil, nil, nil),
			pluginHost:  nil,
		}

		if ok := service.syncPluginRuntimeConfig(context.Background()); ok {
			t.Fatal("syncPluginRuntimeConfig() = true with nil host, want false")
		}
		if sdktranslator.HasPluginHooks() {
			t.Fatal("sdktranslator.HasPluginHooks() = true after nil plugin host sync, want false")
		}
	})
}
