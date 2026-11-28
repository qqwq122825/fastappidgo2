#!/bin/sh
set -eu
cd "$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
if [ -f .env.local ]; then
 set -a
 . ./.env.local
 set +a
fi
mkdir -p bin
go build -o bin/proxyweb ./cmd/server
exec ./bin/proxyweb "$@"
