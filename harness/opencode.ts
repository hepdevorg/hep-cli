// hepos Gateway plugin for OpenCode 2.1.3 (hep-cli#10). hep installs it as
// <config dir>/plugins/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json; OpenCode discovers the directory itself. `opencode auth
// login` (or /connect) signs in through the browser (OpenCode opens the
// issuer; the issuer redirects to a loopback callback), or with the device
// grant over SSH or without a display; OpenCode stores the rotating tokens and
// refreshes them through `refresh`. The provider's models are the signed-in
// person's, bound to the connection that listed them.
//
// The default export is the plain object `Plugin.define` returns, so the
// plugin imports nothing from @opencode/plugin at runtime.

import type { Credential, Model, Plugin, Provider } from "@opencode/plugin";

import { createGateway, type Gateway, type GatewayError, type GatewayModel, loadProfile, type Tokens } from "./gateway.ts";

// The harness view lists no output limit; this is hep's OpenCode limit.
const outputLimit = 16_384;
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
// A denied listing (HTTP 403) stops after this many retries at the 1 min cap.
const forbiddenRetriesAtCap = 10;

// The connection a provider inventory is bound to (@opencode/plugin does not
// export the client's ConnectionInfo name).
type Connection = NonNullable<Awaited<ReturnType<Plugin.Context["integration"]["connection"]["active"]>>>;
type Inventory = { info: Provider.Info; models: Model.Info[]; sourceConnection: Connection };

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

const profile = loadProfile(new URL("./profile.json", import.meta.url));
const plugin: Plugin.Plugin = {
  id: pluginID(profile.provider),
  setup: (ctx) => setup(ctx, createGateway(profile)),
};

export default plugin;

