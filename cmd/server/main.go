// Package main provides the entry point for the CLI Proxy API server.
// This server acts as a proxy that provides OpenAI/Gemini/Claude compatible API interfaces
// for CLI models, allowing CLI models to be used with tools and libraries designed for standard AI APIs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	configaccess "github.com/router-for-me/CLIProxyAPI/v8/internal/access/config_access"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cmd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/githubauth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/managementasset"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/safemode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/store"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/tui"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkpluginstore "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
	log "github.com/sirupsen/logrus"
)

var (
	Version           = "dev"
	Commit            = "none"
	BuildDate         = "unknown"
	DefaultConfigPath = ""
)

// init populates build metadata without starting logger background workers.
func init() {
	buildinfo.Version = Version
	buildinfo.Commit = Commit
	buildinfo.BuildDate = BuildDate
}

func shouldEnableExampleAPIKeySafeMode(cfg *config.Config, commandMode, tuiMode, standalone, cloudConfigMissing, homeMode bool) bool {
	if cfg == nil || commandMode || homeMode || cloudConfigMissing {
		return false
	}
	if tuiMode && !standalone {
		return false
	}
	return safemode.HasExampleAPIKeys(cfg.APIKeys)
}

// main is the entry point of the application.
// It parses command-line flags, loads configuration, and starts the appropriate
// service based on the provided flags (login, codex-login, or server mode).
func main() {
	os.Exit(run())
}

func logStartupErrorf(format string, args ...any) {
	if log.StandardLogger().Out != os.Stderr {
		_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
	}
	log.Errorf(format, args...)
}

