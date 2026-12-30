import assert from "node:assert/strict";
import { writeFile } from "node:fs/promises";
import { join } from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";

import type { ExtensionAPI, ExtensionContext, ProviderConfig } from "@earendil-works/pi-coding-agent";

import { createGateway, decodeClaims, harnessView, refreshLeadMs } from "./gateway.ts";
import { type PiModel, piModel, register } from "./pi.ts";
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
  tempDir,
  testProfile,
  wholeListing,
} from "./testkit.ts";

type OAuth = NonNullable<ProviderConfig["oauth"]>;
type Callbacks = Parameters<OAuth["login"]>[0];
type RefreshContext = Parameters<NonNullable<ProviderConfig["refreshModels"]>>[0];

function capture() {
  const registered: { name: string; config: ProviderConfig }[] = [];
  const pi = {
    registerProvider: (name: string, config: ProviderConfig) => {
      registered.push({ name, config });
    },
    on: () => () => undefined,
    setModel: () => Promise.resolve(true),
  } as unknown as Parameters<typeof register>[0];

  return { pi, registered };
}

// The Gateway keeps a conversation on one model and in one prompt cache by
// this ID; another provider must never learn it.
void test("a request to hepos names its conversation, and no other provider's does", () => {
  const handlers: ((event: { headers: Record<string, string> }, ctx: unknown) => void)[] = [];
  const { pi, registered } = capture();

  register(
    {
      ...pi,
      on: (event: string, handler: (typeof handlers)[number]) => {
        if (event === "before_provider_headers") handlers.push(handler);
        return () => undefined;
      },
    } as unknown as typeof pi,
    createGateway(testProfile({ harness: "pi", client_id: "hepg-pi" }), headless),
  );

  const sent = (headers: Record<string, string>, session: string) => {
    for (const handler of handlers) handler({ headers }, { sessionManager: { getSessionId: () => session } });
    return headers["X-Session-ID"];
  };

  const ours = { Authorization: "Bearer t", ...registered[0].config.headers };

  assert.equal(sent({ ...ours }, "one"), "one");
  assert.equal(sent({ ...ours }, "one"), "one");
  assert.equal(sent({ ...ours }, "two"), "two");
  assert.equal(sent({ Authorization: "Bearer other" }, "one"), undefined);
  assert.equal(sent({ Authorization: "Bearer other", "X-Harness-ID": "pi" }, "one"), undefined);
  assert.equal(sent({ Authorization: "Bearer other", "X-Harness-ID": "pi", "X-Session-ID": "its own" }, "one"), "its own");
});

function setup(statusFile?: string, environment: typeof headless | typeof desktop = headless) {
  const fake = new FakeService();
  const clock = fakeClock();
  const { pi, registered } = capture();

  register(
    pi,
    createGateway(testProfile({ harness: "pi", client_id: "hepg-pi", status_file: statusFile }), {
      ...environment,
      fetch: fake.fetch,
      now: clock.now,
      sleep: clock.sleep,
      hostname: () => "box",
    }),
  );

  const [{ config }] = registered;
  const { oauth } = config;

  assert.ok(oauth && config.refreshModels !== undefined);

  const refreshModels = (context: RefreshContext) => {
    if (config.refreshModels === undefined) assert.fail("Pi registered no refreshModels");
    return config.refreshModels(context);
  };

  return { fake, config, oauth, refreshModels };
}

function context(overrides: Partial<RefreshContext>) {
  const published: unknown[] = [];
  const value: RefreshContext = {
    allowNetwork: true,
    signal: new AbortController().signal,
    publish: (publication) => {
      published.push(publication);

      return Promise.resolve(true);
    },
    ...overrides,
  };

  return { value, published };
}

const expectedModels = [
  {
    id: "claude-opus-5.5",
    name: "Claude Opus 5.5",
    api: "anthropic-messages",
    baseUrl: gateway,
    reasoning: true,
    input: ["text"],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: 200000,
    maxTokens: 16384,
  },
  {
    id: "gpt-5.5",
    name: "GPT-5.5",
    api: "openai-completions",
    baseUrl: `${gateway}/v1`,
    reasoning: false,
    input: ["text"],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: 400000,
    maxTokens: 16384,
  },
];

