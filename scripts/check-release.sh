#!/bin/sh
set -eu

version=$1
dist=.local/goreleaser
extras=.local/goreleaser-assets
sums=$dist/SHA256SUMS

if [ "${2-}" = --require-reference ]; then
    cmp "${HEP_RELEASE_REFERENCE:?Missing reproducible release checksum reference}" "$sums"
fi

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

staged_sums=$(mktemp "$extras/SHA256SUMS.XXXXXX")
trap 'rm -f "$staged_sums" "${formula:-}"' EXIT
formula=$(mktemp "$dist/hep.rb.XXXXXX")
{
    cat <<EOF
class Hep < Formula
  desc "Command-line client for hepos products"
  homepage "https://github.com/hepdevorg/homebrew-hep"
  version "${version#v}"
EOF
    for os in linux darwin; do
        case $os in
            linux) platform=linux ;;
            darwin) platform=macos ;;
        esac
        printf '\n  on_%s do\n' "$platform"
        for arch in amd64 arm64; do
            case $arch in
                amd64) cpu=intel ;;
                arm64) cpu=arm ;;
            esac
            asset=hep_${version}_${os}_${arch}
            binary=$(binary_path "$asset")
            test -x "$binary"
            test "$(tar -tzf "$dist/$asset.tar.gz")" = hep
            tar -xOzf "$dist/$asset.tar.gz" hep | cmp - "$binary"
            checksum "$asset" >/dev/null
            hash=$(checksum "$asset.tar.gz")
            printf '    on_%s do\n' "$cpu"
            printf '      url "https://github.com/hepdevorg/homebrew-hep/releases/download/%s/%s.tar.gz"\n' "$version" "$asset"
            printf '      sha256 "%s"\n    end\n' "$hash"
        done
        printf '  end\n'
    done
    cat <<'EOF'

  def install
    bin.install "hep"
  end
end
EOF
} > "$formula"
checksum install.sh >/dev/null
checksum GOVERSION >/dev/null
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
mv -f "$formula" "$dist/hep.rb"
