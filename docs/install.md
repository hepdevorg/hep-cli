# Install hep without Homebrew

`hep` runs on macOS and Linux (arm64 and amd64). Download stable binaries and the installer from [hep-cli Releases][latest]. You don't need a GitHub account.

## Shell installer

Download and review the installer before running it:

```sh
curl -q --proto '=https' --proto-redir '=https' -fsSL \
  https://github.com/hepdevorg/hep-cli/releases/latest/download/install.sh -o install.sh
sh install.sh
```

The installer verifies the binary against `SHA256SUMS` and puts it in `$HOME/.local/bin`. To use another directory, set `HEP_INSTALL_DIR` to an absolute path. To pin a version, download `install.sh` from that release and pass the tag to the script, for example `sh install.sh v0.1.2`.

## Manual download

From [the latest release][latest], download `SHA256SUMS` and the `hep_<tag>_<os>_<arch>` binary into the same directory. Use `darwin` for macOS or `linux` for Linux, and `arm64` for Apple Silicon and other ARM64 systems or `amd64` for 64-bit Intel/AMD.

From your download directory, set `asset` to the exact filename you downloaded:

```sh
asset=hep_v0.1.2_darwin_arm64  # Replace with your download's filename.
awk -v asset="$asset" '$2 == asset' SHA256SUMS > "$asset.sha256"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum -c "$asset.sha256"
else
  shasum -a 256 -c "$asset.sha256"
fi && mkdir -p "$HOME/.local/bin" && install -m 0755 "$asset" "$HOME/.local/bin/hep"
```

The macOS binaries are not notarized. If macOS blocks a binary downloaded in your browser, use the shell installer or [Homebrew](../README.md#install).

After either method, add the install directory to your `PATH` and run `hep version`. Then [sign in and choose your workspace](../README.md#getting-started).

Binaries and installers for v0.1.0 and v0.1.1 remain in the [Homebrew tap release archive][archive].

[latest]: https://github.com/hepdevorg/hep-cli/releases/latest
[archive]: https://github.com/hepdevorg/homebrew-hep/releases