// run finishes deferred cleanup before main applies the process exit status.
func run() (exitStatus int) {
	log.SetOutput(os.Stderr)
	log.SetReportCaller(true)
	log.SetFormatter(&logging.LogFormatter{})

	if len(os.Args) > 1 && os.Args[1] == "discover" {
		discoverFlags := flag.NewFlagSet("discover", flag.ExitOnError)
		timeoutSec := discoverFlags.Int("timeout", 3, "Discovery timeout in seconds")
		jsonOut := discoverFlags.Bool("json", false, "Output in JSON format")
		serviceType := discoverFlags.String("service-type", "", "DNS-SD service type (default _ai-gateway._tcp)")
		configPathFlag := discoverFlags.String("config", DefaultConfigPath, "Configure File Path")
		var include, exclude []string
		discoverFlags.Func("include", "Comma-separated interface names to scan (overrides default physical LAN filter)", appendCSV(&include))
		discoverFlags.Func("exclude", "Comma-separated interface names to skip", appendCSV(&exclude))
		_ = discoverFlags.Parse(os.Args[2:])
		if !*jsonOut {
			fmt.Fprintf(os.Stderr, "CLIProxyAPI Version: %s, Commit: %s, BuiltAt: %s\n", buildinfo.Version, buildinfo.Commit, buildinfo.BuildDate)
		}
		cfgInclude, cfgExclude := cmd.LoadDiscoveryScanFilters(*configPathFlag)
		include, exclude = cmd.ResolveDiscoveryInterfaceFilters(include, exclude, cfgInclude, cfgExclude)
		code := cmd.DoDiscoverWithOptions(cmd.DiscoverOptions{
			Timeout:     time.Duration(*timeoutSec) * time.Second,
			JSONOutput:  *jsonOut,
			ServiceType: *serviceType,
			Include:     include,
			Exclude:     exclude,
		})
		return code
	}

	// Command-line flags to control the application's behavior.
	var codexLogin bool
	var codexDeviceLogin bool
	var claudeLogin bool
	var noBrowser bool
	var oauthCallbackPort int
	var loginProxyURL string
	var antigravityLogin bool
	var antigravityAuthMode string
	var antigravityProjectID string
	var kimiLogin bool
	var kimiAILogin bool
	var xaiLogin bool
	var copilotLogin bool
	var devinLogin bool
	var metaLogin bool
	var googleUltraLogin bool
	var discoverGateways bool
	var discoverTimeout int
	var discoverJSON bool
	var discoverServiceType string
	var discoverInclude []string
	var discoverExclude []string
	var vertexImport string
	var vertexImportPrefix string
	var siwcBind string
	var configPath string
	var checkConfig bool
	var password string
	var homeJWT string
	var homeDisableClusterDiscovery bool
	var tuiMode bool
	var standalone bool
	var managementBaseURL string
	var localModel bool

	// Register native command-line flags before pre-scanning os.Args so bool
	// detection always stays aligned with the real FlagSet definition.
	registerServerFlags(flag.CommandLine, &serverFlagPointers{
		codexLogin:                  &codexLogin,
		codexDeviceLogin:            &codexDeviceLogin,
		claudeLogin:                 &claudeLogin,
		noBrowser:                   &noBrowser,
		oauthCallbackPort:           &oauthCallbackPort,
		loginProxyURL:               &loginProxyURL,
		antigravityLogin:            &antigravityLogin,
		antigravityAuthMode:         &antigravityAuthMode,
		antigravityProjectID:        &antigravityProjectID,
		kimiLogin:                   &kimiLogin,
		kimiAILogin:                 &kimiAILogin,
		xaiLogin:                    &xaiLogin,
		copilotLogin:                &copilotLogin,
		devinLogin:                  &devinLogin,
		metaLogin:                   &metaLogin,
		googleUltraLogin:            &googleUltraLogin,
		discoverGateways:            &discoverGateways,
		discoverTimeout:             &discoverTimeout,
		discoverJSON:                &discoverJSON,
		discoverServiceType:         &discoverServiceType,
		discoverInclude:             &discoverInclude,
		discoverExclude:             &discoverExclude,
		configPath:                  &configPath,
		checkConfig:                 &checkConfig,
		vertexImport:                &vertexImport,
		vertexImportPrefix:          &vertexImportPrefix,
		siwcBind:                    &siwcBind,
		password:                    &password,
		homeJWT:                     &homeJWT,
		homeDisableClusterDiscovery: &homeDisableClusterDiscovery,
		tuiMode:                     &tuiMode,
		standalone:                  &standalone,
		managementBaseURL:           &managementBaseURL,
		localModel:                  &localModel,
	})

	// For legacy --discover-json or -check-config JSON requests, keep stdout clean.
	isJSONDiscover := argvEnablesBoolFlagWithSet(flag.CommandLine, os.Args[1:], "discover-json")
	isDiscoverMode := isJSONDiscover || argvEnablesBoolFlagWithSet(flag.CommandLine, os.Args[1:], "discover")
	isCheckConfigMode := argvEnablesBoolFlagWithSet(flag.CommandLine, os.Args[1:], "check-config")
	if !isJSONDiscover && !isCheckConfigMode {
		fmt.Printf("CLIProxyAPI Version: %s, Commit: %s, BuiltAt: %s\n", buildinfo.Version, buildinfo.Commit, buildinfo.BuildDate)
	}

	flag.CommandLine.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = fmt.Fprintf(out, "Usage of %s\n", os.Args[0])
		flag.CommandLine.VisitAll(func(f *flag.Flag) {
			if f.Name == "password" {
				return
			}
			s := fmt.Sprintf("  -%s", f.Name)
			name, unquoteUsage := flag.UnquoteUsage(f)
			if name != "" {
				s += " " + name
			}
			if len(s) <= 4 {
				s += "	"
			} else {
				s += "\n    "
			}
			if unquoteUsage != "" {
				s += unquoteUsage
			}
			if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
				s += fmt.Sprintf(" (default %s)", f.DefValue)
			}
			_, _ = fmt.Fprint(out, s+"\n")
		})
	}

	pluginHost := pluginhost.New()
	if !isDiscoverMode && !isCheckConfigMode {
		if bootstrapCfg := loadPluginBootstrapConfig(pluginBootstrapConfigPath(os.Args[1:], DefaultConfigPath)); bootstrapCfg != nil {
			pluginHost.ApplyConfig(context.Background(), bootstrapCfg)
			pluginHost.RegisterCommandLineFlags(context.Background(), flag.CommandLine)
		}
	}

	// Parse the command-line flags.
	flag.Parse()

	if checkConfig {
		return cmd.DoCheckConfig(configPath)
	}

	if discoverGateways || discoverJSON {
		cfgInclude, cfgExclude := cmd.LoadDiscoveryScanFilters(configPath)
		include, exclude := cmd.ResolveDiscoveryInterfaceFilters(discoverInclude, discoverExclude, cfgInclude, cfgExclude)
		code := cmd.DoDiscoverWithOptions(cmd.DiscoverOptions{
			Timeout:     time.Duration(discoverTimeout) * time.Second,
			JSONOutput:  discoverJSON,
			ServiceType: discoverServiceType,
			Include:     include,
			Exclude:     exclude,
		})
		return code
	}

	// Initialize Gin log pipe writers only for non-preflight execution modes.
	logging.SetupBaseLogger()
	log.SetOutput(os.Stderr)

	// Core application variables.
	var err error
	var cfg *config.Config
	var isCloudDeploy bool
	var configLoadedFromHome bool
	var homeClient *home.Client
	var homePluginSyncReport homeplugins.SyncReport
	var homePluginStatusReady bool
	var (
		usePostgresStore                 bool
		pgStoreDSN                       string
		pgStoreSchema                    string
		pgStoreLocalPath                 string
		pgStoreInst                      *store.PostgresStore
		useGitStore                      bool
		gitStoreRemoteURL                string
		gitStoreUser                     string
		gitStorePassword                 string
		gitStoreBranch                   string
		gitStoreLocalPath                string
		gitStoreInst                     *store.GitTokenStore
		gitStoreRoot                     string
		useObjectStore                   bool
		objectStoreEndpoint              string
		objectStoreAccess                string
		objectStoreSecret                string
		objectStoreBucket                string
		objectStoreLocalPath             string
		objectStoreAllowUnconditionalRaw string
		objectStoreInst                  *store.ObjectTokenStore
	)

	wd, err := os.Getwd()
	if err != nil {
		log.Errorf("failed to get working directory: %v", err)
		return 1
	}

	// Load environment variables from .env if present.
	if errLoad := godotenv.Load(filepath.Join(wd, ".env")); errLoad != nil {
		if !errors.Is(errLoad, os.ErrNotExist) {
			log.WithError(errLoad).Warn("failed to load .env file")
		}
	}

	lookupEnv := func(keys ...string) (string, bool) {
		for _, key := range keys {
			if value, ok := os.LookupEnv(key); ok {
				if trimmed := strings.TrimSpace(value); trimmed != "" {
					return trimmed, true
				}
			}
		}
		return "", false
	}
	writableBase := util.WritablePath()

	if strings.TrimSpace(homeJWT) == "" {
		if v, ok := lookupEnv("HOME_JWT", "home_jwt"); ok {
			homeJWT = v
		}
	}

	if value, ok := lookupEnv("PGSTORE_DSN", "pgstore_dsn"); ok {
		usePostgresStore = true
		pgStoreDSN = value
	}
	if usePostgresStore {
		if value, ok := lookupEnv("PGSTORE_SCHEMA", "pgstore_schema"); ok {
			pgStoreSchema = value
		}
		if value, ok := lookupEnv("PGSTORE_LOCAL_PATH", "pgstore_local_path"); ok {
			pgStoreLocalPath = value
		}
		if pgStoreLocalPath == "" {
			if writableBase != "" {
				pgStoreLocalPath = writableBase
			} else {
				pgStoreLocalPath = wd
			}
		}
		useGitStore = false
	}
	if value, ok := lookupEnv("GITSTORE_GIT_URL", "gitstore_git_url"); ok {
		useGitStore = true
		gitStoreRemoteURL = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_USERNAME", "gitstore_git_username"); ok {
		gitStoreUser = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_TOKEN", "gitstore_git_token"); ok {
		gitStorePassword = value
	}
	if value, ok := lookupEnv("GITSTORE_LOCAL_PATH", "gitstore_local_path"); ok {
		gitStoreLocalPath = value
	}
	if value, ok := lookupEnv("GITSTORE_GIT_BRANCH", "gitstore_git_branch"); ok {
		gitStoreBranch = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_ENDPOINT", "objectstore_endpoint"); ok {
		useObjectStore = true
		objectStoreEndpoint = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_ACCESS_KEY", "objectstore_access_key"); ok {
		objectStoreAccess = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_SECRET_KEY", "objectstore_secret_key"); ok {
		objectStoreSecret = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_BUCKET", "objectstore_bucket"); ok {
		objectStoreBucket = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_LOCAL_PATH", "objectstore_local_path"); ok {
		objectStoreLocalPath = value
	}
	if value, ok := lookupEnv("OBJECTSTORE_ALLOW_UNCONDITIONAL", "objectstore_allow_unconditional"); ok {
		objectStoreAllowUnconditionalRaw = value
	}

	// Check for cloud deploy mode only on first execution
	// Read env var name in uppercase: DEPLOY
	deployEnv := os.Getenv("DEPLOY")
	if deployEnv == "cloud" {
		isCloudDeploy = true
	}

	// Determine and load the configuration file.
	// Prefer the Postgres store when configured, otherwise fallback to git or local files.
	var configFilePath string
	if strings.TrimSpace(homeJWT) != "" {
		configLoadedFromHome = true
		ctxHome, cancelHome := context.WithTimeout(context.Background(), 30*time.Second)
		homeCfg, errHomeCfg := home.ConfigFromJWT(ctxHome, homeJWT)
		cancelHome()
		if errHomeCfg != nil {
			log.Errorf("invalid -home-jwt: %v", errHomeCfg)
			return 1
		}
		if homeDisableClusterDiscovery {
			homeCfg.DisableClusterDiscovery = true
		}
		homeClient = home.New(homeCfg)
		defer func() {
			if homeClient != nil {
				homeClient.Close()
			}
		}()

		ctxHomeConfig, cancelHomeConfig := context.WithTimeout(context.Background(), 30*time.Second)
		raw, errGetConfig := homeClient.GetConfig(ctxHomeConfig)
		cancelHomeConfig()
		if errGetConfig != nil {
			log.Errorf("failed to fetch config from home: %v", errGetConfig)
			return 1
		}

		parsed, errParseConfig := config.ParseConfigBytes(raw)
		if errParseConfig != nil {
			log.Errorf("failed to parse config payload from home: %v", errParseConfig)
			return 1
		}
		if parsed == nil {
			parsed = &config.Config{}
		}
		parsed.Home = homeCfg
		parsed.Port = config.NormalizeHomePort(parsed.Port)
		parsed.UsageStatisticsEnabled = true
		pluginSyncCfg := *parsed
		parsed.Plugins.StoreAuth = nil
		var errHomePlugins error
		platform := homeplugins.CurrentPlatform()
		if pluginSyncCfg.Plugins.Enabled {
			ctxHomePlugins, cancelHomePlugins := context.WithTimeout(context.Background(), 30*time.Second)
			installedVersions, errInstalledPlugins := homeplugins.InstalledVersions(&pluginSyncCfg)
			if errInstalledPlugins != nil {
				homePluginStatusReady = true
				errHomePlugins = errInstalledPlugins
				homePluginSyncReport = homeplugins.CompletedSyncReport(platform, errInstalledPlugins)
			} else {
				pluginSyncRequest := sdkpluginstore.PluginSyncRequest{
					SchemaVersion:     sdkpluginstore.PluginSyncSchemaVersion,
					GOOS:              platform.GOOS,
					GOARCH:            platform.GOARCH,
					InstalledVersions: installedVersions,
				}
				pluginSyncResponse, errFetchPlugins := homeClient.GetPluginSync(ctxHomePlugins, pluginSyncRequest)
				errHomePlugins = errFetchPlugins
				switch {
				case errHomePlugins == nil:
					homePluginStatusReady = true
					homePluginSyncReport, errHomePlugins = homeplugins.SyncResolvedWithReport(ctxHomePlugins, &pluginSyncCfg, pluginSyncResponse.Items, pluginSyncResponse.ExpiresAt, pluginSyncRequest.InstalledVersions, pluginHost)
				case errors.Is(errHomePlugins, home.ErrPluginSyncUnsupported):
					homePluginStatusReady = true
					homePluginSyncReport, errHomePlugins = homeplugins.SyncWithReport(ctxHomePlugins, &pluginSyncCfg, pluginHost)
				default:
					homePluginStatusReady = true
					homePluginSyncReport = homeplugins.CompletedSyncReport(platform, errHomePlugins)
				}
				pluginSyncRequest.Clear()
				pluginSyncResponse.Clear()
			}
			cancelHomePlugins()
		} else {
			homePluginStatusReady = true
			homePluginSyncReport = homeplugins.CompletedSyncReport(platform, nil)
		}
		if errHomePlugins != nil {
			log.Errorf("failed to sync plugins from home: %v", errHomePlugins)
		}
		if homePluginStatusReady {
			errReportPlugins := home.ReportPluginStatus(context.Background(), homeClient, homeCfg.NodeID, homePluginSyncReport)
			if errReportPlugins != nil {
				log.Warnf("failed to report home plugin sync status: %v", errReportPlugins)
			}
		}
		if errHomePlugins != nil {
			return 1
		}
		cfg = parsed

		// Keep a non-empty config path for downstream components (log paths, management assets, etc),
		// but do not require the file to exist when loading config from home.
		if strings.TrimSpace(configPath) != "" {
			configFilePath = configPath
		} else {
			configFilePath = filepath.Join(wd, "config.yaml")
		}

		// Local stores are intentionally disabled when config is loaded from home.
		usePostgresStore = false
		useObjectStore = false
		useGitStore = false
	} else if usePostgresStore {
		if pgStoreLocalPath == "" {
			pgStoreLocalPath = wd
		}
		pgStoreLocalPath = filepath.Join(pgStoreLocalPath, "pgstore")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		pgStoreInst, err = store.NewPostgresStore(ctx, store.PostgresStoreConfig{
			DSN:            pgStoreDSN,
			Schema:         pgStoreSchema,
			SpoolDir:       pgStoreLocalPath,
			OptionalConfig: isCloudDeploy,
		})
		cancel()
		if err != nil {
			log.Errorf("failed to initialize postgres token store: %v", err)
			return 1
		}
		examplePath := filepath.Join(wd, "config.example.yaml")
		configFilePath = pgStoreInst.ConfigPath()
		cfg, err = pgStoreInst.BootstrapConfig(context.Background(), examplePath)
		if err != nil {
			log.Errorf("failed to bootstrap postgres-backed config: %v", err)
			return 1
		}
		cfg.AuthDir = pgStoreInst.AuthDir()
		log.Infof("postgres-backed token store enabled, workspace path: %s", pgStoreInst.WorkDir())
	} else if useObjectStore {
		if objectStoreLocalPath == "" {
			if writableBase != "" {
				objectStoreLocalPath = writableBase
			} else {
				objectStoreLocalPath = wd
			}
		}
		objectStoreRoot := filepath.Join(objectStoreLocalPath, "objectstore")
		resolvedEndpoint := strings.TrimSpace(objectStoreEndpoint)
		useSSL := true
		if strings.Contains(resolvedEndpoint, "://") {
			parsed, errParse := url.Parse(resolvedEndpoint)
			if errParse != nil {
				log.Errorf("failed to parse object store endpoint %q: %v", objectStoreEndpoint, errParse)
				return 1
			}
			switch strings.ToLower(parsed.Scheme) {
			case "http":
				useSSL = false
			case "https":
				useSSL = true
			default:
				log.Errorf("unsupported object store scheme %q (only http and https are allowed)", parsed.Scheme)
				return 1
			}
			if parsed.Host == "" {
				log.Errorf("object store endpoint %q is missing host information", objectStoreEndpoint)
				return 1
			}
			resolvedEndpoint = parsed.Host
			if parsed.Path != "" && parsed.Path != "/" {
				resolvedEndpoint = strings.TrimSuffix(parsed.Host+parsed.Path, "/")
			}
		}
		resolvedEndpoint = strings.TrimRight(resolvedEndpoint, "/")
		objectStoreAllowUnconditional, errAllowUnconditional := parseObjectStoreAllowUnconditional(objectStoreAllowUnconditionalRaw)
		if errAllowUnconditional != nil {
			log.Errorf("invalid OBJECTSTORE_ALLOW_UNCONDITIONAL value %q: %v", objectStoreAllowUnconditionalRaw, errAllowUnconditional)
			return 1
		}
		objCfg := store.ObjectStoreConfig{
			Endpoint:           resolvedEndpoint,
			Bucket:             objectStoreBucket,
			AccessKey:          objectStoreAccess,
			SecretKey:          objectStoreSecret,
			LocalRoot:          objectStoreRoot,
			UseSSL:             useSSL,
			PathStyle:          true,
			OptionalConfig:     isCloudDeploy,
			AllowUnconditional: objectStoreAllowUnconditional,
		}
		if objectStoreAllowUnconditional {
			log.Warnf("object-backed token store unconditional mode enabled (OBJECTSTORE_ALLOW_UNCONDITIONAL=true); use only for single-instance deployments with no overlapping writers during rollouts and keep OBJECTSTORE_LOCAL_PATH on persistent storage across Pod/container replacements")
		}
		objectStoreInst, err = store.NewObjectTokenStore(objCfg)
		if err != nil {
			log.Errorf("failed to initialize object token store: %v", err)
			return 1
		}
		examplePath := filepath.Join(wd, "config.example.yaml")
		configFilePath = objectStoreInst.ConfigPath()
		cfg, err = objectStoreInst.BootstrapConfig(context.Background(), examplePath)
		if err != nil {
			log.Errorf("failed to bootstrap object-backed config: %v", err)
			return 1
		}
		cfg.AuthDir = objectStoreInst.AuthDir()
		log.Infof("object-backed token store enabled, bucket: %s", objectStoreBucket)
	} else if useGitStore {
		if gitStoreLocalPath == "" {
			if writableBase != "" {
				gitStoreLocalPath = writableBase
			} else {
				gitStoreLocalPath = wd
			}
		}
		gitStoreRoot = filepath.Join(gitStoreLocalPath, "gitstore")
		authDir := filepath.Join(gitStoreRoot, "auths")
		gitStoreInst = store.NewGitTokenStore(gitStoreRemoteURL, gitStoreUser, gitStorePassword, gitStoreBranch)
		gitStoreInst.SetBaseDir(authDir)
		gitStoreInst.SetOptionalConfig(isCloudDeploy)
		examplePath := filepath.Join(wd, "config.example.yaml")
		cfg, err = gitStoreInst.BootstrapConfig(context.Background(), examplePath)
		if err != nil {
			log.Errorf("failed to bootstrap git-backed config: %v", err)
			return 1
		}
		configFilePath = gitStoreInst.ConfigPath()
		cfg.AuthDir = gitStoreInst.AuthDir()
		log.Infof("git-backed token store enabled, repository path: %s", gitStoreRoot)
	} else if configPath != "" {
		configFilePath = configPath
		cfg, err = config.LoadConfigOptional(configPath, isCloudDeploy)
	} else {
		wd, err = os.Getwd()
		if err != nil {
			log.Errorf("failed to get working directory: %v", err)
			return 1
		}
		configFilePath = filepath.Join(wd, "config.yaml")
		cfg, err = config.LoadConfigOptional(configFilePath, isCloudDeploy)
	}
	if err != nil {
		log.Errorf("failed to load config: %v", err)
		return 1
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	var configFileExists bool
	if isCloudDeploy {
		configFileExists = cfg.Port != 0 && (configLoadedFromHome || cfg.SourceHash != "")
		if configFileExists {
			log.Info("Cloud deploy mode: Configuration detected; starting service")
		} else {
			log.Info("Cloud deploy mode: Standing by for valid configuration")
		}
	}
	redisqueue.SetUsageStatisticsEnabled(cfg.UsageStatisticsEnabled)
	redisqueue.SetRetentionSeconds(cfg.RedisUsageQueueRetentionSeconds)
	coreauth.SetQuotaCooldownDisabled(cfg.DisableCooling)
	coreauth.SetTransientErrorCooldownSeconds(cfg.TransientErrorCooldownSeconds)

	if err = logging.ConfigureLogOutput(cfg); err != nil {
		log.Errorf("failed to configure log output: %v", err)
		return 1
	}

	log.Infof("CLIProxyAPI Version: %s, Commit: %s, BuiltAt: %s", buildinfo.Version, buildinfo.Commit, buildinfo.BuildDate)

	// Set the log level based on the configuration.
	util.SetLogLevel(cfg)

	if resolvedAuthDir, errResolveAuthDir := util.ResolveAuthDir(cfg.AuthDir); errResolveAuthDir != nil {
		logStartupErrorf("failed to resolve auth directory: %v", errResolveAuthDir)
		return 1
	} else {
		cfg.AuthDir = resolvedAuthDir
	}
	githubauth.SetToken(cfg.GitHubToken)
	managementasset.SetCurrentConfig(cfg)

	// Create login options to be used in authentication flows.
	options := &cmd.LoginOptions{
		NoBrowser:            noBrowser,
		CallbackPort:         oauthCallbackPort,
		ProxyURL:             loginProxyURL,
		AntigravityAuthMode:  antigravityAuthMode,
		AntigravityProjectID: antigravityProjectID,
	}

	commandMode := vertexImport != "" || siwcBind != "" || antigravityLogin || codexLogin || codexDeviceLogin || claudeLogin || kimiLogin || kimiAILogin || xaiLogin || copilotLogin || devinLogin || metaLogin || googleUltraLogin
	cloudConfigMissing := isCloudDeploy && !configFileExists
	homeMode := configLoadedFromHome || (cfg != nil && cfg.Home.Enabled)
	exampleAPIKeySafeMode := shouldEnableExampleAPIKeySafeMode(cfg, commandMode, tuiMode, standalone, cloudConfigMissing, homeMode)
	serverOptions := []api.ServerOption(nil)
	if exampleAPIKeySafeMode {
		matches := safemode.ExampleAPIKeys(cfg.APIKeys)
		log.WithField("api_keys", strings.Join(matches, ",")).Error("unsafe example API key configured; proxy API endpoints disabled until api-keys is updated")
		serverOptions = append(serverOptions, api.WithExampleAPIKeySafeMode())
	}

	// Register the shared token store once so all components use the same persistence backend.
	if usePostgresStore {
		sdkAuth.RegisterTokenStore(pgStoreInst)
	} else if useObjectStore {
		sdkAuth.RegisterTokenStore(objectStoreInst)
	} else if useGitStore {
		sdkAuth.RegisterTokenStore(gitStoreInst)
	} else {
		sdkAuth.RegisterTokenStore(sdkAuth.NewFileTokenStore())
	}

	// Register built-in access providers before constructing services.
	configaccess.Register(&cfg.SDKConfig)
	pluginHost.ApplyConfig(context.Background(), cfg)
	if configLoadedFromHome && homePluginStatusReady {
		errHomePluginLoad := homeplugins.MarkLoadResults(&homePluginSyncReport, pluginHost)
		errReportPlugins := home.ReportPluginStatus(context.Background(), homeClient, cfg.Home.NodeID, homePluginSyncReport)
		if errHomePluginLoad != nil {
			logStartupErrorf("failed to load home plugins: %v", errHomePluginLoad)
		}
		if errReportPlugins != nil {
			log.Warnf("failed to report home plugin load status: %v", errReportPlugins)
		}
		if errHomePluginLoad != nil {
			return 1
		}
	}
	if homeClient != nil {
		// The bootstrap client is not owned by the runtime service. Close it after
		// the final startup report so it cannot retain an idle RESP connection.
		homeClient.Close()
		homeClient = nil
	}
	if pluginHost.HasTriggeredCommandLineFlags() {
		if exitCode, handled := pluginHost.ExecuteCommandLine(context.Background(), os.Args[0], os.Args[1:], configFilePath, flag.CommandLine); handled {
			return exitCode
		}
	}

	// Handle different command modes based on the provided flags.

	if vertexImport != "" {
		// Handle Vertex service account import
		cmd.DoVertexImport(cfg, vertexImport, vertexImportPrefix)
	} else if siwcBind != "" {
		// Handle Sign in with ChatGPT (SIWC) credential binding
		cmd.DoSIWCBind(cfg, siwcBind, options)
	} else if antigravityLogin {
		// Handle Antigravity login
		cmd.DoAntigravityLogin(cfg, options)
	} else if codexLogin {
		// Handle Codex login
		cmd.DoCodexLogin(cfg, options)
	} else if codexDeviceLogin {
		// Handle Codex device-code login
		cmd.DoCodexDeviceLogin(cfg, options)
	} else if claudeLogin {
		// Handle Claude login
		cmd.DoClaudeLogin(cfg, options)
	} else if kimiLogin {
		cmd.DoKimiLogin(cfg, options)
	} else if kimiAILogin {
		cmd.DoKimiAILogin(cfg, options)
	} else if xaiLogin {
		cmd.DoXAILogin(cfg, options)
	} else if copilotLogin {
		cmd.DoCopilotLogin(cfg, options)
	} else if devinLogin {
		cmd.DoDevinLogin(cfg, options)
	} else if metaLogin {
		cmd.DoMetaLogin(cfg, options)
	} else if googleUltraLogin {
		cmd.DoGoogleUltraLogin(cfg, options)
	} else {
		// In cloud deploy mode without config file, just wait for shutdown signals
		if isCloudDeploy && !configFileExists {
			// No config file available, just wait for shutdown
			cmd.WaitForCloudDeploy()
			return 0
		}
		if localModel && (!tuiMode || standalone) {
			log.Info("Local model mode: using embedded catalogs unless an explicit catalog source is configured")
		}
		if tuiMode {
			if standalone {
				// Standalone mode: start an embedded local server and connect TUI client to it.
				managementasset.StartAutoUpdater(context.Background(), configFilePath)
				registry.SetLocalModelCatalogs(localModel)
				hook := tui.NewLogHook(2000)
				hook.SetFormatter(&logging.LogFormatter{})
				log.AddHook(hook)

				origStdout := os.Stdout
				origStderr := os.Stderr
				origLogOutput := log.StandardLogger().Out
				log.SetOutput(io.Discard)

				devNull, errOpenDevNull := os.Open(os.DevNull)
				if errOpenDevNull == nil {
					os.Stdout = devNull
					os.Stderr = devNull
				}

				restoreIO := func() {
					os.Stdout = origStdout
					os.Stderr = origStderr
					log.SetOutput(origLogOutput)
					if devNull != nil {
						_ = devNull.Close()
					}
				}

				localMgmtPassword := fmt.Sprintf("tui-%d-%d", os.Getpid(), time.Now().UnixNano())
				if password == "" {
					password = localMgmtPassword
				}

				cancel, done := cmd.StartServiceBackgroundWithPluginHost(cfg, configFilePath, password, pluginHost, serverOptions...)

				client := tui.NewClient(cfg.Port, password)
				ready := false
				backoff := 100 * time.Millisecond
				for i := 0; i < 30; i++ {
					select {
					case <-done:
						i = 30
					default:
					}
					if i >= 30 {
						break
					}
					if _, errGetConfig := client.GetConfig(); errGetConfig == nil {
						ready = true
						break
					}
					select {
					case <-done:
						i = 30
					case <-time.After(backoff):
					}
					if backoff < time.Second {
						backoff = time.Duration(float64(backoff) * 1.5)
					}
				}

				if !ready {
					restoreIO()
					cancel()
					<-done
					fmt.Fprintf(os.Stderr, "TUI error: embedded server is not ready\n")
					return 1
				}

				var errTUI error
				if errRun := tui.Run(cfg.Port, password, hook, origStdout); errRun != nil {
					restoreIO()
					fmt.Fprintf(os.Stderr, "TUI error: %v\n", errRun)
					errTUI = errRun
				} else {
					restoreIO()
				}

				cancel()
				<-done
				if errTUI != nil {
					return 1
				}
			} else {
				// Default TUI mode: pure management client.
				// The proxy server must already be running (locally or remotely).
				baseURL := resolveManagementBaseURL(managementBaseURL, cfg)
				if errRun := tui.RunWithBaseURL(baseURL, password, nil, os.Stdout); errRun != nil {
					fmt.Fprintf(os.Stderr, "TUI error: %v\n", errRun)
					return 1
				}
			}
		} else {
			// Start the main proxy service
			managementasset.StartAutoUpdater(context.Background(), configFilePath)
			registry.SetLocalModelCatalogs(localModel)
			if errStart := cmd.StartServiceWithPluginHost(cfg, configFilePath, password, pluginHost, serverOptions...); errStart != nil {
				if log.StandardLogger().Out != os.Stderr {
					_, _ = fmt.Fprintf(os.Stderr, "proxy service error: %v\n", errStart)
				}
				return 1
			}
		}
	}
	return 0
}

