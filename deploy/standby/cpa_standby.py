#!/usr/bin/env python3
"""Warm-standby controller for a CLIProxyAPI node.

Nodes are ranked in NODES (first = primary). Every standby keeps its proxy running so clients can
fail over at once, but with `auth-refresh-standby: true`, so it serves with mirrored tokens and never
rotates a refresh token that a higher node still owns. Every PULL_EVERY seconds it mirrors config and
OAuth files from the highest healthy node above it (the "session packet"). When no node above it has
answered for TAKEOVER_AFTER checks it clears the flag and owns refreshes; when a higher node is back
it pushes every credential it refreshed (later expiry) to that node and returns to standby.

Commands:
  cpa_standby.py install     # standby node: install controller + proxy services (systemd or launchd)
  cpa_standby.py run         # controller loop (standby nodes)
  cpa_standby.py reconcile   # one-shot: adopt newer credentials from healthy peers (ExecStartPre on every node)
  cpa_standby.py status      # node health and local role
"""
from __future__ import annotations

import datetime as dt
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

HOME = Path.home()
CONF_DIR = HOME / ".config" / "cli-proxy-api"
CONFIG = CONF_DIR / "config.yaml"
KEY_FILE = CONF_DIR / "sync.key"
STATE_FILE = CONF_DIR / "standby-state.json"
NODES_FILE = CONF_DIR / "standby-nodes.json"
AUTH_DIR = HOME / ".cli-proxy-api"
RETIRED_DIR = HOME / ".cli-proxy-api-retired"
PORT = 8317

NODES = [
    {"name": "dev-box", "ip": "100.111.125.36"},
    {"name": "studio-01", "ip": "100.104.231.93"},
    {"name": "ally-x", "ip": "100.111.125.38"},
]
LINUX_SERVICE = "cli-proxy-api-backup.service"
MAC_SERVICE = "com.cliproxyapi.backup"

INTERVAL = 10
PULL_EVERY = 60
TAKEOVER_AFTER = 3
RELEASE_AFTER = 3
STANDBY_KEY = "auth-refresh-standby"


def log(msg: str) -> None:
    print(time.strftime("%Y-%m-%dT%H:%M:%S"), msg, flush=True)


def nodes() -> list[dict]:
    try:
        return json.loads(NODES_FILE.read_text())
    except (OSError, ValueError):
        return NODES


def tailscale_cli() -> str:
    # launchd jobs get a minimal PATH, and the macOS app ships its CLI inside the bundle.
    for candidate in (shutil.which("tailscale"), "/usr/local/bin/tailscale", "/opt/homebrew/bin/tailscale",
                      "/Applications/Tailscale.app/Contents/MacOS/Tailscale"):
        if candidate and Path(candidate).exists():
            return candidate
    return "tailscale"


def self_ips() -> set[str]:
    try:
        out = subprocess.run([tailscale_cli(), "ip", "-4"], capture_output=True, text=True, timeout=10)
        return set(out.stdout.split())
    except (OSError, subprocess.SubprocessError):
        return set()


def split_nodes() -> tuple[dict, list[dict], list[dict]]:
    ranked, mine = nodes(), self_ips()
    for i, node in enumerate(ranked):
        if node["ip"] in mine:
            return node, ranked[:i], ranked[i + 1 :]
    sys.exit(f"this host ({', '.join(sorted(mine)) or 'no tailscale ip'}) is not in the node list")


def base(node: dict) -> str:
    return f"http://{node['ip']}:{PORT}"


def health(node: dict) -> str:
    try:
        with urllib.request.urlopen(base(node) + "/healthz", timeout=4) as r:
            return "up" if r.status == 200 else "service-down"
    except urllib.error.HTTPError:
        return "service-down"
    except urllib.error.URLError as e:
        return "service-down" if isinstance(e.reason, ConnectionRefusedError) else "unreachable"
    except OSError:
        return "unreachable"


def mgmt(node: dict, path: str, method: str = "GET", body: bytes | None = None) -> bytes:
    req = urllib.request.Request(base(node) + "/v8/management" + path, data=body, method=method)
    req.add_header("Authorization", "Bearer " + KEY_FILE.read_text().strip())
    if body is not None:
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=15) as r:
        return r.read()


