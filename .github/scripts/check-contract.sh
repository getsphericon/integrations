#!/usr/bin/env bash
set -euo pipefail

baseline=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

mkdir "$work/baseline"
git archive "$baseline" proto | tar -x -C "$work/baseline"
buf lint proto
buf breaking proto --against "$work/baseline/proto"

cp -R proto "$work/additive"
cp -R proto "$work/breaking"
file=integration/v1/executor.proto
# An optional field uses a fresh number; renumbering an existing field breaks compatibility.
sed 's/message ListProvidersRequest {}/message ListProvidersRequest { optional string locale = 1; }/' \
  "proto/$file" > "$work/additive/$file"
sed 's/string api_key = 2;/string api_key = 99;/' \
  "proto/$file" > "$work/breaking/$file"
if cmp -s "proto/$file" "$work/additive/$file"; then
  echo 'The additive fixture no longer matches the contract' >&2
  exit 1
fi
buf breaking "$work/additive" --against proto
if output=$(buf breaking "$work/breaking" --against proto 2>&1); then
  echo 'Buf accepted a field renumbering' >&2
  exit 1
fi
if [[ "$output" != *'was deleted'* || "$output" != *'api_key'* ]]; then
  echo "$output" >&2
  exit 1
fi
