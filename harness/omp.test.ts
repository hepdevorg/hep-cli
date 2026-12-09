import assert from "node:assert/strict";
import { join } from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";

import type { ExtensionAPI, ProviderConfig } from "@oh-my-pi/pi-coding-agent";

import { createGateway, refreshLeadMs } from "./gateway.ts";
import { register } from "./omp.ts";
import { desktop, FakeService, fakeClock, gateway, headless, install, issuer, testProfile } from "./testkit.ts";

type OAuth = NonNullable<ProviderConfig["oauth"]>;
type Callbacks = Parameters<OAuth["login"]>[0];

function capture() {
  const registered: { name: string; config: ProviderConfig }[] = [];
  const pi = {
    registerProvider: (name: string, config: ProviderConfig) => {
      registered.push({ name, config });
    },
  };

  return { pi, registered };
}

function setup(environment: typeof headless | typeof desktop = headless) {
  const fake = new FakeService();
  const clock = fakeClock();
  const { pi, registered } = capture();

  register(
    pi,
    createGateway(testProfile(), { ...environment, fetch: fake.fetch, now: clock.now, sleep: clock.sleep, hostname: () => "box" }),
  );

  const [{ name, config }] = registered;

  assert.ok(config.oauth);

  return { fake, name, config, oauth: config.oauth };
}

test("the installed extension registers the profile's provider", async () => {
  const dir = await install("omp.ts", testProfile({ provider: "hep-dev", name: "hepos Gateway (dev)" }));
  // Loads the installed copy, as omp does, so profile.json is read beside it.
  const { default: extension } = (await import(pathToFileURL(join(dir, "index.ts")).href)) as {
    default: (pi: ExtensionAPI) => void;
  };
  const { pi, registered } = capture();

  extension(pi as unknown as ExtensionAPI);

  assert.equal(registered.length, 1);

  const [{ name, config }] = registered;

  assert.equal(name, "hep-dev");
  assert.equal(config.baseUrl, `${gateway}/v1`);
  assert.equal(config.api, "openai-completions");
  assert.deepEqual(config.headers, { "X-Harness-ID": "omp" });
  assert.equal(config.oauth?.name, "hepos Gateway (dev)");
  assert.equal(config.apiKey, undefined);
});

test("login signs in through the browser: onAuth names the issuer, the loopback callback finishes it", async () => {
  const { fake, oauth } = setup(desktop);
  const shown: { url: string; instructions?: string }[] = [];
  const progress: string[] = [];
  let landed: Promise<Response> | undefined;

  const credentials = await oauth.login({
    // omp's dialog opens the browser at url; the test plays it.
    onAuth: (info) => {
      shown.push(info);
      landed = fetch(fake.approve(info.url));
    },
    onProgress: (message) => progress.push(message),
    onPrompt: async () => assert.fail("no prompt"),
  } satisfies Callbacks);

  assert.ok(typeof credentials === "object");
  assert.equal(shown.length, 1);
  assert.ok(shown[0].url.startsWith(`${issuer}/oauth/authorize?`));
  assert.equal(new URL(shown[0].url).searchParams.get("client_id"), "hepg-omp");
  assert.equal(shown[0].instructions, "Sign in to hepos Gateway (QA) in the browser window that opens");
  assert.equal((await landed)?.status, 200);
  assert.deepEqual(progress, ["Waiting for the browser sign-in..."]);
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(credentials.expires - 60_000, 1_700_000_900_000 - refreshLeadMs);
  assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/device_authorization").length, 0);
});

test("login shows the device code through onAuth and returns rotating credentials", async () => {
  const { fake, oauth } = setup();
  const shown: { url: string; instructions?: string }[] = [];

  fake.approveAfter(1);

  const credentials = await oauth.login({
    onAuth: (info) => shown.push(info),
    onPrompt: async () => assert.fail("no prompt"),
  } satisfies Callbacks);

  assert.ok(typeof credentials === "object");
  assert.deepEqual(shown, [
    {
      url: `${issuer}/device?user_code=ABCD-EFGH`,
      instructions: `Enter code ABCD-EFGH at ${issuer}/device to sign in to hepos Gateway (QA)`,
    },
  ]);
  assert.equal(credentials.refresh, "rt-secret-1");
  assert.equal(oauth.getApiKey?.(credentials), credentials.access);

  const refreshed = await oauth.refreshToken?.(credentials);

  assert.equal(refreshed?.refresh, "rt-secret-2");
  // omp refreshes 60 s before `expires`: that must be refreshLeadMs before
  // the access token (the fake's exp claim) expires.
  assert.equal(credentials.expires - 60_000, 1_700_000_900_000 - refreshLeadMs);

  // omp passes its refresh signal (the declared type omits it); it reaches the request.
  const aborted = new AbortController();
  const refreshToken = oauth.refreshToken as (current: typeof credentials, signal?: AbortSignal) => Promise<unknown>;

  aborted.abort();
  await assert.rejects(refreshToken(refreshed ?? credentials, aborted.signal), /cancelled/);
  assert.notEqual(refreshed?.access, credentials.access);
});

test("fetchDynamicModels maps each model to its native wire and metadata", async () => {
  const { fake, config } = setup();

  await assert.rejects(config.fetchDynamicModels?.(undefined) ?? Promise.resolve(), /no current access token/);
  assert.equal(fake.calls.length, 0);

  const models = await config.fetchDynamicModels?.("access");

  assert.deepEqual(models, [
    {
      id: "claude-opus-5.5",
      name: "Claude Opus 5.5",
      api: "anthropic-messages",
      reasoning: true,
      thinking: { mode: "anthropic-adaptive", efforts: ["low", "medium", "high"] },
      input: ["text", "image"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: 200000,
      maxTokens: 128000,
    },
    {
      id: "gpt-5.5",
      name: "GPT-5.5",
      api: "openai-responses",
      reasoning: false,
      input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: 400000,
      maxTokens: 16384,
    },
  ]);
  assert.equal(fake.calls.at(-1)?.headers.get("x-harness-id"), "omp");
});
