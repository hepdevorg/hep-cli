# ADR 0002: login mode for hepos Gateway harnesses

Status: accepted (2026-11-25); decisions 2 and 4 amended by
[ADR 0003](0003-one-sign-in-for-every-product.md) (one sign-in, client `hep`, for every product);
Codex file storage without an opt-in since 2026-12-09 (ADR 0001 §4); decision 3 amended 2026-12-23
(Codex's device sign-in, its model, and a default it saved itself).
Sources: [hep-cli#11](https://github.com/hepdevorg/hep-cli/issues/11) (login mode),
[hep-cli#10](https://github.com/hepdevorg/hep-cli/issues/10) (the extensions), the
[connect-and-use spec](https://github.com/hepdevorg/planning/blob/main/products/hepg/connect-and-use/spec.md)
(Step 1, Step 3, "Corrections from the release sources"), accounts ADR 0013 (harness sign-in sessions).

## Context

`hep gateway install` first shipped key mode: a `hep-v1-` workspace key in the credential store,
handed to each harness by `hep gateway token`. hepaccount now issues harness sign-ins: one
public client per harness, `hepg-data` access tokens of at most 15 minutes, rotating refresh
tokens, revocation (RFC 7009). People should sign in, not copy keys.

## Decisions

1. **Login mode is the default `--auth`.** omp and Pi get the hepos extension and OpenCode the
   plugin (`hepos-gateway-<provider>/`, with a `profile.json` hep writes from the compiled-in
   profile); they sign in with `/login` or `/connect` and keep their own tokens. Claude Code,
   which cannot sign in to a public gateway, keeps its helper, which then prints an access token
   from hep's sign-in. Key mode stays (`--auth key`) for CI and environments without sign-in.
   Re-installing in the other mode removes the first mode's managed values through the manifest.

2. **hep's sign-in uses a small client of hep's own**, not `golang.org/x/oauth2`: that package's
   refresh cannot send the `resource` the issuer expects (RFC 8707), it has no revocation, and
   its errors carry the issuer's response body, which hep must never print. The client does
   discovery (every endpoint on the issuer's origin), the device grant (RFC 8628) as
   `hep-gateway` with `hep_device_name`, refresh and revocation, and is about 400 lines. The
   session (refresh token, cached access token, display claims) is one secret,
   `gateway-<env>-session`, in the credential store; login refuses before the device code is
   shown when it could not store the result.

3. **Codex signs in by its detected version.** Codex 0.166 and later send a `gateway_oauth`
   token as a standard Bearer header, so hep configures native sign-in (`hepg-codex`, code +
   PKCE on loopback port 43127, scopes `openid profile email`, `resource = "hepg-data"`).
   Codex 0.164 and 0.165 forbid that header, so they get `auth.command` running
   `hep gateway token`, backed by hep's sign-in. Both read the live catalog from
   `model_catalog_url = <gateway>/v1/codex/models` (same origin, so Codex sends the credential
   there). hep manages only its own keys in the `codex --profile` file, because Codex writes its own
   settings there.
   - **Device sign-in.** Codex 0.169 and later get `device_authorization_url`, which they use over
     SSH or without a display. They exit at startup when the issuer refuses it, so hep first asks the
     issuer with a scope it always refuses: `invalid_scope` means `hepg-codex` has the device grant,
     `unauthorized_client` that it does not. No sign-in starts. Without an answer the setting stays
     as it is.
   - **Model.** Without a `model`, Codex starts on the catalog's first. It saves its own choices in
     `config.toml`, which the profile inherits. When the workspace hep is signed in to does not list
     that model, the profile names the first one listed; otherwise it names none and Codex chooses.
     Once Codex or the person changes it there, it is theirs. hep never writes the person's `model` in
     `config.toml`. Codex may be signed in to another workspace, so hep names the one it compared with
     and calls no model wrong.
   - **A default Codex saved.** Codex's menus write `model_provider` alone. hep adds
     `web_search = "disabled"` to each file that selects its provider. Uninstall, and an install that
     leaves an old `CODEX_HOME`, remove the selection from every one of them, since Codex refuses to
     start on a missing provider. A file with several names is planned once.

4. **Refreshes take a separate session lock** (`session-<env>.lock`), not the install lock, so a
   harness helper never waits for an install's confirmation prompt. Under it, hep stores the
   rotated refresh token before printing the access token. It reuses a cached access token only
   while more than the helpers' cache time (10 minutes) plus one minute remains.

5. **Logout per harness.** `hep gateway logout` revokes hep's sign-in and deletes it.
   `uninstall --logout` does that once no remaining install uses hep's sign-in. For Pi it revokes
   Pi's refresh token at the issuer (as `hepg-pi`, from the recorded agent directory's
   `auth.json`) and then runs `pi auth logout <provider>` (Pi 1.5.2 removes an extension
   provider's credentials without loading extensions); when the issuer does not confirm, Pi stays
   installed so the same command can retry. For OpenCode it removes every stored account of the
   integration (`opencode auth list --format json`, then `opencode auth logout --standalone`
   by ID, with the recorded configuration directory) while the plugin is still installed; those
   tokens stay valid at hepaccount until they expire, or the person ends them in the account
   console. omp (`/logout <provider>` inside omp, no command-line logout) and Codex (no command
   to clear its store) are listed with that way out.

## Consequences

- No configuration file holds a key or a token in login mode; tests grep for both.
- Codex in login mode lists no models until the gateway serves `/v1/codex/models`.
- Codex 0.167+ keeps its sign-in in the OS keyring; without one hep writes
  `credentials_store = "file"` and says so on stderr. Codex 0.166
  has no `credentials_store`, so hep refuses it without a keyring.
