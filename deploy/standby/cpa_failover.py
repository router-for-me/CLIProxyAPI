#!/usr/bin/env python3
"""Local CLIProxyAPI failover forwarder over the ranked proxy nodes (dev-box, studio-01, ally-x).

Clients (Claude Code, Codex, cli-proxy-client, agy, Ada's Antigravity provider) point at http://127.0.0.1:8317. Each new TCP
connection goes to the first upstream whose /healthz answers 200, in rank order, so a standby only
carries traffic while every node above it is down. The node list can be overridden with
~/.config/cli-proxy-api/standby-nodes.json (same file cpa_standby.py reads). Raw TCP relay keeps streaming and WebSockets.

Usage:
  cpa_failover.py run                 # run the forwarder (service entrypoint)
  cpa_failover.py install             # install service and repoint local clients
  cpa_failover.py uninstall           # remove service and restore client base URLs
  cpa_failover.py status              # show upstream health
"""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import platform
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

LISTEN = ("127.0.0.1", 8317)
NODES = [
    {"name": "dev-box", "ip": "100.111.125.36"},
    {"name": "studio-01", "ip": "100.104.231.93"},
    {"name": "ally-x", "ip": "100.111.125.38"},
]
NODES_FILE = Path.home() / ".config" / "cli-proxy-api" / "standby-nodes.json"


def load_nodes() -> list[dict]:
    try:
        return json.loads(NODES_FILE.read_text())
    except (OSError, ValueError):
        return NODES


UPSTREAMS = [(n["ip"], 8317, n["name"]) for n in load_nodes()]
REMOTE_URLS = ["http://100.111.125.36:8317", "http://dev-box.prawn-penny.ts.net:8317"]
LOCAL_URL = "http://127.0.0.1:8317"
CHECK_INTERVAL = 3.0
CHECK_TIMEOUT = 2.0
CONNECT_TIMEOUT = 3.0
BACKUP_SUFFIX = ".pre-failover-"

HOME = Path.home()
CLIENT_FILES = [
    HOME / ".claude" / "settings.json",
    HOME / ".codex" / "config.toml",
    HOME / ".config" / "cli-proxy-client" / "config",
    HOME / ".gemini" / ".env",  # agy / Gemini CLI GOOGLE_GEMINI_BASE_URL
    HOME / ".t3" / "userdata" / "settings.json",  # Ada's Antigravity provider environment
]
INSTALL_PATH = HOME / ".local" / "bin" / "cpa-failover"
UNIT_PATH = HOME / ".config" / "systemd" / "user" / "cpa-failover.service"
PLIST_LABEL = "com.cliproxyapi.failover"
PLIST_PATH = HOME / "Library" / "LaunchAgents" / f"{PLIST_LABEL}.plist"

healthy: dict[str, bool] = {}


def log(msg: str) -> None:
    print(time.strftime("%Y-%m-%dT%H:%M:%S"), msg, flush=True)


def probe(host: str, port: int) -> bool:
    try:
        with urllib.request.urlopen(f"http://{host}:{port}/healthz", timeout=CHECK_TIMEOUT) as r:
            return r.status == 200
    except Exception:
        return False


async def health_loop() -> None:
    while True:
        results = await asyncio.gather(
            *(asyncio.to_thread(probe, h, p) for h, p, _ in UPSTREAMS)
        )
        for (_, _, name), ok in zip(UPSTREAMS, results):
            if healthy.get(name) != ok:
                log(f"upstream {name} {'healthy' if ok else 'unhealthy'}")
            healthy[name] = ok
        await asyncio.sleep(CHECK_INTERVAL)


def candidates() -> list[tuple[str, int, str]]:
    up = [u for u in UPSTREAMS if healthy.get(u[2])]
    return up + [u for u in UPSTREAMS if u not in up]


