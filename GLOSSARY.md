# Glossary

The terms of the hep command. Code, flags and documents use these names.

| Term | Meaning |
|---|---|
| **Exit code** | The process status a command ends with, from the fixed contract in ADR 0001 (`ok`, `failure`, `usage`, `not_found`, `conflict`, `auth`, `blocked`, `waiting`, `interrupted`). |
| **Credential store** | Where hep keeps secrets: the OS credential store (service `hep`), or the opted-in private file fallback in `~/.config/hep/credentials`. |
| **Environment** (`--env`) | A compiled-in profile of hepos hosts: `qa` or `prod`. |
| **QA build** | An internal pre-release build of `hep` (`v0.x.y-qa.N`) handed to founders before the first public release. |
