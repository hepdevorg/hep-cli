import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join as joinPath } from "node:path";
import test, { type TestContext } from "node:test";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import registerChat, { approvalPage } from "./omp-chat.ts";
import { defined, fakeToolHost } from "./testkit.ts";
import { dmDisplayLines } from "./omp-chat-dm-ui.ts";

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
  const connected = Promise.withResolvers<undefined>();
  const widgets: (string[] | undefined)[] = [];
  const markers: [string, unknown][] = [];
  const session = {
    owner: crypto.randomUUID(),
    name: undefined as string | undefined,
    file: import.meta.filename as string | undefined,
    save: () => Promise.resolve(),
  };
  const ctx = {
    mode: "tui",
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
        if (message.includes("is connected")) connected.resolve(undefined);
      },
      setWidget: (_key: string, lines: string[] | undefined) => widgets.push(lines),
      confirm: () => assert.fail("Accounts is the only confirmation"),
    },
  } as unknown as ExtensionCommandContext;
  registerChat(
    {
      ...fakeToolHost().host,
      registerCommand: (name, command) => {
        commands.set(name, command.handler);
      },
      on: (event: string, run: unknown) => {
        transitions.set(event, run as Transition);
      },
      appendEntry: (type, data) => {
        markers.push([type, data]);
      },
      setSessionName(name) {
        session.name = name;
        return Promise.resolve();
      },
      sendMessage: () => assert.fail("no feed is delivered without an enrolled seat"),
    },
    enroll,
    executable,
    { run: () => Promise.resolve({ code: 5 }) },
  );
  assert.deepEqual(
    [...commands.keys()],
    [
      "read-hep-chat",
      "send-hep-chat",
      "retry-hep-chat",
      "send-hep-agent",
      "open-hep-thread",
      "hep-chat-subscribe",
      "hep-chat-unsubscribe",
      "hep-chat-subscriptions",
      "join-hep-chat",
    ],
  );
  return { commands, join: defined(commands.get("join-hep-chat")), ctx, session, transitions, notices, widgets, connected, markers };
}

void test("an omp whose UI library cannot draw Chat's screens is refused by name", () => {
  const load = (version: string) => {
    registerChat(fakeToolHost(version).host as unknown as ExtensionAPI);
  };
  for (const version of ["18.9.0", "19.1.1"]) {
    assert.throws(
      () => {
        load(version);
      },
      new RegExp(`needs omp 19\\.2\\.0 or later; this is omp ${version.replaceAll(".", "\\.")}`),
    );
  }
  for (const version of ["19.2.0", "19.10.0", "20.0.0"]) {
    // Past the check, this bare host has no commands to register.
    assert.throws(() => {
      load(version);
    }, TypeError);
  }
});

void test("join accepts no destination and pins the initiating session through focus changes", async () => {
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
  assert.match(defined(f.notices.at(-1)), /initiating session/);
  assert.ok(f.widgets[0]?.includes("Confirm code: ABCD-EFGH"));
  assert.ok(!f.widgets[0]?.includes(approval));
  f.session.owner = owner;
  pending.resolve(success);
  await f.connected.promise;
  assert.match(defined(f.notices.at(-1)), /connected to QA Chat in the workspace you chose in Accounts/);
  assert.ok(!f.notices.some((notice) => notice.includes(workspace)), "a person was shown a workspace ID");
  assert.equal(f.widgets.at(-1), undefined);
});

