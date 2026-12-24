// hepos Gateway plugin for OpenCode 2.1 and later (hep-cli#10). hep installs it as
// <config dir>/plugins/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json; OpenCode discovers the directory itself. `opencode auth
// login` (or /connect) signs in through the browser (OpenCode opens the
// issuer; the issuer redirects to a loopback callback), or with the device
// grant over SSH or without a display; OpenCode stores the rotating tokens and
// refreshes them through `refresh`.
//
// OpenCode answers with another provider's model when the chosen one is not
// registered. So the last list of each signed-in account is kept in OpenCode's
// plugin storage and registered at start, before the gateway is asked. Another
// account starts on the models of the one before it, and a model that leaves
// the list stays usable where it is chosen (see offer). A turn that cannot run
// then fails with a hepos error instead of going elsewhere.
//
// The default export is the plain object `Plugin.define` returns, so the
// plugin imports nothing from @opencode/plugin at runtime.

import type { Credential, Model, Plugin, Provider } from "@opencode/plugin";

import {
  claudeThinking,
  createGateway,
  decodeClaims,
  displayText,
  type Gateway,
  GatewayError,
  type GatewayModel,
  isRecord,
  listOwner,
  listUpdate,
  loadProfile,
  type ModelCost,
  modelWire,
  outputLimit,
  type Tokens,
  validModelID,
} from "./gateway.ts";

// OpenCode's ANTHROPIC_OUTPUT_TOKEN_MAX (packages/core/src/variant.ts).
const anthropicOutputTokenMax = 32_000;
const defaultContext = 128_000;
// The method's ID, which stored credentials name; it predates browser
// sign-in, and changing it would orphan them.
const methodID = "device";
// OpenCode refreshes a credential once `expires` is less than 5 minutes away
// (Integration.connection.resolve).
const openCodeRefreshSkewMs = 300_000;
// A failed model listing is retried after 1 s, doubling to at most 1 min.
const listRetryFirstMs = 1000;
const listRetryMaxMs = 60_000;
// A new session lists the models again when the last list is this old.
const relistMs = 30 * 60_000;
// A denied listing (HTTP 403) stops after this many retries at the 1 min cap.
const forbiddenRetriesAtCap = 10;

// A larger list than this is not kept for the next start.
const maxSavedList = 1 << 20;
// How long stopping OpenCode waits for a removed account's sign-in to end.
const maxStopMs = 2500;
// Sessions looked through for the hepos models in use, when no list is kept.
const recentSessions = 200;

// @opencode/plugin does not export the client's ConnectionInfo name.
type Connection = NonNullable<Awaited<ReturnType<Plugin.Context["integration"]["connection"]["active"]>>>;
type Inventory = { info: Provider.Info; models: Model.Info[] };
type ConnectionStatus = Parameters<Plugin.Context["integration"]["connection"]["status"]>[0]["status"];
type IntegrationEditor = Parameters<Parameters<Plugin.Context["integration"]["transform"]>[0]>[0];
type OAuthRegistration = Extract<Parameters<IntegrationEditor["method"]["update"]>[0], { authorize: unknown }>;
// What later versions added to the sign-in API of 2.1; earlier ones ignore it.
type SignInMethod = OAuthRegistration & {
  /**
   * Since 2.4.0: ends the sign-in before OpenCode removes the account. OpenCode
   * may not have loaded the plugin where it calls this, so revokeRemoved stays.
   */
  readonly revoke: (credential: Credential.OAuth) => Promise<void>;
};
type BrowserAuthorization = Awaited<ReturnType<OAuthRegistration["authorize"]>> & {
  /** Since 2.3.0: takes the address the browser landed on, pasted. */
  readonly submit: (redirect: string) => Promise<void>;
};

export type SetupOptions = {
  /** Waits between checks that OpenCode stored a sign-in (default 500 ms). */
  readonly wait?: (ms: number) => Promise<void>;
  /** Waits before retrying a failed model listing; resolves early once the plugin stops. */
  readonly retry?: (ms: number, stopped: AbortSignal) => Promise<void>;
  /** Writes one diagnostic line to OpenCode's output (default console.warn). */
  readonly log?: (line: string) => void;
};

/** The plugin ID: one per installed provider, so QA and production installs load side by side. */
export function pluginID(provider: string): string {
  return `hepos.gateway.${provider}`;
}

const nothing = { type: "object", additionalProperties: false } as const;

/** What other parts of OpenCode can ask this plugin: `list` lists the models again. hep-plugin calls it by these names. */
export function listRpc(provider: string) {
  return { id: pluginID(provider), methods: { list: { input: nothing, output: nothing } }, events: {} } as const;
}

const profile = loadProfile(new URL("./profile.json", import.meta.url));
const plugin: Plugin.Plugin = {
  id: pluginID(profile.provider),
  setup: (ctx) => setup(ctx, createGateway(profile)),
};

