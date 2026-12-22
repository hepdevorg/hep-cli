import assert from "node:assert/strict";
import { mkdtemp } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, test } from "node:test";
import { pathToFileURL } from "node:url";

import type { Credential, Model, Plugin } from "@opencode/plugin";

import { createGateway, type Gateway, type GatewayModel, refreshLeadMs } from "./gateway.ts";
import type { SetupOptions } from "./opencode.ts";
import {
  defined,
  desktop,
  FakeService,
  fakeClock,
  gateway,
  headless,
  install,
  issuer,
  jwt,
  listeners,
  readStatus,
  testProfile,
} from "./testkit.ts";

// The plugin reads profile.json beside itself when it loads (its ID names the
// provider), so the tests drive an installed copy, as OpenCode does.
const installed = await install("opencode.ts", testProfile({ harness: "opencode", client_id: "hepg-opencode" }));
const { setup, openCodeModel } = (await import(pathToFileURL(join(installed, "index.ts")).href)) as {
  setup: (ctx: Plugin.Context, gateway: Gateway, options?: SetupOptions) => Promise<() => void>;
  openCodeModel: (gateway: Gateway, model: GatewayModel) => Model.Info;
};
const testGateway = createGateway(testProfile({ harness: "opencode", client_id: "hepg-opencode" }));

type IntegrationEditor = Parameters<Parameters<Plugin.Context["integration"]["transform"]>[0]>[0];
type ProviderEditor = Parameters<Parameters<Plugin.Context["provider"]["transform"]>[0]>[0];
type Registration = Parameters<IntegrationEditor["method"]["update"]>[0];
type Added = Parameters<ProviderEditor["add"]>[0];
type Connection = NonNullable<Added["sourceConnection"]>;

/**
 * A fake OpenCode host: stored credentials (one active), an integration and
 * a provider store, and an event stream.
 */
class Host {
  readonly integrations = new Map<string, string>();
  readonly methods: Registration[] = [];
  readonly credentials = new Map<string, Credential.Value>();
  /** Credentials the next integration read leaves out, once (a transient miss). */
  readonly hiddenOnce = new Set<string>();
  inventories: Added[] = [];
  reloads = 0;
  actives = 0;
  active: string | undefined;
  /** Runs at every provider reload, after the inventory is replayed. */
  onReload: (() => void) | undefined;
  private providerTransform: ((editor: ProviderEditor) => void) | undefined;
  private readonly reloadWaiters: { count: number; resolve: () => void }[] = [];
  private readonly events: { type: string }[] = [];
  private wake: (() => void) | undefined;

  /** Resolves once the plugin has reloaded providers `count` times in all. */
  reloaded(count: number): Promise<void> {
    const { promise, resolve } = Promise.withResolvers<undefined>();

    this.reloadWaiters.push({
      count,
      resolve: () => {
        resolve(undefined);
      },
    });
    this.settleWaiters();

    return promise;
  }

  emit(type: string): void {
    this.events.push({ type });
    this.wake?.();
  }

  connection(id: string): Connection {
    return { type: "credential", id, label: "hepos Gateway (QA)", method: "oauth" };
  }

  readonly ctx = {
    integration: {
      transform: (callback: (editor: IntegrationEditor) => void) => {
        callback({
          update: (id: string, update: (integration: { id: string; name: string }) => void) => {
            const ref = { id, name: id };

            update(ref);
            this.integrations.set(id, ref.name);
          },
          method: {
            update: (registration: Registration) => {
              this.methods.push(registration);
            },
          },
        } as unknown as IntegrationEditor);

        return Promise.resolve({ dispose: () => Promise.resolve() });
      },
      get: () => {
        const ids = [...this.credentials.keys()].filter((id) => !this.hiddenOnce.has(id));

        this.hiddenOnce.clear();

        return Promise.resolve({ data: { connections: ids.map((id) => this.connection(id)) } });
      },
      connection: {
        active: () => {
          this.actives += 1;

          return Promise.resolve(this.active === undefined ? undefined : this.connection(this.active));
        },
        resolve: (connection: Connection) =>
          Promise.resolve(connection.type === "credential" ? this.credentials.get(connection.id) : undefined),
      },
    },
    provider: {
      transform: (callback: (editor: ProviderEditor) => void) => {
        this.providerTransform = callback;
        this.replay();

        return Promise.resolve({ dispose: () => Promise.resolve() });
      },
      reload: () => {
        this.reloads += 1;
        this.replay();
        this.onReload?.();
        this.settleWaiters();

        return Promise.resolve();
      },
    },
    event: {
      subscribe: ({ signal }: { signal?: AbortSignal } = {}) => this.stream(signal),
    },
  };

