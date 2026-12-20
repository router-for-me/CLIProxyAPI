# Warm standby nodes and client failover

One primary CLIProxyAPI node owns OAuth refreshes. Standby nodes run the same proxy at all times
with `auth-refresh-standby: true`, so clients can fail over instantly without re-login, and no
standby ever rotates a refresh token that a higher node still uses.

Nodes are ranked in `cpa_standby.py` (`NODES`), or in `~/.config/cli-proxy-api/standby-nodes.json`:

```json
[{"name": "dev-box", "ip": "100.111.125.36"},
 {"name": "studio-01", "ip": "100.104.231.93"},
 {"name": "ally-x", "ip": "100.111.125.38"}]
```

## How tokens stay fresh

- Every 60 s each standby pulls `config.yaml` and every OAuth file from the highest healthy node
  above it through the v8 management API (the primary needs `management.allow-remote: true`; the
  plaintext management key goes in `~/.config/cli-proxy-api/sync.key`, mode 0600).
- While a higher node answers `/healthz`, the standby keeps `auth-refresh-standby: true`. Background,
  request-time and manual refreshes are all held, so the primary's refresh tokens stay valid.
- After 3 failed checks (~30 s) of every higher node, the standby clears the flag (hot reload) and
  refreshes tokens itself. It does not take over when it is offline on the tailnet, or when a higher
  node is unreachable but still online on the tailnet (likely a path problem, not an outage).
- When a higher node answers again, the standby pushes every credential with a later expiry to it,
  then returns to standby. The primary also runs `cpa_standby.py reconcile` before it starts, so a
  restart adopts tokens a standby refreshed while it was down.

## Standby node (Linux)

```bash
go build -o ~/.local/bin/cli-proxy-api ./cmd/server
install -m 0755 deploy/standby/cpa_standby.py ~/.local/bin/cpa-standby
```

`~/.config/systemd/user/cli-proxy-api-backup.service`:

```ini
[Unit]
Description=CLIProxyAPI warm standby
StartLimitIntervalSec=0

[Service]
ExecStart=%h/.local/bin/cli-proxy-api --config %h/.config/cli-proxy-api/config.yaml --no-browser
WorkingDirectory=%h/.config/cli-proxy-api
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
```

`~/.config/systemd/user/cpa-standby.service`:

```ini
[Unit]
Description=CLIProxyAPI standby controller
StartLimitIntervalSec=0

[Service]
ExecStart=/usr/bin/python3 %h/.local/bin/cpa-standby run
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now cpa-standby.service cli-proxy-api-backup.service
loginctl enable-linger "$USER"
cpa-standby status
```

## Standby node (macOS)

Use LaunchAgents with `RunAtLoad` and `KeepAlive`: `com.cliproxyapi.backup` runs
`cli-proxy-api --config ~/.config/cli-proxy-api/config.yaml --no-browser`, and
`com.cliproxyapi.standby` runs `python3 ~/.local/bin/cpa-standby run`. Build with
`GOOS=darwin GOARCH=arm64 go build -o cli-proxy-api ./cmd/server`.

## Primary node

Add a drop-in so every start adopts newer tokens from a standby first
(`systemctl --user edit cli-proxy-api`):

```ini
[Service]
ExecStartPre=-/usr/bin/python3 %h/.local/bin/cpa-standby reconcile
```

## Clients

`cpa_failover.py install` runs a local forwarder on `127.0.0.1:8317` that sends each new connection
to the first node answering `/healthz`, then repoints Claude Code, Codex, `cli-proxy-client`, agy (`~/.gemini/.env`) and Ada's Antigravity provider at
it. `cpa_failover.py status` shows each node's health.
