#!/usr/bin/env bash
# Installs the newest release of this fork on a host that runs CLIProxyAPI as
# the systemd user service cliproxyapi.service. Keeps the previous binary and
# rolls back if the new one does not come up. Safe to run repeatedly.
#
#   REPO  GitHub repository to install from (default Nichokas/CLIProxyAPI)
#   DIR   install directory holding cli-proxy-api (default ~/cliproxyapi)
#   PORT  port the service listens on (default 8317)
set -euo pipefail

REPO="${REPO:-Nichokas/CLIProxyAPI}"
DIR="${DIR:-$HOME/cliproxyapi}"
PORT="${PORT:-8317}"
SERVICE=cliproxyapi.service
ARCH="$(uname -m)"
case "$ARCH" in x86_64) ARCH=amd64 ;; aarch64 | arm64) ARCH=aarch64 ;; esac

log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

tag="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | jq -r .tag_name)"
installed="$(cat "$DIR/installed-tag.txt" 2>/dev/null || true)"
if [ "$tag" = "$installed" ]; then
  log "already on ${tag}"
  exit 0
fi

version="${tag#v}"
asset="CLIProxyAPI_${version}_linux_${ARCH}.tar.gz"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
base="https://github.com/${REPO}/releases/download/${tag}"
# The release builds for a while after it appears; a later run picks it up.
if ! curl -fsSL -o "$tmp/$asset" "$base/$asset" || ! curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt"; then
  log "${tag}: ${asset} or checksums.txt not published yet"
  exit 0
fi
if ! grep -q " ${asset}\$" "$tmp/checksums.txt"; then
  log "${tag}: ${asset} not in checksums.txt yet"
  exit 0
fi
(cd "$tmp" && grep " ${asset}\$" checksums.txt | sha256sum -c --quiet -)
tar -xzf "$tmp/$asset" -C "$tmp" cli-proxy-api
if ! { "$tmp/cli-proxy-api" --help 2>&1 || true; } | head -n 1 | grep -q "Version: ${version},"; then
  log "${tag}: downloaded binary does not report version ${version}"
  exit 1
fi

mkdir -p "$DIR/backups"
backup="$DIR/backups/cli-proxy-api.${installed:-previous}"
cp -p "$DIR/cli-proxy-api" "$backup"
install -m 755 "$tmp/cli-proxy-api" "$DIR/cli-proxy-api.new"
mv -f "$DIR/cli-proxy-api.new" "$DIR/cli-proxy-api"

healthy() {
  for _ in $(seq 1 30); do
    sleep 1
    systemctl --user is-active --quiet "$SERVICE" || continue
    code="$(curl -s -m 2 -o /dev/null -w '%{http_code}' "http://127.0.0.1:${PORT}/v1/models" || true)"
    [ "$code" != "000" ] && return 0
  done
  return 1
}

log "installing ${tag} (was ${installed:-unknown})"
systemctl --user restart "$SERVICE"
if ! healthy; then
  log "${tag} did not come up; restoring ${backup}"
  install -m 755 "$backup" "$DIR/cli-proxy-api.new"
  mv -f "$DIR/cli-proxy-api.new" "$DIR/cli-proxy-api"
  systemctl --user restart "$SERVICE"
  exit 1
fi
echo "$tag" > "$DIR/installed-tag.txt"
# Keep the three newest backups.
ls -1t "$DIR"/backups/cli-proxy-api.* 2>/dev/null | tail -n +4 | xargs -r rm -f
log "installed ${tag}"