async def pipe(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while data := await reader.read(65536):
            writer.write(data)
            await writer.drain()
    except (ConnectionError, OSError):
        pass
    finally:
        try:
            if writer.can_write_eof():
                writer.write_eof()
        except (ConnectionError, OSError):
            pass


async def handle(client_r: asyncio.StreamReader, client_w: asyncio.StreamWriter) -> None:
    upstream = None
    for host, port, name in candidates():
        try:
            upstream = await asyncio.wait_for(asyncio.open_connection(host, port), CONNECT_TIMEOUT)
            break
        except (OSError, asyncio.TimeoutError):
            healthy[name] = False
    if upstream is None:
        client_w.close()
        return
    up_r, up_w = upstream
    try:
        await asyncio.gather(pipe(client_r, up_w), pipe(up_r, client_w))
    finally:
        for w in (up_w, client_w):
            try:
                w.close()
            except (ConnectionError, OSError):
                pass


async def serve() -> None:
    server = await asyncio.start_server(handle, *LISTEN, reuse_address=True)
    log(f"listening on {LISTEN[0]}:{LISTEN[1]} -> " + ", ".join(n for _, _, n in UPSTREAMS))
    async with server:
        await asyncio.gather(server.serve_forever(), health_loop())


def backup(path: Path) -> None:
    shutil.copy2(path, path.with_name(path.name + BACKUP_SUFFIX + time.strftime("%Y%m%d-%H%M%S")))


def repoint(sources: list[str], dst: str) -> None:
    for path in CLIENT_FILES:
        if not path.exists():
            continue
        text = path.read_text()
        new = text
        for src in sources:
            new = new.replace(src, dst)
        if new != text:
            backup(path)
            path.write_text(new)
            print(f"updated {path}")


def install_service() -> None:
    INSTALL_PATH.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(Path(__file__).resolve(), INSTALL_PATH)
    INSTALL_PATH.chmod(0o755)
    python = sys.executable or "/usr/bin/python3"
    if platform.system() == "Darwin":
        PLIST_PATH.parent.mkdir(parents=True, exist_ok=True)
        PLIST_PATH.write_text(f"""<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>{PLIST_LABEL}</string>
  <key>ProgramArguments</key><array><string>{python}</string><string>{INSTALL_PATH}</string><string>run</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>{HOME}/Library/Logs/cpa-failover.log</string>
  <key>StandardErrorPath</key><string>{HOME}/Library/Logs/cpa-failover.log</string>
</dict></plist>
""")
        uid = os.getuid()
        subprocess.run(["launchctl", "bootout", f"gui/{uid}/{PLIST_LABEL}"], stderr=subprocess.DEVNULL)
        subprocess.run(["launchctl", "bootstrap", f"gui/{uid}", str(PLIST_PATH)], check=True)
    else:
        UNIT_PATH.parent.mkdir(parents=True, exist_ok=True)
        UNIT_PATH.write_text(f"""[Unit]
Description=CLIProxyAPI local failover forwarder

[Service]
ExecStart={python} {INSTALL_PATH} run
Restart=always
RestartSec=1

[Install]
WantedBy=default.target
""")
        subprocess.run(["systemctl", "--user", "daemon-reload"], check=True)
        subprocess.run(["systemctl", "--user", "enable", "--now", "cpa-failover.service"], check=True)
        subprocess.run(["systemctl", "--user", "restart", "cpa-failover.service"], check=True)


def uninstall_service() -> None:
    if platform.system() == "Darwin":
        subprocess.run(["launchctl", "bootout", f"gui/{os.getuid()}/{PLIST_LABEL}"], stderr=subprocess.DEVNULL)
        PLIST_PATH.unlink(missing_ok=True)
    else:
        subprocess.run(["systemctl", "--user", "disable", "--now", "cpa-failover.service"])
        UNIT_PATH.unlink(missing_ok=True)
        subprocess.run(["systemctl", "--user", "daemon-reload"])


def wait_local(timeout: float = 15.0) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if probe(*LISTEN):
            return True
        time.sleep(0.5)
    return False


def status() -> None:
    for host, port, name in UPSTREAMS:
        print(f"{name:8} {host}:{port} {'healthy' if probe(host, port) else 'down'}")
    print(f"local    {LISTEN[0]}:{LISTEN[1]} {'healthy' if probe(*LISTEN) else 'down'}")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("command", choices=["run", "install", "uninstall", "status"])
    args = parser.parse_args()
    if args.command == "run":
        asyncio.run(serve())
    elif args.command == "install":
        install_service()
        if not wait_local():
            sys.exit("forwarder did not answer /healthz on 127.0.0.1:8317; clients left unchanged")
        repoint(REMOTE_URLS, LOCAL_URL)
        status()
    elif args.command == "uninstall":
        repoint([LOCAL_URL], REMOTE_URLS[0])
        uninstall_service()
    else:
        status()


if __name__ == "__main__":
    main()