export default plugin;

/** Registers the integration and the provider; the default export passes the installed profile. */
export async function setup(ctx: Plugin.Context, gateway: Gateway, options: SetupOptions = {}): Promise<Plugin.Cleanup> {
  const { provider: id, name } = gateway.profile;
  const controller = new AbortController();
  const wait = options.wait ?? ((ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms)));
  const retry = options.retry ?? pause;
  const log =
    options.log ??
    ((line: string) => {
      console.warn(line);
    });
  const credential = (tokens: Tokens) => {
    // Every OpenCode use of the token goes through connection.resolve, which
    // refreshes 5 minutes before `expires`, so `expires` may pass the token's.
    const shifted = gateway.hostTokens(tokens, openCodeRefreshSkewMs, true);

    return { type: "oauth", methodID, access: shifted.access, refresh: shifted.refresh, expires: shifted.expires } as Credential.OAuth;
  };
  // The newest refresh token seen for each stored credential, to revoke it
  // once OpenCode removes that credential.
  const known = new Map<string, string>();
  // The credential OpenCode is asked for: refresh, which is told a token but
  // not whose, files it here. renew says whether it may then go on.
  let reading: { readonly key: string; readonly renew: boolean; readonly filed: () => void } | undefined;
  let reads: Promise<unknown> = Promise.resolve();
  // Resolves once the active account's token is known for the first time.
  const { promise: activeRead, resolve: activeWasRead } = Promise.withResolvers<undefined>();
  // Refresh tokens the issuer said are no longer good, so nobody asks again.
  const ended = new Set<string>();
  const signedOutError = () =>
    new GatewayError("signed_out", `${name}: the sign-in has ended. Run /connect and choose ${name} to sign in again`);
  // Account names for the sign-ins finished here, by refresh token.
  const labels = new Map<string, string>();
  let attempt: AbortController | undefined;

  const connections = async () => (await ctx.integration.get({ integrationID: id })).data.connections;

  const setStatus = (connection: Connection, status: ConnectionStatus) =>
    ctx.integration.connection.status({ integrationID: id, connection, status });

  // signInEnded shows "Sign in required" on the account when error says so.
  const signInEnded = async (connection: Connection, error: unknown) => {
    const code = errorCode(error);

    if (code === "signed_out" || code === "unauthorized") {
      await setStatus(connection, { status: "needs_auth", message: `The ${name} sign-in has ended. Sign in again.` });
    }
  };

  // read resolves a stored credential and notes its refresh token. OpenCode
  // refreshes one that is due first; without renew that is refused, so that
  // looking at an account not in use never extends its sign-in. One read at a
  // time, until its token is filed: a refresh may take much longer.
  const read = async (connection: Connection, renew: boolean) => {
    const key = connectionKey(connection);
    const started = reads.then(async () => {
      const { promise: named, resolve: filed } = Promise.withResolvers<undefined>();

      reading = {
        key,
        renew,
        filed: () => {
          filed(undefined);
        },
      };

      const value = ctx.integration.connection.resolve(connection).then((resolved) => {
        if (resolved?.type === "oauth") known.set(key, resolved.refresh);

        return resolved;
      });

      await Promise.race([named, value.catch(() => undefined)]);
      reading = undefined;
      if (renew) activeWasRead(undefined);

      return { value };
    });

    reads = started.catch(() => undefined);

    try {
      const { value } = await started;

      return await value;
    } catch (error) {
      await signInEnded(connection, error);
      throw error;
    }
  };

  // learn notes the refresh token of every account, so that removing any of
  // them can end its sign-in. OpenCode lists the active one first.
  const learn = async (again = false) => {
    for (const [index, connection] of (await connections()).entries()) {
      if (index === 0 || (!again && known.has(connectionKey(connection)))) continue;

      await read(connection, false).catch(() => undefined);
    }
  };

  // stored reports whether OpenCode keeps a credential holding refresh.
  const stored = async (refresh: string) => {
    const active = (await connections()).at(0);

    // Another account's failed refresh says nothing about this token.
    if (active !== undefined) await read(active, true).catch(() => undefined);
    await learn(true);

    const present = new Set((await connections()).map(connectionKey));

    return [...known].some(([key, token]) => token === refresh && present.has(key));
  };

  // confirm revokes a sign-in OpenCode did not store: its /connect attempt
  // was cancelled or superseded before the person approved the code.
  const confirm = async (refresh: string) => {
    for (let check = 0; check < 20; check += 1) {
      if (controller.signal.aborted) return;
      if (await stored(refresh)) return;

      await wait(500);
    }

    // One more look after a longer pause before revoking: OpenCode may still
    // be persisting it. At most about 12 s in all.
    await wait(2000);

    if (controller.signal.aborted || (await stored(refresh))) return;

    await gateway.revoke(refresh, controller.signal).catch(() => undefined);
    void sync();
  };

  // finished hands a completed sign-in to OpenCode, named after its account.
  const finished = async (tokens: Tokens) => {
    void confirm(tokens.refresh).catch(() => undefined);

    const label = accountLabel(tokens.access);

    if (label !== undefined) {
      const taken = new Set((await connections()).map((connection) => (connection.type === "credential" ? connection.label : "")));
      let free = label;

      for (let n = 2; taken.has(free); n += 1) free = `${label} ${String(n)}`;

      labels.set(tokens.refresh, free);
    }

    return credential(tokens);
  };

  const method: SignInMethod = {
    integrationID: id,
    method: { id: methodID, type: "oauth", label: `Sign in to ${name}` },
    async authorize() {
      // One attempt at a time: a new /connect ends the previous one's
      // callback or polling.
      attempt?.abort();

      const current = new AbortController();
      const signal = AbortSignal.any([controller.signal, current.signal]);

      attempt = current;

      if (gateway.browserSignIn()) {
        const login = await gateway.startBrowserLogin(signal);
        const callback = login.complete(signal).then(finished);

        callback.catch(() => undefined);

        // OpenCode shows url with a key to open it, and awaits callback. Its
        // background service may run on another computer than the browser, or
        // have been started on the desktop and be used over SSH: it cannot
        // tell, so there is always a way on without the callback.
        const authorization: BrowserAuthorization = {
          mode: "auto",
          url: login.url,
          instructions:
            `Open the link to sign in to ${name}; OpenCode connects when you finish` +
            (takesPaste(ctx.app.version)
              ? ""
              : `. If your browser is on another computer, run \`opencode auth login --standalone ${id}\` in this terminal instead`),
          callback,
          // A refused address rejects this paste only.
          submit: (redirect) =>
            Promise.resolve().then(() => {
              login.submit(redirect);
            }),
        };

        return authorization;
      }

      const device = await gateway.startDeviceLogin(signal);
      const callback = device.complete(signal).then(finished);

      // OpenCode awaits callback itself; this only keeps an unobserved
      // rejection from being reported twice.
      callback.catch(() => undefined);

      return {
        mode: "auto",
        url: device.verificationUriComplete ?? device.verificationUri,
        instructions: `Enter code ${device.userCode} at ${device.verificationUri}`,
        expiresAt: Date.now() + device.expiresInSeconds * 1000,
        callback,
      };
    },
    label: (value) => labels.get(value.refresh),
    async refresh(current) {
      const asked = reading;
      const holder = [...known].find(([, refresh]) => refresh === current.refresh)?.[0];

      if (asked !== undefined && (holder === undefined || holder === asked.key)) {
        known.set(asked.key, current.refresh);
        asked.filed();
        if (!asked.renew) throw new GatewayError("cancelled", `${name}: this account is not in use`);
      }

      if (ended.has(current.refresh)) throw signedOutError();

      let tokens: Tokens;

      try {
        tokens = await gateway.refresh(current.refresh, controller.signal);
      } catch (error) {
        if (errorCode(error) !== "signed_out") throw error;

        ended.add(current.refresh);
        // Shows it on the account, also when a turn found out.
        void sync();
        throw signedOutError();
      }

      const next = credential(tokens);

      for (const [connection, refresh] of known) {
        if (refresh === current.refresh) known.set(connection, next.refresh);
      }

      return next;
    },
    async revoke(value) {
      // Another account that stays keeps hep status signed in.
      await gateway.revoke(value.refresh, undefined, (await connections()).length <= 1);

      for (const [connection, refresh] of known) {
        if (refresh === value.refresh) known.delete(connection);
      }
    },
  };

  await ctx.integration.transform((editor) => {
    editor.update(id, (integration) => {
      integration.name = name;
    });
    editor.method.update(method);
  });

  await ctx.session.hook(
    "http.response",
    async (event) => {
      event.response = await explained(event.response, name);

      // The turn's own token tells what no event does: another OpenCode process
      // changed the active account, or hepos moved the sign-in to another workspace.
      const owner = accountOwner(event.request.headers.get("authorization")?.replace(/^Bearer /i, "") ?? "");
      const moved = owner !== undefined && owner !== listedFor;

      // After a refusal the list tells whether the sign-in itself has ended.
      if (moved || event.response.status === 401) void sync();
    },
    { providerID: id },
  );

  let inventory: Inventory | undefined;

  await ctx.provider.transform((editor) => {
    if (inventory !== undefined) editor.add(inventory);
  });

  const lists = savedLists(ctx.storage);
  // Whose list the inventory is; no one's while it stands in for one.
  let listed: string | undefined;
  // The account and workspace the gateway was last asked to list models for.
  let listedFor: string | undefined;
  const shown = (connection: Connection) => listed === connectionKey(connection);
  // Every model offered since the start, and those of past sessions.
  const seen = new Map<string, GatewayModel>();

  // offer registers models, the list of the account named by key. It is not
  // bound to a connection: OpenCode hides a bound one the moment another
  // account becomes active, and moves on to another provider's model. A turn
  // always carries the active account's token. Models seen before that the
  // list lacks stay as deprecated, which OpenCode leaves out of its model
  // picker but still finds where one is chosen: the gateway then refuses the
  // turn, and OpenCode does not choose for the person.
  const offer = async (models: readonly GatewayModel[], key?: string) => {
    const families = smallModelFamilies(models);
    const ids = new Set(models.map((model) => model.id));

    for (const model of models) seen.set(model.id, model);

    inventory = {
      info: openCodeProvider(gateway),
      models: [
        ...models.map((model) => openCodeModel(gateway, model, { family: families.get(model.id) })),
        ...[...seen.values()].filter((model) => !ids.has(model.id)).map((model) => openCodeModel(gateway, model, { gone: true })),
      ],
    };
    listed = key;
    await ctx.provider.reload();
  };

  // noteUsed notes the hepos models this OpenCode's sessions ran on: a new
  // session starts on the last one used, whether or not a list has it.
  const noteUsed = async () => {
    const { data } = await ctx.session.list({ limit: recentSessions });

    for (const { model } of data) {
      if (model?.providerID !== id || !validModelID.test(model.id) || seen.has(model.id)) continue;

      seen.set(model.id, {
        id: model.id,
        name: model.id,
        endpointTypes: [],
        reasoningLevels: [],
        wire: modelWire(model.id, [], undefined),
        reasoning: false,
      });
    }
  };
  let used: Promise<void> | undefined;

  // The account whose models are being listed; stop ends the wait for them.
  let listing: { readonly connection: Connection; readonly stop: AbortController } | undefined;

  const load = async () => {
    // First, so a revocation's signed-out status never overwrites the
    // account that is active now.
    await revokeRemoved();

    const connection = await ctx.integration.connection.active(id);

    if (connection !== undefined) {
      const stop = new AbortController();
      const signal = AbortSignal.any([controller.signal, stop.signal]);

      listing = { connection, stop };

      try {
        // The race, because a refresh cannot be stopped: the account that is
        // active now never waits for the one before it.
        if (await Promise.race([list(connection, signal), aborted(signal)])) return;
      } catch (error) {
        await signInEnded(connection, error);
        throw error;
      } finally {
        listing = undefined;
      }
    }

    if (controller.signal.aborted) return;

    // Signed out: tell hep status.
    await gateway.signedOut();
    inventory = undefined;
    listed = undefined;
    await ctx.provider.reload();
  };

  // list offers connection's models: the kept ones at once, then the
  // gateway's. With none kept, what the account before it was offered stays
  // until then, or what past sessions used. It reports false when the
  // connection holds no hepos sign-in. Once signal fires, another account is
  // active and nothing more is done.
  const list = async (connection: Connection, signal: AbortSignal): Promise<boolean> => {
    const key = connectionKey(connection);
    const offerSaved = async (saved: Promise<readonly GatewayModel[] | undefined>) => {
      const models = await saved.catch(() => undefined);

      if (models !== undefined && !signal.aborted && !shown(connection)) await offer(models, key);
    };

    await (used ??= noteUsed().catch(() => undefined));
    if (!shown(connection)) await offerSaved(lists.of(key));
    if (inventory === undefined && seen.size > 0) await offer([...seen.values()]);

    const value = await read(connection, true);

    if (signal.aborted) return true;
    if (value?.type !== "oauth") return false;
    // The same account and workspace, signed in again.
    if (!shown(connection)) await offerSaved(lists.adopt(key, value.access));
    if (isAborted(signal)) return true;

    listedFor = accountOwner(value.access);
    await gateway.signedIn(value.access);

    const models = await gateway.models(value.access, signal);

    if (isAborted(signal)) return true;

    await setStatus(connection, undefined);
    await learn();

    await offer(models, key);

    // Only for the next start; without it that one waits for the gateway.
    if (models.length > 0) await lists.save(key, value.access, models).catch(() => undefined);

    return true;
  };

  // revokeRemoved revokes the sign-ins of credentials OpenCode no longer
  // keeps (logged out), not of accounts merely switched away from. named is
  // the credential OpenCode says it changed (since 2.2.7).
  const revokeRemoved = async (named?: string, pauseMs = 1000) => {
    const missing = async () => {
      const present = new Set((await connections()).map(connectionKey));

      return [...known.keys()].filter((key) => !present.has(key) && (named === undefined || key === named));
    };
    const first = known.size === 0 ? [] : await missing();

    if (first.length === 0) return;

    // Revoke only what two reads a moment apart both miss, unless OpenCode
    // named it, and whose token OpenCode no longer stores under any
    // credential. (OpenCode 2.1.3 refreshes a credential in place, keeping its
    // ID: packages/core/src/integration.ts:736 credentials.update(credential.id, ...).)
    if (named === undefined) await wait(pauseMs);

    const second = new Set(await missing());

    for (const key of first) {
      const refresh = known.get(key);

      if (!second.has(key) || refresh === undefined || (await stored(refresh))) continue;
      // Another call may have taken it meanwhile.
      if (!known.delete(key)) continue;

      const left = await connections();

      await gateway.revoke(refresh, undefined, left.length === 0).catch(() => undefined);
    }
  };

  // overtake stops listing for an account that is no longer the active one.
  const overtake = async () => {
    const connection = await ctx.integration.connection.active(id);

    if (listing !== undefined && (connection === undefined || connectionKey(connection) !== connectionKey(listing.connection))) {
      listing.stop.abort();
    }
  };

  // sync lists the active connection's models; runs never overlap, and a
  // change during a run schedules one more.
  let running: Promise<void> | undefined;
  let requested = 0;
  // Retries of failed listings since the last success, of those the denied
  // retries at the cap, whether a retry is waiting, and whether the latest
  // listing failed (the waiting retry's reason to list again).
  let failures = 0;
  let forbiddenAtCap = 0;
  let retrying = false;
  let failing = false;
  // When the gateway last gave the models; 0 while the newest listing is a failed one.
  let listedAt = 0;

  // retryLater lists the models again after a failed listing; it only ever
  // repeats GET /v1/models, never an inference request. OpenCode finds the
  // provider's models only here, and a session on a model it cannot find
  // fails with "Model unavailable", so a failed listing (the gateway
  // restarting, the network down) must not stand until the next credential
  // event. It stops on:
  //   - HTTP 401, or a sign-in that has ended: only signing in again helps, which sends a credential event;
  //   - HTTP 403, once forbiddenRetriesAtCap retries at the cap were denied too: logged once;
  //     a credential event or restarting OpenCode lists again;
  //   - the plugin stopping.
  const retryLater = (error: unknown) => {
    const code = errorCode(error);

    if (code === "unauthorized" || code === "signed_out" || retrying || controller.signal.aborted) return;

    const delay = Math.min(listRetryFirstMs * 2 ** failures, listRetryMaxMs);

    if (code !== "forbidden") {
      forbiddenAtCap = 0;
    } else if (delay === listRetryMaxMs && ++forbiddenAtCap > forbiddenRetriesAtCap) {
      log(
        `${gateway.profile.name}: stopped listing models: the gateway denied the list (HTTP 403) on every retry ` +
          `for ${String(forbiddenRetriesAtCap)} minutes. Signing in again, switching accounts or restarting OpenCode lists them again.`,
      );

      return;
    }

    retrying = true;
    failures += 1;
    void retry(delay, controller.signal).then(() => {
      retrying = false;
      // A listing since then may have succeeded; one that failed while this
      // retry waited could not schedule its own.
      if (failing && !controller.signal.aborted) void sync();
    });
  };

  const drain = async () => {
    let failed: { error: unknown } | undefined;

    try {
      let loaded: number;

      do {
        loaded = requested;
        failed = undefined;

        try {
          await load();
        } catch (error) {
          // The previous inventory stays; status_file records the failure.
          failed = { error };
        }

        await lists.prune(async () => new Set((await connections()).map(connectionKey))).catch(() => undefined);
      } while (loaded !== requested && !controller.signal.aborted);
    } finally {
      // Cleared in the same turn as the last check of `requested`, so a change
      // arriving now starts a new drain instead of being lost.
      running = undefined;
    }

    failing = failed !== undefined;

    if (failed === undefined) {
      listedAt = Date.now();
      failures = 0;
      forbiddenAtCap = 0;
    } else {
      listedAt = 0;
      retryLater(failed.error);
    }
  };

  const sync = (): Promise<void> => {
    if (running !== undefined) {
      requested += 1;
      void overtake().catch(() => undefined);

      return running;
    }

    running = drain();

    return running;
  };

  // The panel of hep-plugin asks for a new list when it opens and on refresh: models added in the workspace show at
  // once, without a new session. It answers when that listing has ended, also one that failed: status_file says how it
  // went. Everything else works without this method.
  await ctx.rpc
    .register(listRpc(id), {
      list: async () => {
        await sync();

        return {};
      },
    })
    .catch(() => undefined);

  // Sign-ins of removed accounts being revoked, which stopping waits for.
  const removals = new Set<Promise<void>>();

  void (async () => {
    try {
      for await (const event of ctx.event.subscribe({ signal: controller.signal })) {
        // OpenCode's server runs for days. A new session gets a fresh list, and hep status and the panel of
        // hep-plugin learn whether hepos still accepts the sign-in. A listing that failed has its own rules.
        if (event.type === "session.created" && listedAt > 0 && Date.now() - listedAt >= relistMs) {
          void sync();
        }
        if (event.type === "credential.updated" || event.type === "credential.switched") {
          // Before 2.2.7 the event does not say which.
          const named = "data" in event && "credentialID" in event.data ? event.data.credentialID : undefined;

          if (typeof named === "string") {
            const removal = revokeRemoved(named)
              .catch(() => undefined)
              .finally(() => removals.delete(removal));

            removals.add(removal);
          }

          // A new credential starts the backoff, and a stopped denial's count, afresh.
          failures = 0;
          forbiddenAtCap = 0;
          void sync();
        }
      }
    } catch {
      // The subscription ends with the plugin.
    }
  })();

  // Kept models are registered by the time the active account's token is read,
  // and every account's token is known: `opencode auth logout` removes one as
  // soon as the plugin is up. That needs no answer from the network. Only a
  // first start, with nothing kept, waits for the gateway, and at most five
  // seconds: every provider waits with it.
  const first = sync();

  await listUpdate(Promise.race([first, activeRead]).then(() => learn())).settled;

  if (listed === undefined) await listUpdate(first).settled;

  return async () => {
    controller.abort();
    // `opencode auth logout --standalone` stops OpenCode right after removing
    // the account, and waits up to three seconds for this.
    await Promise.race([
      revokeRemoved(undefined, 200)
        .catch(() => undefined)
        .then(() => Promise.all(removals)),
      new Promise((resolve) => setTimeout(resolve, maxStopMs).unref()),
    ]);
  };
}

