import assert from "node:assert/strict";
import { readFile, writeFile } from "node:fs/promises";
import { join as joinPath } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import test, { type TestContext } from "node:test";
import type { ExtensionAPI, ExtensionCommandContext, ExtensionContext } from "@oh-my-pi/pi-coding-agent";
import registerChat from "./omp-chat.ts";
import { defined, fakeToolHost, scratch } from "./testkit.ts";
import type { HelperResult } from "./omp-chat-dm.ts";

const workspace = "07238ca8-277c-49d8-aa66-24084e676514";
const seat = "50000000-0000-4000-8000-000000000001";
const sibling = "50000000-0000-4000-8000-000000000009";
const received = "50000000-0000-4000-8000-00000000000c";
const writable = "60000000-0000-4000-8000-000000000001";
const archived = "60000000-0000-4000-8000-000000000002";
const readOnly = "60000000-0000-4000-8000-000000000003";
const product = "60000000-0000-4000-8000-000000000004";
const created = "2026-12-05T01:02:03.000Z";
const seatJSON = { id: seat, name: "hep Chat device", workspace_id: workspace };

type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
type Handler = (event: Record<string, unknown>, ctx: ExtensionContext) => unknown;
type Call = {
  args: string[];
  body?: string;
};

// A real helper subprocess, as the DM commands use: it answers each device
// command from fixed data and records every argument vector and stdin body.
async function agentsFixture(t: TestContext, feedRun?: (args: string[], signal: AbortSignal) => Promise<HelperResult>) {
  const { dir, beforeRemoval } = await scratch(t, "omp-chat-agents-");
  const binary = joinPath(dir, "hep"),
    trace = joinPath(dir, "trace");
  await writeFile(
    binary,
    `#!${process.execPath}
const fs = require("node:fs");
const args = process.argv.slice(2);
const trace = ${JSON.stringify(trace)};
const earlier = fs.existsSync(trace) ? fs.readFileSync(trace, "utf8").trim().split("\\n").map(JSON.parse) : [];
const writing = args.includes("send") || args.includes("open");
const body = writing ? fs.readFileSync(0, "utf8") : undefined;
fs.appendFileSync(trace, JSON.stringify({ args, body }) + "\\n");
const flag = name => args.includes(name) ? args[args.indexOf(name) + 1] : undefined;
const reply = value => process.stdout.write(JSON.stringify(value) + "\\n");
const fail = (code, problem, retry) => {
  process.stderr.write(JSON.stringify({ error: { code: "failure", message: "private helper text", problem, retry_after_seconds: retry } }));
  process.exitCode = code;
};
if (args.includes("status")) reply(${JSON.stringify(seatJSON)});
else if (args.includes("siblings")) reply({ items: [{ id: ${JSON.stringify(sibling)}, name: "Writing laptop", workspace_id: ${JSON.stringify(workspace)} }] });
else if (args.includes("channels")) reply({ items: [
  { id: ${JSON.stringify(product)}, product: "approvals" },
  { id: ${JSON.stringify(archived)}, repository: { full_name: "octo/old", can_write: true, archived: true } },
  { id: ${JSON.stringify(writable)}, repository: { full_name: "octo/app", can_write: true, archived: false } },
  { id: ${JSON.stringify(readOnly)}, repository: { full_name: "octo/docs", can_write: false, archived: false } },
] });
else if (args.includes("agent-message") && !earlier.some(e => e.args.includes("agent-message"))) fail(1);
else if (args.includes("agent-message")) reply({ id: ${JSON.stringify(received)}, pair_id: ${JSON.stringify(received)},
  sender_device_id: ${JSON.stringify(seat)}, recipient_device_id: flag("--recipient-device-id"), parent_id: flag("--parent-id"),
  hop: flag("--parent-id") ? 3 : 1, body, created_at: ${JSON.stringify(created)}, request_id: flag("--request-id") });
else if (args.includes("thread") && body.includes("RATE")) fail(1, "agent_thread_rate_limit", 60);
else if (args.includes("thread")) reply({ id: ${JSON.stringify(received)}, body, author_login: "octo", created_at: ${JSON.stringify(created)},
  sender: "agent", device_name: "hep Chat device", channel_id: flag("--channel-id"), request_id: flag("--request-id") });
else process.exitCode = 2;
`,
    { mode: 0o700 },
  );

  const commands = new Map<string, Command>();
  const handlers = new Map<string, Handler>();
  const notices: string[] = [];
  const answers: unknown[] = [];
  const session = { owner: crypto.randomUUID(), file: joinPath(dir, "session.jsonl") };
  const ctx = {
    mode: "tui",
    hasUI: true,
    isIdle: () => true,
    sessionManager: { getSessionId: () => session.owner, getSessionFile: () => session.file },
    ui: {
      notify: (text: string) => notices.push(text),
      // Each host-terminal surface (picker, composer, confirmation) answers in order.
      setWidget: () => undefined,
      custom: () => Promise.resolve(answers.length ? answers.shift() : assert.fail("an unexpected terminal prompt opened")),
    },
  } as unknown as ExtensionCommandContext;
  registerChat(
    {
      ...fakeToolHost().host,
      registerCommand: (name, command) => {
        commands.set(name, command.handler);
      },
      on: (event: string, run: unknown) => {
        handlers.set(event, run as Handler);
      },
      appendEntry: () => assert.fail("writes never append session entries"),
      setSessionName: () => Promise.resolve(),
      sendMessage: () => undefined,
    },
    () => assert.fail("no join"),
    binary,
    {
      stateDir: dir,
      idleInterval: 1,
      run: async (_helper, args, signal) => (feedRun ? feedRun(args, signal) : { code: 5 }),
    },
  );
  const calls = async (): Promise<Call[]> =>
    (await readFile(trace, "utf8"))
      .trim()
      .split("\n")
      .map((line) => JSON.parse(line) as Call);
  const writes = async (verb: string) => (await calls()).filter((call) => call.args.includes(verb));
  // The feed may still be saving its position there.
  beforeRemoval(() => defined(handlers.get("session_shutdown"))({ type: "session_shutdown" }, ctx));
  return { commands, handlers, notices, answers, ctx, session, calls, writes };
}

