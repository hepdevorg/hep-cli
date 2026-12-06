import assert from "node:assert/strict";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { enrollDevice } from "./omp-chat.ts";
import { browserNames, helperEnvironment, runChatHelper } from "./omp-chat-dm.ts";

const keys = {
  HEP_CHAT_API_KEY: "hep-fixture-key", HEP_FLOWS_API_KEY: "hep-fixture-key", OPENAI_API_KEY: "sk-fixture",
  ANTHROPIC_API_KEY: "sk-fixture", GITHUB_TOKEN: "ghp-fixture", NPM_TOKEN: "npm-fixture", NPM_CONFIG_OTP: "123456",
  XDG_ACTIVATION_TOKEN: "activation-fixture", LC_FIXTURE_TOKEN: "lc-fixture", NODE_OPTIONS: "--inspect",
};
const session = {
  DISPLAY: ":0", WAYLAND_DISPLAY: "wayland-0", XAUTHORITY: "/home/ada/.Xauthority", BROWSER: "firefox",
  XDG_SESSION_TYPE: "wayland", XDG_CURRENT_DESKTOP: "GNOME",
};

test("the helper environment keeps what hep needs and no key", () => {
  const base = {
    PATH: "/bin", HOME: "/home/ada", LC_ALL: "C", XDG_STATE_HOME: "/state", HTTPS_PROXY: "http://proxy:3128",
    SystemRoot: "C:\\Windows", DBUS_SESSION_BUS_ADDRESS: "unix:path=/run/bus",
    HEP_ISSUER_URL: "https://id.custom.example", HEP_BRAIN_API_URL: "https://api.brain.custom.example",
  };
  const env = helperEnvironment({ ...base, ...keys, ...session });
  assert.deepEqual(Object.keys(env).sort(), Object.keys(base).sort());
  assert.deepEqual(Object.keys(helperEnvironment({ ...base, ...keys, ...session }, browserNames)).sort(),
    [...Object.keys(base), ...Object.keys(session)].sort());
});

// Runs fn with the fixture keys and display variables set in this process, and returns what a fake helper recorded.
async function recorded(run: (helper: string) => Promise<unknown>): Promise<{ env: string; code: unknown }> {
  const dir = await mkdtemp(join(tmpdir(), "hep-helper-"));
  const inject = { ...keys, ...session };
  const saved = Object.fromEntries(Object.keys(inject).map(name => [name, process.env[name]]));
  try {
    const helper = join(dir, "hep");
    const record = join(dir, "env.txt");
    await writeFile(helper, `#!/bin/sh\n/usr/bin/env > '${record}'\necho '{}'\n`, { mode: 0o700 });
    Object.assign(process.env, inject);
    const code = await run(helper);
    return { env: await readFile(record, "utf8"), code };
  } finally {
    for (const [name, value] of Object.entries(saved)) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
    await rm(dir, { recursive: true, force: true });
  }
}

function assertNoKeys(env: string) {
  assert.match(env, /^PATH=/m);
  for (const [name, value] of Object.entries(keys)) {
    assert.doesNotMatch(env, new RegExp(`^${name}=`, "m"));
    assert.ok(!env.includes(value));
  }
}

test("a spawned helper records an environment without the keys omp holds or the browser session", async () => {
  const { env, code } = await recorded(helper => runChatHelper(helper, ["chat"], new AbortController().signal));
  assert.deepEqual(code, { code: 0, value: {} });
  assertNoKeys(env);
  for (const name of Object.keys(session)) assert.doesNotMatch(env, new RegExp(`^${name}=`, "m"));
});

test("device enrollment spawns hep with the browser session and no key", async () => {
  const { env } = await recorded(helper =>
    enrollDevice(helper, ["chat", "--env", "qa", "device", "join", "--device-code-json", "--json"],
      new AbortController().signal, () => {}));
  assertNoKeys(env);
  for (const [name, value] of Object.entries(session)) assert.match(env, new RegExp(`^${name}=${value}$`, "m"));
});
