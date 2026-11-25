// hepos Gateway plugin for OpenCode 2.1.3 (hep-cli#10). hep installs it as
// <config dir>/plugins/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json; OpenCode discovers the directory itself. `opencode auth
// login` (or /connect) signs in with the device grant; OpenCode stores the
// rotating tokens and refreshes them through `refresh`. The provider's models
// are the signed-in person's, bound to the connection that listed them.
//
// The default export is the plain object `Plugin.define` returns, so the
// plugin imports nothing from @opencode/plugin at runtime.

import type { Credential, Model, Plugin, Provider } from "@opencode/plugin";

import {
  createGateway,
  type Gateway,
  type GatewayModel,
  loadProfile,
  type Tokens,
} from "./gateway.ts";

// The harness view lists no output limit; this is hep's OpenCode limit.
const outputLimit = 16_384;
const defaultContext = 128_000;
const methodID = "device";
// OpenCode refreshes a credential once `expires` is less than 5 minutes away
// (Integration.connection.resolve).
const openCodeRefreshSkewMs = 300_000;

// The connection a provider inventory is bound to (@opencode/plugin does not
// export the client's ConnectionInfo name).
type Connection = NonNullable<Awaited<ReturnType<Plugin.Context["integration"]["connection"]["active"]>>>;
type Inventory = { info: Provider.Info; models: Model.Info[]; sourceConnection: Connection };

export interface SetupOptions {
  /** Waits between checks that OpenCode stored a sign-in (default 500 ms). */
  readonly wait?: (ms: number) => Promise<void>;
}

/** The plugin ID: one per installed provider, so hep-qa and hep installs load side by side. */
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
        // One attempt at a time: a new /connect ends the previous one's polling.
        attempt?.abort();

        const current = new AbortController();
        const signal = AbortSignal.any([controller.signal, current.signal]);

        attempt = current;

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

    // Signed out: tell hep gateway status.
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
  let again = false;

  const drain = async () => {
    try {
      do {
        again = false;

        try {
          await load();
        } catch {
          // The previous inventory stays; status_file records the failure.
        }
      } while (again && !controller.signal.aborted);
    } finally {
      // Cleared in the same turn as the last check of `again`, so a change
      // arriving now starts a new drain instead of being lost.
      running = undefined;
    }
  };

  const sync = (): Promise<void> => {
    if (running !== undefined) {
      again = true;

      return running;
    }

    running = drain();

    return running;
  };

  void (async () => {
    try {
      for await (const event of ctx.event.subscribe({ signal: controller.signal })) {
        if (event.type === "credential.updated" || event.type === "credential.switched") void sync();
      }
    } catch {
      // The subscription ends with the plugin.
    }
  })();

  await sync();

  return () => controller.abort();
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
 * the access token as a bearer token. Each reasoning level other than `none`
 * is a variant: Chat Completions' reasoningEffort, Messages' effort.
 */
export function openCodeModel(gateway: Gateway, model: GatewayModel): Model.Info {
  const id = model.id as Model.ID;
  const context = model.contextLength ?? defaultContext;
  const messages = model.wire === "anthropic-messages";

  return {
    id,
    modelID: id,
    providerID: gateway.profile.provider as Provider.ID,
    name: model.name,
    ...(messages ? { package: "@opencode/ai/providers/anthropic-compatible" } : {}),
    capabilities: { tools: true, input: ["text"], output: ["text"] },
    variants: model.reasoningLevels
      .filter((level) => level !== "none")
      .map((level) => ({
        id: level as Model.Info["variants"][number]["id"],
        // As OpenCode 2.1.3's own variants (packages/core/src/variant.ts
        // anthropicMessages, openaiChat): Messages takes adaptive thinking
        // plus effort, Chat Completions reasoningEffort.
        settings: messages
          ? { thinking: { type: "adaptive", display: "summarized" }, effort: level }
          : { reasoningEffort: level },
      })),
    time: { released: 0 },
    cost: [],
    status: "active",
    enabled: true,
    limit: { context, output: Math.min(outputLimit, context) },
  };
}
