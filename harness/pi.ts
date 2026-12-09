// hepos Gateway extension for Pi 1.5.2 (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. Interactive `/login <provider>` signs in through the
// browser (Pi opens the issuer; the issuer redirects to a loopback callback),
// or with the device grant over SSH or without a display (the standalone
// `pi auth login` does not load extensions in 1.5.2).

import type { ExtensionAPI, ProviderConfig, ProviderModelConfig } from "@earendil-works/pi-coding-agent";

import {
  createGateway,
  displayText,
  finishBrowserLogin,
  type Gateway,
  type GatewayModel,
  imageInput,
  loadProfile,
  thinkingToggles,
  validModelID,
} from "./gateway.ts";

// The output limit for a model the gateway lists none for; hep's OpenCode limit.
const maxTokens = 16_384;
const defaultContextWindow = 128_000;
// Pi's thinking levels other than off, lowest first.
const piLevels = ["minimal", "low", "medium", "high", "xhigh", "max"] as const;

type ThinkingLevelMap = NonNullable<Extract<ProviderModelConfig, { reasoning: boolean }>["thinkingLevelMap"]>;

// Pi refreshes before inference once `expires` is less than 5 minutes away
// (DEFAULT_OAUTH_MINIMUM_VALIDITY_MS), but before its model catalog only once
// `expires` has passed. So `expires` stays refreshLeadMs before the token's
// own expiry, and inference refreshes 5 minutes earlier still.
const piRefreshSkewMs = 0;

type RefreshContext = Parameters<NonNullable<ProviderConfig["refreshModels"]>>[0];

export default function heposGateway(pi: ExtensionAPI): void {
  register(pi, createGateway(loadProfile(new URL("./profile.json", import.meta.url))));
}

/** Registers the profile's provider; the default export passes the installed profile. */
export function register(pi: Pick<ExtensionAPI, "registerProvider">, gateway: Gateway): void {
  const provider = gateway.profile.provider;
  const config: ProviderConfig = {
    name: gateway.profile.name,
    baseUrl: gateway.openaiBaseUrl,
    api: "openai-completions",
    headers: { ...gateway.headers },
    oauth: {
      name: gateway.profile.name,
      async login(callbacks) {
        if (gateway.browserSignIn()) {
          const login = await gateway.startBrowserLogin(callbacks.signal);
          const manual = callbacks.onManualCodeInput;

          // Pi's login dialog opens the browser at url itself.
          callbacks.onAuth({
            url: login.url,
            instructions: `Sign in to ${gateway.profile.name} in the browser window that opens`,
          });
          callbacks.onProgress?.("Waiting for the browser sign-in...");

          const tokens = await finishBrowserLogin(login, {
            signal: callbacks.signal,
            manual: manual === undefined ? undefined : () => manual.call(callbacks),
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
      },
      refreshToken: async (credentials, signal) =>
        gateway.hostTokens(await gateway.refresh(credentials.refresh, signal), piRefreshSkewMs),
      getApiKey: (credentials) => credentials.access,
    },
    refreshModels: (context) => refreshModels(gateway, provider, context),
  };

  pi.registerProvider(provider, config);
}

// refreshModels fetches the signed-in person's models and keeps them for
// offline starts; offline, it serves the kept list. Signed out (Pi's /logout
// leaves no credential) it lists nothing and tells hep status.
async function refreshModels(gateway: Gateway, provider: string, context: RefreshContext): Promise<ProviderModelConfig[]> {
  const credential = context.credential;

  if (credential === undefined) {
    await gateway.signedOut();

    return [];
  }

  if (!context.allowNetwork || credential.type !== "oauth") {
    return (context.stored?.models ?? []).flatMap((model) => storedModel(gateway, provider, model));
  }

  const models = await gateway.models(credential.access, context.signal);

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

// storedModel reads back a model refreshModels persisted. Only its ID, name,
// wire, reasoning, context, output limit, input and thinking levels come from
// the file; the base URL is always the current profile's, so a stale or
// edited catalog cannot send the token elsewhere.
function storedModel(gateway: Gateway, provider: string, model: StoredModel): ProviderModelConfig[] {
  if (
    model.provider !== provider ||
    (model.type !== undefined && model.type !== "chat") ||
    (model.api !== "openai-completions" && model.api !== "openai-responses" && model.api !== "anthropic-messages") ||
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

  const levels: Partial<Record<string, unknown>> = model.thinkingLevelMap ?? {};
  // A level stored as itself is one the gateway listed; off stored as
  // unsupported (null) is a model that cannot turn thinking off.
  const reasoningLevels = piLevels.filter((level) => levels[level] === level);

  return [
    piModel(gateway, {
      id: model.id,
      name: displayText(model.name) || model.id,
      wire: model.api as GatewayModel["wire"],
      reasoning: model.reasoning === true,
      contextLength: model.contextWindow,
      maxOutputTokens:
        Number.isSafeInteger(model.maxTokens) && model.maxTokens > 0 ? model.maxTokens : undefined,
      endpointTypes: [],
      reasoningLevels: levels.off === null || reasoningLevels.length === 0 ? reasoningLevels : ["none", ...reasoningLevels],
      inputModalities: Array.isArray(model.input) && model.input.includes("image") ? ["text", "image"] : [],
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
 * One Pi model, on the wire the gateway serves it on natively: Messages with
 * the gateway origin as base URL (the SDK appends /v1/messages), Responses
 * and Chat Completions at `<gateway>/v1`. Its thinking levels map onto the
 * efforts the gateway lists.
 */
export function piModel(gateway: Gateway, model: GatewayModel): PiModel {
  const contextWindow = model.contextLength ?? defaultContextWindow;
  const thinkingLevelMap = piThinking(model);

  return {
    id: model.id,
    name: model.name,
    api: model.wire,
    baseUrl: model.wire === "anthropic-messages" ? gateway.anthropicBaseUrl : gateway.openaiBaseUrl,
    reasoning: model.reasoning,
    ...(thinkingLevelMap === undefined ? {} : { thinkingLevelMap }),
    input: imageInput(model),
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: model.maxOutputTokens ?? Math.min(maxTokens, contextWindow),
  };
}

/**
 * Pi's thinking levels mapped onto the gateway's efforts, exactly like hep's
 * Go piThinking: each listed level as itself, the rest unsupported (null),
 * and off unsupported when the model cannot turn thinking off. Undefined for
 * a model that does not reason.
 */
function piThinking(model: GatewayModel): ThinkingLevelMap | undefined {
  if (!model.reasoning) return undefined;

  const levels: ThinkingLevelMap = {};

  for (const level of piLevels) levels[level] = model.reasoningLevels.includes(level) ? level : null;

  if (!thinkingToggles(model)) levels.off = null;

  return levels;
}
