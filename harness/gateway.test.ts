import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { request as httpRequest, Server } from "node:http";
import { connect, Server as NetServer } from "node:net";
import { mkdir, readFile, readdir, stat, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { describe, test } from "node:test";

import {
  browserSignIn,
  checkProfile,
  createGateway,
  decodeClaims,
  deviceName,
  finishBrowserLogin,
  GatewayError,
  harnessView,
  hostTokens,
  loadProfile,
  refreshLeadMs,
  type Status,
} from "./gateway.ts";
import { desktop, FakeService, fakeClock, gateway, headless, issuer, jwt, listeners, readStatus, tempDir, testProfile } from "./testkit.ts";

const longHost = `  ${"h".repeat(70)}  `;

function setup(overrides: Parameters<typeof testProfile>[0] = {}) {
  const fake = new FakeService();
  const clock = fakeClock();
  const client = createGateway(testProfile(overrides), {
    fetch: fake.fetch,
    now: clock.now,
    sleep: clock.sleep,
    hostname: () => longHost,
  });

  return { fake, clock, client };
}

function statusDir() {
  return tempDir("hepos-status-");
}

async function rejects(promise: Promise<unknown>, code: string): Promise<GatewayError> {
  try {
    await promise;
  } catch (error) {
    assert.ok(error instanceof GatewayError, `expected a GatewayError, got ${String(error)}`);
    assert.equal(error.code, code, error.message);

    return error;
  }

  assert.fail(`expected a ${code} failure`);
}

function assertNoSecret(fake: FakeService, text: string) {
  for (const secret of fake.secrets) assert.ok(!text.includes(secret), `leaked a token: ${text}`);
}

void describe("device grant", () => {
  void test("signs in after authorization_pending and stores no token in the status file", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "sessions", "omp-qa.json");
    const { fake, clock, client } = setup({ status_file: statusFile });

    fake.approveAfter(1);

    const device = await client.startDeviceLogin();

    assert.equal(device.userCode, "ABCD-EFGH");
    assert.equal(device.verificationUri, `${issuer}/device`);
    assert.equal(device.verificationUriComplete, `${issuer}/device?user_code=ABCD-EFGH`);
    assert.equal(device.intervalSeconds, 5);
    assert.equal(device.expiresInSeconds, 600);

    const start = clock.now();
    const tokens = await device.complete();

    assert.equal(tokens.refresh, "rt-secret-1");
    assert.equal(decodeClaims(tokens.access).sub, "user_01");
    assert.deepEqual(clock.waits, [5000, 5000]);
    // Tokens carry the access token's real expiry (the fake's exp claim, the
    // shorter of it and expires_in); adapters shift it per host.
    assert.equal(tokens.expires, 1_700_000_900_000);

    const authorization = fake.calls.find((call) => call.url.pathname === "/oauth/device_authorization");

    assert.ok(authorization);
    assert.equal(authorization.method, "POST");
    assert.equal(authorization.form.get("client_id"), "hepg-omp");
    assert.equal(authorization.form.get("scope"), "openid profile email");
    assert.equal(authorization.form.get("resource"), "hepg-data");
    assert.equal(authorization.form.get("hep_device_name"), "h".repeat(64));

    const polls = fake.calls.filter((call) => call.url.pathname === "/oauth/token");

    assert.equal(polls.length, 2);

    for (const poll of polls) {
      assert.equal(poll.form.get("grant_type"), "urn:ietf:params:oauth:grant-type:device_code");
      assert.equal(poll.form.get("device_code"), "device-code-secret");
      assert.equal(poll.form.get("client_id"), "hepg-omp");
    }

    await client.statusWritten();

    const text = await readFile(statusFile, "utf8");
    const status = JSON.parse(text) as Status;

    assertNoSecret(fake, text);
    assert.deepEqual(status, {
      version: 1,
      signed_in: true,
      subject: "user_01",
      workspace: "ws_01",
      client_id: "hepg-omp",
      session_expires_hint: null,
      access_expires_at: new Date(1_700_000_900_000).toISOString(),
      updated_at: new Date(start + 10_000).toISOString(),
      models: null,
    });
    assert.equal((await stat(statusFile)).mode & 0o777, 0o600);
    assert.equal((await stat(join(dir, "sessions"))).mode & 0o777, 0o700);
    assert.deepEqual(await readdir(join(dir, "sessions")), ["omp-qa.json"]);
  });

  void test("slow_down adds five seconds to every later poll", async () => {
    const { fake, clock, client } = setup();

    fake.polls = [
      { status: 400, body: { error: "slow_down" } },
      { status: 400, body: { error: "authorization_pending" } },
      { status: 200, body: "issue" },
    ];

    await (await client.startDeviceLogin()).complete();

    assert.deepEqual(clock.waits, [5000, 10000, 10000]);
  });

  void test("polls every five seconds when the issuer names no interval", async () => {
    const { fake, clock, client } = setup();

    fake.device = { status: 200, body: { ...(fake.device.body as object), interval: undefined } };
    fake.approveAfter(0);

    await (await client.startDeviceLogin()).complete();

    assert.deepEqual(clock.waits, [5000]);
  });

  void test("access_denied fails the sign-in", async () => {
    const { fake, client } = setup();

    fake.polls = [{ status: 400, body: { error: "access_denied" } }];

    await rejects((await client.startDeviceLogin()).complete(), "denied");
  });

  void test("expired_token fails the sign-in", async () => {
    const { fake, client } = setup();

    fake.polls = [{ status: 400, body: { error: "expired_token" } }];

    await rejects((await client.startDeviceLogin()).complete(), "expired");
  });

  void test("stops polling once the code has expired", async () => {
    const { fake, clock, client } = setup();
    const device = await client.startDeviceLogin();

    clock.advance(600_000);
    await rejects(device.complete(), "expired");
    assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/token").length, 0);
  });

  void test("an aborted sign-in stops polling", async () => {
    const { fake, client } = setup();
    const device = await client.startDeviceLogin();
    const controller = new AbortController();
    const pending = device.complete(controller.signal);

    controller.abort();
    await rejects(pending, "cancelled");

    const polls = fake.calls.filter((call) => call.url.pathname === "/oauth/token").length;

    assert.ok(polls <= 1, `polled ${String(polls)} times after abort`);
  });

  void test("an unknown error fails without echoing the answer", async () => {
    const { fake, client } = setup();

    fake.polls = [{ status: 400, body: { error: "invalid_client", error_description: "device-code-secret" } }];

    const error = await rejects((await client.startDeviceLogin()).complete(), "http");

    assert.match(error.message, /invalid_client/);
    assertNoSecret(fake, error.message);
  });

  void test("a device answer without a code is refused", async () => {
    const { fake, client } = setup();

    fake.device = { status: 200, body: { verification_uri: `${issuer}/device`, expires_in: 600 } };

    await rejects(client.startDeviceLogin(), "protocol");
  });

  void test("neither the wait nor the poll outlives the code", async () => {
    const { fake, clock, client } = setup();

    fake.device = { status: 200, body: { ...(fake.device.body as object), expires_in: 12 } };
    fake.polls = [
      { status: 400, body: { error: "slow_down" } },
      { status: 400, body: { error: "authorization_pending" } },
    ];

    const device = await client.startDeviceLogin();
    const start = clock.now();

    await rejects(device.complete(), "expired");
    assert.deepEqual(clock.waits, [5000, 7000]);
    assert.equal(clock.now() - start, 12_000);
    assert.equal(fake.calls.filter((call) => call.url.pathname === "/oauth/token").length, 1);
  });

  void test("the polling interval is held to 1-60 s", async () => {
    for (const [interval, wait] of [
      [0.01, 1000],
      [600, 60_000],
    ]) {
      const { fake, clock, client } = setup();

      fake.device = { status: 200, body: { ...(fake.device.body as object), interval } };
      fake.approveAfter(0);
      await (await client.startDeviceLogin()).complete();
      assert.deepEqual(clock.waits, [wait], `interval ${String(interval)}`);
    }
  });

  void test("verification URIs off the issuer and malformed user codes are refused", async () => {
    const body = (fake: FakeService) => fake.device.body as object;

    for (const change of [
      { verification_uri: "https://evil.example/device" },
      { verification_uri_complete: "https://evil.example/device?user_code=ABCD-EFGH" },
      { user_code: "ABCD\u202eEFGH" },
      { user_code: "abcd-efgh\u001b[2J" },
      { user_code: "A".repeat(33) },
    ]) {
      const { fake, client } = setup();

      fake.device = { status: 200, body: { ...body(fake), ...change } };
      await rejects(client.startDeviceLogin(), "protocol");
    }
  });

  void test("the token lifetime is the shorter of expires_in and exp, at most an hour", async () => {
    const cases: [Record<string, unknown>, number][] = [
      [{ expires_in: 7200 }, 3_600_000],
      [{ expires_in: 900, exp: 1_700_000_000 + 10 + 300 }, 300_000],
      [{ expires_in: 300, exp: 1_700_000_000 + 10 + 900 }, 300_000],
      // An exp already past (clock skew) is ignored.
      [{ expires_in: 900, exp: 1_600_000_000 }, 900_000],
    ];

    for (const [answer, lifetime] of cases) {
      const { fake, clock, client } = setup();
      const access = jwt({ sub: "u", exp: answer.exp });

      fake.device = { status: 200, body: { ...(fake.device.body as object), interval: 10 } };
      fake.polls = [
        { status: 200, body: { access_token: access, token_type: "Bearer", refresh_token: "rt", expires_in: answer.expires_in } },
      ];

      const tokens = await (await client.startDeviceLogin()).complete();

      assert.equal(tokens.expires - clock.now(), lifetime, JSON.stringify(answer));
    }
  });

  void test("a FIFO at the status path does not stall sign-in", { timeout: 10_000 }, async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");

    execFileSync("mkfifo", [statusFile]);

    const { fake, client } = setup({ status_file: statusFile });

    fake.approveAfter(0);

    const tokens = await (await client.startDeviceLogin()).complete();

    assert.equal(tokens.refresh, "rt-secret-1");
    await client.statusWritten();
    assert.equal((await readStatus(statusFile)).signed_in, true);
  });

  void test("a status file that cannot be replaced leaves no temporary file", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");

    await mkdir(statusFile);

    const { fake, client } = setup({ status_file: statusFile });

    fake.approveAfter(0);
    await (await client.startDeviceLogin()).complete();
    await client.statusWritten();
    assert.deepEqual(await readdir(dir), ["omp-qa.json"]);
  });

  void test("names and claims reach terminals and the status file without control characters", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");
    const { fake, client } = setup({ status_file: statusFile });
    const access = jwt({ sub: "user\u001b[31m\u202e01", wid: "w".repeat(300), exp: 1_700_001_000 });

    fake.approveAfter(0);
    fake.polls = [{ status: 200, body: { access_token: access, token_type: "Bearer", refresh_token: "rt", expires_in: 900 } }];
    await (await client.startDeviceLogin()).complete();
    await client.statusWritten();

    const status = await readStatus(statusFile);

    assert.equal(status.subject, "user[31m01");
    assert.equal(status.workspace, "w".repeat(128));
    assert.deepEqual(
      harnessView([{ id: "m", model_slug: null, name: "Evil\u0007\u2066Name\u200f" }]).models.map((model) => model.name),
      ["EvilName"],
    );
  });
});

