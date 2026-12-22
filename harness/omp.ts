// hepos Gateway extension for omp (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. `/login <provider>` signs in through the browser (omp
// opens the issuer; the issuer redirects to a loopback callback), or with the
// device grant over SSH or without a display; omp stores the rotating tokens
// and refreshes them through refreshToken.

import type { ExtensionAPI, ProviderConfig, ProviderModelConfig } from "@oh-my-pi/pi-coding-agent";

import {
  claudeThinking,
  createGateway,
  finishBrowserLogin,
  type Gateway,
  type GatewayModel,
  loadProfile,
  outputLimit,
  type Spending,
  type SpendingBudget,
  type Spent,
} from "./gateway.ts";

const defaultContextWindow = 128_000;
// omp refreshes once `expires` is less than 60 s away (OAUTH_REFRESH_SKEW_MS).
const ompRefreshSkewMs = 60_000;
/** omp asks the gateway for spending at most this often, however often the person does. */
const spendingCacheMs = 60_000;

export default function heposGateway(pi: ExtensionAPI): void {
  register(pi, createGateway(loadProfile(new URL("./profile.json", import.meta.url))));
}

/** Registers the profile's provider; the default export passes the installed profile. */
export function register(pi: Pick<ExtensionAPI, "registerProvider">, gateway: Gateway): void {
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
    // omp passes no key both when signed out and when the access token
    // expired: its discovery of extension providers reads the key without
    // refreshing it. An empty list would replace the cached catalog, and with
    // no hep model left to pick nothing refreshes the token again, so the
    // person would have to sign in anew. A failed discovery keeps the cached
    // list; the next request refreshes the token.
    async fetchDynamicModels(apiKey) {
      if (apiKey === undefined || apiKey === "") {
        throw new Error(
          `${gateway.profile.name}: no current access token, so the model list was not refreshed; ` +
            `the next request renews an expired sign-in (signed out: /login ${gateway.profile.provider})`,
        );
      }

      return (await gateway.models(apiKey)).map(ompModel);
    },
    usage: {
      id: gateway.profile.provider,
      minRefreshIntervalMs: spendingCacheMs,
      failureBackoffMs: spendingCacheMs,
      // omp reads null or an error as "no usage data".
      async fetchUsage({ provider, credential, signal }) {
        if (credential.accessToken === undefined) return null;

        const spending = await gateway.spending(credential.accessToken, signal);

        return spending && ompUsage(spending, provider, gateway.profile.name);
      },
    },
  };

  pi.registerProvider(gateway.profile.provider, config);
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

type UsageReport = NonNullable<Awaited<ReturnType<NonNullable<ProviderConfig["usage"]>["fetchUsage"]>>>;
type UsageLimit = UsageReport["limits"][number];

// omp's status line shows windows by these IDs: today's and this week's.
const windows = {
  day: { id: "1d", label: "today" },
  week: { id: "7d", label: "this week" },
  month: { id: "monthly", label: "this month" },
  lifetime: { id: "lifetime", label: "all time" },
};

/** The person's spending as omp shows a provider's usage. */
export function ompUsage(spending: Spending, provider: string, name: string): UsageReport {
  const limits = spending.budgets.map((budget, index) => budgetLimit(budget, provider, index));

  // An own monthly budget already says what the month cost.
  if (!spending.budgets.some((budget) => !budget.shared && budget.period === "month")) {
    limits.unshift({
      id: `${provider}:month`,
      label: `Your spend ${windows.month.label}`,
      scope: { provider, windowId: windows.month.id },
      window: { id: windows.month.id, label: windows.month.label, resetsAt: spending.resetsAt },
      amount: { unit: "usd", used: spending.spent.usd },
      status: "ok",
      notes: unknownCharges(spending.spent),
    });
  }

  return {
    provider,
    fetchedAt: Date.now(),
    limits,
    notes: [name, "Approximate: running requests not counted"],
  };
}

function budgetLimit(budget: SpendingBudget, provider: string, index: number): UsageLimit {
  const { id, label } = windows[budget.period];
  const base = {
    id: `${provider}:budget:${String(index)}`,
    window: { id, label, ...(budget.resetsAt === undefined ? {} : { resetsAt: budget.resetsAt }) },
  };

  if (budget.shared) {
    // 0 means under 5% left. Told as none left, omp would call the person's
    // shorter budgets blocked too.
    const left = Math.max(budget.remainingPercent, 5);

    return {
      ...base,
      label: `Shared budget ${label}`,
      scope: { provider, windowId: id, shared: true },
      amount: { unit: "percent", usedFraction: (100 - left) / 100, remainingFraction: left / 100 },
      status: left <= 10 ? "warning" : "ok",
      notes: [budget.remainingPercent === 0 ? "Less than 5% left, or none" : "Share left is rounded down to 5%"],
    };
  }

  // A zero budget admits nothing, so it is used up from the start.
  const used = budget.limitUSD === 0 ? 1 : budget.spent.usd / budget.limitUSD;

  return {
    ...base,
    label: `Your budget ${label}`,
    scope: { provider, windowId: id },
    amount: { unit: "usd", used: budget.spent.usd, limit: budget.limitUSD, usedFraction: used, remainingFraction: Math.max(0, 1 - used) },
    status: used >= 1 ? "exhausted" : used >= 0.9 ? "warning" : "ok",
    notes: [...(used >= 1 ? ["Limit reached: new requests may be refused until it resets"] : []), ...unknownCharges(budget.spent)],
  };
}

function unknownCharges(spent: Spent): string[] {
  if (spent.unknown === 0) return [];

  return [
    spent.unknown === 1
      ? "1 request without a known charge is not included"
      : `${String(spent.unknown)} requests without a known charge are not included`,
  ];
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