/** Resolves after ms, or at once when stopped aborts. */
function pause(ms: number, stopped: AbortSignal): Promise<void> {
  const { promise, resolve } = Promise.withResolvers<undefined>();
  const abort = () => {
    clearTimeout(timer);
    resolve(undefined);
  };
  const timer = setTimeout(() => {
    stopped.removeEventListener("abort", abort);
    resolve(undefined);
  }, ms);

  stopped.addEventListener("abort", abort, { once: true });

  return promise;
}

/** Resolves once signal fires: the wait it ends has nothing more to do. */
function aborted(signal: AbortSignal): Promise<true> {
  const { promise, resolve } = Promise.withResolvers<true>();
  const abort = () => {
    resolve(true);
  };

  if (signal.aborted) abort();
  else signal.addEventListener("abort", abort, { once: true });

  return promise;
}

// isAborted reads a signal TypeScript has narrowed before an await.
function isAborted(signal: AbortSignal): boolean {
  return signal.aborted;
}

/**
 * Why a gateway call failed. By code, not class: the Gateway passed in may
 * come from another copy of gateway.ts. OpenCode wraps what `refresh` throws.
 */
function errorCode(error: unknown): unknown {
  if (!isRecord(error)) return undefined;

  return error.code ?? errorCode(error.cause);
}