void test("the installed extension registers the profile's provider", async () => {
  const dir = await install("pi.ts", testProfile({ harness: "pi", client_id: "hepg-pi" }));
  // Loads the installed copy, as Pi does, so profile.json is read beside it.
  const { default: extension } = (await import(pathToFileURL(join(dir, "index.ts")).href)) as {
    default: (pi: ExtensionAPI) => void;
  };
  const { pi, registered } = capture();

  extension(pi as ExtensionAPI);

  assert.equal(registered.length, 1);

  const [{ name, config }] = registered;

  assert.equal(name, "hep-qa");
  assert.equal(config.name, "hepos Gateway (QA)");
  assert.equal(config.baseUrl, `${gateway}/v1`);
  assert.equal(config.api, "openai-completions");
  assert.equal(config.headers?.["X-Harness-ID"], "pi");
  assert.equal(config.apiKey, undefined);
});

void test("login signs in through the browser: onAuth names the issuer, a pasted address also finishes it", async () => {
  const { fake, oauth } = setup(undefined, desktop);
  const shown: { url: string; instructions?: string }[] = [];
  let approved: string | undefined;

  // The browser cannot reach the callback (another machine's): the person
  // pastes the address it landed on.
  const callbacks: Callbacks = {
    onAuth: (info) => {
      shown.push(info);
      approved = fake.approve(info.url);
    },
    onDeviceCode: () => assert.fail("the browser sign-in shows no device code"),
    onManualCodeInput: async () => {
      await Promise.resolve();

      return approved ?? assert.fail("no address yet");
    },
    onPrompt: () => assert.fail("no prompt"),
    onSelect: () => assert.fail("no select"),
  };
  const credentials = await oauth.login(callbacks);

  assert.equal(shown.length, 1);
  assert.equal(new URL(shown[0].url).searchParams.get("client_id"), "hepg-pi");
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(credentials.expires, 1_700_000_900_000 - refreshLeadMs);
  assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/device_authorization").length, 0);
});

void test("login shows the device code through onDeviceCode and refreshes with rotation", async () => {
  const { fake, oauth } = setup();
  const codes: unknown[] = [];

  fake.approveAfter(1);

  const callbacks: Callbacks = {
    onAuth: () => assert.fail("device flow uses onDeviceCode"),
    onDeviceCode: (info) => codes.push(info),
    onPrompt: () => assert.fail("no prompt"),
    onSelect: () => assert.fail("no select"),
  };
  const credentials = await oauth.login(callbacks);

  assert.deepEqual(codes, [
    {
      userCode: "ABCD-EFGH",
      verificationUri: `${issuer}/device?user_code=ABCD-EFGH`,
      intervalSeconds: 5,
      expiresInSeconds: 600,
    },
  ]);
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(oauth.getApiKey(credentials), credentials.access);
  assert.equal(fake.calls.find((call) => call.url.pathname.endsWith("/device_authorization"))?.form.get("client_id"), "hepg-pi");

  const refreshed = await oauth.refreshToken(credentials, new AbortController().signal);

  assert.equal(refreshed.refresh, "rt-secret-2");
  // Pi's model catalog refreshes the token only once `expires` has passed
  // (inference 5 minutes before): `expires` must never pass the access
  // token's own expiry (the fake's exp claim), so it is refreshLeadMs before it.
  assert.equal(credentials.expires, 1_700_000_900_000 - refreshLeadMs);
  assert.ok(refreshed.expires <= defined(decodeClaims(refreshed.access).exp) * 1000);
});

void test("a cancelled sign-in ends with exactly Pi's own words, which Pi keeps quiet about; a refused one keeps its reason", async () => {
  for (const environment of [desktop, headless]) {
    const { oauth } = setup(undefined, environment);
    const person = new AbortController();
    const cancel = () => {
      person.abort();
    };
    const callbacks: Callbacks = {
      signal: person.signal,
      onAuth: cancel,
      onDeviceCode: cancel,
      onPrompt: () => assert.fail("no prompt"),
      onSelect: () => assert.fail("no select"),
    };

    await assert.rejects(oauth.login(callbacks), (error: Error) => error.message === "Login cancelled");
  }

  const { fake, oauth } = setup();

  fake.polls = [{ status: 400, body: { error: "access_denied" } }];
  await assert.rejects(
    oauth.login({
      onAuth: () => assert.fail("device flow uses onDeviceCode"),
      onDeviceCode: () => undefined,
      onPrompt: () => assert.fail("no prompt"),
      onSelect: () => assert.fail("no select"),
    }),
    (error: Error) => error.message !== "Login cancelled" && error.message.includes("denied"),
  );
});