void test("hostTokens makes every harness refresh refreshLeadMs before the access token expires", () => {
  const now = 1_700_000_000_000;
  const tokens = { access: "a", refresh: "r", expires: now + 900_000 };

  for (const [skew, pastExpiry] of [
    [0, false],
    [60_000, false],
    [300_000, true],
  ] as const) {
    // The host refreshes `skew` before the expires it stores.
    assert.equal(hostTokens(tokens, skew, now, pastExpiry).expires - skew, tokens.expires - refreshLeadMs);
  }

  // Unless the host applies its skew on every use, expires never passes the token's.
  assert.equal(hostTokens(tokens, 300_000, now).expires, tokens.expires);
  assert.equal(hostTokens({ ...tokens, expires: now + 100_000 }, 60_000, now).expires, now + 100_000);

  // A token with less than twice the lead left refreshes half way.
  assert.equal(hostTokens({ ...tokens, expires: now + 60_000 }, 0, now).expires, now + 30_000);
  // Always whole milliseconds (OpenCode's expires is an integer).
  assert.ok(Number.isSafeInteger(hostTokens({ ...tokens, expires: now + 60_001 }, 300_000, now, true).expires));
});

void test("a sign-in cancelled before it starts never starts issuer discovery", async () => {
  const { fake, client } = setup();
  const aborted = new AbortController();

  aborted.abort();
  await rejects(client.startDeviceLogin(aborted.signal), "cancelled");
  assert.equal(fake.calls.length, 0);
});

void test("a cancelled sign-in does not cancel another one sharing issuer discovery", async () => {
  const { fake, client } = setup();
  const release = Promise.withResolvers<undefined>();

  fake.holdDiscovery = release.promise;

  const first = new AbortController();
  const cancelledAttempt = client.startDeviceLogin(first.signal);
  const second = client.startDeviceLogin();

  first.abort();
  await rejects(cancelledAttempt, "cancelled");
  release.resolve(undefined);
  assert.equal((await second).userCode, "ABCD-EFGH");
});