function connectionKey(connection: Connection): string {
  return connection.type === "credential" ? connection.id : connection.name;
}

/** Whether OpenCode offers a field for the address the browser landed on (since 2.3.0). */
function takesPaste(version: string): boolean {
  // A development build names no version; it is newer.
  return !/^2\.[0-2]\./.test(version);
}

/** Whose token it is, account and workspace; undefined when it does not say, as listOwner then answers the token itself. */
function accountOwner(accessToken: string): string | undefined {
  const { sub, wid } = decodeClaims(accessToken);

  return sub === undefined || wid === undefined ? undefined : listOwner(accessToken);
}

/**
 * An account's name in OpenCode: who, and in which workspace. A token carries
 * the workspace's ID but not its name; its end tells two apart, since IDs made
 * at about the same time start alike.
 */
function accountLabel(accessToken: string): string | undefined {
  const { email, wid } = decodeClaims(accessToken);
  if (email === undefined || email === "") return undefined;

  return displayText(email) + (wid === undefined ? "" : `, workspace …${displayText(wid).slice(-6)}`);
}

/**
 * The last good model list of each signed-in account, in OpenCode's storage
 * for this plugin, which all its processes share: under the account and
 * workspace that listed it, so that no process or account switch can file it
 * as another's. `of` finds it by the stored credential, whose token need not
 * be read (and so refreshed) first. Never a token.
 */
