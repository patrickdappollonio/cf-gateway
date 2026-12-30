#!/usr/bin/env bash
set -euo pipefail

chart=$1
tar -xOzf "$chart" cf-gateway/LICENSE | cmp LICENSE -

check_image() {
  local expected=$1 actual
  shift
  actual=$(helm template release "$chart" --show-only templates/deployment.yaml \
    --set-string cloudflare.accountId=test,cloudflare.existingSecret.name=test "$@" |
    awk '$1 == "image:" {gsub(/"/,"",$2); print $2}')
  if [[ "$actual" != "$expected" ]]; then
    echo "Expected controller image $expected, got $actual" >&2
    exit 1
  fi
}

check_image "$2"
check_image mirror.example.com/controller:custom \
  --set-string image.repository=mirror.example.com/controller,image.tag=custom
