#!/usr/bin/env python3
"""Warm-standby controller for a CLIProxyAPI node.

Nodes are ranked in NODES (first = primary). Every standby keeps its proxy running so clients can
fail over at once, but with `auth-refresh-standby: true`, so it serves with mirrored tokens and never
rotates a refresh token that a higher node still owns. Every PULL_EVERY seconds it mirrors config and
OAuth files from the highest healthy node above it (the "session packet").

It takes over refreshes only with positive evidence, for TAKEOVER_AFTER checks in a row, that no node
above it can be refreshing (see `node_clear`): a node is clear when its proxy has refused connections
for REFUSED_GRACE (its host is up but the proxy is not running, past any boot), or it does not answer on the Tailscale IP and either (a) this node is on the home LAN and the node's LAN
address does not answer ping, or (b) the coordination server says the node is offline while a home
witness is online. A node that is merely isolated (alive without internet) is never clear, because it
would refresh superseded tokens when its link returns. It never takes over on a low, discharging battery.

The moment any node above comes back it holds refreshes again, then pushes every credential it
refreshed (later expiry) to the node once it answers. It also holds when its battery is critical, and
it always starts held, so a restart never resumes refreshing on stale evidence. A starting node's
`reconcile` asks every node below it to hold before adopting their newer credentials.

Commands:
  cpa_standby.py install     # standby node: install controller + proxy services (systemd or launchd)
  cpa_standby.py run         # controller loop (standby nodes)
  cpa_standby.py reconcile   # one-shot: hold the nodes below, adopt newer credentials (ExecStartPre on every node)
  cpa_standby.py status      # node health and local role
"""
from __future__ import annotations

import datetime as dt
import json
import os
import platform
import re
import shutil
import socket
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
SITE_FILE = CONF_DIR / "standby-site.json"
AUTH_DIR = HOME / ".cli-proxy-api"
RETIRED_DIR = HOME / ".cli-proxy-api-retired"
PORT = 8317

# "lan" is the node's home LAN address: proof of death on the second path (ping), not a serving address.
NODES = [
    {"name": "dev-box", "ip": "100.111.125.36", "lan": "192.168.1.108"},
    {"name": "studio-01", "ip": "100.104.231.93"},
    {"name": "ally-x", "ip": "100.111.125.38", "lan": "192.168.1.113"},
]
# The home router (by MAC, so another network's 192.168.1.1 does not count) and always-on home nodes.
SITE = {
    "gateway": "192.168.1.1",
    "gateway_mac": "d4:00:68:f6:5d:e8",
    "witnesses": ["100.111.125.200", "100.111.125.210", "100.111.125.37"],
}
LINUX_SERVICE = "cli-proxy-api-backup.service"
MAC_SERVICE = "com.cliproxyapi.backup"

INTERVAL = 10
PULL_EVERY = 60
TAKEOVER_AFTER = 3
FENCE_SETTLE = 5
REFUSED_GRACE = 300  # a booting primary refuses connections while its start hooks run
BATTERY_LOW = 20
BATTERY_CRITICAL = 10
STANDBY_KEY = "auth-refresh-standby"


def log(msg: str) -> None:
    print(time.strftime("%Y-%m-%dT%H:%M:%S"), msg, flush=True)


def nodes() -> list[dict]:
    try:
        return json.loads(NODES_FILE.read_text())
    except (OSError, ValueError):
        return NODES


def site() -> dict:
    try:
        return json.loads(SITE_FILE.read_text())
    except (OSError, ValueError):
        return SITE


def tailscale_cli() -> str:
    # launchd jobs get a minimal PATH, and the macOS app ships its CLI inside the bundle.
    for candidate in (shutil.which("tailscale"), "/usr/local/bin/tailscale", "/opt/homebrew/bin/tailscale",
                      "/Applications/Tailscale.app/Contents/MacOS/Tailscale"):
        if candidate and Path(candidate).exists():
            return candidate
    return "tailscale"