function savedLists(storage: Plugin.Context["storage"]) {
  const get = async (key: string): Promise<readonly GatewayModel[] | undefined> => {
    const value: unknown = await storage.get(key);

    // A damaged one, or one a newer hep wrote, counts as none: the next list replaces it.
    return isRecord(value) && value.version === 1 && Array.isArray(value.models) && value.models.every(isListedModel)
      ? value.models
      : undefined;
  };
  const listKey = (accessToken: string) => {
    const owner = accountOwner(accessToken);

    return owner === undefined ? undefined : `list:${owner}`;
  };

  return {
    async of(connection: string) {
      const key = await storage.get(`connection:${connection}`);

      return typeof key === "string" ? get(key) : undefined;
    },
    /** The list of an account signed in again, now connection's too. */
    async adopt(connection: string, accessToken: string) {
      const key = listKey(accessToken);
      const models = key === undefined ? undefined : await get(key);

      if (key !== undefined && models !== undefined) await storage.set(`connection:${connection}`, key);

      return models;
    },
    async save(connection: string, accessToken: string, models: readonly GatewayModel[]) {
      const key = listKey(accessToken);
      const value = { version: 1, models };

      if (key === undefined || JSON.stringify(value).length > maxSavedList) return;

      // In this order, and prune reads in the other: a list it sees has its connection.
      await storage.set(`connection:${connection}`, key);
      await storage.set(key, value);
    },
    /** Drops the lists of accounts that are gone; present reads which are not. */
    async prune(present: () => Promise<Set<string>>) {
      const lists = await storage.scan({ prefix: "list:", limit: 1000 });
      const { entries } = await storage.scan({ prefix: "connection:", limit: 1000 });
      // Read last, so an account another process adds meanwhile is not taken for a gone one.
      const connected = await present();
      const isKept = (entry: { readonly key: string }) => connected.has(entry.key.slice("connection:".length));
      const kept = new Set(entries.filter(isKept).map((entry) => entry.value));

      for (const entry of entries) if (!isKept(entry)) await storage.remove(entry.key);
      for (const entry of lists.entries) if (!kept.has(entry.key)) await storage.remove(entry.key);
    },
  };
}

