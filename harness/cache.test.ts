// Claude's prompt cache through the Gateway: which lifetime a request asks for,
// before and after a pause, on both wires and in both harnesses.

import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { registerHooks } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test, type TestContext } from "node:test";

import { createGateway } from "./gateway.ts";
import { register as registerOMP } from "./omp.ts";
import { register as registerPi } from "./pi.ts";
import { jwt, testProfile } from "./testkit.ts";

// omp serves its settings registry from inside its binary; this one reads the
// settings a test gives, or is gone as after a move.
let settingsMoved = false;

registerHooks({
  resolve: (specifier, context, next) => {
    if (specifier !== "@oh-my-pi/pi-coding-agent/config/registry") return next(specifier, context);
    if (settingsMoved) throw new Error(`Cannot find package '${specifier}'`);

    return {
      url: `data:text/javascript,${encodeURIComponent("export const lookup = (id) => ({ get: (settings) => settings[id] });")}`,
      shortCircuit: true,
    };
  },
});

type Payload = Record<string, unknown>;
type Handler = (event: { payload: unknown }, ctx: unknown) => unknown;
type Session = { id: string; branch: unknown[]; agent: { kind: "main" | "sub"; name: string } };

// As hepg lists them: a name's provider is its first model's, and the
// connection is left out when its models are served through several.
const entry = (id: string, provider: string, connection?: string) => ({
  id,
  hep_credential: { source: "platform", provider, connection_id: connection, billing: "hepos_credits", status: "active" },
});
const listing = [
  entry("claude-opus-5.6", "anthropic", "conn_a"),
  entry("anthropic/claude-opus-5-6", "anthropic"),
  entry("hep/virtual/anthropic-coding", "anthropic"),
  entry("claude-opus-5.5", "anthropic"),
  entry("claude-haiku-5.5", "openrouter", "conn_o"),
  entry("vercel/anthropic/claude-opus-5.6", "vercel"),
  entry("custom/claude", "custom", "conn_c"),
  entry("hep/virtual/coding", "hepg"),
  entry("gpt-5.5", "openai", "conn_g"),
  { id: "claude-sonnet-5.5" },
];

const minute = 60_000;
const systemPrompt = "You are a coding assistant. Work in the person's repository.";

/** One harness with the extension: `send` is one provider request, answered with its final payload. */
async function host(
  t: TestContext,
  harness: "omp" | "pi",
  settings: Record<string, unknown> = { "providers.cacheRetention": "auto" },
  prompt = systemPrompt,
) {
  t.mock.timers.enable({ apis: ["Date"], now: 1_700_000_000_000 });

  const handlers: Handler[] = [];
  const pi = {
    registerProvider: () => undefined,
    on: (event: string, handler: Handler) => {
      if (event === "before_provider_request") handlers.push(handler);
    },
    setModel: () => Promise.resolve(true),
    pi: { VERSION: "19.8.14", settings },
  };
  const extension = harness === "omp" ? registerOMP : (registerPi as unknown as typeof registerOMP);

  const dir = await mkdtemp(join(tmpdir(), "hep-cache-"));
  t.after(() => rm(dir, { recursive: true }));

  const list = { status: 200, data: listing as readonly unknown[] };
  const fetch = () => Promise.resolve(Response.json({ data: list.data }, { status: list.status }));
  const gateway = createGateway(testProfile({ harness, status_file: join(dir, "status.json") }), { fetch });
  const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
  const relist = () => gateway.models(access, undefined, harness);

  await gateway.signedIn(access);
  await relist();
  extension(pi as unknown as Parameters<typeof registerOMP>[0], gateway);

  const session = (id = "main", agent: Session["agent"] = { kind: "main", name: "main" }): Session => ({ id, branch: [], agent });
  const send = async (from: Session, payload: Payload, model: Payload = {}): Promise<Payload> => {
    const wire = "system" in payload ? "anthropic-messages" : "openai-completions";
    const ctx = {
      model: { provider: "hep-qa", id: "claude-opus-5.6", api: wire, ...model },
      agent: from.agent,
      getSystemPrompt: () => (harness === "omp" ? [prompt] : prompt),
      sessionManager: { getSessionId: () => from.id, getSessionFile: () => undefined, getBranch: () => from.branch },
    };
    let current: unknown = payload;

    for (const handler of handlers) current = (await handler({ payload: current }, ctx)) ?? current;

    return current as Payload;
  };
  const answered = (to: Session, tokens = 20_000) => {
    to.branch.push({ type: "message", message: { role: "assistant", timestamp: Date.now(), usage: { input: tokens, cacheRead: 0 } } });
  };
  const wait = (ms: number) => {
    t.mock.timers.tick(ms);
  };

  return { session, send, answered, wait, list, relist };
}

const marker = { type: "ephemeral" };
const hour = { type: "ephemeral", ttl: "1h" };

