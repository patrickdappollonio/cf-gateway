#!/usr/bin/env bash

resolve_website_ref() {
  local name=$1 refs sha ref branch='' tag='' peeled=''
  if ! git check-ref-format "refs/heads/$name"; then
    echo '::error::Enter a valid branch or tag name' >&2
    return 1
  fi

  refs=$(git ls-remote --heads --tags origin) || return 1
  while read -r sha ref; do
    case "$ref" in
      "refs/heads/$name") branch=$sha ;;
      "refs/tags/$name") tag=$sha ;;
      "refs/tags/$name^{}") peeled=$sha ;;
    esac
  done <<< "$refs"

  if [[ -n $branch && -n $tag ]]; then
    echo '::error::A branch and a tag have the same name. Select a unique name.' >&2
    return 1
  fi
  if [[ -z $branch && -z $tag ]]; then
    echo '::error::No branch or tag matches the website source' >&2
    return 1
  fi
  # Annotated tags have a separate object ID. Use the commit they point to.
  echo "${branch:-${peeled:-$tag}}"
}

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
