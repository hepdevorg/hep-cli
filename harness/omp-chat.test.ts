import assert from "node:assert/strict";
import test from "node:test";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import registerChat from "./omp-chat.ts";

const target = ["07238ca8-277c-49d8-aa66-24084e676514", "f1afda14-aab1-4e26-b512-371a3dace3f7", "39f8b781-281e-4c87-9960-f1ad730874ab"];
const device = "50000000-0000-4000-8000-000000000001";
const helper = "/trusted/bin/hep";

function deviceQuery(args: string[], seat = device) {
  const action = args[6];
  if (action === "status") return { code: 0, killed: false, stderr: "",
    stdout: JSON.stringify({ workspace_id: target[0], id: seat, name: "Sandbox laptop" }) };
  if (action === "channels") return { code: 0, killed: false, stderr: "",
    stdout: JSON.stringify(args.includes("--cursor")
      ? { items: [{ id: target[1], repository: { full_name: "example/sandbox" } }] }
      : { items: [], next_cursor: "next-page" }) };
}

function deviceMutation(args: string[], code: number) {
  return { code, killed: false, stderr: "", stdout: JSON.stringify({
    workspace_id: args[4], channel_id: args[7], thread_id: args[8], attachment_id: args.at(-1),
  }) };
}

test("an ambiguous attach retries the same ID without transferring it to a different local session", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const refusedRoot = crypto.randomUUID();
  const calls: string[][] = [];
  let owner = "local-original", approved = false;
  let seat = device;
  let confirmations = 0;
  const ctx = {
    hasUI: true,
    sessionManager: { getSessionId: () => owner },
    ui: { notify: () => {}, confirm: async (_title: string, description: string) => {
      assert.ok(description.includes("example/sandbox") && description.includes(`Sandbox laptop (${device})`));
      confirmations++;
      return approved;
    } },
  } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async (binary, args) => {
      assert.equal(binary, helper);
      const query = deviceQuery(args, seat);
      if (query) return query;
      calls.push(args);
      return deviceMutation(args, args.includes(refusedRoot) ? 3 : calls.length === 1 ? 1 : 0);
    },
  }, undefined, undefined, helper);
  const attach = commands.get("attach-hep-chat")!;
  const detach = commands.get("detach-hep-chat")!;
  await attach("looks-like-a-path", ctx);
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 0);
  approved = true;
  await attach(target.join(" "), ctx);
  assert.deepEqual(calls[0].slice(0, -1), ["chat", "--env", "qa", "--workspace", target[0], "device", "attach", target[1], target[2], "--device-id", device, "--json", "--attachment"]);
  assert.ok(!calls[0].includes(owner));
  owner = "different-live-session";
  await detach("", ctx);
  assert.equal(calls.length, 1);
  owner = "local-original";
  seat = crypto.randomUUID();
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 1);
  assert.equal(confirmations, 2);
  seat = device;
  await attach(target.join(" "), ctx);
  assert.deepEqual(calls[1], calls[0]);
  await detach("", ctx);
  assert.deepEqual(calls[2], [...calls[0].slice(0, 6), "detach", ...calls[0].slice(7, 9), ...calls[0].slice(11)]);
  await attach([...target.slice(0, 2), refusedRoot].join(" "), ctx);
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 5);
});

