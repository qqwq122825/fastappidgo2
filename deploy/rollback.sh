#!/bin/sh
# Revert the systemd executable release; keep provider configuration unchanged.
set -eu
[ "$(uname -s)" = Linux ] && [ "$(id -u)" -eq 0 ] || { echo 'Linux + sudo required.' >&2; exit 2; }
BASE=/opt/proxyflow
OLD=$(readlink "$BASE/current" 2>/dev/null || :)
PREVIOUS=$(readlink "$BASE/previous" 2>/dev/null || :)
for target in "$OLD" "$PREVIOUS"; do case "$target" in "$BASE/releases/"*) [ -d "$target" ] || { echo 'Release is missing.' >&2; exit 2; };; *) echo 'No valid previous release; nothing changed.' >&2; exit 2;; esac; done
[ "$OLD" != "$PREVIOUS" ] || { echo 'No different previous release.' >&2; exit 2; }
set_link() { rm -f "$2.new.$$"; ln -s "$1" "$2.new.$$"; mv -Tf "$2.new.$$" "$2"; }
WAS_ACTIVE=0
if systemctl is-active --quiet proxyflow; then WAS_ACTIVE=1; fi
SUCCESS=0
recover() {
 code=$?
 trap - EXIT HUP INT TERM
 if [ "$SUCCESS" -ne 1 ]; then
  set +e
  systemctl stop proxyflow
  set_link "$OLD" "$BASE/current"
  set_link "$PREVIOUS" "$BASE/previous"
  if [ "$WAS_ACTIVE" -eq 1 ]; then systemctl restart proxyflow; fi
  echo 'Rollback failed; attempted to restore the original executable and state. Inspect service logs.' >&2
 fi
 exit "$code"
}
trap recover EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM
systemctl stop proxyflow
set_link "$PREVIOUS" "$BASE/current"
systemctl restart proxyflow
for attempt in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
 if systemctl is-active --quiet proxyflow && curl --noproxy '*' -fsS --connect-timeout 1 --max-time 2 http://127.0.0.1:18080/healthz >/dev/null; then
  set_link "$OLD" "$BASE/previous"; SUCCESS=1; echo 'Rolled back executable; provider configuration unchanged.'; exit 0
 fi
 sleep 1
done
echo 'Rollback health check failed.' >&2
exit 1
