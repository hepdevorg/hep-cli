// Which agent a request serves, as the omp extension tells the Gateway: only
// where it asks, only what is certain, and nothing a person or a model wrote.

import assert from "node:assert/strict";
import { join } from "node:path";
import { test, type TestContext } from "node:test";

import { createGateway } from "./gateway.ts";
import { register } from "./omp.ts";
import { jwt, scratch, testProfile } from "./testkit.ts";

type Payload = Record<string, unknown>;
type Handler = (event: unknown, ctx: unknown) => unknown;
type Agent = { kind: "main" | "sub"; id: string; name: string };

const conversation = "01a2af9f-9494-7166-a499-42464ae931ab";
const agentId = "01a2af9f-99e4-727c-97f9-82202317f2b6";
const folder = `/home/person/.omp/agent/sessions/--project--/2026-12-25T23-53-20-788Z_${conversation}`;
const systemPrompt = "You are a coding agent.";
const main: Agent = { kind: "main", id: "Main", name: "main" };
const task: Agent = { kind: "sub", id: "FixAcmeLogin", name: "task" };

/** One omp session, whose requests go out through the extension. */
async function session(t: TestContext, agent: Agent, file: string | undefined, id = agent.kind === "main" ? conversation : agentId) {
  const { dir } = await scratch(t, "omp-agents-");
  const listing = { status: 200, data: [{ id: "coding", harness_context: true }, { id: "plain" }] as unknown[] };
  const gateway = createGateway(testProfile({ status_file: join(dir, "status.json") }), {
    fetch: () => Promise.resolve(Response.json({ data: listing.data }, { status: listing.status })),
  });
  const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
  const relist = () => gateway.models(access, undefined, "omp");

  await gateway.signedIn(access);
  await relist();

  const handlers: [string, Handler][] = [];
  const branch: unknown[] = [];
  const ctx = {
    agent,
    model: { provider: "hep-qa", id: "coding", api: "anthropic-messages" },
    getSystemPrompt: () => [systemPrompt],
    sessionManager: { getSessionId: () => id, getSessionFile: () => file, getBranch: () => branch },
  };

  register(
    {
      registerProvider: () => undefined,
      on: (event: string, handler: Handler) => handlers.push([event, handler]),
      setModel: () => Promise.resolve(true),
      pi: { VERSION: "19.8.14", settings: {} },
    } as unknown as Parameters<typeof register>[0],
    gateway,
  );

  const emit = async (event: string, value: unknown = {}, model: Payload = {}) => {
    let result: unknown;

    for (const [name, handler] of handlers) {
      if (name === event) result = (await handler(value, { ...ctx, model: { ...ctx.model, ...model } })) ?? result;
    }

    return result;
  };
  /** What the extension adds to a request; undefined when it leaves it as it is. */
  const said = async (prompt = systemPrompt, model: Payload = {}) => {
    const payload = { model: "coding", system: [{ type: "text", text: prompt }], messages: [] };
    const sent = (await emit("before_provider_request", { payload }, model)) as Payload | undefined;
    if (sent === undefined) return undefined;

    const { harness_context: context, ...rest } = sent;
    assert.deepEqual(rest, payload);

    return context;
  };

  return {
    said,
    emit,
    events: handlers.map(([event]) => event),
    branch,
    listing,
    relist,
    answered: (stopReason = "stop") => branch.push({ type: "message", message: { role: "assistant", stopReason } }),
  };
}

const started = { request_class: "subagent", session_id: conversation, agent_id: agentId, agent_type: "task", agent_start: true };

const talk = { request_class: "main", session_id: conversation, agent_start: true };

void test("a request says whether it serves the conversation, an agent or an agent's agent", async (t) => {
  assert.deepEqual(await (await session(t, main, `${folder}.jsonl`)).said(), talk);
  assert.deepEqual(await (await session(t, task, `${folder}/FixAcmeLogin.jsonl`)).said(), started);
  assert.deepEqual(
    await (await session(t, { ...task, name: "scout" }, `/data_${agentId}${folder}/FixAcmeLogin/FixAcmeLogin.Look.jsonl`)).said(),
    { ...started, agent_type: "custom" },
    "an agent's agent belongs to the same conversation; its name does not prove that it is omp's read-only scout",
  );
  assert.deepEqual(
    await (await session(t, { ...task, name: "acme-helper" }, `${folder}/Helper.jsonl`)).said(),
    { ...started, agent_type: "custom" },
    "a person's own agent name stays with them",
  );
});

void test("an agent whose conversation is unknown is not named", async (t) => {
  assert.equal(await (await session(t, task, undefined)).said(), undefined);
  assert.equal(await (await session(t, task, "/home/person/sessions/other/FixAcmeLogin.jsonl")).said(), undefined);
});

void test("an agent starts once: not after an answer or a summary, but still after a failure", async (t) => {
  const { agent_start: _, ...running } = started;
  const { said, answered, branch } = await session(t, task, `${folder}/FixAcmeLogin.jsonl`);

  answered("error");
  assert.deepEqual(await said(), started, "its first request failed");
  answered();
  assert.deepEqual(await said(), running);
  branch.splice(0, Infinity, { type: "compaction" });
  assert.deepEqual(await said(), running, "only a summary is left");
});

void test("a conversation starts once too: a model chosen for its first message must not be chosen again", async (t) => {
  const { agent_start: _, ...running } = talk;
  const { said, answered, branch } = await session(t, main, `${folder}.jsonl`);

  answered();
  assert.deepEqual(await said(), running);
  branch.splice(0, Infinity, { type: "compaction" });
  assert.deepEqual(await said(), running, "only a summary is left");
});

void test("what is no turn is not named: an advisor looks like any side job", async (t) => {
  const conversation = await session(t, main, `${folder}.jsonl`);
  const agent = await session(t, task, `${folder}/FixAcmeLogin.jsonl`);

  assert.equal(await conversation.said("You advise the agent."), undefined);
  assert.equal(await agent.said("Write a title."), undefined);
});

void test("omp keeps compacting in the background, which any handler for it would stop", async (t) => {
  const { events } = await session(t, main, `${folder}.jsonl`);

  assert.deepEqual(
    events.filter((event) => event.includes("compact")),
    [],
  );
});

void test("only a model that asks for it is told, also while the list cannot be read", async (t) => {
  const { said, listing, relist } = await session(t, main, `${folder}.jsonl`);

  assert.equal(await said(systemPrompt, { id: "plain" }), undefined);
  assert.equal(await said(systemPrompt, { provider: "anthropic" }), undefined);

  listing.status = 503;
  await assert.rejects(relist());
  assert.notEqual(await said(), undefined);

  listing.status = 200;
  listing.data = [{ id: "coding" }];
  await relist();
  assert.equal(await said(), undefined, "a Gateway that no longer asks");
});
