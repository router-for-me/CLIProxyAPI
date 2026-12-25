module github.com/router-for-me/CLIProxyAPI/v8/examples/plugin/codex-service-tier/go

go 1.26.10

require (
	github.com/MoeForge/moego v0.1.0-alpha.6
	github.com/router-for-me/CLIProxyAPI/v8 v8.0.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	golang.org/x/sys v0.49.0 // indirect
	google.golang.org/protobuf v1.34.1 // indirect
)

replace github.com/router-for-me/CLIProxyAPI/v8 => ../../../..
