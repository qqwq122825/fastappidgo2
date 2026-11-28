#!/bin/sh
# Portable background mode; does not install a service or contact a proxy API.
set -eu
umask 077
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
cd "$DIR"
[ "$(id -u)" -ne 0 ] || { echo 'run.sh must run as a regular user; use sudo ./install.sh for systemd.' >&2; exit 2; }
[ "$(uname -s)" = Linux ] || { echo 'Linux required. Do not run Linux ELF files on macOS.' >&2; exit 2; }
command -v curl >/dev/null || { echo 'Install curl for local health checks.' >&2; exit 2; }
case "$(uname -m)" in x86_64|amd64) ARCH=amd64;; aarch64|arm64) ARCH=arm64;; *) echo 'Unsupported CPU architecture.' >&2; exit 2;; esac
EXE=$(readlink -f "$DIR/bin/linux-$ARCH/proxyflow")
[ -f ./proxyflow.env ] && [ ! -L ./proxyflow.env ] || { echo 'Create ./proxyflow.env from the example and configure it first (no symlinks).' >&2; exit 2; }
[ ! -L ./runtime ] || { echo 'Refusing a symlink runtime directory.' >&2; exit 2; }
mkdir -p runtime
chmod 700 runtime
if [ -f runtime/proxyflow.pid ]; then
 PID=$(cat runtime/proxyflow.pid)
 case "$PID" in ''|*[!0-9]*) echo 'Invalid PID file; inspect it manually.' >&2; exit 2;; esac
 if kill -0 "$PID" 2>/dev/null; then
  [ "$(readlink -f "/proc/$PID/exe" 2>/dev/null || :)" = "$EXE" ] || { echo 'PID belongs to another process; refusing to touch it.' >&2; exit 2; }
  echo "Already running (PID $PID)."; exit 0
 fi
 rm -f runtime/proxyflow.pid
fi
chmod 600 proxyflow.env
set -a
. ./proxyflow.env
set +a
case "${PROXY_API_URL:-}" in ''|*REPLACE_ME*|*.invalid*) echo 'Configure real provider credentials first; nothing started.' >&2; exit 2;; esac
# systemd sets this through LimitNOFILE. In portable mode, try to raise the
# current shell's soft limit without ever lowering a larger existing value.
FD_SOFT=$(ulimit -n)
case "$FD_SOFT" in
 ''|*[!0-9]*) echo "Warning: cannot determine open-file soft limit ($FD_SOFT)." >&2;;
 *) if [ "$FD_SOFT" -lt 65535 ] && ! ulimit -n 65535 2>/dev/null; then
      echo "Warning: open-file soft limit remains $FD_SOFT; high concurrency may be rejected. Ask the administrator to raise it to at least 65535." >&2
    fi;;
esac
nohup ./serve.sh > runtime/proxyflow.log 2>&1 &
PID=$!
printf '%s\n' "$PID" > runtime/proxyflow.pid
for attempt in 1 2 3 4 5 6 7 8 9 10; do
 sleep 1
 if ! kill -0 "$PID" 2>/dev/null; then
  rm -f runtime/proxyflow.pid
  echo 'Startup failed. Inspect runtime/proxyflow.log (credentials are not printed by this script).' >&2; exit 1
 fi
 if [ "$(readlink -f "/proc/$PID/exe" 2>/dev/null || :)" = "$EXE" ] && curl --noproxy '*' -fsS --connect-timeout 1 --max-time 2 http://127.0.0.1:18080/healthz >/dev/null; then
  echo "Running (PID $PID), bound to127.0.0.1:18080 only. No Google/proxy test was started."; exit 0
 fi
done
# Kill only the process this script started, after confirming its executable.
if [ "$(readlink -f "/proc/$PID/exe" 2>/dev/null || :)" = "$EXE" ]; then kill -TERM "$PID" 2>/dev/null || :; fi
rm -f runtime/proxyflow.pid
echo 'Local health check failed; stopped the newly launched process.' >&2
exit 1