void describe("browser grant", () => {
  function browser(browserTimeoutMs?: number) {
    const fake = new FakeService();
    const clock = fakeClock();
    const client = createGateway(testProfile(), {
      ...desktop,
      fetch: fake.fetch,
      now: clock.now,
      sleep: clock.sleep,
      hostname: () => longHost,
      browserTimeoutMs,
    });

    return { fake, client };
  }

  // visit plays the browser landing on address: the page's status and text.
  async function visit(address: string): Promise<{ status: number; text: string; headers: Headers }> {
    const response = await fetch(address, { redirect: "manual" });

    return { status: response.status, text: await response.text(), headers: response.headers };
  }

  // redeeming waits until the issuer has been sent count codes; a browser visit that ends first never sent its own.
  async function redeeming(fake: FakeService, count: number, visit: Promise<unknown>): Promise<void> {
    const codes = () => fake.calls.filter((call) => call.form.get("grant_type") === "authorization_code").length;
    let ended = false;
    const end = () => {
      ended = true;
    };

    visit.then(end, end);

    while (codes() < count) {
      assert.ok(!ended, "the browser's visit ended before its code was redeemed");
      await new Promise((resolve) => setImmediate(resolve));
    }
  }

  void test("browserSignIn: a desktop browser, never over SSH, without a display or when the device grant is asked for", () => {
    assert.equal(browserSignIn({}, "darwin"), true);
    assert.equal(browserSignIn({}, "win32"), true);
    assert.equal(browserSignIn({ DISPLAY: ":0" }, "linux"), true);
    assert.equal(browserSignIn({ WAYLAND_DISPLAY: "wayland-0" }, "linux"), true);
    assert.equal(browserSignIn({ WSL_DISTRO_NAME: "Ubuntu" }, "linux"), true);
    assert.equal(browserSignIn({}, "linux"), false);
    assert.equal(browserSignIn({ DISPLAY: "" }, "freebsd"), false);
    assert.equal(browserSignIn({ SSH_CONNECTION: "10.0.0.2 50000 10.0.0.1 22" }, "darwin"), false);
    assert.equal(browserSignIn({ DISPLAY: ":0", SSH_TTY: "/dev/pts/1" }, "linux"), false);
    assert.equal(browserSignIn({ SSH_CLIENT: "10.0.0.2 50000 22" }, "win32"), false);
    assert.equal(browserSignIn({ HEPOS_GATEWAY_DEVICE_LOGIN: "1" }, "darwin"), false);
    assert.equal(browserSignIn({ HEPOS_GATEWAY_DEVICE_LOGIN: "0" }, "darwin"), true);
  });

  void test("signs in with PKCE S256 through a loopback callback on an ephemeral port, once", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const url = new URL(login.url);
    const query = url.searchParams;
    const redirect = new URL(login.redirectUri);

    assert.equal(`${url.origin}${url.pathname}`, `${issuer}/oauth/authorize`);
    assert.equal(query.get("response_type"), "code");
    assert.equal(query.get("client_id"), "hepg-omp");
    assert.equal(query.get("redirect_uri"), login.redirectUri);
    assert.equal(query.get("scope"), "openid profile email");
    assert.equal(query.get("resource"), "hepg-data");
    assert.equal(query.get("code_challenge_method"), "S256");
    assert.match(query.get("code_challenge") ?? "", /^[A-Za-z0-9_-]{43}$/);
    assert.match(query.get("state") ?? "", /^[A-Za-z0-9_-]{43}$/);
    assert.equal(query.get("hep_device_name"), "h".repeat(64));
    assert.equal(redirect.hostname, "127.0.0.1");
    assert.equal(redirect.pathname, "/callback");
    assert.ok(Number(redirect.port) > 0);

    const landed = await visit(fake.approve(login.url));

    assert.equal(landed.status, 200);
    assert.match(landed.text, /You are signed in to hepos Gateway \(QA\)/);
    assert.equal(landed.headers.get("cache-control"), "no-store");
    assert.equal(landed.headers.get("referrer-policy"), "no-referrer");
    assert.match(landed.headers.get("content-security-policy") ?? "", /default-src 'none'/);
    assertNoSecret(fake, landed.text);

    const tokens = await login.complete();
    const redeemed = fake.calls.find((call) => call.form.get("grant_type") === "authorization_code");

    assert.ok(tokens.access.length > 0 && tokens.refresh === "rt-secret-1");
    assert.equal(redeemed?.form.get("redirect_uri"), login.redirectUri);
    assert.equal(redeemed.form.get("client_id"), "hepg-omp");
    assert.equal(redeemed.form.get("resource"), "hepg-data");
    assert.equal(redeemed.redirect, "error");
    assert.equal(await listeners(), 0, "the callback still listens after the sign-in");

    // The verifier went only to the token endpoint.
    const verifier = redeemed.form.get("code_verifier") ?? "";

    assert.match(verifier, /^[A-Za-z0-9_-]{43}$/);
    assert.ok(!login.url.includes(verifier));
  });

  void test("a callback with another state is refused and the sign-in waits on", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const approved = new URL(fake.approve(login.url));
    const forged = new URL(approved);

    forged.searchParams.set("state", "attacker");

    const refused = await visit(forged.href);

    assert.equal(refused.status, 400);
    assert.match(refused.text, /not the one your terminal started/);
    assert.equal((await visit(login.redirectUri.replace("/callback", "/other"))).status, 404);
    assert.equal(fake.calls.filter((call) => call.form.get("grant_type") === "authorization_code").length, 0);

    assert.equal((await visit(approved.href)).status, 200);
    assert.equal((await login.complete()).refresh, "rt-secret-1");
  });

  void test("a callback for another Host is refused (no DNS rebinding)", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const approved = new URL(fake.approve(login.url));
    const status = await new Promise<number>((resolve, reject) => {
      const outgoing = httpRequest(
        { host: "127.0.0.1", port: approved.port, path: `${approved.pathname}${approved.search}`, headers: { Host: "evil.example" } },
        (response) => {
          response.resume();
          resolve(response.statusCode ?? 0);
        },
      );

      outgoing.on("error", reject);
      outgoing.end();
    });

    assert.equal(status, 400);
    assert.equal((await visit(approved.href)).status, 200);
    await login.complete();
  });

  void test("a sign-in stopped while its callback binds is refused and leaves nothing listening", async () => {
    const { client } = browser();
    const started = new AbortController();
    const bound = new Set<Server>();

    // The abort lands after listen() and before the bind is reported.
    Server.prototype.listen = function (this: Server, ...args: Parameters<Server["listen"]>) {
      bound.add(this);

      const result = NetServer.prototype.listen.apply(this, args);

      started.abort();

      return result;
    } as Server["listen"];

    try {
      await rejects(client.startBrowserLogin(started.signal), "cancelled");
    } finally {
      // http.Server inherits listen from net.Server: this restores it.
      Reflect.deleteProperty(Server.prototype, "listen");
    }

    assert.equal(bound.size, 1);
    await new Promise((resolve) => setImmediate(resolve));
    for (const server of bound) assert.equal(server.listening, false);
  });

  void test("a malformed request target is answered 400, never thrown", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const { port } = new URL(login.redirectUri);
    const answer = await new Promise<string>((resolve, reject) => {
      const socket = connect(Number(port), "127.0.0.1", () => {
        socket.write(`GET //[ HTTP/1.1\r\nHost: 127.0.0.1:${port}\r\nConnection: close\r\n\r\n`);
      });
      let text = "";

      socket.setEncoding("utf8");
      socket.on("data", (chunk: string) => {
        text += chunk;
      });
      socket.on("end", () => {
        resolve(text);
      });
      socket.on("error", reject);
    });

    assert.match(answer, /^HTTP\/1\.1 400 /);
    assert.equal((await visit(fake.approve(login.url))).status, 200);
    await login.complete();
  });

  for (const how of ["the sign-in's signal", "complete's signal", "its time limit"] as const) {
    void test(`stopped by ${how} while the code is redeemed: the tokens are revoked, the browser told`, async () => {
      const { fake, client } = browser(how === "its time limit" ? 300 : undefined);
      const release = Promise.withResolvers<undefined>();
      const started = new AbortController();
      const waiting = new AbortController();

      fake.holdCodes = release.promise;

      const login = await client.startBrowserLogin(started.signal);
      const done = login.complete(waiting.signal);

      done.catch(() => undefined);

      const landed = visit(fake.approve(login.url));

      await redeeming(fake, 1, landed);

      if (how === "the sign-in's signal") started.abort();
      if (how === "complete's signal") waiting.abort();

      await rejects(done, how === "its time limit" ? "expired" : "cancelled");
      release.resolve(undefined);

      const page = await landed;

      assert.equal(page.status, 400);
      assert.match(page.text, /stopped waiting/);
      assert.doesNotMatch(page.text, /You are signed in/);
      assert.equal(fake.revocations, 1);
      assert.equal(fake.calls.at(-1)?.form.get("token"), "rt-secret-1");
      assert.equal(await listeners(), 0);
    });
  }

  void test("a dropped browser sign-in tells hep status nothing: an earlier sign-in stays signed in", async () => {
    const statusFile = join(await statusDir(), "omp.json");
    const fake = new FakeService();
    const clock = fakeClock();
    const client = createGateway(testProfile({ status_file: statusFile }), {
      ...desktop,
      fetch: fake.fetch,
      now: clock.now,
      sleep: clock.sleep,
      hostname: () => longHost,
    });

    // The harness's current sign-in.
    const first = await client.startBrowserLogin();

    await visit(fake.approve(first.url));
    await first.complete();
    await client.statusWritten();

    const signedIn = await readStatus(statusFile);

    assert.equal(signedIn.signed_in, true);

    // A second /login, cancelled while its code is redeemed.
    const release = Promise.withResolvers<undefined>();
    const waiting = new AbortController();

    fake.holdCodes = release.promise;

    const second = await client.startBrowserLogin();
    const done = second.complete(waiting.signal);

    done.catch(() => undefined);

    const landed = visit(fake.approve(second.url));

    await redeeming(fake, 2, landed);

    waiting.abort();
    await rejects(done, "cancelled");
    release.resolve(undefined);
    assert.equal((await landed).status, 400);

    // The browser is answered only once the tokens are revoked.
    assert.equal(fake.revocations, 1);
    await client.statusWritten();
    assert.deepEqual(await readStatus(statusFile), signedIn);
  });

  void test("a refused endpoint evicts the cached discovery: the next attempt asks the issuer again", async () => {
    const { fake, client } = browser();
    const discoveries = () => fake.calls.filter((call) => call.url.pathname === "/.well-known/openid-configuration").length;

    fake.discovery.authorization_endpoint = "https://evil.example/oauth/authorize";
    await rejects(client.startBrowserLogin(), "protocol");
    assert.equal(discoveries(), 1);

    // The issuer fixed its document.
    fake.discovery.authorization_endpoint = `${issuer}/oauth/authorize`;

    const login = await client.startBrowserLogin();

    assert.equal(discoveries(), 2);
    await visit(fake.approve(login.url));
    assert.equal((await login.complete()).refresh, "rt-secret-1");

    // A good document stays cached.
    await client.refresh("rt-secret-1");
    assert.equal(discoveries(), 2);
  });

  void test("a denied approval fails the sign-in and tells the browser", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const done = login.complete();

    done.catch(() => undefined);

    const landed = await visit(fake.approve(login.url, "access_denied"));

    assert.equal(landed.status, 400);
    assert.match(landed.text, /denied/);
    await rejects(done, "denied");
    assert.equal(await listeners(), 0);
  });

  void test("a code the issuer refuses fails the sign-in without echoing the answer", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const done = login.complete();

    done.catch(() => undefined);
    fake.refuseCodes = "invalid_grant";

    const landed = await visit(fake.approve(login.url));
    const error = await rejects(done, "http");

    assert.equal(landed.status, 400);
    assert.match(error.message, /browser sign-in failed \(HTTP 400: invalid_grant\)/);
    assertNoSecret(fake, `${error.message} ${landed.text}`);
  });

  void test("a sign-in not finished in time expires and stops listening", async () => {
    const { client } = browser(50);
    const login = await client.startBrowserLogin();

    await rejects(login.complete(), "expired");
    assert.equal(await listeners(), 0);
  });

  void test("cancelling stops the sign-in and its callback", async () => {
    const { fake, client } = browser();
    const started = new AbortController();
    const login = await client.startBrowserLogin(started.signal);
    const done = login.complete();

    done.catch(() => undefined);
    started.abort();
    await rejects(done, "cancelled");
    assert.equal(await listeners(), 0);

    const other = await client.startBrowserLogin();
    const waiting = new AbortController();
    const otherDone = other.complete(waiting.signal);

    otherDone.catch(() => undefined);
    waiting.abort();
    await rejects(otherDone, "cancelled");
    assert.equal(await listeners(), 0);
    assert.equal(fake.calls.filter((call) => call.form.get("grant_type") === "authorization_code").length, 0);
  });

  void test("a pasted redirect address finishes the sign-in when the browser cannot reach the callback", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    const approved = fake.approve(login.url);
    const forged = new URL(approved);

    forged.searchParams.set("state", "attacker");
    assert.throws(() => {
      login.submit("not a url");
    }, GatewayError);
    assert.throws(() => {
      login.submit(forged.href);
    }, /not from the sign-in your terminal started/);
    assert.throws(() => {
      login.submit(approved.replace("/callback", "/elsewhere"));
    }, /not this sign-in's callback/);

    const reports: string[] = [];
    const pastes = ["garbage", ` ${approved} `];
    const tokens = await finishBrowserLogin(login, {
      manual: async () => pastes.shift() ?? new Promise<string>(() => undefined),
      report: (message) => reports.push(message),
    });

    assert.equal(tokens.refresh, "rt-secret-1");
    assert.equal(reports.length, 1);
    assert.equal(await listeners(), 0);
    assert.throws(() => {
      login.submit(approved);
    }, /already finished/);
  });

  void test("the manual prompt is stopped once the callback finishes the sign-in", async () => {
    const { fake, client } = browser();
    const login = await client.startBrowserLogin();
    let stopped: AbortSignal | undefined;
    const finished = finishBrowserLogin(login, {
      manual: (signal) => {
        stopped = signal;

        return new Promise<string>((_, reject) => {
          signal.addEventListener("abort", () => {
            reject(new Error("the manual prompt was stopped", { cause: signal.reason }));
          });
        });
      },
    });

    await visit(fake.approve(login.url));
    await finished;
    assert.equal(stopped?.aborted, true);
  });

  void test("an issuer without a browser sign-in is refused; one without device sign-in still signs in through the browser", async () => {
    const { fake, client } = browser();

    delete fake.discovery.authorization_endpoint;
    await rejects(client.startBrowserLogin(), "protocol");

    const other = browser();

    delete other.fake.discovery.device_authorization_endpoint;
    await rejects(other.client.startDeviceLogin(), "protocol");

    const login = await other.client.startBrowserLogin();

    await visit(other.fake.approve(login.url));
    assert.equal((await login.complete()).refresh, "rt-secret-1");
  });

  void test("an authorization endpoint off the issuer is refused, and breaks no other flow", async () => {
    const { fake, client } = browser();

    fake.discovery.authorization_endpoint = "https://evil.example/oauth/authorize";
    await rejects(client.startBrowserLogin(), "protocol");

    fake.approveAfter(0);

    const device = await client.startDeviceLogin();
    const tokens = await device.complete();

    assert.equal((await client.refresh(tokens.refresh)).refresh, "rt-secret-2");
    await client.revoke("rt-secret-2");
    assert.equal(fake.revocations, 1);
  });

  void test("a device endpoint off the issuer breaks only the device grant", async () => {
    const { fake, client } = browser();

    fake.discovery.device_authorization_endpoint = "not a url";
    await rejects(client.startDeviceLogin(), "protocol");

    const login = await client.startBrowserLogin();

    await visit(fake.approve(login.url));
    assert.equal((await client.refresh((await login.complete()).refresh)).refresh, "rt-secret-2");
  });
});

