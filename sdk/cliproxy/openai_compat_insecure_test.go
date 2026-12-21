package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
)

func TestServiceConfigReloadAppliesOpenAICompatInsecureTLS(t *testing.T) {
	helps.ResetProxyTransports()
	t.Cleanup(helps.ResetProxyTransports)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	writeConfig := func(insecure bool) {
		t.Helper()
		raw := fmt.Sprintf(`config-version: 8
server:
  port: 8317
api-keys:
  openai-compatibility:
    - name: compat
      base-url: %s
      insecure: %t
      keys:
        - api-key: key
`, server.URL, insecure)
		if err := os.WriteFile(configPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(false)
	cfg, errLoad := config.LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("LoadConfig() error = %v", errLoad)
	}
	service, errBuild := NewBuilder().
		WithConfig(cfg).
		WithConfigPath(configPath).
		Build()
	if errBuild != nil {
		t.Fatalf("Build() error = %v", errBuild)
	}

	request := func(cfg *config.Config) error {
		auths, errSynth := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{
			Config:      cfg,
			Now:         time.Now(),
			IDGenerator: synthesizer.NewStableIDGenerator(),
		})
		if errSynth != nil {
			t.Fatalf("Synthesize() error = %v", errSynth)
		}
		if len(auths) != 1 {
			t.Fatalf("auth count = %d, want 1", len(auths))
		}
		client := helps.NewProxyAwareHTTPClient(context.Background(), cfg, auths[0], 0)
		resp, errGet := client.Get(server.URL)
		if errGet != nil {
			return errGet
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("close response body: %v", errClose)
			}
		}()
		_, errRead := io.Copy(io.Discard, resp.Body)
		return errRead
	}

	if err := request(service.currentConfig()); err == nil {
		t.Fatal("insecure=false unexpectedly accepted self-signed certificate")
	}

	writeConfig(true)
	nextCfg, errLoad := config.LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("reload LoadConfig() error = %v", errLoad)
	}
	commit := service.commitConfigUpdate(nextCfg)
	if commit.cfg == nil {
		t.Fatal("commitConfigUpdate rejected reloaded config")
	}
	if err := request(commit.cfg); err != nil {
		t.Fatalf("insecure=true reload failed against self-signed certificate: %v", err)
	}

	writeConfig(false)
	nextCfg, errLoad = config.LoadConfig(configPath)
	if errLoad != nil {
		t.Fatalf("reload LoadConfig() error = %v", errLoad)
	}
	commit = service.commitConfigUpdate(nextCfg)
	if commit.cfg == nil {
		t.Fatal("commitConfigUpdate rejected second reload")
	}
	if err := request(commit.cfg); err == nil {
		t.Fatal("insecure=false after reload unexpectedly accepted self-signed certificate")
	}
}
