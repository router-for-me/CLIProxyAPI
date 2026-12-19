package config

import "time"

const (
	DefaultPanelGitHubRepository      = "https://github.com/router-for-me/Cli-Proxy-API-Management-Center"
	DefaultPprofAddr                  = "127.0.0.1:8316"
	DefaultAuthDir                    = "~/.cli-proxy-api"
	DefaultDiscoveryServiceType       = "_ai-gateway._tcp"
	DefaultKVStorePath                = "kv.db"
	DefaultThoughtSignatureTTL        = 7 * 24 * time.Hour
	DefaultKVStoreSyncMode            = KVStoreSyncModePeriodic
	DefaultKVStoreSyncInterval        = 5 * time.Second
	MinKVStoreSyncInterval            = 100 * time.Millisecond
	DefaultKVStoreTTLRefreshThreshold = 0.5
)