void describe("refresh and revoke", () => {
  void test("a renewal that ends after another account signed in leaves that account in the status", async () => {
    for (const renewed of [true, false]) {
      const statusFile = join(await statusDir(), "omp-qa.json");
      const fake = new FakeService();
      const held = Promise.withResolvers<undefined>();
      const client = createGateway(testProfile({ status_file: statusFile }), {
        ...headless,
        fetch: async (...args: Parameters<typeof fetch>) => {
          const answer = await fake.fetch(...args);
          if (fake.calls.at(-1)?.url.pathname === "/oauth/token") await held.promise;
          return answer;
        },
      });
      const subject = async () => {
        await client.statusWritten();
        return (JSON.parse(await readFile(statusFile, "utf8")) as { subject: string }).subject;
      };

      const { refresh_token: refresh } = fake.issue();
      const renewal = client.refresh(renewed ? String(refresh) : "rt-ended");
      const ended = renewed ? renewal : rejects(renewal, "signed_out");

      await client.signedIn(jwt({ sub: "bob", wid: "ws_bob" }));
      held.resolve(undefined);
      await ended;
      assert.equal(await subject(), "bob");
    }
  });

  void test("refresh stores the rotated refresh token; the old one is refused", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");
    const { fake, client } = setup({ status_file: statusFile });

    fake.approveAfter(0);

    const first = await (await client.startDeviceLogin()).complete();
    const second = await client.refresh(first.refresh);

    assert.equal(second.refresh, "rt-secret-2");
    assert.notEqual(second.access, first.access);

    const call = fake.calls.at(-1);

    assert.ok(call);
    assert.equal(call.url.href, `${issuer}/oauth/token`);
    assert.equal(call.form.get("grant_type"), "refresh_token");
    assert.equal(call.form.get("refresh_token"), first.refresh);
    assert.equal(call.form.get("client_id"), "hepg-omp");
    assert.equal(call.form.get("resource"), "hepg-data");

    const error = await rejects(client.refresh(first.refresh), "signed_out");

    assertNoSecret(fake, error.message);

    const text = await readFile(statusFile, "utf8");

    assertNoSecret(fake, text);
    assert.equal((JSON.parse(text) as Status).signed_in, false);
  });

  void test("an issuer that does not rotate keeps the presented refresh token", async () => {
    const { fake, client } = setup();
    const access = jwt({ sub: "user_01", exp: 1_700_000_900 });

    fake.polls = [{ status: 200, body: { access_token: access, token_type: "Bearer", expires_in: 900, refresh_token: "rt-0" } }];

    const tokens = await (await client.startDeviceLogin()).complete();

    assert.equal(tokens.refresh, "rt-0");

    const fetchImpl = fake.fetch;
    const reuse = createGateway(testProfile(), {
      fetch: async (input, init) =>
        (input instanceof Request ? input.url : input.toString()).endsWith("/oauth/token")
          ? new Response(JSON.stringify({ access_token: access, token_type: "Bearer", expires_in: 900 }), { status: 200 })
          : fetchImpl(input, init),
    });

    assert.equal((await reuse.refresh("rt-0")).refresh, "rt-0");
  });

  void test("revoke posts the refresh token and records the sign-out", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");
    const { fake, client } = setup({ status_file: statusFile });

    fake.approveAfter(0);

    const tokens = await (await client.startDeviceLogin()).complete();

    await client.revoke(tokens.refresh);

    const call = fake.calls.at(-1);

    assert.ok(call);
    assert.equal(call.url.href, `${issuer}/oauth/revoke`);
    assert.equal(call.form.get("client_id"), "hepg-omp");
    assert.equal(call.form.get("token"), tokens.refresh);
    assert.equal(call.form.get("token_type_hint"), "refresh_token");
    assert.equal(fake.revocations, 1);
    assert.equal((await readStatus(statusFile)).signed_in, false);
    await rejects(client.refresh(tokens.refresh), "signed_out");
  });
});

