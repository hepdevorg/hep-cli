import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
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
  scratch,
  testProfile,
  wholeListing,
} from "./testkit.ts";

// omp serves its settings registry from inside its binary. This one knows the
// one setting the extension reads, and reads it from the settings it is given.
let settingsMoved = false;

// Node cannot load omp's model rules from its package either. These are omp
// 19.8.14's answers for the models behind Anthropic Coding and for two others.
let rulesMoved = false;
const ompRules = `
const rules = [
  [/claude-(opus|sonnet)-5.6/, false, false, { requiresEffort: true, prefixBinding: true, supportsDisplay: true }],
  [/claude-(opus|sonnet)-5.5/, false, false, { prefixBinding: true, supportsDisplay: true }],
  [/claude-haiku-5.5/, true, false, { prefixBinding: true, supportsDisplay: true }],
  [/kimi/, true, true, { requiresEffort: true }],
];
export const buildModel = (spec) => {
  if (spec.id === "unreadable") throw new Error("cannot build");
  const [, supportsForcedToolChoice, supportsSamplingParams, thinking] = rules.find(([id]) => id.test(spec.id)) ?? [0, true, true, {}];

  return { ...spec, compat: { ...spec.compat, supportsForcedToolChoice, supportsSamplingParams }, thinking: { ...spec.thinking, ...thinking } };
};`;

