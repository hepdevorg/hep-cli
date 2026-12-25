// Which agent a request serves, as the omp extension tells hepos: the class,
// IDs that stay an agent's own, and nothing a person or a model wrote.

import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { test } from "node:test";

import type { ProviderConfig } from "@oh-my-pi/pi-coding-agent";

import { createGateway } from "./gateway.ts";
import { install } from "./omp.ts";
import { defined, testProfile } from "./testkit.ts";

type Sent = { wire: string; model: unknown; context: unknown; options: Record<string, unknown> };
type Send = (model: unknown, context: unknown, options: unknown) => void;
type Handler = (event: unknown, ctx: unknown) => unknown;

// omp serves its adapters from inside its binary. These two report what they
// were asked to send; without them, as in an omp that moved them, nothing changes.
let adaptersMoved = false;
const sent: Sent[] = [];

Object.assign(globalThis, { hepSent: sent });

registerHooks({
  resolve: (specifier, context, next) => {
    if (specifier !== "@oh-my-pi/pi-ai/providers/register-builtins") return next(specifier, context);
    if (adaptersMoved) throw new Error(`Cannot find package '${specifier}'`);

    const adapter = (name: string, wire: string) =>
      `export const ${name} = (model, context, options) => { hepSent.push({ wire: "${wire}", model, context, options }); };`;

    return {
      url: `data:text/javascript,${encodeURIComponent(adapter("streamAnthropic", "messages") + adapter("streamOpenAICompletions", "chat"))}`,
      shortCircuit: true,
    };
  },
});

const systemPrompt = "You are a coding agent.";

/** One omp process: every session loads the extension, and the last one's hook serves them all. */
function process() {
  let stream: ProviderConfig["stream"];

  const open = async (id: string, agent: { kind: "main" | "sub"; id: string; name: string; parentId?: string }) => {
    const handlers = new Map<string, Handler>();
    const session = { id, branch: [] as unknown[] };
    const ctx = {
      agent,
      getSystemPrompt: () => [systemPrompt],
      sessionManager: { getSessionId: () => session.id, getBranch: () => session.branch },
    };
    const pi = {
      registerProvider: (_name: string, config: ProviderConfig) => {
        ({ stream } = config);
      },
      on: (event: string, handler: Handler) => {
        const earlier = handlers.get(event);
        handlers.set(event, (e, c) => (earlier?.(e, c), handler(e, c)));
      },
      setModel: () => Promise.resolve(true),
      pi: { VERSION: "19.8.14", settings: {} },
    };

    await install(pi as unknown as Parameters<typeof install>[0], createGateway(testProfile()));

    // The session list is asked for at a session's start; these handlers must not need a sign-in.
    const emit = (event: string) =>
      handlers.get(event)?.({}, { ...ctx, modelRegistry: { authStorage: { credentials: { hasOAuth: () => false } } } });

    emit("session_start");

    return {
      session,
      emit,
      answered: (stopReason = "stop") => session.branch.push({ type: "message", message: { role: "assistant", stopReason } }),
    };
  };
  const send = (options: Record<string, unknown>, api = "anthropic-messages", prompt = systemPrompt) => {
    sent.length = 0;
    (defined(stream) as Send)({ api, isOAuth: true }, { systemPrompt: [prompt], messages: [] }, options);

    return sent[0];
  };
  const headers = (id: string, options: Record<string, unknown> = {}) => send({ sessionId: id, ...options }).options.headers;

  return { open, send, headers, registered: () => stream };
}

const main = { kind: "main", id: "Main", name: "main" } as const;

void test("each request says whether it serves the conversation, an agent or an agent's agent", async () => {
  const omp = process();
  const conversation = await omp.open("s1", main);
  const task = await omp.open("a1", { kind: "sub", id: "FixAcmeLogin", name: "task", parentId: "Main" });
  const scout = await omp.open("a2", { kind: "sub", id: "FixAcmeLogin.Look", name: "scout", parentId: "FixAcmeLogin" });
  const own = await omp.open("a3", { kind: "sub", id: "Other", name: "acme-helper", parentId: "Main" });

  for (const { emit } of [conversation, task, scout, own]) emit("turn_start");

  const session = { "X-Harness-Session-ID": "s1" };
  const start = { "X-Harness-Request-Class": "subagent", "X-Harness-Agent-Start": "true", ...session };

  assert.deepEqual(omp.headers("s1"), { "X-Harness-Request-Class": "main", ...session });
  assert.deepEqual(omp.headers("a1"), { ...start, "X-Harness-Agent-ID": "a1", "X-Harness-Agent-Type": "task" });
  assert.deepEqual(omp.headers("a2"), {
    ...start,
    "X-Harness-Agent-ID": "a2",
    "X-Harness-Agent-Type": "scout",
    "X-Harness-Parent-Agent-ID": "a1",
  });
  assert.deepEqual(omp.headers("a3"), { ...start, "X-Harness-Agent-ID": "a3", "X-Harness-Agent-Type": "custom" });
});