// resolveManagementBaseURL determines the management API base URL for TUI client mode.
// Priority: command-line flag > config file remote-management.base-url > default localhost.
func resolveManagementBaseURL(flagURL string, cfg *config.Config) string {
	baseURL := strings.TrimSpace(flagURL)
	if baseURL != "" {
		return baseURL
	}
	if cfg != nil {
		baseURL = strings.TrimSpace(cfg.RemoteManagement.BaseURL)
		if baseURL != "" {
			return baseURL
		}
	}
	port := 8317
	if cfg != nil && cfg.Port > 0 {
		port = cfg.Port
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func pluginBootstrapConfigPath(args []string, defaultPath string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return defaultPluginBootstrapConfigPath(defaultPath)
		case arg == "-config" || arg == "--config":
			if i+1 < len(args) {
				return args[i+1]
			}
			return defaultPluginBootstrapConfigPath(defaultPath)
		case strings.HasPrefix(arg, "-config="):
			return strings.TrimPrefix(arg, "-config=")
		case strings.HasPrefix(arg, "--config="):
			return strings.TrimPrefix(arg, "--config=")
		}
	}
	return defaultPluginBootstrapConfigPath(defaultPath)
}

func defaultPluginBootstrapConfigPath(defaultPath string) string {
	if strings.TrimSpace(defaultPath) != "" {
		return defaultPath
	}
	wd, errGetwd := os.Getwd()
	if errGetwd != nil {
		return "config.yaml"
	}
	return filepath.Join(wd, "config.yaml")
}