registerHooks({
  resolve: (specifier, context, next) => {
    if (specifier === "@oh-my-pi/pi-catalog/build") {
      if (rulesMoved) throw new Error(`Cannot find package '${specifier}'`);

      return { url: `data:text/javascript,${encodeURIComponent(ompRules)}`, shortCircuit: true };
    }

    if (specifier !== "@oh-my-pi/pi-coding-agent/config/registry") return next(specifier, context);
    if (settingsMoved) throw new Error(`Cannot find package '${specifier}'`);

    return {
      url: `data:text/javascript,${encodeURIComponent("export const lookup = (id) => ({ get: (settings) => settings[id] });")}`,
      shortCircuit: true,
    };
  },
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

void test("omp lists each model once, also from the whole listing", async () => {
  const { fake, config } = setup();

  fake.models = wholeListing;
  assert.deepEqual(
    (await config.fetchDynamicModels?.("access"))?.map((model) => model.id),
    ["claude-opus-5.5", "gpt-5.5"],
  );
});

void test("fetchDynamicModels maps each model to its wire", async () => {
  const { fake, config } = setup();

  await assert.rejects(config.fetchDynamicModels?.(undefined) ?? Promise.resolve(), /signed out/);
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

void test("a Virtual Model has every limit of the models that may serve it", async (t) => {
  const listed = async (id: string, serving?: string[], wire = "anthropic") => {
    const { fake, config } = setup();

    fake.models = {
      status: 200,
      body: { data: [{ id, serving_models: serving, supported_endpoint_types: [wire], supported_reasoning_levels: ["low", "high"] }] },
    };

    const [model] = defined(await config.fetchDynamicModels?.(token("user_a")));

    return { compat: model.compat, thinking: model.thinking };
  };
  const id = "hep/virtual/anthropic-coding";
  const refused = { supportsForcedToolChoice: false, supportsSamplingParams: false };
  const adaptive = { mode: "anthropic-adaptive", efforts: ["low", "high"] };

  // The conversation runs on Opus, an agent may run on Haiku: one alias, so the strictest of them.
  assert.deepEqual(await listed(id, ["anthropic/claude-haiku-5-5", "anthropic/claude-opus-5-6"]), {
    compat: refused,
    thinking: { ...adaptive, requiresEffort: true, prefixBinding: true, supportsDisplay: true },
  });
  // Haiku alone takes a forced tool, and may think not at all.
  assert.deepEqual(await listed(id, ["anthropic/claude-haiku-5-5"]), {
    compat: { supportsSamplingParams: false },
    thinking: { ...adaptive, prefixBinding: true, supportsDisplay: true },
  });
  // What one model lacks is not promised for all.
  assert.deepEqual(await listed(id, ["anthropic/claude-opus-5-5", "openrouter/moonshotai/kimi-k3.1"]), {
    compat: refused,
    thinking: { ...adaptive, requiresEffort: true, prefixBinding: true },
  });

  // On Chat Completions the levels stay as hep set them.
  const chat = await listed("hep/virtual/implementation", ["openrouter/anthropic/claude-opus-5.5"], "openai");
  assert.deepEqual(chat.thinking, { mode: "effort", efforts: ["low", "high"], requiresEffort: true });
  assert.deepEqual({ ...chat.compat, ...refused }, chat.compat);

  // omp knows a real model by its ID; an older gateway names none; an omp without these rules lists as before.
  const plain = { compat: undefined, thinking: adaptive };
  assert.deepEqual(await listed("anthropic/claude-opus-5-6"), plain);
  assert.deepEqual(await listed(id), plain);
  assert.deepEqual(await listed(id, ["anthropic/claude-opus-5-6", "unreadable"]), plain);
  rulesMoved = true;
  t.after(() => {
    rulesMoved = false;
  });
  assert.deepEqual(await listed(`${id}-2`, ["anthropic/claude-opus-5-6"]), plain);
});

type Handler = (event: Record<string, unknown>, ctx: ExtensionContext) => unknown;
type Model = NonNullable<ExtensionContext["model"]>;
type Options = { signIn?: "valid" | "expired" | "none"; maxCost?: number; mode?: string; kind?: string };

const facts = {
  input_modalities: ["text", "image"],
  max_output_tokens: 8000,
  pricing: { currency: "USD", input_micros_per_million: 5_000_000, output_micros_per_million: 25_000_000, estimated: false },
};
const free = { pricing: { currency: "USD", input_micros_per_million: 0, output_micros_per_million: 0, estimated: false } };
const entry = (id: string) => ({ id, supported_endpoint_types: ["openai"], supported_reasoning_levels: ["low", "high"] });
const token = (user: string) => jwt({ sub: user, wid: `ws_${user}`, exp: 2_000_000_000 });

/** An omp whose saved model list an older hep wrote: no price, limit or levels. */
async function session(t: TestContext, options: Options = {}) {
  const { signIn = "valid", mode = "print", kind = "main" } = options;
  const { dir, beforeRemoval } = await scratch(t, "omp-list-");
  const fake = new FakeService();
  const clock = fakeClock();
  const handlers = new Map<string, Handler>();
  const shown: string[] = [];
  const keys = new Set<(data: string) => { consume?: boolean } | undefined>();
  const store: { opened: number; closed: number; renewed: number; renews: boolean; renewal?: Promise<string> } = {
    opened: 0,
    closed: 0,
    renewed: 0,
    renews: true,
  };
  const saved = new Map<string, Model>(
    ["m", "n"].map((id) => [
      id,
      { ...ompModel(harnessView([entry(id)]).models[0]), provider: "hep-qa", thinking: undefined } as unknown as Model,
    ]),
  );
  let config: ProviderConfig | undefined;
  let key = signIn === "valid" ? token("user_a") : undefined;
  let used = defined(saved.get("m"));
  let aborts = 0;
  // Like omp: busy from the moment a prompt is prepared, until it is aborted.
  let idle = true;
  let refreshed: Promise<void> = Promise.resolve();
  /** Holds the gateway's answer until the test lets it go, or ends. */
  let hold: Promise<unknown> = Promise.resolve();
  const ended = Promise.withResolvers<undefined>();

  fake.models = { status: 200, body: { data: [{ ...entry("m"), ...facts }, entry("n")] } };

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
              if (!store.renews) return Promise.resolve(undefined);
              if (store.renewal) return store.renewal;
              key = token("user_a");
              return Promise.resolve(key);
            },
          },
          close: () => {
            store.closed += 1;
          },
        });
      },
    },
  } as unknown as Parameters<typeof register>[0];

  const client = createGateway(testProfile({ status_file: join(dir, "status.json") }), {
    ...headless,
    fetch: async (...args: Parameters<typeof fetch>) => {
      const answer = await fake.fetch(...args);
      await Promise.race([hold, ended.promise]);
      return answer;
    },
    now: clock.now,
    sleep: clock.sleep,
    hostname: () => "box",
  });

  register(pi, client);
  // A listing still being recorded writes there.
  beforeRemoval(async () => {
    ended.resolve(undefined);
    await refreshed;
    await client.statusWritten();
  });

  const show = (kind: string) => (text?: string) => shown.push(`${kind}: ${text ?? "-"}`);
  const ctx = {
    mode,
    hasUI: mode === "tui" || mode === "rpc",
    abort: () => {
      aborts += 1;
      idle = true;
    },
    isIdle: () => idle,
    ui: {
      notify: show("notice"),
      setWorkingMessage: show("working"),
      setStatus: (_key: string, text?: string) => show("status")(text),
      onTerminalInput: (handler: (data: string) => { consume?: boolean } | undefined) => {
        keys.add(handler);
        return () => keys.delete(handler);
      },
    },
    agent: { kind },
    get model() {
      return used;
    },
    modelRegistry: {
      authStorage: signedIn,
      find: (_provider: string, id: string) => saved.get(id),
      // Like omp: a failed discovery keeps the saved list.
      refreshDiscoverableProviders: () =>
        (refreshed = (async () => {
          try {
            for (const model of await defined(config?.fetchDynamicModels)(key)) {
              saved.set(model.id, { ...model, provider: "hep-qa" } as unknown as Model);
            }
          } catch {
            // Kept.
          }
        })()),
    },
  } as unknown as ExtensionContext;
  const start = () => defined(handlers.get("session_start"))({ type: "session_start" }, ctx);
  const prompt = async () => {
    idle = false;
    await defined(handlers.get("before_agent_start"))({ type: "before_agent_start" }, ctx);
  };

  return {
    clock,
    config: defined(config),
    store,
    shown,
    fake,
    handlers,
    start,
    prompt,
    used: () => used,
    use: (model: Partial<Model>) => {
      used = { ...used, ...model };
    },
    aborts: () => aborts,
    /** omp cancels the prompt itself, as it does on Esc. */
    cancel: () => {
      idle = true;
    },
    status: async () => {
      await client.statusWritten();
      return JSON.parse(await readFile(join(dir, "status.json"), "utf8")) as { subject: string; models: { count: number } };
    },
    refreshed: () => refreshed,
    due: () => client.listDue("omp 19.8.6"),
    listings: () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length,
    hold: (until: Promise<unknown>) => {
      hold = until;
    },
    /** Types one key; returns whether the extension kept it from omp. */
    press: (data: string) => [...keys].some((handler) => handler(data)?.consume === true),
    listening: () => keys.size,
    /** A new session of the same omp, on its saved list, and its first prompt. */
    next: async () => {
      used = defined(saved.get("m"));
      start();
      await prompt();
    },
  };
}

