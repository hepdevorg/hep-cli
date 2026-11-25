# Glossary

The terms of the hep command. Code, flags and documents use these names.

| Term | Meaning |
|---|---|
| **Exit code** | The process status a command ends with, from the fixed contract in ADR 0001 (`ok`, `failure`, `usage`, `not_found`, `conflict`, `auth`, `blocked`, `waiting`, `interrupted`). |
| **Credential store** | Where hep keeps secrets: the OS credential store (service `hep`), or the opted-in private file fallback in `~/.config/hep/credentials`. |
| **Environment** (`--env`) | A compiled-in profile of hepos hosts: `qa` or `prod`. |
| **QA build** | An internal pre-release build of `hep` (`v0.x.y-qa.N`) handed to founders before the first public release. |
| **Login mode** (`--auth login`, the default) | Each harness signs in to hepos itself: through the harness extension or plugin (omp, Pi, OpenCode), natively (Codex 0.166 and later), or through hep's sign-in (Claude Code, older Codex). No key and no token in any configuration file ([ADR 0002](docs/adr/0002-gateway-login-mode.md)). |
| **Key mode** (`--auth key`) | Harnesses use a `hep-v1-` workspace key, kept in the credential store and handed out by `hep gateway token` (OpenCode: a private key file). |
| **hep's sign-in** | hep's own hepos session (client `hep-gateway`) from `hep gateway login`, stored as `gateway-<env>-session` in the credential store; `hep gateway token` hands its short-lived access tokens to Claude Code and to Codex before 0.166. |
| **Harness extension** (omp, Pi) / **plugin** (OpenCode) | The hepos TypeScript module released inside `hep` and installed as `hepos-gateway-<provider>/` (`index.ts`, `gateway.ts`, `profile.json`); it signs the harness in and lists the gateway's models. |
| **Status file** | `~/.config/hep/gateway/sessions/<harness>-<env>-<hash of the extension dir>.json`: what a harness extension last reported about its sign-in and `/v1/models` check, without tokens; `hep gateway status` shows it as such. |
