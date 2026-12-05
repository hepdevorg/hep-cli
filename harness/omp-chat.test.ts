import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join as joinPath } from "node:path";
import test from "node:test";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import registerChat from "./omp-chat.ts";

const target = ["07238ca8-277c-49d8-aa66-24084e676514", "f1afda14-aab1-4e26-b512-371a3dace3f7", "39f8b781-281e-4c87-9960-f1ad730874ab"];
const device = "50000000-0000-4000-8000-000000000001";
const helper = "/trusted/bin/hep";
const savedSession = {
  getSessionName: () => "Existing name",
  getSessionFile: () => import.meta.filename,
  ensureOnDisk: async () => {},
};
const persistence = {
  appendEntry: () => {},
  setSessionName: async () => assert.fail("must not rename a named session"),
};

function deviceQuery(args: string[], seat = device) {
  const action = args[8];
  if (action === "status") return { code: 0, killed: false, stderr: "",
    stdout: JSON.stringify({ workspace_id: target[0], id: seat, name: "Sandbox laptop" }) };
  if (action === "channels") return { code: 0, killed: false, stderr: "",
    stdout: JSON.stringify(args.includes("--cursor")
      ? { items: [{ id: target[1], repository: { full_name: "example/sandbox" } }] }
      : { items: [], next_cursor: "next-page" }) };
}

function deviceMutation(args: string[], code: number) {
  return { code, killed: false, stderr: "", stdout: JSON.stringify({
    workspace_id: args[4], channel_id: args[9], thread_id: args[10], attachment_id: args.at(-1),
  }) };
}

test("an ambiguous attach retries the same ID without transferring it to a different local session", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const refusedRoot = crypto.randomUUID();
  const calls: string[][] = [];
  const original = crypto.randomUUID();
  let owner = original, approved = false;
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
    ...persistence,
    on: () => {},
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
  assert.deepEqual(calls[0].slice(0, -1), ["chat", "--env", "qa", "--workspace", target[0], "device", "--omp-session", original, "attach", target[1], target[2], "--device-id", device, "--json", "--attachment"]);
  owner = crypto.randomUUID();
  await detach("", ctx);
  assert.equal(calls.length, 1);
  owner = original;
  seat = crypto.randomUUID();
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 1);
  assert.equal(confirmations, 2);
  seat = device;
  await attach(target.join(" "), ctx);
  assert.deepEqual(calls[1], calls[0]);
  await detach("", ctx);
  assert.deepEqual(calls[2], [...calls[0].slice(0, 8), "detach", ...calls[0].slice(9, 11), ...calls[0].slice(13)]);
  await attach([...target.slice(0, 2), refusedRoot].join(" "), ctx);
  await attach(target.join(" "), ctx);
  assert.equal(calls.length, 5);
});