type Session = Awaited<ReturnType<typeof session>>;

const turns = async (count = 30) => {
  for (let i = 0; i < count; i += 1) await new Promise((resolve) => setImmediate(resolve));
};

/** Sends the first prompt while the gateway holds its answer; tells whether omp may send it yet. */
async function held(f: Session) {
  const answer = Promise.withResolvers<undefined>();
  let released = false;

  f.hold(answer.promise);
  f.start();

  const sent = f.prompt().then(() => {
    released = true;
  });

  await turns();

  return {
    released: () => released,
    sent,
    answer: async () => {
      answer.resolve(undefined);
      await sent;
    },
  };
}

/** What print mode wrote to stderr while run ran. */
async function stderr(t: TestContext, run: () => Promise<unknown>): Promise<string> {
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
      await f.next();
      const { cost, maxTokens, input, thinking } = f.used();
      assert.deepEqual([cost.input, cost.output, maxTokens, input, thinking?.efforts], [5, 25, 8000, ["text", "image"], ["low", "high"]]);
    };

    assert.equal(f.used().cost.input, 0);
    assert.equal(await stderr(t, priced), "");
    assert.equal(f.listings(), 1);
    // omp's own store renews the sign-in and keeps the rotated tokens.
    const { opened, closed, renewed } = f.store;
    assert.deepEqual([opened, closed, renewed], signIn === "expired" ? [1, 1, 1] : [0, 0, 0]);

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

  await Promise.all([f.config.fetchDynamicModels?.(undefined), f.next(), f.config.fetchDynamicModels?.("")]);
  assert.deepEqual([f.listings(), f.store.renewed], [1, 1]);
});