def tailnet_online() -> tuple[bool, dict[str, bool]]:
    """Return (self_online, {ip: online}) as seen by the Tailscale coordination server."""
    try:
        out = subprocess.run([tailscale_cli(), "status", "--json"], capture_output=True, text=True, timeout=10)
        data = json.loads(out.stdout)
    except (OSError, ValueError, subprocess.SubprocessError):
        return False, {}
    peers = {}
    for peer in (data.get("Peer") or {}).values():
        for ip in peer.get("TailscaleIPs") or []:
            peers[ip] = bool(peer.get("Online"))
    return bool(data.get("Self", {}).get("Online")), peers


def write_atomic(path: Path, data: bytes) -> None:
    tmp = path.with_name("." + path.name + ".tmp")
    tmp.write_bytes(data)
    tmp.chmod(0o600)
    os.replace(tmp, path)


def freshness(data: bytes) -> float:
    """Latest refresh evidence in a credential file (expiry or last refresh), as a Unix time."""
    try:
        doc = json.loads(data)
    except ValueError:
        return 0.0
    best = 0.0
    for key in ("expired", "last_refresh", "expiry"):
        value = doc.get(key)
        if isinstance(value, str) and value:
            try:
                stamp = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
                if stamp.tzinfo is None:
                    stamp = stamp.replace(tzinfo=dt.timezone.utc)
                best = max(best, stamp.timestamp())
            except ValueError:
                pass
    token = doc.get("token") if isinstance(doc.get("token"), dict) else {}
    expiry = token.get("expiry")
    if isinstance(expiry, str) and expiry:
        try:
            best = max(best, dt.datetime.fromisoformat(expiry.replace("Z", "+00:00")).timestamp())
        except ValueError:
            pass
    stamp_ms = doc.get("timestamp")
    if isinstance(stamp_ms, (int, float)) and stamp_ms > 0:
        best = max(best, stamp_ms / 1000.0)
    return best


def label(name: str) -> str:
    return name.split("@")[0]


def render_config(raw: str, me: dict, standby: bool) -> str:
    raw = re.sub(r'(?m)^(\s+host:\s*)"?[^"\s#]*"?.*$', rf'\1"{me["ip"]}" # {me["name"]} Tailscale IP; standby node', raw, count=1)
    raw = re.sub(r"(?m)^(\s+auth-dir:\s*).*$", rf'\1"{AUTH_DIR}"', raw, count=1)
    raw = re.sub(rf"(?m)^{STANDBY_KEY}:.*\n?", "", raw)
    return raw.rstrip("\n") + f"\n{STANDBY_KEY}: {'true' if standby else 'false'}\n"


def set_standby(me: dict, standby: bool) -> None:
    if not CONFIG.exists():
        return
    current = CONFIG.read_text()
    updated = render_config(current, me, standby)
    if updated != current:
        write_atomic(CONFIG, updated.encode())
        log(f"{STANDBY_KEY} -> {standby}")


def remote_files(node: dict) -> list[str]:
    listing = json.loads(mgmt(node, "/credentials"))
    return [f["name"] for f in listing.get("files", []) if f.get("source") == "file" and not f.get("runtime_only")]


def download(node: dict, name: str) -> bytes:
    return mgmt(node, "/credentials/download?name=" + urllib.parse.quote(name))


def pull(source: dict, me: dict) -> None:
    config = render_config(mgmt(source, "/config.yaml").decode(), me, True)
    if not CONFIG.exists() or CONFIG.read_text() != config:
        write_atomic(CONFIG, config.encode())
        log(f"config.yaml updated from {source['name']}")
    AUTH_DIR.mkdir(mode=0o700, exist_ok=True)
    names = remote_files(source)
    for name in names:
        data = download(source, name)
        local = AUTH_DIR / name
        if local.exists():
            mine = local.read_bytes()
            if mine == data:
                continue
            if freshness(mine) > freshness(data):
                continue  # ours is newer; the source learns it at push-back
        write_atomic(local, data)
        log(f"credential synced from {source['name']}: {label(name)}")
    for local in AUTH_DIR.glob("*.json"):
        if local.name not in names:
            RETIRED_DIR.mkdir(mode=0o700, exist_ok=True)
            os.replace(local, RETIRED_DIR / local.name)
            log(f"credential retired on {source['name']}, moved aside: {label(local.name)}")