/** Whether value, read from storage, is a model as the gateway's listing is read. */
function isListedModel(value: unknown): value is GatewayModel {
  if (!isRecord(value)) return false;

  const { id, name, wire, reasoning, endpointTypes, reasoningLevels, contextLength, maxOutputTokens, images, cost } = value;
  const strings = (list: unknown) => Array.isArray(list) && list.every((item) => typeof item === "string");
  const count = (number: unknown) => number === undefined || (Number.isSafeInteger(number) && Number(number) > 0);
  const price = (rate: unknown) => typeof rate === "number" && rate >= 0;

  return (
    typeof id === "string" &&
    validModelID.test(id) &&
    typeof name === "string" &&
    (wire === "anthropic-messages" || wire === "openai-completions") &&
    typeof reasoning === "boolean" &&
    strings(endpointTypes) &&
    strings(reasoningLevels) &&
    count(contextLength) &&
    count(maxOutputTokens) &&
    (images === undefined || typeof images === "boolean") &&
    (cost === undefined || (isRecord(cost) && [cost.input, cost.output, cost.cacheRead, cost.cacheWrite].every(price)))
  );
}

/** What to do about a refusal, by HTTP status. */
const advice: Readonly<Record<number, (name: string) => string>> = {
  401: (name) => `Run /connect and choose ${name} to sign in again`,
  403: () => "Choose another model with /models, or ask a workspace admin",
  404: () => "Choose another model with /models",
};

