# ADR 0005: scoped workspace keys replace per-product keys

Status: proposed (2026-11-29). Sources: accounts
[ADR 0015](https://github.com/hepdevorg/accounts/blob/main/docs/adr/0015-scoped-workspace-api-keys.md)
and `client/scopedkey` (planning#160).

## Context

Key mode first used per-product `hep-v1-` keys made in each product's console (accounts ADR
0007). Accounts ADR 0015 replaces them with one kind of key: a scoped workspace key, `hep_`
followed by 88 base64url characters, made in Accounts → Workspace → API keys, carrying a fixed
set of grants from the permission catalog. The products cut over together with no dual
verifiers: after the cutover no product takes a `hep-v1-` key.

## Decisions

1. **Every key hep reads is a scoped workspace key.** Gateway, hepos MCP Gateway, Registry, Todo,
   Approvals, Publish and Brain take only `hep_` workspace keys. Todo, Approvals, Publish and Brain accept
   `HEP_TODO_API_KEY`, `HEP_APPROVALS_API_KEY`, `HEP_PUBLISH_API_KEY` and `HEP_BRAIN_API_KEY`. hep checks only the shape
   (`scopedkey.Prefix`, `scopedkey.Length`, the base64url alphabet) through
   `github.com/hepdevorg/hep-cli/pkg/accounts/scopedkey`, never decodes grants, and leaves validity to
   the product. A key of another shape is refused before any request and never repeated.

2. **A stored `hep-v1-` key is retired, not handed out.** `hep gateway token`, `hep mcp serve`,
   installs that reuse the stored key, and Todo, Approvals, Publish and Brain commands refuse a stored key
   without the scoped shape and name the command that stores a new one. Diffs keep redacting both
   prefixes, so an old key pasted into a configuration stays hidden.

3. **hep keeps a copy per product.** Keys are stored per product and set of hosts, so one product's
   key change or uninstall never touches another's. Each copy should carry only its product's
   grants; the Registry's reaches the pinned tools' environment, so it carries only
   `registry.read` and `registry.install`.

4. **Human sign-in is separate from local key storage.** `hep key store todo|approvals|publish|brain|hepm`
   stores the key for the chosen product; `hep key remove` deletes the local copy
   without revoking it in Accounts. Commands that accept a key use the environment override,
   else the stored key, else the human sign-in. Human login and logout never change keys.
   The key is marked when it goes to the OS credential store: when the store does not answer and
   may hold the key, the command fails rather than falling back to the sign-in.

5. **Refusals say what to do.** 401: the key is unknown, expired or revoked; make a new one in
   Accounts. 403 `grant_required`: the answer's `grant` is named only when the catalog knows it
   (`scopedkey.Lookup`), so server text is never echoed. Todo retries a read (GET) answered 503
   with a `Retry-After` of at most 5 seconds twice, then reports it; writes are never resent.

6. **The CLI reads the refusal itself.** The `grant_required` problem and the 503 rule are the
   accounts ADR 0015 contract every product answers with, not a Todo protocol: one reader
   (`internal/gateway/scopedkey.go`) serves the Gateway and Todo. Todo's client keeps only status
   and code, so the Todo transport hep already owns (it refuses redirects) peeks at a 403 for
   its `grant` and retries the short 503. If `hept/client` later exposes both, hep uses them
   instead.

## Consequences

People with a `hep-v1-` key make a `hep_` key with the grants they need (Gateway harnesses:
`gateway.read` and `gateway.execute`) and store it again.