void test("a listing is shared only within one account and workspace, and an older account's is dropped", async (t) => {
  const f = await session(t);
  const list = defined(f.config.fetchDynamicModels);
  const answer = Promise.withResolvers<undefined>();
  const data = (id: string) => ({ status: 200, body: { data: [entry(id)] } });

  f.hold(answer.promise);
  f.fake.models = data("alices");
  const alices = [list(token("alice")), list(token("alice"))];
  await turns();
  f.fake.models = data("bobs");
  const bobs = list(token("bob"));
  await turns();
  answer.resolve(undefined);

  for (const listing of alices) await assert.rejects(Promise.resolve(listing), /sign-in changed/);
  assert.deepEqual(
    (await bobs).map((model) => model.id),
    ["bobs"],
  );
  assert.equal(f.listings(), 2);
});

void test("a renewal that ends after someone else signed in changes neither their list nor the status", async (t) => {
  const f = await session(t);
  const list = defined(f.config.fetchDynamicModels);
  const renewal = Promise.withResolvers<string>();

  f.store.renewal = renewal.promise;
  const alices = Promise.resolve(list(undefined));
  const refused = assert.rejects(alices, /sign-in changed/);
  await turns();

  const answer = Promise.withResolvers<undefined>();
  f.hold(answer.promise);
  const bobs = list(token("bob"));
  await turns();
  renewal.resolve(token("alice"));
  await turns();
  answer.resolve(undefined);
  await refused;

  assert.equal((await bobs).length, 2);
  assert.equal(f.listings(), 1);
  const { subject, models } = await f.status();
  assert.deepEqual([subject, models.count], ["bob", 2]);
});

void test("signed out, offline and in a subagent the saved list stays", async (t) => {
  const out = await session(t, { signIn: "none" });

  await out.next();
  await assert.rejects(Promise.resolve(defined(out.config.fetchDynamicModels)(undefined)), /signed out.*\/login hep-qa/);
  assert.deepEqual([out.listings(), out.store.renewed, out.store.opened - out.store.closed], [0, 0, 0]);

  const sub = await session(t, { kind: "sub" });

  await sub.next();
  assert.equal(sub.listings(), 0);

  const offline = await session(t);

  offline.fake.models = { status: 503, body: {} };
  await offline.next();
  assert.equal(offline.used().id, "m");
});

void test("a failed listing or renewal is remembered for five minutes, except under a cost cap", async (t) => {
  const f = await session(t);

  f.fake.models = { status: 503, body: {} };
  await f.next();
  await f.next();
  assert.equal(f.listings(), 1);
  f.clock.advance(300_000);
  await f.next();
  assert.equal(f.listings(), 2);

  const expired = await session(t, { signIn: "expired" });

  expired.store.renews = false;
  await expired.next();
  await expired.next();
  assert.equal(expired.store.renewed, 1);

  const capped = await session(t, { maxCost: 1 });

  capped.fake.models = { status: 503, body: {} };
  await stderr(t, async () => {
    await capped.next();
    await capped.next();
  });
  assert.equal(capped.listings(), 2);
});

void test("only prompts wait, all share one five-second deadline, and a cost cap waits for the price", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });

  for (const maxCost of [undefined, 1]) {
    const f = await session(t, { maxCost, mode: "rpc" });

    // A wait before omp has a turn could not be cancelled.
    assert.deepEqual([...f.handlers.keys()].sort(), ["before_agent_start", "before_provider_request", "session_start"]);

    const first = await held(f);
    const second = f.prompt();

    t.mock.timers.tick(4_999);
    await turns();
    assert.equal(first.released(), false);
    t.mock.timers.tick(1);
    if (maxCost === undefined) await first.sent;
    else await turns();
    assert.equal(first.released(), maxCost === undefined);
    if (maxCost === undefined) {
      await second;
      // Print mode exits here: its next session must not wait again.
      assert.equal(await f.due(), false);
    }
    await first.answer();
    await second;
    assert.equal(f.used().cost.input, maxCost === undefined ? 0 : 5);
    assert.deepEqual(f.shown.slice(0, 1), ["status: Updating hepos prices and limits…"]);
    assert.equal(f.shown.at(-1), "status: -");

    // A list that arrives late is used by the next prompt.
    await f.refreshed();
    await f.prompt();
    assert.equal(f.used().cost.input, 5);
  }
});

