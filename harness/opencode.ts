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

import { createGateway, type Gateway, type GatewayModel, loadProfile } from "./gateway.ts";

// The harness view lists no output limit; this is hep's OpenCode limit.
const outputLimit = 16_384;
const defaultContext = 128_000;
const methodID = "device";

// The connection a provider inventory is bound to (@opencode/plugin does not
// export the client's ConnectionInfo name).
type Connection = NonNullable<Awaited<ReturnType<Plugin.Context["integration"]["connection"]["active"]>>>;
type Inventory = { info: Provider.Info; models: Model.Info[]; sourceConnection: Connection };

const plugin: Plugin.Plugin = {
  id: "hepos.gateway",
  setup: (ctx) => setup(ctx, createGateway(loadProfile(new URL("./profile.json", import.meta.url)))),
};

export default plugin;

/** Registers the integration and the provider; the default export passes the installed profile. */
export async function setup(ctx: Plugin.Context, gateway: Gateway): Promise<() => void> {
  const id = gateway.profile.provider;
  const controller = new AbortController();
  const credential = (tokens: { access: string; refresh: string; expires: number }) =>
    ({ type: "oauth", methodID, access: tokens.access, refresh: tokens.refresh, expires: tokens.expires }) as Credential.OAuth;

  await ctx.integration.transform((editor) => {
    editor.update(id, (integration) => {
      integration.name = gateway.profile.name;
    });
    editor.method.update({
      integrationID: id,
      method: { id: methodID, type: "oauth", label: `Sign in to ${gateway.profile.name}` },
      async authorize() {
        const device = await gateway.startDeviceLogin(controller.signal);
        const callback = device.complete(controller.signal).then(credential);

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
      refresh: async (current) => credential(await gateway.refresh(current.refresh, controller.signal)),
    });
  });

  let inventory: Inventory | undefined;

  await ctx.provider.transform((editor) => {
    if (inventory !== undefined) editor.add(inventory);
  });

  // sync lists the active connection's models; runs never overlap, and a
  // change during a run schedules one more.
  let running: Promise<void> | undefined;
  let again = false;

  const load = async () => {
    const connection = await ctx.integration.connection.active(id);
    let next: Inventory | undefined;

    if (connection !== undefined) {
      const value = await ctx.integration.connection.resolve(connection);

      if (value?.type === "oauth") {
        const models = await gateway.models(value.access, controller.signal);

        next = {
          info: openCodeProvider(gateway),
          models: models.map((model) => openCodeModel(gateway, model)),
          sourceConnection: connection,
        };
      }
    }

    if (controller.signal.aborted) return;

    // Signed out (OpenCode has no logout hook): tell hep gateway status.
    if (next === undefined) await gateway.signedOut();

    inventory = next;
    await ctx.provider.reload();
  };

  const sync = (): Promise<void> => {
    if (running !== undefined) {
      again = true;

      return running;
    }

    running = (async () => {
      do {
        again = false;

        try {
          await load();
        } catch {
          // The previous inventory stays; status_file records the failure.
        }
      } while (again && !controller.signal.aborted);
    })().finally(() => {
      running = undefined;
    });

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
 * the access token as a bearer token.
 */
export function openCodeModel(gateway: Gateway, model: GatewayModel): Model.Info {
  const id = model.id as Model.ID;
  const context = model.contextLength ?? defaultContext;

  return {
    id,
    modelID: id,
    providerID: gateway.profile.provider as Provider.ID,
    name: model.name,
    ...(model.wire === "anthropic-messages" ? { package: "@opencode/ai/providers/anthropic-compatible" } : {}),
    capabilities: { tools: true, input: ["text"], output: ["text"] },
    variants: [],
    time: { released: 0 },
    cost: [],
    status: "active",
    enabled: true,
    limit: { context, output: Math.min(outputLimit, context) },
  };
}