test("progress shares only the reviewed editor text and safely retries an ambiguous response", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const sent: Array<{ args: string[]; body: string }> = [];
  const note = "  Checked validation on the sandbox repository.\n\n";
  const original = crypto.randomUUID();
  let approve = true, localSession = original;
  let detachExit = 0;
  const ui = { notify: () => {}, confirm: async () => approve, editor: async () => note };
  const ctx = { hasUI: true, ui, sessionManager: { getSessionId: () => localSession } } as unknown as ExtensionCommandContext;
  registerChat({
    ...persistence,
    on: () => {},
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async (binary, args) => {
      assert.equal(binary, helper);
      return deviceQuery(args) ?? deviceMutation(args, args[8] === "detach" ? detachExit : 0);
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
  assert.ok(!sent[0].args.includes(note));
  localSession = crypto.randomUUID();
  await progress("", ctx);
  assert.equal(sent.length, 1);
  localSession = original;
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

test("join starts without a destination and reports the verified result only in its originating session", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const commands = new Map<string, Command>();
  const calls: string[][] = [];
  const original = crypto.randomUUID(), other = crypto.randomUUID();
  let owner = original;
  const pending = Promise.withResolvers<{ code: number; workspace: string }>();
  const result = Promise.withResolvers<void>();
  const widgets: Array<string[] | undefined> = [];
  const notices: string[] = [];
  const ctx = {
    hasUI: true, sessionManager: { ...savedSession, getSessionId: () => owner },
    ui: {
      confirm: async () => assert.fail("Accounts is the only confirmation"),
      setWidget: (_key: string, lines: string[] | undefined) => widgets.push(lines),
      notify: (message: string) => {
        notices.push(message);
        if (message.includes("is connected")) result.resolve();
      },
    },
  } as unknown as ExtensionCommandContext;
  registerChat({
    ...persistence,
    on: () => {},
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => assert.fail("join must not invoke a destination or a model"),
  }, undefined, async (binary, args, signal, showApproval) => {
    assert.equal(binary, helper);
    assert.equal(signal.aborted, false);
    calls.push(args);
    showApproval("https://id.qa.hep.dev/device?user_code=EXAMPLE", "EXAMPLE", true);
    return pending.promise;
  }, helper);
  const join = commands.get("join-hep-chat")!;
  await join(`${target[0]} /private/path`, ctx);
  assert.equal(calls.length, 0);
  await join("", ctx);
  owner = other;
  await join("", ctx);
  assert.deepEqual(calls, [["chat", "--env", "qa", "device", "join", "--omp-session", original, "--device-code-json", "--json"]]);
  assert.match(notices.at(-1)!, /initiating session/);
  assert.equal(widgets[0]?.includes("Confirm code: EXAMPLE"), true);
  assert.equal(widgets[0]?.some(line => line.startsWith("https:")), false);
  owner = original;
  pending.resolve({ code: 0, workspace: target[0] });
  await result.promise;
  assert.match(notices.at(-1)!, new RegExp(`connected to QA Chat workspace ${target[0]}`));
  assert.equal(widgets.at(-1), undefined);
});

test("cancel, switch, and branch clear the approval widget before a late join can report", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  type Transition = (event: { type: string; reason: string; entryId?: string }, ctx: ExtensionCommandContext) => void;
  const commands = new Map<string, Command>();
  const transitions = new Map<string, Transition>();
  let owner = crypto.randomUUID();
  const widgets: Array<string[] | undefined> = [];
  const notices: string[] = [];
  const ctx = {
    hasUI: true, sessionManager: { ...savedSession, getSessionId: () => owner },
    ui: {
      setWidget: (_key: string, lines: string[] | undefined) => widgets.push(lines),
      notify: (message: string) => notices.push(message),
    },
  } as unknown as ExtensionCommandContext;
  const attempts: Array<{ signal: AbortSignal; finish: () => void }> = [];
  registerChat({
    ...persistence,
    on: (event: string, handler: unknown) => { transitions.set(event, handler as Transition); },
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => assert.fail("must not execute"),
  }, undefined, (_binary, _args, signal, showApproval) => {
    const pending = Promise.withResolvers<{ code: number; workspace: string }>();
    showApproval("https://id.qa.hep.dev/device?user_code=EXAMPLE", "EXAMPLE", false);
    attempts.push({ signal, finish: () => {
      showApproval("https://id.qa.hep.dev/device?user_code=LATE", "LATE", true);
      pending.resolve({ code: 0, workspace: target[0] });
    } });
    return pending.promise;
  }, helper);
  const join = commands.get("join-hep-chat")!;
  await join("", ctx);
  assert.ok(widgets[0]?.includes("https://id.qa.hep.dev/device?user_code=EXAMPLE"));
  await join("", ctx);
  assert.match(notices.at(-1)!, /Stopped waiting/);
  assert.ok(attempts[0].signal.aborted);
  attempts[0].finish();
  await Promise.resolve();
  assert.equal(widgets.at(-1), undefined);
  for (const [type, reason, entryId] of [
    ["session_before_switch", "new"],
    ["session_before_branch", "branch", "entry"],
  ]) {
    await join("", ctx);
    const attempt = attempts.at(-1)!;
    assert.ok(widgets.at(-1)?.includes("https://id.qa.hep.dev/device?user_code=EXAMPLE"));
    transitions.get(type)!({ type, reason, entryId }, ctx);
    assert.ok(attempt.signal.aborted);
    assert.equal(widgets.at(-1), undefined);
    owner = crypto.randomUUID();
    attempt.finish();
    await Promise.resolve();
    assert.equal(widgets.at(-1), undefined);
  }
  assert.equal(notices.some(line => line.includes("connected")), false);
});

test("a missing or relative helper cannot run Chat commands through PATH", async () => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  for (const path of ["", "./hep"]) {
    const commands = new Map<string, Command>();
    const notices: string[] = [];
    const ctx = {
      hasUI: true,
      sessionManager: { getSessionId: () => target[0] },
      ui: { notify: (message: string) => notices.push(message), confirm: async () => assert.fail("must not prompt") },
    } as unknown as ExtensionCommandContext;
    registerChat({
      ...persistence,
      on: () => {},
      registerCommand: (name, command) => { commands.set(name, command.handler); },
      exec: async () => assert.fail("must not execute"),
    }, undefined, async () => assert.fail("must not enroll"), path);
    await commands.get("attach-hep-chat")!(target.join(" "), ctx);
    await commands.get("join-hep-chat")!("", ctx);
    assert.equal(notices.length, 2);
    for (const notice of notices) assert.match(notice, /HEP_CHAT_HELPER.*chat device helper-path/);
  }
});

test("the helper process exposes only a verified prefilled approval URL and seat receipt", { timeout: 2_000 }, async t => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-fixture-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const binary = joinPath(dir, "hep");
  const event = { event: "chat_device_code", user_code: "ABCD-EFGH" };
  const approval = "https://id.qa.hep.dev/device?user_code=ABCD-EFGH";
  await writeFile(binary, `#!/bin/sh
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: "https://foreign.example/device?user_code=ABCD-EFGH" })}' >&2
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: approval })}' >&2
printf '%s\\n' '${JSON.stringify({ id: device, name: "hep Chat device", workspace_id: target[0] })}'
`, { mode: 0o700 });
  const commands = new Map<string, Command>();
  const widgets: string[][] = [];
  const notice = Promise.withResolvers<string>();
  const owner = crypto.randomUUID();
  const ctx = {
    hasUI: true, sessionManager: { ...savedSession, getSessionId: () => owner },
    ui: {
      setWidget: (_key: string, lines?: string[]) => { if (lines) widgets.push(lines); },
      notify: (message: string) => notice.resolve(message),
    },
  };
  registerChat({
    ...persistence,
    on: () => {},
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => assert.fail("must not execute a second command"),
  }, undefined, undefined, binary);
  await commands.get("join-hep-chat")!("", ctx as unknown as ExtensionCommandContext);
  assert.match(await notice.promise, new RegExp(`connected to QA Chat workspace ${target[0]}`));
  assert.deepEqual(widgets.flat().filter(line => line.startsWith("https:")), [approval]);
});

