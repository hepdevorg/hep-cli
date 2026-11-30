# Glossary

The terms of the hep command. Code, flags and documents use these names.

| Term | Meaning |
|---|---|
| **Exit code** | The process status a command ends with, from the fixed contract in ADR 0001 (`ok`, `failure`, `usage`, `not_found`, `conflict`, `auth`, `blocked`, `waiting`, `rejected`, `stale_capture`, `interrupted`). |
| **Credential store** | Where hep keeps secrets: the OS credential store (service `hep`), or the opted-in private file fallback in `~/.config/hep/credentials`. |
| **Environment** (`--env`) | A compiled-in profile of hepos hosts: `qa` or `prod`. |
| **QA build** | An internal pre-release build of `hep` (`v0.x.y-qa.N`) handed to founders before the first public release. |
| **Login mode** (`--auth login`, the default) | Each harness signs in to hepos itself: through the harness extension or plugin (omp, Pi, OpenCode), natively (Codex 0.166 and later), or through hep's sign-in (Claude Code, older Codex, `hep mcp serve`). `hep install registry` reaches the Registry on hep's sign-in too. No key and no token in any configuration file ([ADR 0002](docs/adr/0002-gateway-login-mode.md), [ADR 0003](docs/adr/0003-one-sign-in-for-every-product.md)). |
| **Key mode** (`--auth key`) | Harnesses use a scoped workspace key (`hep_…`, made in Accounts → Workspace → API keys; [ADR 0005](docs/adr/0005-scoped-workspace-keys.md)), a copy kept per product in the credential store and handed out by `hep gateway token` or `hep mcp serve` (OpenCode's Gateway: a private key file); `hep install registry` sends the Registry's copy. `hep login --product todo`, `--product approvals` or `--product publish` with `--auth key` stores one for Todo, Approvals or Publish. |
| **hep's sign-in** | hep's one hepos device sign-in (client `hep`) from `hep login`, stored as `session-<env>` in the credential store; every product that runs on it mints its own short-lived access token from it, one audience at a time ([ADR 0003](docs/adr/0003-one-sign-in-for-every-product.md)). |
| **Audience** | A product hep's sign-in mints tokens for, named by its issuer resource: `hepg-data` (Gateway), the Suite MCP origin, `hepm-data` (hepm), `heps-api` (Registry). A sign-in grants the audiences whose products the approved workspace turned on. |
| **Harness extension** (omp, Pi) / **plugin** (OpenCode) | The hepos TypeScript module released inside `hep` and installed as `hepos-gateway-<provider>/` (`index.ts`, `gateway.ts`, `profile.json`); it signs the harness in and lists the gateway's models. |
| **omp profile** | One of omp's separate configurations: the default one (`~/.omp/agent`) or a named one (`~/.omp/profiles/<name>/agent`), run with `omp --profile <name>`. hep installs into each apart (`--omp-profile`, [ADR 0004](docs/adr/0004-install-per-omp-profile.md)). |
| **Install target** | Where one install goes: a harness, or for omp one profile (`omp:<profile>`); the manifest keeps one install per product, environment and target (`<product>/<env>/<target>`). |
| **Status file** | `~/.config/hep/gateway/sessions/<harness>-<env>-<hash of the extension dir>.json`: what a harness extension last reported about its sign-in and `/v1/models` check, without tokens; `hep status` shows it as such. |
| **Capture bundle** | A directory with `manifest.json` (a `hepa.manifest/v1` document) and its artifacts under `artifacts/sha256/<hex>`; `hep approvals capture` writes it and `hep approvals propose` submits it. |
| **Build proof** | A preview server's claim about which repository commit its build represents. |
| **Revision** | The SHA-256 of a manifest's canonical form (RFC 8785); one submission of a proposal. Binding a policy (`--policy`) changes the manifest, so it makes a new revision. |
| **Covered paths** | The repository paths a revision's approval is bound to, each with its git tree at the capture commit. |
| **Stale capture** | An approved revision whose covered paths' tree entries at the local `HEAD` differ from those at the capture commit, or cannot be compared (capture commit not fetched); `hep approvals check` and `wait` exit 9 (`stale_capture`), as Approvals' GitHub check refuses the pull request. |
