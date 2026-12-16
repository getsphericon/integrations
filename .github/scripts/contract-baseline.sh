#!/usr/bin/env bash
set -euo pipefail

number='(0|[1-9][0-9]*)'
stable="v[01]\.$number\.$number"
identifier="($number|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
release="^$stable(-$identifier(\.$identifier)*)?$"

current_tag=
if [[ ${GITHUB_REF_TYPE:-} == tag ]]; then
  current_tag=${GITHUB_REF_NAME:?}
  if [[ ! $current_tag =~ $release ]]; then
    echo 'Expected a canonical Go module version tag with major version 0 or 1' >&2
    exit 1
  fi
fi

# Published Go module versions are Git tags. Include tags from every branch
# and choose the highest stable version other than the one under validation.
tags=$(git tag --list --sort=-version:refname 'v*')
while IFS= read -r tag; do
  if [[ $tag != "$current_tag" && $tag =~ ^$stable$ ]]; then
    git rev-parse --verify "refs/tags/$tag^{commit}"
    exit
  fi
done <<< "$tags"

# For the first release, use the original committed v1 contract.
ref=$(git log --diff-filter=A --format=%H -- proto/integration/v1/executor.proto | tail -n 1)
git rev-parse --verify "$ref^{commit}"