test("join materializes an allocated session and refuses ephemeral or unwritable ones", async t => {
  type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-persist-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const file = joinPath(dir, "private-session.jsonl");
  const owner = crypto.randomUUID();
  const commands = new Map<string, Command>();
  const notices: string[] = [];
  const calls: string[][] = [];
  let allocated: string | undefined;
  let name: string | undefined;
  let canSave = false;
  const ctx = {
    hasUI: true,
    sessionManager: {
      getSessionId: () => owner,
      getSessionFile: () => allocated,
      getSessionName: () => name,
      async ensureOnDisk() {
        if (canSave) await writeFile(file, '{"type":"session"}\n');
      },
    },
    ui: { notify: (message: string) => notices.push(message), setWidget: () => {} },
  } as unknown as ExtensionCommandContext;
  registerChat({
    appendEntry: () => {},
    async setSessionName(value) { name = value; },
    on: () => {},
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    exec: async () => assert.fail("must not use a model to save"),
  }, undefined, async (_binary, args) => {
    calls.push(args);
    return { code: 0, workspace: target[0] };
  }, helper);
  const join = commands.get("join-hep-chat")!;
  await join("", ctx);
  assert.match(notices.at(-1)!, /session saving enabled/);
  allocated = file;
  await join("", ctx);
  assert.equal(name, "Chat session");
  assert.match(notices.at(-1)!, /Check the session directory/);
  assert.equal(calls.length, 0);
  canSave = true;
  await join("", ctx);
  assert.equal(calls.length, 1);
  assert.ok(calls[0].includes(owner));
  assert.ok(!calls[0].includes(file));
});
