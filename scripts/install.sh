#!/bin/sh
set -eu

fail() {
    printf 'hep install: %s\n' "$*" >&2
    exit 1
}

fetch() {
    curl -q --proto '=https' --proto-redir '=https' --tlsv1.2 -fsSL "$@"
}

main() {
    [ "$#" -le 1 ] || fail 'usage: install.sh [vMAJOR.MINOR.PATCH]'
    base=https://github.com/hepdevorg/homebrew-hep/releases
    bin_dir=${HEP_INSTALL_DIR:-"$HOME/.local/bin"}
    case $bin_dir in
        /*) ;;
        *) fail 'HEP_INSTALL_DIR must be an absolute path' ;;
    esac

    case $(uname -s) in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail 'unsupported operating system (expected Linux or macOS)' ;;
    esac
    case $(uname -m) in
        x86_64|amd64) arch=amd64 ;;
        arm64|aarch64) arch=arm64 ;;
        *) fail 'unsupported architecture (expected amd64 or arm64)' ;;
    esac

    if [ "$#" -eq 1 ]; then
        tag=$1
    else
        url=$(fetch -o /dev/null -w '%{url_effective}' "$base/latest") || fail 'could not find the latest release'
        case $url in
            "$base/tag/"*) tag=${url#"$base/tag/"} ;;
            *) fail 'could not find the latest release' ;;
        esac
    fi
    pattern='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
    printf '%s\n' "$tag" | grep -Eq "$pattern" || fail 'expected a release tag such as v1.2.3'
    case $tag in
        *[!v0-9.]*) fail 'expected a release tag such as v1.2.3' ;;
    esac

    mkdir -p "$bin_dir"
    [ ! -d "$bin_dir/hep" ] || fail 'installation target is a directory'
    stage=$(mktemp -d "$bin_dir/.hep-install.XXXXXX")
    trap 'rm -rf "$stage"' EXIT
    trap 'exit 1' HUP INT TERM

    asset=hep_${tag}_${os}_${arch}
    fetch -o "$stage/SHA256SUMS" "$base/download/$tag/SHA256SUMS" || fail 'could not download SHA256SUMS'
    expected=$(awk -v asset="$asset" '
        $2 == asset && NF == 2 { count++; sum = $1 }
        END { if (count != 1 || length(sum) != 64 || sum ~ /[^0-9a-f]/) exit 1; print sum }
    ' "$stage/SHA256SUMS") || fail "missing or invalid checksum for $asset"
    fetch -o "$stage/hep" "$base/download/$tag/$asset" || fail "could not download $asset"

    if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum < "$stage/hep")
    elif command -v shasum >/dev/null 2>&1; then
        actual=$(shasum -a 256 < "$stage/hep")
    else
        fail 'sha256sum or shasum is required'
    fi
    [ "${actual%% *}" = "$expected" ] || fail "checksum mismatch for $asset"
    chmod 0755 "$stage/hep"
    mv -f "$stage/hep" "$bin_dir/hep"
    printf 'Installed hep %s at %s\n' "$tag" "$bin_dir/hep"
}

main "$@"
