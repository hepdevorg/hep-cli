#!/bin/sh
set -eu

version=$1
formula=.local/goreleaser/hep.rb
repo=repos/hepdevorg/homebrew-hep
export GH_TOKEN="$GITHUB_TOKEN"

test -s "$formula"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
gh release download "$version" --repo hepdevorg/homebrew-hep --pattern SHA256SUMS --output "$tmp/SHA256SUMS"
cmp .local/goreleaser/SHA256SUMS "$tmp/SHA256SUMS"
content=$(base64 < "$formula" | tr -d '\n')
sha=$(gh api "$repo/git/trees/main?recursive=1" --jq '.tree[] | select(.path == "Formula/hep.rb") | .sha')
set -- --method PUT "$repo/contents/Formula/hep.rb" -f branch=main \
    -f "message=Update hep to $version" -f "content=$content"
if [ -n "$sha" ]; then
    set -- "$@" -f "sha=$sha"
fi
gh api "$@" --jq '.content.html_url'
