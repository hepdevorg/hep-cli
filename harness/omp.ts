// hepos Gateway extension for omp (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. `/login <provider>` signs in through the browser (omp
// opens the issuer; the issuer redirects to a loopback callback), or with the
// device grant over SSH or without a display; omp stores the rotating tokens
// and refreshes them through refreshToken.

import type { ExtensionAPI, ExtensionContext, ProviderConfig, ProviderModelConfig } from "@oh-my-pi/pi-coding-agent";
import type { buildModel } from "@oh-my-pi/pi-catalog/build";

import {
  agentCacheTokens,
  CacheLives,
  claudeThinking,
  createGateway,
  finishBrowserLogin,
  type Gateway,
  type GatewayModel,
  inConversation,
  isRecord,
  listLate,
  listOwner,
  type ListUpdate,
  listUpdate,
  loadProfile,
  outputLimit,
  pastRequests,
  sameFacts,
  withHourCache,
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
  const list = modelLister(pi, gateway, reader);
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
    fetchDynamicModels: (apiKey) => list(apiKey === "" ? undefined : apiKey),
  };

  pi.registerProvider(provider, config);
  keepListCurrent(pi, gateway, reader);
  keepCacheAfterPause(pi, gateway);
  nameAgents(pi, gateway);
}

/**
 * Lists the models for one key. omp's own startup pass and keepListCurrent may
 * ask at the same time: they share one renewal, and one listing per account
 * and workspace.
 */
function modelLister(pi: Host, gateway: Gateway, reader: string) {
  const { provider, name } = gateway.profile;
  const listings = new Map<string, Promise<ProviderModelConfig[]>>();
  let renewing: Promise<string> | undefined;
  let calls = 0;
  // The latest call whose account is known. A call counts from its start: a
  // renewal may end after someone else signed in.
  let newest: { call: number; owner?: string } = { call: 0 };
  const superseded = (owner: string) => newest.owner !== owner;

  // omp passes no key both when signed out and when the access token expired:
  // its discovery reads the key without refreshing it. Its own credential
  // store renews an expired one and keeps the rotated tokens, as it does for
  // a request.
  const renewedKey = async (call: number) => {
    const storage = await pi.pi.discoverAuthStorage();

    try {
      // Not an empty list, which would replace the saved one.
      if (!storage.credentials.hasOAuth(provider)) {
        throw new Error(`${name}: signed out, so the model list was not refreshed (sign in: /login ${provider})`);
      }

      const key = await storage.keys.get(provider).catch(() => undefined);
      if (key !== undefined) return key;

      const message = `${name}: the expired sign-in could not be renewed, so the model list was not refreshed`;

      if (newest.call < call) await gateway.listFailed(reader, message);
      throw new Error(message);
    } finally {
      storage.close();
    }
  };

  const listFor = async (owner: string, key: string) => {
    // Someone else signed in meanwhile: omp would keep this list as theirs.
    const current = () => {
      if (superseded(owner)) throw new Error(`${name}: the sign-in changed while its models were listed`);
    };

    current();
    await gateway.signedIn(key);

    const models = await gateway.models(key, undefined, reader);
    const rules = await ompRules();

    current();

    return models.map((model) =>
      withServingLimits(ompModel(model), model.servingModels, rules, { provider, baseUrl: gateway.openaiBaseUrl }),
    );
  };

  return async (apiKey: string | undefined) => {
    const call = ++calls;
    const key =
      apiKey ??
      (await (renewing ??= renewedKey(call).finally(() => {
        renewing = undefined;
      })));
    const owner = listOwner(key);
    let listing = listings.get(owner);

    if (call > newest.call) newest = { call, owner };

    if (listing === undefined) {
      listing = listFor(owner, key).finally(() => {
        listings.delete(owner);
      });
      listings.set(owner, listing);
    }

    return listing;
  };
}

/**
 * omp reuses a saved model list for two hours without asking the extension,
 * so after an upgrade the list lacks what the new hep reads: prices, limits
 * and reasoning levels. This fetches such a list once a session starts, and
 * holds the first prompt to a hep model until that model has the new facts.
 */