def is_local(ip: str) -> bool:
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.bind((ip, 0))
        return True
    except OSError:
        return False


def self_ips() -> set[str]:
    # A tailscaled restarted without internet has no address, so the LAN address identifies us too.
    mine = {n["lan"] for n in nodes() if n.get("lan") and is_local(n["lan"])}
    try:
        out = subprocess.run([tailscale_cli(), "ip", "-4"], capture_output=True, text=True, timeout=10)
        return mine | set(out.stdout.split())
    except (OSError, subprocess.SubprocessError):
        return mine


def split_nodes() -> tuple[dict, list[dict], list[dict]]:
    ranked, mine = nodes(), self_ips()
    for i, node in enumerate(ranked):
        if node["ip"] in mine or node.get("lan") in mine:
            return node, ranked[:i], ranked[i + 1 :]
    sys.exit(f"this host ({', '.join(sorted(mine)) or 'no tailscale ip'}) is not in the node list")


def base(node: dict) -> str:
    return f"http://{node.get('via') or node['ip']}:{PORT}"


def health(node: dict) -> str:
    """Health on the Tailscale IP, else "up" through the node's LAN door when that answers.
    Later management calls use whichever address answered."""
    status = probe(node["ip"])
    node["via"] = node["ip"]
    if status != "up" and node.get("lan") and probe(node["lan"]) == "up":
        node["via"] = node["lan"]
        return "up"
    return status


def probe(addr: str) -> str:
    """up: /healthz 200; error: a listener answers but not 200 (may still refresh);
    refused: the host is up and nothing listens (the proxy is not running); unreachable: no answer."""
    try:
        with urllib.request.urlopen(f"http://{addr}:{PORT}/healthz", timeout=4) as r:
            return "up" if r.status == 200 else "error"
    except urllib.error.HTTPError:
        return "error"
    except urllib.error.URLError as e:
        return "refused" if isinstance(e.reason, ConnectionRefusedError) else "unreachable"
    except ConnectionRefusedError:
        return "refused"
    except OSError:
        return "unreachable"


def ping(ip: str) -> bool:
    flag = ["-t", "1"] if platform.system() == "Darwin" else ["-W", "1"]
    try:
        return subprocess.run(["ping", "-c", "1", *flag, ip], capture_output=True, timeout=5).returncode == 0
    except (OSError, subprocess.SubprocessError):
        return False


def normalize_mac(mac: str) -> str:
    try:
        return ":".join(f"{int(part, 16):02x}" for part in mac.split(":"))
    except ValueError:
        return ""


def neighbor_mac(ip: str) -> str:
    cmd = ["arp", "-n", ip] if platform.system() == "Darwin" else ["ip", "neigh", "show", ip]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=5).stdout
    except (OSError, subprocess.SubprocessError):
        return ""
    found = re.search(r"(?:lladdr| at) ([0-9a-fA-F]{1,2}(?::[0-9a-fA-F]{1,2}){5})", out)
    return normalize_mac(found.group(1)) if found else ""


def at_home(cfg: dict) -> bool:
    """True when this node is on the home LAN: the home router answers and has the expected MAC."""
    gateway = cfg.get("gateway")
    if not gateway or not ping(gateway):
        return False
    want = normalize_mac(cfg.get("gateway_mac", ""))
    return not want or neighbor_mac(gateway) == want


def battery() -> tuple[int, bool] | None:
    """(percent, discharging) of this machine's battery, or None when it has none."""
    if platform.system() == "Darwin":
        try:
            out = subprocess.run(["pmset", "-g", "batt"], capture_output=True, text=True, timeout=5).stdout
        except (OSError, subprocess.SubprocessError):
            return None
        found = re.search(r"(\d+)%;\s*([a-zA-Z ]+);", out)
        if not found:
            return None
        return int(found.group(1)), found.group(2).strip() == "discharging"
    for supply in Path("/sys/class/power_supply").glob("*"):
        try:
            if (supply / "type").read_text().strip() != "Battery":
                continue
            percent = int((supply / "capacity").read_text().strip())
            return percent, (supply / "status").read_text().strip() == "Discharging"
        except (OSError, ValueError):
            continue
    return None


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