def push_back(target: dict) -> int:
    pushed = 0
    remote = set(remote_files(target))
    for local in AUTH_DIR.glob("*.json"):
        if local.name not in remote:
            continue
        data = local.read_bytes()
        if freshness(data) > freshness(download(target, local.name)):
            mgmt(target, "/credentials?name=" + urllib.parse.quote(local.name), "POST", data)
            pushed += 1
            log(f"pushed newer credential to {target['name']}: {label(local.name)}")
    return pushed


def adopt_newer(peers: list[dict]) -> int:
    """Copy into the local auth dir any credential a healthy peer holds with a later expiry."""
    adopted = 0
    AUTH_DIR.mkdir(mode=0o700, exist_ok=True)
    for peer in peers:
        if health(peer) != "up":
            continue
        try:
            for name in remote_files(peer):
                local = AUTH_DIR / name
                if not local.exists():
                    continue
                data = download(peer, name)
                if freshness(data) > freshness(local.read_bytes()):
                    write_atomic(local, data)
                    adopted += 1
                    log(f"adopted newer credential from {peer['name']}: {label(name)}")
        except (OSError, ValueError, urllib.error.URLError) as e:
            log(f"reconcile with {peer['name']} failed: {e}")
    return adopted


def service(action: str) -> None:
    if platform.system() == "Darwin":
        uid = os.getuid()
        if action == "start":
            subprocess.run(["launchctl", "kickstart", f"gui/{uid}/{MAC_SERVICE}"])
        return
    subprocess.run(["systemctl", "--user", action, LINUX_SERVICE])


def load_state() -> dict:
    try:
        return json.loads(STATE_FILE.read_text())
    except (OSError, ValueError):
        return {"active": False, "since": 0}


def save_state(state: dict) -> None:
    write_atomic(STATE_FILE, json.dumps(state).encode())


def may_take_over(above: list[dict], states: list[str]) -> bool:
    self_online, online = tailnet_online()
    if not self_online:
        log("this node is offline on the tailnet; not taking over")
        return False
    for node, status in zip(above, states):
        if status == "unreachable" and online.get(node["ip"], False):
            log(f"{node['name']} unreachable but online on the tailnet (path issue?); not taking over")
            return False
    if not CONFIG.exists():
        log("no synced config yet; cannot take over")
        return False
    return True


def run() -> None:
    me, above, _ = split_nodes()
    if not above:
        sys.exit(f"{me['name']} is the primary; the controller runs on standby nodes only")
    state = load_state()
    set_standby(me, not state["active"])
    service("start")
    down = up = 0
    last_pull = 0.0
    log(f"{me['name']} controller started (active={state['active']}, above={[n['name'] for n in above]})")
    while True:
        try:
            states = [health(n) for n in above]
            source = next((n for n, s in zip(above, states) if s == "up"), None)
            if source:
                down, up = 0, up + 1
                if state["active"]:
                    if up == 1 or up >= RELEASE_AFTER:
                        push_back(source)
                    if up >= RELEASE_AFTER:
                        state = {"active": False, "since": 0}
                        save_state(state)
                        set_standby(me, True)
                        last_pull = 0
                        log(f"{source['name']} healthy again: back to standby")
                if not state["active"] and time.time() - last_pull >= PULL_EVERY:
                    pull(source, me)
                    last_pull = time.time()
            else:
                up, down = 0, down + 1
                if not state["active"] and down >= TAKEOVER_AFTER and may_take_over(above, states):
                    set_standby(me, False)
                    state = {"active": True, "since": time.time()}
                    save_state(state)
                    service("start")
                    seen = ", ".join(n["name"] + "=" + s for n, s in zip(above, states))
                    log(f"no node above answers ({seen}): took over refreshes")
        except (OSError, ValueError, urllib.error.URLError) as e:
            log(f"cycle error: {e}")
        time.sleep(INTERVAL)


def reconcile() -> None:
    me, above, below = split_nodes()
    adopted = adopt_newer(above + below)
    log(f"{me['name']} reconcile: adopted {adopted} newer credential(s)")


