// hepos Gateway extension for Pi 1.5.2 (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. Interactive `/login <provider>` signs in through the
// browser (Pi opens the issuer; the issuer redirects to a loopback callback),
// or with the device grant over SSH or without a display (the standalone
// `pi auth login` does not load extensions in 1.5.2).

import type { ExtensionAPI, ExtensionContext, ProviderConfig, ProviderModelConfig } from "@earendil-works/pi-coding-agent";

import { randomUUID } from "node:crypto";

import {
  CacheLives,
  createGateway,
  displayText,
  finishBrowserLogin,
  type Gateway,
  GatewayError,
  type GatewayModel,
  inConversation,
  isRecord,
  type ListUpdate,
  listUpdate,
  loadProfile,
  type ModelFacts,
  modelFacts,
  outputLimit,
  pastRequests,
  sameFacts,
  validModelID,
  withHourCache,
} from "./gateway.ts";

const defaultContextWindow = 128_000;
// Pi refreshes before inference once `expires` is less than 5 minutes away
// (DEFAULT_OAUTH_MINIMUM_VALIDITY_MS), but before its model catalog only once
// `expires` has passed. So `expires` stays refreshLeadMs before the token's
// own expiry, and inference refreshes 5 minutes earlier still.
const piRefreshSkewMs = 0;
// Names Pi's saved list in the status file.
const listReader = "pi";
const sessionHeader = "X-Session-ID";

type RefreshContext = Parameters<NonNullable<ProviderConfig["refreshModels"]>>[0];
type LoginCallbacks = Parameters<NonNullable<ProviderConfig["oauth"]>["login"]>[0];

export default function heposGateway(pi: ExtensionAPI): void {
  register(pi, createGateway(loadProfile(new URL("./profile.json", import.meta.url))));
}

/** Registers the profile's provider; the default export passes the installed profile. */
export function register(pi: Pick<ExtensionAPI, "registerProvider" | "on" | "setModel">, gateway: Gateway): void {
  const provider = gateway.profile.provider;
  // Ends a listing nobody waits for, but never the renewal before it, whose rotated tokens would be lost.
  const listing = new AbortController();
  const placeholder = randomUUID();
  const config: ProviderConfig = {
    name: gateway.profile.name,
    baseUrl: gateway.openaiBaseUrl,
    api: "openai-completions",
    headers: { ...gateway.headers, [sessionHeader]: placeholder },
    oauth: {
      name: gateway.profile.name,
      async login(callbacks) {
        try {
          return await signIn(gateway, callbacks);
        } catch (error) {
          // Pi says nothing about a sign-in the person cancelled only for exactly this message.
          if (callbacks.signal?.aborted || (error instanceof GatewayError && error.code === "cancelled")) {
            throw new Error("Login cancelled", { cause: error });
          }

          throw error;
        }
      },
      refreshToken: async (credentials, signal) => gateway.hostTokens(await gateway.refresh(credentials.refresh, signal), piRefreshSkewMs),
      getApiKey: (credentials) => credentials.access,
    },
    refreshModels: (context) => refreshModels(gateway, provider, context, listing.signal),
  };

  pi.registerProvider(provider, config);
  keepListCurrent(pi, gateway, listing);
  keepCacheAfterPause(pi, gateway);
  nameConversation(pi, placeholder);

  pi.on("message_end", ({ message }) => {
    if (message.role !== "assistant" || message.provider !== provider || message.stopReason !== "error") return undefined;

    const errorMessage = refusalText(gateway, message.errorMessage ?? "");

    return errorMessage === undefined ? undefined : { message: { ...message, errorMessage } };
  });
}

/**
 * Tells hepos which conversation a request belongs to. Pi's hook runs for
 * every provider and doesn't say which one a request goes to. Only the
 * registered provider sends the random placeholder, so only its requests get
 * the ID.
 */
function nameConversation(pi: Pick<ExtensionAPI, "on">, placeholder: string): void {
  pi.on("before_provider_headers", ({ headers }, ctx) => {
    if (headers[sessionHeader] === placeholder) headers[sessionHeader] = ctx.sessionManager.getSessionId();
  });
}

/**
 * Asks for Claude's one-hour prompt cache once a conversation paused
 * (CacheLives). PI_CACHE_RETENTION is the person's own choice: Pi applies it,
 * and this leaves the request alone.
 */
function keepCacheAfterPause(pi: Pick<ExtensionAPI, "on">, gateway: Gateway): void {
  const lives = new CacheLives();

  pi.on("before_provider_request", async ({ payload }, ctx) => {
    const { model } = ctx;
    if (!model || !isRecord(payload) || !inConversation(payload, ctx.getSystemPrompt())) return undefined;

    const history = () => pastRequests(ctx.sessionManager.getBranch());
    const paused = lives.hour(ctx.sessionManager.getSessionId(), Date.now(), history);
    if (!paused || process.env.PI_CACHE_RETENTION || model.provider !== gateway.profile.provider) return undefined;
    if (!(await gateway.servedByAnthropic(model.id))) return undefined;

    return withHourCache(model.api as string, payload);
  });
}