  replay(): void {
    const added: Added[] = [];

    this.providerTransform?.({ add: (input: Added) => added.push(input) } as unknown as ProviderEditor);
    this.inventories = added;
  }

  private settleWaiters(): void {
    for (const waiter of this.reloadWaiters.filter((candidate) => candidate.count <= this.reloads)) {
      this.reloadWaiters.splice(this.reloadWaiters.indexOf(waiter), 1);
      waiter.resolve();
    }
  }

  private async *stream(signal?: AbortSignal): AsyncGenerator<{ type: string }> {
    while (!signal?.aborted) {
      const event = this.events.shift();

      if (event !== undefined) {
        yield event;
        continue;
      }

      const { promise, resolve } = Promise.withResolvers<undefined>();

      this.wake = () => {
        resolve(undefined);
      };
      signal?.addEventListener(
        "abort",
        () => {
          resolve(undefined);
        },
        { once: true },
      );
      await promise;
    }
  }
}

const oauth = (access: string, refresh = "r") => ({ type: "oauth", methodID: "device", access, refresh, expires: 0 }) as Credential.Value;

/** Signs host in as `sub` with credential `id` (active). */
function signIn(host: Host, id: string, sub: string, refresh = `rt-${id}`) {
  host.credentials.set(id, oauth(jwt({ sub, wid: `ws_${sub}`, exp: 2_000_000_000 }), refresh));
  host.active = id;
}

// until runs event-loop turns (no wall-clock wait) until condition holds, or
// `turns` have passed when it never does.
async function until(condition: () => boolean, turns = 1000) {
  for (let i = 0; i < turns && !condition(); i += 1) await new Promise((resolve) => setImmediate(resolve));

  if (turns === 1000) assert.ok(condition(), "condition never held");
}

// A plugin a failed test never stopped would go on retrying its model list.
const running: (() => void)[] = [];

afterEach(() => {
  for (const stop of running.splice(0)) stop();
});

async function plug(host: Host, client: Gateway, options: SetupOptions) {
  const stop = await setup(host.ctx as unknown as Plugin.Context, client, options);

  running.push(stop);

  return stop;
}

async function start(
  host: Host,
  statusFile?: string,
  wait: (ms: number) => Promise<void> = () => Promise.resolve(),
  environment: typeof headless | typeof desktop = headless,
) {
  const fake = new FakeService();
  const clock = fakeClock();
  const profile = testProfile({ harness: "opencode", client_id: "hepg-opencode", status_file: statusFile });
  const client = createGateway(profile, {
    ...environment,
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
    hostname: () => "box",
  });
  const stop = await plug(host, client, { wait });

  return { fake, client, stop };
}

void test("each installed provider gets its own plugin ID", async () => {
  const ids: string[] = [];

  for (const provider of ["hep-qa", "hep"]) {
    const dir = await install("opencode.ts", testProfile({ provider, harness: "opencode", client_id: "hepg-opencode" }));
    // Loads the installed copy, as OpenCode does, so profile.json is read beside it.
    const { default: plugin } = (await import(pathToFileURL(join(dir, "index.ts")).href)) as { default: Plugin.Plugin };

    assert.equal(typeof plugin.setup, "function");
    ids.push(plugin.id);
  }

  assert.deepEqual(ids, ["hepos.gateway.hep-qa", "hepos.gateway.hep"]);
});