def status() -> None:
    me, above, below = split_nodes()
    for node in above + [me] + below:
        print(f"{node['name']:10} {node['ip']:16} {health(node)}{'  <- this node' if node is me else ''}")
    standby = re.search(rf"(?m)^{STANDBY_KEY}:\s*(\S+)", CONFIG.read_text()) if CONFIG.exists() else None
    print(f"role: {'primary' if not above else ('active' if load_state()['active'] else 'standby')}; "
          f"{STANDBY_KEY}={standby.group(1) if standby else 'unset'}")


BIN_DIR = HOME / ".local" / "bin"
PROXY_BIN = BIN_DIR / "cli-proxy-api"
SELF_BIN = BIN_DIR / "cpa-standby"
CONTROLLER_LINUX = "cpa-standby.service"
CONTROLLER_MAC = "com.cliproxyapi.standby"


def launch_agent(label: str, args: list[str], workdir: Path) -> Path:
    path = HOME / "Library" / "LaunchAgents" / f"{label}.plist"
    path.parent.mkdir(parents=True, exist_ok=True)
    log_path = HOME / "Library" / "Logs" / f"{label}.log"
    argv = "".join(f"<string>{a}</string>" for a in args)
    path.write_text(f"""<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>{label}</string>
  <key>ProgramArguments</key><array>{argv}</array>
  <key>WorkingDirectory</key><string>{workdir}</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>5</integer>
  <key>StandardOutPath</key><string>{log_path}</string>
  <key>StandardErrorPath</key><string>{log_path}</string>
</dict></plist>
""")
    return path


def install() -> None:
    me, above, _ = split_nodes()
    if not above:
        sys.exit(f"{me['name']} is the primary; install the standby only on standby nodes")
    if not PROXY_BIN.exists():
        sys.exit(f"missing {PROXY_BIN}; install the cli-proxy-api binary first")
    if not KEY_FILE.exists():
        sys.exit(f"missing {KEY_FILE}; copy the primary's plaintext management key there (mode 0600)")
    KEY_FILE.chmod(0o600)
    CONF_DIR.mkdir(parents=True, exist_ok=True)
    BIN_DIR.mkdir(parents=True, exist_ok=True)
    SELF_BIN.write_bytes(Path(__file__).resolve().read_bytes())
    SELF_BIN.chmod(0o755)
    python = sys.executable or "/usr/bin/python3"
    proxy_args = [str(PROXY_BIN), "--config", str(CONFIG), "--no-browser"]
    controller_args = [python, str(SELF_BIN), "run"]
    # The proxy only ever starts from a config the controller rendered with auth-refresh-standby: true.
    # Until the first pull it has no config and its service just retries.
    if platform.system() == "Darwin":
        uid = os.getuid()
        for label, args in ((CONTROLLER_MAC, controller_args), (MAC_SERVICE, proxy_args)):
            path = launch_agent(label, args, CONF_DIR)
            subprocess.run(["launchctl", "bootout", f"gui/{uid}/{label}"], stderr=subprocess.DEVNULL)
            subprocess.run(["launchctl", "bootstrap", f"gui/{uid}", str(path)], check=True)
    else:
        units = HOME / ".config" / "systemd" / "user"
        units.mkdir(parents=True, exist_ok=True)
        for name, desc, args in ((CONTROLLER_LINUX, "CLIProxyAPI standby controller", controller_args),
                                 (LINUX_SERVICE, "CLIProxyAPI warm standby", proxy_args)):
            (units / name).write_text(f"""[Unit]
Description={desc}
StartLimitIntervalSec=0

[Service]
ExecStart={' '.join(args)}
WorkingDirectory={CONF_DIR}
Restart=always
RestartSec=5

[Install]
WantedBy=default.target
""")
        subprocess.run(["systemctl", "--user", "daemon-reload"], check=True)
        subprocess.run(["systemctl", "--user", "enable", "--now", CONTROLLER_LINUX, LINUX_SERVICE], check=True)
        subprocess.run(["loginctl", "enable-linger", os.environ.get("USER", "")])
    log(f"{me['name']} standby installed; `cpa-standby status` should show role standby within ~60 s")


def main() -> None:
    commands = {"install": install, "run": run, "reconcile": reconcile, "status": status}
    if len(sys.argv) != 2 or sys.argv[1] not in commands:
        sys.exit(__doc__)
    commands[sys.argv[1]]()


if __name__ == "__main__":
    main()
