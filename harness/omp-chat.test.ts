import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join as joinPath } from "node:path";
import test from "node:test";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import registerChat from "./omp-chat.ts";

const workspace = "07238ca8-277c-49d8-aa66-24084e676514";
const seat = "50000000-0000-4000-8000-000000000001";
const helper = "/trusted/bin/hep";
const approval = "https://id.qa.hep.dev/device?user_code=ABCD-EFGH";
const success = { code: 0, workspace };

type Command = Parameters<ExtensionAPI["registerCommand"]>[1]["handler"];
type Transition = (event: { type: string; reason?: string; entryId?: string }, ctx: ExtensionCommandContext) => void;

function fixture(enroll: Parameters<typeof registerChat>[1], executable = helper) {
  const commands = new Map<string, Command>();
  const transitions = new Map<string, Transition>();
  const notices: string[] = [];
  const connected = Promise.withResolvers<void>();
  const widgets: Array<string[] | undefined> = [];
  const markers: Array<[string, unknown]> = [];
  const session = {
    owner: crypto.randomUUID(), name: undefined as string | undefined, file: import.meta.filename as string | undefined,
    save: async () => {},
  };
  const ctx = {
    hasUI: true,
    sessionManager: {
      getSessionId: () => session.owner,
      getSessionName: () => session.name,
      getSessionFile: () => session.file,
      ensureOnDisk: () => session.save(),
    },
    ui: {
      notify(message: string) {
        notices.push(message);
        if (message.includes("is connected")) connected.resolve();
      },
      setWidget: (_key: string, lines: string[] | undefined) => widgets.push(lines),
      confirm: async () => assert.fail("Accounts is the only confirmation"),
    },
  } as unknown as ExtensionCommandContext;
  registerChat({
    registerCommand: (name, command) => { commands.set(name, command.handler); },
    on: (event: string, run: unknown) => { transitions.set(event, run as Transition); },
    appendEntry: (type, data) => { markers.push([type, data]); },
    async setSessionName(name) { session.name = name; },
  }, enroll, executable);
  assert.deepEqual([...commands.keys()], ["join-hep-chat"]);
  return { join: commands.get("join-hep-chat")!, ctx, session, transitions, notices, widgets, connected, markers };
}

test("join accepts no destination and pins the initiating session through focus changes", async () => {
  const pending = Promise.withResolvers<typeof success>();
  const calls: string[][] = [];
  const f = fixture(async (binary, args, signal, showApproval) => {
    assert.equal(binary, helper);
    assert.equal(signal.aborted, false);
    calls.push(args);
    showApproval(approval, "ABCD-EFGH", true);
    return pending.promise;
  });
  const owner = f.session.owner;
  await f.join(`${workspace} /private/path`, f.ctx);
  assert.equal(calls.length, 0);
  await f.join("", f.ctx);
  f.session.owner = crypto.randomUUID();
  await f.join("", f.ctx);
  assert.deepEqual(calls, [["chat", "--env", "qa", "device", "join", "--omp-session", owner, "--device-code-json", "--json"]]);
  assert.match(f.notices.at(-1)!, /initiating session/);
  assert.ok(f.widgets[0]?.includes("Confirm code: ABCD-EFGH"));
  assert.ok(!f.widgets[0]?.includes(approval));
  f.session.owner = owner;
  pending.resolve(success);
  await f.connected.promise;
  assert.match(f.notices.at(-1)!, new RegExp(`connected to QA Chat workspace ${workspace}`));
  assert.equal(f.widgets.at(-1), undefined);
});

test("cancel, switch, branch and shutdown fence late results and clear the old widget", async () => {
  const attempts: Array<{ signal: AbortSignal; finish: () => void }> = [];
  const f = fixture((_binary, _args, signal, showApproval) => {
    const pending = Promise.withResolvers<typeof success>();
    showApproval(approval, "ABCD-EFGH", false);
    attempts.push({ signal, finish: () => {
      showApproval("https://id.qa.hep.dev/device?user_code=LATE", "LATE", true);
      pending.resolve(success);
    } });
    return pending.promise;
  });
  await f.join("", f.ctx);
  await f.join("", f.ctx);
  assert.match(f.notices.at(-1)!, /Stopped waiting/);
  assert.ok(attempts[0].signal.aborted);
  attempts[0].finish();
  await Promise.resolve();
  for (const [type, reason, entryId] of [
    ["session_before_switch", "new"], ["session_before_branch", "branch", "entry"], ["session_shutdown"],
  ]) {
    await f.join("", f.ctx);
    const attempt = attempts.at(-1)!;
    assert.ok(f.widgets.at(-1)?.includes(approval));
    f.transitions.get(type)!({ type, reason, entryId }, f.ctx);
    assert.ok(attempt.signal.aborted);
    assert.equal(f.widgets.at(-1), undefined);
    f.session.owner = crypto.randomUUID();
    attempt.finish();
    await Promise.resolve();
    assert.equal(f.widgets.at(-1), undefined);
  }
  assert.ok(!f.notices.some(line => line.includes("connected")));
});

test("missing and relative helpers never fall back to PATH", async () => {
  for (const path of ["", "./hep"]) {
    const f = fixture(async () => assert.fail("must not start a helper"), path);
    await f.join("", f.ctx);
    assert.match(f.notices.at(-1)!, /HEP_CHAT_HELPER.*chat device helper-path/);
  }
});

test("a real helper subprocess exposes only the verified approval URL and seat", { timeout: 2_000 }, async t => {
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-helper-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const binary = joinPath(dir, "hep");
  const event = { event: "chat_device_code", user_code: "ABCD-EFGH" };
  await writeFile(binary, `#!/bin/sh
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: "https://foreign.example/device?user_code=ABCD-EFGH" })}' >&2
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: approval })}' >&2
printf '%s\\n' '${JSON.stringify({ id: seat, name: "hep Chat device", workspace_id: workspace })}'
`, { mode: 0o700 });
  const f = fixture(undefined, binary);
  await f.join("", f.ctx);
  await f.connected.promise;
  assert.deepEqual(f.widgets.flat().filter(line => line?.startsWith("https:")), [approval]);
});

test("an ephemeral or unwritable session cannot enroll; durable metadata preserves the title", async t => {
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-persist-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = joinPath(dir, "private-session.jsonl");
  const calls: string[][] = [];
  const f = fixture(async (_binary, args) => {
    calls.push(args);
    return success;
  });
  f.session.file = undefined;
  await f.join("", f.ctx);
  assert.match(f.notices.at(-1)!, /session saving enabled/);
  f.session.file = path;
  await f.join("", f.ctx);
  assert.equal(f.session.name, "Chat session");
  assert.match(f.notices.at(-1)!, /Check the session directory/);
  assert.equal(calls.length, 0);
  f.session.name = "User's original title";
  f.session.save = async () => { await writeFile(path, '{"type":"session"}\n'); };
  await f.join("", f.ctx);
  await f.connected.promise;
  assert.equal(f.session.name, "User's original title");
  assert.deepEqual(f.markers, [["hepos-chat-enrollment", undefined]]);
  assert.equal(calls.length, 1);
  assert.ok(calls[0].includes(f.session.owner));
  assert.ok(!calls[0].includes(path));
});