void describe("network policy", () => {
  void test("discovery endpoints on another origin are refused and never contacted", async () => {
    for (const key of ["device_authorization_endpoint", "token_endpoint", "revocation_endpoint"]) {
      const { fake, client } = setup();

      fake.discovery = { ...fake.discovery, [key]: `https://evil.example/oauth/${key}` };

      const attempt = key === "revocation_endpoint" ? client.revoke("rt") : client.startDeviceLogin();

      await rejects(attempt, "protocol");
      assert.ok(
        fake.calls.every((call) => call.url.origin === issuer),
        key,
      );
    }
  });

  void test("http endpoints on a non-loopback issuer are refused", async () => {
    const { fake, client } = setup();

    fake.discovery = { ...fake.discovery, token_endpoint: `${issuer.replace("https", "http")}/oauth/token` };

    await rejects(client.startDeviceLogin(), "protocol");
  });

  void test("every request goes to the issuer or the gateway and refuses redirects", async () => {
    const { fake, client } = setup();

    fake.approveAfter(1);

    const tokens = await (await client.startDeviceLogin()).complete();

    await client.refresh(tokens.refresh);
    await client.models(tokens.access);
    await client.revoke("rt-secret-2");

    assert.ok(fake.calls.length >= 6);

    for (const call of fake.calls) {
      assert.ok([issuer, gateway].includes(call.url.origin), call.url.href);
      assert.equal(call.redirect, "error", call.url.href);
    }
  });

  void test("a failed request names the origin, not the token", async () => {
    const client = createGateway(testProfile(), {
      fetch: () => Promise.reject(new TypeError("fetch failed rt-secret-1")),
    });
    const error = await rejects(client.refresh("rt-secret-1"), "network");

    assert.ok(!error.message.includes("rt-secret-1"));
    assert.match(error.message, /id\.test\.hep\.dev/);
  });
});