/** Registers the integration and the provider; the default export passes the installed profile. */
export async function setup(ctx: Plugin.Context, gateway: Gateway, options: SetupOptions = {}): Promise<() => void> {
  const id = gateway.profile.provider;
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
  // once OpenCode removes that credential (OpenCode has no logout hook).
  const known = new Map<string, string>();
  let attempt: AbortController | undefined;

  // stored reports whether OpenCode keeps a credential holding refresh.
  const stored = async (refresh: string) => {
    const { data } = await ctx.integration.get({ integrationID: id });

    for (const connection of data.connections) {
      if (connection.type !== "credential") continue;

      const value = await ctx.integration.connection.resolve(connection);

      if (value?.type === "oauth" && value.refresh === refresh) return true;
    }

    return false;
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

  await ctx.integration.transform((editor) => {
    editor.update(id, (integration) => {
      integration.name = gateway.profile.name;
    });
    editor.method.update({
      integrationID: id,
      method: { id: methodID, type: "oauth", label: `Sign in to ${gateway.profile.name}` },
      async authorize() {
        // One attempt at a time: a new /connect ends the previous one's
        // callback or polling.
        attempt?.abort();

        const current = new AbortController();
        const signal = AbortSignal.any([controller.signal, current.signal]);

        attempt = current;

        if (gateway.browserSignIn()) {
          const login = await gateway.startBrowserLogin(signal);
          const callback = login.complete(signal).then((tokens) => {
            void confirm(tokens.refresh).catch(() => undefined);

            return credential(tokens);
          });

          callback.catch(() => undefined);

          // OpenCode 2.1.3 shows url with an "open" key rather than opening
          // the browser itself, and awaits callback.
          return {
            mode: "auto",
            url: login.url,
            instructions: `Open the link to sign in to ${gateway.profile.name}; OpenCode connects when you finish`,
            callback,
          };
        }

        const device = await gateway.startDeviceLogin(signal);
        const callback = device.complete(signal).then((tokens) => {
          void confirm(tokens.refresh).catch(() => undefined);

          return credential(tokens);
        });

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
      refresh: async (current) => {
        const next = credential(await gateway.refresh(current.refresh, controller.signal));

        for (const [connection, refresh] of known) {
          if (refresh === current.refresh) known.set(connection, next.refresh);
        }

        return next;
      },
    });
  });

  let inventory: Inventory | undefined;

  await ctx.provider.transform((editor) => {
    if (inventory !== undefined) editor.add(inventory);
  });

  const load = async () => {
    // First, so a revocation's signed-out status never overwrites the
    // account that is active now.
    await revokeRemoved();

    const connection = await ctx.integration.connection.active(id);
    let next: Inventory | undefined;

    if (connection !== undefined) {
      const value = await ctx.integration.connection.resolve(connection);

      if (value?.type === "oauth") {
        if (connection.type === "credential") known.set(connection.id, value.refresh);

        await gateway.signedIn(value.access);

        const models = await gateway.models(value.access, controller.signal);

        next = {
          info: openCodeProvider(gateway),
          models: models.map((model) => openCodeModel(gateway, model)),
          sourceConnection: connection,
        };
      }
    }

    if (controller.signal.aborted) return;

    // Signed out: tell hep status.
    if (next === undefined) await gateway.signedOut();

    inventory = next;
    await ctx.provider.reload();
  };

  // revokeRemoved revokes the sign-ins of credentials OpenCode no longer
  // keeps (logged out), not of accounts merely switched away from.
  const revokeRemoved = async () => {
    if (known.size === 0) return;

    const present = async () => {
      const { data } = await ctx.integration.get({ integrationID: id });

      return new Set(data.connections.flatMap((connection) => (connection.type === "credential" ? [connection.id] : [])));
    };
    const first = await present();
    const missing = [...known].filter(([connection]) => !first.has(connection));

    if (missing.length === 0) return;

    // Revoke only what two reads a moment apart both miss and whose token
    // OpenCode no longer stores under any credential. (OpenCode 2.1.3
    // refreshes a credential in place, keeping its ID:
    // packages/core/src/integration.ts:736 credentials.update(credential.id, ...).)
    await wait(1000);

    const second = await present();

    for (const [connection, refresh] of missing) {
      if (second.has(connection) || (await stored(refresh))) continue;

      known.delete(connection);
      await gateway.revoke(refresh, controller.signal).catch(() => undefined);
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

  // retryLater lists the models again after a failed listing; it only ever
  // repeats GET /v1/models, never an inference request. OpenCode finds the
  // provider's models only here, and a session on a model it cannot find
  // fails with "Model unavailable", so a failed listing (the gateway
  // restarting, the network down) must not stand until the next credential
  // event. It stops on:
  //   - HTTP 401: the sign-in is refused; OpenCode's refresh sends a credential event, which lists again;
  //   - HTTP 403, once forbiddenRetriesAtCap retries at the cap were denied too: logged once;
  //     a credential event or restarting OpenCode lists again;
  //   - the plugin stopping.
  const retryLater = (error: unknown) => {
    // By code, not class: the Gateway passed in may come from another copy of gateway.ts.
    const code = (error as Partial<GatewayError> | undefined)?.code;

    if (code === "unauthorized" || retrying || controller.signal.aborted) return;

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
      } while (loaded !== requested && !controller.signal.aborted);
    } finally {
      // Cleared in the same turn as the last check of `requested`, so a change
      // arriving now starts a new drain instead of being lost.
      running = undefined;
    }

    failing = failed !== undefined;

    if (failed === undefined) {
      failures = 0;
      forbiddenAtCap = 0;
    } else {
      retryLater(failed.error);
    }
  };

  const sync = (): Promise<void> => {
    if (running !== undefined) {
      requested += 1;

      return running;
    }

    running = drain();

    return running;
  };

  void (async () => {
    try {
      for await (const event of ctx.event.subscribe({ signal: controller.signal })) {
        if (event.type === "credential.updated" || event.type === "credential.switched") {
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

  await sync();

  return () => {
    controller.abort();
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
 * messagesVariants.
 */
export function openCodeModel(gateway: Gateway, model: GatewayModel): Model.Info {
  const id = model.id as Model.ID;
  const context = model.contextLength ?? defaultContext;
  const output = Math.min(outputLimit, context);
  const messages = model.wire === "anthropic-messages";

  return {
    id,
    modelID: id,
    providerID: gateway.profile.provider as Provider.ID,
    name: model.name,
    ...(messages ? { package: "@opencode/ai/providers/anthropic-compatible" } : {}),
    capabilities: { tools: true, input: ["text"], output: ["text"] },
    variants: messages
      ? messagesVariants(model, output)
      : model.reasoningLevels.filter((level) => level !== "none").map((level) => variant(level, { reasoningEffort: level })),
    time: { released: 0 },
    cost: [],
    status: "active",
    enabled: true,
    limit: { context, output },
  };
}

type Variant = Model.Info["variants"][number];

function variant(id: string, settings: Record<string, unknown>): Variant {
  return { id: id as Variant["id"], settings };
}

// claudeInfo is OpenCode 2.1.3's (packages/core/src/variant.ts), on the
// gateway's model ID: the family and version, whether the model needs manual
// thinking (budget_tokens: 3.7 and 4.x before 4.6) and whether it always thinks.
function claudeInfo(id: string) {
  const familyFirst = /(?:claude-)?(opus|sonnet|haiku|fable|mythos)-(\d+)(?:[.-](\d+))?/i.exec(id);
  const versionFirst = /claude-(\d+)(?:[.-](\d+))?-(opus|sonnet|haiku|fable|mythos)/i.exec(id);
  const family = (familyFirst?.[1] ?? versionFirst?.[3])?.toLowerCase();
  const major = Number(familyFirst?.[2] ?? versionFirst?.[1]);
  const minor = Number(familyFirst?.[3] ?? versionFirst?.[2] ?? 0);

  return {
    opus45: family === "opus" && major === 4 && minor === 5,
    manual: (major === 3 && minor === 7) || (major === 4 && minor < 6),
    // Fable, Mythos and Opus/Sonnet 5.5 and later refuse disabled thinking
    // (HTTP 400), so they get no `none` variant.
    always:
      family === "fable" ||
      family === "mythos" ||
      id.toLowerCase().includes("mythos-preview") ||
      ((family === "opus" || family === "sonnet") && (major > 5 || (major === 5 && minor >= 5))),
  };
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

  const info = claudeInfo(model.id);

  if (info.manual && !info.opus45) {
    const maximum = Math.min(anthropicOutputTokenMax - 1, output - 1);
    if (maximum <= 0) return [];

    const high = Math.min(Math.max(1024, Math.floor((maximum + 1) / 2)), maximum);

    return [
      variant("high", { thinking: { type: "enabled", budgetTokens: high } }),
      variant("max", { thinking: { type: "enabled", budgetTokens: maximum } }),
    ];
  }

  const budget = Math.min(16_000, output - 1);

  if (info.opus45 && budget < 1024) return [];

  const thinking = info.opus45 ? { type: "enabled", budgetTokens: budget } : { type: "adaptive", display: "summarized" };

  return model.reasoningLevels
    .filter((level) => !info.always || level !== "none")
    .map((level) => (level === "none" ? variant(level, { thinking: { type: "disabled" } }) : variant(level, { thinking, effort: level })));
}