async function signIn(gateway: Gateway, callbacks: LoginCallbacks) {
  if (gateway.browserSignIn()) {
    const login = await gateway.startBrowserLogin(callbacks.signal);
    const manual = callbacks.onManualCodeInput?.bind(callbacks);

    // Pi's login dialog opens the browser at url itself.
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

    return gateway.hostTokens(tokens, piRefreshSkewMs);
  }

  const device = await gateway.startDeviceLogin(callbacks.signal);

  callbacks.onDeviceCode({
    userCode: device.userCode,
    verificationUri: device.verificationUriComplete ?? device.verificationUri,
    intervalSeconds: device.intervalSeconds,
    expiresInSeconds: device.expiresInSeconds,
  });

  return gateway.hostTokens(await device.complete(callbacks.signal), piRefreshSkewMs);
}

// The Gateway's own refusals by status, in the exact words of its `detail`. A
// provider's error, which the Gateway passes through, may have any other.
const refusalDetails: Readonly<Record<string, readonly string[]>> = {
  401: ["credential is not authorized", "workspace API token required", "admission is no longer authorized"],
  402: ["workspace credit balance exhausted"],
  429: [
    "workspace settled spending budget exceeded",
    "user quota requires action before inference",
    "creator quota exceeded; virtual models cannot substitute another candidate",
  ],
};
// The `hepos_code`s of a 401 that signing in again puts right.
const signInCodes: readonly unknown[] = ["sign_in_ended", "sign_in_required"];
const maxRefusal = 600;
const maxRequestID = 64;

/**
 * What a person reads when the Gateway says their sign-in ended or their
 * money ran out, in place of Pi's `<status> <JSON>`. Undefined for any other
 * error, a model provider's own 401, 402 or 429 included: those keep Pi's
 * text, which also decides whether Pi tries again.
 *
 * A newer Gateway puts an `error` object first, all that Pi keeps of the body
 * on Chat Completions, whose `hepos_code` no provider sends; an older one is
 * known only by its `detail`.
 */
export function refusalText(gateway: Gateway, text: string): string | undefined {
  const match = /^(401|402|429):? (\{.*\})$/s.exec(text);
  if (match === null) return undefined;

  let body: unknown;

  try {
    body = JSON.parse(match[2]);
  } catch {
    return undefined;
  }

  if (!isRecord(body)) return undefined;

  const [, status] = match;
  const { detail } = body;
  const error = isRecord(body.error) ? body.error : body;
  const marked = typeof error.hepos_code === "string" && error.hepos_code !== "";
  if (!marked && !refusalDetails[status].some((known) => known === detail)) return undefined;

  // Support needs the request's ID, and Pi keeps only this text.
  const id = error.request_id ?? body.request_id;
  const requestID = typeof id === "string" ? id.replace(/[^\w.:-]/g, "").slice(0, maxRequestID) : "";
  const request = requestID === "" ? "" : ` (request ${requestID})`;

  const message = typeof error.message === "string" ? error.message.replace(/[\p{Cc}\p{Cf}]/gu, "").slice(0, maxRefusal) : "";

  if (status === "401") {
    if (!marked || signInCodes.includes(error.hepos_code)) {
      return `Your hepos sign-in has ended. Run /login ${gateway.profile.provider}.${request}`;
    }

    // Another reason, such as two different credentials: the Gateway says what to do.
    return message === "" ? undefined : `${message}${request}`;
  }

  const fallback =
    status === "402"
      ? "This workspace is out of credits. Ask a workspace owner or admin to add some."
      : "You are out of budget in this workspace. Wait until it resets, or ask a workspace owner or admin to raise it.";
  const page = budgetPage(gateway.profile.gateway);

  return `${message || fallback}${page === undefined ? "" : ` Plans & budgets: ${page}`}${request}`;
}

// budgetPage is Plans & budgets in the console, which every hepos environment
// serves at app. beside the Gateway's gw. (hep's profiles, checked there).
function budgetPage(origin: string): string | undefined {
  const url = new URL(origin);
  if (!url.hostname.startsWith("gw.")) return undefined;

  return `https://app.${url.hostname.slice("gw.".length)}/?section=analytics&view=plans`;
}

/**
 * Pi's print mode only ever reads the saved model list, and its other modes
 * may start on it. After an upgrade that list lacks what the new hep reads:
 * prices, limits and image input. This fetches such a list once a session
 * starts, and holds the first prompt until its model has the new facts.
 */
