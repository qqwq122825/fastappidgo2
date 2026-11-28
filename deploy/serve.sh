#!/bin/sh
set -eu
DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
[ "$(uname -s)" = Linux ] || { echo 'This package requires Linux.' >&2; exit 2; }
case "$(uname -m)" in x86_64|amd64) ARCH=amd64;; aarch64|arm64) ARCH=arm64;; *) echo 'Unsupported CPU architecture.' >&2; exit 2;; esac
case "${PROXY_API_URL:-}" in ''|*REPLACE_ME*|*.invalid*) echo 'Configure a real PROXY_API_URL; credentials were not printed.' >&2; exit 2;; http://*|https://*|socks5://*|socks5h://*) ;; *) echo 'Invalid PROXY_API_URL scheme.' >&2; exit 2;; esac
exec "$DIR/bin/linux-$ARCH/proxyflow" -addr 127.0.0.1:18080
