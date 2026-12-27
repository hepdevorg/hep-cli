# ADR 0007: workspace keys requested by hep and approved in the browser

Status: proposed (2026-12-21). Needs an Accounts ADR for the key request contract
([planning#449](https://github.com/hepdevorg/planning/issues/449)) and builds on
[planning#334](https://github.com/hepdevorg/planning/issues/334) (the approval page reuses its
name, expiration and permission design). Extends [ADR 0005](0005-scoped-workspace-keys.md)
(whose keys come only from the Accounts console) and [ADR 0001](0001-hep-cli-architecture.md)
§4 (where secrets live).

## Context

Making a key today means opening Accounts → Workspace → API keys, signing in again, choosing
grants, copying the secret shown once and pasting it into `hep key store <product>`. An agent
cannot do any of that, people paste secrets into terminals and chats, and keys end up with more
grants than they need because picking them is tedious.

Agents on the person's own machine need no key: login mode mints short-lived tokens per product
from hep's sign-in ([ADR 0003](0003-one-sign-in-for-every-product.md)). Keys remain the
credential for what a sign-in cannot do:

- give an agent fewer grants than the person's role allows;
- machines that never hold the person's sign-in (CI, remote hosts);
- automation that outlives the sign-in's 720 hours;
- revoking one agent without signing the person out.

A key request is the device grant's shape with a different result: hep starts a request, a
person approves it in a browser that may be on another machine, and hep redeems the outcome.
The sign-in stays: Accounts creates keys only for a freshly authenticated person (accounts ADR
0015), and tying the request to hep's sign-in is what keeps a stranger from sending someone an
approval link and redeeming their key.

## Decisions

### 1. Only hep's sign-in starts a request

`hep key request <product>` needs hep's sign-in for the environment; in a terminal it signs in
first, elsewhere it exits `auth` and names `hep login`. Accounts adds the key request endpoints
to what it accepts from the device client `hep`, which today is reading the person's workspaces
(`hep workspaces`). Its other key management endpoints keep refusing `hep` tokens. Only the
person of that sign-in can approve, and only the hep that asked can redeem.

The request names its workspace: the one the sign-in selected, or another membership with
`--workspace`. It never changes the selection, which every terminal and running `hep mcp serve`
of the OS account shares. The stored key does decide the workspace of its own product's
commands, because a stored key comes before the sign-in (ADR 0005 decision 4). When that is not
the selected workspace, hep says so as it stores the key.

```mermaid
sequenceDiagram
    participant A as Agent or person
    participant H as hep
    participant S as Credential store
    participant ACC as hepos Accounts
    participant B as Browser
    A->>H: hep key request todo
    H->>ACC: create request (sign-in token, workspace, product, grants, name, expiry, SHA-256 of redemption secret)
    ACC-->>H: request ID, approval URL, display code, expires in 10 min
    H->>B: open the approval URL (and print it with the code)
    B->>ACC: fresh sign-in, review, narrow, approve or deny
    loop at the interval
        H->>ACC: redeem (sign-in token, redemption secret)
        ACC-->>H: pending, denied, expired, or the key until acknowledged
    end
    H->>S: store the key beside the request
    H->>ACC: acknowledge (request ID, redemption secret)
    H->>S: put the key under the product
    H-->>A: key ID, name, granted permissions, expiry (never the key)
```

- **Request.** hep sends the workspace, product, grants, name, expiry, and what is asking: its
  version, OS, the device name it already sends at sign-in, and an optional `--for <label>`
  such as the agent's name. It also sends the SHA-256 of 32 random bytes it keeps: the redemption secret,
  the same proof shape as accounts ADR 0020's runner cleanup proof. Grants default to the
  product's minimum (Gateway harnesses: `gateway.read`, `gateway.execute`; Registry:
  `registry.read`, `registry.install`, per ADR 0005 decision 3). `--grant` names others from
  `scopedkey.Lookup`, and hep refuses unknown ones before any request. Grants that are never
  bearer-eligible (`approvals.approve`) are refused by hep and by Accounts.
- **Approval page.** It lives on the Accounts origin. hep opens it only when it is on that
  origin over HTTPS (HTTP for loopback), as for the sign-in page, and only under `hep login`'s
  rule: not over SSH, not on Linux without a graphical session, not with `--no-browser`. hep
  always prints the address and display code, and the page shows the same code. The page names
  the requester, workspace, product and each grant with its description, and requires a fresh
  sign-in.
- **The approver narrows, never widens.** They may rename the key, shorten the expiration
  within #334's limits (no "no expiration" for requested keys) or remove grants, then approve or
  deny. They cannot add a grant the request did not name. Requested keys are personal keys;
  workspace automation keys stay a console decision of owners and admins.
- **Redemption.** hep polls at the interval Accounts gives, sending the sign-in token and the
  redemption secret. The answer is pending, denied, expired, or approved with the key and its
  final metadata (key ID, name, grants, expiry). hep stores the key, then acknowledges it. Until
  then the same sign-in and secret may redeem again, so a lost answer or a killed hep does not
  lose the key; afterwards a redemption is a conflict and reveals nothing. Accounts revokes the
  key of an approved request that is not acknowledged in time. The page never shows the secret;
  it says the key was delivered to hep on that device.

### 2. The key goes only into hep's credential store, or the secret manager the person names

The redeemed key is stored under the product's credential name, as `hep key store` stores one,
and is never printed, in text or `--json`. Agents use it through hep (`--auth key`, `hep
gateway token`, `HEP_*_API_KEY` stays for keys made elsewhere). hep prints the key ID, name,
expiry and the grants as approved, and warns when the approval removed one the product needs.
When the product already has a stored key, hep refuses with `conflict` before it creates a
request, unless `--replace` is given.

hep stores the redemption secret before it shows the approval page, so a store that cannot be
written fails with `blocked` before anyone is asked. Storing and acknowledging the key run
under `exit.Hold`, as storing a rotated refresh token does. If storing the key fails anyway, hep
revokes it with the redemption secret and exits `blocked`; if hep cannot reach Accounts either,
the missing acknowledgement revokes it. An approved key is never left live and unknown.

Acknowledging is idempotent. Until it succeeds hep keeps the new key beside the request, not
under the product, so a key `--replace` would overwrite stays in use. If the acknowledgement
does not get through, hep exits `failure` and names `--resume`, which acknowledges again and
then puts the key in place, or reports that Accounts revoked it and drops it. With `--store
1password` hep creates the item first, so only its reference is ever kept beside the request.

Exit codes keep ADR 0001's meanings:

| Outcome | Exit |
|---|---|
| Approved and stored | `ok` |
| Stored, but the acknowledgement did not get through | `failure`; the message names `--resume` |
| Denied | `rejected` |
| The request expired undecided | `auth`, as an expired sign-in code; the message names `hep key request` |
| hep stopped waiting (`--timeout`), or `--no-wait` | `waiting`; the message names `--resume` |
| Ctrl+C | `interrupted`, after hep cancels the pending request |

`--no-wait` prints the request (`--json`: ID, approval URL, display code, expiry). `hep key
request --resume <id>` polls it again; the redemption secret waits in the credential store
(`key-request-<id>`) until the request ends.

### 3. Secret managers hold keys by reference, starting with 1Password

`--store 1password[:<vault>]` on `hep key request`, and `hep key store <product> --ref
op://<vault>/<item>/<field>` for an existing item, keep a key in 1Password through its `op`
CLI.

- hep creates the item with `op item create` from a JSON template on stdin, never argv.
- In its own credential store hep keeps only the `op://` reference, marked as one.
- Each use reads the key with `op read`, through a pipe, and never caches it.
- hep resolves `op` once per command to an absolute path from `PATH`, refuses a relative
  entry, and never echoes `op`'s output in an error.
- Each read costs `op`'s latency and, under 1Password's desktop integration, an approval prompt
  while it is locked; `hep status` names the store so the cause is visible.

hep's sign-in never goes to a secret manager. Its refresh token rotates on every refresh, under
a lock, in a few milliseconds; secret manager latency and prompts there would break minting.

Backends sit behind `internal/credentials` so Bitwarden (`bw`) or `pass` can follow the same way.

### Considered options

- **Anyone can start a request**, approved by typing the displayed code (RFC 8628 style). It
  would work without a sign-in, but it is the remote-phishing pattern: whoever starts the
  request redeems the key the victim approves.
- **Printing the key** (`hep key get` to a pipe, or issue-only mode). It is useful for other
  tools, but every printed copy leaves hep's control. Secret managers by reference cover CI and
  other tools without printing.
- **The page may add grants.** Friendlier, but an agent's request would become a starting point
  the page widens, and the CLI would hold a key broader than it asked for.
- **A generic credential helper protocol** (`hep-credential-<name>`, as git and Docker do). It
  covers any store, but it is an extension point that hands secrets to arbitrary executables.
  One audited backend per manager is smaller to secure.

## First step: a link without delivery

`hep key link <permission>...` ships before the decisions above are accepted and changes none of
them. It asks Accounts (`POST /v1/key-requests`, `pkg/accounts/keyrequest`) for a link that opens
Create API key for 5 minutes with permissions already chosen and names who asked. The person creates
and copies the key as today; hep does not wait, redeem or store anything. Since such a link delivers
nothing to whoever asked, a scoped key (`HEP_ACCOUNTS_API_KEY`) may ask for one too, and any member of
the workspace may open it. `hep key request <product>` stays reserved for the flow above, which only
hep's sign-in may start.

## Rollout

Each phase merges with the evidence RULES.md asks for. Commands are tested through the real
commands against a fake Accounts in fixture homes, as the issuer fixture does for sign-in.

0. **Decisions.**
   - This ADR accepted.
   - The Accounts ADR for key requests accepted: endpoints, the `hep` client's access, rate
     limits (pending requests and creations per sign-in), audit events for create, approve,
     deny, redeem, acknowledge, expire, cancel and revoke.
   - #334's design approved, since the page reuses it.
1. **Accounts.**
   - Request, approval page, redemption, acknowledgement, cancel and revoke.
   - The public client in this repo, `pkg/accounts/keyrequest` (ADR 0001 decision 1), written
     against the Accounts contract.
   - QA evidence on desktop and phone: approve, narrow, deny, expire, a repeated redemption
     before and after the acknowledgement, a missing acknowledgement, wrong person, wrong
     workspace.
2. **hep key request** (this repo).
   - The command, product presets, browser and display code, polling, storage, `--workspace`,
     `--replace` (stores the new key; the old one stays live until phase 5), `--timeout`,
     `--no-wait`, `--resume`, `--json`, docs and glossary.
   - Tests cover: approved, narrowed, denied and expired requests; a lost redemption answer; a
     lost acknowledgement, with and without `--replace`; an approval URL off the Accounts
     origin (refused, not opened); Ctrl+C cancelling the request; a failed store revoking the
     key; `--workspace` leaving the selection alone; and no key in stdout, stderr or `--json`.
3. **Installs request instead of prompting.** `hep install --auth key` and `hep key store`
   without a stored key offer the request in a terminal; `--key-stdin` and the no-echo paste
   stay for keys made elsewhere.
4. **1Password.**
   - `--store 1password` and `--ref` with a fake `op` on `PATH`.
   - Tests check: no secret on argv; a missing or relative `op` is refused; a locked vault is
     reported without echoing; `hep status` names the store.
5. **Lifecycle.**
   - `hep key list`: the local keys, with the metadata hep kept when it redeemed them.
   - Expiry warnings in `hep status`.
   - `hep key request --replace` stores the new key, then revokes the old one.
   - `hep key revoke`.
   - Both revoke only keys hep got through a request, with the request ID and any current sign-in
     of the person who requested them: a key may outlive the sign-in it was requested on. For a
     key made in the console, hep has no metadata and names the Accounts page to revoke it on.

## Consequences

- People and agents get keys without copying secrets. The browser approval is the only human
  step, and it can happen on another device.
- Accounts must accept the `hep` client for key requests, a new path to key creation that its
  audit and rate limits must cover.
- A requested key is never wider than its request, and never non-expiring.
- Keys in 1Password are read on each use. They are slower than the OS credential store, and
  shared wherever the vault is.