LIVENESS = {"unreachable": 0, "refused": 1, "error": 2, "up": 2}


def node_clear(node: dict, status: str, ev: dict) -> tuple[bool, str]:
    """Whether a higher node provably cannot be refreshing tokens, with the reason.

    ev: self_online (bool), online ({ip: bool}, coordination server view), home (bool),
    lan_alive ({lan ip: bool}), witness_online (bool), refused_for ({name: seconds}).
    """
    name = node["name"]
    if status == "refused":
        if ev["refused_for"].get(name, 0) >= REFUSED_GRACE:
            return True, f"{name} has refused connections for {REFUSED_GRACE}s (proxy not running)"
        return False, f"{name} refuses connections (proxy starting or restarting?)"
    if status != "unreachable":
        return False, f"{name} answers ({status})"
    online = ev["online"].get(node["ip"]) if ev["self_online"] else None
    if online:
        return False, f"{name} unreachable but online on the tailnet (path issue?)"
    lan = node.get("lan")
    if ev["home"] and lan:
        if ev["lan_alive"].get(lan):
            return False, f"{name} answers ping on the home LAN (alive, maybe isolated)"
        return True, f"{name} silent on Tailscale and the home LAN"
    if online is False and ev["witness_online"]:
        return True, f"{name} offline on the tailnet while a home witness is online"
    return False, f"no proof {name} is down (it may be alive without internet)"


def takeover_verdict(above: list[dict], states: list[str], ev: dict, has_config: bool,
                     batt: tuple[int, bool] | None) -> tuple[bool, str]:
    if not has_config:
        return False, "no synced config yet"
    if batt and batt[1] and batt[0] <= BATTERY_LOW:
        return False, f"battery {batt[0]}% and discharging"
    reasons = []
    for node, status in zip(above, states):
        clear, reason = node_clear(node, status, ev)
        if not clear:
            return False, reason
        reasons.append(reason)
    return True, "; ".join(reasons)


def hold_reason(above: list[dict], seen: list[str], states: list[str],
                batt: tuple[int, bool] | None) -> str:
    """Why an active node must hold refreshes again now, or "" to stay active."""
    for node, before, now in zip(above, seen, states):
        if LIVENESS.get(now, 0) > LIVENESS.get(before, 0):
            return f"{node['name']} is back ({before} -> {now})"
    if batt and batt[1] and batt[0] <= BATTERY_CRITICAL:
        return f"battery critical ({batt[0]}%)"
    return ""


def evidence(above: list[dict], states: list[str], refused_for: dict[str, float]) -> dict:
    """Second-path evidence, gathered only when every node above fails its health check."""
    self_online, online = tailnet_online()
    cfg = site()
    home = at_home(cfg)
    lan_alive = {n["lan"]: ping(n["lan"]) for n, s in zip(above, states) if home and s == "unreachable" and n.get("lan")}
    witness_online = any(online.get(ip) for ip in cfg.get("witnesses", []))
    return {"self_online": self_online, "online": online, "home": home, "lan_alive": lan_alive,
            "witness_online": witness_online, "refused_for": refused_for}


def load_state() -> dict:
    try:
        state = json.loads(STATE_FILE.read_text())
    except (OSError, ValueError):
        state = {}
    return {"active": bool(state.get("active")), "pending_push": bool(state.get("pending_push")),
            "seen": state.get("seen") or []}


def save_state(state: dict) -> None:
    write_atomic(STATE_FILE, json.dumps(state).encode())