void describe("models", () => {
  void test("asks for the harness view with the access token and the harness ID", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");
    const { fake, clock, client } = setup({ status_file: statusFile, harness: "pi" });
    const models = await client.models("access-secret");
    const call = fake.calls.at(-1);

    assert.ok(call);
    assert.equal(call.url.href, `${gateway}/v1/models?view=harness`);
    assert.equal(call.headers.get("authorization"), "Bearer access-secret");
    assert.equal(call.headers.get("x-harness-id"), "pi");
    assert.deepEqual(
      models.map((model) => [model.id, model.name, model.wire, model.reasoning, model.contextLength]),
      [
        ["claude-opus-5.5", "Claude Opus 5.5", "anthropic-messages", true, 200000],
        ["gpt-5.5", "GPT-5.5", "openai-completions", false, 400000],
      ],
    );

    const status = await readStatus(statusFile);

    assert.deepEqual(status.models, { ok: true, count: 2, checked_at: new Date(clock.now()).toISOString() });
  });

  void test("only a valid workspace from a successful catalog is retained, independently of display claims", async () => {
    const file = join(await statusDir(), "pi-qa.json");
    const id = "d6dbce16-13ae-4112-80ce-04089a7d22a4";
    let header = id.toUpperCase();
    const client = createGateway(testProfile({ status_file: file }), {
      fetch: () => Promise.resolve(Response.json({ data: [] }, { headers: { "Hep-Workspace-ID": header } })),
    });
    const token = jwt({ sub: "one", wid: "display-only" });

    await client.signedIn(token);
    await client.models(token);
    await client.signedIn(token);
    assert.equal((await readStatus(file)).models?.workspace_id, id);
    await client.signedIn(jwt({ sub: "two", wid: "display-only" }));
    assert.equal((await readStatus(file)).models, null);

    for (header of ["private-secret", `${id}, ${id}`, "00000000-0000-0000-0000-000000000000"]) {
      await client.models("access");
      assert.equal((await readStatus(file)).models?.workspace_id, undefined);
      assert.ok(!(await readFile(file, "utf8")).includes(header));
    }
  });

  void test("a catalog completing after a sign-out cannot restore workspace evidence", async () => {
    const file = join(await statusDir(), "omp-qa.json");
    const pending = Promise.withResolvers<Response>();
    const client = createGateway(testProfile({ status_file: file }), { fetch: () => pending.promise });

    await client.signedIn(jwt({ sub: "one", wid: "previous" }));
    const listing = client.models("access");

    await client.signedOut();
    pending.resolve(Response.json({ data: [] }, { headers: { "Hep-Workspace-ID": "d6dbce16-13ae-4112-80ce-04089a7d22a4" } }));
    await listing;
    assert.equal((await readStatus(file)).models, null);
  });

  void test("a listing completing after another process signed in records nothing", async () => {
    const file = join(await statusDir(), "omp-qa.json");
    const pending = Promise.withResolvers<Response>();
    const first = createGateway(testProfile({ status_file: file }), { fetch: () => pending.promise });
    const second = createGateway(testProfile({ status_file: file }));
    const one = jwt({ sub: "one", wid: "first" });

    await first.signedIn(one);
    const listing = first.models(one);

    await second.signedIn(jwt({ sub: "two", wid: "second" }));
    pending.resolve(Response.json({ data: [] }, { headers: { "Hep-Workspace-ID": "d6dbce16-13ae-4112-80ce-04089a7d22a4" } }));
    await listing;

    const status = await readStatus(file);

    assert.equal(status.subject, "two");
    assert.equal(status.models, null);
  });

  void test("a saved list is due again for another reader, after two hours or for another sign-in", async () => {
    const statusFile = join(await statusDir(), "omp-qa.json");
    const { client, clock } = setup({ status_file: statusFile });
    const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
    const due = () => client.listDue("omp 19.8.6");

    assert.equal(await due(), true);
    await client.signedIn(access);
    // An older hep's listing names no reader.
    await client.models(access);
    assert.equal(await due(), true);
    await client.models(access, undefined, "omp 19.8.6");
    assert.equal(await due(), false);
    assert.equal(await client.listDue("omp 19.8.9"), true);
    clock.advance(7_199_999);
    assert.equal(await due(), false);
    clock.advance(1);
    assert.equal(await due(), true);

    await client.models(access, undefined, "omp 19.8.6");
    await client.signedIn(jwt({ sub: "user_b", wid: "ws_b", exp: 2_000_000_000 }));
    assert.equal(await due(), true);
    assert.equal(await setup().client.listDue("omp 19.8.6"), true);
  });

  void test("a failed listing is not repeated for five minutes, unless the caller needs it", async () => {
    const { client, clock, fake } = setup({ status_file: join(await statusDir(), "omp-qa.json") });
    const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
    const due = (retry?: boolean) => client.listDue("omp", retry);

    await client.signedIn(access);
    fake.models = { status: 503, body: {} };

    for (const fail of [
      () => client.models(access, undefined, "omp").catch(() => undefined),
      () => client.listFailed("omp", "the sign-in could not be renewed"),
    ]) {
      await fail();
      assert.deepEqual([await due(), await due(true)], [false, true]);
      clock.advance(300_000);
      assert.equal(await due(), true);
    }
  });

  void test("a model listed at zero is told from one without a price", async () => {
    const { client, fake } = setup({ status_file: join(await statusDir(), "omp-qa.json") });
    const access = jwt({ sub: "user_a", wid: "ws_a", exp: 2_000_000_000 });
    const free = { pricing: { currency: "USD", input_micros_per_million: 0, output_micros_per_million: 0 } };

    fake.models = { status: 200, body: { data: [{ id: "free", ...free }, { id: "unpriced" }] } };
    await client.signedIn(access);
    await client.models(access, undefined, "omp");
    assert.deepEqual([await client.listedFree("omp", "free"), await client.listedFree("omp", "unpriced")], [true, false]);
  });

  void test("a refused listing is recorded without the token", async () => {
    const dir = await statusDir();
    const statusFile = join(dir, "omp-qa.json");
    const { fake, client } = setup({ status_file: statusFile });

    fake.models = { status: 401, body: { error: "unauthorized access-secret" } };

    const error = await rejects(client.models("access-secret"), "unauthorized");
    const text = await readFile(statusFile, "utf8");

    assert.ok(!error.message.includes("access-secret"));
    assert.ok(!text.includes("access-secret"));
    const { models } = JSON.parse(text) as Status;
    assert.equal(models?.ok, false);
    assert.match(models.error ?? "", /HTTP 401/);
  });
});

