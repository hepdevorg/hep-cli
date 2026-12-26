import assert from "node:assert/strict";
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
  tempDir,
  testProfile,
  wholeListing,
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
  /** OpenCode's storage for the plugin; two processes share one. */
  storage = new Map<string, unknown>();
  version = "2.5.1";
  readonly labels = new Map<string, string>();
  /** Accounts whose access token is due: resolving one refreshes it first, through the plugin. */
  readonly due = new Set<string>();
  readonly statuses = new Map<string, string>();
  /** The models of past sessions, as provider/model. */
  sessions: string[] = [];
  responseHook: ((event: { request: Request; response: Response }) => Promise<void> | void) | undefined;
  /** What the plugin answers to others, as id/method. */
  readonly rpc = new Map<string, () => Promise<unknown>>();
  /** An OpenCode that refuses to register such methods. */
  rpcRefused = false;
  private providerTransform: ((editor: ProviderEditor) => void) | undefined;
  private readonly reloadWaiters: { count: number; resolve: () => void }[] = [];
  private readonly events: { type: string; data: object }[] = [];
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

  emit(type: string, data: object = {}): void {
    this.events.push({ type, data });
    this.wake?.();
  }

  /** Removes an account as OpenCode does, which then activates the newest one left. */
  remove(id: string): void {
    this.credentials.delete(id);
    if (this.active === id) this.active = [...this.credentials.keys()].at(-1);
    this.emit("credential.updated", { integrationID: "hep-qa", credentialID: id });
  }

  connection(id: string): Connection {
    return { type: "credential", id, label: this.labels.get(id) ?? "hepos Gateway (QA)", method: "oauth" };
  }

  private async resolve(connection: Connection): Promise<Credential.Value | undefined> {
    if (connection.type !== "credential") return undefined;

    const value = this.credentials.get(connection.id);
    const [method] = this.methods;

    if (value?.type !== "oauth" || !this.due.has(connection.id) || !("authorize" in method) || !method.refresh) return value;

    let next: Credential.OAuth;

    try {
      next = await method.refresh(value);
    } catch (cause) {
      throw new Error("Integration.Authorization", { cause });
    }

    this.due.delete(connection.id);
    this.credentials.set(connection.id, next);

    return next;
  }

  readonly ctx = {
    app: {
      name: "opencode",
      channel: "latest",
      version: "",
    },
    storage: {
      get: (key: string) => Promise.resolve(this.storage.get(key)),
      set: (key: string, value: unknown) => {
        this.storage.set(key, value);

        return Promise.resolve();
      },
      remove: (key: string) => {
        this.storage.delete(key);

        return Promise.resolve();
      },
      scan: ({ prefix }: { prefix: string }) =>
        Promise.resolve({ entries: [...this.storage].filter(([key]) => key.startsWith(prefix)).map(([key, value]) => ({ key, value })) }),
    },
    session: {
      list: () =>
        Promise.resolve({
          data: this.sessions.map((used) => {
            const [providerID, id] = used.split("/");

            return { model: { providerID, id } };
          }),
        }),
      hook: (_name: string, callback: (event: { request: Request; response: Response }) => Promise<void> | void) => {
        this.responseHook = callback;

        return Promise.resolve({ dispose: () => Promise.resolve() });
      },
    },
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
        // The active one first, as OpenCode lists them.
        const ids = [...this.credentials.keys()]
          .filter((id) => !this.hiddenOnce.has(id))
          .toSorted((a, b) => Number(b === this.active) - Number(a === this.active));

        this.hiddenOnce.clear();

        return Promise.resolve({ data: { connections: ids.map((id) => this.connection(id)) } });
      },
      connection: {
        active: () => {
          this.actives += 1;

          return Promise.resolve(this.active === undefined ? undefined : this.connection(this.active));
        },
        resolve: (connection: Connection) => this.resolve(connection),
        status: ({ connection, status }: { connection: Connection; status?: { status: string } }) => {
          const id = connection.type === "credential" ? connection.id : connection.name;

          if (status === undefined) this.statuses.delete(id);
          else this.statuses.set(id, status.status);

          return Promise.resolve();
        },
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
    rpc: {
      register: ({ id }: { id: string }, handlers: Record<string, () => Promise<unknown>>) => {
        if (this.rpcRefused) return Promise.reject(new Error("no rpc"));

        for (const [name, handler] of Object.entries(handlers)) this.rpc.set(`${id}/${name}`, handler);

        return Promise.resolve({ dispose: () => Promise.resolve() });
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

  private async *stream(signal?: AbortSignal): AsyncGenerator<{ type: string; data: object }> {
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
  host.ctx.app.version = host.version;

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
  const statusFile = join(await tempDir("hepos-status-"), "opencode-qa.json");

  signIn(host, "cred_1", "user_a");

  const { fake, client, stop } = await start(host, statusFile);

  assert.equal(host.inventories.length, 1);

  const [inventory] = host.inventories;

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

void test("a new session lists the models again once the list is old, and not after a refused sign-in", async (t) => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");

  const { fake, stop } = await start(host);
  const listings = () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length;
  const began = Date.now();
  let minutes = 0;

  t.mock.method(Date, "now", () => began + minutes * 60_000);

  minutes = 29;
  host.emit("session.created");
  await until(() => false, 20);
  assert.equal(listings(), 1);

  minutes = 31;
  fake.models = { status: 401, body: {} };
  host.emit("session.created");
  await until(() => listings() === 2);
  await until(() => false, 20);

  // Only signing in again helps now, which is an event of its own.
  minutes = 90;
  host.emit("session.created");
  await until(() => false, 20);
  assert.equal(listings(), 2);
  stop();
});

void test("OpenCode lists each model once, also from the whole listing", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");

  const { fake, stop } = await start(host);

  fake.models = wholeListing;
  await defined(host.rpc.get("hepos.gateway.hep-qa/list"))();
  assert.deepEqual(offered(host).toSorted(), ["claude-opus-5.5", "gpt-5.5"]);
  stop();
});

void test("the panel gets a new list when it asks, once for all who ask meanwhile, and an answer also when that fails", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");

  const { fake, stop } = await start(host);
  const listings = () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length;
  const ask = defined(host.rpc.get("hepos.gateway.hep-qa/list"));

  fake.models = listAnswer("claude-opus-5.5", "added-today");
  assert.deepEqual(await ask(), {});
  // It answers when the models are there, not before.
  assert.deepEqual(offered(host).toSorted(), ["added-today", "claude-opus-5.5"]);
  assert.equal(listings(), 2);

  await Promise.all([ask(), ask(), ask()]);
  assert.equal(listings(), 4, "the one under way and one more");

  fake.models = { status: 500, body: {} };
  assert.deepEqual(await ask(), {});
  assert.ok(offered(host).includes("added-today"));
  assert.equal(host.credentials.size, 1);
  assert.equal(revoked(fake).length, 0);
  stop();
});

void test("an OpenCode without such methods still signs in and lists the models", async () => {
  const host = new Host();

  host.rpcRefused = true;
  signIn(host, "cred_1", "user_a");

  const { stop } = await start(host);

  assert.equal(host.inventories.length, 1);
  stop();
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
    const statusFile = join(await tempDir("hepos-status-"), "opencode-qa.json");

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

  const variants = Object.fromEntries(
    host.inventories[0].models
      .filter((model: Model.Info) => model.status === "active")
      .map((model: Model.Info) => [model.id, model.variants]),
  );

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

/** The model IDs OpenCode lists in its picker now: none without an account, as it hides the provider then. */
const offered = (host: Host) => {
  const models = host.active === undefined ? [] : host.inventories.flatMap((added) => added.models);

  // One bound to a connection would vanish when another account becomes active.
  assert.ok(host.inventories.every((added) => added.sourceConnection === undefined));

  return models.filter((model: Model.Info) => model.status === "active").map((model: Model.Info) => model.id as string);
};

/** What the composer says for a chosen model; undefined when OpenCode would choose another one, of any provider. */
const composer = (host: Host, id: string) =>
  host.active === undefined
    ? undefined
    : host.inventories.flatMap((added) => added.models).find((model: Model.Info) => model.id === id)?.name;

const listAnswer = (...ids: string[]) => ({ status: 200, body: { data: ids.map((id) => ({ id })) } });

/** The refresh tokens revoked so far. */
const revoked = (fake: FakeService) =>
  fake.calls.filter((call) => call.url.pathname === "/oauth/revoke").map((call) => call.form.get("token"));

/** A plugin on fake, in a process of its own; it waits for nothing. */
function plugOn(host: Host, fake: FakeService, options: SetupOptions = {}, statusFile?: string) {
  const clock = fakeClock();
  const client = createGateway(testProfile({ harness: "opencode", client_id: "hepg-opencode", status_file: statusFile }), {
    ...headless,
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
  });

  return plug(host, client, { wait: () => Promise.resolve(), retry: () => new Promise(() => undefined), ...options });
}

void test("the kept list is offered at start, before the gateway answers and when it refuses", { timeout: 4000 }, async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);

  const kept = offered(host);

  assert.deepEqual(kept, ["claude-opus-5.5", "gpt-5.5"]);

  // The next start: the gateway hangs, then refuses, then lists something else.
  for (const answer of [
    { hold: new Promise<void>(() => undefined), models: fake.models },
    { hold: undefined, models: { status: 403, body: {} } },
    { hold: undefined, models: { status: 500, body: {} } },
  ]) {
    const next = new Host();

    next.storage = host.storage;
    signIn(next, "cred_1", "user_a");
    fake.holdModels = answer.hold;
    fake.models = answer.models;
    await plugOn(next, fake);
    await until(() => false, 20);
    assert.deepEqual(offered(next), kept);
  }

  const last = new Host();

  last.storage = host.storage;
  signIn(last, "cred_1", "user_a");
  fake.models = listAnswer("new");
  await plugOn(last, fake);
  await until(() => offered(last).includes("new"));
  assert.deepEqual(offered(last), ["new"]);
});

void test("a start with nothing kept offers the hepos models of past sessions, until the gateway lists", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listed = fake.models;

  signIn(host, "cred_1", "user_a");
  host.sessions = ["hep-qa/claude-opus-5.5", "other/small", "hep-qa/claude-opus-5.5", "hep-qa/bad id"];
  fake.models = { status: 500, body: {} };

  const { release } = await retrying(host, fake);

  assert.deepEqual(offered(host), ["claude-opus-5.5"]);
  // Not a list: the next start does not take it for one.
  assert.equal(host.storage.size, 0);

  fake.models = listed;
  release();
  await until(() => offered(host).length === 2);
});