/** The gateway's refusal of a turn, saying that it is hepos' and what to do. Any other answer is returned as it is. */
async function explained(response: Response, name: string): Promise<Response> {
  if (!(response.status in advice)) return response;

  const problem: unknown = await response
    .clone()
    .json()
    .catch(() => undefined);
  if (!isRecord(problem) || typeof problem.detail !== "string") return response;

  // A refusal with a code explains itself.
  const next = response.status !== 401 && typeof problem.code === "string" ? "" : `. ${advice[response.status](name)}`;

  return Response.json({ ...problem, detail: `${name}: ${problem.detail.replace(/\.$/, "")}${next}` }, { status: response.status });
}

/** The provider record: OpenAI-compatible at `<gateway>/v1`, signed in through the integration. */
export function openCodeProvider(gateway: Gateway): Provider.Info {
  const id = gateway.profile.provider as Provider.ID;

  return {
    id,
    integrationID: id as string as Provider.Info["integrationID"],
    name: gateway.profile.name,
    activation: "auto",
    package: "@opencode/ai/providers/openai-compatible",
    settings: { baseURL: gateway.openaiBaseUrl },
    headers: { ...gateway.headers },
  };
}

/**
 * One OpenCode model. Messages-only models use OpenCode's Anthropic-compatible
 * package, which appends /messages to the same `<gateway>/v1` base and sends
 * the access token as a bearer token. Reasoning levels become variants:
 * Chat Completions' reasoningEffort (levels other than `none`), Messages' per
 * messagesVariants. family marks a small model (see
 * smallModelFamilies); gone, one the list no longer has (see offer in setup).
 */