func loadPluginBootstrapConfig(path string) *config.Config {
	raw, errReadFile := config.ReadConfigFile(path)
	if errReadFile != nil {
		if !errors.Is(errReadFile, os.ErrNotExist) {
			log.Warnf("failed to read plugin bootstrap config: %v", errReadFile)
		}
		cfg := &config.Config{}
		cfg.NormalizePluginsConfig()
		return cfg
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		cfg := &config.Config{}
		cfg.NormalizePluginsConfig()
		return cfg
	}
	cfg, errParseConfig := config.ParseConfigBytes(raw)
	if errParseConfig != nil {
		log.Warnf("failed to parse plugin bootstrap config: %v", errParseConfig)
		cfg = &config.Config{}
		cfg.NormalizePluginsConfig()
		return cfg
	}
	return cfg
}

func appendCSV(dst *[]string) func(string) error {
	return func(raw string) error {
		*dst = append(*dst, cmd.ParseInterfaceList(raw)...)
		return nil
	}
}

type serverFlagPointers struct {
	codexLogin                  *bool
	codexDeviceLogin            *bool
	claudeLogin                 *bool
	noBrowser                   *bool
	oauthCallbackPort           *int
	loginProxyURL               *string
	antigravityLogin            *bool
	antigravityAuthMode         *string
	antigravityProjectID        *string
	kimiLogin                   *bool
	kimiAILogin                 *bool
	xaiLogin                    *bool
	copilotLogin                *bool
	devinLogin                  *bool
	metaLogin                   *bool
	googleUltraLogin            *bool
	discoverGateways            *bool
	discoverTimeout             *int
	discoverJSON                *bool
	discoverServiceType         *string
	discoverInclude             *[]string
	discoverExclude             *[]string
	configPath                  *string
	checkConfig                 *bool
	vertexImport                *string
	vertexImportPrefix          *string
	siwcBind                    *string
	password                    *string
	homeJWT                     *string
	homeDisableClusterDiscovery *bool
	tuiMode                     *bool
	standalone                  *bool
	managementBaseURL           *string
	localModel                  *bool
}

