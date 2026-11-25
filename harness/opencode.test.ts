import assert from "node:assert/strict";
import { mkdtemp, readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";

import type { Credential, Model, Plugin } from "@opencode/plugin";

import { createGateway } from "./gateway.ts";
import { setup } from "./opencode.ts";
import { FakeService, fakeClock, gateway, install, issuer, testProfile } from "./testkit.ts";

type IntegrationEditor = Parameters<Parameters<Plugin.Context["integration"]["transform"]>[0]>[0];
type ProviderEditor = Parameters<Parameters<Plugin.Context["provider"]["transform"]>[0]>[0];
type Registration = Parameters<IntegrationEditor["method"]["update"]>[0];
type Added = Parameters<ProviderEditor["add"]>[0];
type Connection = Added["sourceConnection"];

/** A fake OpenCode host: one integration store, one provider store, an event stream. */
class Host {
  readonly integrations = new Map<string, string>();
  readonly methods: Registration[] = [];
  inventories: Added[] = [];
  reloads = 0;
  actives = 0;
  connection: Connection = undefined;
  credential: Credential.Value | undefined;
  private providerTransform: ((editor: ProviderEditor) => void) | undefined;
  private readonly reloadWaiters: { count: number; resolve: () => void }[] = [];

  /** Resolves once the plugin has reloaded providers `count` times in all. */
  reloaded(count: number): Promise<void> {
    const { promise, resolve } = Promise.withResolvers<void>();

    this.reloadWaiters.push({ count, resolve });
    this.settleWaiters();

    return promise;
  }

  private settleWaiters(): void {
    for (const waiter of this.reloadWaiters.filter((candidate) => candidate.count <= this.reloads)) {
      this.reloadWaiters.splice(this.reloadWaiters.indexOf(waiter), 1);
      waiter.resolve();
    }
  }
  private readonly events: { type: string }[] = [];
  private wake: (() => void) | undefined;

  emit(type: string): void {
    this.events.push({ type });
    this.wake?.();
  }

  readonly ctx = {
    integration: {
      transform: async (callback: (editor: IntegrationEditor) => void) => {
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

        return { dispose: async () => undefined };
      },
      connection: {
        active: async () => {
          this.actives += 1;

          return this.connection;
        },
        resolve: async () => this.credential,
      },
    },
    provider: {
      transform: async (callback: (editor: ProviderEditor) => void) => {
        this.providerTransform = callback;
        this.replay();

        return { dispose: async () => undefined };
      },
      reload: async () => {
        this.reloads += 1;
        this.replay();
        this.settleWaiters();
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

  private async *stream(signal?: AbortSignal): AsyncGenerator<{ type: string }> {
    while (!signal?.aborted) {
      const event = this.events.shift();

      if (event !== undefined) {
        yield event;
        continue;
      }

      const { promise, resolve } = Promise.withResolvers<void>();

      this.wake = resolve;
      signal?.addEventListener("abort", () => resolve(), { once: true });
      await promise;
    }
  }
}

const connection = { type: "credential", id: "cred_1", label: "hepos Gateway (QA)", method: "oauth" } as Connection;
const oauth = (access: string) =>
  ({ type: "oauth", methodID: "device", access, refresh: "r", expires: 0 }) as Credential.Value;

// until runs event-loop turns (no wall-clock wait) until condition holds, or
// `turns` have passed when it never does.
async function until(condition: () => boolean, turns = 1000) {
  for (let i = 0; i < turns && !condition(); i += 1) await new Promise((resolve) => setImmediate(resolve));

  if (turns === 1000) assert.ok(condition(), "condition never held");
}

function start(host: Host, statusFile?: string) {
  const fake = new FakeService();
  const clock = fakeClock();
  const profile = testProfile({ harness: "opencode", client_id: "hepg-opencode", status_file: statusFile });
  const client = createGateway(profile, {
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
    hostname: () => "box",
  });

  return { fake, cleanup: setup(host.ctx as unknown as Plugin.Context, client) };
}

test("the installed plugin is the object Plugin.define returns", async () => {
  const dir = await install("opencode.ts", testProfile({ harness: "opencode", client_id: "hepg-opencode" }));
  // Loads the installed copy, as OpenCode does, so profile.json is read beside it.
  const { default: plugin } = (await import(pathToFileURL(join(dir, "index.ts")).href)) as { default: Plugin.Plugin };

  assert.equal(plugin.id, "hepos.gateway");
  assert.equal(typeof plugin.setup, "function");
});

test("the device method signs in and refreshes with rotation", async () => {
  const host = new Host();
  const { fake, cleanup } = start(host);
  const stop = await cleanup;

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
  assert.ok(authorization.mode === "auto");

  const credential = await authorization.callback;

  assert.equal(credential.type, "oauth");
  assert.equal(credential.methodID, "device");
  assert.equal(credential.refresh, "rt-secret-1");
  assert.equal(fake.calls.find((call) => call.url.pathname.endsWith("/device_authorization"))?.form.get("client_id"), "hepg-opencode");

  const refreshed = await method.refresh(credential);

  assert.equal(refreshed.refresh, "rt-secret-2");
  assert.equal(refreshed.methodID, "device");
  stop();
});

test("the provider lists the active connection's models and follows credential changes", async () => {
  const host = new Host();

  host.connection = connection;
  host.credential = oauth("access-1");

  const statusFile = join(await mkdtemp(join(tmpdir(), "hepos-status-")), "opencode-qa.json");
  const { fake, cleanup } = start(host, statusFile);
  const stop = await cleanup;

  assert.equal(host.inventories.length, 1);

  const [inventory] = host.inventories;

  assert.equal(inventory.sourceConnection, connection);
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
  assert.equal(fake.calls.at(-1)?.headers.get("authorization"), "Bearer access-1");
  assert.equal(fake.calls.at(-1)?.headers.get("x-harness-id"), "opencode");

  // Signing out (or switching away) drops the inventory.
  const reloads = host.reloads;

  host.connection = undefined;
  host.credential = undefined;
  host.emit("credential.switched");
  await host.reloaded(reloads + 1);
  assert.equal(host.inventories.length, 0);
  assert.equal(JSON.parse(await readFile(statusFile, "utf8")).signed_in, false);

  // Other events are ignored: only the credential event after it syncs.
  const actives = host.actives;

  host.emit("session.updated");
  host.connection = connection;
  host.credential = oauth("access-1");
  host.emit("credential.updated");
  await host.reloaded(reloads + 2);
  assert.equal(host.actives, actives + 1);

  // Signing in again lists the new connection's models with its token.
  const second = { ...connection, id: "cred_2" } as Connection;

  host.connection = second;
  host.credential = oauth("access-2");
  host.emit("credential.switched");
  await host.reloaded(reloads + 3);
  assert.equal(host.inventories[0]?.sourceConnection, second);
  assert.equal(fake.calls.at(-1)?.headers.get("authorization"), "Bearer access-2");
  stop();
});

test("a failed listing keeps the previous inventory", async () => {
  const host = new Host();

  host.connection = connection;
  host.credential = oauth("access-1");

  const { fake, cleanup } = start(host);
  const stop = await cleanup;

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
