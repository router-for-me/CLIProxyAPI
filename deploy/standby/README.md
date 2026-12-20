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

## Standby node (Linux or macOS)

1. Put the binary at `~/.local/bin/cli-proxy-api` (`go build -o ~/.local/bin/cli-proxy-api ./cmd/server`;
   for Apple silicon `GOOS=darwin GOARCH=arm64`).
2. Copy the primary's plaintext management key to `~/.config/cli-proxy-api/sync.key` (mode 0600).
3. Optionally write `~/.config/cli-proxy-api/standby-nodes.json`.
4. `python3 deploy/standby/cpa_standby.py install`

`install` copies itself to `~/.local/bin/cpa-standby` and installs two always-restarting services: the
controller (`cpa-standby.service` / LaunchAgent `com.cliproxyapi.standby`) and the proxy
(`cli-proxy-api-backup.service` / `com.cliproxyapi.backup`). The proxy only ever starts from a config
the controller rendered with `auth-refresh-standby: true`; until the first pull it has no config and
simply retries. On Linux it also enables linger. Check with `cpa-standby status` (role `standby`).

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
