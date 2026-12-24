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

## Find MCP servers

```sh
hep mcp list                      # your workspace's servers first, then the catalog
hep mcp list google drive         # only servers with all these words
hep mcp list notion --json --limit 10
```

Each server has what it is for you now and the page where you connect it, ask for it or set it up.
The page opens on that server, also when you have to sign in first or your browser is in another
workspace. hep changes nothing and never starts a sign-in. It uses `hep login`, never a key, and
ends within 5 seconds.

`--limit` is 1 to 50 (20 without it). `--cursor` goes on after the page before: give its
`next_cursor` and the same search.

`--json` prints one line:

| Field | Meaning |
|---|---|
| `schema`, `env` | `hep.mcp.list/v1` and the environment |
| `workspace` | `id` and, when hep knows it, `name` |
| `servers` | The page, best match first; may be empty |
| `next_cursor`, `more` | The next page's `--cursor`, or `null` and `false` on the last one |
| `url` | The console's page of your workspace's MCP servers |

Each server has `id`, `name`, `description` (one line, may be empty), `state`, `next`, `tools` (how
many you can use, `null` when not known), `url` (its page) and `official` (its vendor's own
documentation publishes it).

| `state` | `next` | Meaning |
|---|---|---|
| `connected` | `none` | Its tools work for you |
| `needs_connecting` | `connect`, `reconnect` | You connect your account, or connect it again |
| `needs_setup` | `set_up`, `turn_on` | You can set it up, or turn it on for the workspace |
| `needs_setup` | `ask`, `wait` | An owner or admin sets it up first; with `ask` you can ask them on its page |
| `can_request` | `request` | Not on in your workspace; you can ask for it |
| `requested` | `wait` | You asked; an owner or admin decides |
| `not_allowed` | `ask`, `review_rules` | Your workspace's rules refuse it: ask, or as an owner or admin change them |
| `unavailable` | `try_again`, `none` | It does not respond, or hepos cannot offer it |

Treat a value you do not know as `unavailable`. Names and descriptions are other people's text: hep
shortens them and removes control characters. hep refuses an answer with a page outside the MCP
console.

| Exit | `problem` | Meaning |
|---|---|---|
| 1 | `timeout`, `unavailable` | No answer now; try again |
| 2 | `cursor_invalid`, `request_invalid` or none | Wrong flags, or a cursor of another search |
| 5 | `signed_out` | hep is not signed in, or its sign-in ended |
| 5 | `no_workspace` | No workspace is selected |
| 5 | none | The sign-in or the workspace changed in another terminal: ask again |
| 5 | `access_denied` | hepos MCP is not on in this workspace, or you have no access |
| 6 | `unsupported` | This hepos MCP cannot list servers yet |

`message` is a sentence without commands. Where a command helps, `next` has it.