void test("the device method signs in and refreshes with rotation", async () => {
  const host = new Host();
  const { fake, stop } = await start(host);

  assert.equal(host.integrations.get("hep-qa"), "hepos Gateway (QA)");
  assert.equal(host.methods.length, 1);

  const [method] = host.methods;

  assert.equal(method.integrationID, "hep-qa");
  assert.deepEqual(method.method, { id: "device", type: "oauth", label: "Sign in to hepos Gateway (QA)" });
  assert.ok("authorize" in method && method.refresh);

  fake.approveAfter(1);

  const authorization = await method.authorize({});

  assert.equal(authorization.mode, "auto");
  assert.equal(authorization.url, `${issuer}/device?user_code=ABCD-EFGH`);
  assert.equal(authorization.instructions, `Enter code ABCD-EFGH at ${issuer}/device`);

  const before = Date.now();
  const credential = await authorization.callback;

  assert.equal(credential.type, "oauth");
  assert.equal(credential.methodID, "device");
  assert.equal(credential.refresh, "rt-secret-1");
  assert.equal(fake.calls.find((call) => call.url.pathname.endsWith("/device_authorization"))?.form.get("client_id"), "hepg-opencode");

  // OpenCode refreshes 5 minutes before `expires`: that must be refreshLeadMs
  // before the access token (the fake's exp claim) expires.
  const accessExpires = 1_700_000_900_000;

  assert.equal(credential.expires - 300_000, accessExpires - refreshLeadMs);
  assert.ok(Date.now() >= before);

  const refreshed = await method.refresh(credential);

  assert.equal(refreshed.refresh, "rt-secret-2");
  assert.equal(refreshed.methodID, "device");
  stop();
});

void test("the method signs in through the browser: OpenCode opens url, the loopback callback finishes it", async () => {
  const host = new Host();
  const { fake, stop } = await start(host, undefined, undefined, desktop);
  const [method] = host.methods;

  assert.ok("authorize" in method);

  const authorization = await method.authorize({});

  assert.ok(authorization.mode === "auto");
  assert.ok(authorization.url.startsWith(`${issuer}/oauth/authorize?`));
  assert.equal(new URL(authorization.url).searchParams.get("client_id"), "hepg-opencode");
  assert.equal(authorization.instructions, "Open the link to sign in to hepos Gateway (QA); OpenCode connects when you finish");

  const landed = await fetch(fake.approve(authorization.url));
  const credential = await authorization.callback;

  assert.equal(landed.status, 200);
  assert.equal(credential.methodID, "device");
  assert.equal(credential.refresh, "rt-secret-1");
  assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/device_authorization").length, 0);

  // A new /connect ends the previous attempt's callback.
  const first = await method.authorize({});
  const second = await method.authorize({});

  assert.ok(first.mode === "auto" && second.mode === "auto");
  await assert.rejects(first.callback, /cancelled/);
  assert.equal(await listeners(), 1, "the first attempt's callback still listens");
  await fetch(fake.approve(second.url));
  assert.equal((await second.callback).refresh, "rt-secret-2");
  stop();
});

void test("a sign-in approved after its /connect attempt was cancelled is revoked", async () => {
  const host = new Host();
  const { fake, stop } = await start(host);
  const [method] = host.methods;

  assert.ok("authorize" in method);
  fake.approveAfter(1);

  const authorization = await method.authorize({});

  assert.ok(authorization.mode === "auto");

  // OpenCode cancelled the attempt: it discards the credential and never
  // stores it, so the plugin revokes the refresh token it redeemed.
  const credential = await authorization.callback;

  await until(() => fake.revocations === 1);

  const revoke = fake.calls.find((call) => call.url.pathname === "/oauth/revoke");

  assert.equal(revoke?.form.get("token"), credential.refresh);
  stop();
});

void test("a sign-in OpenCode stores late, after the polling checks, is not revoked", async () => {
  const host = new Host();
  const signingIn: { callback?: Promise<Credential.OAuth> } = {};
  // The final re-check's pause (the longest wait) is when OpenCode stores it.
  const wait = async (ms: number) => {
    if (ms > 500 && signingIn.callback !== undefined) host.credentials.set("cred_9", await signingIn.callback);
  };
  const { fake, stop } = await start(host, undefined, wait);
  const [method] = host.methods;

  assert.ok("authorize" in method);
  fake.approveAfter(0);

  const authorization = await method.authorize({});

  assert.ok(authorization.mode === "auto");
  signingIn.callback = authorization.callback;
  await signingIn.callback;
  await until(() => false, 200);
  assert.equal(fake.revocations, 0);
  stop();
});

void test("a credential missing from one read only, or whose token is still stored, is not revoked", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a", "rt-shared");

  const { fake, stop } = await start(host);

  // A transient miss: the next read leaves cred_1 out, the one after has it.
  host.hiddenOnce.add("cred_1");
  host.emit("credential.updated");
  await host.reloaded(2);
  assert.equal(fake.revocations, 0);

  // cred_1 is gone, but its refresh token is stored under cred_2.
  host.credentials.set("cred_2", defined(host.credentials.get("cred_1")));
  host.credentials.delete("cred_1");
  host.active = "cred_2";
  host.emit("credential.updated");
  await host.reloaded(3);
  assert.equal(fake.revocations, 0);
  stop();
});

