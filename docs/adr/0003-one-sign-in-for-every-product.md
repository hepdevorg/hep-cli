# ADR 0003: one sign-in for every product

Status: proposed (2026-11-25). Amends [ADR 0002](0002-gateway-login-mode.md) decisions 2 and 4.
File storage needs no opt-in since 2026-12-09 (ADR 0001 §4).
Amended 2026-12-14: the Suite MCP is removed (hepdevorg/planning#370); hepos MCP Gateway replaces
it. The Suite audience and `hep install suite` described below no longer exist.
Sources: accounts ADR 0014 (one device sign-in for several products) and its "The `hep` CLI's
obligations", accounts ADR 0013 (harness sign-in sessions).

## Context

ADR 0002 gave hep a sign-in of its own as the harness client `hep-gateway`, for one product
(hepos Gateway, audience `hepg-data`). hep now also runs the stdio servers of hepos MCP Gateway
and the Suite MCP router, and installs from hepos Registry. A harness client is for one
product, so each would need its own approval, refresh-token family and console row. hepaccount's
device client `hep` (accounts ADR 0014) grants several products from one approval: one device
session, one rotating refresh token, and one access token per audience, minted with RFC 8707
`resource`.

## Decisions

1. **`hep login` and `hep logout` replace `hep gateway login|logout`.** There is one sign-in per
   environment, as the device client `hep`. Plain `hep login` reuses the sign-in while
   hepos Accounts accepts it. `hep login --replace` starts a new approval to change
   account, workspace or product grants. Device authorization asks for
   `openid profile email` and names no resource: the approval decides the products. The issuer
   enforces a 168-hour idle limit and a 720-hour absolute limit for this human credential.

2. **Every redemption and refresh names one audience.** hep's audiences, in the issuer's registry
   order, are `hepg-data`, the Suite MCP origin (`https://mcp.os.qa.hepinfra.dev` on QA), `hepm-data`,
   `heps-api`, `hepw-api`, `hept-api`, `hepa-api`, `hepf-api`, `hepy-api` and `brains-api`. Redemption tries
   them in that order: `invalid_target` leaves the code unredeemed, so hep tries the next and
   fails only when none is granted. A successful redemption establishes the sign-in; hep mints
   for each other audience only when a command needs the token.

3. **One stored sign-in, one cached token per audience.** The sign-in (refresh token, who, which
   workspace, which audiences are granted, an ID) is the secret `session-<env>`, where `<env>`
   is the host-scoped credential name (ADR 0001 §5). Each audience's last access token is
   `session-<env>-<product>`, bound to the sign-in's ID, so no secret
   outgrows the macOS keychain and no token of an earlier sign-in is handed out.

4. **One lock around every read-modify-write.** Minting, `hep login`'s swap and `hep logout`
   hold `session-<env>.lock` (an exclusive OS file lock, ADR 0002 decision 4). Minting reads the
   stored sign-in and its cached token again after taking the lock, so concurrent helpers present
   each refresh token once. The rotated refresh token is stored before the access token is handed
   out.

5. **`invalid_target` is a product outside the sign-in.** hep rotates nothing, records the
   audience as not granted (later requests are answered without asking), keeps serving the other
   audiences, and tells the person to run `hep login --replace` once the product is turned on.
   `invalid_grant` ends the sign-in: hep deletes it.

6. **A new sign-in revokes the one it replaces** (`/oauth/revoke`), while holding the lock. One
   the issuer does not confirm is recorded first in its own secret (`session-<env>-revoke`, with
   its issuer and sign-in ID), so ending the active sign-in never drops it, and revoked again
   under the lock at the next mint (one 3-second budget for all), login or logout (after the
   active sign-in); only to its own issuer, and never while it is still the active sign-in (its
   replacement was not stored). A credential store that does not answer may be locked: login
   then refuses, unless hep never kept the sign-in or the list
   there (no `session-<env>.keyring` or `session-<env>-revoke.keyring` marker, each made durable
   (and its directory synced) before any keychain write of its secret, which goes to the private
   file instead when the keychain did not answer first, and removed only once the keychain
   answers that it holds no such secret; a marker found in place is synced again, once per
   process, before the first keychain write behind it, and a marker that cannot be made durable
   sends a rotated refresh token to the private file, so it is never lost, and fails any other
   save). A private file renamed into place whose
   directory then fails to sync is saved (it is the copy hep reads), not a failed write.

7. **Products choose the credential with `--auth`.** `hep gateway token --auth login` serves the
   Gateway's `hepg-data` tokens; `hep install hepm` defaults to `--auth login`, and its harness
   configurations run `hep mcp serve --auth login`, which mints `hepm-data` tokens (with `mcp`)
   and mints a token it has not sent after a 401. `hep install registry` defaults to
   `--auth login` too: its catalogue requests (`GET /v1/agents`, `/v1/skills`) and the pinned
   tools' git (`http.<git origin>/.extraHeader`, only in their environment) carry `heps-api`
   tokens, one minted before each tool runs, and a catalogue request the Registry refuses (401)
   is sent once more with a token not sent before. Every token of one install comes from the
   sign-in it began on (the Registry picks the workspace from the bearer): once the stored
   sign-in changes, nothing more is sent and the install stops. A dry run is read-only: it
   sends only a cached token and never refreshes, stores or deletes the sign-in. The Registry
   writes no harness configuration that reaches it later (agents and skills are files), so
   nothing outlives the install with a token in it, and no path needs a key; hep never reads
   the key from heps' `GET /v1/client-env`, which answers a token-authenticated request with a
   placeholder. Key mode keeps each product's own console key: the account API refuses `hep`
   tokens.

   Todo, Approvals, Publish and Brain use their own audience from the same human sign-in unless a
   scoped workspace key takes precedence. Brain's project-bound render credential is only for
   `sync --check`. A fresh sign-in requirement is met by signing in again with `hep login --replace`,
   never by refreshing the token. Human Chat uses its own audience, verifies the
   selected workspace with the API on each command, and has no key mode. Chat device seats
   keep the separate `hepy-device` client and credential; human login and logout do not touch them.

8. **One MCP server, one sign-in.** hepm binds an MCP session to the bearer that opened it. Under
   a token rotated within the same sign-in the bridge reopens the session first (initialize,
   initialized) and never resumes the old session's streams. Once the server accepted a
   resource subscription (with a result), or while one is in flight, the session is never
   reopened; a subscription sent while a reopen runs is not sent. One atomic state word fences
   the two (a subscription starts only with no reopen running, a reopen only with no
   subscription held or in flight). Replaying subscriptions could wedge on a resource the new
   session refuses, so instead the request gets the restart error (on a context of its own)
   and the server stops, and the harness starts it again and subscribes anew. A token of
   another sign-in (a new `hep login`, perhaps to another
   workspace, or another key) is never sent: the request is answered with an error and the
   server stops, so the harness starts it again.

## Consequences

- The issuer and resource servers must register and accept client `hep` for each granted audience
  before the CLI is rolled out. This does not override the workspace's product activation,
  consent or the resource server's authorization checks.
- Earlier Gateway and dedicated Todo, Approvals, Publish, Chat and Brain human credentials are no
  longer read; no migration. Signing in does not change scoped workspace keys. Changing
  the QA hosts requires fresh credentials for that environment (ADR 0001 §5).
- `hep install suite` runs the Suite MCP router's stdio server (`hep mcp serve --server suite
  --auth login`) on the same sign-in, minting for the Suite's origin as its audience. The Suite
  takes only a person's token, so it has no key mode; `uninstall suite --logout` has no key to
  delete and signs hep out by the same rule.
- `hep status` shows each install's auth mode, and the sign-in its login-mode installs use;
  `uninstall hepm|registry --logout` deletes the product's key and signs hep out once no install
  of any product still uses its sign-in.