void test("an agent starts once: not after an answer, a summary or a restart, but still after a failure", async () => {
  const omp = process();
  const agent = { kind: "sub", id: "A", name: "task", parentId: "Main" } as const;

  await omp.open("s1", main);

  const starts = (id: string) => "X-Harness-Agent-Start" in (omp.headers(id) as object);
  const task = await omp.open("a1", agent);

  task.emit("turn_start");
  assert.equal(starts("a1"), true);
  task.answered("error");
  assert.equal(starts("a1"), true, "the first request failed");
  task.answered();
  assert.equal(starts("a1"), false);
  task.session.branch.splice(0, Infinity, { type: "compaction" });
  assert.equal(starts("a1"), false, "only a summary is left");

  const later = process();

  await later.open("s1", main);

  const revived = await later.open("a1", agent);

  revived.answered();
  revived.emit("turn_start");
  assert.deepEqual(later.headers("a1"), {
    "X-Harness-Request-Class": "subagent",
    "X-Harness-Session-ID": "s1",
    "X-Harness-Agent-ID": "a1",
    "X-Harness-Agent-Type": "task",
  });
});

void test("side jobs and compaction are no turns, also with an ID of their own", async () => {
  const omp = process();
  const { emit } = await omp.open("s1", main);
  const kind = (...args: Parameters<typeof omp.send>) =>
    (omp.send(...args).options.headers as Record<string, string>)["X-Harness-Request-Class"];

  assert.equal(kind({ sessionId: "s1" }), "auxiliary", "between turns");
  emit("turn_start");
  assert.equal(kind({ sessionId: "s1" }, "anthropic-messages", "Write a title."), "auxiliary");
  assert.equal(kind({ sessionId: "s1:side:1", parentSessionId: "s1" }), "auxiliary");
  emit("session_before_compact");
  assert.equal(kind({ sessionId: "s1:side:2", parentSessionId: "s1" }), "compaction");
  emit("session_compact");
  assert.equal(kind({ sessionId: "s1" }), "main");
  emit("session_before_compact");
  emit("turn_start");
  assert.equal(kind({ sessionId: "s1" }), "main", "a cancelled compaction ends with the next turn");
  assert.equal(kind({ sessionId: "another process" }), undefined);
});

void test("a new conversation in the same omp takes its agents with it", async () => {
  const omp = process();
  const conversation = await omp.open("s1", main);

  conversation.session.id = "s2";
  conversation.emit("session_switch");

  const { emit } = await omp.open("a1", { kind: "sub", id: "A", name: "task", parentId: "Main" });

  emit("turn_start");
  assert.equal((omp.headers("a1") as Record<string, string>)["X-Harness-Session-ID"], "s2");
  assert.deepEqual(omp.headers("s1"), {}, "the earlier one is gone");
});

void test("the request itself stays omp's: adapter, model, context, options and the caller's headers", async () => {
  const omp = process();
  const { emit } = await omp.open("s1", main);

  emit("turn_start");

  const options = { sessionId: "s1", apiKey: "key", waitForTerminalDrain: true, headers: { "X-Mine": "1" } };

  for (const [api, wire] of [
    ["anthropic-messages", "messages"],
    ["openai-completions", "chat"],
  ]) {
    const request = omp.send(options, api);
    const named = { "X-Mine": "1", "X-Harness-Request-Class": "main", "X-Harness-Session-ID": "s1" };

    assert.equal(request.wire, wire);
    assert.deepEqual(request.options, { ...options, isOAuth: true, headers: named });
    assert.deepEqual(request.context, { systemPrompt: [systemPrompt], messages: [] });
  }

  assert.equal(omp.send({ ...options, isOAuth: false }).options.isOAuth, false);
});

void test("an omp that moved its adapters sends requests itself, without the headers", async (t) => {
  adaptersMoved = true;
  t.after(() => {
    adaptersMoved = false;
  });

  const omp = process();

  await omp.open("s1", main);
  assert.equal(omp.registered(), undefined);
});