void test("a stored sign-in is not revoked", async () => {
  const host = new Host();
  const { fake, stop } = await start(host);
  const [method] = host.methods;

  assert.ok("authorize" in method);
  fake.approveAfter(0);

  const authorization = await method.authorize({});

  assert.ok(authorization.mode === "auto");

  const credential = await authorization.callback;

  host.credentials.set("cred_1", credential);
  host.active = "cred_1";
  host.emit("credential.updated");
  await host.reloaded(2);
  await until(() => false, 50);
  assert.equal(fake.revocations, 0);
  stop();
});

void test("a new /connect attempt ends the previous attempt's polling", async () => {
  const host = new Host();
  const { fake, stop } = await start(host);
  const [method] = host.methods;

  assert.ok("authorize" in method);

  const first = await method.authorize({});
  const second = await method.authorize({});

  assert.ok(first.mode === "auto" && second.mode === "auto");
  await assert.rejects(first.callback, /cancelled/);
  fake.approveAfter(0);
  stop();
  await assert.rejects(second.callback, /cancelled/);
});

void test("the provider lists the active connection's models and follows credential changes", async () => {
  const host = new Host();
  const statusFile = join(await mkdtemp(join(tmpdir(), "hepos-status-")), "opencode-qa.json");

  signIn(host, "cred_1", "user_a");

  const { fake, client, stop } = await start(host, statusFile);

  assert.equal(host.inventories.length, 1);

  const [inventory] = host.inventories;

  assert.deepEqual(inventory.sourceConnection, host.connection("cred_1"));
  assert.deepEqual(inventory.info, {
    id: "hep-qa",
    integrationID: "hep-qa",
    name: "hepos Gateway (QA)",
    activation: "auto",
    package: "@opencode/ai/providers/openai-compatible",
    settings: { baseURL: `${gateway}/v1` },
    headers: { "X-Harness-ID": "opencode" },
  });
  assert.deepEqual(
    inventory.models.map((model: Model.Info) => [model.id, model.providerID, model.name, model.package, model.limit]),
    [
      ["claude-opus-5.5", "hep-qa", "Claude Opus 5.5", "@opencode/ai/providers/anthropic-compatible", { context: 200000, output: 16384 }],
      ["gpt-5.5", "hep-qa", "GPT-5.5", undefined, { context: 400000, output: 16384 }],
    ],
  );
  assert.equal(fake.calls.at(-1)?.headers.get("x-harness-id"), "opencode");
  await client.statusWritten();
  assert.equal((await readStatus(statusFile)).subject, "user_a");

  // Switching to another stored account updates the status's identity.
  const reloads = host.reloads;

  signIn(host, "cred_2", "user_b");
  host.emit("credential.switched");
  await host.reloaded(reloads + 1);
  await client.statusWritten();
  assert.deepEqual(host.inventories[0]?.sourceConnection, host.connection("cred_2"));
  assert.equal((await readStatus(statusFile)).subject, "user_b");
  assert.equal((await readStatus(statusFile)).workspace, "ws_user_b");

  // Other events are ignored: only the credential event after it syncs.
  const actives = host.actives;

  host.emit("session.updated");
  host.emit("credential.updated");
  await host.reloaded(reloads + 2);
  assert.equal(host.actives, actives + 1);

  // Switching away (both accounts still stored) revokes nothing; no active
  // account drops the inventory and records the sign-out.
  host.active = undefined;
  host.emit("credential.switched");
  await host.reloaded(reloads + 3);
  await client.statusWritten();
  assert.equal(host.inventories.length, 0);
  assert.equal(fake.revocations, 0);
  assert.equal((await readStatus(statusFile)).signed_in, false);
  stop();
});

