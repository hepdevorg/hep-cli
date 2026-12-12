#!/bin/sh
set -eu

version=$1
notary_log=${2-}
dist=.local/goreleaser
extras=.local/goreleaser-assets
sums=$dist/SHA256SUMS
cask=$dist/homebrew/Casks/hep.rb

binary_path() {
    platform=${1#"hep_${version}_"}
    case $platform in
        *_amd64) level=v1 ;;
        *_arm64) level=v8.0 ;;
        *) return 1 ;;
    esac
    printf '%s/hep_%s_%s/hep\n' "$dist" "$platform" "$level"
}

checksum() {
    awk -v name="$1" '$2 == name { seen++; print $1 } END { if (seen != 1) exit 1 }' "$sums"
}

if [ -n "$notary_log" ]; then
    # GoReleaser v2.20.6 can exit successfully after an Apple notarization timeout.
    for arch in amd64 arm64; do
        binary=$(binary_path "hep_${version}_darwin_$arch")
        if ! awk -v binary="binary=$binary" '
            $2 == "notarized" && $3 == binary { accepted = 1 }
            END { if (!accepted) exit 1 }
        ' "$notary_log"; then
            printf 'Apple notarization was not confirmed for %s\n' "$binary" >&2
            exit 1
        fi
    done
fi

for os in linux darwin; do
    for arch in amd64 arm64; do
        asset=hep_${version}_${os}_${arch}
        binary=$(binary_path "$asset")
        test -x "$binary"
        test "$(tar -tzf "$dist/$asset.tar.gz")" = hep
        tar -xOzf "$dist/$asset.tar.gz" hep | cmp - "$binary"
        checksum "$asset" >/dev/null
        hash=$(checksum "$asset.tar.gz")
        grep -F "sha256 \"$hash\"" "$cask" >/dev/null
        grep -F "https://github.com/hepdevorg/homebrew-hep/releases/download/v#{version}/hep_v#{version}_${os}_${arch}.tar.gz" "$cask" >/dev/null
    done
done
checksum install.sh >/dev/null
checksum GOVERSION >/dev/null

staged_sums=$(mktemp "$extras/SHA256SUMS.XXXXXX")
trap 'rm -f "$staged_sums"' EXIT
cp "$sums" "$staged_sums"
mv -f "$staged_sums" "$extras/SHA256SUMS"
go run ./harness/cmd/omp-chat-release check harness "$extras"

checksums=$(
    while read -r hash file; do
        case $file in
            GOVERSION|omp-chat*.ts) path=$extras/$file ;;
            install.sh) path=scripts/$file ;;
            *.tar.gz) path=$dist/$file ;;
            *) path=$(binary_path "$file") || exit 1 ;;
        esac
        printf '%s  %s\n' "$hash" "$path"
    done < "$sums"
)
if command -v sha256sum >/dev/null 2>&1; then
    printf '%s\n' "$checksums" | sha256sum -c -
else
    printf '%s\n' "$checksums" | shasum -a 256 -c -
fi