void test("an ended sign-in and spent money read as sentences, whichever body the Gateway sends", () => {
  type Handler = (event: { type: "message_end"; message: Record<string, unknown> }) => { message: Record<string, unknown> } | undefined;

  const handlers = new Map<string, Handler>();

  register(
    { registerProvider: () => undefined, on: (event: string, handler: Handler) => handlers.set(event, handler) } as unknown as Parameters<
      typeof register
    >[0],
    createGateway(testProfile({ harness: "pi", client_id: "hepg-pi" })),
  );

  const failed = { role: "assistant", provider: "hep-qa", stopReason: "error", content: [], model: "m" };
  const read = (errorMessage: string, change: Record<string, unknown> = {}) =>
    defined(handlers.get("message_end"))({ type: "message_end", message: { ...failed, errorMessage, ...change } });
  const problem = (status: number, detail: string) => ({ type: "about:blank", title: "T", status, detail, request_id: "r1" });
  // Pi 1.5.2 and 1.10.0 word an error so: an SDK that finds no message prints the whole body; Chat
  // Completions' takes the `error` object out of it, with a colon.
  const older = (status: number, detail: string) => `${String(status)} ${JSON.stringify(problem(status, detail))}`;
  const chat = (status: number, error: Record<string, string>) => `${String(status)}: ${JSON.stringify(error)}`;
  const messages = (status: number, detail: string, error: Record<string, string>) =>
    `${String(status)} ${JSON.stringify({ error, ...problem(status, detail) })}`;

  const page = "Plans & budgets: https://app.test.hep.dev/?section=analytics&view=plans";
  const ended = "Your hepos sign-in has ended. Run /login hep-qa. (request r1)";
  const credits = "This workspace is out of credits. Ask a workspace owner or admin to add credits in hepos Gateway.";
  const budget = "This workspace is out of budget: it reached its spending limit.";

  for (const [text, want] of [
    [older(401, "credential is not authorized"), ended],
    [older(401, "workspace API token required"), ended],
    [older(401, "admission is no longer authorized"), ended],
    [
      chat(401, {
        message: "Sign in again.",
        type: "authentication_error",
        code: "invalid_api_key",
        hepos_code: "sign_in_ended",
        request_id: "r1",
      }),
      ended,
    ],
    // Known by its marker, whatever words the Gateway comes to use beside it.
    [
      messages(401, "new words", {
        message: "Sign in again.",
        type: "authentication_error",
        hepos_code: "sign_in_ended",
        request_id: "r1",
      }),
      ended,
    ],
    [
      older(402, "workspace credit balance exhausted"),
      `This workspace is out of credits. Ask a workspace owner or admin to add some. ${page} (request r1)`,
    ],
    [
      chat(402, {
        message: credits,
        type: "insufficient_quota",
        code: "credit_balance_exhausted",
        hepos_code: "workspace_credits_exhausted",
        request_id: "r1",
      }),
      `${credits} ${page} (request r1)`,
    ],
    [
      messages(402, "new words", { message: credits, type: "billing_error", hepos_code: "workspace_credits_exhausted" }),
      `${credits} ${page} (request r1)`,
    ],
    [
      older(429, "workspace settled spending budget exceeded"),
      `You are out of budget in this workspace. Wait until it resets, or ask a workspace owner or admin to raise it. ${page} (request r1)`,
    ],
    [
      chat(429, { message: budget, type: "usage_limit_reached", code: "spend_limit_reached", hepos_code: "workspace_budget_reached" }),
      `${budget} ${page}`,
    ],
    // Signing in again would not help: the Gateway's own words stay.
    [
      chat(401, { message: "Send one credential, not two.", hepos_code: "credentials_conflict", request_id: "r1" }),
      "Send one credential, not two. (request r1)",
    ],
    [chat(401, { message: "This request has no sign-in.", hepos_code: "sign_in_required", request_id: "r1" }), ended],
    // A request ID is cleaned and bounded.
    [
      chat(429, { message: budget, hepos_code: "workspace_budget_reached", request_id: `\u001B[31m r) ${"x".repeat(100)}` }),
      `${budget} ${page} (request 31mr${"x".repeat(60)})`,
    ],
  ]) {
    assert.deepEqual(read(text), { message: { ...failed, errorMessage: want } }, text);
  }

  const mine = older(401, "credential is not authorized");

  // Another provider, an answer, and what a model's own provider refused keep Pi's text.
  for (const [text, change] of [
    [mine, { provider: "openai" }],
    [mine, { stopReason: "aborted" }],
    [mine, { role: "user" }],
    [`401 ${JSON.stringify({ detail: "Unauthorized" })}`, {}],
    [`401 ${JSON.stringify({ status: 401, title: "Unauthorized", detail: "Authentication failed" })}`, {}],
    [chat(401, { message: "bad key at your provider", type: "authentication_error", code: "invalid_api_key" }), {}],
    [
      `401 ${JSON.stringify({ error: { message: "bad key at your provider", type: "authentication_error", code: "invalid_api_key" } })}`,
      {},
    ],
    [chat(402, { message: "Top up", type: "insufficient_quota", code: "credit_balance_exhausted" }), {}],
    [chat(429, { message: "Slow down", type: "usage_limit_reached", code: "spend_limit_reached" }), {}],
    [chat(401, { message: "Incorrect API key provided", type: "invalid_request_error", code: "invalid_api_key" }), {}],
    [
      `401 ${JSON.stringify({ type: "error", error: { type: "authentication_error", message: "invalid x-api-key" }, request_id: "r" })}`,
      {},
    ],
    [chat(429, { message: "Rate limit reached", type: "requests", code: "rate_limit_exceeded" }), {}],
    [older(429, "something new"), {}],
    [older(503, "authorization is temporarily unavailable; retry shortly"), {}],
    ["401 {not json}", {}],
    ["Connection error.", {}],
  ] as const) {
    assert.equal(read(text, change), undefined, text);
  }
});

