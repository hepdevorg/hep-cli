<div align="center">
  <picture>
    <img src="docs/assets/hep-cli-hero.svg" width="720" height="240" alt="">
  </picture>
  <h1>hep</h1>
  <p><strong>The command-line client for hepos</strong></p>
  <p><a href="#install"><strong>Install hep</strong></a> · <a href="#products">Explore products</a> · <a href="#commands">Command reference</a></p>
</div>

Connect your coding assistants to your team's models and tools, or work with hepos products directly from the terminal.

## Install

```sh
brew install hepdevorg/hep/hep
hep version
```

`hep` runs on macOS and Linux (arm64 and amd64). You don't need a GitHub account to install it. Without Homebrew, use the [shell installer][installer] or [download and verify a release binary][download]. To upgrade a Homebrew install, run `brew upgrade hepdevorg/hep/hep`.

## Getting started

Sign in to hepos:

```sh
hep login
```

Open the address `hep` prints in your browser, confirm the device code, and choose an initial workspace if you have one. Run `hep workspaces list` to see your memberships. An asterisk (`*`) marks the selected workspace. To switch, run `hep workspaces use "Team name"`.

Then run `hep overview` to see your Gateway spending, the approvals waiting for you, Brain, open Todo decisions and MCP servers. [Overview](docs/commands/account.md#hep-overview)

## Products

Product access depends on your current workspace membership, role, and which products are enabled. If your admin enables a product, retry the command. You don’t need to sign in again.

### hepos Accounts

hepos Accounts manages sign-in and workspace membership. [`hep login`](docs/commands/account.md#hep-login) signs you in once for all terminals on your OS account. QA and production are separate. Use `hep workspaces use <name-or-id>` to change the workspace for all terminals in that environment, including to a workspace you joined after signing in.

### hepos Gateway

Give your coding assistant access to the AI models your team makes available. Run `hep install` to pick your tools and set them up, or follow the [Gateway setup and sign-in guide](docs/commands/gateway.md#hepos-gateway-login-mode-the-default) for Claude Code, Codex, OpenCode, Pi, omp or [GitHub Copilot CLI](docs/commands/setup.md#github-copilot-cli). hepos models are not in [Grok Build](docs/commands/setup.md#grok-build) yet; it gets hepos's tools and skills. In Claude Code, `hep install --harness claude-code` also maps Opus, Sonnet and Haiku to your workspace's models, lists the others in `/model`, and sets up the hepos plugin, which brings MCP Gateway and Brain. [Claude Code setup](docs/commands/setup.md#claude-code)

Use [`hep byok`](docs/commands/gateway.md#provider-credentials-byok) to check your own provider connections, connect eligible accounts in your browser, or set a workspace API key without putting it on the command line.

### hepos MCP Gateway

Give your coding assistant access to your workspace's approved third-party MCP tools through one connection. `hep install` brings it with the hepos plugin; Cursor CLI, Hermes and OpenClaw install the plugin themselves. [MCP Gateway setup](docs/commands/mcp.md#hepos-mcp-gateway-hepm)

### hepos Registry

Install agents and skills your workspace has approved for your coding assistant. See `hep skills --help` and `hep subagent --help`, or follow the [Registry setup guide](docs/commands/registry.md#hepos-registry-registry).

### hepos Todo

Find work that's ready for you or an agent to pick up. Run `hep todo ready` to list ready tasks without claiming anything. [Todo commands](docs/commands/todo.md#hep-todo)

### hepos Approvals

Ask a reviewer to approve a proposed change, with before-and-after captures tied to the revision. Run `hep approvals --help` to see how to capture, submit, or check a proposal. [Approvals walkthrough](docs/commands/approvals.md#hepos-approvals)

### hepos Flows

Build and run repeatable workflows for your team. Run `hep flows ls` to see your workspace's workflows and their state. [Flows commands](docs/commands/flows.md#hep-flows)

### hepos Chat

Find conversations in your team's repository channels and read or reply from the terminal. Run `hep chat channels list` to see channels you can access. [Chat commands](docs/commands/chat.md#hep-chat)

### hepos Brain

Keep shared decisions and instructions where your team and agents can find them. Use `hep workspaces use <name-or-id>` to select a workspace with hepos Brain enabled, then [select a Brain project for your Git checkout](docs/commands/brain.md#brain-instructions).

### hepos Publish

Share Markdown, HTML, or a folder of files as a document your team can open in a browser. Run `hep publish ls` to see what's already published in your workspace. [Publish commands](docs/commands/publish.md#hep-publish)

## Other hepos products

`hep workspaces list` can show these products when enabled. Neither has a dedicated `hep` command.

### hepos Code Review

Reviews pull requests on GitHub.

### hepos Content

Makes workspace content searchable while respecting who can read it.

## Your own agent conversations

Ask why you decided something, and get what you said, word for word. The first `hep history search` starts a private, encrypted, searchable copy of what you and your assistants said to each other in omp, on this computer only, and says what it reads and how to change or stop that. Each omp profile sees its own conversations. No setup and no hepos account are needed. [History commands](docs/commands/history.md)

## Commands

- [Command reference](docs/commands.md) — options, examples, and setup by product. Run `hep --help` for the commands in your installed version.
- [Development](docs/development.md) — building from source, local checks, and release workflows.
- [Report a problem](https://github.com/hepdevorg/hep-cli/issues/new) — include your OS, the command, and `hep version`. Leave out tokens and device codes.

[installer]: docs/install.md#shell-installer
[download]: docs/install.md#manual-download
