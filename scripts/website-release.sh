#!/usr/bin/env bash

select_website_version() {
  local tag=$1 requested=${2:-} built=${3:-} number='(0|[1-9][0-9]*)'
  if [[ ! $tag =~ ^v$number\.$number\.$number$ || ${#tag} -gt 129 ]]; then
    echo '::error::Expected a latest stable release tagged vMAJOR.MINOR.PATCH' >&2
    return 1
  fi
  if [[ -n $built && $built != "${tag#v}" ]]; then
    echo '::error::The latest stable release changed during the build' >&2
    return 1
  fi
  if [[ -z $built && -n $requested && $requested != "$tag" ]]; then
    return 0
  fi
  echo "${tag#v}"
}

verify_website_commit() {
  local sha=$1 expected=${2:-} built=${3:-}
  if [[ ! $sha =~ ^[0-9a-f]{40}$ || ( -n $expected && $sha != "$expected" ) ]]; then
    echo '::error::Could not verify the release commit' >&2
    return 1
  fi
  if [[ -n $built && $built != "$sha" ]]; then
    echo '::error::The latest stable release changed during the build' >&2
    return 1
  fi
}
