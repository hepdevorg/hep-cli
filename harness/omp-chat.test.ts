import assert from "node:assert/strict";
import test from "node:test";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import registerChat from "./omp-chat.ts";

const target = ["07238ca8-277c-49d8-aa66-24084e676514", "f1afda14-aab1-4e26-b512-371a3dace3f7", "39f8b781-281e-4c87-9960-f1ad730874ab"];

test("an ambiguous attach retries the same ID without transferring it to a different local session", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const calls: string[][] = [];
  let owner = "local-original", approved = false;
  const ctx = {
    hasUI: true,
    sessionManager: { getSessionId: () => owner },
    ui: { notify: () => {}, confirm: async () => approved },
  } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async (binary, args) => {
      assert.equal(binary, "hep");
      calls.push(args);
      return { code: calls.length === 1 ? 1 : 0, killed: false, stdout: "", stderr: "" };
    },
  });
  const attach = commands.get("attach-hep-chat")!;
  const detach = commands.get("detach-hep-chat")!;
  await attach("looks-like-a-path", ctx);
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 0);
  approved = true;
  await attach(target.join(" "), ctx);
  assert.deepEqual(calls[0].slice(0, -1), ["chat", "--env", "qa", "--workspace", target[0], "device", "attach", target[1], target[2], "--attachment"]);
  assert.ok(!calls[0].includes(owner));
  owner = "different-live-session";
  await detach("", ctx);
  assert.equal(calls.length, 1);
  owner = "local-original";
  await attach(target.join(" "), ctx);
  assert.deepEqual(calls[1], calls[0]);
  await detach("", ctx);
  assert.deepEqual(calls[2], calls[0].map(value => value === "attach" ? "detach" : value));
});

test("progress shares only the reviewed editor text and safely retries an ambiguous response", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const sent: Array<{ args: string[]; body: string }> = [];
  const note = "Checked validation on the sandbox repository.";
  let approve = true, localSession = "session-that-must-not-leave-omp";
  const ui = { notify: () => {}, confirm: async () => approve, editor: async () => note };
  const ctx = { hasUI: true, ui, sessionManager: { getSessionId: () => localSession } } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => ({ code: 0, killed: false, stdout: "", stderr: "" }),
  }, async (args, body) => {
    sent.push({ args, body });
    return sent.length > 1;
  });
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
  }, undefined, async (args, showApproval) => {
    calls.push(args);
    showApproval("https://id.qa.hep.dev/approve", "EXAMPLE");
    return true;
  });
  const join = commands.get("join-hep-chat")!;
  await join(`${target[0]} /private/path`, ctx);
  await join(`${target[0]} Sandbox laptop`, ctx);
  assert.equal(calls.length, 0);
  approved = true;
  await join(`${target[0]} Sandbox laptop`, ctx);
  assert.deepEqual(calls, [["chat", "--env", "qa", "--workspace", target[0], "device", "join", "--name", "Sandbox laptop", "--device-code-json"]]);
  assert.deepEqual(widgets.slice(-2), [["Approve the Chat device in Accounts", "https://id.qa.hep.dev/approve", "Code: EXAMPLE"], undefined]);
});
