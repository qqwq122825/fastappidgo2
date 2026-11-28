#!/bin/sh
set -eu
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
cd "$DIR"
[ -f runtime/proxyflow.pid ] || { echo 'No PID file; nothing stopped.'; exit 0; }
[ ! -L runtime/proxyflow.pid ] || { echo 'Refusing symlink PID file.' >&2; exit 2; }
PID=$(cat runtime/proxyflow.pid)
case "$PID" in ''|*[!0-9]*) echo 'Invalid PID file.' >&2; exit 2;; esac
if ! kill -0 "$PID" 2>/dev/null; then rm -f runtime/proxyflow.pid; echo 'Removed stale PID file.'; exit 0; fi
EXE=$(readlink -f "/proc/$PID/exe" 2>/dev/null || :)
case "$EXE" in "$DIR/bin/linux-amd64/proxyflow"|"$DIR/bin/linux-arm64/proxyflow") ;; *) echo 'PID executable does not belong to this deployment; refusing to kill.' >&2; exit 2;; esac
kill -TERM "$PID"
for attempt in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
 if ! kill -0 "$PID" 2>/dev/null || [ "$(readlink -f "/proc/$PID/exe" 2>/dev/null || :)" != "$EXE" ]; then
  rm -f runtime/proxyflow.pid; echo 'Stopped.'; exit 0
 fi
 sleep 1
done
echo 'Still running after20s; no forced kill issued. Inspect the process manually.' >&2
exit 1
