#!/bin/sh
set -eu

repo=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

export FIXTURE="$work/fixture"
export HOME="$work/home"
export PATH="$work/tools:$PATH"
unset HEP_INSTALL_DIR
mkdir -p "$FIXTURE" "$HOME" "$work/tools"

cat > "$work/tools/uname" <<'EOF'
#!/bin/sh
case $1 in
    -s) printf '%s\n' "${TEST_OS:-Linux}" ;;
    -m) printf '%s\n' "${TEST_ARCH:-x86_64}" ;;
    *) exit 2 ;;
esac
EOF
cat > "$work/tools/curl" <<'EOF'
#!/bin/sh
set -eu
out=
while [ "$#" -gt 1 ]; do
    if [ "$1" = -o ]; then out=$2; shift; fi
    shift
done
base=https://github.com/hepdevorg/homebrew-hep/releases
url=$1
printf '%s\n' "$url" >> "$FIXTURE/requests"
case $url in
    "$base/latest") printf '%s' "$base/tag/v1.2.3" ;;
    "$base/download/v1.2.3/"*)
        file=${url##*/}
        cp "$FIXTURE/$file" "$out" ;;
    *) exit 2 ;;
esac
EOF
chmod +x "$work/tools/uname" "$work/tools/curl"

linux=hep_v1.2.3_linux_amd64
mac=hep_v1.2.3_darwin_arm64
printf '%s\n' '#!/bin/sh' 'echo "linux v1.2.3"' > "$FIXTURE/$linux"
printf '%s\n' '#!/bin/sh' 'echo "mac v1.2.3"' > "$FIXTURE/$mac"
(
    cd "$FIXTURE"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$linux" "$mac"
    else
        shasum -a 256 "$linux" "$mac"
    fi
) > "$FIXTURE/SHA256SUMS"
cp "$FIXTURE/SHA256SUMS" "$work/checksums"

run_install() {
    sh "$repo/scripts/install.sh" "$@"
}

refuses() {
    reason=$1
    shift
    if run_install "$@" > "$work/log" 2>&1; then
        printf 'Installer unexpectedly succeeded: %s\n' "$reason" >&2
        exit 1
    fi
    grep -F "$reason" "$work/log" >/dev/null || { cat "$work/log" >&2; exit 1; }
}

run_install
[ "$("$HOME/.local/bin/hep")" = 'linux v1.2.3' ]
grep -Fx 'https://github.com/hepdevorg/homebrew-hep/releases/latest' "$FIXTURE/requests"

export HEP_INSTALL_DIR="$work/custom bin" TEST_OS=Darwin TEST_ARCH=arm64
: > "$FIXTURE/requests"
run_install v1.2.3
[ "$("$HEP_INSTALL_DIR/hep")" = 'mac v1.2.3' ]
[ "$(wc -l < "$FIXTURE/requests" | tr -d ' ')" = 2 ]

printf 'corrupt\n' >> "$FIXTURE/$mac"
refuses 'checksum mismatch' v1.2.3
[ "$("$HEP_INSTALL_DIR/hep")" = 'mac v1.2.3' ]
cat "$work/checksums" >> "$FIXTURE/SHA256SUMS"
refuses 'missing or invalid checksum' v1.2.3
cp "$work/checksums" "$FIXTURE/SHA256SUMS"
rm "$FIXTURE/$mac"
refuses 'could not download' v1.2.3
[ "$("$HEP_INSTALL_DIR/hep")" = 'mac v1.2.3' ]
[ "$(find "$HEP_INSTALL_DIR" -name '.hep-install.*' -print)" = '' ]

: > "$FIXTURE/requests"
refuses 'expected a release tag' '../v1.2.3'
TEST_ARCH=riscv64 refuses 'unsupported architecture' v1.2.3
[ ! -s "$FIXTURE/requests" ]

printf '%s\n' 'Installer checks passed.'
