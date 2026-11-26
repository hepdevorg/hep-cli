// hepos Gateway extension for omp (hep-cli#10). hep installs it as
// <agentDir>/extensions/hepos-gateway-<provider>/index.ts next to gateway.ts
// and profile.json. `/login <provider>` signs in through the browser (omp
// opens the issuer; the issuer redirects to a loopback callback), or with the
// device grant over SSH or without a display; omp stores the rotating tokens
// and refreshes them through refreshToken.

import type { ExtensionAPI, ProviderConfig, ProviderModelConfig } from "@oh-my-pi/pi-coding-agent";

import {
  createGateway,
  finishBrowserLogin,
  type Gateway,
  type GatewayModel,
  imageInput,
  loadProfile,
} from "./gateway.ts";

// The output limit for a model the gateway lists none for; hep's OpenCode limit.
const maxTokens = 16_384;
const defaultContextWindow = 128_000;
// omp's Effort values (a const enum the extension cannot import at runtime).
const efforts = ["minimal", "low", "medium", "high", "xhigh", "max"] as const;

type Thinking = NonNullable<ProviderModelConfig["thinking"]>;
type Effort = Thinking["efforts"][number];

// omp refreshes once `expires` is less than 60 s away (OAUTH_REFRESH_SKEW_MS).
const ompRefreshSkewMs = 60_000;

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
          const manual = callbacks.onManualCodeInput;

          // omp's login dialog opens the browser at url itself.
          callbacks.onAuth({
            url: login.url,
            instructions: `Sign in to ${gateway.profile.name} in the browser window that opens`,
          });
          callbacks.onProgress?.("Waiting for the browser sign-in...");

          const tokens = await finishBrowserLogin(login, {
            signal: callbacks.signal,
            manual: manual === undefined ? undefined : (signal) => manual.call(callbacks, signal),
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
  };

  pi.registerProvider(gateway.profile.provider, config);
}

/**
 * One omp model, on the wire the gateway serves it on natively. Every wire
 * uses the provider's `<gateway>/v1` base: omp's Anthropic Messages adapter
 * drops a trailing /v1 itself.
 */
export function ompModel(model: GatewayModel): ProviderModelConfig {
  const contextWindow = model.contextLength ?? defaultContextWindow;
  const thinking = ompThinking(model);

  return {
    id: model.id,
    name: model.name,
    api: model.wire,
    reasoning: model.reasoning,
    ...(thinking === undefined ? {} : { thinking }),
    input: imageInput(model),
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow,
    maxTokens: model.maxOutputTokens ?? Math.min(maxTokens, contextWindow),
  };
}

/**
 * The model's thinking surface: the efforts the gateway lists, sent as
 * Anthropic adaptive thinking, a thinking budget (models with only manual
 * thinking) or a reasoning effort. Undefined when the model lists no effort
 * omp knows (omp then discovers it at request time).
 */
function ompThinking(model: GatewayModel): Thinking | undefined {
  const listed = efforts.filter((effort) => model.reasoningLevels.includes(effort));
  if (listed.length === 0) return undefined;

  const types = model.thinkingTypes ?? [];
  const mode = types.includes("adaptive") ? "anthropic-adaptive" : types.includes("enabled") ? "budget" : "effort";

  return { mode, efforts: listed as readonly string[] as readonly Effort[] };
}