function keepListCurrent(pi: Pick<ExtensionAPI, "on" | "setModel">, gateway: Gateway, listing: AbortController): void {
  const { provider } = gateway.profile;
  let updating: ListUpdate | undefined;

  const update = async ({ modelRegistry }: ExtensionContext) => {
    if (!modelRegistry.getProviderAuthStatus(provider).configured || !(await gateway.listDue(listReader))) return;

    // Pi renews an expired sign-in for this, and keeps the saved list when the gateway cannot be reached.
    await modelRegistry.refresh({ providers: [provider] });
  };

  // Print mode exits once nothing runs any more, so a late listing would hold up the script.
  const endListing = (ctx: ExtensionContext) => {
    if (ctx.mode === "print" || ctx.mode === "json") listing.abort();
  };

  pi.on("session_start", (_event, ctx) => {
    // The terminal interface refreshes every list itself, and a second refresh would cancel this one.
    if (ctx.mode !== "tui") updating = listUpdate(update(ctx));
  });

  pi.on("before_agent_start", async (_event, ctx) => {
    if (ctx.model?.provider !== provider) return;

    await updating?.settled;
    updating = undefined;
    endListing(ctx);

    // The session holds its model as the saved list had it.
    const listed = ctx.modelRegistry.find(provider, ctx.model.id);
    if (listed && !sameFacts(ctx.model, listed)) await pi.setModel(listed);
  });

  // A prompt to another provider's model does not wait, and may end first.
  pi.on("agent_end", (_event, ctx) => {
    endListing(ctx);
  });
}

// refreshModels fetches the signed-in person's models and keeps them for
// offline starts; offline, it serves the kept list. Signed out (Pi's /logout
// leaves no credential) it lists nothing and tells hep status.
async function refreshModels(
  gateway: Gateway,
  provider: string,
  context: RefreshContext,
  listing: AbortSignal,
): Promise<ProviderModelConfig[]> {
  const credential = context.credential;

  if (credential === undefined) {
    await gateway.signedOut();

    return [];
  }

  if (!context.allowNetwork || credential.type !== "oauth") {
    return (context.stored?.models ?? []).flatMap((model) => storedModel(gateway, provider, model));
  }

  await gateway.signedIn(credential.access);

  const models = await gateway.models(credential.access, AbortSignal.any([context.signal, listing]), listReader);

  await context.publish({
    persist: {
      models: models.map((model) => ({ ...piModel(gateway, model), provider })),
      checkedAt: Math.floor(Date.now() / 1000),
    },
  });

  return models.map((model) => piModel(gateway, model));
}

// StoredModel is one entry of the provider's persisted catalog (the library
// does not export the name).
type StoredModel = NonNullable<RefreshContext["stored"]>["models"][number];

// storedFacts checks a persisted model's facts as the gateway's listing is
// checked: the file may be stale or edited.
function storedFacts(model: StoredModel): ModelFacts {
  const micros = (usd: unknown) => (typeof usd === "number" ? Math.round(usd * 1e6) : usd);
  const cost: Record<string, unknown> = isRecord(model.cost) ? model.cost : {};

  return modelFacts({
    input_modalities: model.input,
    max_output_tokens: "maxTokens" in model ? model.maxTokens : undefined,
    pricing: {
      currency: "USD",
      input_micros_per_million: micros(cost.input),
      output_micros_per_million: micros(cost.output),
      cache_read_micros_per_million: micros(cost.cacheRead),
      cache_write_micros_per_million: micros(cost.cacheWrite),
    },
  });
}

// storedModel reads back a model refreshModels persisted. Only its ID, name,
// wire, reasoning, context, image input, output limit and price come from the
// file; the base URL is always the current profile's, so a stale or edited
// catalog cannot send the token elsewhere.
function storedModel(gateway: Gateway, provider: string, model: StoredModel): ProviderModelConfig[] {
  if (
    model.provider !== provider ||
    (model.type !== undefined && model.type !== "chat") ||
    (model.api !== "openai-completions" && model.api !== "anthropic-messages") ||
    typeof model.id !== "string" ||
    !validModelID.test(model.id) ||
    typeof model.name !== "string" ||
    !("contextWindow" in model) ||
    !Number.isSafeInteger(model.contextWindow) ||
    model.contextWindow <= 0 ||
    !("reasoning" in model)
  ) {
    return [];
  }

  return [
    piModel(gateway, {
      id: model.id,
      name: displayText(model.name) || model.id,
      wire: model.api === "anthropic-messages" ? "anthropic-messages" : "openai-completions",
      reasoning: model.reasoning,
      contextLength: model.contextWindow,
      endpointTypes: [],
      reasoningLevels: [],
      ...storedFacts(model),
    }),
  ];
}

/** A Pi chat model this extension defines: always with its wire and base URL. */
export type PiModel = ProviderModelConfig & {
  readonly api: GatewayModel["wire"];
  readonly baseUrl: string;
  readonly reasoning: boolean;
  readonly contextWindow: number;
  readonly maxTokens: number;
};

/**
 * One Pi model. Messages-only models keep the Anthropic wire with the gateway
 * origin as base URL (the SDK appends /v1/messages); the rest use OpenAI Chat
 * Completions at `<gateway>/v1`.
 */
export function piModel(gateway: Gateway, model: GatewayModel): PiModel {
  const contextWindow = model.contextLength ?? defaultContextWindow;

  return {
    id: model.id,
    name: model.name,
    api: model.wire,
    baseUrl: model.wire === "anthropic-messages" ? gateway.anthropicBaseUrl : gateway.openaiBaseUrl,
    reasoning: model.reasoning,
    input: model.images ? ["text", "image"] : ["text"],
    cost: model.cost ?? { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: outputLimit(model, contextWindow),
  };
}
