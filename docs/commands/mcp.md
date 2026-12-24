# hepos MCP Gateway (hepm)

[Command reference](../commands.md)

hepm serves your workspace's third-party MCP servers as one MCP server (`https://gw.mcp.qa.hep.dev/` on QA). Your
tools reach it over HTTP through the hepos plugin, which [hep install](setup.md#hep-install) sets up, and sign in to
it themselves. [Hermes and OpenClaw](setup.md#hermes-agent-and-openclaw) add it with their own commands.

An earlier hep added hepm to omp, Codex, OpenCode, Pi and Claude Code as a stdio server named `hepm-qa` (`hepm` on
prod) that runs `hep mcp serve --env qa --server hepm --auth login` (or `--auth key`). `hep install` removes that
server once the tool has the plugin, and `hep uninstall` removes it too. One you changed stays until `--force`.

`hep install --auth key` covers the models only: the plugin's hepm always uses the tool's own sign-in. Where nobody can
sign in, such as CI, give hepm a [scoped workspace key](account.md) and add the server to the tool's own MCP
configuration yourself, in a tool without the hepos plugin:

```sh
hep key store hepm --env prod --key-stdin < key.txt   # in a terminal, leave out --key-stdin and paste the key
```

```json
{
  "mcpServers": {
    "hepm": {
      "command": "hep",
      "args": ["mcp", "serve", "--env", "prod", "--server", "hepm", "--auth", "key"]
    }
  }
}
```

`mcpServers` is the name in Claude Code, omp and Pi; Codex and OpenCode have their own form. hep keeps no record of
this entry, so `hep install` and `hep uninstall` leave it alone. `hep key remove hepm` deletes the stored key, and so
does `hep uninstall --logout`.

`hep mcp serve` bridges the harness's MCP messages (stdin and stdout) to hepm's Streamable HTTP
endpoint and adds the credential its configuration names. In login mode (the default) that is a
`hepm-data` access token minted from hep's sign-in (`hep login`), renewed before it expires and after hepm refuses one (concurrent
refusals renew once). hepm binds an MCP session to the token that opened it, so under a renewed
token of the same sign-in the server first reopens the session with the harness's own
`initialize`; a stream of the old session is not resumed, and once the session holds a
resource subscription (or one is in flight, or one comes in while it reopens) it is not
reopened: the request gets an error, the server stops, and the harness starts it again and
subscribes anew. After `hep workspaces use` changes workspaces or `hep login --replace`
replaces the sign-in, the server answers the next request with an error and stops. The harness
starts it again under the new selection. If hepos MCP Gateway access is denied, check product
activation and your workspace role, then retry. In key mode it is
a scoped workspace key (`hep_…`), stored as `hepm-<env>` (the Gateway's is `gateway-<env>`).
A stored `hep-v1-` key is refused, not sent. The credential stays
in that process's memory and is never in a
configuration file, an argument or its log, which names only methods and HTTP statuses. Files
are backed up and restored as for the
Gateway. hep writes Claude Code's `.claude.json` only while holding Claude Code's own lock
(`.claude.json.lock`, as Claude Code does, refreshed while hep holds it and checked again right
before the file is replaced), so neither overwrites the other's change; when Claude Code keeps
that lock for 10 s, or the lock changes under hep, hep gives up without writing. A lock nobody
has refreshed for 10 s is never broken: hep stops and asks you to quit Claude Code and remove the
empty `.claude.json.lock` directory.

hep no longer has the retired hepos Suite MCP (`suite`); hepos MCP Gateway replaces it. An install of it made by an earlier hep stays in hep's install
manifest, where `hep status` ignores it and it keeps nothing signed in, while each harness's
`suite-qa` server (`suite` on prod) fails to start until you remove it from that harness's MCP
configuration by hand (omp `mcp.json`, Claude Code `.claude.json`, Codex `config.toml`, OpenCode
and Pi configuration).