void test("a start with nothing kept waits for a gateway that hangs five seconds at most", async (t) => {
  const host = new Host();
  const fake = new FakeService();
  let started = false;

  t.mock.timers.enable({ apis: ["setTimeout"] });
  signIn(host, "cred_1", "user_a");
  host.sessions = ["hep-qa/claude-opus-5.5"];
  fake.holdModels = new Promise(() => undefined);

  const starting = plugOn(host, fake).then(() => {
    started = true;
  });

  await until(() => fake.calls.length === 1);
  await until(() => false, 20);
  t.mock.timers.tick(4999);
  await until(() => false, 20);
  assert.equal(started, false);
  t.mock.timers.tick(1);
  await starting;
  assert.deepEqual(offered(host), ["claude-opus-5.5"]);
});

// OpenCode goes on to another provider's model the moment the chosen one is
// not offered, so every step is checked, not only the end.
void test("the chosen model is offered at every moment while accounts change, their lists arrive or do not", async () => {
  const chosen = "claude-opus-5.5";
  const host = new Host();
  const fake = new FakeService();
  const names = new Set<string | undefined>();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  host.onReload = () => names.add(composer(host, chosen));

  // Signed in to a new account in another terminal; its list takes a while.
  const held = Promise.withResolvers<undefined>();

  fake.holdModels = held.promise;
  fake.models = listAnswer("only-b");
  signIn(host, "cred_2", "user_b");
  assert.equal(composer(host, chosen), "Claude Opus 5.5");
  host.emit("credential.switched", { credentialID: "cred_2" });
  await until(() => fake.calls.length === 2);
  await until(() => false, 20);
  assert.deepEqual(offered(host), ["claude-opus-5.5", "gpt-5.5"]);

  // It arrives without the chosen model, which says so and is no longer listed.
  held.resolve(undefined);
  await until(() => offered(host).includes("only-b"));
  assert.deepEqual(offered(host), ["only-b"]);
  assert.equal(composer(host, chosen), "Claude Opus 5.5 (unavailable)");

  // The next account's models cannot be listed at all, then the active account is removed.
  fake.models = { status: 500, body: {} };
  signIn(host, "cred_3", "user_c");
  host.emit("credential.switched", { credentialID: "cred_3" });
  await until(() => fake.calls.length === 3);
  await until(() => false, 20);
  assert.deepEqual(offered(host), ["only-b"]);
  host.remove("cred_3");
  await until(() => fake.calls.length >= 5);
  await until(() => false, 20);
  assert.ok(composer(host, chosen));
  assert.deepEqual([...names], ["Claude Opus 5.5 (unavailable)"]);
});

