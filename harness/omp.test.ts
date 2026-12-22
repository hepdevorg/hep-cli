import assert from "node:assert/strict";
import { join } from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";

import type { ExtensionAPI, ProviderConfig } from "@oh-my-pi/pi-coding-agent";

import { createGateway, harnessView, refreshLeadMs } from "./gateway.ts";
import { ompModel, register } from "./omp.ts";
import { desktop, FakeService, fakeClock, gateway, headless, install, issuer, testProfile } from "./testkit.ts";

type OAuth = NonNullable<ProviderConfig["oauth"]>;
type Callbacks = Parameters<OAuth["login"]>[0];

function capture() {
  const registered: { name: string; config: ProviderConfig }[] = [];
  const pi = {
    registerProvider: (name: string, config: ProviderConfig) => {
      registered.push({ name, config });
    },
  };

  return { pi, registered };
}

function setup(environment: typeof headless | typeof desktop = headless) {
  const fake = new FakeService();
  const clock = fakeClock();
  const { pi, registered } = capture();

  register(
    pi,
    createGateway(testProfile(), { ...environment, fetch: fake.fetch, now: clock.now, sleep: clock.sleep, hostname: () => "box" }),
  );

  const [{ name, config }] = registered;

  assert.ok(config.oauth);

  return { fake, name, config, oauth: config.oauth };
}

void test("the installed extension registers the profile's provider", async () => {
  const dir = await install("omp.ts", testProfile({ provider: "hep-dev", name: "hepos Gateway (dev)" }));
  // Loads the installed copy, as omp does, so profile.json is read beside it.
  const { default: extension } = (await import(pathToFileURL(join(dir, "index.ts")).href)) as {
    default: (pi: ExtensionAPI) => void;
  };
  const { pi, registered } = capture();

  extension(pi as unknown as ExtensionAPI);

  assert.equal(registered.length, 1);

  const [{ name, config }] = registered;

  assert.equal(name, "hep-dev");
  assert.equal(config.baseUrl, `${gateway}/v1`);
  assert.equal(config.api, "openai-completions");
  assert.deepEqual(config.headers, { "X-Harness-ID": "omp" });
  assert.equal(config.oauth?.name, "hepos Gateway (dev)");
  assert.equal(config.apiKey, undefined);
});

void test("login signs in through the browser: onAuth names the issuer, the loopback callback finishes it", async () => {
  const { fake, oauth } = setup(desktop);
  const shown: { url: string; instructions?: string }[] = [];
  const progress: string[] = [];
  let landed: Promise<Response> | undefined;

  const credentials = await oauth.login({
    // omp's dialog opens the browser at url; the test plays it.
    onAuth: (info) => {
      shown.push(info);
      landed = fetch(fake.approve(info.url));
    },
    onProgress: (message) => progress.push(message),
    onPrompt: () => assert.fail("no prompt"),
  } satisfies Callbacks);

  assert.ok(typeof credentials === "object");
  assert.equal(shown.length, 1);
  assert.ok(shown[0].url.startsWith(`${issuer}/oauth/authorize?`));
  assert.equal(new URL(shown[0].url).searchParams.get("client_id"), "hepg-omp");
  assert.equal(shown[0].instructions, "Sign in to hepos Gateway (QA) in the browser window that opens");
  assert.equal((await landed)?.status, 200);
  assert.deepEqual(progress, ["Waiting for the browser sign-in..."]);
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(credentials.expires - 60_000, 1_700_000_900_000 - refreshLeadMs);
  assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/device_authorization").length, 0);
});

void test("login shows the device code through onAuth and returns rotating credentials", async () => {
  const { fake, oauth } = setup();
  const shown: { url: string; instructions?: string }[] = [];

  fake.approveAfter(1);

  const credentials = await oauth.login({
    onAuth: (info) => shown.push(info),
    onPrompt: () => assert.fail("no prompt"),
  } satisfies Callbacks);

  assert.ok(typeof credentials === "object");
  assert.deepEqual(shown, [
    {
      url: `${issuer}/device?user_code=ABCD-EFGH`,
      instructions: `Enter code ABCD-EFGH at ${issuer}/device to sign in to hepos Gateway (QA)`,
    },
  ]);
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(oauth.getApiKey?.(credentials), credentials.access);

  const refreshed = await oauth.refreshToken?.(credentials);

  assert.equal(refreshed?.refresh, "rt-secret-2");
  // omp refreshes 60 s before `expires`: that must be refreshLeadMs before
  // the access token (the fake's exp claim) expires.
  assert.equal(credentials.expires - 60_000, 1_700_000_900_000 - refreshLeadMs);

  // omp passes its refresh signal (the declared type omits it); it reaches the request.
  const aborted = new AbortController();
  const withSignal = oauth as unknown as { refreshToken(current: typeof credentials, signal?: AbortSignal): Promise<unknown> };

  aborted.abort();
  await assert.rejects(withSignal.refreshToken(refreshed, aborted.signal), /cancelled/);
  assert.notEqual(refreshed.access, credentials.access);
});

