import assert from "node:assert/strict";
import { join } from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";

import type { ExtensionAPI, ProviderConfig } from "@oh-my-pi/pi-coding-agent";

import { createGateway, harnessView, refreshLeadMs } from "./gateway.ts";
import { ompModel, register } from "./omp.ts";
import { desktop, FakeService, fakeClock, gateway, headless, install, issuer, jwt, testProfile } from "./testkit.ts";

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

const monthEnd = "2027-01-01T00:00:00Z";
const settled = (usd: number, unknown = 0) => ({ micros: usd * 1_000_000, unknown });

const own = (period: string, limit: number, usd: number, action = "hard") => ({
  shared: false,
  period,
  resets_at: monthEnd,
  action,
  limit_micros: limit * 1_000_000,
  spent: settled(usd),
});

function usage() {
  const { fake, config, oauth } = setup();
  const provider = config.usage;
  assert.ok(provider);

  return {
    fake,
    oauth,
    provider,
    read: () =>
      provider.fetchUsage(
        { provider: "hep-qa", credential: { type: "oauth", accessToken: "access-secret" } },
        { fetch: () => assert.fail() },
      ),
    answer: (usd: { micros: number; unknown: number }, budgets: unknown[]) => {
      fake.spending = { status: 200, body: { as_of: monthEnd, period: "month", resets_at: monthEnd, spent: usd, budgets } };
    },
  };
}

void test("omp shows what hepos charged this month when no budget of their own covers it", async () => {
  const { fake, read, answer } = usage();
  answer(settled(12.5, 2), []);

  const report = await read();

  assert.deepEqual(report?.notes, ["hepos Gateway (QA)", "Approximate: running requests not counted"]);
  assert.deepEqual(report.limits, [
    {
      id: "hep-qa:month",
      label: "Charged by hepos this month",
      scope: { provider: "hep-qa", windowId: "monthly" },
      window: { id: "monthly", label: "this month", durationMs: 2_592_000_000, resetsAt: Date.parse(monthEnd) },
      amount: { unit: "usd", used: 12.5 },
      status: "ok",
      notes: ["2 requests without a known charge are not included"],
    },
  ]);

  const call = fake.calls.at(-1);
  assert.equal(call?.headers.get("authorization"), "Bearer access-secret");
  assert.equal(call.redirect, "error");
});

void test("own budgets show amounts and a reached limit; the month is not listed twice", async () => {
  const { read, answer } = usage();
  answer(settled(52), [own("day", 5, 1), own("week", 20, 19), own("day", 0, 0), own("month", 50, 52)]);

  const shown = (await read())?.limits.map((limit) => [
    limit.label,
    limit.scope.windowId,
    limit.amount.usedFraction,
    limit.status,
    limit.notes,
  ]);

  assert.deepEqual(shown, [
    ["Your budget this month", "monthly", 1.04, "exhausted", ["Limit reached: new requests may be refused until it resets"]],
    // omp's status line takes the first budget of today's and this week's window: the most used one.
    ["Your budget today", "1d", 1, "exhausted", ["Limit reached: new requests may be refused until it resets"]],
    ["Your budget this week", "7d", 0.95, "warning", []],
    ["Your budget today", "1d", 0.2, "ok", []],
  ]);
});

void test("a used-up day that resets with the month does not use up the month", async () => {
  const { read, answer } = usage();
  answer(settled(20), [own("day", 5, 5), own("week", 50, 10), own("month", 100, 20)]);

  // omp calls a budget blocked by a used-up one that resets no earlier, unless it knows that one is shorter.
  assert.deepEqual(
    (await read())?.limits.map(({ window }) => [window?.id, window?.durationMs, window?.resetsAt]),
    [
      ["1d", 86_400_000, Date.parse(monthEnd)],
      ["7d", 604_800_000, Date.parse(monthEnd)],
      ["monthly", 2_592_000_000, Date.parse(monthEnd)],
    ],
  );
});