func newDiscardServerFlagPointers() *serverFlagPointers {
	return &serverFlagPointers{
		codexLogin:                  new(bool),
		codexDeviceLogin:            new(bool),
		claudeLogin:                 new(bool),
		noBrowser:                   new(bool),
		oauthCallbackPort:           new(int),
		loginProxyURL:               new(string),
		antigravityLogin:            new(bool),
		antigravityAuthMode:         new(string),
		antigravityProjectID:        new(string),
		kimiLogin:                   new(bool),
		kimiAILogin:                 new(bool),
		xaiLogin:                    new(bool),
		copilotLogin:                new(bool),
		devinLogin:                  new(bool),
		metaLogin:                   new(bool),
		googleUltraLogin:            new(bool),
		discoverGateways:            new(bool),
		discoverTimeout:             new(int),
		discoverJSON:                new(bool),
		discoverServiceType:         new(string),
		discoverInclude:             new([]string),
		discoverExclude:             new([]string),
		configPath:                  new(string),
		checkConfig:                 new(bool),
		vertexImport:                new(string),
		vertexImportPrefix:          new(string),
		siwcBind:                    new(string),
		password:                    new(string),
		homeJWT:                     new(string),
		homeDisableClusterDiscovery: new(bool),
		tuiMode:                     new(bool),
		standalone:                  new(bool),
		managementBaseURL:           new(string),
		localModel:                  new(bool),
	}
}