function keepListCurrent(pi: Host, gateway: Gateway, reader: string): void {
  const { provider, name } = gateway.profile;
  let updating: ListUpdate | undefined;
  const warned = new Set<string>();

  const update = async ({ modelRegistry }: ExtensionContext) => {
    if (!modelRegistry.authStorage.credentials.hasOAuth(provider)) return;
    // A cost cap needs the prices, so it also retries a listing that just failed.
    if (!(await gateway.listDue(reader, await costCapped(pi)))) return;

    // Keeps the saved list when the gateway cannot be reached.
    await modelRegistry.refreshDiscoverableProviders([provider], "online");
  };

  pi.on("session_start", (_event, ctx) => {
    // Subagents share the main session's list.
    if (ctx.agent.kind === "main") updating = listUpdate(update(ctx));
  });

  // Never earlier, as in `input`: from here on Esc cancels the prompt.
  pi.on("before_agent_start", async (_event, ctx) => {
    if (ctx.model?.provider !== provider) return;

    const capped = await costCapped(pi);

    // Another prompt may be done waiting first.
    const pending = updating;

    if (pending) {
      if (await cancelledWhile(ctx, name, capped ? pending.done : pending.settled)) return;
      // Print mode may exit before the listing fails, so it is recorded now; one that still arrives replaces this.
      if (!pending.finished()) await gateway.listFailed(reader, listLate);
      // Later prompts have nothing to wait for; a late list is used when it arrives.
      updating = undefined;
    }

    // The session holds its model as the saved list had it.
    const used = ctx.model;
    const listed = ctx.modelRegistry.find(provider, used.id) ?? used;
    if (!sameFacts(used, listed)) await pi.setModel(listed);

    if (!capped || warned.has(listed.id) || Object.values(listed.cost).some((rate) => rate !== 0)) return;
    if (await gateway.listedFree(reader, listed.id)) return;

    warned.add(listed.id);
    tell(ctx, `${name}: no price is known for ${listed.id}, so --max-cost cannot count it.`);
  });
}

function tell(ctx: ExtensionContext, message: string): void {
  if (ctx.hasUI) ctx.ui.notify(message, "warning");
  else process.stderr.write(`${message}\n`);
}

// Ctrl+C, as a plain byte or in the kitty keyboard protocol.
const interrupt = ["\u0003", "\u001b[99;5u", "\u001b[99;5:1u"];

/**
 * Waits for the list, says so, and reports whether omp cancelled the prompt
 * instead: omp then drops it, but only once its handlers return. A key does
 * not tell, since omp may use the same Esc to close a suggestion. A cancelled
 * session does: it is idle although its prompt is still being prepared.
 */
async function cancelledWhile(ctx: ExtensionContext, name: string, list: Promise<void>): Promise<boolean> {
  const cancelled = Promise.withResolvers<boolean>();
  const doing = "Updating hepos prices and limits…";
  let ended = (): void => undefined;

  if (ctx.mode === "tui") {
    ctx.ui.setWorkingMessage(doing);

    const stop = ctx.ui.onTerminalInput((data) => {
      if (!interrupt.includes(data)) return undefined;

      // omp cancels the prompt on Esc itself; Ctrl+C would only clear the composer.
      ctx.abort();

      return { consume: true };
    });

    ended = () => {
      stop();
      ctx.ui.setWorkingMessage();
    };
  } else if (ctx.hasUI) {
    ctx.ui.setStatus("hepos-list", doing);
    ended = () => {
      ctx.ui.setStatus("hepos-list", undefined);
    };
  } else {
    const slow = setTimeout(() => {
      process.stderr.write(`${name}: updating prices and limits before the first request…\n`);
    }, 1000);

    ended = () => {
      clearTimeout(slow);
    };
  }

  const busy = !ctx.isIdle();
  const watch = setInterval(() => {
    if (busy && ctx.isIdle()) cancelled.resolve(true);
  }, 50);
  const result = await Promise.race([list.then(() => false), cancelled.promise]);

  clearInterval(watch);
  ended();

  return result;
}

/**
 * Asks for Claude's one-hour prompt cache once a conversation paused
 * (CacheLives). omp itself never asks through a gateway. An agent with a short
 * context stays at 5 minutes, and the person's own setting decides over this.
 */
function keepCacheAfterPause(pi: Host, gateway: Gateway): void {
  const lives = new CacheLives();

  pi.on("before_provider_request", async ({ payload }, ctx) => {
    const { model, agent } = ctx;
    if (!model || !isRecord(payload) || !inConversation(payload, ctx.getSystemPrompt()[0] ?? "")) return undefined;

    const history = () => pastRequests(ctx.sessionManager.getBranch());
    const atLeast = agent.kind === "sub" ? agentCacheTokens : 0;
    const paused = lives.hour(ctx.sessionManager.getSessionId(), Date.now(), history, atLeast);
    if (model.provider !== gateway.profile.provider) return undefined;

    const chosen = await cacheRetention(pi, agent.name);
    if (!(chosen === "auto" ? paused : chosen === "long") || !(await gateway.servedByAnthropic(model.id))) return undefined;

    return withHourCache(model.api, payload);
  });
}

// The agent names that are sent. A person's own agent may have the name of one
// omp ships, and omp does not say which it is. So `scout`, whose name alone
// would promise read-only work, is not here; the names that are promise nothing.
const namedAgents = new Set(["task", "reviewer", "security-reviewer"]);

/**
 * Says in each turn whether it serves the conversation or an agent, where the
 * Gateway asks for that: omp itself sends them all alike. It goes into the body
 * because omp gives an extension no hook for headers. A request with another
 * system prompt is left alone: it may be a side job, but also an advisor. And
 * no handler here is for compaction, since one makes omp stop compacting in the
 * background.
 */
