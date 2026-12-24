# hepos MCP Gateway (hepm)

[Command reference](../commands.md)

```sh
hep install hepm --env qa --harness omp,claude-code,codex,opencode --yes      # on hep's sign-in
hep install hepm --env qa --auth key --harness omp --yes --key-stdin < key.txt  # with a key
hep uninstall hepm --env qa            # keeps hepm's key and hep's sign-in
hep uninstall hepm --env qa --logout   # also deletes the key (refused while another harness still has hepm) and signs hep out once nothing uses its sign-in
```

hepm serves your workspace's third-party MCP servers as one MCP server
(`https://gw.mcp.qa.hep.dev/` on QA). `hep install hepm` adds it to each harness with an MCP client
as a stdio server named `hepm-qa` (`hepm` on prod) that runs `hep mcp serve --env qa --server
hepm --auth login` (or `--auth key`) by hep's absolute path:

| Harness | Where |
|---|---|
| omp | `<agent dir>/mcp.json` `mcpServers.hepm-qa` (with `cwd` your home, so one process serves every project) |
| Codex | `$CODEX_HOME/config.toml` `[mcp_servers.hepm-qa]` |
| OpenCode | `opencode.json` `mcp.hepm-qa` (`"type": "local"`) |
| Pi (1.5.2 and later) | `<agent dir>/mcp.json` (`~/.pi/agent`, or `$PI_CODING_AGENT_DIR`) `mcpServers.hepm-qa`, as `pi mcp add` writes it |

Claude Code, [Copilot CLI](setup.md#github-copilot-cli) and [Cursor CLI](setup.md#cursor-cli) get hepm from the hepos
plugin instead, and [Hermes and OpenClaw](setup.md#hermes-agent-and-openclaw) add it with their own commands:
`hep install hepm` skips them with a note, and `hep uninstall hepm --harness claude-code` still
removes a server an earlier hep added.

`hep mcp serve` bridges the harness's MCP messages (stdin and stdout) to hepm's Streamable HTTP
endpoint and adds the credential its configuration names. In login mode (the default) that is a
`hepm-data` access token minted from hep's sign-in (`hep login`; installing in a terminal
without one signs in), renewed before it expires and after hepm refuses one (concurrent
refusals renew once). hepm binds an MCP session to the token that opened it, so under a renewed
token of the same sign-in the server first reopens the session with the harness's own
`initialize`; a stream of the old session is not resumed, and once the session holds a
resource subscription (or one is in flight, or one comes in while it reopens) it is not
reopened: the request gets an error, the server stops, and the harness starts it again and
subscribes anew. After `hep workspaces use` changes workspaces or `hep login --replace`
replaces the sign-in, the server answers the next request with an error and stops. The harness
starts it again under the new selection. If hepos MCP Gateway access is denied, check product
activation and your workspace role, then retry. In key mode it is
a scoped workspace key (`hep_…`), stored as `hepm-<env>` (the Gateway's is `gateway-<env>`):
`hep install hepm --auth key` asks for it (make one in Accounts → Workspace → API keys) or
reads it with `--key-stdin`. A stored `hep-v1-` key is refused, not sent. The credential stays
in that process's memory and is never in a
configuration file, an argument or its log, which names only methods and HTTP statuses. Files
are backed up and restored as for the
Gateway; the Gateway's and hepm's values share Codex's `config.toml` and each uninstall removes
only its own. hep writes Claude Code's `.claude.json` only while holding Claude Code's own lock
(`.claude.json.lock`, as Claude Code does, refreshed while hep holds it and checked again right
before the file is replaced), so neither overwrites the other's change; when Claude Code keeps
that lock for 10 s, or the lock changes under hep, hep gives up without writing. A lock nobody
has refreshed for 10 s is never broken: hep stops and asks you to quit Claude Code and remove the
empty `.claude.json.lock` directory.

hep no longer has the retired hepos Suite MCP (`suite`); hepos MCP Gateway replaces it, and `hep
uninstall suite` no longer exists. An install of it made by an earlier hep stays in hep's install
manifest, where `hep status` ignores it and it keeps nothing signed in, while each harness's
`suite-qa` server (`suite` on prod) fails to start until you remove it from that harness's MCP
configuration by hand (omp `mcp.json`, Claude Code `.claude.json`, Codex `config.toml`, OpenCode
and Pi configuration).

`hep install hepm --dry-run` and `hep uninstall hepm --dry-run` print the changes as a diff and
write nothing. `hep uninstall hepm --force` restores the values hep manages even if you changed them
since hep wrote them. `--omp-profile NAME` (repeatable; `default` is the default profile) removes
hepm from only those omp profiles instead of every one; without `--harness` it touches only omp, and
with `--harness` the list must include `omp`.
