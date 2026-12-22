// hepos Gateway extension for omp (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. `/login <provider>` signs in through the browser (omp
// opens the issuer; the issuer redirects to a loopback callback), or with the
// device grant over SSH or without a display; omp stores the rotating tokens
// and refreshes them through refreshToken.

import type { ExtensionAPI, ExtensionContext, ProviderConfig, ProviderModelConfig } from "@oh-my-pi/pi-coding-agent";

import {
  claudeThinking,
  createGateway,
  finishBrowserLogin,
  type Gateway,
  type GatewayModel,
  listSettled,
  loadProfile,
  outputLimit,
  sameFacts,
} from "./gateway.ts";

const defaultContextWindow = 128_000;
// omp refreshes once `expires` is less than 60 s away (OAUTH_REFRESH_SKEW_MS).
const ompRefreshSkewMs = 60_000;

export default function heposGateway(pi: ExtensionAPI): void {
  register(pi, createGateway(loadProfile(new URL("./profile.json", import.meta.url))));
}

type Host = Pick<ExtensionAPI, "registerProvider" | "on" | "setModel"> & {
  pi: Pick<ExtensionAPI["pi"], "VERSION" | "settings" | "discoverAuthStorage">;
};

/** Registers the profile's provider; the default export passes the installed profile. */
export function register(pi: Host, gateway: Gateway): void {
  const { provider } = gateway.profile;
  const reader = `omp ${pi.pi.VERSION}`;
  let listing: Promise<ProviderModelConfig[]> | undefined;

  // omp passes no key both when signed out and when the access token expired:
  // its discovery reads the key without refreshing it. Its own credential
  // store renews an expired one and keeps the rotated tokens, as it does for
  // a request.
  const list = async (apiKey: string | undefined) => {
    const key = apiKey === undefined || apiKey === "" ? await renewedKey(pi, provider) : apiKey;

    if (key === undefined) {
      // Not an empty list, which would replace the saved one.
      throw new Error(`${gateway.profile.name}: no current sign-in, so the model list was not refreshed (signed out: /login ${provider})`);
    }

    await gateway.signedIn(key);

    return (await gateway.models(key, undefined, reader)).map(ompModel);
  };
  const config: ProviderConfig = {
    baseUrl: gateway.openaiBaseUrl,
    api: "openai-completions",
    headers: { ...gateway.headers },
    oauth: {
      name: gateway.profile.name,
      async login(callbacks) {
        if (gateway.browserSignIn()) {
          const login = await gateway.startBrowserLogin(callbacks.signal);
          const manual = callbacks.onManualCodeInput?.bind(callbacks);

          // omp's login dialog opens the browser at url itself.
          callbacks.onAuth({
            url: login.url,
            instructions: `Sign in to ${gateway.profile.name} in the browser window that opens`,
          });
          callbacks.onProgress?.("Waiting for the browser sign-in...");

          const tokens = await finishBrowserLogin(login, {
            signal: callbacks.signal,
            manual,
            report: (message) => callbacks.onProgress?.(message),
          });

          return gateway.hostTokens(tokens, ompRefreshSkewMs);
        }

        const device = await gateway.startDeviceLogin(callbacks.signal);

        // omp has no device-code callback: its own device flows use onAuth.
        callbacks.onAuth({
          url: device.verificationUriComplete ?? device.verificationUri,
          instructions: `Enter code ${device.userCode} at ${device.verificationUri} to sign in to ${gateway.profile.name}`,
        });

        return gateway.hostTokens(await device.complete(callbacks.signal), ompRefreshSkewMs);
      },
      refreshToken: async (credentials, signal?: AbortSignal) =>
        gateway.hostTokens(await gateway.refresh(credentials.refresh, signal), ompRefreshSkewMs),
      getApiKey: (credentials) => credentials.access,
    },
    // omp's own startup pass and keepListCurrent may ask at the same time.
    fetchDynamicModels: (apiKey) =>
      (listing ??= list(apiKey).finally(() => {
        listing = undefined;
      })),
  };

  pi.registerProvider(provider, config);
  keepListCurrent(pi, gateway, reader);
}

async function renewedKey({ pi }: Host, provider: string): Promise<string | undefined> {
  const storage = await pi.discoverAuthStorage();

  try {
    return storage.credentials.hasOAuth(provider) ? await storage.keys.get(provider) : undefined;
  } finally {
    storage.close();
  }
}

/**
 * omp reuses a saved model list for two hours without asking the extension,
 * so after an upgrade the list lacks what the new hep reads: prices, limits
 * and reasoning levels. This fetches such a list once a session starts, and
 * holds the first prompt until its model has the new facts.
 */