void test("a turn on another account or workspace than the list's asks for that one's list, once", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listings = () => fake.calls.filter((call) => call.url.pathname === "/v1/models").length;
  // What the active account's turn sends, answered by the gateway.
  const turn = async () => {
    const value = host.credentials.get(defined(host.active));

    assert.ok(value?.type === "oauth");
    await host.responseHook?.({
      request: new Request(`${gateway}/v1/messages`, { headers: { Authorization: `Bearer ${value.access}` } }),
      response: Response.json({}),
    });
    await until(() => false, 20);
  };

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  await turn();
  assert.equal(listings(), 1);

  // Another process made a new account the active one: no event here.
  fake.models = listAnswer("only-b");
  signIn(host, "cred_2", "user_b");
  await turn();
  assert.deepEqual(offered(host), ["only-b"]);

  // The same sign-in, its renewed token for another workspace.
  fake.models = listAnswer("elsewhere");
  host.credentials.set("cred_2", oauth(jwt({ sub: "user_b", wid: "ws_2", exp: 2_000_000_000 }), "rt-cred_2"));
  await turn();
  assert.deepEqual(offered(host), ["elsewhere"]);
  await turn();
  assert.equal(listings(), 3);

  // A list that cannot be fetched is the retry's business, not every turn's.
  fake.models = { status: 500, body: {} };
  signIn(host, "cred_3", "user_c");
  await turn();
  await turn();
  assert.equal(listings(), 4);
});