void test("logging out revokes the removed account's newest refresh token", async () => {
  const host = new Host();
  const fake = new FakeService();
  const first = String(fake.issue().refresh_token);

  signIn(host, "cred_1", "user_a", first);

  const clock = fakeClock();
  const client = createGateway(testProfile({ harness: "opencode", client_id: "hepg-opencode" }), {
    ...headless,
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
  });
  const stop = await plug(host, client, { wait: () => Promise.resolve() });
  const [method] = host.methods;

  assert.ok("authorize" in method && method.refresh);

  // OpenCode refreshes the stored credential through the plugin: it rotates.
  const rotated = await method.refresh(oauth("a", first) as Credential.OAuth);

  host.credentials.set("cred_1", rotated);

  // Switching away keeps the account stored: nothing is revoked.
  host.active = undefined;
  host.emit("credential.switched");
  await host.reloaded(2);
  assert.equal(fake.revocations, 0);

  // Logout: OpenCode deletes the credential.
  host.credentials.delete("cred_1");
  host.emit("credential.updated");
  await host.reloaded(3);

  const revoked = fake.calls.filter((call) => call.url.pathname === "/oauth/revoke").map((call) => call.form.get("token"));

  assert.deepEqual(revoked, [rotated.refresh]);
  stop();
});

void test("a credential event during the end of a sync is never lost", async () => {
  // Deliver the event k microtask turns after the sync's reload, for every k
  // up to past the end of the drain: the plugin must always resync.
  for (let turns = 0; turns < 40; turns += 1) {
    const host = new Host();

    signIn(host, "cred_1", "user_a");

    const { stop } = await start(host);
    let armed = true;

    host.onReload = () => {
      if (!armed) return;

      armed = false;
      host.active = undefined;

      let k = turns;
      const later = () => {
        if (k-- > 0) queueMicrotask(later);
        else host.emit("credential.switched");
      };

      later();
    };
    signIn(host, "cred_2", "user_b");
    host.emit("credential.updated");
    await host.reloaded(3);
    assert.equal(host.inventories.length, 0, `event ${String(turns)} turns after the reload was lost`);
    stop();
  }
});

void test("a failed listing keeps the previous inventory", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");

  const { fake, stop } = await start(host);

  fake.models = { status: 500, body: {} };
  host.emit("credential.updated");
  await until(() => fake.calls.length === 2);
  await until(() => false, 20);
  // OpenCode replays the transform whenever any plugin reloads providers.
  host.replay();
  assert.equal(host.inventories.length, 1);
  assert.equal(host.inventories[0].models.length, 2);
  assert.equal(host.reloads, 1);
  stop();
});

/**
 * A plugin with a controlled retry wait: each wait it asks for is recorded,
 * and resolves when the test releases it (or at once with `immediate`).
 */
async function retrying(host: Host, fake: FakeService, options: { immediate?: boolean; statusFile?: string } = {}) {
  const delays: number[] = [];
  const logged: string[] = [];
  const pending: (() => void)[] = [];
  const logWaiters: { count: number; resolve: () => void }[] = [];
  const clock = fakeClock();
  const client = createGateway(testProfile({ harness: "opencode", client_id: "hepg-opencode", status_file: options.statusFile }), {
    ...headless,
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
  });
  const stop = await plug(host, client, {
    wait: () => Promise.resolve(),
    retry: (ms) => {
      delays.push(ms);

      if (options.immediate === true) return Promise.resolve();

      const { promise, resolve } = Promise.withResolvers<undefined>();

      pending.push(() => {
        resolve(undefined);
      });

      return promise;
    },
    log: (line) => {
      logged.push(line);

      for (const waiter of logWaiters.filter((candidate) => candidate.count <= logged.length)) {
        logWaiters.splice(logWaiters.indexOf(waiter), 1);
        waiter.resolve();
      }
    },
  });
  /** Resolves once the plugin has logged `count` lines in all. */
  const loggedLines = (count: number) => {
    const { promise, resolve } = Promise.withResolvers<undefined>();

    if (logged.length >= count) resolve(undefined);
    else
      logWaiters.push({
        count,
        resolve: () => {
          resolve(undefined);
        },
      });

    return promise;
  };
  const release = () => {
    const next = pending.shift();

    assert.ok(next, "no retry is waiting");
    next();
  };
  const listings = () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length;

  return { client, stop, delays, logged, loggedLines, release, listings };
}

// A plugin that loaded while the gateway restarted listed no models, and every
// OpenCode session on one of them failed with "Model unavailable" until the
// next credential event (QA, 2026-12-21).
void test("a failed listing is retried, backing off, until the models arrive", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listed = fake.models;

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 502, body: {} };

  const { stop, delays, release } = await retrying(host, fake);

  assert.equal(host.inventories.length, 0);
  assert.deepEqual(delays, [1000]);

  release();
  await until(() => delays.length === 2);
  assert.deepEqual(delays, [1000, 2000]);
  assert.equal(host.inventories.length, 0);

  fake.models = listed;
  release();
  await host.reloaded(1);
  assert.equal(host.inventories.length, 1);
  assert.equal(host.inventories[0].models.length, 2);

  // Listed: nothing more is scheduled.
  await until(() => false, 20);
  assert.equal(delays.length, 2);
  stop();
});

