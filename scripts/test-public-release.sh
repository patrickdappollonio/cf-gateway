#!/usr/bin/env bash
set -euo pipefail

fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export fixture
cp -R charts/cf-gateway "$fixture/"
sed -i '/^image:$/,/^[^ ]/s|^  repository: .*|  repository: ghcr.io/example-org/cf-gateway|' "$fixture/cf-gateway/values.yaml"

export DOCKER_CONFIG="$fixture/original" HELM_REGISTRY_CONFIG="$fixture/original/registry.json"
mkdir "$DOCKER_CONFIG"
touch "$DOCKER_CONFIG/config.json" "$HELM_REGISTRY_CONFIG"

helm() {
  case "$1" in
    pull)
      [[ ! -e "$DOCKER_CONFIG/config.json" && ! -e "$HELM_REGISTRY_CONFIG" ]] || return 1
      [[ "$*" == "pull oci://ghcr.io/example-org/charts/cf-gateway --version 1.2.3 --destination "* ]] || return 1
      if [[ $SCENARIO == private-chart ]]; then
        echo 'chart denied' >&2
        return 1
      fi
      cp "$fixture/archive.tgz" "$6/cf-gateway-1.2.3.tgz"
      ;;
    show|template) command helm "$@" ;;
    *) return 1 ;;
  esac
}

docker() {
  [[ ! -e "$DOCKER_CONFIG/config.json" ]] || return 1
  case "$*" in
    "pull ghcr.io/example-org/cf-gateway:1.2.3")
      if [[ $SCENARIO == private-image ]]; then
        echo 'image denied' >&2
        return 1
      fi
      touch "$fixture/pulled"
      ;;
    "buildx imagetools inspect --raw ghcr.io/example-org/cf-gateway:1.2.3")
      local os=linux
      if [[ $SCENARIO == missing-arm64 ]]; then os=windows; fi
      echo '{"manifests":[{"platform":{"os":"linux","architecture":"amd64"}},'
      echo '{"platform":{"os":"'"$os"'","architecture":"arm64"}}]}'
      ;;
    *) return 1 ;;
  esac
}
export -f helm docker

package() {
  command helm package "$fixture/cf-gateway" --destination "$fixture" --version "$1" --app-version "$2"
  mv "$fixture/cf-gateway-$1.tgz" "$fixture/archive.tgz"
}

verify() {
  SCENARIO=$1 bash scripts/verify-public-release.sh example-org "${2:-1.2.3}"
}

reject() {
  if verify "$1" "${3:-1.2.3}" >"$fixture/log" 2>&1 || ! grep -Fq "$2" "$fixture/log"; then
    echo "Unexpected verification result for $1" >&2
    cat "$fixture/log" >&2
    exit 1
  fi
}

package 1.2.3 1.2.3
verify public
[[ -f "$fixture/pulled" ]]
reject private-chart 'chart denied'
grep -Fiq "packages are public" "$fixture/log"
reject private-image 'image denied'
grep -Fiq "packages are public" "$fixture/log"
reject missing-arm64 linux/arm64
reject prerelease Usage 1.2.3-rc.1
package 1.2.4 1.2.3
reject wrong-version 'Expected chart version 1.2.3, got:'
package 1.2.3 1.2.4
reject wrong-app 'Expected chart appVersion 1.2.3, got:'
sed -i 's|ghcr.io/example-org/|ghcr.io/other/|' "$fixture/cf-gateway/values.yaml"
package 1.2.3 1.2.3
reject wrong-image 'Expected controller image'