const chat = (): Payload => ({
  model: "claude-opus-5.6",
  messages: [
    { role: "system", content: systemPrompt },
    { role: "user", content: "hello" },
  ],
});
const messages = (cache: Payload = marker): Payload => ({
  model: "hep/virtual/anthropic-coding",
  system: [
    { type: "text", text: "billing" },
    { type: "text", text: systemPrompt, cache_control: cache },
  ],
  tools: [{ name: "read" }, { name: "bash", cache_control: cache }],
  messages: [
    { role: "user", content: "hello" },
    { role: "assistant", content: [{ type: "text", text: "hi" }] },
    { role: "user", content: [{ type: "tool_result", tool_use_id: "t", content: "x", cache_control: cache }] },
  ],
});
const chatHour = () => ({ ...chat(), prompt_cache_retention: "24h" });

for (const harness of ["omp", "pi"] as const) {
  void test(`${harness}: a conversation asks for an hour from its first request after a pause, and keeps it`, async (t) => {
    const { session, send, wait } = await host(t, harness);

    for (const [wire, plain, raised] of [
      ["chat", chat, chatHour()],
      ["messages", messages, messages(hour)],
    ] as const) {
      const main = session(wire);

      assert.deepEqual(await send(main, plain()), plain(), "a new conversation");
      wait(6 * minute);
      assert.deepEqual(await send(main, plain()), plain(), "no pause: Anthropic may still hold the cache");
      wait(6 * minute + 1);
      assert.deepEqual(await send(main, plain()), raised, "after the pause");
      wait(1000);
      assert.deepEqual(await send(main, plain()), raised, "right after it");
      wait(90 * minute);
      assert.deepEqual(await send(main, plain()), raised, "after a long one");
      assert.deepEqual(await send(session(`${wire} other`), plain()), plain(), "another conversation");
    }
  });

  void test(`${harness}: a resumed conversation continues from its session file`, async (t) => {
    const { session, send, answered, wait } = await host(t, harness);
    const early = session("early");
    const paused = session("paused");

    answered(early);
    answered(paused);
    wait(20 * minute);
    answered(paused);
    wait(minute);

    assert.deepEqual(await send(paused, chat()), chatHour(), "it had paused before, so its cache holds an hour");
    assert.deepEqual(await send(early, chat()), chatHour(), "resuming is the pause");

    const soon = session("soon");

    answered(soon);
    wait(minute);
    assert.deepEqual(await send(soon, chat()), chat(), "resumed within 5 minutes");
  });

  void test(`${harness}: a clock set back is no pause, and does not hide the next one`, async (t) => {
    const { session, send, wait } = await host(t, harness);
    const main = session();

    await send(main, chat());
    t.mock.timers.setTime(Date.now() - 120 * minute);
    assert.deepEqual(await send(main, chat()), chat(), "just after it was set back");
    wait(10 * minute);
    assert.deepEqual(await send(main, chat()), chatHour(), "the next pause");
    t.mock.timers.setTime(Date.now() - 120 * minute);
    assert.deepEqual(await send(main, chat()), chatHour(), "the hour stays");
  });

  void test(`${harness}: side requests count only when they read the conversation`, async (t) => {
    const { session, send, wait } = await host(t, harness);
    const main = session();
    const title = { messages: [{ role: "system", content: "Write a title." }] };

    await send(main, chat());
    wait(4 * minute);
    await send(main, chat());
    wait(4 * minute);
    assert.deepEqual(await send(main, chat()), chat(), "a recap kept the cache alive");
    wait(4 * minute);
    assert.deepEqual(await send(main, title), title);
    wait(4 * minute);
    assert.deepEqual(await send(main, chat()), chatHour(), "a title did not");
    assert.deepEqual(await send(main, title), title, "a title is never read again");
  });

  void test(`${harness}: a system prompt with markup is still the session's own`, async (t) => {
    const { session, send, wait } = await host(t, harness, undefined, "Use <thinking> tags.");
    const main = session();
    // omp breaks the tag up with an invisible space before it sends it.
    const sent = { ...chat(), messages: [{ role: "system", content: "Use <\u200bthinking> tags." }] };

    await send(main, sent);
    wait(10 * minute);
    assert.deepEqual(await send(main, sent), { ...sent, prompt_cache_retention: "24h" });
  });

  void test(`${harness}: only models that Anthropic alone serves are asked for an hour`, async (t) => {
    const { session, send, wait, list, relist } = await host(t, harness);
    const main = session();

    await send(main, chat());
    wait(10 * minute);

    for (const model of [
      ...["claude-opus-5.5", "claude-haiku-5.5", "vercel/anthropic/claude-opus-5.6", "custom/claude"].map((id) => ({ id })),
      ...["hep/virtual/coding", "gpt-5.5", "claude-sonnet-5.5", "claude-not-listed"].map((id) => ({ id })),
      { provider: "anthropic" },
    ]) {
      assert.deepEqual(await send(main, chat(), model), chat(), JSON.stringify(model));
      assert.deepEqual(await send(main, messages(), model), messages(), JSON.stringify(model));
    }

    for (const id of ["anthropic/claude-opus-5-6", "hep/virtual/anthropic-coding", "claude-opus-5.6"]) {
      assert.deepEqual(await send(main, chat(), { id }), chatHour(), id);
    }

    list.status = 503;
    await assert.rejects(relist());
    assert.deepEqual(await send(main, chat()), chatHour(), "a failed listing does not take the hour back");

    list.status = 200;
    list.data = [entry("claude-opus-5.6", "openrouter", "conn_o")];
    await relist();
    assert.deepEqual(await send(main, chat()), chat(), "another provider serves it now");
  });

  void test(`${harness}: a request with an empty retention, as Pi builds it, names no lifetime`, async (t) => {
    const { session, send, wait } = await host(t, harness);
    const main = session();
    const empty = { ...chat(), prompt_cache_retention: undefined };

    await send(main, empty);
    wait(10 * minute);
    assert.deepEqual(await send(main, empty), chatHour());
  });

  void test(`${harness}: a lifetime the request already names stays`, async (t) => {
    const { session, send, wait } = await host(t, harness);
    const main = session();
    const named = { ...chat(), prompt_cache_retention: "in_memory" };
    const short = messages({ type: "ephemeral", ttl: "5m" });

    await send(main, chat());
    wait(10 * minute);
    assert.deepEqual(await send(main, named), named);
    assert.deepEqual(await send(main, short), short);
  });
}