function keepListCurrent(pi: Host, gateway: Gateway, reader: string): void {
  const { provider, name } = gateway.profile;
  let updating: Promise<void> | undefined;
  let warned = false;

  const update = async ({ modelRegistry }: ExtensionContext) => {
    if (!modelRegistry.authStorage.credentials.hasOAuth(provider) || (await gateway.listCurrent(reader))) return;

    // Keeps the saved list when the gateway cannot be reached.
    await modelRegistry.refreshDiscoverableProviders([provider], "online");
  };

  // A cost cap needs the prices, so it waits for the gateway's answer or its time limit.
  const ready = async () => {
    await listSettled(updating);

    if (updating && (await costCap(pi)) !== undefined) await updating;
  };

  pi.on("session_start", (_event, ctx) => {
    // Subagents share the main session's list.
    if (ctx.agent.kind !== "main") return;

    updating = update(ctx).catch(() => {
      // The saved list stays in use; the next session tries again.
    });
  });

  // Before omp titles the session, which may use a hep model too.
  pi.on("input", async (event) => {
    if (!event.text.startsWith("/")) await ready();
  });

  pi.on("before_agent_start", async (_event, ctx) => {
    await ready();

    const used = ctx.model;
    if (used?.provider !== provider) return;

    // The session holds its model as the saved list had it.
    const listed = ctx.modelRegistry.find(provider, used.id) ?? used;
    if (!sameFacts(used, listed)) await pi.setModel(listed);

    if (warned || Object.values(listed.cost).some((rate) => rate !== 0) || (await costCap(pi)) === undefined) return;

    warned = true;
    const message = `${name}: the price of ${listed.id} is unknown, so --max-cost cannot stop this session.`;

    if (ctx.hasUI) ctx.ui.notify(message, "warning");
    else process.stderr.write(`${message}\n`);
  });
}

// The person's `--max-cost` or session.maxCost setting.
async function costCap({ pi }: Host): Promise<unknown> {
  const { lookup } = await import("@oh-my-pi/pi-coding-agent/config/registry");

  return lookup("session.maxCost")?.get(pi.settings);
}

/**
 * One omp model. Both wires use the provider's `<gateway>/v1` base: omp's
 * Anthropic Messages adapter drops a trailing /v1 itself.
 */
export function ompModel(model: GatewayModel): ProviderModelConfig {
  const contextWindow = model.contextLength ?? defaultContextWindow;

  return {
    id: model.id,
    name: model.name,
    api: model.wire,
    reasoning: model.reasoning,
    ...reasoningControls(model),
    input: model.images ? ["text", "image"] : ["text"],
    cost: model.cost ?? { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: outputLimit(model, contextWindow),
  };
}

type Thinking = NonNullable<ProviderModelConfig["thinking"]>;
type Effort = Thinking["efforts"][number];

// omp's reasoning depths, lowest first.
const ladder = ["minimal", "low", "medium", "high", "xhigh", "max"];

/**
 * The model's own reasoning levels and how the gateway takes them, so omp
 * offers exactly those and sends no requests of its own to find out. Without
 * a level omp knows, omp keeps finding out by itself.
 *
 * On Chat Completions the gateway takes `reasoning_effort` with a listed
 * level and refuses any other, so omp's per-model rewrites are switched off.
 * Turning thinking off sends `none` where it is listed. A Claude model before
 * 5 thinks only when asked, so the field is left out; every other model gets
 * its lowest level.
 *
 * On Anthropic Messages the gateway forwards Claude requests as they are, so
 * the thinking form is the one the Claude version takes; it maps adaptive
 * thinking with an effort onto any other model's nearest level. That wire has
 * no `minimal`.
 */
function reasoningControls(model: GatewayModel): Pick<ProviderModelConfig, "thinking" | "compat"> {
  const messages = model.wire === "anthropic-messages";
  const efforts = ladder.filter((level): level is Effort => model.reasoningLevels.includes(level) && !(messages && level === "minimal"));

  if (efforts.length === 0) return {};

  const claude = claudeThinking(model.id);
  const listsNone = model.reasoningLevels.includes("none");

  if (messages) {
    const mode = claude?.opus45 ? "anthropic-budget-effort" : claude?.manual ? "budget" : "anthropic-adaptive";

    return {
      thinking: { mode, efforts },
      ...(listsNone && !claude?.always ? { compat: { disabledThinking: "disabled" } } : {}),
    };
  }

  const stops = listsNone || (claude !== undefined && claude.major < 5);

  return {
    thinking: { mode: "effort", efforts, requiresEffort: !stops },
    compat: {
      thinkingFormat: "openai",
      supportsReasoningEffort: true,
      omitReasoningEffort: false,
      reasoningEffortMap: Object.fromEntries(efforts.map((level) => [level, level])),
      reasoningDisableMode: listsNone ? "none-effort" : stops ? "omit" : "lowest-effort",
    },
  };
}