function nameAgents(pi: Host, gateway: Gateway): void {
  pi.on("before_provider_request", async ({ payload }, ctx) => {
    const { model, agent, sessionManager } = ctx;
    if (!isRecord(payload) || model?.provider !== gateway.profile.provider) return undefined;
    if (!inConversation(payload, ctx.getSystemPrompt()[0] ?? "") || !(await gateway.takesHarnessContext(model.id))) return undefined;

    const id = sessionManager.getSessionId();
    const start = unanswered(sessionManager.getBranch()) ? { agent_start: true } : {};
    if (agent.kind === "main") return { ...payload, harness_context: { request_class: "main", session_id: id, ...start } };

    const conversation = conversationOf(sessionManager.getSessionFile());
    if (conversation === undefined) return undefined;

    return {
      ...payload,
      harness_context: {
        request_class: "subagent",
        session_id: conversation,
        agent_id: id,
        agent_type: namedAgents.has(agent.name) ? agent.name : "custom",
        ...start,
      },
    };
  });
}

/** The conversation an agent works for: omp keeps the agent's file in a folder named after that session. */
function conversationOf(file: string | undefined): string | undefined {
  return /^.*_([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})[/\\]/.exec(file ?? "")?.[1];
}

/** Whether a session starts here: no answer yet, copied from a parent or summed up either. A failed request is none. */
function unanswered(branch: readonly unknown[]): boolean {
  return !branch.some((entry) => {
    if (!isRecord(entry)) return false;
    const { type, message } = entry;

    return type === "compaction" || (isRecord(message) && message.role === "assistant" && message.stopReason !== "error");
  });
}

/**
 * How long the person wants prompt caches kept: their setting for this agent,
 * for all, or PI_CACHE_RETENTION; "auto" without one. Undefined when omp moved
 * its settings: a choice hep cannot read is not overruled.
 */
async function cacheRetention({ pi }: Host, agent: string): Promise<unknown> {
  try {
    const { lookup } = await import("@oh-my-pi/pi-coding-agent/config/registry");
    const agents = lookup("task.agentCacheRetentionOverrides")?.get(pi.settings);
    const own = isRecord(agents) ? agents[agent] : undefined;
    const setting = lookup("providers.cacheRetention");
    if (!setting) return undefined;

    const chosen = own ?? setting.get(pi.settings);
    const exported = process.env.PI_CACHE_RETENTION;

    return chosen === "auto" && (exported === "long" || exported === "short" || exported === "none") ? exported : chosen;
  } catch {
    return undefined;
  }
}

/** Whether the person set `--max-cost` or session.maxCost. */
async function costCapped({ pi }: Host): Promise<boolean> {
  try {
    const { lookup } = await import("@oh-my-pi/pi-coding-agent/config/registry");

    return lookup("session.maxCost")?.get(pi.settings) !== undefined;
  } catch {
    // An omp that moved its settings: the new prices still apply, only the longer wait and the notice are lost.
    return false;
  }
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

type Rules = typeof buildModel;

/** What omp itself knows about models. Undefined in an omp that moved it. */
async function ompRules(): Promise<Rules | undefined> {
  try {
    return (await import("@oh-my-pi/pi-catalog/build")).buildModel;
  } catch {
    return undefined;
  }
}

/**
 * omp tells from a model's ID what it refuses, such as a forced tool or a
 * temperature, and then leaves that out. A Virtual Model's ID tells it nothing,
 * so this asks omp about each model that may serve it and keeps the limits on
 * forced tools, sampling and thinking. An omp that cannot say lists it as before.
 */
export function withServingLimits(
  config: ProviderModelConfig,
  serving: readonly string[] | undefined,
  rules: Rules | undefined,
  host: { readonly provider: string; readonly baseUrl: string },
): ProviderModelConfig {
  if (!serving || !rules) return config;

  const { api = "openai-completions", thinking } = config;
  let models: ReturnType<Rules>[];

  try {
    models = serving.map((id) => rules({ ...config, ...host, api, id }));
  } catch {
    return config;
  }

  const refused = (key: "supportsForcedToolChoice" | "supportsSamplingParams") =>
    models.some((model) => new Map(Object.entries(model.compat ?? {})).get(key) === false) ? { [key]: false } : {};
  const compat = { ...config.compat, ...refused("supportsForcedToolChoice"), ...refused("supportsSamplingParams") };

  return {
    ...config,
    ...(Object.keys(compat).length > 0 ? { compat } : {}),
    // On Chat Completions reasoningControls has said all of it.
    ...(thinking && api === "anthropic-messages"
      ? {
          thinking: {
            ...thinking,
            ...(models.some((model) => model.thinking?.requiresEffort) ? { requiresEffort: true } : {}),
            ...(models.some((model) => model.thinking?.prefixBinding) ? { prefixBinding: true } : {}),
            ...(models.every((model) => model.thinking?.supportsDisplay) ? { supportsDisplay: true } : {}),
          },
        }
      : {}),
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