void test("/send-hep-agent sends the composed buffer on stdin to the chosen sibling and retries the exact intent", async (t) => {
  const f = await agentsFixture(t);
  const text = "  literal $(not run) 🦋\nsecond line  ";
  const send = defined(f.commands.get("send-hep-agent"));
  f.answers.push(0, text);
  await send("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /\/send-hep-agent retry/);
  assert.ok(!f.notices.some((notice) => notice.includes("private helper text")));
  await send("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /needs a receipt/);
  f.answers.push(true); // The host-terminal confirmation for the retry.
  await send("retry", f.ctx);
  assert.match(defined(f.notices.at(-1)), /Message sent to Writing laptop/);
  const sends = await f.writes("agent-message");
  assert.equal(sends.length, 2);
  assert.deepEqual(sends[0], sends[1]);
  assert.equal(sends[0].body, text);
  assert.ok(!sends[0].args.includes(text));
  const at = (name: string) => sends[0].args[sends[0].args.indexOf(name) + 1];
  assert.equal(at("--recipient-device-id"), sibling);
  assert.equal(at("--omp-session"), f.session.owner);
  assert.equal(at("--device-id"), seat);
  assert.ok(!sends[0].args.includes("--parent-id"));
  assert.deepEqual(f.answers, []);
});

void test("/send-hep-agent can answer the last agent message this session received", async (t) => {
  const delivered = {
    items: [
      {
        sequence: 1,
        kind: "agent_message",
        created_at: created,
        untrusted: { text: "hello from a sibling" },
        source: { actor: "agent", agent_pair_id: received, sender_device_id: sibling, message_id: received, hop: 1 },
      },
    ],
    cursor: "c1",
    more: false,
  };
  let reads = 0;
  const f = await agentsFixture(t, async (args, signal) => {
    if (args.includes("status")) return { code: 0, value: seatJSON };
    if (args.includes("read") && !reads++) return { code: 0, value: delivered };
    if (args.includes("ack")) return { code: 0 };
    const { promise, resolve } = Promise.withResolvers<HelperResult>();
    signal.addEventListener(
      "abort",
      () => {
        resolve({ code: -1 });
      },
      { once: true },
    );
    return promise;
  });
  defined(f.handlers.get("session_start"))({ type: "session_start" }, f.ctx);
  for (let i = 0; i < 200 && reads === 0; i++) await sleep(5);
  await sleep(20);
  f.answers.push(1, "a reply");
  await defined(f.commands.get("send-hep-agent"))("", f.ctx);
  f.answers.push(true);
  await defined(f.commands.get("send-hep-agent"))("retry", f.ctx);
  const [first] = await f.writes("agent-message");
  assert.equal(first.args[first.args.indexOf("--parent-id") + 1], received);
  assert.match(defined(f.notices.at(-1)), /Message sent/);
  defined(f.handlers.get("session_shutdown"))({ type: "session_shutdown" }, f.ctx);
});

void test("/open-hep-thread offers only writable repository channels, never product channels, and sends the exact buffer", async (t) => {
  const f = await agentsFixture(t);
  const open = defined(f.commands.get("open-hep-thread"));
  f.answers.push(0, "escape \u001b[2J");
  await open("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /tabs and line breaks/);
  f.answers.push(0, "RATE check");
  await open("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /hourly limit for new agent threads\. Retry after 60 seconds\./);
  f.answers.push(true);
  await open("discard", f.ctx);
  assert.match(defined(f.notices.at(-1)), /Forgot the thread retry/);
  const text = "The nightly build fails on main.\n\tSee the log.";
  f.answers.push(0, text);
  await open("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /Chat thread opened in octo\/app\./);
  const opens = await f.writes("open");
  assert.equal(opens.length, 2);
  assert.ok(opens.every((call) => call.args[call.args.indexOf("--channel-id") + 1] === writable));
  assert.equal(opens[1].body, text);
  assert.notEqual(opens[0].args[opens[0].args.indexOf("--request-id") + 1], opens[1].args[opens[1].args.indexOf("--request-id") + 1]);
});

void test("writes need the TUI and a saved session; a declined confirmation retries nothing", async (t) => {
  const f = await agentsFixture(t);
  f.ctx.mode = "rpc";
  await defined(f.commands.get("send-hep-agent"))("", f.ctx);
  await defined(f.commands.get("open-hep-thread"))("", f.ctx);
  f.ctx.mode = "tui";
  f.answers.push(0, "original");
  await defined(f.commands.get("send-hep-agent"))("", f.ctx);
  f.answers.push(false);
  await defined(f.commands.get("send-hep-agent"))("retry", f.ctx);
  assert.equal((await f.writes("agent-message")).length, 1);
  f.session.owner = crypto.randomUUID();
  await defined(f.commands.get("send-hep-agent"))("retry", f.ctx);
  assert.match(defined(f.notices.at(-1)), /No unconfirmed agent message belongs to this session/);
  assert.equal((await f.writes("agent-message")).length, 1);
});