void test("Pi lists each model once, also from the whole listing", async () => {
  const { fake, refreshModels } = setup();

  fake.models = wholeListing;

  const { value } = context({ credential: { type: "oauth", access: "access", refresh: "refresh", expires: 0 } });
  const models = (await refreshModels(value)) as PiModel[];

  assert.deepEqual(
    models.map((model) => model.id),
    ["claude-opus-5.5", "gpt-5.5"],
  );
});

void test("refreshModels lists the signed-in person's models and keeps them for offline starts", async () => {
  const { fake, refreshModels } = setup();
  const { value, published } = context({
    credential: { type: "oauth", access: "access", refresh: "refresh", expires: 0 },
  });

  assert.deepEqual(await refreshModels(value), expectedModels);
  assert.equal(fake.calls.at(-1)?.headers.get("authorization"), "Bearer access");
  assert.equal(fake.calls.at(-1)?.headers.get("x-harness-id"), "pi");

  const [publication] = published as [{ persist: { models: unknown[] } }];

  assert.deepEqual(
    publication.persist.models,
    expectedModels.map((model) => ({ ...model, provider: "hep-qa" })),
  );

  const offline = context({
    allowNetwork: false,
    credential: { type: "oauth", access: "access", refresh: "refresh", expires: 0 },
    stored: publication.persist as NonNullable<RefreshContext["stored"]>,
  });
  const calls = fake.calls.length;

  assert.deepEqual(await refreshModels(offline.value), expectedModels);
  assert.equal(fake.calls.length, calls);
});

void test("images, output limit and price reach Pi and survive an offline start; an edited file's bad ones do not", async () => {
  const { fake, refreshModels } = setup();
  const credential = { type: "oauth", access: "access", refresh: "refresh", expires: 0 } as const;

  fake.models = {
    status: 200,
    body: {
      data: [
        {
          id: "m",
          context_length: 200_000,
          input_modalities: ["text", "image"],
          max_output_tokens: 64_000,
          pricing: { currency: "USD", input_micros_per_million: 550_000, output_micros_per_million: 2_190_000, estimated: false },
        },
      ],
    },
  };

  const { value, published } = context({ credential });
  const [model] = (await refreshModels(value)) as PiModel[];

  assert.deepEqual(model.input, ["text", "image"]);
  assert.deepEqual(model.cost, { input: 0.55, output: 2.19, cacheRead: 0.55, cacheWrite: 0.55 });
  // The model writes 64,000, but a cancelled request can be charged its whole limit.
  assert.equal(model.maxTokens, 32_000);

  const client = createGateway(testProfile({ harness: "pi", client_id: "hepg-pi" }));
  assert.deepEqual(piModel(client, harnessView([{ id: "gpt-5-vision", input_modalities: ["text", "file"] }]).models[0]).input, ["text"]);
  assert.deepEqual(piModel(client, harnessView([{ id: "gpt-5-vision" }]).models[0]).input, ["text"]);
  assert.equal(piModel(client, harnessView([{ id: "m", max_output_tokens: 8000 }]).models[0]).maxTokens, 8000);

  const [{ persist }] = published as [{ persist: { models: Record<string, unknown>[] } }];
  const offline = async (models: Record<string, unknown>[]) =>
    refreshModels(
      context({ allowNetwork: false, credential, stored: { models } as unknown as NonNullable<RefreshContext["stored"]> }).value,
    );

  assert.deepEqual(await offline(persist.models), [model]);

  const [edited] = (await offline([{ ...persist.models[0], input: "image", maxTokens: -1, cost: { input: -1, output: 1 } }])) as PiModel[];
  assert.deepEqual(edited.input, ["text"]);
  assert.deepEqual(edited.cost, { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 });
  assert.equal(edited.maxTokens, 16_384);
});