test("progress shares only the reviewed editor text and safely retries an ambiguous response", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const sent: Array<{ args: string[]; body: string }> = [];
  const note = "  Checked validation on the sandbox repository.\n\n";
  let approve = true, localSession = "session-that-must-not-leave-omp";
  let detachExit = 0;
  const ui = { notify: () => {}, confirm: async () => approve, editor: async () => note };
  const ctx = { hasUI: true, ui, sessionManager: { getSessionId: () => localSession } } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async (binary, args) => {
      assert.equal(binary, helper);
      return deviceQuery(args) ?? deviceMutation(args, args[6] === "detach" ? detachExit : 0);
    },
  }, async (binary, args, body) => {
    assert.equal(binary, helper);
    sent.push({ args, body });
    return [1, 0, 1, 4, 0][sent.length - 1];
  }, undefined, helper);
  const progress = commands.get("share-hep-chat-progress")!;
  await progress("", ctx);
  await commands.get("attach-hep-chat")!(target.join(" "), ctx);
  await progress("local-only-input", ctx);
  approve = false;
  await progress("", ctx);
  assert.equal(sent.length, 0);
  approve = true;
  await progress("", ctx);
  assert.equal(sent[0].body, note);
  assert.ok(!sent[0].args.includes(note) && !sent[0].args.includes(localSession));
  localSession = "unrelated-session";
  await progress("", ctx);
  assert.equal(sent.length, 1);
  localSession = "session-that-must-not-leave-omp";
  await progress("", ctx);
  assert.deepEqual(sent[1], sent[0]);
  await progress("", ctx);
  assert.notEqual(sent[2].args.at(-1), sent[1].args.at(-1));
  await progress("discard", ctx);
  await progress("", ctx);
  assert.notEqual(sent[3].args.at(-1), sent[2].args.at(-1));
  await progress("", ctx);
  assert.notEqual(sent[4].args.at(-1), sent[3].args.at(-1));
  detachExit = 1;
  const detach = commands.get("detach-hep-chat")!;
  await detach("", ctx);
  await progress("", ctx);
  await commands.get("attach-hep-chat")!(target.join(" "), ctx);
  await progress("", ctx);
  assert.equal(sent.length, 5);
  detachExit = 0;
  await detach("", ctx);
  await progress("", ctx);
  assert.equal(sent.length, 5);
});

test("join requires explicit approval, never sends a prompt, and clears the approval widget", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const calls: string[][] = [];
  const widgets: Array<string[] | undefined> = [];
  let approved = false;
  const ctx = {
    hasUI: true,
    ui: {
      confirm: async () => approved,
      setWidget: (_key: string, lines: string[] | undefined) => widgets.push(lines),
      notify: () => {},
    },
  } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => { throw Error("join must use the interactive device-code stream"); },
  }, undefined, async (binary, args, showApproval) => {
    assert.equal(binary, helper);
    calls.push(args);
    showApproval("https://id.qa.hep.dev/approve", "EXAMPLE");
    return true;
  }, helper);
  const join = commands.get("join-hep-chat")!;
  await join(`${target[0]} /private/path`, ctx);
  await join(`${target[0]} Sandbox laptop`, ctx);
  assert.equal(calls.length, 0);
  approved = true;
  await join(`${target[0]} Sandbox laptop`, ctx);
  assert.deepEqual(calls, [["chat", "--env", "qa", "--workspace", target[0], "device", "join", "--name", "Sandbox laptop", "--device-code-json"]]);
  assert.deepEqual(widgets.slice(-2), [["Approve the Chat device in Accounts", "https://id.qa.hep.dev/approve", "Code: EXAMPLE"], undefined]);
});

test("a missing or relative helper cannot run Chat commands through PATH", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  for (const path of ["", "./hep"]) {
    const commands = new Map<string, Command>();
    const notices: string[] = [];
    const ctx = {
      hasUI: true,
      sessionManager: { getSessionId: () => "local" },
      ui: { notify: (message: string) => notices.push(message), confirm: async () => assert.fail("must not prompt") },
    } as unknown as ExtensionCommandContext;
    registerChat({
      registerCommand: (name, command) => { commands.set(name, command.handler); },
      exec: async () => assert.fail("must not execute"),
    }, undefined, async () => assert.fail("must not enroll"), path);
    await commands.get("attach-hep-chat")!(target.join(" "), ctx);
    await commands.get("join-hep-chat")!(`${target[0]} Sandbox laptop`, ctx);
    assert.equal(notices.length, 2);
    for (const notice of notices) assert.match(notice, /HEP_CHAT_HELPER.*chat device helper-path/);
  }
});