void test("a model that left the list since a session used it stays with hepos after a restart", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");
  host.sessions = ["hep-qa/gone", "hep-qa/gpt-5.5"];
  await plugOn(host, new FakeService());
  assert.deepEqual(offered(host), ["claude-opus-5.5", "gpt-5.5"]);
  assert.equal(composer(host, "gone"), "gone (unavailable)");
  assert.equal(composer(host, "gpt-5.5"), "GPT-5.5");
});

void test("signing in again after the last account was removed offers the models from before while the list is under way", async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  host.remove("cred_1");
  await until(() => host.inventories.length === 0);
  fake.holdModels = new Promise(() => undefined);
  signIn(host, "cred_2", "user_b");
  host.emit("credential.switched", { credentialID: "cred_2" });
  await until(() => offered(host).length === 2);
});

void test("a damaged kept list, or one from a newer hep, counts as none and is replaced", async () => {
  const good = new Host();

  signIn(good, "cred_1", "user_a");
  await plugOn(good, new FakeService());

  const [key, value] = defined([...good.storage].find(([name]) => name.startsWith("list:"))) as [string, { models: GatewayModel[] }];
  const [model] = value.models;
  const { reasoningLevels: _, ...short } = model;

  for (const damaged of [
    ...[null, {}, "x", short, { ...model, id: "bad id" }, { ...model, wire: "other" }, { ...model, contextLength: "1" }].map((entry) => ({
      version: 1,
      models: [model, entry],
    })),
    { version: 1, models: [{ ...model, cost: { input: 1 } }] },
    { version: 2, models: [model] },
    { version: 1, models: {} },
    [],
    "x",
  ]) {
    const host = new Host();
    const fake = new FakeService();

    host.storage = new Map(good.storage).set(key, damaged);
    signIn(host, "cred_1", "user_a");
    fake.models = listAnswer("new");
    await plugOn(host, fake);
    assert.deepEqual(offered(host), ["new"], JSON.stringify(damaged));
    assert.deepEqual(
      (host.storage.get(key) as { models: GatewayModel[] }).models.map(({ id }) => id),
      ["new"],
    );
  }
});