void test("fetchDynamicModels maps each model to its wire", async () => {
  const { fake, config } = setup();

  await assert.rejects(config.fetchDynamicModels?.(undefined) ?? Promise.resolve(), /no current access token/);
  assert.equal(fake.calls.length, 0);

  const models = await config.fetchDynamicModels?.("access");

  assert.deepEqual(models, [
    {
      id: "claude-opus-5.5",
      name: "Claude Opus 5.5",
      api: "anthropic-messages",
      reasoning: true,
      thinking: { mode: "anthropic-adaptive", efforts: ["low", "medium", "high"] },
      input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: 200000,
      maxTokens: 16384,
    },
    {
      id: "gpt-5.5",
      name: "GPT-5.5",
      api: "openai-completions",
      reasoning: false,
      input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: 400000,
      maxTokens: 16384,
    },
  ]);
  assert.equal(fake.calls.at(-1)?.headers.get("x-harness-id"), "omp");
});

function modelOf(entry: Record<string, unknown>) {
  return ompModel(harnessView([{ context_length: 200_000, supported_endpoint_types: ["openai"], ...entry }]).models[0]);
}

void test("a listed model's images, output limit and price reach omp; unknown ones keep hep's defaults", () => {
  const facts = {
    input_modalities: ["text", "image"],
    max_output_tokens: 64_000,
    pricing: { currency: "USD", input_micros_per_million: 3_000_000, output_micros_per_million: 15_000_000, estimated: false },
  };
  const { input, cost, maxTokens } = modelOf({ id: "m", ...facts });

  assert.deepEqual(
    { input, cost, maxTokens },
    {
      input: ["text", "image"],
      // No cache price: counted as plain input, so --max-cost stops early.
      cost: { input: 3, output: 15, cacheRead: 3, cacheWrite: 3 },
      // The model writes 64,000, but a cancelled request can be charged its whole limit.
      maxTokens: 32_000,
    },
  );

  assert.deepEqual(modelOf({ id: "gpt-5-vision", input_modalities: ["text", "file"] }).input, ["text"]);

  const unknown = modelOf({ id: "gpt-5-vision" });
  assert.deepEqual(unknown.input, ["text"]);
  assert.deepEqual(unknown.cost, { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 });
  assert.equal(unknown.maxTokens, 16_384);

  // Both wires get the same limit; omp itself fits it into the context a prompt leaves.
  for (const wire of ["openai", "anthropic"]) {
    const limit = (tokens: number) => modelOf({ id: "m", supported_endpoint_types: [wire], max_output_tokens: tokens }).maxTokens;
    assert.deepEqual([limit(8000), limit(200_000)], [8000, 32_000], wire);
  }
  assert.equal(modelOf({ id: "m", context_length: 20_000, max_output_tokens: 64_000 }).maxTokens, 20_000);
});

void test("Chat models offer exactly their listed levels, with an off switch the gateway takes", () => {
  const chat = (id: string, levels: string[]) => {
    const { thinking, compat } = modelOf({ id, supported_reasoning_levels: levels });

    return {
      efforts: thinking?.efforts,
      requiresEffort: thinking?.requiresEffort,
      off: compat && "reasoningDisableMode" in compat ? compat.reasoningDisableMode : undefined,
    };
  };

  assert.deepEqual(chat("gpt", ["none", "high", "low"]), { efforts: ["low", "high"], requiresEffort: false, off: "none-effort" });
  // No listed off switch: the gateway would refuse `none`, so off runs at the lowest level.
  assert.deepEqual(chat("gpt", ["low", "high"]), { efforts: ["low", "high"], requiresEffort: true, off: "lowest-effort" });
  // Claude before 5 thinks only when asked; later ones think unless told otherwise.
  assert.deepEqual(chat("claude-opus-4.7", ["low", "max"]), { efforts: ["low", "max"], requiresEffort: false, off: "omit" });
  assert.deepEqual(chat("claude-opus-5.5", ["low", "max"]), { efforts: ["low", "max"], requiresEffort: true, off: "lowest-effort" });

  // omp's own rules for a Grok or Kimi model rewrite or drop levels; the listed ones are sent as they are.
  assert.deepEqual(modelOf({ id: "grok-4", supported_reasoning_levels: ["minimal", "xhigh"] }).compat, {
    thinkingFormat: "openai",
    supportsReasoningEffort: true,
    omitReasoningEffort: false,
    reasoningEffortMap: { minimal: "minimal", xhigh: "xhigh" },
    reasoningDisableMode: "lowest-effort",
  });

  // Levels omp does not know, or none at all, leave omp to find out.
  for (const levels of [["ultra"], ["none"], []]) {
    const model = modelOf({ id: "m", supported_reasoning_levels: levels });
    assert.ok(!("thinking" in model) && !("compat" in model));
  }
});

void test("Messages models use the thinking form their Claude version takes", () => {
  const messages = (id: string, levels = ["minimal", "low", "high"]) => {
    const { thinking, compat } = modelOf({ id, supported_endpoint_types: ["anthropic"], supported_reasoning_levels: levels });

    return [thinking?.mode, thinking?.efforts.join(), compat];
  };

  assert.deepEqual(messages("claude-sonnet-4.5"), ["budget", "low,high", undefined]);
  assert.deepEqual(messages("claude-opus-4.5"), ["anthropic-budget-effort", "low,high", undefined]);
  assert.deepEqual(messages("claude-opus-4.7"), ["anthropic-adaptive", "low,high", undefined]);
  assert.deepEqual(messages("glm-6", ["none", "high"]), ["anthropic-adaptive", "high", { disabledThinking: "disabled" }]);
  assert.deepEqual(messages("claude-opus-5.5", ["none", "high"]), ["anthropic-adaptive", "high", undefined]);
});
