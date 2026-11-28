#!/bin/sh
# Linux/systemd only. Never fetches paid proxies, tests Google, or opens a firewall.
set -eu
umask 027
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
[ "$(uname -s)" = Linux ] || { echo 'Linux required.' >&2; exit 2; }
[ "$(id -u)" -eq 0 ] || { echo 'Run with sudo; use run.sh for non-systemd mode.' >&2; exit 2; }
for cmd in systemctl curl sha256sum install readlink getent; do command -v "$cmd" >/dev/null || { echo "Missing dependency: $cmd" >&2; exit 2; }; done
[ -d /run/systemd/system ] || { echo 'systemd is not running; use run.sh.' >&2; exit 2; }
case "$(uname -m)" in x86_64|amd64) ARCH=amd64;; aarch64|arm64) ARCH=arm64;; *) echo 'Unsupported CPU architecture.' >&2; exit 2;; esac
cd "$DIR"
sha256sum --check --status MANIFEST.sha256 || { echo 'Release checksum mismatch; nothing installed.' >&2; exit 2; }
VERSION=$(cat VERSION)
case "$VERSION" in ''|*[!A-Za-z0-9._-]*) echo 'Invalid VERSION.' >&2; exit 2;; esac
BASE=/opt/proxyflow
CONFIG=/etc/proxyflow/proxyflow.env
UNIT=/etc/systemd/system/proxyflow.service
[ ! -L /etc/proxyflow ] && [ ! -L "$CONFIG" ] && [ ! -L "$BASE" ] && [ ! -L "$BASE/releases" ] || { echo 'Refusing symlink configuration/release base.' >&2; exit 2; }
if [ -e "$UNIT" ] && ! grep -q '^# Managed by ProxyFlow deployment package' "$UNIT"; then echo 'Service name already belongs to another installation.' >&2; exit 2; fi
if [ ! -f "$CONFIG" ]; then
 [ -f ./proxyflow.env ] && [ ! -L ./proxyflow.env ] || { echo 'Create proxyflow.env from the example and configure it before installation.' >&2; exit 2; }
 if grep -Eq 'REPLACE_ME|proxy-provider\.invalid' ./proxyflow.env; then echo 'Configuration still contains placeholder; nothing installed.' >&2; exit 2; fi
 grep -q '^PROXY_API_URL=' ./proxyflow.env || { echo 'PROXY_API_URL is missing.' >&2; exit 2; }
fi
if ! getent group proxyflow >/dev/null; then groupadd --system proxyflow; fi
if ! id proxyflow >/dev/null 2>&1; then useradd --system --gid proxyflow --home-dir /nonexistent --no-create-home --shell /usr/sbin/nologin proxyflow; fi
[ "$(id -u proxyflow)" -ne 0 ] || { echo 'Refusing root UID for service account.' >&2; exit 2; }
install -d -m 0755 -o root -g root "$BASE" "$BASE/releases"
install -d -m 0750 -o root -g proxyflow /etc/proxyflow
if [ ! -f "$CONFIG" ]; then install -m 0640 -o root -g proxyflow ./proxyflow.env "$CONFIG"; else chown root:proxyflow "$CONFIG"; chmod 0640 "$CONFIG"; echo 'Preserved existing provider configuration.'; fi
RELEASE="$BASE/releases/$VERSION"
if [ -e "$RELEASE" ]; then
 [ -d "$RELEASE" ] && [ ! -L "$RELEASE" ] && cmp -s MANIFEST.sha256 "$RELEASE/MANIFEST.sha256" || { echo 'VERSION collision; refusing overwrite.' >&2; exit 2; }
 (cd "$RELEASE" && sha256sum --check --status MANIFEST.sha256) || { echo 'Existing release checksum mismatch; refusing reuse.' >&2; exit 2; }