void test("an account's late list is neither offered nor kept as the next account's", async () => {
  const host = new Host();
  const fake = new FakeService();
  const held = Promise.withResolvers<undefined>();

  signIn(host, "cred_1", "user_a");
  fake.models = listAnswer("only-a");
  fake.holdModels = held.promise;

  const starting = plugOn(host, fake);

  await until(() => fake.calls.length === 1);
  fake.models = listAnswer("only-b");
  fake.holdModels = undefined;
  signIn(host, "cred_2", "user_b");
  host.emit("credential.switched", { credentialID: "cred_2" });
  // Without waiting for the first account's answer.
  await starting;
  assert.deepEqual(offered(host), ["only-b"]);

  held.resolve(undefined);
  await until(() => false, 20);
  assert.deepEqual(offered(host), ["only-b"]);

  // Another process, which last saw user_b, starts on each account in turn.
  fake.holdModels = new Promise(() => undefined);

  const other = new Host();

  other.storage = host.storage;
  signIn(other, "cred_1", "user_a");
  signIn(other, "cred_2", "user_b");
  await plugOn(other, fake);
  assert.deepEqual(offered(other), ["only-b"]);
  other.active = "cred_1";
  other.emit("credential.switched", { credentialID: "cred_1" });
  await until(() => false, 50);
  // They stand in for user_a's, and are not kept as such.
  assert.deepEqual(offered(other), ["only-b"]);
  assert.ok(![...other.storage.keys()].some((key) => key.includes("user_a")));
});

void test("signing in again to the same account and workspace starts on the kept list", { timeout: 10_000 }, async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  fake.models = { status: 500, body: {} };

  for (const [id, sub, expected] of [
    ["cred_2", "user_a", 2],
    // The first account is gone; the list is this one's by now.
    ["cred_2", "user_a", 2],
    ["cred_3", "user_b", 0],
  ] as const) {
    const next = new Host();

    next.storage = host.storage;
    signIn(next, id, sub);
    await plugOn(next, fake);
    assert.equal(offered(next).length, expected, sub);
    await until(() => false, 20);
  }
});

void test("what is kept holds no token, no list of a removed account, and no list too large", async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  signIn(host, "cred_2", "user_b");
  host.emit("credential.switched");
  await until(() => host.storage.size === 4);

  const written = JSON.stringify([...host.storage]);

  for (const value of host.credentials.values()) {
    assert.ok(value.type === "oauth" && !written.includes(value.access) && !written.includes(value.refresh));
  }

  host.remove("cred_1");
  await until(() => host.storage.size === 2);
  assert.ok(!JSON.stringify([...host.storage]).includes("user_a"));
  // The last one, too.
  host.remove("cred_2");
  await until(() => host.storage.size === 0);

  const other = new Host();

  signIn(other, "cred_1", "user_a");
  fake.models = listAnswer(...Array.from({ length: 6000 }, (_, i) => `${"m".repeat(100)}${String(i)}`));
  await plugOn(other, fake);
  assert.equal(offered(other).length, 6000);
  assert.equal(other.storage.size, 0);
});

void test("an empty list leaves a chosen model with hepos, marked", async () => {
  const host = new Host();
  const fake = new FakeService();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, fake);
  fake.models = listAnswer();
  host.emit("credential.updated");
  await until(() => offered(host).length === 0);
  assert.equal(composer(host, "claude-opus-5.5"), "Claude Opus 5.5 (unavailable)");
  // An empty list is not worth starting on.
  assert.ok(JSON.stringify([...host.storage]).includes("claude-opus-5.5"));
});

void test("an account is named after its person and workspace, and a second sign-in is told apart", async () => {
  const host = new Host();
  const { fake } = await start(host);
  const [method] = host.methods;

  assert.ok("authorize" in method && method.label);
  fake.approveAfter(0);

  for (const [id, label] of [
    ["cred_1", "ana@acme.test, workspace …ws_01"],
    ["cred_2", "ana@acme.test, workspace …ws_01 2"],
  ]) {
    const authorization = await method.authorize({});

    assert.ok(authorization.mode === "auto");

    const credential: Credential.OAuth = await authorization.callback;

    assert.equal(method.label(credential), label);
    host.credentials.set(id, credential);
    host.labels.set(id, label);
    host.active = id;
  }
});