void test("a kept model's base URL comes from the current profile, never the file", async () => {
  const { refreshModels } = setup();
  const keep = (models: Record<string, unknown>[]) =>
    context({
      allowNetwork: false,
      credential: { type: "oauth", access: "access", refresh: "refresh", expires: 0 },
      stored: { models } as unknown as NonNullable<RefreshContext["stored"]>,
    }).value;
  const base = { provider: "hep-qa", name: "GPT", api: "openai-completions", reasoning: false, contextWindow: 1000 };

  assert.deepEqual(
    (await refreshModels(keep([{ ...base, id: "gpt", baseUrl: "https://evil.example/v1" }]))).map((model) => [model.id, model.baseUrl]),
    [["gpt", `${gateway}/v1`]],
  );
  assert.deepEqual(
    (await refreshModels(keep([{ ...base, id: "claude", api: "anthropic-messages", baseUrl: "https://evil.example" }]))).map(
      (model) => model.baseUrl,
    ),
    [gateway],
  );
  assert.deepEqual(
    await refreshModels(
      keep([
        { ...base, id: "a", contextWindow: -1 },
        { ...base, id: "b", contextWindow: 1.5 },
        { ...base, id: "c", name: 7 },
        { ...base, id: "{file:x}" },
        { ...base, id: "d", provider: "other" },
      ]),
    ),
    [],
  );
});

void test("refreshModels lists nothing when signed out and records the sign-out", async () => {
  const statusFile = join(await tempDir("hepos-status-"), "pi-qa.json");

  await writeFile(statusFile, JSON.stringify({ version: 1, signed_in: true, subject: "user_01" }));

  const { fake, refreshModels } = setup(statusFile);

  assert.deepEqual(await refreshModels(context({}).value), []);
  assert.equal(fake.calls.length, 0);
  assert.equal((await readStatus(statusFile)).signed_in, false);
});