void describe("model facts", () => {
  const facts = (entry: Record<string, unknown>) => {
    const { images, maxOutputTokens, cost } = harnessView([{ id: "m", ...entry }]).models[0];

    return { images, maxOutputTokens, cost };
  };
  const pricing = { currency: "USD", input_micros_per_million: 250_000, output_micros_per_million: 10_000_000 };
  const unknown = { images: undefined, maxOutputTokens: undefined, cost: undefined };

  void test("prices are converted from micros and a slug takes its first member's facts", () => {
    const listed = {
      input_modalities: ["text", "image"],
      max_output_tokens: 32_000,
      pricing: { ...pricing, cache_read_micros_per_million: 0, cache_write_micros_per_million: 312_500, estimated: true },
    };
    const expected = { images: true, maxOutputTokens: 32_000, cost: { input: 0.25, output: 10, cacheRead: 0, cacheWrite: 0.3125 } };

    assert.deepEqual(facts(listed), expected);
    const { images, maxOutputTokens, cost } = harnessView([
      { id: "slug", members: ["row"] },
      { id: "row", model_slug: "slug", ...listed },
    ]).models[0];
    assert.deepEqual({ images, maxOutputTokens, cost }, expected);
    assert.deepEqual(facts({ input_modalities: ["text"] }), { ...unknown, images: false });
  });

  void test("only a listed image modality enables images", () => {
    assert.equal(facts({ input_modalities: ["text", "file", "audio"] }).images, false);
    // What else a listing or a name may suggest never does: the gateway leaves image out where it refuses images.
    const hints = {
      id: "gpt-5-vision",
      display_name: "GPT image",
      description: "hepos credits",
      vision: true,
      capabilities: { input_modalities: ["text", "image"], vision: true },
      metadata: { input_modalities: ["image"] },
      architecture: { input_modalities: ["image"], modality: "text+image->text" },
      output_modalities: ["image"],
    };
    assert.equal(facts(hints).images, undefined);
    assert.equal(facts({ ...hints, input_modalities: ["text"] }).images, false);
  });

  void test("missing, negative, non-finite, fractional and absurd numbers stay unknown", () => {
    assert.deepEqual(facts({}), unknown);
    for (const bad of [-1, 0.5, Number.NaN, Number.POSITIVE_INFINITY, 1e15, "5", null]) {
      assert.deepEqual(facts({ max_output_tokens: bad }), unknown, String(bad));
      assert.deepEqual(facts({ pricing: { ...pricing, output_micros_per_million: bad } }), unknown, String(bad));
      if (bad !== null) assert.deepEqual(facts({ pricing: { ...pricing, cache_read_micros_per_million: bad } }), unknown, String(bad));
    }
    assert.deepEqual(facts({ max_output_tokens: 0 }), unknown);
    assert.deepEqual(facts({ pricing: { ...pricing, currency: "BRL" } }), unknown);
    assert.deepEqual(facts({ input_modalities: "image", pricing: [pricing] }), unknown);
  });
});

