import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { join } from "node:path";
import { test, type TestContext } from "node:test";
import { pathToFileURL } from "node:url";

import type { ExtensionAPI, ExtensionContext, ProviderConfig } from "@oh-my-pi/pi-coding-agent";

import { createGateway, harnessView, refreshLeadMs } from "./gateway.ts";
import { ompModel, register } from "./omp.ts";
import {
  defined,
  desktop,
  FakeService,
  fakeClock,
  gateway,
  headless,
  install,
  issuer,
  jwt,
  readStatus,
  scratch,
  testProfile,
} from "./testkit.ts";

// omp serves its settings registry from inside its binary. This one knows the
// one setting the extension reads, and reads it from the settings it is given.
registerHooks({
  resolve: (specifier, context, next) =>
    specifier === "@oh-my-pi/pi-coding-agent/config/registry"
      ? {
          url: `data:text/javascript,${encodeURIComponent("export const lookup = (id) => ({ get: (settings) => settings[id] });")}`,
          shortCircuit: true,
        }
      : next(specifier, context),
});

type OAuth = NonNullable<ProviderConfig["oauth"]>;
type Callbacks = Parameters<OAuth["login"]>[0];

function capture() {
  const registered: { name: string; config: ProviderConfig }[] = [];
  const pi = {
    registerProvider: (name: string, config: ProviderConfig) => {
      registered.push({ name, config });
    },
    on: () => undefined,
    setModel: () => Promise.resolve(true),
    pi: {
      VERSION: "19.8.6",
      settings: {},
      discoverAuthStorage: () => Promise.resolve({ credentials: { hasOAuth: () => false }, close: () => undefined }),
    },
  } as unknown as Parameters<typeof register>[0];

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

  extension(pi as ExtensionAPI);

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

  await assert.rejects(config.fetchDynamicModels?.(undefined) ?? Promise.resolve(), /no current sign-in/);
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

type Handler = (event: Record<string, unknown>, ctx: ExtensionContext) => unknown;
type Model = NonNullable<ExtensionContext["model"]>;

const facts = {
  input_modalities: ["text", "image"],
  max_output_tokens: 8000,
  pricing: { currency: "USD", input_micros_per_million: 5_000_000, output_micros_per_million: 25_000_000, estimated: false },
};
const listed = { id: "m", supported_endpoint_types: ["openai"], supported_reasoning_levels: ["low", "high"] };

/** An omp whose saved model list an older hep wrote: no price, limit or levels. */
async function session(
  t: TestContext,
  options: { signIn?: "valid" | "expired" | "none"; maxCost?: number; mode?: string; kind?: string } = {},
) {
  const { signIn = "valid", mode = "print", kind = "main" } = options;
  const { dir } = await scratch(t, "omp-list-");
  const statusFile = join(dir, "status.json");
  const fake = new FakeService();
  const clock = fakeClock();
  const handlers = new Map<string, Handler>();
  const notices: string[] = [];
  const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
  const store = { opened: 0, closed: 0, renewed: 0 };
  let config: ProviderConfig | undefined;
  let key = signIn === "valid" ? access : undefined;
  let saved = { provider: "hep-qa", ...ompModel(harnessView([listed]).models[0]), thinking: undefined } as unknown as Model;
  let used = saved;
  /** Holds the gateway's answer until the test lets it go. */
  let hold: Promise<unknown> = Promise.resolve();

  fake.models = { status: 200, body: { data: [{ ...listed, ...facts }] } };

  const signedIn = { credentials: { hasOAuth: () => signIn !== "none" } };
  const pi = {
    registerProvider: (_name: string, value: ProviderConfig) => {
      config = value;
    },
    on: (event: string, handler: Handler) => {
      handlers.set(event, handler);
    },
    setModel: (model: Model) => {
      used = model;
      return Promise.resolve(true);
    },
    pi: {
      VERSION: "19.8.6",
      settings: { "session.maxCost": options.maxCost },
      discoverAuthStorage: () => {
        store.opened += 1;
        return Promise.resolve({
          ...signedIn,
          keys: {
            get: () => {
              store.renewed += 1;
              key = access;
              return Promise.resolve(access);
            },
          },
          close: () => {
            store.closed += 1;
          },
        });
      },
    },
  } as unknown as Parameters<typeof register>[0];

  register(
    pi,
    createGateway(testProfile({ status_file: statusFile }), {
      ...headless,
      fetch: async (...args: Parameters<typeof fetch>) => {
        await hold;
        return fake.fetch(...args);
      },
      now: clock.now,
      sleep: clock.sleep,
      hostname: () => "box",
    }),
  );

  const ctx = {
    mode,
    hasUI: mode === "tui",
    ui: { notify: (message: string) => notices.push(message) },
    agent: { kind },
    get model() {
      return used;
    },
    modelRegistry: {
      authStorage: signedIn,
      find: (_provider: string, id: string) => (id === saved.id ? saved : undefined),
      // Like omp: a failed discovery keeps the saved list.
      refreshDiscoverableProviders: async () => {
        try {
          const [model] = await defined(config?.fetchDynamicModels)(key);
          saved = { provider: "hep-qa", ...model } as unknown as Model;
        } catch {
          // Kept.
        }
      },
    },
  } as unknown as ExtensionContext;
  const fire = async (event: string, payload: Record<string, unknown> = {}) => {
    await defined(handlers.get(event))({ type: event, ...payload }, ctx);
  };

  return {
    clock,
    config: defined(config),
    store,
    notices,
    statusFile,
    fake,
    fire,
    used: () => used,
    listings: () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length,
    hold: (until: Promise<unknown>) => {
      hold = until;
    },
    /** A new session of the same omp, on its saved list. */
    restart: async () => {
      used = saved;
      await fire("session_start");
    },
  };
}

/** What print mode wrote to stderr while run ran. */
async function stderr(t: TestContext, run: () => Promise<void>): Promise<string> {
  let text = "";
  const write = t.mock.method(process.stderr, "write", (chunk: string) => {
    text += chunk;
    return true;
  });

  await run();
  write.mock.restore();

  return text;
}

for (const signIn of ["valid", "expired"] as const) {
  void test(`after an upgrade the first prompt uses the listed price, limit and levels (${signIn} access token)`, async (t) => {
    const f = await session(t, { signIn, maxCost: 1 });
    const priced = async () => {
      await f.restart();
      await f.fire("before_agent_start");
      const { cost, maxTokens, input, thinking } = f.used();
      assert.deepEqual([cost.input, cost.output, maxTokens, input, thinking?.efforts], [5, 25, 8000, ["text", "image"], ["low", "high"]]);
    };

    assert.equal(f.used().cost.input, 0);
    assert.equal(await stderr(t, priced), "");
    assert.equal(f.listings(), 1);
    // omp's own store renews the sign-in and keeps the rotated tokens.
    assert.deepEqual(f.store, signIn === "expired" ? { opened: 1, closed: 1, renewed: 1 } : { opened: 0, closed: 0, renewed: 0 });

    // The next session starts on the updated list without asking again, until it is two hours old.
    await priced();
    assert.equal(f.listings(), 1);
    f.clock.advance(7_200_000);
    await priced();
    assert.equal(f.listings(), 2);
  });
}

void test("omp's own discovery and the extension's update share one listing and one renewal", async (t) => {
  const f = await session(t, { signIn: "expired" });

  await Promise.all([f.config.fetchDynamicModels?.(undefined), f.restart(), f.config.fetchDynamicModels?.(undefined)]);
  await f.fire("before_agent_start");
  assert.equal(f.listings(), 1);
  assert.equal(f.store.renewed, 1);
});

void test("signed out, offline and in a subagent the saved list stays and nothing is renewed", async (t) => {
  const out = await session(t, { signIn: "none" });

  await out.restart();
  await out.fire("before_agent_start");
  await assert.rejects(defined(out.config.fetchDynamicModels)(undefined), /signed out: \/login hep-qa/);
  assert.deepEqual([out.listings(), out.store.renewed, out.store.opened - out.store.closed], [0, 0, 0]);

  const sub = await session(t, { kind: "sub" });

  await sub.restart();
  await sub.fire("before_agent_start");
  assert.equal(sub.listings(), 0);

  const offline = await session(t);

  offline.fake.models = { status: 503, body: {} };
  await offline.restart();
  await offline.fire("before_agent_start");
  assert.equal(offline.used().id, "m");
  // The next session tries again.
  await offline.restart();
  await offline.fire("before_agent_start");
  assert.equal(offline.listings(), 2);
});

void test("a slow gateway holds the first prompt five seconds, or until it answers when a cost cap needs the price", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });

  for (const maxCost of [undefined, 1]) {
    const answer = Promise.withResolvers<undefined>();
    const f = await session(t, { maxCost });
    let started = false;

    f.hold(answer.promise);
    await f.restart();

    const prompt = f.fire("before_agent_start").then(() => {
      started = true;
    });
    const turns = async () => {
      for (let i = 0; i < 20; i += 1) await new Promise((resolve) => setImmediate(resolve));
    };

    // Typed text waits too: omp titles the session from it. A command does not.
    await f.fire("input", { text: "/login" });
    await turns();
    t.mock.timers.tick(4_999);
    await turns();
    assert.equal(started, false);
    t.mock.timers.tick(1);
    await turns();
    assert.equal(started, maxCost === undefined);
    answer.resolve(undefined);
    await prompt;
    assert.equal(f.used().cost.input, maxCost === undefined ? 0 : 5);
  }
});

void test("a cost cap on a model without a price is called out once: on stderr, or in the terminal interface", async (t) => {
  const warning = "hepos Gateway (QA): the price of m is unknown, so --max-cost cannot stop this session.";
  const prompts = async (f: Awaited<ReturnType<typeof session>>) => {
    f.fake.models = { status: 200, body: { data: [listed] } };
    await f.restart();
    await f.fire("before_agent_start");
    await f.fire("before_agent_start");
  };

  assert.equal(await stderr(t, async () => prompts(await session(t, { maxCost: 1 }))), `${warning}\n`);
  assert.equal(await stderr(t, async () => prompts(await session(t))), "");

  const tui = await session(t, { maxCost: 1, mode: "tui" });

  assert.equal(await stderr(t, () => prompts(tui)), "");
  assert.deepEqual(tui.notices, [warning]);
  // hep status keeps reading the file; the list's reader is one more field.
  const { models } = await readStatus(tui.statusFile);
  assert.deepEqual([models?.ok, models?.count, models?.reader], [true, 1, "omp 19.8.6 list 1"]);
});