void test("omp: an agent stays at 5 minutes until its own context is long", async (t) => {
  const { session, send, answered, wait } = await host(t, "omp");
  const agent = session("agent", { kind: "sub", name: "task" });

  await send(agent, chat());
  answered(agent, 99_000);
  wait(10 * minute);
  assert.deepEqual(await send(agent, chat()), chat());
  answered(agent, 100_000);
  wait(10 * minute);
  assert.deepEqual(await send(agent, chat()), chatHour());

  const failed = session("failed", { kind: "sub", name: "task" });

  await send(failed, chat());
  answered(failed, 150_000);
  answered(failed, 0);
  wait(10 * minute);
  assert.deepEqual(await send(failed, chat()), chatHour(), "a failed answer does not hide its size");
  assert.deepEqual(await send({ ...failed, id: "failed, resumed" }, chat()), chatHour());

  const revived = session("revived", { kind: "sub", name: "task" });

  answered(revived, 20_000);
  wait(10 * minute);
  answered(revived, 150_000);
  wait(minute);
  assert.deepEqual(await send(revived, chat()), chat(), "it was short when it paused");
});

void test("omp: the person's own setting decides", async (t) => {
  const main: Session["agent"] = { kind: "main", name: "main" };
  const reviewer: Session["agent"] = { kind: "sub", name: "reviewer" };
  const overrides = { "task.agentCacheRetentionOverrides": { reviewer: "short" } };

  for (const [name, settings, agent, first, afterPause] of [
    ["short", { "providers.cacheRetention": "short" }, main, chat(), chat()],
    ["off", { "providers.cacheRetention": "none" }, main, chat(), chat()],
    ["long", { "providers.cacheRetention": "long" }, main, chatHour(), chatHour()],
    ["long, but this agent short", { "providers.cacheRetention": "long", ...overrides }, reviewer, chat(), chat()],
    ["automatic, another agent's override", { "providers.cacheRetention": "auto", ...overrides }, main, chat(), chatHour()],
  ] as const) {
    await t.test(name, async (t) => {
      const { session, send, wait } = await host(t, "omp", settings);
      const from = session("one", agent);

      assert.deepEqual(await send(from, chat()), first);
      wait(10 * minute);
      assert.deepEqual(await send(from, chat()), afterPause);
    });
  }

  await t.test("settings hep cannot read are not overruled", async (t) => {
    settingsMoved = true;
    t.after(() => {
      settingsMoved = false;
    });

    const { session, send, wait } = await host(t, "omp");

    await send(session(), chat());
    wait(10 * minute);
    assert.deepEqual(await send(session(), chat()), chat());
  });
});

void test("PI_CACHE_RETENTION decides in both harnesses", async (t) => {
  t.after(() => {
    delete process.env.PI_CACHE_RETENTION;
  });

  for (const [harness, exported, want] of [
    ["omp", "short", chat()],
    ["omp", "long", chatHour()],
    ["pi", "short", chat()],
    // Pi asks for the hour itself, before the extension sees the request.
    ["pi", "long", chat()],
  ] as const) {
    await t.test(`${harness} ${exported}`, async (t) => {
      process.env.PI_CACHE_RETENTION = exported;

      const { session, send, wait } = await host(t, harness);

      await send(session(), chat());
      wait(10 * minute);
      assert.deepEqual(await send(session(), chat()), want);
    });
  }
});