void test("cancel, switch, branch and shutdown fence late results and clear the old widget", async () => {
  const attempts: { signal: AbortSignal; finish: () => void }[] = [];
  const f = fixture((_binary, _args, signal, showApproval) => {
    const pending = Promise.withResolvers<typeof success>();
    showApproval(approval, "ABCD-EFGH", false);
    attempts.push({
      signal,
      finish: () => {
        showApproval("https://id.qa.hep.dev/device?user_code=LATE", "LATE", true);
        pending.resolve(success);
      },
    });
    return pending.promise;
  });
  await f.join("", f.ctx);
  await f.join("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /Stopped waiting/);
  assert.ok(attempts[0].signal.aborted);
  attempts[0].finish();
  await Promise.resolve();
  for (const [type, reason, entryId] of [
    ["session_before_switch", "new"],
    ["session_before_branch", "branch", "entry"],
    ["session_shutdown"],
  ]) {
    await f.join("", f.ctx);
    const attempt = defined(attempts.at(-1));
    assert.ok(f.widgets.at(-1)?.includes(approval));
    defined(f.transitions.get(type))({ type, reason, entryId }, f.ctx);
    assert.ok(attempt.signal.aborted);
    assert.equal(f.widgets.at(-1), undefined);
    f.session.owner = crypto.randomUUID();
    attempt.finish();
    await Promise.resolve();
    assert.equal(f.widgets.at(-1), undefined);
  }
  assert.ok(!f.notices.some((line) => line.includes("connected")));
});

void test("missing and relative helpers never fall back to PATH", async () => {
  for (const path of ["", "./hep"]) {
    const f = fixture(() => assert.fail("must not start a helper"), path);
    await f.join("", f.ctx);
    assert.match(defined(f.notices.at(-1)), /HEP_CHAT_HELPER.*chat device helper-path/);
    await defined(f.commands.get("read-hep-chat"))("", f.ctx);
    assert.match(defined(f.notices.at(-1)), /HEP_CHAT_HELPER.*chat device helper-path/);
  }
});

void test("a real helper subprocess exposes only the verified approval URL and seat", { timeout: 2_000 }, async (t) => {
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-helper-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const issuer = process.env.HEP_ISSUER_URL;
  delete process.env.HEP_ISSUER_URL;
  t.after(() => {
    if (issuer !== undefined) process.env.HEP_ISSUER_URL = issuer;
  });
  const binary = joinPath(dir, "hep");
  const event = { event: "chat_device_code", user_code: "ABCD-EFGH" };
  await writeFile(
    binary,
    `#!/bin/sh
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: "https://foreign.example/device?user_code=ABCD-EFGH" })}' >&2
printf '%s\\n' '${JSON.stringify({ ...event, verification_uri: approval })}' >&2
printf '%s\\n' '${JSON.stringify({ id: seat, name: "hep Chat device", workspace_id: workspace })}'
`,
    { mode: 0o700 },
  );
  const f = fixture(undefined, binary);
  await f.join("", f.ctx);
  await f.connected.promise;
  assert.deepEqual(
    f.widgets.flat().filter((line) => line?.startsWith("https:")),
    [approval],
  );
});

void test("an ephemeral or unwritable session cannot enroll; durable metadata preserves the title", async (t) => {
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-persist-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = joinPath(dir, "private-session.jsonl");
  const calls: string[][] = [];
  const f = fixture((_binary, args) => {
    calls.push(args);
    return Promise.resolve(success);
  });
  f.session.file = undefined;
  await f.join("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /session saving enabled/);
  f.session.file = path;
  await f.join("", f.ctx);
  assert.equal(f.session.name, "Chat session");
  assert.match(defined(f.notices.at(-1)), /Check the session directory/);
  assert.equal(calls.length, 0);
  f.session.name = "User's original title";
  f.session.save = async () => {
    await writeFile(path, '{"type":"session"}\n');
  };
  await f.join("", f.ctx);
  await f.connected.promise;
  assert.equal(f.session.name, "User's original title");
  assert.deepEqual(f.markers, [["hepos-chat-enrollment", undefined]]);
  assert.equal(calls.length, 1);
  assert.ok(calls[0].includes(f.session.owner));
  assert.ok(!calls[0].includes(path));
});

const dmMessageID = "50000000-0000-4000-8000-000000000002";
const timestamp = "2026-12-05T01:02:03.000Z";

async function dmFixture(t: TestContext, ownerBody = "owner plaintext") {
  const dir = await mkdtemp(joinPath(tmpdir(), "omp-chat-dm-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const binary = joinPath(dir, "hep"),
    trace = joinPath(dir, "trace");
  const control = joinPath(dir, "status.json");
  await writeFile(control, JSON.stringify({ id: seat, name: "hep Chat device", workspace_id: workspace }));
  await writeFile(
    binary,
    `#!${process.execPath}
const fs = require("node:fs");
const args = process.argv.slice(2);
const trace = ${JSON.stringify(trace)};
const events = fs.existsSync(trace) ? fs.readFileSync(trace, "utf8").trim().split("\\n").map(JSON.parse) : [];
const sending = args.includes("send");
const body = sending ? fs.readFileSync(0, "utf8") : undefined;
fs.appendFileSync(trace, JSON.stringify({ args, body }) + "\\n");
const reply = value => process.stdout.write(JSON.stringify(value) + "\\n");
const message = { id: ${JSON.stringify(dmMessageID)}, created_at: ${JSON.stringify(timestamp)} };
if (args.includes("status")) {
  const status = fs.readFileSync(${JSON.stringify(control)}, "utf8");
  const value = JSON.parse(status);
  if (Number.isInteger(value)) process.exitCode = value;
  else process.stdout.write(status);
} else if (args.includes("read")) {
  reply(args.includes("--cursor") ? { items: [] } : {
    items: [{ ...message, sender: "owner", body: ${JSON.stringify(ownerBody)} }], next_cursor: "cur+/?&or=2"
  });
} else if (sending && events.some(e => e.args.includes("send"))) {
  reply({ ...message, sender: "agent", body, request_id: args[args.indexOf("--request-id") + 1] });
} else if (sending) {
  process.stderr.write(JSON.stringify({ error: { message: "private helper failure" } }));
  process.exitCode = 1;
} else process.exitCode = 2;
`,
    { mode: 0o700 },
  );
  const f = fixture(() => assert.fail("DMs must never join implicitly"), binary);
  const calls = async () =>
    (await readFile(trace, "utf8"))
      .trim()
      .split("\n")
      .map(
        (line) =>
          JSON.parse(line) as {
            args: string[];
            body?: string;
          },
      );
  return { ...f, calls, control };
}

void test("reads require fresh exact-session status, preserve the opaque cursor, and never append session entries", async (t) => {
  const f = await dmFixture(t);
  let opened = 0;
  f.ctx.ui.custom = <T>() => Promise.resolve((++opened % 2 === 1 ? true : undefined) as T);
  const read = defined(f.commands.get("read-hep-chat"));
  await read("", f.ctx);
  await read("older", f.ctx);
  assert.equal(opened, 4); // A separate host confirmation and viewer for each page.
  const steps = (await f.calls()).map((call) => call.args);
  const status = ["chat", "--env", "qa", "device", "status", "--omp-session", f.session.owner, "--json"];
  const page = [
    "chat",
    "--env",
    "qa",
    "--workspace",
    workspace,
    "device",
    "dm",
    "read",
    "--omp-session",
    f.session.owner,
    "--device-id",
    seat,
    "--json",
    "--limit",
    "10",
  ];
  assert.deepEqual(steps, [status, page, status, [...page, "--cursor", "cur+/?&or=2"]]);
  assert.deepEqual(f.markers, []);
  assert.equal(
    f.notices.some((notice) => notice.includes("owner plaintext")),
    false,
  );
});

void test("only a deliberate private compose sends; ambiguous retries keep the original text and request ID", async (t) => {
  const f = await dmFixture(t);
  const text = "  shell-looking $(literal) 🦋\n\nsame message  ";
  let prompt = 0;
  f.ctx.ui.custom = <T>() => {
    prompt++;
    return Promise.resolve(text as T);
  };
  const send = defined(f.commands.get("send-hep-chat"));
  const retry = defined(f.commands.get("retry-hep-chat"));
  await send("rejected argument", f.ctx);
  await send("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /\/retry-hep-chat/);
  assert.ok(!defined(f.notices.at(-1)).includes("private helper"));
  f.ctx.ui.custom = <T>() => Promise.resolve(true as T);
  const owner = f.session.owner;
  f.session.owner = crypto.randomUUID();
  await retry("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /belongs to this session/);
  f.session.owner = owner;
  const replacement = crypto.randomUUID();
  await writeFile(f.control, JSON.stringify({ id: replacement, name: "hep Chat device", workspace_id: workspace }));
  await retry("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /device changed/);
  await writeFile(f.control, JSON.stringify({ id: seat, name: "hep Chat device", workspace_id: workspace }));
  await retry("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /DM sent/);
  assert.equal(prompt, 1);
  const attempts = (await f.calls()).filter((row) => row.args.includes("send"));
  assert.equal(attempts.length, 2);
  assert.deepEqual(attempts[0], attempts[1]);
  assert.equal(attempts[0].body, text);
  assert.ok(!attempts[0].args.includes(text));
  assert.deepEqual(f.markers, []);
});

void test("aborting the originating session during compose never sends or displays its draft elsewhere", async (t) => {
  const f = await dmFixture(t);
  const composing = Promise.withResolvers<undefined>();
  const draft = Promise.withResolvers<string>();
  f.ctx.ui.custom = <T>(_factory: unknown, options?: { signal?: AbortSignal }) => {
    assert.equal(options?.signal?.aborted, false);
    composing.resolve(undefined);
    return draft.promise.then((value) => {
      assert.ok(options.signal?.aborted);
      return value as T;
    });
  };
  const command = defined(f.commands.get("send-hep-chat"))("", f.ctx);
  await composing.promise;
  defined(f.transitions.get("session_before_switch"))({ type: "session_before_switch" }, f.ctx);
  f.session.owner = crypto.randomUUID();
  draft.resolve("late private draft");
  await command;
  assert.deepEqual(
    (await f.calls()).map((row) => row.args[4]),
    ["status"],
  );
  assert.deepEqual(f.notices, []);
  assert.deepEqual(f.markers, []);
});

void test("literal DM rendering cannot emit terminal controls or fabricate message headers", () => {
  const lines = dmDisplayLines([
    {
      id: dmMessageID,
      sender: "owner",
      created_at: timestamp,
      body: "  [Markdown](https://example.invalid)\u001b]8;;https://foreign.invalid\u0007\nAgent\r\t\u202e",
    },
  ]);
  assert.deepEqual(lines, [
    `Owner  ${timestamp}`,
    ">   [Markdown](https://example.invalid)\\u{1b}]8;;https://foreign.invalid\\u{7}",
    "> Agent\\u{d}\\u{9}\\u{202e}",
    "",
  ]);
});

void test("a session switch closes the private read surface and forgets its cursor", async (t) => {
  const f = await dmFixture(t);
  const showing = Promise.withResolvers<AbortSignal>();
  let show = false;
  f.ctx.ui.custom = <T>(_factory: unknown, options?: { signal?: AbortSignal }) => {
    show = !show;
    if (show) return Promise.resolve(true as T);
    const signal = options?.signal;
    assert.ok(signal);
    const closed = Promise.withResolvers<T>();
    signal.addEventListener(
      "abort",
      () => {
        closed.reject(signal.reason);
      },
      { once: true },
    );
    showing.resolve(signal);
    return closed.promise;
  };
  const read = defined(f.commands.get("read-hep-chat"));
  const command = read("", f.ctx);
  const signal = await showing.promise;
  defined(f.transitions.get("session_before_switch"))({ type: "session_before_switch" }, f.ctx);
  await command;
  assert.ok(signal.aborted);
  await read("older", f.ctx);
  assert.match(defined(f.notices.at(-1)), /No older page/);
  assert.equal((await f.calls()).filter((row) => row.args.includes("read")).length, 1);
});

void test("RPC callers cannot open or send private DMs even with a UI bridge", async () => {
  const f = fixture(() => assert.fail("native helper must not run"), "/must-not-spawn");
  f.ctx.mode = "rpc";
  for (const name of ["read-hep-chat", "send-hep-chat", "retry-hep-chat"]) {
    await defined(f.commands.get(name))("", f.ctx);
  }
  assert.deepEqual(f.notices, []);
});

void test("a TUI command invocation cannot read, retry or discard without a separate local confirmation", async (t) => {
  const f = await dmFixture(t);
  f.ctx.ui.custom = <T>() => Promise.resolve("unconfirmed private text" as T);
  await defined(f.commands.get("send-hep-chat"))("", f.ctx);
  const before = await f.calls();
  const retry = defined(f.commands.get("retry-hep-chat"));
  f.ctx.ui.custom = <T>() => Promise.resolve(false as T);
  await defined(f.commands.get("read-hep-chat"))("", f.ctx);
  await retry("", f.ctx);
  await retry("discard", f.ctx);
  assert.deepEqual(await f.calls(), before);
  f.ctx.ui.custom = <T>() => Promise.resolve(true as T);
  await retry("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /DM sent/);
  const sends = (await f.calls()).filter((row) => row.args.includes("send"));
  assert.deepEqual(sends, [before.at(-1), before.at(-1)]);
});

void test("a relocated session can discard only after confirming the original active enrollment; it cannot retry", async (t) => {
  const f = await dmFixture(t);
  const send = defined(f.commands.get("send-hep-chat"));
  const retry = defined(f.commands.get("retry-hep-chat"));
  f.ctx.ui.custom = <T>() => Promise.resolve("original private draft" as T);
  await send("", f.ctx);
  f.session.file = `${defined(f.session.file)}.relocated`;
  f.ctx.ui.custom = <T>() => Promise.resolve(true as T);
  await retry("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /session file moved/);
  await writeFile(f.control, JSON.stringify({ id: crypto.randomUUID(), name: "hep Chat device", workspace_id: workspace }));
  await retry("discard", f.ctx);
  assert.match(defined(f.notices.at(-1)), /original enrollment/);
  await send("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /needs a receipt/);
  await writeFile(f.control, JSON.stringify({ id: seat, name: "hep Chat device", workspace_id: workspace }));
  await retry("discard", f.ctx);
  assert.match(defined(f.notices.at(-1)), /Forgot the retry/);
  assert.equal((await f.calls()).filter((row) => row.args.includes("send")).length, 1);
  f.ctx.ui.custom = <T>() => Promise.resolve("replacement draft" as T);
  await send("", f.ctx);
  assert.match(defined(f.notices.at(-1)), /DM sent/);
});

void test("a failed device status blocks relocated discard but never traps the original session's retry", async (t) => {
  for (const [failure, code] of [
    ["unreachable", 1],
    ["revoked", 5],
  ] as const) {
    await t.test(failure, async (t) => {
      const f = await dmFixture(t);
      const send = defined(f.commands.get("send-hep-chat"));
      const retry = defined(f.commands.get("retry-hep-chat"));
      f.ctx.ui.custom = <T>() => Promise.resolve("draft with a lost receipt" as T);
      await send("", f.ctx);
      const originalFile = f.session.file;
      f.session.file = `${defined(originalFile)}.relocated`;
      f.ctx.ui.custom = <T>() => Promise.resolve(true as T);
      await writeFile(f.control, JSON.stringify(code));
      await retry("discard", f.ctx);
      assert.match(defined(f.notices.at(-1)), /No verified Chat device/);
      const before = await f.calls();
      assert.equal(before.at(-1)?.args[4], "status");
      await send("", f.ctx);
      assert.match(defined(f.notices.at(-1)), /needs a receipt/);
      f.session.file = originalFile;
      await retry("discard", f.ctx);
      assert.match(defined(f.notices.at(-1)), /Forgot the retry/);
      assert.deepEqual(await f.calls(), before);
      await retry("", f.ctx);
      assert.match(defined(f.notices.at(-1)), /No unconfirmed send/);
    });
  }
});

void test("only a device page on the issuer's origin is shown, HEP_ISSUER_URL's when set", () => {
  const page = (uri: string) => ({ event: "chat_device_code", user_code: "ABCD-EFGH", verification_uri: uri });
  const custom = "https://id.custom.example/device?user_code=ABCD-EFGH";
  assert.equal(approvalPage(page(approval), undefined)?.url, approval);
  assert.equal(approvalPage(page(custom), undefined), undefined);
  assert.equal(approvalPage(page(custom), "https://id.custom.example")?.url, custom);
  assert.equal(approvalPage(page(custom), "https://id.custom.example:443")?.url, custom);
  assert.equal(approvalPage(page(approval), "https://id.custom.example"), undefined);
  assert.equal(approvalPage(page("https://foreign.example/device?user_code=ABCD-EFGH"), "https://id.custom.example"), undefined);
  assert.equal(approvalPage(page(custom), "not an origin"), undefined);
  assert.equal(approvalPage(page("https://id.custom.example/device?user_code=OTHER"), "https://id.custom.example"), undefined);
});
