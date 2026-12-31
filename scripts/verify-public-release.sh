#!/usr/bin/env bash
set -euo pipefail

owner=${1:-}
version=${2:-}
number='(0|[1-9][0-9]*)'
if [[ $# != 2 || ! $owner =~ ^[a-z0-9]+(-[a-z0-9]+)*$ || ${#owner} -gt 39 ||
      ! $version =~ ^$number\.$number\.$number$ || ${#version} -gt 128 ]]; then
  echo "Usage: bash $0 OWNER VERSION (lowercase GitHub owner and stable X.Y.Z)" >&2
  exit 2
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export DOCKER_CONFIG="$work/docker" HELM_REGISTRY_CONFIG="$work/helm/registry.json"
mkdir "$DOCKER_CONFIG" "$work/helm"

pull() {
  "$@" || {
    echo "Anonymous pull failed. Check that both GHCR packages are public and version $version exists." >&2
    exit 1
  }
}

image="ghcr.io/$owner/cf-gateway:$version"
chart="$work/cf-gateway-$version.tgz"
pull helm pull "oci://ghcr.io/$owner/charts/cf-gateway" --version "$version" --destination "$work"
metadata=$(helm show chart "$chart")
for field in version appVersion; do
  if ! grep -Fxq "$field: $version" <<<"$metadata"; then
    echo "Expected chart $field $version, got:" >&2
    echo "$metadata" >&2
    exit 1
  fi
done
bash scripts/test-release-chart.sh "$chart" "$image"

pull docker pull "$image"
index=$(docker buildx imagetools inspect --raw "$image")
for arch in amd64 arm64; do
  if ! jq -e --arg arch "$arch" '
    any(.manifests[].platform; .os == "linux" and .architecture == $arch)
  ' <<<"$index" >/dev/null; then
    echo "Expected $image to include linux/$arch" >&2
    exit 1
  fi
done