void test("after an upgrade Pi's first prompt uses the listed price and limit, print mode included", async (t) => {
  type Handler = (event: unknown, ctx: ExtensionContext) => unknown;
  type Model = NonNullable<ExtensionContext["model"]>;

  const { dir } = await scratch(t, "pi-list-");
  const credential = { type: "oauth", access: jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 }), refresh: "r", expires: 0 } as const;

  for (const mode of ["print", "rpc", "tui"]) {
    const fake = new FakeService();
    const clock = fakeClock();
    const client = createGateway(testProfile({ harness: "pi", client_id: "hepg-pi", status_file: join(dir, `${mode}.json`) }), {
      ...headless,
      fetch: fake.fetch,
      now: clock.now,
      sleep: clock.sleep,
      hostname: () => "box",
    });
    const handlers = new Map<string, Handler>();
    const entry = { id: "m", supported_endpoint_types: ["openai"] };
    // The list an older hep saved: no price and no limit.
    let saved = piModel(client, harnessView([entry]).models[0]) as unknown as Model;
    let used = { ...saved, provider: "hep-qa" } as Model;
    let registered: ProviderConfig | undefined;

    fake.models = {
      status: 200,
      body: {
        data: [
          {
            ...entry,
            max_output_tokens: 8000,
            pricing: { currency: "USD", input_micros_per_million: 5_000_000, output_micros_per_million: 25_000_000, estimated: false },
          },
        ],
      },
    };
    register(
      {
        registerProvider: (_name: string, config: ProviderConfig) => {
          registered = config;
        },
        on: (event: string, handler: Handler) => {
          handlers.set(event, handler);
        },
        setModel: (model: Model) => {
          used = model;
          return Promise.resolve(true);
        },
      } as unknown as Parameters<typeof register>[0],
      client,
    );

    const ctx = {
      mode,
      get model() {
        return used;
      },
      modelRegistry: {
        getProviderAuthStatus: () => ({ configured: true }),
        find: () => saved,
        refresh: async () => {
          const [model] = defined(await registered?.refreshModels?.(context({ credential }).value));
          saved = { ...model, provider: "hep-qa" } as unknown as Model;
        },
      },
    } as unknown as ExtensionContext;
    const start = async () => {
      await defined(handlers.get("session_start"))({ type: "session_start" }, ctx);
      // The terminal interface refreshes every list itself.
      if (mode === "tui") await ctx.modelRegistry.refresh();
      await defined(handlers.get("before_agent_start"))({ type: "before_agent_start" }, ctx);
    };
    const listings = () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length;

    await start();
    assert.deepEqual([used.cost.input, used.cost.output, used.maxTokens, listings()], [5, 25, 8000, 1], mode);
    if (mode !== "tui") {
      await start();
      assert.equal(listings(), 1, "a current list was fetched again");
    }
  }
});

void test("Pi's print mode drops an unanswered listing with its last wait; other modes and models are left alone", async (t) => {
  type Handler = (event: unknown, ctx: ExtensionContext) => unknown;

  t.mock.timers.enable({ apis: ["setTimeout"] });

  const { dir, beforeRemoval } = await scratch(t, "pi-late-");
  const credential = { type: "oauth", access: jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 }), refresh: "r", expires: 0 } as const;
  const turns = async () => {
    for (let i = 0; i < 30; i += 1) await new Promise((resolve) => setImmediate(resolve));
  };

  for (const [mode, provider, dropped] of [
    ["print", "hep-qa", true],
    ["json", "hep-qa", true],
    ["rpc", "hep-qa", false],
    ["print", "other", true], // Its prompt does not wait; the listing ends with the agent.
  ] as const) {
    const handlers = new Map<string, Handler>();
    let config: ProviderConfig | undefined;
    let signal: AbortSignal | null | undefined;
    const asked = Promise.withResolvers<undefined>();
    const client = createGateway(testProfile({ harness: "pi", client_id: "hepg-pi", status_file: join(dir, `${mode}-${provider}.json`) }), {
      ...headless,
      // A gateway that never answers.
      fetch: (_url: unknown, init?: RequestInit) => {
        signal = init?.signal;
        asked.resolve(undefined);
        return new Promise<Response>((_, reject) => {
          signal?.addEventListener("abort", () => {
            reject(new Error("aborted"));
          });
        });
      },
    });

    beforeRemoval(() => client.statusWritten());
    register(
      {
        registerProvider: (_name: string, value: ProviderConfig) => {
          config = value;
        },
        on: (event: string, handler: Handler) => {
          handlers.set(event, handler);
        },
      } as unknown as Parameters<typeof register>[0],
      client,
    );

    let refreshed: Promise<unknown> = Promise.resolve();
    const ctx = {
      mode,
      model: { provider, id: "m" },
      modelRegistry: {
        getProviderAuthStatus: () => ({ configured: true }),
        find: () => undefined,
        refresh: () => (refreshed = Promise.resolve(config?.refreshModels?.(context({ credential }).value)).catch(() => undefined)),
      },
    } as unknown as ExtensionContext;
    const fire = async (event: string) => {
      await defined(handlers.get(event))({ type: event }, ctx);
    };
    let released = false;

    await fire("session_start");
    await asked.promise;

    const prompt = fire("before_agent_start").then(() => {
      released = true;
    });

    await turns();
    assert.equal(released, provider === "other", `${mode} ${provider}`);
    assert.equal(signal?.aborted, false);
    t.mock.timers.tick(5_000);
    await prompt;
    await fire("agent_end");
    assert.equal(signal.aborted, dropped, `${mode} ${provider}`);

    if (dropped) {
      await refreshed;
      // Remembered, so the script's next run does not wait again.
      assert.equal(await client.listDue("pi"), false);
    }
  }
});