void test("a reached fallback budget says another model or a refusal follows, and blocks no other budget", async () => {
  const { read, answer } = usage();
  answer(settled(12), [own("month", 10, 12, "fallback"), own("week", 50, 5, "fallback")]);

  const limits = (await read())?.limits;

  assert.deepEqual(
    limits?.map(({ status, notes }) => [status, notes]),
    [
      ["warning", ["Limit reached: another allowed model, or refused if none fits, until 2027-01-01 (UTC)"]],
      ["ok", []],
    ],
  );
  // Without its times omp cannot call the week blocked until the month resets.
  assert.deepEqual(limits[0].window, { id: "monthly", label: "this month" });
});

void test("each sign-in is told apart by person and workspace, never by one alone", async () => {
  const { fake, oauth, provider, answer } = usage();
  answer(settled(0), []);
  fake.approveAfter(0);

  const both = { accountId: "user_01", orgId: "ws_01" };
  const ids = ({ accountId, orgId }: { accountId?: unknown; orgId?: unknown }) => ({ accountId, orgId });
  const credentials = await oauth.login({ onAuth: () => undefined, onPrompt: () => assert.fail() } satisfies Callbacks);
  assert.ok(typeof credentials === "object");
  assert.deepEqual(ids(credentials), both);

  const refreshed = await oauth.refreshToken?.(credentials);
  assert.ok(refreshed);
  assert.deepEqual(ids(refreshed), both);

  const metadata = async (accessToken: string) =>
    (await provider.fetchUsage({ provider: "hep-qa", credential: { type: "oauth", accessToken } }, { fetch: () => assert.fail() }))
      ?.metadata;
  assert.deepEqual(await metadata(refreshed.access), both);
  assert.deepEqual(await metadata(jwt({ sub: "user_01" })), {});
});

void test("a shared budget shows only its share left, and never as used up", async () => {
  const { read, answer } = usage();
  answer(settled(12.5), [
    { shared: true, period: "month", resets_at: monthEnd, remaining_percent: 35 },
    { shared: true, period: "lifetime", remaining_percent: 0 },
  ]);

  const limits = (await read())?.limits.slice(1);

  assert.deepEqual(
    limits?.map(({ label, amount, status, notes }) => [label, amount, status, notes]),
    [
      [
        "Shared budget all time",
        { unit: "percent", usedFraction: 0.95, remainingFraction: 0.05 },
        "warning",
        ["Less than 5% left, or none"],
      ],
      [
        "Shared budget this month",
        { unit: "percent", usedFraction: 0.65, remainingFraction: 0.35 },
        "ok",
        ["Share left is rounded down to 5%"],
      ],
    ],
  );
  assert.equal(limits[0].window?.resetsAt, undefined);
});

void test("an older gateway has no usage; a refused, broken or slow one fails without the token", async (t) => {
  const { fake, provider, read } = usage();

  assert.equal(await read(), null);
  // omp keeps an answer, or its absence, for a minute.
  assert.equal(provider.minRefreshIntervalMs, 60_000);
  assert.equal(provider.failureBackoffMs, 60_000);
  // A failed read never brings back amounts from before it, such as after a sign-in was revoked.
  assert.equal(provider.retainLastGoodOnFailure, false);

  const fails = (pattern: RegExp) =>
    assert.rejects(read(), (error: Error) => pattern.test(error.message) && !error.message.includes("access-secret"));

  fake.spending = { status: 401, body: { detail: "access-secret" } };
  await fails(/HTTP 401/);

  for (const body of [undefined, {}, { resets_at: monthEnd, spent: { micros: -1, unknown: 0 }, budgets: [] }]) {
    fake.spending = { status: 200, body };
    await fails(/invalid spending/);
  }

  // Every timeout of at most three seconds has passed: the read must be bounded by one.
  const timeout = AbortSignal.timeout.bind(AbortSignal);
  t.mock.method(AbortSignal, "timeout", (ms: number) => (ms <= 3_000 ? AbortSignal.abort() : timeout(ms)));
  await fails(/cancelled/);
});