export function openCodeModel(gateway: Gateway, model: GatewayModel, { family, gone = false }: ModelMark = {}): Model.Info {
  const id = model.id as Model.ID;
  const context = model.contextLength ?? defaultContext;
  const output = outputLimit(model, context);
  const messages = model.wire === "anthropic-messages";

  return {
    id,
    modelID: id,
    providerID: gateway.profile.provider as Provider.ID,
    name: gone ? `${model.name} (unavailable)` : model.name,
    ...(family === undefined ? {} : { family: family as Model.Info["family"] }),
    ...(messages ? { package: "@opencode/ai/providers/anthropic-compatible" } : {}),
    capabilities: { tools: true, input: model.images ? ["text", "image"] : ["text"], output: ["text"] },
    variants: messages
      ? messagesVariants(model, output)
      : model.reasoningLevels.filter((level) => level !== "none").map((level) => variant(level, { reasoningEffort: level })),
    time: { released: 0 },
    cost: model.cost ? [openCodeCost(model.cost)] : [],
    status: gone ? "deprecated" : "active",
    enabled: true,
    limit: { context, output },
  };
}

type ModelMark = { readonly family?: string; readonly gone?: boolean };

// The models OpenCode 2.1 to 2.6 looks for to write session titles, by
// `family`, first match first (Model.small, packages/core/src/model.ts).
// Without one it uses the session's own model.
const smallModels: readonly (readonly [string, RegExp])[] = [
  ["gpt-luna", /^gpt-(\d+)(?:[.-](\d+))?-luna$/],
  ["gemini-flash-lite", /^gemini-(\d+)(?:[.-](\d+))?-flash-lite(?:-preview)?$/],
  ["gemini-flash", /^gemini-(\d+)(?:[.-](\d+))?-flash(?:-preview)?$/],
  ["claude-haiku", /^claude-haiku-(\d+)(?:[.-](\d{1,2}))?(?:-\d{8})?$/],
];

/**
 * The newest model of each small family, by ID. Only that one: OpenCode takes
 * the first it finds, and its `models` tool lists one release per family.
 */
export function smallModelFamilies(models: readonly GatewayModel[]): Map<string, string> {
  const families = new Map<string, string>();

  for (const [family, pattern] of smallModels) {
    let newest: { id: string; version: number } | undefined;

    for (const { id } of models) {
      const match = pattern.exec(id.slice(id.lastIndexOf("/") + 1));
      if (match === null) continue;

      const version = Number(match[1]) * 100 + (match.at(2) === undefined ? 0 : Number(match[2]));

      if (newest === undefined || version > newest.version) newest = { id, version };
    }

    if (newest !== undefined) families.set(newest.id, family);
  }

  return families;
}

type Cost = Model.Info["cost"][number];

function openCodeCost(cost: ModelCost): Cost {
  const usd = (value: number) => value as Cost["input"];

  return {
    input: usd(cost.input),
    output: usd(cost.output),
    cache: { read: usd(cost.cacheRead), write: usd(cost.cacheWrite) },
  };
}

type Variant = Model.Info["variants"][number];

function variant(id: string, settings: Record<string, unknown>): Variant {
  return { id: id as Variant["id"], settings };
}

/**
 * Messages variants exactly as OpenCode 2.1.3's anthropicMessages builds them
 * for effort support (packages/core/src/variant.ts), with the gateway's
 * reasoning levels as the efforts: manual-thinking models other than Opus 4.5
 * get budget_tokens variants (high, max; Anthropic refuses adaptive thinking
 * there); Opus 4.5 a 16k thinking budget plus the effort; the rest adaptive
 * thinking plus the effort. `none` disables thinking, except on models that
 * always think.
 */
function messagesVariants(model: GatewayModel, output: number): Variant[] {
  if (model.reasoningLevels.length === 0) return [];

  const claude = claudeThinking(model.id);

  if (claude?.manual && !claude.opus45) {
    const maximum = Math.min(anthropicOutputTokenMax - 1, output - 1);
    if (maximum <= 0) return [];

    const high = Math.min(Math.max(1024, Math.floor((maximum + 1) / 2)), maximum);

    return [
      variant("high", { thinking: { type: "enabled", budgetTokens: high } }),
      variant("max", { thinking: { type: "enabled", budgetTokens: maximum } }),
    ];
  }

  const budget = Math.min(16_000, output - 1);

  if (claude?.opus45 && budget < 1024) return [];

  const thinking = claude?.opus45 ? { type: "enabled", budgetTokens: budget } : { type: "adaptive", display: "summarized" };

  return model.reasoningLevels
    .filter((level) => !claude?.always || level !== "none")
    .map((level) => (level === "none" ? variant(level, { thinking: { type: "disabled" } }) : variant(level, { thinking, effort: level })));
}