void test("a sign-in that has ended shows on the account, and the turn names /connect", async () => {
  const host = new Host();
  const fake = new FakeService();
  const refreshes = () => fake.calls.filter((call) => call.form.get("grant_type") === "refresh_token").length;

  signIn(host, "cred_1", "user_a", "rt-dead");
  await plugOn(host, fake);
  assert.equal(host.statuses.size, 0);

  // A turn finds out: OpenCode refreshes the token for it.
  host.due.add("cred_1");

  const turn = () => host.ctx.integration.connection.resolve(host.connection("cred_1")).catch((error: unknown) => (error as Error).cause);
  const ended = /the sign-in has ended\. Run \/connect and choose hepos Gateway \(QA\) to sign in again/;

  assert.match(String(await turn()), ended);
  await until(() => host.statuses.get("cred_1") === "needs_auth");
  assert.equal(offered(host).length, 2);

  // The issuer is not asked again about a token it refused for good.
  assert.match(String(await turn()), ended);
  await until(() => false, 20);
  assert.equal(refreshes(), 1);

  // Signing in again: the new account is fine, the old one still is not.
  signIn(host, "cred_2", "user_a");
  host.emit("credential.switched");
  await until(() => offered(host).length === 2);
  assert.deepEqual([...host.statuses.keys()], ["cred_1"]);
});

void test("a gateway that refuses the sign-in (HTTP 401) marks the account until it lists again", async () => {
  const host = new Host();
  const fake = new FakeService();
  const listed = fake.models;

  signIn(host, "cred_1", "user_a");
  fake.models = { status: 401, body: {} };
  await plugOn(host, fake);
  assert.equal(host.statuses.get("cred_1"), "needs_auth");
  fake.models = listed;
  host.emit("credential.updated");
  await until(() => host.statuses.size === 0);
});

void test("removing an account that is not active ends its sign-in, without refreshing it before", async () => {
  const host = new Host();
  const fake = new FakeService();
  const statusFile = join(await tempDir("hepos-status-"), "opencode-qa.json");
  const [inactive, active] = [fake.issue(), fake.issue()].map((tokens) => String(tokens.refresh_token));

  signIn(host, "cred_1", "user_a", inactive);
  signIn(host, "cred_2", "user_b", active);
  // Both access tokens ran out while OpenCode was closed.
  host.due.add("cred_1").add("cred_2");
  await plugOn(host, fake, {}, statusFile);

  assert.deepEqual(
    fake.calls.filter((call) => call.form.get("grant_type") === "refresh_token").map((call) => call.form.get("refresh_token")),
    [active],
  );

  host.remove("cred_1");
  await until(() => revoked(fake).length === 1);
  assert.deepEqual(revoked(fake), [inactive]);
  await until(() => false, 50);
  assert.equal((await readStatus(statusFile)).subject, "user_01");
});

void test("stopping right after an account was removed still ends its sign-in, with a kept list too", { timeout: 10_000 }, async () => {
  const kept = new Host();

  signIn(kept, "cred_1", "user_a");
  await plugOn(kept, new FakeService());

  for (const id of ["cred_1", "cred_0"]) {
    const host = new Host();
    const fake = new FakeService();

    host.storage = new Map(kept.storage);
    signIn(host, "cred_0", "user_b", "rt-0");
    signIn(host, "cred_1", "user_a", "rt-1");
    fake.holdModels = new Promise(() => undefined);

    const stop = (await plugOn(host, fake)) as () => Promise<void>;

    // `opencode auth logout --standalone`: no event reaches the plugin.
    host.credentials.delete(id);
    await stop();
    assert.deepEqual(revoked(fake), [id.replace("cred_", "rt-")]);
  }
});

void test("the revoke hook ends any account's sign-in; only the last one leaves hep status signed out", async () => {
  const host = new Host();
  const fake = new FakeService();
  const statusFile = join(await tempDir("hepos-status-"), "opencode-qa.json");

  signIn(host, "cred_1", "user_a");
  signIn(host, "cred_2", "user_b");
  await plugOn(host, fake, {}, statusFile);

  const method = host.methods[0] as { revoke?: (credential: Credential.Value) => Promise<void> };

  assert.ok(method.revoke);

  for (const [id, signedIn] of [
    ["cred_1", true],
    ["cred_2", false],
  ] as const) {
    await method.revoke(defined(host.credentials.get(id)));
    assert.equal(revoked(fake).at(-1), `rt-${id}`);
    assert.equal((await readStatus(statusFile)).signed_in, signedIn);
    host.credentials.delete(id);
  }
});

