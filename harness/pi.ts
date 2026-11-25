// hepos Gateway extension for Pi 1.5.2 (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. Interactive `/login <provider>` signs in with the device
// grant (the standalone `pi auth login` does not load extensions in 1.5.2).

import type { ExtensionAPI, ProviderConfig, ProviderModelConfig } from "@earendil-works/pi-coding-agent";

import { createGateway, type Gateway, type GatewayModel, loadProfile } from "./gateway.ts";

// The harness view lists no output limit; this is hep's OpenCode limit.
const maxTokens = 16_384;
const defaultContextWindow = 128_000;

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
        const device = await gateway.startDeviceLogin(callbacks.signal);

        callbacks.onDeviceCode({
          userCode: device.userCode,
          verificationUri: device.verificationUriComplete ?? device.verificationUri,
          intervalSeconds: device.intervalSeconds,
          expiresInSeconds: device.expiresInSeconds,
        });

        return device.complete(callbacks.signal);
      },
      refreshToken: (credentials, signal) => gateway.refresh(credentials.refresh, signal),
      getApiKey: (credentials) => credentials.access,
    },
    refreshModels: (context) => refreshModels(gateway, provider, context),
  };

  pi.registerProvider(provider, config);
}

// refreshModels fetches the signed-in person's models and keeps them for
// offline starts; offline or signed out, it serves the kept list.
async function refreshModels(gateway: Gateway, provider: string, context: RefreshContext): Promise<ProviderModelConfig[]> {
  const credential = context.credential;

  if (!context.allowNetwork || credential?.type !== "oauth") {
    if (credential === undefined) return [];

    return (context.stored?.models ?? []).flatMap((model) => storedModel(provider, model));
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

// storedModel reads back a model refreshModels persisted.
function storedModel(provider: string, model: StoredModel): ProviderModelConfig[] {
  if (
    model.provider !== provider ||
    (model.type !== undefined && model.type !== "chat") ||
    (model.api !== "openai-completions" && model.api !== "anthropic-messages") ||
    !("contextWindow" in model) ||
    !("reasoning" in model)
  ) {
    return [];
  }

  return [
    {
      id: model.id,
      name: model.name,
      api: model.api,
      baseUrl: model.baseUrl,
      reasoning: model.reasoning,
      input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: model.contextWindow,
      maxTokens: Math.min(maxTokens, model.contextWindow),
    },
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
    input: ["text"],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: Math.min(maxTokens, contextWindow),
  };
}