void test("the backoff doubles to a 1 min cap, and the next failure after a success starts again at 1 s", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listed = fake.models;

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 503, body: {} };

  const { stop, delays, release } = await retrying(host, fake);

  for (let retries = 1; retries < 9; retries += 1) {
    release();
    await until(() => delays.length === retries + 1);
  }

  assert.deepEqual(delays, [1000, 2000, 4000, 8000, 16000, 32000, 60000, 60000, 60000]);

  fake.models = listed;
  release();
  await host.reloaded(1);

  // The next failure starts again at 1 s.
  fake.models = { status: 503, body: {} };
  host.emit("credential.updated");
  await until(() => delays.length === 10);
  assert.equal(delays.at(-1), 1000);
  stop();
});

// A success while a retry waits clears the reason to list; a failure after it
// cannot schedule its own retry, so the waiting one must still list.
void test("a failure while a retry waits, after a success, is still retried", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listed = fake.models;

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 502, body: {} };

  const { stop, delays, release, listings } = await retrying(host, fake);

  assert.deepEqual(delays, [1000]);

  fake.models = listed;
  host.emit("credential.updated");
  await host.reloaded(1);

  fake.models = { status: 502, body: {} };
  host.emit("credential.updated");
  await until(() => listings() === 3);
  assert.deepEqual(delays, [1000], "the waiting retry stands for the new failure");

  fake.models = listed;
  release();
  await until(() => host.reloads === 2);
  assert.equal(listings(), 4);
  assert.equal(host.inventories[0].models.length, 2);
  stop();
});

void test("stopping the plugin while a retry waits lists nothing more", async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 502, body: {} };

  const { stop, delays, release, listings } = await retrying(host, fake);

  assert.deepEqual(delays, [1000]);
  stop();
  release();
  await until(() => false, 20);
  assert.equal(listings(), 1);
});

void test("a refused sign-in (HTTP 401) is not retried: OpenCode's refresh sends a credential event", async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 401, body: {} };

  const { stop, delays, listings } = await retrying(host, fake, { immediate: true });

  await until(() => false, 20);
  assert.deepEqual(delays, []);
  assert.equal(listings(), 1);
  stop();
});

// A product activation or grant change lifts a 403 without a credential
// event, so it is retried, but not forever.
// The timeout only guards a hang: a plugin that never logs fails, not waits.
void test(
  "a denied listing (HTTP 403) is retried at most 10 times at the cap, then stops with one log line",
  { timeout: 10_000 },
  async () => {
    const host = new Host();
    const fake = new FakeService();
    const statusFile = join(await mkdtemp(join(tmpdir(), "hepos-status-")), "opencode-qa.json");

    signIn(host, "cred_1", "user_a");
    fake.models = { status: 403, body: {} };

    const { client, stop, delays, logged, loggedLines, listings } = await retrying(host, fake, { immediate: true, statusFile });
    const bounded = [1000, 2000, 4000, 8000, 16000, 32000, ...Array.from({ length: 10 }, () => 60000)];

    await loggedLines(1);
    await until(() => false, 20);
    assert.deepEqual(delays, bounded);
    assert.equal(listings(), bounded.length + 1);
    // Only the model list is ever repeated, never sign-in, refresh or inference.
    assert.ok(fake.calls.every((call) => call.url.pathname === "/v1/models"));
    assert.match(logged[0], /stopped listing models: the gateway denied the list \(HTTP 403\)/);
    assert.match(logged[0], /Signing in again, switching accounts or restarting OpenCode/);
    // A denial is not a sign-out.
    await client.statusWritten();
    assert.equal((await readStatus(statusFile)).signed_in, true);

    // A credential event lists again and starts a new bounded run.
    host.emit("credential.updated");
    await loggedLines(2);
    assert.equal(delays.length, bounded.length * 2);
    stop();
  },
);