void test("a browser sign-in takes the pasted address, and refuses another one without ending", async () => {
  const host = new Host();
  const { fake } = await start(host, undefined, undefined, desktop);
  const [method] = host.methods;

  assert.ok("authorize" in method);

  const authorization = (await method.authorize({})) as Awaited<ReturnType<typeof method.authorize>> & {
    submit?: (redirect: string) => Promise<void>;
  };

  assert.ok(authorization.mode === "auto" && authorization.submit);
  await assert.rejects(authorization.submit("http://127.0.0.1:1/callback?code=x&state=y"), /not this sign-in's callback/);
  await authorization.submit(fake.approve(authorization.url));
  assert.equal((await authorization.callback).refresh, "rt-secret-1");
});

void test("an OpenCode without a field to paste into (before 2.3) names the command that shows a code", async () => {
  for (const [version, named] of [
    ["2.1.3", true],
    ["2.2.7", true],
    ["2.3.0", false],
    ["2.10.0", false],
    ["3.0.0", false],
    ["local", false],
  ] as const) {
    const host = new Host();

    host.version = version;
    await start(host, undefined, undefined, desktop);

    const [method] = host.methods;

    assert.ok("authorize" in method);

    const { instructions } = await method.authorize({});

    assert.equal(instructions.includes("run `opencode auth login --standalone hep-qa` in this terminal"), named, version);
  }
});

void test("the newest of each small family is marked for session titles, and no other model", async () => {
  const host = new Host();
  const fake = new FakeService();
  const small = {
    "anthropic/claude-haiku-4.5": undefined,
    "claude-haiku-5.5": "claude-haiku",
    "claude-haiku-4-5-20251001": undefined,
    "gemini-3.5-flash": undefined,
    "gemini-3.8-flash": "gemini-flash",
    "gemini-3.8-flash-image": undefined,
    "google/gemini-3.5-flash-lite": "gemini-flash-lite",
    "gpt-5.6-luna": undefined,
    "gpt-6-luna": "gpt-luna",
    "gpt-6-luna-pro": undefined,
    "gpt-5.5": undefined,
    "claude-opus-5.5": undefined,
    "glm-5.3-flash": undefined,
  };

  signIn(host, "cred_1", "user_a");
  fake.models = listAnswer(...Object.keys(small));
  await plugOn(host, fake);

  const families = Object.fromEntries(host.inventories[0].models.map((model: Model.Info) => [model.id, model.family]));

  assert.deepEqual(families, small);
});

void test("a refused turn says it is hepos' and what to do; other answers pass unchanged", async () => {
  const host = new Host();

  signIn(host, "cred_1", "user_a");
  await plugOn(host, new FakeService());

  const answer = async (status: number, body: object) => {
    const event = { request: new Request(`${gateway}/v1/messages`), response: Response.json(body, { status }) };

    await host.responseHook?.(event);
    assert.equal(event.response.status, status);

    return (await event.response.json()) as { detail?: string; code?: string };
  };
  const refusal = async (status: number, detail: string, code?: string) => (await answer(status, { detail, code })).detail;

  assert.equal(
    await refusal(401, "invalid or expired credential"),
    "hepos Gateway (QA): invalid or expired credential. Run /connect and choose hepos Gateway (QA) to sign in again",
  );
  assert.equal(
    await refusal(403, "the product is off."),
    "hepos Gateway (QA): the product is off. Choose another model with /models, or ask a workspace admin",
  );
  assert.equal(await refusal(404, "model not found"), "hepos Gateway (QA): model not found. Choose another model with /models");
  // It explains itself, and keeps its code.
  assert.deepEqual(await answer(403, { detail: "reconnect it", code: "provider_reauthorization_required" }), {
    detail: "hepos Gateway (QA): reconnect it",
    code: "provider_reauthorization_required",
  });
  assert.equal(await refusal(400, "context too long"), "context too long");
  assert.deepEqual(await answer(403, { error: { message: "x" } }), { error: { message: "x" } });
});
