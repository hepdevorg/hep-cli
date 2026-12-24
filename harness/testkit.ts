// Test support for the harness extension tests (not installed): a fake
// hepaccount issuer and hepos Gateway behind a stub fetch, a fake clock, and
// an installer that lays the modules out the way hep install does.

import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { subscribe } from "node:diagnostics_channel";
import { copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { Server } from "node:http";
import { after, afterEach, type TestContext } from "node:test";

import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import type { GatewayOptions, Profile, Status } from "./gateway.ts";

export const issuer = "https://id.test.hep.dev";
export const gateway = "https://gw.test.hep.dev";

export function testProfile(overrides: Partial<Profile> = {}): Profile {
  return {
    harness: "omp",
    provider: "hep-qa",
    name: "hepos Gateway (QA)",
    gateway,
    issuer,
    client_id: "hepg-omp",
    ...overrides,
  };
}

/** An unsigned RFC 9068-shaped access token carrying claims. */
export function jwt(claims: Record<string, unknown>): string {
  const part = (value: unknown) => Buffer.from(JSON.stringify(value)).toString("base64url");

  return `${part({ alg: "RS256", typ: "at+jwt" })}.${part(claims)}.c2lnbmF0dXJl`;
}

export type Call = {
  readonly url: URL;
  readonly method: string;
  readonly headers: Headers;
  readonly form: URLSearchParams;
  readonly redirect: RequestInit["redirect"];
};

type Answer = { status: number; body: unknown };

/** HARNESS rows as hepg#374 serves them (also fake.py's). */
export const harnessRows = [
  {
    id: "claude-opus-5.5",
    object: "model",
    type: "model",
    owned_by: "anthropic",
    display_name: "Claude Opus 5.5",
    description: "hepos credits",
    context_length: 200000,
    supported_endpoint_types: ["anthropic"],
    supported_reasoning_levels: ["low", "medium", "high"],
    default_reasoning_level: "high",
  },
  {
    id: "gpt-5.5",
    object: "model",
    type: "model",
    owned_by: "openai",
    display_name: "GPT-5.5",
    description: "hepos credits",
    context_length: 400000,
    supported_endpoint_types: ["openai"],
    supported_reasoning_levels: ["none"],
  },
];

/** The Gateway's whole listing: each model by its slug, and once more by its row. */
export const wholeListing: Answer = {
  status: 200,
  body: {
    object: "list",
    data: harnessRows.flatMap(({ id, owned_by, display_name, ...facts }) => [
      { ...facts, id: `${owned_by}/${id}`, owned_by, model_slug: id },
      { id, object: "model", owned_by: "hepg", display_name, members: [`${owned_by}/${id}`] },
    ]),
  },
};

/**
 * A fake issuer and gateway. Refresh tokens rotate: each refresh answers a new
 * one and the presented one stops working (invalid_grant).
 */
export class FakeService {
  readonly calls: Call[] = [];
  discovery: Record<string, unknown> = {
    issuer,
    authorization_endpoint: `${issuer}/oauth/authorize`,
    device_authorization_endpoint: `${issuer}/oauth/device_authorization`,
    token_endpoint: `${issuer}/oauth/token`,
    revocation_endpoint: `${issuer}/oauth/revoke`,
  };
  device: Answer = {
    status: 200,
    body: {
      device_code: "device-code-secret",
      user_code: "ABCD-EFGH",
      verification_uri: `${issuer}/device`,
      verification_uri_complete: `${issuer}/device?user_code=ABCD-EFGH`,
      expires_in: 600,
      interval: 5,
    },
  };
  /** Device poll answers in order; the last one repeats. */
  polls: Answer[] = [{ status: 400, body: { error: "authorization_pending" } }];
  models: Answer = { status: 200, body: { object: "list", data: harnessRows } };
  revocations = 0;
  issued = 0;
  private readonly live = new Set<string>();
  /** While set, discovery answers only once it resolves (or the request is aborted). */
  holdDiscovery: Promise<void> | undefined;
  /** While set, the model list answers only once it resolves, with what `models` was when asked. */
  holdModels: Promise<void> | undefined;
  private poll = 0;

  /** Tokens the fake has issued, to assert they never leak. */
  readonly secrets: string[] = ["device-code-secret"];

  /** Codes the fake browser approval issued, with their request; a redeemed code is gone. */
  private readonly codes = new Map<string, { challenge: string; redirectUri: string; resource: string | null }>();
  /** When set, the token endpoint refuses every code with this error. */
  refuseCodes: string | undefined;
  /** While set, a code redemption is answered only once it resolves, whatever the client does meanwhile. */
  holdCodes: Promise<void> | undefined;

  /**
   * Plays the person's browser at the authorization URL: checks the request
   * as the issuer does and answers the address it redirects to, with a code
   * (or error) and the request's state.
   */
  approve(authorizationUrl: string, error?: string): string {
    const url = new URL(authorizationUrl);
    const query = url.searchParams;
    const redirectUri = query.get("redirect_uri") ?? "";
    const redirect = new URL(redirectUri);

    if (
      `${url.origin}${url.pathname}` !== `${issuer}/oauth/authorize` ||
      query.get("response_type") !== "code" ||
      query.get("code_challenge_method") !== "S256" ||
      !/^[A-Za-z0-9_-]{43}$/.test(query.get("code_challenge") ?? "") ||
      redirect.protocol !== "http:" ||
      redirect.hostname !== "127.0.0.1" ||
      redirect.pathname !== "/callback" ||
      redirect.search !== ""
    ) {
      throw new Error(`the fake issuer refuses ${authorizationUrl}`);
    }

    redirect.searchParams.set("state", query.get("state") ?? "");

    if (error !== undefined) {
      redirect.searchParams.set("error", error);

      return redirect.href;
    }

    const code = `code-secret-${String(this.codes.size + 1)}`;

    this.codes.set(code, {
      challenge: query.get("code_challenge") ?? "",
      redirectUri,
      resource: query.get("resource"),
    });
    this.secrets.push(code);
    redirect.searchParams.set("code", code);

    return redirect.href;
  }

  /** Answers a successful device poll with freshly issued tokens. */
  approveAfter(pending: number): void {
    this.polls = [
      ...Array.from({ length: pending }, () => ({ status: 400, body: { error: "authorization_pending" } })),
      { status: 200, body: "issue" },
    ];
  }

  issue(lifetime = 900): Record<string, unknown> {
    this.issued += 1;

    const access = jwt({
      sub: "user_01",
      wid: "ws_01",
      email: "ana@acme.test",
      client_id: "hepg-omp",
      sid: "hs_01",
      aud: "hepg-data",
      jti: `at-${String(this.issued)}`,
      exp: 1_700_000_000 + lifetime,
    });
    const refresh = `rt-secret-${String(this.issued)}`;

    this.live.add(refresh);
    this.secrets.push(access, refresh);

    return { access_token: access, token_type: "Bearer", expires_in: lifetime, refresh_token: refresh };
  }

  readonly fetch: typeof fetch = async (input, init) => {
    if (init?.signal?.aborted) throw init.signal.reason;

    const url = new URL(input instanceof Request ? input.url : String(input));
    const form = new URLSearchParams(typeof init?.body === "string" ? init.body : "");

    this.calls.push({
      url,
      method: init?.method ?? "GET",
      headers: new Headers(init?.headers),
      form,
      redirect: init?.redirect,
    });

    if (this.holdCodes !== undefined && form.get("grant_type") === "authorization_code") await this.holdCodes;

    if (this.holdDiscovery !== undefined && url.pathname === "/.well-known/openid-configuration") {
      const { promise, reject } = Promise.withResolvers<never>();

      init?.signal?.addEventListener(
        "abort",
        () => {
          reject(init.signal?.reason);
        },
        { once: true },
      );
      await Promise.race([this.holdDiscovery, promise]);
    }

    const answer = this.route(url, form);

    if (url.pathname === "/v1/models") await this.holdModels;

    return new Response(answer.body === undefined ? null : JSON.stringify(answer.body), {
      status: answer.status,
      headers: { "Content-Type": "application/json" },
    });
  };

  private route(url: URL, form: URLSearchParams): Answer {
    switch (`${url.origin}${url.pathname}`) {
      case `${issuer}/.well-known/openid-configuration`:
        return { status: 200, body: this.discovery };
      case `${issuer}/oauth/device_authorization`:
        return this.device;
      case `${issuer}/oauth/token`:
        return this.token(form);
      case `${issuer}/oauth/revoke`:
        this.revocations += 1;
        this.live.delete(form.get("token") ?? "");

        return { status: 200, body: {} };
      case `${gateway}/v1/models`:
        return this.models;
      default:
        return { status: 404, body: { error: "not_found" } };
    }
  }

  private token(form: URLSearchParams): Answer {
    if (form.get("grant_type") === "authorization_code") {
      const code = form.get("code") ?? "";
      const request = this.codes.get(code);
      const verifier = form.get("code_verifier") ?? "";

      this.codes.delete(code);

      if (
        this.refuseCodes !== undefined ||
        request === undefined ||
        request.redirectUri !== form.get("redirect_uri") ||
        request.resource !== form.get("resource") ||
        createHash("sha256").update(verifier).digest("base64url") !== request.challenge
      ) {
        return { status: 400, body: { error: this.refuseCodes ?? "invalid_grant", error_description: `bad code ${code}` } };
      }

      return { status: 200, body: this.issue() };
    }

    if (form.get("grant_type") === "refresh_token") {
      const presented = form.get("refresh_token") ?? "";

      if (!this.live.delete(presented)) {
        // A careless issuer echoing the token must still not leak it.
        return { status: 400, body: { error: "invalid_grant", error_description: `unknown token ${presented}` } };
      }

      return { status: 200, body: this.issue() };
    }

    const answer = this.polls[Math.min(this.poll, this.polls.length - 1)];

    this.poll += 1;

    return answer.body === "issue" ? { status: 200, body: this.issue() } : answer;
  }
}

/** Options that make a gateway sign in with the device grant (no display), whatever the test's environment. */
export const headless = { env: {}, platform: "linux" } as const;

/** Options that make a gateway sign in through the browser, whatever the test's environment. */
export const desktop = { env: {}, platform: "darwin" } as const;

/** A fake clock whose sleep advances time and records each wait. */
export function fakeClock(start = 1_700_000_000_000): Required<Pick<GatewayOptions, "now" | "sleep">> & {
  readonly waits: number[];
  advance(ms: number): void;
} {
  let time = start;
  const waits: number[] = [];

  return {
    waits,
    now: () => time,
    advance: (ms) => {
      time += ms;
    },
    sleep: async (ms, signal) => {
      if (signal?.aborted) throw signal.reason;

      waits.push(ms);
      time += ms;
      await Promise.resolve();

      if (signal?.aborted) throw signal.reason;
    },
  };
}

/** Fails the test when a value the test relies on is missing. */
export function defined<T>(value: T | null | undefined): T {
  assert.ok(value !== undefined && value !== null, "an expected value is missing");
  return value;
}

// Every HTTP server the current test opened, wherever in this process.
const servers = new Set<Server>();

subscribe("tracing:net.server.listen:asyncStart", (message) => {
  servers.add((message as { server: Server }).server);
});

// A test that failed halfway leaves its sign-in callback listening, which
// would keep the process alive for the sign-in's five minutes.
afterEach(() => {
  for (const server of servers) {
    server.close();
    server.closeAllConnections();
  }

  servers.clear();
});

/**
 * How many servers the current test still has listening. Connecting to a closed
 * port instead would find whichever listener the system gave that port next.
 */
export async function listeners(): Promise<number> {
  await new Promise((resolve) => setImmediate(resolve)); // A sign-in closes its callback just after it settles.

  return [...servers].filter((server) => server.listening).length;
}

export type Scratch = {
  readonly dir: string;
  /** Runs stop before the directory goes, for whatever may still be writing there. */
  readonly beforeRemoval: (stop: () => unknown) => void;
};

/** A temporary directory for one test, removed once everything using it has stopped. */
export async function scratch(t: TestContext, prefix: string): Promise<Scratch> {
  const dir = await mkdtemp(join(tmpdir(), prefix));
  const stops: (() => unknown)[] = [];

  t.after(async () => {
    await Promise.all(stops.map((stop) => stop()));
    await rm(dir, { recursive: true, force: true });
  });

  return {
    dir,
    beforeRemoval: (stop) => {
      stops.push(stop);
    },
  };
}

export async function readStatus(statusFile: string): Promise<Status> {
  return JSON.parse(await readFile(statusFile, "utf8")) as Status;
}

const tempDirs: string[] = [];

after(() => Promise.all(tempDirs.map((dir) => rm(dir, { recursive: true, force: true }))));

/** A new temporary directory, removed when the test file ends. */
export async function tempDir(prefix: string): Promise<string> {
  const dir = await mkdtemp(join(tmpdir(), prefix));

  tempDirs.push(dir);

  return dir;
}

/** Lays out <dir>/index.ts, gateway.ts and profile.json like hep install. */
export async function install(entry: string, profile: Profile): Promise<string> {
  const dir = await tempDir("hepos-gateway-");
  const here = new URL(".", import.meta.url);

  await mkdir(dir, { recursive: true });
  await copyFile(new URL(entry, here), join(dir, "index.ts"));
  await copyFile(new URL("gateway.ts", here), join(dir, "gateway.ts"));
  await writeFile(join(dir, "profile.json"), JSON.stringify(profile));

  return dir;
}

type ToolHost = Pick<ExtensionAPI, "registerTool" | "getActiveTools" | "setActiveTools" | "typebox"> & {
  pi: { VERSION: string };
};
type ToolDefinition = Parameters<ExtensionAPI["registerTool"]>[0];

/** A stand-in for omp and its tool registry: records registrations and the active set. */
export function fakeToolHost(version = "19.8.9") {
  const tools = new Map<string, ToolDefinition>();
  let active = ["read"];
  const schema = (...args: unknown[]) => ({ schema: args });
  const host = {
    registerTool: (tool: ToolDefinition) => {
      tools.set(tool.name, tool);
    },
    getActiveTools: () => active,
    setActiveTools: (names: string[]) => {
      active = names;
      return Promise.resolve();
    },
    typebox: { Type: new Proxy({}, { get: () => schema }) },
    pi: { VERSION: version },
  } as unknown as ToolHost;
  return { host, tools, active: () => active };
}