func registerServerFlags(fs *flag.FlagSet, opts *serverFlagPointers) {
	fs.BoolVar(opts.codexLogin, "codex-login", false, "Login to Codex using OAuth")
	fs.BoolVar(opts.codexDeviceLogin, "codex-device-login", false, "Login to Codex using device code flow")
	fs.BoolVar(opts.claudeLogin, "claude-login", false, "Login to Claude using OAuth")
	fs.BoolVar(opts.noBrowser, "no-browser", false, "Don't open browser automatically for OAuth")
	fs.IntVar(opts.oauthCallbackPort, "oauth-callback-port", 0, "Override OAuth callback port (defaults to provider-specific port)")
	fs.StringVar(opts.loginProxyURL, "login-proxy", "", "Proxy URL used for the OAuth login flow and saved as the new credential's proxy_url (http, https, socks5, socks5h)")
	fs.BoolVar(opts.antigravityLogin, "antigravity-login", false, "Login to Antigravity using OAuth")
	fs.StringVar(opts.antigravityAuthMode, "antigravity-auth-mode", "", "Account type for -antigravity-login: personal_consumer or business_licensed_enterprise (default keeps the consumer flow)")
	fs.StringVar(opts.antigravityProjectID, "antigravity-project-id", "", "Google Cloud project that holds the enterprise licence (required with -antigravity-auth-mode business_licensed_enterprise)")
	fs.BoolVar(opts.kimiLogin, "kimi-login", false, "Login to Kimi (.com) using OAuth")
	fs.BoolVar(opts.kimiAILogin, "kimi-ai-login", false, "Login to Kimi.ai using OAuth")
	fs.BoolVar(opts.xaiLogin, "xai-login", false, "Login to xAI using OAuth")
	fs.BoolVar(opts.copilotLogin, "copilot-login", false, "Login to Copilot using device OAuth")
	fs.BoolVar(opts.devinLogin, "devin-login", false, "Login to Devin using OAuth")
	fs.BoolVar(opts.metaLogin, "meta-login", false, "Login to Meta using OAuth")
	fs.BoolVar(opts.googleUltraLogin, "google-ultra-login", false, "Login to Google AI Ultra using OAuth")
	fs.BoolVar(opts.discoverGateways, "discover", false, "Discover local AI gateways and CPA instances on the LAN")
	fs.IntVar(opts.discoverTimeout, "discover-timeout", 3, "Timeout in seconds for LAN discovery (default 3s)")
	fs.BoolVar(opts.discoverJSON, "discover-json", false, "Output discovered gateways in JSON format")
	fs.StringVar(opts.discoverServiceType, "discover-service-type", "", "DNS-SD service type for LAN discovery (default _ai-gateway._tcp)")
	fs.Func("discover-include", "Comma-separated interface names to scan during LAN discovery", appendCSV(opts.discoverInclude))
	fs.Func("discover-exclude", "Comma-separated interface names to skip during LAN discovery", appendCSV(opts.discoverExclude))
	fs.StringVar(opts.configPath, "config", DefaultConfigPath, "Configure File Path")
	fs.BoolVar(opts.checkConfig, "check-config", false, "Validate the configuration file in read-only mode, emit a JSON report, and exit")
	fs.StringVar(opts.vertexImport, "vertex-import", "", "Import Vertex service account key JSON file")
	fs.StringVar(opts.vertexImportPrefix, "vertex-import-prefix", "", "Prefix for Vertex model namespacing (use with -vertex-import)")
	fs.StringVar(opts.siwcBind, "siwc-bind", "", "Bind Sign in with ChatGPT (SIWC) credentials to a Codex credential file")
	fs.StringVar(opts.password, "password", "", "")
	fs.StringVar(opts.homeJWT, "home-jwt", "", "Home control plane JWT for mTLS certificate bootstrap and connection")
	fs.BoolVar(opts.homeDisableClusterDiscovery, "home-disable-cluster-discovery", false, "Disable Home CLUSTER NODES discovery and keep using the configured -home-jwt address")
	fs.BoolVar(opts.tuiMode, "tui", false, "Start with terminal management UI")
	fs.BoolVar(opts.standalone, "standalone", false, "In TUI mode, start an embedded local server")
	fs.StringVar(opts.managementBaseURL, "management-base-url", "", "Base URL of remote management API for TUI client mode (e.g. https://proxy.example.com)")
	fs.BoolVar(opts.localModel, "local-model", false, "Use embedded model catalogs unless models.catalog, models.codex-catalog, or models.devin-catalog explicitly overrides the source")
}

