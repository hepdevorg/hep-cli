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

Accept an invitation to your team's hepos workspace, then run:

```sh
hep login
```

Open the address `hep` prints in your browser, confirm the device code, and choose your workspace. To check your selection after signing in, run `hep workspaces list`. An asterisk (`*`) marks the current workspace.

## Products

Your workspace controls which products you can use. If a product isn't available to you, ask your workspace admin and sign in again after access changes.

### hepos Accounts

Accounts manages sign-in and workspace membership for hepos. Use [`hep login`](docs/commands.md#hep-login) to choose the workspace the CLI should use, or `hep workspaces list` to see where you have access.

### hepos Gateway

Give your coding assistant access to the AI models your team makes available. Run `hep install gateway --dry-run` to preview the setup, or follow the [Gateway setup and sign-in guide](docs/commands.md#hepos-gateway-login-mode-the-default) for Claude Code, Codex, OpenCode, Pi, or omp. In Claude Code, `hep install --harness claude-code` also maps Opus, Sonnet and Haiku to your workspace's models, lists the others in `/model`, and sets up the hepos plugin, which brings MCP Gateway and Brain. [Claude Code setup](docs/commands.md#claude-code)

Use [`hep byok`](docs/commands.md#provider-credentials-byok) to check your own provider connections, connect eligible accounts in your browser, or set a workspace API key without putting it on the command line.

### hepos MCP Gateway

Give your coding assistant access to your workspace's approved third-party MCP tools through one connection. Preview the setup with `hep install hepm --dry-run`. Claude Code gets it from the hepos plugin. [MCP Gateway setup](docs/commands.md#hepos-mcp-gateway-hepm)

### hepos Suite MCP

Gives your coding assistant tools from hepos products, rather than third-party MCP servers. If your workspace uses standalone Suite MCP, see [`hep install suite --help`](docs/commands.md#hepos-suite-mcp-suite) for setup options.

### hepos Registry

Install agents and skills your workspace has approved for your coding assistant. See `hep install registry --help` for options, or follow the [Registry setup guide](docs/commands.md#hepos-registry-registry).

### hepos Todo

Find work that's ready for you or an agent to pick up. Run `hep todo ready` to list ready tasks without claiming anything. [Todo commands](docs/commands.md#hep-todo)

### hepos Approvals

Ask a reviewer to approve a proposed change, with before-and-after captures tied to the revision. Run `hep approvals --help` to see how to capture, submit, or check a proposal. [Approvals walkthrough](docs/commands.md#hepos-approvals)

### hepos Flows

Build and run repeatable workflows for your team. Run `hep flows ls` to see your workspace's workflows and their state. [Flows commands](docs/commands.md#hep-flows)

### hepos Chat

Find conversations in your team's repository channels and read or reply from the terminal. Run `hep chat channels list` to see channels you can access. [Chat commands](docs/commands.md#hep-chat)

### hepos Brain

Keep shared decisions and instructions where your team and agents can find them. Use `hep login` to choose a workspace with Brain enabled, then [select a Brain project for your Git checkout](docs/commands.md#brain-instructions).

### hepos Publish

Share Markdown, HTML, or a folder of files as a document your team can open in a browser. Run `hep publish ls` to see what's already published in your workspace. [Publish commands](docs/commands.md#hep-publish)

## Other hepos products

`hep workspaces list` can show these products when enabled. Neither has a dedicated `hep` command.

### hepos Code Review

Reviews pull requests on GitHub.

### hepos Content

Makes workspace content searchable while respecting who can read it.

## Commands

- [Command reference](docs/commands.md) — options, examples, and setup by product. Run `hep --help` for the commands in your installed version.
- [Development](docs/development.md) — building from source, local checks, and release workflows.
- [Report a problem](https://github.com/hepdevorg/hep-cli/issues/new) — include your OS, the command, and `hep version`. Leave out tokens and device codes.

[installer]: docs/install.md#shell-installer
[download]: docs/install.md#manual-download