def run() -> None:
    me, above, _ = split_nodes()
    if not above:
        sys.exit(f"{me['name']} is the primary; the controller runs on standby nodes only")
    state = load_state()
    if state["active"]:
        # Never resume refreshing on evidence from before the restart; re-earn the takeover.
        state = {"active": False, "pending_push": True, "seen": []}
        save_state(state)
    set_standby(me, True)
    service("start")
    clear_runs = 0
    last_pull = 0.0
    last_reason = ""
    refused_since: dict[str, float] = {}
    log(f"{me['name']} controller started held (pending push={state['pending_push']}, "
        f"above={[n['name'] for n in above]})")
    while True:
        try:
            states = [health(n) for n in above]
            batt = battery()
            now = time.time()
            for n, st in zip(above, states):
                if st == "refused":
                    refused_since.setdefault(n["name"], now)
                else:
                    refused_since.pop(n["name"], None)
            if state["active"]:
                reason = hold_reason(above, state["seen"], states, batt)
                if reason:
                    set_standby(me, True)
                    state = {"active": False, "pending_push": True, "seen": []}
                    save_state(state)
                    clear_runs = 0
                    log(f"{reason}: holding refreshes again")
            source = next((n for n, s in zip(above, states) if s == "up"), None)
            if source:
                clear_runs = 0
                if state["pending_push"]:
                    push_back(source)
                    state["pending_push"] = False
                    save_state(state)
                    last_pull = 0
                    log(f"{source['name']} healthy again: back to standby")
                elif not state["active"] and time.time() - last_pull >= PULL_EVERY:
                    pull(source, me)
                    last_pull = time.time()
            elif not state["active"]:
                ok, reason = takeover_verdict(above, states, evidence(above, states, {k: now - v for k, v in refused_since.items()}),
                                              CONFIG.exists(), batt)
                clear_runs = clear_runs + 1 if ok else 0
                if reason != last_reason:
                    log(("takeover evidence: " if ok else "not taking over: ") + reason)
                    last_reason = reason
                if clear_runs >= TAKEOVER_AFTER:
                    set_standby(me, False)
                    state = {"active": True, "pending_push": state["pending_push"], "seen": states}
                    save_state(state)
                    service("start")
                    seen = ", ".join(n["name"] + "=" + s for n, s in zip(above, states))
                    log(f"no node above can be refreshing ({seen}; {reason}): took over refreshes")
        except (OSError, ValueError, urllib.error.URLError) as e:
            log(f"cycle error: {e}")
        time.sleep(INTERVAL)


def fence(peers: list[dict]) -> int:
    """Ask every answering node below to hold refreshes, so none rotates a token after we adopt it."""
    fenced = 0
    for peer in peers:
        if health(peer) != "up":
            continue
        try:
            if json.loads(mgmt(peer, "/config/" + STANDBY_KEY)) is True:
                continue
        except urllib.error.HTTPError as e:
            if e.code != 404:
                log(f"hold request to {peer['name']} failed: {e}")
                continue
        except (OSError, ValueError, urllib.error.URLError) as e:
            log(f"hold request to {peer['name']} failed: {e}")
            continue
        try:
            mgmt(peer, "/config/" + STANDBY_KEY, "PUT", b"true")
            fenced += 1
            log(f"asked {peer['name']} to hold refreshes")
        except (OSError, ValueError, urllib.error.URLError) as e:
            log(f"hold request to {peer['name']} failed: {e}")
    return fenced


def reconcile() -> None:
    me, above, below = split_nodes()
    if fence(below):
        time.sleep(FENCE_SETTLE)  # let the peer reload and finish any refresh already in flight
    adopted = adopt_newer(above + below)
    log(f"{me['name']} reconcile: adopted {adopted} newer credential(s)")


def status() -> None:
    me, above, below = split_nodes()
    for node in above + [me] + below:
        print(f"{node['name']:10} {node['ip']:16} {health(node)}{'  <- this node' if node is me else ''}")
    standby = re.search(rf"(?m)^{STANDBY_KEY}:\s*(\S+)", CONFIG.read_text()) if CONFIG.exists() else None
    state = load_state()
    print(f"role: {'primary' if not above else ('active' if state['active'] else 'standby')}; "
          f"{STANDBY_KEY}={standby.group(1) if standby else 'unset'}"
          f"{'; push-back pending' if above and state['pending_push'] else ''}")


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