func argvEnablesBoolFlag(args []string, name string) bool {
	fs := flag.NewFlagSet("cli-proxy-api", flag.ContinueOnError)
	registerServerFlags(fs, newDiscardServerFlagPointers())
	return argvEnablesBoolFlagWithSet(fs, args, name)
}

func argvEnablesBoolFlagWithSet(fs *flag.FlagSet, args []string, name string) bool {
	enabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			break
		}
		flagName, value, hasValue := splitArgvFlag(arg)
		if flagName == name {
			if !hasValue {
				enabled = true
			} else if parsed, errParse := strconv.ParseBool(value); errParse == nil {
				enabled = parsed
			}
		}
		if !hasValue && flagSetFlagConsumesValue(fs, flagName) {
			if i+1 < len(args) && args[i+1] != "--" {
				i++
			}
		}
	}
	return enabled
}

func flagSetFlagConsumesValue(fs *flag.FlagSet, name string) bool {
	if name == "" {
		return false
	}
	if fs != nil {
		if registered := fs.Lookup(name); registered != nil {
			if boolFlag, ok := registered.Value.(interface{ IsBoolFlag() bool }); ok && boolFlag.IsBoolFlag() {
				return false
			}
			return true
		}
	}
	return true
}

func splitArgvFlag(arg string) (name, value string, hasValue bool) {
	if !strings.HasPrefix(arg, "-") {
		return "", "", false
	}
	arg = strings.TrimPrefix(arg, "-")
	arg = strings.TrimPrefix(arg, "-")
	name, value, hasValue = strings.Cut(arg, "=")
	return name, value, hasValue
}

func parseObjectStoreAllowUnconditional(raw string) (bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, nil
	}
	return strconv.ParseBool(trimmed)
}