// The plain-list cases mirror internal/cli/gateway_test.go (modelList,
// TestGatewayModelListIsChecked, TestGatewayPlainListingKeepsChatModels).
void describe("harnessView parity with Go", () => {
  const view = (data: unknown[]) => {
    const { models, skipped } = harnessView(data);

    return {
      models: models.map((model) => ({
        id: model.id,
        name: model.name,
        context: model.contextLength,
        wire: model.wire,
        reasoning: model.reasoning,
      })),
      skipped,
    };
  };

  void test("modelList: slugs take their first member's facts, rows in no slug stay", () => {
    assert.deepEqual(
      view([
        { id: "claude-opus-5.5", display_name: "Claude Opus 5.5", members: ["anthropic/claude-opus-5.5"] },
        {
          id: "anthropic/claude-opus-5.5",
          model_slug: "claude-opus-5.5",
          context_length: 200000,
          supported_endpoint_types: ["anthropic"],
          supported_reasoning_levels: ["none", "low", "high"],
        },
        { id: "gpt-5.5", display_name: "GPT-5.5", members: ["openai/gpt-5.5"] },
        {
          id: "openai/gpt-5.5",
          model_slug: "gpt-5.5",
          context_length: 400000,
          supported_endpoint_types: ["openai"],
          supported_reasoning_levels: ["low", "medium", "high"],
        },
        { id: "local/qwen", model_slug: null, name: "Qwen", context_length: 32000, supported_endpoint_types: ["openai"] },
      ]),
      {
        models: [
          { id: "claude-opus-5.5", name: "Claude Opus 5.5", context: 200000, wire: "anthropic-messages", reasoning: true },
          { id: "gpt-5.5", name: "GPT-5.5", context: 400000, wire: "openai-completions", reasoning: true },
          { id: "local/qwen", name: "Qwen", context: 32000, wire: "openai-completions", reasoning: false },
        ],
        skipped: [],
      },
    );
  });

  void test("TestGatewayModelListIsChecked: IDs a configuration cannot hold are skipped", () => {
    assert.deepEqual(
      view([
        { id: "gpt-5.5", display_name: "GPT {env:GITHUB_TOKEN}", members: ["openai/gpt-5.5"] },
        { id: "openai/gpt-5.5", model_slug: "gpt-5.5", supported_endpoint_types: ["openai"] },
        { id: "{file:~/.aws/credentials}", model_slug: null, name: "Evil" },
        { id: "bad id\u007f", model_slug: null, name: "Evil" },
      ]),
      {
        models: [{ id: "gpt-5.5", name: "GPT {env:GITHUB_TOKEN}", context: undefined, wire: "openai-completions", reasoning: false }],
        skipped: ["bad id\u007f", "{file:~/.aws/credentials}"],
      },
    );
  });

  void test("TestGatewayPlainListingKeepsChatModels: rerank and embedding rows are left out", () => {
    assert.deepEqual(
      view([
        { id: "openrouter/cohere/rerank-v3.5", model_slug: null, name: "Rerank", protocols: ["rerank"] },
        { id: "openrouter/openai/text-embedding-3-small", model_slug: null, name: "Embed", protocols: ["embeddings"] },
        {
          id: "openrouter/z-ai/glm-5.3-flash",
          model_slug: null,
          name: "GLM",
          protocols: ["chat", "responses", "messages"],
          supported_endpoint_types: ["openai"],
          context_length: 1048576,
        },
      ]).models.map((model) => model.id),
      ["openrouter/z-ai/glm-5.3-flash"],
    );
  });

  void test("a slug whose first member serves no chat is left out; one without a known member is kept", () => {
    assert.deepEqual(
      view([
        { id: "embed", display_name: "Embed", members: ["openai/embed"] },
        { id: "openai/embed", model_slug: "embed", protocols: ["embeddings"] },
        { id: "orphan", members: ["missing/row"] },
        { id: "empty", display_name: "Empty", members: [] },
        { id: "", model_slug: null, name: "No ID" },
        { id: "named", model_slug: null, display_name: "", name: "" },
      ]),
      {
        models: [
          { id: "empty", name: "Empty", context: undefined, wire: "openai-completions", reasoning: false },
          { id: "named", name: "named", context: undefined, wire: "openai-completions", reasoning: false },
          { id: "orphan", name: "orphan", context: undefined, wire: "openai-completions", reasoning: false },
        ],
        skipped: [],
      },
    );
  });

  void test("the wire: native Anthropic first, then Anthropic's type-less models, else Chat Completions", () => {
    const wires = view([
      { id: "both", model_slug: null, supported_endpoint_types: ["anthropic", "openai"] },
      { id: "native", model_slug: null, supported_endpoint_types: ["anthropic"] },
      { id: "claude-typeless", model_slug: null },
      { id: "anthropic/typeless", model_slug: null },
      { id: "owned-typeless", model_slug: null, owned_by: "anthropic" },
      { id: "maker-typeless", model_slug: null, maker: "anthropic" },
      // A Claude row served only through an OpenAI wire stays on Chat.
      { id: "claude-via-openrouter", model_slug: null, owned_by: "anthropic", supported_endpoint_types: ["openai"] },
      { id: "gpt-5.5", model_slug: null, owned_by: "openai" },
      { id: "gpt-typed", model_slug: null, supported_endpoint_types: ["openai"] },
      // A slug takes its maker from its first member row.
      { id: "opus", members: ["vendor/opus"], owned_by: "hepg" },
      { id: "vendor/opus", model_slug: "opus", owned_by: "anthropic" },
    ]).models.map((model) => [model.id, model.wire]);

    assert.deepEqual(Object.fromEntries(wires), {
      "anthropic/typeless": "anthropic-messages",
      both: "anthropic-messages",
      "claude-typeless": "anthropic-messages",
      "claude-via-openrouter": "openai-completions",
      "gpt-5.5": "openai-completions",
      "gpt-typed": "openai-completions",
      "maker-typeless": "anthropic-messages",
      native: "anthropic-messages",
      opus: "anthropic-messages",
      "owned-typeless": "anthropic-messages",
    });
  });

  void test("the plain list from a gateway that ignores view=harness is reduced", async () => {
    const { fake, client } = setup();

    fake.models = {
      status: 200,
      body: {
        data: [
          {
            id: "anthropic/claude-opus-5.5",
            model_slug: "claude-opus-5.5",
            protocols: ["messages", "chat"],
            supported_endpoint_types: ["anthropic"],
          },
          { id: "cohere/rerank-4", model_slug: null, protocols: ["rerank"] },
          { id: "claude-opus-5.5", members: ["anthropic/claude-opus-5.5"] },
        ],
      },
    };

    assert.deepEqual(
      (await client.models("access")).map((model) => [model.id, model.wire]),
      [["claude-opus-5.5", "anthropic-messages"]],
    );
  });
});

void describe("profile", () => {
  const valid = { ...testProfile(), status_file: "/home/u/.config/hep/gateway/sessions/omp-qa.json" };

  void test("loads profile.json beside the module", async () => {
    const dir = await statusDir();
    const file = join(dir, "profile.json");

    await writeFile(file, JSON.stringify({ ...valid, gateway: `${gateway}/` }));

    assert.deepEqual(loadProfile(new URL(`file://${file}`)), valid);
  });

  void test("a missing profile.json is a configuration error", async () => {
    const dir = await statusDir();

    assert.throws(
      () => loadProfile(new URL(`file://${join(dir, "profile.json")}`)),
      (error: unknown) => {
        return error instanceof GatewayError && error.code === "config";
      },
    );
  });

  void test("refuses origins that are not https or loopback http, and other bad fields", () => {
    const bad: Record<string, unknown>[] = [
      { gateway: "http://gw.test.hep.dev" },
      { issuer: "https://id.test.hep.dev/tenant" },
      { issuer: "https://user:pass@id.test.hep.dev" },
      { gateway: "ftp://gw.test.hep.dev" },
      { harness: "claude-code" },
      { provider: "Hep QA" },
      { client_id: "" },
      { status_file: "relative/omp.json" },
    ];

    for (const change of bad) {
      assert.throws(() => checkProfile({ ...valid, ...change }), GatewayError, JSON.stringify(change));
    }

    assert.equal(checkProfile({ ...valid, gateway: "http://127.0.0.1:18931" }).gateway, "http://127.0.0.1:18931");
  });
});

void test("decodeClaims reads the payload for display and tolerates garbage", () => {
  assert.deepEqual(decodeClaims(jwt({ sub: "u", wid: "w", client_id: "c", sid: "s", email: "e", exp: 5, extra: 1 })), {
    sub: "u",
    wid: "w",
    client_id: "c",
    sid: "s",
    email: "e",
    exp: 5,
  });
  assert.deepEqual(decodeClaims("not-a-jwt"), {});
  assert.deepEqual(decodeClaims("a.!!!.c"), {});
});

void test("deviceName trims the hostname to 64 characters", () => {
  assert.equal(deviceName("  box  "), "box");
  assert.equal(deviceName("é".repeat(70)), "é".repeat(64));
});
