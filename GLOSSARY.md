# Glossary

The terms of the hep command. Code, flags and documents use these names.

| Term | Meaning |
|---|---|
| **Exit code** | The process status a command ends with, from the fixed contract in ADR 0001 (`ok`, `failure`, `usage`, `not_found`, `conflict`, `auth`, `blocked`, `waiting`, `rejected`, `stale_capture`, `interrupted`). |
| **Credential store** | Where hep keeps secrets: the OS credential store (service `hep`), or, when that is unavailable, private mode-0600 files in `~/.config/hep/credentials` (keys) and `~/.local/state/hep/session/credentials` and `~/.local/state/hep/chat-device/credentials` (the sign-in and the Chat device seat). |
| **Environment** (`--env`) | A compiled-in profile of hepos hosts: `qa` or `prod`. |
| **QA build** | An internal pre-release build of `hep` (`v0.x.y-qa.N`) handed to founders before the first public release. |
| **Login mode** (`--auth login`, the default) | Each harness signs in to hepos itself: through the harness extension or plugin (omp, Pi, OpenCode), natively (Codex 0.166 and later), or through hep's sign-in (Claude Code, older Codex, `hep mcp serve`). `hep install registry` reaches the Registry on hep's sign-in too. No key and no token in any configuration file ([ADR 0002](docs/adr/0002-gateway-login-mode.md), [ADR 0003](docs/adr/0003-one-sign-in-for-every-product.md)). |
| **Key mode** (`--auth key`) | A product uses a scoped workspace key issued in Accounts instead of a human sign-in. `hep key store` saves a local copy for Todo, Approvals, Publish or Brain ([ADR 0005](docs/adr/0005-scoped-workspace-keys.md)). |
| **hep's sign-in** | The human identity shared across terminals in one environment, independent of workspace membership and product access. It is separate from workspace keys, harness sign-ins and hepos Chat device enrollment ([ADR 0003](docs/adr/0003-one-sign-in-for-every-product.md)). |
| **Selected workspace** | The workspace used by human commands across those terminals. Changing it does not change the signed-in person or grant access. |
| **Audience** | The product API or resource an access token is meant for. hep obtains a separate token for each audience it needs. |
| **Run on your own connection** (run grant) | A Brain dream run an owner or admin allows on one of their personal hepos Gateway connections, for one model and up to a cap, with `hep brain dream-run --scope`. The permission is an Accounts run grant; `hep brain dream-stop` withdraws it ([ADR 0007](docs/adr/0007-dream-runs-on-your-own-connection.md)). |
| **Harness extension** (omp, Pi) / **plugin** (OpenCode) | The hepos TypeScript module released inside `hep` and installed as `hepos-gateway-<provider>/` (`index.ts`, `gateway.ts`, `profile.json`); it signs the harness in and lists the gateway's models. |
| **hepos plugin** (Claude Code) | The `hep@hepos` (prod) or `hep-qa@hepos` (QA) plugin from the `hepos` marketplace (`hepdevorg/hep-plugin`); it brings hepos MCP Gateway (signed in by Claude Code itself), Brain and the hepos skills. `hep install gateway --harness claude-code` registers and enables it; it never writes settings itself ([ADR 0006](https://github.com/hepdevorg/hep-cli/pull/121)). |
| **Mapped model** | A gateway model one of Claude Code's aliases runs on: `opus`, `sonnet`, `haiku` (`ANTHROPIC_DEFAULT_*_MODEL`) or the default (`ANTHROPIC_DEFAULT_MODEL`). Every other workspace model is a picker row (`modelPicker`). |
| **Direct session** (Claude Code) | `hep claude --direct`: a Claude Code session on the person's own claude.ai login and Anthropic's models, started with `--settings hep-direct.settings.json`, which overrides every Gateway value a Claude Code install wrote. Plain `claude` stays on the Gateway. |
| **Model refresh** | `hep install gateway --harness claude-code --models-only`: rewrites only the mapped models and picker rows from the gateway's current listing. |
| **omp profile** | One of omp's separate configurations: the default one (`~/.omp/agent`) or a named one (`~/.omp/profiles/<name>/agent`), run with `omp --profile <name>`. hep installs into each apart (`--omp-profile`, [ADR 0004](docs/adr/0004-install-per-omp-profile.md)). |
| **Install target** | Where one install goes: a harness, or for omp one profile (`omp:<profile>`); the manifest keeps one install per product, environment and target (`<product>/<env>/<target>`). |
| **Status file** | `~/.config/hep/gateway/sessions/<harness>-<env>-<hash of the extension dir>.json`: what a harness extension last reported about its sign-in and `/v1/models` check, without tokens; `hep status` shows it as such. |
| **Capture bundle** | A directory with `manifest.json` (a `hepa.manifest/v1` document) and its artifacts under `artifacts/sha256/<hex>`; `hep approvals capture` writes it and `hep approvals propose` submits it. |
| **Build proof** | A preview server's claim about which repository commit its build represents. |
| **Revision** | The SHA-256 of a manifest's canonical form (RFC 8785); one submission of a proposal. Binding a policy (`--policy`) changes the manifest, so it makes a new revision. |
| **Covered paths** | The repository paths a revision's approval is bound to, each with its git tree at the capture commit. |
| **Stale capture** | An approved revision whose covered paths' tree entries at the local `HEAD` differ from those at the capture commit, or cannot be compared (capture commit not fetched); `hep approvals check` and `wait` exit 9 (`stale_capture`), as Approvals' GitHub check refuses the pull request. |
