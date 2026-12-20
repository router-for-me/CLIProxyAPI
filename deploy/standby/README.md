# Warm standby nodes and client failover

One primary CLIProxyAPI node owns OAuth refreshes. Standby nodes run the same proxy at all times
with `auth-refresh-standby: true`, so clients can fail over instantly without re-login, and no
standby ever rotates a refresh token that a higher node still uses.

Nodes are ranked in `cpa_standby.py` (`NODES`), or in `~/.config/cli-proxy-api/standby-nodes.json`.
`lan` is a node's home LAN address, used only as a second path to prove the node is down (ping):

```json
[{"name": "dev-box", "ip": "100.111.125.36", "lan": "192.168.1.108"},
 {"name": "studio-01", "ip": "100.104.231.93"},
 {"name": "ally-x", "ip": "100.111.125.38", "lan": "192.168.1.113"}]
```

The home site is described in `SITE`, or in `~/.config/cli-proxy-api/standby-site.json`: the home
router (address and MAC, so a different network's `192.168.1.1` does not count as home) and always-on
home nodes used as witnesses:

```json
{"gateway": "192.168.1.1", "gateway_mac": "d4:00:68:f6:5d:e8",
 "witnesses": ["100.111.125.200", "100.111.125.210", "100.111.125.37"]}
```

## How tokens stay fresh

Two nodes refreshing the same rotating refresh token kill the login (`invalid_grant`), so a standby
only refreshes when it can prove that no node above it can be refreshing.

- Every 60 s each standby pulls `config.yaml` and every OAuth file from the highest healthy node
  above it through the v8 management API (the primary needs `management.allow-remote: true`; the
  plaintext management key goes in `~/.config/cli-proxy-api/sync.key`, mode 0600).
- While a higher node answers `/healthz`, the standby keeps `auth-refresh-standby: true`. Background,
  request-time and manual refreshes are all held, so the primary's refresh tokens stay valid.
- It takes over (clears the flag, hot reload) after 3 checks in a row (~30 s) in which every node
  above it is clear:
  - its proxy has refused connections for 5 minutes (host up, proxy not running, past any boot), or
  - it does not answer on Tailscale and the coordination server does not see it online, and either
    this node is on the home LAN and the node's LAN address does not answer ping (power loss), or
    this node is away from home and a home witness is online while the node is offline.
- It never takes over when a node above answers ping on the home LAN, or when nothing proves it is
  down (for example home internet down while this node is on a phone tether): such a node may be
  alive without internet and would refresh superseded tokens when its link returns. Clients still get
  served with the mirrored access tokens until they expire.
- It never takes over on battery at 20 % or less, and holds again at 10 % while discharging, so a
  dying node stops rotating tokens. The controller always starts held, so a restart re-earns takeover.
- The moment a node above reappears (even still booting) the standby holds again; once the node
  answers it pushes every credential with a later expiry to it and returns to standby.
- The primary runs `cpa_standby.py reconcile` before it starts: it asks every answering node below it
  to hold refreshes (`PUT /v8/management/config/auth-refresh-standby`), waits 5 s, then adopts every
  credential a standby holds with a later expiry.

Known limits: a node away from home trusts the witnesses, so a primary whose Tailscale daemon is dead
while its proxy runs could be taken over from off-site. If the primary boots while the standby that
refreshed tokens is off or unreachable, those accounts can still end up with superseded tokens; bring
the standby back on the network first.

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
to the first node answering `/healthz`, trying each node on its Tailscale IP and then on its `lan`
address (when none is known healthy it tries all at once and answers `503` with a JSON error within
3 s), then repoints Claude Code, Codex, `cli-proxy-client`, agy (`~/.gemini/.env`) and Ada's Antigravity provider at
it. `cpa_failover.py status` shows each node's health.

## LAN door

A tailscaled restarted without internet has no peers until internet returns, so every node is also
reachable on the home LAN. The proxy keeps binding only its Tailscale IP; instead `cpa-failover` on a
proxy node listens on that node's own `lan` address (only while the address is on the machine) and
relays to the node's own proxy. Clients, the standby controller (health, pull, push) and `reconcile`
fall back to it when the Tailscale path fails. Allow it in the node's firewall for the home LAN only,
for example `sudo ufw allow in on eno1 from 192.168.1.0/24 to any port 8317 proto tcp comment 'CPA LAN door'`.
Keep the `lan` addresses fixed with DHCP reservations on the router.
