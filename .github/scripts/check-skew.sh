#!/usr/bin/env bash
set -euo pipefail

baseline=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir "$work/baseline" "$work/client"
git archive "$baseline" | tar -x -C "$work/baseline"
go build -o "$work/current-server" ./cmd/integrationsd
cp cmd/integrationsd/main_test.go "$work/client/"
(
  cd "$work/client"
  go mod init example.com/integrations-smoke
  go mod edit -require=github.com/getsphericon/integrations@v0.0.0 \
    -replace="github.com/getsphericon/integrations=$work/baseline"
  INTEGRATIONSD_SMOKE_COMMAND="$work/current-server" go test -mod=mod -count=1
)

if [[ -f "$work/baseline/cmd/integrationsd/main.go" ]]; then
  (cd "$work/baseline" && go build -o "$work/baseline-server" ./cmd/integrationsd)
else
  # The first contract predates the command. Host its executor in the same launcher.
  cp cmd/integrationsd/main.go "$work/client/"
  (cd "$work/client" && go build -mod=mod -o "$work/baseline-server" .)
fi
INTEGRATIONSD_BASELINE_SERVER=1 INTEGRATIONSD_SMOKE_COMMAND="$work/baseline-server" go test -count=1 ./cmd/integrationsd
