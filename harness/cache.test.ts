// Claude's prompt cache through the Gateway: which lifetime a request asks for,
// before and after a pause, on both wires and in both harnesses.

import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { test, type TestContext } from "node:test";

import { createGateway } from "./gateway.ts";
import { register as registerOMP } from "./omp.ts";
import { register as registerPi } from "./pi.ts";
import { testProfile } from "./testkit.ts";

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

const minute = 60_000;
const systemPrompt = "You are a coding assistant. Work in the person's repository.";

/** One harness with the extension: `send` is one provider request, answered with its final payload. */
function host(t: TestContext, harness: "omp" | "pi", settings: Record<string, unknown> = { "providers.cacheRetention": "auto" }) {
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

  extension(pi as unknown as Parameters<typeof registerOMP>[0], createGateway(testProfile({ harness })));

  const session = (id = "main", agent: Session["agent"] = { kind: "main", name: "main" }): Session => ({ id, branch: [], agent });
  const send = async (from: Session, payload: Payload, model: Payload = {}): Promise<Payload> => {
    const wire = "system" in payload ? "anthropic-messages" : "openai-completions";
    const ctx = {
      model: { provider: "hep-qa", id: "claude-opus-5.6", api: wire, ...model },
      agent: from.agent,
      getSystemPrompt: () => (harness === "omp" ? [systemPrompt] : systemPrompt),
      sessionManager: { getSessionId: () => from.id, getBranch: () => from.branch },
    };
    let current: unknown = payload;

    for (const handler of handlers) current = (await handler({ payload: current }, ctx)) ?? current;

    return current as Payload;
  };
  const answered = (to: Session, tokens = 20_000) => {
    to.branch.push({ type: "message", message: { role: "assistant", timestamp: Date.now(), usage: { input: 2, cacheRead: tokens } } });
  };
  const wait = (ms: number) => {
    t.mock.timers.tick(ms);
  };

  return { session, send, answered, wait };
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
    const { session, send, wait } = host(t, harness);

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
    const { session, send, answered, wait } = host(t, harness);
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

  void test(`${harness}: side requests count only when they read the conversation`, async (t) => {
    const { session, send, wait } = host(t, harness);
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

  void test(`${harness}: only Claude models on the Gateway's provider are asked for an hour`, async (t) => {
    const { session, send, wait } = host(t, harness);
    const main = session();

    await send(main, chat());
    wait(10 * minute);

    for (const model of [{ id: "gpt-5.5" }, { id: "hep/virtual/openai-coding" }, { provider: "anthropic" }]) {
      assert.deepEqual(await send(main, chat(), model), chat(), JSON.stringify(model));
    }

    assert.deepEqual(await send(main, chat(), { id: "hep/virtual/anthropic-coding" }), chatHour());
  });

  void test(`${harness}: a request with an empty retention, as Pi builds it, names no lifetime`, async (t) => {
    const { session, send, wait } = host(t, harness);
    const main = session();
    const empty = { ...chat(), prompt_cache_retention: undefined };

    await send(main, empty);
    wait(10 * minute);
    assert.deepEqual(await send(main, empty), chatHour());
  });

  void test(`${harness}: a lifetime the request already names stays`, async (t) => {
    const { session, send, wait } = host(t, harness);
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
  const { session, send, answered, wait } = host(t, "omp");
  const agent = session("agent", { kind: "sub", name: "task" });

  await send(agent, chat());
  answered(agent, 99_000);
  wait(10 * minute);
  assert.deepEqual(await send(agent, chat()), chat());
  answered(agent, 100_000);
  wait(10 * minute);
  assert.deepEqual(await send(agent, chat()), chatHour());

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
      const { session, send, wait } = host(t, "omp", settings);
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

    const { session, send, wait } = host(t, "omp");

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

      const { session, send, wait } = host(t, harness);

      await send(session(), chat());
      wait(10 * minute);
      assert.deepEqual(await send(session(), chat()), want);
    });
  }
});
