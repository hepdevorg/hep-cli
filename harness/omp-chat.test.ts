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