else
 STAGE=$(mktemp -d "$BASE/releases/.install.XXXXXX")
 trap 'if [ -n "${STAGE:-}" ]; then rm -rf -- "$STAGE"; fi' EXIT HUP INT TERM
 cp -R ./bin "$STAGE/bin"
 for file in serve.sh run.sh stop.sh rollback.sh install.sh proxyflow.service proxyflow.env.example README.zh-CN.txt VERSION MANIFEST.sha256; do cp "$file" "$STAGE/$file"; done
 # Do not copy runtime/, proxyflow.env, logs or uploaded secrets into world-readable release files.
 chown -R root:root "$STAGE"
 find "$STAGE" -type d -exec chmod 0755 {} \;
 find "$STAGE" -type f -exec chmod 0644 {} \;
 chmod 0755 "$STAGE"/*.sh "$STAGE/bin/linux-amd64/proxyflow" "$STAGE/bin/linux-arm64/proxyflow"
 mv "$STAGE" "$RELEASE"; STAGE=''
fi
if [ -e "$BASE/current" ] && [ ! -L "$BASE/current" ]; then echo 'current is not a symlink; refusing overwrite.' >&2; exit 2; fi
OLD=$(readlink "$BASE/current" 2>/dev/null || :)
case "$OLD" in '') ;; "$BASE/releases/"*) [ -d "$OLD" ] || { echo 'Old release is missing.' >&2; exit 2; };; *) echo 'Unexpected current link.' >&2; exit 2;; esac
set_link() { rm -f "$2.new.$$"; ln -s "$1" "$2.new.$$"; mv -Tf "$2.new.$$" "$2"; }
# Any failure after changing the unit/pointer restores both, not merely the executable.
GUARD=$(mktemp -d "$BASE/.recovery.XXXXXX")
HAD_UNIT=0
if [ -f "$UNIT" ]; then cp -p "$UNIT" "$GUARD/unit"; HAD_UNIT=1; fi
OLD_PREVIOUS=$(readlink "$BASE/previous" 2>/dev/null || :)
WAS_ACTIVE=0; WAS_ENABLED=0
if systemctl is-active --quiet proxyflow; then WAS_ACTIVE=1; fi
if systemctl is-enabled --quiet proxyflow 2>/dev/null; then WAS_ENABLED=1; fi
SUCCESS=0
recover_and_cleanup() {
 code=$?
 trap - EXIT HUP INT TERM
 if [ "$SUCCESS" -ne 1 ]; then
  set +e
  systemctl stop proxyflow
  if [ -n "$OLD" ]; then set_link "$OLD" "$BASE/current"; else rm -f "$BASE/current"; fi
  if [ -n "$OLD_PREVIOUS" ]; then set_link "$OLD_PREVIOUS" "$BASE/previous"; else rm -f "$BASE/previous"; fi
  if [ "$WAS_ENABLED" -eq 0 ]; then systemctl disable proxyflow >/dev/null 2>&1; fi
  if [ "$HAD_UNIT" -eq 1 ]; then cp -p "$GUARD/unit" "$UNIT"; else rm -f "$UNIT"; fi
  systemctl daemon-reload
  if [ "$WAS_ACTIVE" -eq 1 ] && [ -n "$OLD" ]; then systemctl restart proxyflow; fi
  echo 'Installation failed; attempted to restore previous release, unit and service state. Inspect service logs if recovery failed.' >&2
 fi
 rm -rf -- "$GUARD"
 if [ -n "${STAGE:-}" ]; then rm -rf -- "$STAGE"; fi
 exit "$code"
}
trap recover_and_cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM
install -m 0644 -o root -g root ./proxyflow.service "$UNIT"
systemctl daemon-reload
if [ -n "$OLD" ]; then systemctl stop proxyflow; fi
if [ -n "$OLD" ] && [ "$OLD" != "$RELEASE" ]; then set_link "$OLD" "$BASE/previous"; fi
set_link "$RELEASE" "$BASE/current"
systemctl enable proxyflow >/dev/null
systemctl restart proxyflow
OK=0
for attempt in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
 if systemctl is-active --quiet proxyflow && curl --noproxy '*' -fsS --connect-timeout 1 --max-time 2 http://127.0.0.1:18080/healthz >/dev/null; then OK=1; break; fi
 sleep 1
done
[ "$OK" -eq 1 ] || { echo 'Startup health check failed.' >&2; exit 1; }
SUCCESS=1
echo "Installed $VERSION. Listening only on127.0.0.1:18080. Provider/Google testing has NOT been started."
echo 'Use an SSH tunnel or an authenticated HTTPS reverse proxy; do not open the application port publicly.'