void test("reasoning levels other than none become variants on each wire", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");

  const { fake, stop } = await start(host);

  fake.models = {
    status: 200,
    body: {
      data: [
        { id: "claude", supported_endpoint_types: ["anthropic"], supported_reasoning_levels: ["none", "low", "high"] },
        { id: "gpt", supported_endpoint_types: ["openai"], supported_reasoning_levels: ["low", "medium"] },
        { id: "plain", supported_endpoint_types: ["openai"], supported_reasoning_levels: ["none"] },
      ],
    },
  };
  host.emit("credential.updated");
  await host.reloaded(2);

  const variants = Object.fromEntries(host.inventories[0].models.map((model: Model.Info) => [model.id, model.variants]));

  assert.deepEqual(variants, {
    claude: [
      { id: "none", settings: { thinking: { type: "disabled" } } },
      { id: "low", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "low" } },
      { id: "high", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "high" } },
    ],
    gpt: [
      { id: "low", settings: { reasoningEffort: "low" } },
      { id: "medium", settings: { reasoningEffort: "medium" } },
    ],
    plain: [],
  });
  stop();
});

void test("a listed model's images, output limit and price reach OpenCode; unknown ones keep hep's defaults", () => {
  const base = { id: "m", name: "m", contextLength: 200_000, endpointTypes: [], reasoningLevels: [], reasoning: false } as const;
  const model = (facts: Partial<GatewayModel>) => openCodeModel(testGateway, { ...base, wire: "openai-completions", ...facts });
  const known = model({ images: true, maxOutputTokens: 64_000, cost: { input: 3, output: 15, cacheRead: 0.3, cacheWrite: 3.75 } });

  assert.deepEqual(known.capabilities.input, ["text", "image"]);
  // The model writes 64,000, but a cancelled request can be charged its whole limit.
  assert.deepEqual(known.limit, { context: 200_000, output: 32_000 });
  assert.equal(model({ maxOutputTokens: 8000 }).limit.output, 8000);
  assert.deepEqual(known.cost, [{ input: 3, output: 15, cache: { read: 0.3, write: 3.75 } }]);

  assert.deepEqual(model({ images: false }).capabilities.input, ["text"]);

  const unknown = model({});
  assert.deepEqual(unknown.capabilities.input, ["text"]);
  assert.deepEqual(unknown.limit, { context: 200_000, output: 16_384 });
  assert.deepEqual(unknown.cost, []);
});

void test("Messages variants follow OpenCode 2.1.3's own per-model thinking rule", () => {
  const variants = (id: string, levels: string[]) =>
    openCodeModel(testGateway, {
      id,
      name: id,
      contextLength: 200_000,
      endpointTypes: ["anthropic"],
      reasoningLevels: levels,
      wire: "anthropic-messages",
      reasoning: true,
    }).variants;
  const effort = ["low", "high"];

  // Opus 4.5: manual thinking with a budget, plus the effort.
  assert.deepEqual(variants("claude-opus-4.5", effort), [
    { id: "low", settings: { thinking: { type: "enabled", budgetTokens: 16_000 }, effort: "low" } },
    { id: "high", settings: { thinking: { type: "enabled", budgetTokens: 16_000 }, effort: "high" } },
  ]);
  // Other manual-thinking models (3.7, 4.x before 4.6): budget variants only.
  for (const id of ["anthropic/claude-sonnet-4.5", "claude-3-7-sonnet", "claude-haiku-4-5"]) {
    assert.deepEqual(
      variants(id, effort),
      [
        { id: "high", settings: { thinking: { type: "enabled", budgetTokens: 8192 } } },
        { id: "max", settings: { thinking: { type: "enabled", budgetTokens: 16_383 } } },
      ],
      id,
    );
  }
  // Sonnet 4.6: adaptive thinking with the effort; none disables it.
  assert.deepEqual(variants("claude-sonnet-4.6", ["none", "high"]), [
    { id: "none", settings: { thinking: { type: "disabled" } } },
    { id: "high", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "high" } },
  ]);
  // Opus and Sonnet 5.5 refuse disabled thinking: no "none".
  for (const id of ["claude-opus-5.5", "claude-sonnet-5-5"]) {
    assert.deepEqual(
      variants(id, ["none", "high"]),
      [{ id: "high", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "high" } }],
      id,
    );
  }
  // Models that always think have no "none".
  assert.deepEqual(variants("claude-mythos-1", ["none", "high"]), [
    { id: "high", settings: { thinking: { type: "adaptive", display: "summarized" }, effort: "high" } },
  ]);
});
