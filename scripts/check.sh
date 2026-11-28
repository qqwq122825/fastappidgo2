#!/bin/sh
set -eu
cd "$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
go test -race ./...
go vet ./...
if command -v node >/dev/null 2>&1; then
 node --check internal/server/web/app.js
fi