void test("a prompt to another provider's model never waits for hepos", async (t) => {
  const f = await session(t, { mode: "tui", maxCost: 1 });

  f.use({ provider: "other" });
  const first = await held(f);
  assert.equal(first.released(), true);
  assert.deepEqual(f.shown, []);
  await first.answer();
});

void test("in the terminal the wait is shown, and Esc or Ctrl+C ends it without sending the prompt on", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });

  for (const [key, aborts] of [
    ["\u001b", 0], // omp cancels the prompt on Esc itself.
    ["\u001b[27u", 0],
    ["\u0003", 1],
    ["\u001b[99;5u", 1],
  ] as const) {
    const f = await session(t, { mode: "tui", maxCost: 1 });
    const first = await held(f);

    assert.deepEqual(f.shown, ["working: Updating hepos prices and limits…"]);
    assert.equal(f.press("x"), false);
    await turns();
    assert.equal(first.released(), false);
    assert.equal(f.press(key), aborts === 1);
    if (aborts === 0) f.cancel();
    t.mock.timers.tick(50);
    await turns();
    assert.deepEqual([first.released(), f.aborts(), f.listening(), f.shown.at(-1)], [true, aborts, 0, "working: -"]);

    // Under a cap the next prompt still waits for the price.
    let released = false;
    const again = f.prompt().then(() => {
      released = true;
    });
    await turns();
    assert.equal(released, false);
    await first.answer();
    await again;
    assert.equal(f.used().cost.input, 5);
  }
});

void test("an Esc that omp uses for something else, such as closing suggestions, keeps the prompt waiting", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval"] });

  for (const priced of [true, false]) {
    const f = await session(t, { mode: "tui", maxCost: 1 });
    if (!priced) f.fake.models = { status: 200, body: { data: [entry("m"), entry("n")] } };
    const first = await held(f);

    assert.equal(f.press("\u001b"), false);
    t.mock.timers.tick(1_000);
    await turns();
    assert.deepEqual([first.released(), f.aborts(), f.listening()], [false, 0, 1]);
    await first.answer();
    assert.equal(f.used().cost.input, priced ? 5 : 0);
    assert.equal(f.shown.filter((line) => line.includes("no price is known for m")).length, priced ? 0 : 1);
  }
});

void test("print mode says on stderr what it waits for once that takes a second", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });

  const f = await session(t, { maxCost: 1 });
  const text = await stderr(t, async () => {
    const first = await held(f);
    t.mock.timers.tick(1_000);
    await first.answer();
  });

  assert.equal(text, "hepos Gateway (QA): updating prices and limits before the first request…\n");
});

void test("under a cost cap each model without a price is named once; a free one is not", async (t) => {
  const notice = (id: string) => `hepos Gateway (QA): no price is known for ${id}, so --max-cost cannot count it.`;
  const f = await session(t, { maxCost: 1, mode: "tui" });
  const notices = () => f.shown.filter((line) => line.startsWith("notice: ")).map((line) => line.slice(8));

  f.fake.models = { status: 200, body: { data: [{ ...entry("m"), ...free }, entry("n")] } };
  await f.next();
  assert.deepEqual(notices(), []);
  f.use({ id: "n" });
  await f.prompt();
  await f.prompt();
  assert.deepEqual(notices(), [notice("n")]);

  f.fake.models = { status: 200, body: { data: [entry("m"), entry("n")] } };
  f.clock.advance(7_200_000);
  await f.next();
  assert.deepEqual(notices(), [notice("n"), notice("m")]);

  const print = await session(t, { maxCost: 1 });

  print.fake.models = { status: 200, body: { data: [entry("m")] } };
  assert.equal(await stderr(t, () => print.next()), `${notice("m")}\n`);

  const uncapped = await session(t);

  uncapped.fake.models = print.fake.models;
  assert.equal(await stderr(t, () => uncapped.next()), "");
});

void test("an omp that moved its settings still gets the new prices, without the cap's wait and notice", async (t) => {
  settingsMoved = true;
  t.after(() => {
    settingsMoved = false;
  });
  const f = await session(t, { maxCost: 1 });

  assert.equal(await stderr(t, () => f.next()), "");
  assert.equal(f.used().cost.input, 5);
});
