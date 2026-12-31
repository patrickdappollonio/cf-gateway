#!/usr/bin/env bash
set -euo pipefail
source scripts/website-release.sh

reject() {
  if "$@" 2>/dev/null; then
    echo "Unexpectedly accepted: $*" >&2
    exit 1
  fi
}

version=$(select_website_version v1.2.3)
[[ $version == 1.2.3 ]]
selected=$(select_website_version v1.2.3 v1.2.3)
[[ $selected == "$version" ]]
skipped=$(select_website_version v1.2.4 v1.2.3)
[[ -z $skipped ]]
rechecked=$(select_website_version v1.2.3 v1.2.3 "$version")
[[ $rechecked == "$version" ]]
reject select_website_version v1.2.4 v1.2.3 "$version"
reject select_website_version v1.2.4 '' "$version"
reject select_website_version v1.2.3-rc.1
reject select_website_version v01.2.3
reject select_website_version ''

sha=0123456789abcdef0123456789abcdef01234567
other=abcdef0123456789abcdef0123456789abcdef01
verify_website_commit "$sha" "$sha" "$sha"
reject verify_website_commit "$sha" "$other"
reject verify_website_commit "$sha" '' "$other"
reject verify_website_commit ''
