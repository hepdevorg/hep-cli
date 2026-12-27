// hepos Gateway sign-in shared by the omp and Pi extensions and the OpenCode
// plugin (hep-cli#10). hep installs it as gateway.ts next to the harness entry
// (index.ts) and the profile.json it writes. It has no runtime dependencies:
// Node or Bun built-ins and fetch only. It contacts only the issuer and the
// gateway origins named in profile.json, never follows redirects, and never
// puts a token in an error, a log or the status file.
//
// Sign-in is a browser sign-in (authorization code with PKCE S256, RFC 7636,
// redirected to a loopback callback on an ephemeral port, RFC 8252) wherever
// a browser can reach that callback, and the device grant (RFC 8628)
// elsewhere: over SSH, without a display, or with HEPOS_GATEWAY_DEVICE_LOGIN=1.

import { createHash, randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import { lstat, mkdir, open, readFile, rename, rm } from "node:fs/promises";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { hostname } from "node:os";
import { dirname, isAbsolute, join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";

export type Harness = "omp" | "pi" | "opencode";

/** profile.json, written by `hep install` next to the entry. */
export type Profile = {
  readonly harness: Harness;
  readonly provider: string;
  readonly name: string;
  readonly gateway: string;
  readonly issuer: string;
  readonly client_id: string;
  readonly status_file?: string;
};

/**
 * Harness credentials: `expires` is when the access token expires, in epoch
 * milliseconds (adapters shift it with hostTokens). A type alias,
 * not an interface, so it satisfies Pi's index-signatured OAuthCredentials.
 */
export type Tokens = {
  readonly access: string;
  readonly refresh: string;
  readonly expires: number;
};

/** A started device authorization, shown to the person while it polls. */
export type DeviceLogin = {
  readonly userCode: string;
  readonly verificationUri: string;
  readonly verificationUriComplete?: string;
  readonly expiresInSeconds: number;
  readonly intervalSeconds: number;
  /** Polls the token endpoint until the person approves, denies or the code expires. */
  complete(signal?: AbortSignal): Promise<Tokens>;
};

/**
 * A started browser sign-in: the person opens `url`, signs in and approves,
 * and the issuer redirects the browser to `redirectUri`, a callback this
 * module serves on 127.0.0.1 until the sign-in ends.
 */
export type BrowserLogin = {
  /** The authorization URL to open in the browser. */
  readonly url: string;
  /** The loopback callback, `http://127.0.0.1:<port>/callback`. */
  readonly redirectUri: string;
  /**
   * Waits for the callback (or a pasted redirect URL, see submit), redeems
   * the code and closes the callback. Cancelling stops the whole sign-in.
   */
  complete(signal?: AbortSignal): Promise<Tokens>;
  /**
   * Takes the redirect URL the browser landed on, pasted by the person when
   * the browser cannot reach the callback; it must carry this sign-in's state.
   */
  submit(redirectUrl: string): void;
};

/** USD per million tokens, in the shape omp and Pi price a model. */
export type ModelCost = {
  readonly input: number;
  readonly output: number;
  readonly cacheRead: number;
  readonly cacheWrite: number;
};

/** What the gateway says a model accepts and costs; an absent fact is unknown. */
export type ModelFacts = {
  /** Whether the model reads images. */
  readonly images?: boolean;
  readonly maxOutputTokens?: number;
  readonly cost?: ModelCost;
  /** Set when only Anthropic itself can serve the model, never another provider under the same name. */
  readonly anthropic?: true;
  /** Set when the Gateway takes harness_context in a request for the model, and removes it. */
  readonly harnessContext?: true;
  /** The models that may serve a Virtual Model's requests: a request must suit them all. */
  readonly servingModels?: readonly string[];
};

/** One harness model: a slug or a row in no slug (owner decision D6). */
export type GatewayModel = ModelFacts & {
  readonly id: string;
  readonly name: string;
  readonly contextLength?: number;
  readonly endpointTypes: readonly string[];
  /** The maker (owned_by, else maker), when the listing names one. */
  readonly ownedBy?: string;
  readonly reasoningLevels: readonly string[];
  readonly defaultReasoningLevel?: string;
  /** The model's wire (see modelWire). */
  readonly wire: "anthropic-messages" | "openai-completions";
  /** Whether the model offers a reasoning level other than `none`. */
  readonly reasoning: boolean;
};

/** Claims read from the access token for display only (never verified here). */
export type Claims = {
  readonly sub?: string;
  readonly wid?: string;
  readonly client_id?: string;
  readonly sid?: string;
  readonly email?: string;
  readonly exp?: number;
};

export type GatewayErrorCode =
  | "config"
  | "network"
  | "http"
  | "protocol"
  | "denied"
  | "expired"
  | "cancelled"
  | "signed_out"
  | "unauthorized"
  | "forbidden";

/** Every failure of this module. Messages hold no token or response body. */
export class GatewayError extends Error {
  readonly code: GatewayErrorCode;

  constructor(code: GatewayErrorCode, message: string) {
    super(message);
    this.name = "GatewayError";
    this.code = code;
  }
}

export type GatewayOptions = {
  readonly fetch?: typeof fetch;
  readonly now?: () => number;
  readonly sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  readonly hostname?: () => string;
  /** The environment and platform browserSignIn reads (default: this process's). */
  readonly env?: Readonly<Record<string, string | undefined>>;
  readonly platform?: string;
  /** How long a browser sign-in waits for its callback (default five minutes). */
  readonly browserTimeoutMs?: number;
};

export type Gateway = {
  readonly profile: Profile;
  /** OpenAI base URL, `<gateway>/v1`. */
  readonly openaiBaseUrl: string;
  /** Anthropic SDK base URL, the gateway origin (the SDK appends /v1/messages). */
  readonly anthropicBaseUrl: string;
  /** Headers every gateway request carries. */
  readonly headers: Readonly<Record<string, string>>;
  /** Whether to sign in through the browser rather than the device grant (see browserSignIn). */
  browserSignIn(): boolean;
  startBrowserLogin(signal?: AbortSignal): Promise<BrowserLogin>;
  startDeviceLogin(signal?: AbortSignal): Promise<DeviceLogin>;
  refresh(refreshToken: string, signal?: AbortSignal): Promise<Tokens>;
  /** Ends the sign-in at the issuer, and records in status_file that the harness holds none, unless record is false. */
  revoke(refreshToken: string, signal?: AbortSignal, record?: boolean): Promise<void>;
  /** Lists the models; status_file then names reader, the harness version that keeps the list, for listDue. */
  models(accessToken: string, signal?: AbortSignal, reader?: string): Promise<GatewayModel[]>;
  /**
   * Whether reader's saved list is to be fetched again: it is old, or an older
   * hep saved it, which read less from a listing. A listing that just failed
   * is not repeated for a few minutes, unless retryFailed.
   */
  listDue(reader: string, retryFailed?: boolean): Promise<boolean>;
  /** Records that reader's list could not be fetched, for a failure before the gateway was asked. */
  listFailed(reader: string, message: string): Promise<void>;
  /** Whether reader's saved list priced the model at zero, rather than not at all. */
  listedFree(reader: string, id: string): Promise<boolean>;
  /** Whether the latest list says only Anthropic itself serves the model, from status_file; false when unknown. */
  servedByAnthropic(id: string): Promise<boolean>;
  /** Whether the latest list says the Gateway takes harness_context for the model, from status_file. */
  takesHarnessContext(id: string): Promise<boolean>;
  /** Records in status_file who the access token signs in (a harness switched accounts). */
  signedIn(accessToken: string): Promise<void>;
  /** Records in status_file that the harness holds no sign-in; nothing is revoked. */
  signedOut(): Promise<void>;
  /** Resolves once every status_file write started so far has finished. */
  statusWritten(): Promise<void>;
  /** hostTokens on this gateway's clock. */
  hostTokens(tokens: Tokens, hostSkewMs: number, pastExpiry?: boolean): Tokens;
};

const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code";
const callbackPath = "/callback";
const browserTimeoutMs = 300_000;
const scope = "openid profile email";
const resource = "hepg-data";
const requestTimeoutMs = 15_000;
const tokenBodyLimit = 64 << 10;
const modelBodyLimit = 8 << 20;
// What modelFacts reads from a listing. Raise it when it reads more, so that a
// list a harness saved through an older hep is fetched again after an upgrade.
const listVersion = 4;
const listMaxAgeMs = 7_200_000;
const listRetryMs = 300_000;
/** Why a list a harness stopped waiting for is not current. */
export const listLate = "hepos Gateway: the model list did not arrive in time";
// Models each list in the status file names at most.
const maxListedNames = 200;
const listWaitMs = 5_000;
// The issuer's polling interval is held to [1 s, 60 s] and an access token's
// lifetime to at most an hour.
const minIntervalSeconds = 1;
const maxIntervalSeconds = 60;
const defaultIntervalSeconds = 5;
const slowDownMs = 5_000;
const defaultLifetimeMs = 900_000;
const maxLifetimeMs = 3_600_000;
/** Every harness refreshes this long before the access token expires (see hostTokens). */
export const refreshLeadMs = 90_000;
const userCodePattern = /^[A-Z0-9-]{1,32}$/;
const harnesses: readonly Harness[] = ["omp", "pi", "opencode"];
/** The model IDs a harness configuration can hold (hep's Go validModelID). */
export const validModelID = /^[A-Za-z0-9._:/@+-]{1,128}$/;
const oauthErrorCode = /^[a-z_]{1,64}$/;
// Far above any real model: a larger number is a broken listing, not a fact.
const maxOutputTokens = 100_000_000;
const maxUSDPerMillion = 10_000;

/** Reads and checks profile.json; `url` is normally `new URL("./profile.json", import.meta.url)`. */
export function loadProfile(url: URL): Profile {
  let raw: unknown;

  try {
    raw = JSON.parse(readFileSync(fileURLToPath(url), "utf8"));
  } catch {
    throw new GatewayError("config", "hepos Gateway: profile.json is missing or invalid; run hep install again");
  }

  return checkProfile(raw);
}

/** Checks a parsed profile.json. */
export function checkProfile(raw: unknown): Profile {
  const invalid = (field: string) =>
    new GatewayError("config", `hepos Gateway: profile.json has an invalid ${field}; run hep install again`);

  if (!isRecord(raw)) throw invalid("document");

  const text = (field: string) => {
    const value = raw[field];
    if (typeof value !== "string" || value === "" || value.length > 256) throw invalid(field);

    return value;
  };

  const name = text("harness");
  const harness = harnesses.find((candidate) => candidate === name);
  if (harness === undefined) throw invalid("harness");

  const provider = text("provider");
  if (!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(provider)) throw invalid("provider");

  const clientID = text("client_id");
  if (!/^[A-Za-z0-9._-]{1,64}$/.test(clientID)) throw invalid("client_id");

  const profile: Profile = {
    harness,
    provider,
    name: text("name"),
    gateway: serviceOrigin(text("gateway"), "gateway", invalid),
    issuer: serviceOrigin(text("issuer"), "issuer", invalid),
    client_id: clientID,
  };

  if (raw.status_file === undefined || raw.status_file === null) return profile;

  const statusFile = raw.status_file;
  if (typeof statusFile !== "string" || !isAbsolute(statusFile)) throw invalid("status_file");

  return { ...profile, status_file: statusFile };
}

// serviceOrigin accepts an https origin, or http on a loopback host (tests and
// local fixtures), and returns it without a trailing slash.
function serviceOrigin(value: string, field: string, invalid: (field: string) => Error): string {
  let url: URL;

  try {
    url = new URL(value);
  } catch {
    throw invalid(field);
  }

  if (!allowedScheme(url) || url.username !== "" || url.password !== "" || url.search !== "" || url.hash !== "") {
    throw invalid(field);
  }

  if (url.pathname !== "/" && url.pathname !== "") throw invalid(field);

  return url.origin;
}

function allowedScheme(url: URL): boolean {
  if (url.protocol === "https:") return true;

  return url.protocol === "http:" && ["127.0.0.1", "localhost", "[::1]"].includes(url.hostname);
}

/** The one object guard of these modules: an object that is neither null nor an array. */
export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** Decodes the access token's payload for display. Nothing here is verified. */
export function decodeClaims(token: string): Claims {
  const parts = token.split(".");
  if (parts.length !== 3) return {};

  try {
    const payload: unknown = JSON.parse(Buffer.from(parts[1], "base64url").toString("utf8"));
    if (!isRecord(payload)) return {};

    const text = (key: string) => {
      const value = payload[key];

      return typeof value === "string" ? value : undefined;
    };

    return {
      sub: text("sub"),
      wid: text("wid"),
      client_id: text("client_id"),
      sid: text("sid"),
      email: text("email"),
      exp: typeof payload.exp === "number" && Number.isFinite(payload.exp) ? payload.exp : undefined,
    };
  } catch {
    return {};
  }
}

/** The device name the issuer shows in the account console: the hostname, at most 64 characters. */
export function deviceName(name: string): string {
  return Array.from(name.trim()).slice(0, 64).join("");
}

/**
 * The wire a harness uses for a model, native protocol first: Anthropic
 * Messages when its endpoint types include anthropic; with no endpoint types,
 * Messages for Anthropic's models (owned_by anthropic, or an ID starting
 * claude- or anthropic/); otherwise OpenAI Chat Completions. A Claude model
 * served only through an OpenAI wire (OpenRouter's ["openai"]) stays on Chat.
 */
export function modelWire(id: string, endpointTypes: readonly string[], ownedBy: string | undefined): GatewayModel["wire"] {
  if (endpointTypes.includes("anthropic")) return "anthropic-messages";

  if (endpointTypes.length === 0 && (ownedBy === "anthropic" || id.startsWith("claude-") || id.startsWith("anthropic/"))) {
    return "anthropic-messages";
  }

  return "openai-completions";
}

// Anthropic keeps a prompt cache for 5 minutes from the start of the last
// request that used it. The extra minute is for one that has not gone yet:
// asking for another lifetime then writes the whole conversation twice.
const pauseMs = 6 * 60_000;
/** A conversation of an agent's own under this many tokens costs more in a one-hour cache than a pause does. */
export const agentCacheTokens = 100_000;

/** One request of a conversation: when it began, and the conversation's size with its answer. */
export type PastRequest = { readonly at: number; readonly tokens: number };

/**
 * Which conversations get Anthropic's one-hour prompt cache instead of its
 * 5-minute one: those that paused. A pause has ended the 5-minute cache, so
 * all of it is written again anyway. It stays for the rest of the session,
 * because changing the lifetime of a live cache writes it all again.
 */
export class CacheLives {
  private readonly sessions = new Map<string, { last: number; hour: boolean }>();

  /**
   * Counts a request of session's conversation that begins now, and reports
   * whether it asks for an hour. history is what the session file holds: a
   * resumed session continues from it. A conversation under atLeast tokens
   * stays at 5 minutes.
   */
  hour(session: string, now: number, history: () => readonly PastRequest[], atLeast = 0): boolean {
    let life = this.sessions.get(session);

    if (life === undefined) {
      life = { last: now, hour: false };
      this.sessions.set(session, life);

      let tokens = 0;

      for (const [index, past] of history().entries()) {
        life.hour ||= index > 0 && past.at - life.last > pauseMs && tokens >= atLeast;
        life.last = past.at;
        // A failed answer names no size.
        tokens = past.tokens || tokens;
      }
    }

    life.hour ||= now - life.last > pauseMs && (atLeast === 0 || (history().findLast(({ tokens }) => tokens > 0)?.tokens ?? 0) >= atLeast);
    life.last = now;

    return life.hour;
  }
}

/** The requests a session file holds, oldest first: one per answer. */
export function pastRequests(branch: readonly unknown[]): PastRequest[] {
  return branch.flatMap((entry) => {
    if (!isRecord(entry) || !isRecord(entry.message) || entry.message.role !== "assistant") return [];

    const { timestamp, usage } = entry.message;
    if (typeof timestamp !== "number") return [];

    const count = (value: unknown) => (typeof value === "number" ? value : 0);
    const tokens = isRecord(usage) ? count(usage.input) + count(usage.cacheRead) + count(usage.cacheWrite) + count(usage.output) : 0;

    return [{ at: timestamp, tokens }];
  });
}

/**
 * Whether a request carries the session's own system prompt: a turn of its
 * conversation, or a side request that reads the same cache. Titles and other
 * side requests have a prompt of their own and never touch that cache.
 */
export function inConversation(payload: Record<string, unknown>, systemPrompt: string): boolean {
  const first = Array.isArray(payload.messages) ? (payload.messages as unknown[])[0] : undefined;
  const system = payload.system ?? (isRecord(first) && (first.role === "system" || first.role === "developer") ? first.content : undefined);
  const texts = Array.isArray(system) ? system.map((block) => (isRecord(block) ? block.text : undefined)) : [system];
  // omp breaks up markup such as <thinking> in what it sends with an invisible space.
  const visible = (text: string) => text.replaceAll("\u200b", "");
  const start = visible(systemPrompt.trim()).slice(0, 200);

  return start !== "" && texts.some((text) => typeof text === "string" && visible(text).includes(start));
}

/**
 * The request asking for a one-hour prompt cache; undefined when it already
 * names a lifetime or has nothing to cache. On Anthropic Messages every cache
 * marker gets it, since an hour may not follow 5 minutes. Chat Completions has
 * no markers: the Gateway turns its longest retention into an hour.
 */
export function withHourCache(wire: string, payload: Record<string, unknown>): Record<string, unknown> | undefined {
  if (wire !== "anthropic-messages") {
    return payload.prompt_cache_retention === undefined ? { ...payload, prompt_cache_retention: "24h" } : undefined;
  }

  const lifetimes: unknown[] = [];
  const raise = <T>(value: T): T => {
    if (!isRecord(value) || !isRecord(value.cache_control)) return value;

    lifetimes.push(value.cache_control.ttl);

    return { ...value, cache_control: { ...value.cache_control, ttl: "1h" } };
  };
  const each = (value: unknown): unknown => (Array.isArray(value) ? value.map((block: unknown) => raise(block)) : value);

  const raised: Record<string, unknown> = raise(payload);
  const out = {
    ...raised,
    ...("system" in payload ? { system: each(payload.system) } : {}),
    ...("tools" in payload ? { tools: each(payload.tools) } : {}),
    messages: Array.isArray(payload.messages)
      ? payload.messages.map((message: unknown) => (isRecord(message) ? { ...message, content: each(message.content) } : message))
      : payload.messages,
  };

  return lifetimes.length > 0 && lifetimes.every((ttl) => ttl === undefined) ? out : undefined;
}

/**
 * How a Claude model thinks, by the family and version in its ID (undefined
 * for any other model): opus45 takes a budget with an effort; the other
 * manual models (3.7, 4.x before 4.6) take a budget only; `always` models
 * refuse disabled thinking. The rule is OpenCode 2.1.3's
 * (packages/core/src/variant.ts), on the gateway's model ID.
 */
export function claudeThinking(id: string): { major: number; opus45: boolean; manual: boolean; always: boolean } | undefined {
  const familyFirst = /(?:claude-)?(opus|sonnet|haiku|fable|mythos)-(\d+)(?:[.-](\d+))?/i.exec(id);
  const versionFirst = /claude-(\d+)(?:[.-](\d+))?-(opus|sonnet|haiku|fable|mythos)/i.exec(id);
  const family = (familyFirst?.[1] ?? versionFirst?.[3])?.toLowerCase();
  const preview = id.toLowerCase().includes("mythos-preview");

  if (family === undefined && !preview) return undefined;

  const major = Number(familyFirst?.[2] ?? versionFirst?.[1]);
  const minor = Number(familyFirst?.[3] ?? versionFirst?.[2] ?? 0);

  return {
    major,
    opus45: family === "opus" && major === 4 && minor === 5,
    manual: (major === 3 && minor === 7) || (major === 4 && minor < 6),
    always:
      preview ||
      family === "fable" ||
      family === "mythos" ||
      ((family === "opus" || family === "sonnet") && (major > 5 || (major === 5 && minor >= 5))),
  };
}

type ListedModel = {
  readonly id: string;
  readonly modelSlug: string | null;
  readonly name: string;
  readonly displayName: string;
  readonly members?: readonly string[];
  readonly protocols: readonly string[];
  readonly endpointTypes: readonly string[];
  readonly reasoningLevels: readonly string[];
  readonly defaultLevel: string;
  readonly ownedBy: string;
  readonly contextLength: number;
  readonly facts: ModelFacts;
};

// usdPerMillion reads a price in micros of a dollar per million tokens.
function usdPerMillion(micros: unknown): number | undefined {
  return typeof micros === "number" && Number.isSafeInteger(micros) && micros >= 0 && micros <= maxUSDPerMillion * 1e6
    ? micros / 1e6
    : undefined;
}

/**
 * The model's price, or undefined unless every listed rate is valid USD. A
 * cache rate the gateway leaves out counts as plain input: a cost cap then
 * stops a run early rather than never.
 */
function modelCost(pricing: unknown): ModelCost | undefined {
  if (!isRecord(pricing) || pricing.currency !== "USD") return undefined;

  const input = usdPerMillion(pricing.input_micros_per_million);
  const output = usdPerMillion(pricing.output_micros_per_million);
  const cacheRead = usdPerMillion(pricing.cache_read_micros_per_million ?? pricing.input_micros_per_million);
  const cacheWrite = usdPerMillion(pricing.cache_write_micros_per_million ?? pricing.input_micros_per_million);

  return input === undefined || output === undefined || cacheRead === undefined || cacheWrite === undefined
    ? undefined
    : { input, output, cacheRead, cacheWrite };
}

/** The facts of one listed model; one that is missing or absurd is left out. */
export function modelFacts(entry: Record<string, unknown>): ModelFacts {
  const output = entry.max_output_tokens;
  const cost = modelCost(entry.pricing);
  const serving = strings(entry.serving_models);

  return {
    ...(Array.isArray(entry.input_modalities) ? { images: entry.input_modalities.includes("image") } : {}),
    ...(typeof output === "number" && Number.isSafeInteger(output) && output > 0 && output <= maxOutputTokens
      ? { maxOutputTokens: output }
      : {}),
    ...(cost ? { cost } : {}),
    ...(anthropicOnly(entry) ? { anthropic: true } : {}),
    ...(entry.harness_context === true ? { harnessContext: true } : {}),
    ...(serving.length > 0 ? { servingModels: serving } : {}),
  };
}

/**
 * A listed name says its first model's provider, but any of its models may
 * serve a request. One connection has one provider, and so has a row's own ID
 * or a Virtual Model (the only IDs with a slash): the Gateway names itself for
 * a Virtual Model of several.
 */
function anthropicOnly({ id, hep_credential: credential }: Record<string, unknown>): boolean {
  if (!isRecord(credential) || credential.provider !== "anthropic") return false;

  return (typeof credential.connection_id === "string" && credential.connection_id !== "") || (typeof id === "string" && id.includes("/"));
}

function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string") : [];
}

function listed(entry: Record<string, unknown>): ListedModel {
  const text = (key: string) => {
    const value = entry[key];

    return typeof value === "string" ? value : "";
  };
  const contextLength = entry.context_length;

  return {
    id: text("id"),
    modelSlug: typeof entry.model_slug === "string" ? entry.model_slug : null,
    name: text("name"),
    displayName: text("display_name"),
    // Go's harnessView tells slugs from rows by a non-null members array.
    members: Array.isArray(entry.members) ? strings(entry.members) : undefined,
    protocols: strings(entry.protocols),
    endpointTypes: strings(entry.supported_endpoint_types),
    reasoningLevels: strings(entry.supported_reasoning_levels),
    defaultLevel: text("default_reasoning_level"),
    ownedBy: text("owned_by") || text("maker"),
    contextLength: typeof contextLength === "number" && Number.isSafeInteger(contextLength) && contextLength > 0 ? contextLength : 0,
    facts: modelFacts(entry),
  };
}

// chats reports whether a row serves a protocol a harness chats through. A
// row without protocols (a gateway before they were listed) does.
function chats(row: ListedModel): boolean {
  return row.protocols.length === 0 || row.protocols.some((p) => p === "chat" || p === "responses" || p === "messages");
}

/**
 * The harness model list from a /v1/models `data` array, exactly like hep's Go
 * harnessView (internal/gateway/models.go): slugs (facts from their first
 * member row, left out when that row serves no chat protocol) and rows in no
 * slug that chat, sorted by ID, without IDs a harness configuration cannot
 * hold. The `?view=harness` rows pass through unchanged: they are rows in no
 * slug without protocols.
 */
export function harnessView(data: readonly unknown[]): { models: GatewayModel[]; skipped: string[] } {
  const entries = data.filter(isRecord).map(listed);
  const rows = new Map<string, ListedModel>();

  for (const entry of entries) {
    if (entry.members === undefined) rows.set(entry.id, entry);
  }

  const kept: Omit<GatewayModel, "wire" | "reasoning">[] = [];

  for (const entry of entries) {
    if (entry.id === "") continue;

    if (entry.members !== undefined) {
      const row = entry.members.length > 0 ? rows.get(entry.members[0]) : undefined;
      if (row !== undefined && !chats(row)) continue;

      kept.push({
        id: entry.id,
        name: entry.displayName,
        contextLength: row && row.contextLength > 0 ? row.contextLength : undefined,
        endpointTypes: row?.endpointTypes ?? [],
        reasoningLevels: row?.reasoningLevels ?? [],
        defaultReasoningLevel: row && row.defaultLevel !== "" ? row.defaultLevel : undefined,
        // The maker is the member row's, else the slug's.
        ownedBy: (row && row.ownedBy !== "" ? row.ownedBy : entry.ownedBy) || undefined,
        ...row?.facts,
      });
    } else if (entry.modelSlug === null && chats(entry)) {
      kept.push({
        id: entry.id,
        name: entry.displayName || entry.name,
        contextLength: entry.contextLength || undefined,
        endpointTypes: entry.endpointTypes,
        reasoningLevels: entry.reasoningLevels,
        defaultReasoningLevel: entry.defaultLevel || undefined,
        ownedBy: entry.ownedBy || undefined,
        ...entry.facts,
      });
    }
  }

  kept.sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));

  const models: GatewayModel[] = [];
  const skipped: string[] = [];

  for (const model of kept) {
    if (!validModelID.test(model.id)) {
      skipped.push(model.id);
      continue;
    }

    models.push({
      ...model,
      name: displayText(model.name) || model.id,
      wire: modelWire(model.id, model.endpointTypes, model.ownedBy),
      reasoning: model.reasoningLevels.some((level) => level !== "none"),
    });
  }

  return { models, skipped };
}

/** A model list a harness is updating: when it is done, or the prompts stop waiting for it. */
export type ListUpdate = { readonly done: Promise<void>; readonly settled: Promise<void>; finished(): boolean };

/** Starts an update. Every prompt that waits for it shares one deadline, five seconds from now. */
export function listUpdate(update: Promise<unknown>): ListUpdate {
  // A failed update leaves the saved list in use.
  let finished = false;
  const finish = () => {
    finished = true;
  };
  const done = update.then(finish, finish);

  return {
    done,
    settled: Promise.race([done, new Promise<void>((resolve) => setTimeout(resolve, listWaitMs).unref())]),
    finished: () => finished,
  };
}

const accountOf = ({ sub, wid }: Claims) => JSON.stringify([sub, wid]);

/** Whose models a token lists: its account and workspace. */
export function listOwner(accessToken: string): string {
  const claims = decodeClaims(accessToken);

  return claims.sub === undefined ? accessToken : accountOf(claims);
}

/** The model of a session and the same model in the current list, compared by what a listing says about it. */
export function sameFacts(used: SessionModel, listed: SessionModel): boolean {
  const facts = ({ cost, maxTokens, input, reasoning, thinking, compat }: SessionModel) => {
    const refuses = (key: string) => isRecord(compat) && compat[key] === false;

    return JSON.stringify([
      cost,
      maxTokens,
      input,
      reasoning,
      thinking,
      refuses("supportsForcedToolChoice"),
      refuses("supportsSamplingParams"),
    ]);
  };

  return facts(used) === facts(listed);
}

/** What omp's and Pi's models share. */
type SessionModel = {
  readonly cost: unknown;
  readonly maxTokens?: unknown;
  readonly input: unknown;
  readonly reasoning?: unknown;
  readonly thinking?: unknown;
  readonly compat?: unknown;
};

// The output limit of a model whose own the gateway does not list.
const unlistedOutputTokens = 16_384;
/**
 * The most output a harness asks for unless the person raises it there. A
 * request's limit is also what it can cost: the gateway may charge a cancelled
 * request its whole ceiling, and it sizes some Claude thinking budgets as a
 * share of the limit. So a model's full 64,000 or 128,000 is not the default.
 */
const defaultOutputTokens = 32_000;

/** The output limit an adapter gives its harness for model. */
export function outputLimit(model: GatewayModel, contextWindow: number): number {
  return Math.min(model.maxOutputTokens ?? unlistedOutputTokens, defaultOutputTokens, contextWindow);
}

/** The issuer's discovery document; each flow checks only the endpoints it uses. */
type Discovery = Readonly<Record<string, unknown>>;

type Reply = {
  readonly status: number;
  readonly headers: Headers;
  readonly body: unknown;
};

/** The hepos Gateway client for one installed profile. */
export function createGateway(profile: Profile, options: GatewayOptions = {}): Gateway {
  const fetchImpl = options.fetch ?? globalThis.fetch;
  const now = options.now ?? Date.now;
  const sleep = options.sleep ?? ((ms: number, signal?: AbortSignal) => delay(ms, undefined, { signal }));
  const host = options.hostname ?? hostname;
  const status = new StatusFile(profile, now);
  let discovered: Promise<Discovery> | undefined;

  // call fetches only URLs on the issuer (discovery checks its endpoints) or
  // the gateway, never following a redirect elsewhere.
  async function call(url: URL, init: RequestInit, limit: number, signal?: AbortSignal): Promise<Reply> {
    const timeout = AbortSignal.timeout(requestTimeoutMs);
    const bounded = signal ? AbortSignal.any([signal, timeout]) : timeout;
    let response: Response;

    try {
      response = await fetchImpl(url, { ...init, redirect: "error", signal: bounded });
    } catch {
      if (signal?.aborted) throw cancelled();

      throw new GatewayError("network", `hepos Gateway: could not reach ${url.origin}`);
    }

    let text: string;

    try {
      text = await readLimited(response, limit);
    } catch (error) {
      if (signal?.aborted) throw cancelled();
      if (error instanceof GatewayError) throw error;

      throw new GatewayError("network", `hepos Gateway: could not read the answer from ${url.origin}`);
    }

    let body: unknown;

    try {
      body = text === "" ? undefined : JSON.parse(text);
    } catch {
      body = undefined;
    }

    return { status: response.status, headers: response.headers, body };
  }

  function post(url: URL, form: Record<string, string>, signal?: AbortSignal): Promise<Reply> {
    return call(
      url,
      {
        method: "POST",
        headers: { Accept: "application/json", "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ client_id: profile.client_id, ...form }).toString(),
      },
      tokenBodyLimit,
      signal,
    );
  }

  // discover shares one issuer discovery among callers. The request runs
  // under its own timeout only; each caller stops waiting on its own signal,
  // so cancelling one sign-in never fails another, and only a completed
  // discovery stays cached.
  function discover(signal?: AbortSignal): Promise<Discovery> {
    // A caller already cancelled never starts (or joins) discovery.
    if (signal?.aborted) return Promise.reject(cancelled());

    discovered ??= (async () => {
      const url = new URL("/.well-known/openid-configuration", profile.issuer);
      const reply = await call(url, { headers: { Accept: "application/json" } }, tokenBodyLimit);
      const body = reply.body;

      if (reply.status !== 200 || !isRecord(body)) {
        throw new GatewayError("http", `hepos Gateway: issuer discovery at ${profile.issuer} failed (HTTP ${String(reply.status)})`);
      }

      return body;
    })();

    // A failed discovery is retried on the next call.
    discovered.catch(() => {
      discovered = undefined;
    });

    if (signal === undefined) return discovered;

    const { promise, reject } = Promise.withResolvers<never>();
    const abort = () => {
      reject(cancelled());
    };

    signal.addEventListener("abort", abort, { once: true });

    return Promise.race([discovered, promise]).finally(() => {
      signal.removeEventListener("abort", abort);
    });
  }

  // endpoint is the discovered endpoint key, checked only by the flow that
  // uses it (a bad one breaks only that flow): on the issuer's origin, https
  // or loopback http. missing names what an issuer without it lacks.
  // A required endpoint that is missing or refused evicts the cached
  // discovery document, so the next attempt asks the issuer again.
  async function endpoint(key: string, missing: string, signal?: AbortSignal): Promise<URL> {
    const document = discover(signal);
    const value = (await document)[key];
    const refuse = (message: string) => {
      discovered = undefined;

      return new GatewayError("protocol", `hepos Gateway: ${message}`);
    };

    if (value === undefined) throw refuse(missing);

    let url: URL;

    try {
      if (typeof value !== "string") throw new TypeError(key);
      url = new URL(value);
    } catch {
      throw refuse(`the issuer's ${key} is invalid`);
    }

    if (url.origin !== profile.issuer || !allowedScheme(url)) {
      throw refuse(`the issuer's ${key} is not on ${profile.issuer}; refusing it`);
    }

    return url;
  }

  // revokeRefresh signs refreshToken out at the issuer (RFC 7009); record
  // tells hep status, unless the sign-in was never the harness's.
  async function revokeRefresh(refreshToken: string, signal?: AbortSignal, record = true): Promise<void> {
    const revocation = await endpoint("revocation_endpoint", "the issuer advertises no revocation endpoint", signal);
    const reply = await post(revocation, { token: refreshToken, token_type_hint: "refresh_token" }, signal);

    if (reply.status !== 200) throw oauthFailure(reply, "sign-out");

    if (record) await status.signedOut();
  }

  const tokenEndpoint = (signal?: AbortSignal) =>
    endpoint("token_endpoint", `the issuer at ${profile.issuer} advertises no token endpoint`, signal);

  // issue reads a token answer; record tells hep status who signed in,
  // except for a browser sign-in until the caller takes it (published).
  function issue(reply: Reply, previousRefresh?: string, record = true): Tokens {
    const body = isRecord(reply.body) ? reply.body : {};
    const access = body.access_token;
    const refresh = body.refresh_token ?? previousRefresh;
    const tokenType = body.token_type;

    if (
      typeof access !== "string" ||
      access === "" ||
      typeof refresh !== "string" ||
      refresh === "" ||
      (tokenType !== undefined && (typeof tokenType !== "string" || tokenType.toLowerCase() !== "bearer"))
    ) {
      throw new GatewayError("protocol", "hepos Gateway: the issuer's token answer is invalid");
    }

    const issuedAt = now();
    const claims = decodeClaims(access);
    // The lifetime is the shorter of expires_in and the token's own exp, at
    // most an hour; an exp already past (clock skew) is ignored.
    const shortest = Math.min(
      typeof body.expires_in === "number" && body.expires_in > 0 ? body.expires_in * 1000 : Infinity,
      claims.exp !== undefined && claims.exp * 1000 > issuedAt ? claims.exp * 1000 - issuedAt : Infinity,
    );
    const lifetimeMs = Math.min(shortest === Infinity ? defaultLifetimeMs : shortest, maxLifetimeMs);
    const expires = issuedAt + lifetimeMs;

    // Not awaited: a hung status path must never stall sign-in.
    if (record) void status.signedIn(claims, expires);

    return { access, refresh, expires };
  }

  // published tells hep status about tokens a browser sign-in delivers.
  const published = (tokens: Tokens) => {
    void status.signedIn(decodeClaims(tokens.access), tokens.expires);
  };

  function oauthFailure(reply: Reply, action: string): GatewayError {
    const code = isRecord(reply.body) ? reply.body.error : undefined;
    const named = typeof code === "string" && oauthErrorCode.test(code) ? `: ${code}` : "";

    return new GatewayError("http", `hepos Gateway: ${action} failed (HTTP ${String(reply.status)}${named})`);
  }

  return {
    profile,
    openaiBaseUrl: `${profile.gateway}/v1`,
    anthropicBaseUrl: profile.gateway,
    headers: { "X-Harness-ID": profile.harness },

    browserSignIn: () => browserSignIn(options.env ?? process.env, options.platform ?? process.platform),

    async startBrowserLogin(signal) {
      const authorization = await endpoint(
        "authorization_endpoint",
        `the issuer at ${profile.issuer} advertises no browser sign-in`,
        signal,
      );
      const token = await tokenEndpoint(signal);
      const verifier = randomBytes(32).toString("base64url");
      const state = randomBytes(32).toString("base64url");
      const lifetime = AbortSignal.timeout(options.browserTimeoutMs ?? browserTimeoutMs);
      const stopped = signal ? AbortSignal.any([signal, lifetime]) : lifetime;
      const callback = await listenLoopback(profile.name, stopped);
      const redirectUri = `http://127.0.0.1:${String(callback.port)}${callbackPath}`;
      const url = new URL(authorization);

      for (const [name, value] of Object.entries({
        response_type: "code",
        client_id: profile.client_id,
        redirect_uri: redirectUri,
        scope,
        state,
        code_challenge: createHash("sha256").update(verifier).digest("base64url"),
        code_challenge_method: "S256",
        resource,
        hep_device_name: deviceName(host()),
      })) {
        url.searchParams.set(name, value);
      }

      // redeem exchanges the one callback that carried this sign-in's state.
      const redeem = async (query: URLSearchParams): Promise<Tokens> => {
        const error = query.get("error");

        if (error !== null) {
          if (error === "access_denied") throw new GatewayError("denied", "hepos Gateway: sign-in was denied");

          const named = oauthErrorCode.test(error) ? `: ${error}` : "";

          throw new GatewayError("http", `hepos Gateway: browser sign-in failed${named}`);
        }

        const code = query.get("code");
        if (code === null || code === "") {
          throw new GatewayError("protocol", "hepos Gateway: the browser sign-in returned no code");
        }

        // Once started, the exchange runs to its own timeout: cut short, the
        // issuer could still mint a sign-in nobody holds. One the caller no
        // longer waits for is revoked (discard).
        const reply = await post(token, {
          grant_type: "authorization_code",
          code,
          redirect_uri: redirectUri,
          code_verifier: verifier,
          resource,
        });

        if (reply.status !== 200) throw oauthFailure(reply, "browser sign-in");

        // Unrecorded until delivered: one nobody takes never was the harness's.
        return issue(reply, undefined, false);
      };

      // discard revokes tokens the caller stopped waiting for, telling hep
      // status nothing (the harness may hold an earlier, valid sign-in); at
      // worst the sign-in ends on its own after its idle limit.
      const discard = async (tokens: Tokens) => {
        await revokeRefresh(tokens.refresh, undefined, false).catch(() => undefined);
      };

      const result = callback.wait(state, redeem, discard);

      // Only tokens delivered to the caller reach hep status; complete
      // observes failures, this only keeps an unawaited one quiet.
      result.then(published, () => undefined);

      return {
        url: url.href,
        redirectUri,
        submit: (redirectUrl) => {
          callback.submit(redirectUrl, redirectUri);
        },
        async complete(completeSignal) {
          if (completeSignal === undefined) return result;

          const { promise, reject } = Promise.withResolvers<never>();
          const abort = () => {
            callback.cancel();
            reject(cancelled());
          };

          if (completeSignal.aborted) abort();

          completeSignal.addEventListener("abort", abort, { once: true });

          return Promise.race([result, promise]).finally(() => {
            completeSignal.removeEventListener("abort", abort);
          });
        },
      };
    },

    async startDeviceLogin(signal) {
      const device = await endpoint(
        "device_authorization_endpoint",
        `the issuer at ${profile.issuer} advertises no device sign-in`,
        signal,
      );
      const token = await tokenEndpoint(signal);
      const reply = await post(device, { scope, resource, hep_device_name: deviceName(host()) }, signal);
      const body = isRecord(reply.body) ? reply.body : {};

      if (reply.status !== 200) throw oauthFailure(reply, "device sign-in");

      const deviceCode = body.device_code;
      const userCode = body.user_code;
      const verificationUri = verificationURL(body.verification_uri, profile.issuer);
      const complete =
        body.verification_uri_complete === undefined ? undefined : verificationURL(body.verification_uri_complete, profile.issuer);
      const expiresIn = body.expires_in;

      if (
        typeof deviceCode !== "string" ||
        deviceCode === "" ||
        typeof userCode !== "string" ||
        !userCodePattern.test(userCode) ||
        verificationUri === undefined ||
        (body.verification_uri_complete !== undefined && complete === undefined) ||
        typeof expiresIn !== "number" ||
        !(expiresIn > 0)
      ) {
        throw new GatewayError("protocol", "hepos Gateway: the issuer's device answer is invalid");
      }

      const interval =
        typeof body.interval === "number" && Number.isFinite(body.interval)
          ? Math.min(Math.max(body.interval, minIntervalSeconds), maxIntervalSeconds)
          : defaultIntervalSeconds;
      const deadline = now() + expiresIn * 1000;

      return {
        userCode,
        verificationUri,
        verificationUriComplete: complete,
        expiresInSeconds: expiresIn,
        intervalSeconds: interval,

        async complete(pollSignal) {
          let wait = interval * 1000;

          for (;;) {
            // Neither the wait nor the poll outlives the code.
            try {
              await sleep(Math.min(wait, Math.max(deadline - now(), 0)), pollSignal);
            } catch {
              throw cancelled();
            }

            if (pollSignal?.aborted) throw cancelled();
            if (now() >= deadline) throw expired();

            const lifetime = AbortSignal.timeout(deadline - now());
            let poll: Reply;

            try {
              poll = await post(
                token,
                { grant_type: deviceGrant, device_code: deviceCode },
                pollSignal ? AbortSignal.any([pollSignal, lifetime]) : lifetime,
              );
            } catch (error) {
              if (lifetime.aborted && !pollSignal?.aborted) throw expired();

              throw error;
            }

            if (poll.status === 200) return issue(poll);

            const error = isRecord(poll.body) ? poll.body.error : undefined;

            switch (error) {
              case "authorization_pending":
                continue;
              case "slow_down":
                wait += slowDownMs;
                continue;
              case "access_denied":
                throw new GatewayError("denied", "hepos Gateway: sign-in was denied");
              case "expired_token":
                throw expired();
              default:
                throw oauthFailure(poll, "device sign-in");
            }
          }
        },
      };
    },

    async refresh(refreshToken, signal) {
      // Whoever signs in while this renewal runs is the one hep status names.
      const replaced = status.signInsSince();
      const reply = await post(await tokenEndpoint(signal), { grant_type: "refresh_token", refresh_token: refreshToken, resource }, signal);

      if (reply.status === 200) {
        const tokens = issue(reply, refreshToken, false);

        if (!replaced(decodeClaims(tokens.access))) published(tokens);

        return tokens;
      }

      if (isRecord(reply.body) && reply.body.error === "invalid_grant") {
        if (!replaced()) await status.signedOut();

        throw new GatewayError("signed_out", "hepos Gateway: the sign-in has ended; sign in again");
      }

      throw oauthFailure(reply, "token refresh");
    },

    revoke: revokeRefresh,

    signedOut: () => status.signedOut(),

    signedIn: (accessToken) => {
      const claims = decodeClaims(accessToken);

      return status.signedIn(claims, claims.exp === undefined ? undefined : claims.exp * 1000);
    },

    statusWritten: () => status.written(),

    hostTokens: (tokens, hostSkewMs, pastExpiry) => hostTokens(tokens, hostSkewMs, now(), pastExpiry),

    listDue: (reader, retryFailed) => status.listDue(listReader(reader), retryFailed),

    listFailed: (reader, message) => status.listFailed(listReader(reader), message),

    listedFree: (reader, id) => status.listedFree(listReader(reader), id),

    servedByAnthropic: (id) => status.names("anthropic", id),
    takesHarnessContext: (id) => status.names("harness_context", id),

    async models(accessToken, signal, reader) {
      const observation = status.beginListing(decodeClaims(accessToken));
      const named = reader === undefined ? {} : { reader: listReader(reader) };
      const url = new URL("/v1/models?view=harness", profile.gateway);
      let reply: Reply;

      try {
        reply = await call(
          url,
          {
            headers: {
              Accept: "application/json",
              Authorization: `Bearer ${accessToken}`,
              "X-Harness-ID": profile.harness,
            },
          },
          modelBodyLimit,
          signal,
        );
      } catch (error) {
        // The harness stopped waiting for the list; nobody cancelled a sign-in.
        const message = signal?.aborted ? listLate : (error as Error).message;

        await status.models(observation, { error: message, ...named });
        throw error;
      }

      const data = reply.status === 200 && isRecord(reply.body) ? reply.body.data : undefined;

      if (!Array.isArray(data)) {
        let failure: GatewayError;

        if (reply.status === 401) {
          failure = new GatewayError("unauthorized", `hepos Gateway: ${profile.gateway} refused the sign-in (HTTP 401)`);
        } else if (reply.status === 403) {
          // A valid sign-in the gateway denies the list: a product activation or
          // grant change may lift it without any credential change.
          failure = new GatewayError("forbidden", `hepos Gateway: ${profile.gateway} denied the model list (HTTP 403)`);
        } else if (reply.status !== 200) {
          failure = new GatewayError("http", `hepos Gateway: listing models at ${profile.gateway} failed (HTTP ${String(reply.status)})`);
        } else {
          failure = new GatewayError("protocol", `hepos Gateway: ${profile.gateway} answered an invalid model list`);
        }

        await status.models(observation, { error: failure.message, ...named });
        throw failure;
      }

      const { models } = harnessView(data);

      await status.models(observation, {
        count: models.length,
        workspace_id: workspaceID(reply.headers.get("Hep-Workspace-ID")),
        ...named,
        ...(reader === undefined
          ? {}
          : {
              free: models.flatMap(({ id, cost }) => (cost?.input === 0 && cost.output === 0 ? [id] : [])).slice(0, maxListedNames),
              anthropic: models.flatMap(({ id, anthropic }) => (anthropic ? [id] : [])).slice(0, maxListedNames),
              harness_context: models.flatMap(({ id, harnessContext }) => (harnessContext ? [id] : [])).slice(0, maxListedNames),
            }),
      });

      return models;
    },
  };
}

/** How a harness lets the person finish a browser sign-in by hand. */
export type BrowserFinish = {
  readonly signal?: AbortSignal;
  /**
   * Asks for the address the browser landed on, for a browser that cannot
   * reach the callback (another machine's); stops asking when its signal fires.
   */
  readonly manual?: (signal: AbortSignal) => Promise<string>;
  /** Tells the person why a pasted address was not taken. */
  readonly report?: (message: string) => void;
};

/**
 * Runs a started browser sign-in to its end: the callback, or an address
 * the person pastes (asked for again when it is not this sign-in's).
 */
export async function finishBrowserLogin(login: BrowserLogin, finish: BrowserFinish = {}): Promise<Tokens> {
  const done = new AbortController();
  const ask = finish.manual;

  if (ask !== undefined) {
    const stop = finish.signal ? AbortSignal.any([done.signal, finish.signal]) : done.signal;

    void (async () => {
      while (!stop.aborted) {
        let pasted: string;

        try {
          pasted = await ask(stop);
        } catch {
          return;
        }

        if (aborted(stop)) return;

        try {
          login.submit(pasted);

          return;
        } catch (error) {
          finish.report?.(error instanceof GatewayError ? error.message : "hepos Gateway: that address was not taken");
        }
      }
    })();
  }

  try {
    return await login.complete(finish.signal);
  } finally {
    done.abort();
  }
}

/**
 * Whether a browser on this machine can reach a loopback callback: not over
 * SSH (the browser would be another machine's), not on Linux or BSD without
 * a display (WSL opens the Windows browser, which reaches WSL's loopback),
 * and not when HEPOS_GATEWAY_DEVICE_LOGIN=1 asks for the device grant.
 */
export function browserSignIn(env: Readonly<Record<string, string | undefined>>, platform: string): boolean {
  const set = (name: string) => (env[name] ?? "") !== "";

  if (env.HEPOS_GATEWAY_DEVICE_LOGIN === "1") return false;
  if (set("SSH_CONNECTION") || set("SSH_CLIENT") || set("SSH_TTY")) return false;
  if (platform === "darwin" || platform === "win32") return true;

  return set("DISPLAY") || set("WAYLAND_DISPLAY") || set("WSL_DISTRO_NAME");
}

/** The loopback callback of one browser sign-in. */
type LoopbackCallback = {
  readonly port: number;
  /**
   * Resolves with redeem's result for the first callback (or pasted URL)
   * carrying state, then closes; rejects when the sign-in is stopped. Tokens
   * redeemed after the caller stopped waiting go to discard instead.
   */
  wait(state: string, redeem: (query: URLSearchParams) => Promise<Tokens>, discard: (tokens: Tokens) => Promise<void>): Promise<Tokens>;
  submit(redirectUrl: string, redirectUri: string): void;
  cancel(): void;
};

// listenLoopback serves GET /callback on 127.0.0.1 at a port the system
// picks. It answers only requests whose Host is that address and port (no DNS
// rebinding), takes exactly one callback with the sign-in's state, answers
// the browser once the code is redeemed (or refused), and closes when the
// sign-in ends or stopped fires (cancellation or the five-minute limit). A
// redemption already running when the caller stops is let finish, its
// tokens discarded and the browser told the sign-in did not complete.
async function listenLoopback(name: string, stopped: AbortSignal): Promise<LoopbackCallback> {
  if (stopped.aborted) throw cancelled();

  const server: Server = createServer();
  const { promise: listening, resolve: ready, reject: failed } = Promise.withResolvers<undefined>();

  server.once("error", failed);
  server.listen({ host: "127.0.0.1", port: 0, exclusive: true }, () => {
    ready(undefined);
  });

  try {
    await listening;
  } catch {
    throw new GatewayError("network", "hepos Gateway: could not listen on 127.0.0.1 for the browser sign-in");
  }

  // Stopped while binding: the abort listener below would never hear it.
  if (aborted(stopped)) {
    server.close();
    throw stoppedError(stopped);
  }

  const address = server.address();
  const port = typeof address === "object" && address !== null ? address.port : 0;
  const { promise: result, resolve, reject } = Promise.withResolvers<Tokens>();
  let expected: string | undefined;
  let redeem: ((query: URLSearchParams) => Promise<Tokens>) | undefined;
  let discard: ((tokens: Tokens) => Promise<void>) | undefined;
  let taken = false;
  let closed = false;
  // abandoned: the caller stopped waiting (cancelled, timed out).
  let abandoned = false;

  // close stops listening. The connection answering the callback ends once
  // its page is sent (Connection: close); force also drops connections still
  // open, when the sign-in is stopped before a callback was taken.
  const close = (force = false) => {
    if (!closed) {
      closed = true;
      server.close();
    }

    if (force) server.closeAllConnections();
    else server.closeIdleConnections();
  };

  // abandon ends the caller's wait with error. A callback already taken
  // keeps its connection: its redemption finishes and answers it.
  const abandon = (error: GatewayError) => {
    abandoned = true;
    stopped.removeEventListener("abort", stop);
    close(!taken);
    reject(error);
  };

  const stop = () => {
    abandon(stoppedError(stopped));
  };

  stopped.addEventListener("abort", stop, { once: true });

  // take redeems the one accepted callback; answer, when set, tells the browser.
  const take = (query: URLSearchParams, answer?: (ok: boolean, message: string) => void) => {
    taken = true;

    const run = redeem;
    if (run === undefined) return;

    void run(query)
      .then(
        async (tokens) => {
          if (abandoned) {
            // Nobody stores them: signed out at once, never shown as a success.
            await discard?.(tokens);
            answer?.(false, "Your terminal stopped waiting for this sign-in. Return to it and sign in again.");

            return;
          }

          answer?.(true, `You are signed in to ${name}. You can close this window and return to your terminal.`);
          resolve(tokens);
        },
        (error: unknown) => {
          const failure = error instanceof GatewayError ? error : new GatewayError("protocol", "hepos Gateway: browser sign-in failed");

          answer?.(false, `${failure.message}. Return to your terminal and sign in again.`);
          reject(failure);
        },
      )
      .finally(() => {
        stopped.removeEventListener("abort", stop);
        close();
      });
  };

  server.on("request", (request: IncomingMessage, response: ServerResponse) => {
    const reply = (status: number, ok: boolean, message: string) => {
      page(response, status, ok, name, message);
    };

    if (request.headers.host !== `127.0.0.1:${String(port)}`) {
      reply(400, false, "This address does not serve the sign-in.");
      return;
    }

    let target: URL;

    try {
      target = new URL(request.url ?? "/", `http://127.0.0.1:${String(port)}`);
    } catch {
      reply(400, false, "This address does not serve the sign-in.");
      return;
    }

    if (request.method !== "GET" || target.pathname !== callbackPath) {
      reply(404, false, "Not found.");
      return;
    }
    if (taken || closed) {
      reply(410, false, "This sign-in has already finished.");
      return;
    }

    // Another state is not this sign-in's: refused, and the sign-in waits on.
    if (expected === undefined || target.searchParams.get("state") !== expected) {
      reply(400, false, "This sign-in link is not the one your terminal started.");
      return;
    }

    take(target.searchParams, (ok, message) => {
      reply(ok ? 200 : 400, ok, message);
    });
  });

  return {
    port,
    wait(state, run, drop) {
      expected = state;
      redeem = run;
      discard = drop;

      return result;
    },
    submit(redirectUrl, redirectUri) {
      let target: URL;

      try {
        target = new URL(redirectUrl.trim());
      } catch {
        throw new GatewayError("protocol", "hepos Gateway: paste the whole address the browser landed on");
      }

      if (`${target.origin}${target.pathname}` !== redirectUri) {
        throw new GatewayError("protocol", "hepos Gateway: that address is not this sign-in's callback");
      }

      if (taken || closed) throw new GatewayError("protocol", "hepos Gateway: this sign-in has already finished");
      if (target.searchParams.get("state") !== expected) {
        throw new GatewayError("protocol", "hepos Gateway: that address is not from the sign-in your terminal started");
      }

      take(target.searchParams);
    },
    cancel: () => {
      abandon(cancelled());
    },
  };
}

// page answers the browser with a small self-contained page: no script, no
// external resource, nothing cached, nothing sent onward.
function page(response: ServerResponse, status: number, ok: boolean, name: string, message: string): void {
  const escape = (text: string) => displayText(text).replace(/[&<>"']/g, (c) => `&#${String(c.charCodeAt(0))};`);
  const title = ok ? `Signed in to ${name}` : `${name}: sign-in not completed`;
  const body =
    `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>${escape(title)}</title>` +
    `<meta name="viewport" content="width=device-width,initial-scale=1"><style>` +
    `body{font-family:system-ui,sans-serif;margin:0;min-height:100vh;display:grid;place-items:center;` +
    `background:#0b0d10;color:#e8eaed}main{max-width:32rem;padding:2rem;text-align:center}` +
    `h1{font-size:1.4rem;margin:0 0 .75rem}p{color:#b6bcc6;line-height:1.5;margin:0}</style></head>` +
    `<body><main><h1>${escape(title)}</h1><p>${escape(message)}</p></main></body></html>`;

  response.writeHead(status, {
    "Content-Type": "text/html; charset=utf-8",
    "Cache-Control": "no-store",
    "Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'",
    "Referrer-Policy": "no-referrer",
    "X-Content-Type-Options": "nosniff",
    "X-Frame-Options": "DENY",
    Connection: "close",
  });
  response.end(body);
}

// verificationURL accepts a verification URI on the issuer's origin only.
function verificationURL(value: unknown, issuer: string): string | undefined {
  if (typeof value !== "string") return undefined;

  try {
    const url = new URL(value);

    return url.origin === issuer && allowedScheme(url) ? url.href : undefined;
  } catch {
    return undefined;
  }
}

/**
 * Text from the issuer or gateway made safe for a terminal or the status
 * file: no control, format or bidi characters, at most 128 code points.
 */
export function displayText(text: string): string {
  return Array.from(text.replace(/[\p{Cc}\p{Cf}]/gu, ""))
    .slice(0, 128)
    .join("");
}

/**
 * Credentials for a harness that refreshes `hostSkewMs` before `expires`,
 * shifted so it refreshes refreshLeadMs (at most half the remaining
 * lifetime) before the access token really expires. `expires` never passes
 * the token's own expiry unless `pastExpiry`: only for a host whose every use
 * of the token applies the skew (OpenCode: Integration.connection.resolve).
 * Pi uses a token up to `expires` before its model catalog, so it passes a
 * skew of 0.
 */
export function hostTokens(tokens: Tokens, hostSkewMs: number, now = Date.now(), pastExpiry = false): Tokens {
  // Whole milliseconds: OpenCode stores `expires` as an integer.
  const lead = Math.floor(Math.min(refreshLeadMs, Math.max(tokens.expires - now, 0) / 2));
  const shifted = tokens.expires - lead + hostSkewMs;

  return { ...tokens, expires: pastExpiry ? shifted : Math.min(shifted, tokens.expires) };
}

function cancelled(): GatewayError {
  return new GatewayError("cancelled", "hepos Gateway: sign-in was cancelled");
}

function expired(): GatewayError {
  return new GatewayError("expired", "hepos Gateway: the sign-in code expired; sign in again");
}

// aborted reads a signal TypeScript has narrowed before an await: it keeps
// that narrowing across the await, though the signal may abort meanwhile.
function aborted(signal: AbortSignal): boolean {
  return signal.aborted;
}

// stoppedError is why a browser sign-in's signal stopped it: its time limit or a cancellation.
function stoppedError(stopped: AbortSignal): GatewayError {
  return stopped.reason instanceof DOMException && stopped.reason.name === "TimeoutError" ? timedOut() : cancelled();
}

function timedOut(): GatewayError {
  return new GatewayError("expired", "hepos Gateway: the browser sign-in was not finished in time; sign in again");
}

async function readLimited(response: Response, limit: number): Promise<string> {
  if (response.body === null) return "";

  const reader = (response.body as ReadableStream<Uint8Array>).getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;

  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;

    size += value.byteLength;

    if (size > limit) {
      await reader.cancel();
      throw new GatewayError("protocol", "hepos Gateway: the answer is too large");
    }

    chunks.push(value);
  }

  return Buffer.concat(chunks).toString("utf8");
}

/** status_file content: never a token (hep status reads it). */
export type Status = {
  readonly version: 1;
  readonly signed_in: boolean;
  readonly subject: string | null;
  readonly workspace: string | null;
  readonly client_id: string;
  readonly session_expires_hint: null;
  readonly access_expires_at: string | null;
  readonly updated_at: string;
  readonly models: {
    readonly ok: boolean;
    readonly count: number;
    readonly checked_at: string;
    readonly error?: string;
    /** The workspace the Gateway admitted for this listing, never the token's display hint. */
    readonly workspace_id?: string;
    /** Who keeps this list and how it was read (see listReader). */
    readonly reader?: string;
    /** The models listed at a price of zero; the harness's own list cannot tell them from unpriced ones. */
    readonly free?: readonly string[];
    /** The models only Anthropic itself serves, kept while a listing fails. */
    readonly anthropic?: readonly string[];
    /** The models the Gateway takes harness_context for, kept likewise. */
    readonly harness_context?: readonly string[];
  } | null;
};

const listReader = (reader: string) => displayText(`${reader} list ${String(listVersion)}`);

function workspaceID(value: unknown): string | undefined {
  return typeof value === "string" &&
    /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(value) &&
    value !== "00000000-0000-0000-0000-000000000000"
    ? value.toLowerCase()
    : undefined;
}

/** One model listing: this process's request count when it started, and whose sign-in it ran on. */
type Listing = {
  readonly generation: number;
  readonly subject: string | null;
  readonly workspace: string | null;
};

// StatusFile writes profile.status_file (when set): directory mode 0700, file
// mode 0600, replaced atomically. Writes are chained so each one merges the
// previous; a failed write never fails sign-in, it only leaves status stale.
class StatusFile {
  private readonly profile: Profile;
  private readonly now: () => number;
  private chain: Promise<void> = Promise.resolve();
  private generation = 0;
  private signIns = 0;
  private account: string | undefined;

  constructor(profile: Profile, now: () => number) {
    this.profile = profile;
    this.now = now;
  }

  written(): Promise<void> {
    return this.chain;
  }

  /** Tells later whether another account than claims' has signed in through this process since now. */
  signInsSince(): (claims?: Claims) => boolean {
    const before = this.signIns;

    return (claims) => this.signIns !== before && (claims === undefined || accountOf(claims) !== this.account);
  }

  // listed is reader's last result, and how long ago it was, when the file has one.
  private async listed(reader: string) {
    const file = this.profile.status_file;
    const models = file === undefined ? null : (await this.read(file)).models;
    if (models?.reader !== reader) return undefined;

    const age = this.now() - Date.parse(models.checked_at);

    return age >= 0 ? { ...models, age } : undefined;
  }

  async listDue(reader: string, retryFailed = false): Promise<boolean> {
    const last = await this.listed(reader);
    if (last === undefined) return true;

    return last.ok ? last.age >= listMaxAgeMs : retryFailed || last.age >= listRetryMs;
  }

  async listedFree(reader: string, id: string): Promise<boolean> {
    return (await this.listed(reader))?.free?.includes(id) ?? false;
  }

  async names(list: "anthropic" | "harness_context", id: string): Promise<boolean> {
    const file = this.profile.status_file;

    return file !== undefined && ((await this.read(file)).models?.[list]?.includes(id) ?? false);
  }

  listFailed(reader: string, message: string): Promise<void> {
    const checkedAt = new Date(this.now()).toISOString();

    return this.update((current) => ({
      ...current,
      models: {
        ok: false,
        count: current.models?.count ?? 0,
        checked_at: checkedAt,
        reader,
        error: message.slice(0, 200),
        anthropic: current.models?.anthropic,
        harness_context: current.models?.harness_context,
      },
    }));
  }

  signedIn(claims: Claims, accessExpiresAt: number | undefined): Promise<void> {
    this.generation++;
    this.signIns++;
    this.account = accountOf(claims);
    const subject = claims.sub === undefined ? null : displayText(claims.sub);
    const workspace = claims.wid === undefined ? null : displayText(claims.wid);

    return this.update((current) => ({
      ...current,
      signed_in: true,
      subject,
      workspace,
      models: subject && workspace && current.subject === subject && current.workspace === workspace ? current.models : null,
      access_expires_at: accessExpiresAt === undefined ? null : new Date(accessExpiresAt).toISOString(),
    }));
  }

  signedOut(): Promise<void> {
    this.generation++;

    return this.update((current) => ({
      ...current,
      signed_in: false,
      subject: null,
      workspace: null,
      access_expires_at: null,
      models: null,
    }));
  }

  /** Starts a listing with the access token's claims, the sign-in its result belongs to. */
  beginListing(claims: Claims): Listing {
    this.generation++;

    return {
      generation: this.generation,
      subject: claims.sub === undefined ? null : displayText(claims.sub),
      workspace: claims.wid === undefined ? null : displayText(claims.wid),
    };
  }

  models(
    observation: Listing,
    result: (
      | { count: number; workspace_id?: string; free?: string[]; anthropic?: string[]; harness_context?: string[] }
      | { error: string }
    ) & { reader?: string },
  ): Promise<void> {
    // A sign-in, sign-out or newer request in this process supersedes even a successful late response.
    if (observation.generation !== this.generation) return Promise.resolve();
    const checkedAt = new Date(this.now()).toISOString();

    return this.update((current) =>
      // Another process sharing the status file may have signed in or out since: the result is not its.
      current.subject !== observation.subject || current.workspace !== observation.workspace
        ? null
        : {
            ...current,
            models:
              "error" in result
                ? {
                    ok: false,
                    count: current.models?.count ?? 0,
                    checked_at: checkedAt,
                    reader: result.reader,
                    error: result.error.slice(0, 200),
                    anthropic: current.models?.anthropic,
                    harness_context: current.models?.harness_context,
                  }
                : { ok: true, ...result, checked_at: checkedAt },
          },
    );
  }

  private update(
    change: (current: Status) => Omit<Status, "updated_at" | "version" | "client_id" | "session_expires_hint"> | null,
  ): Promise<void> {
    const file = this.profile.status_file;
    if (file === undefined) return Promise.resolve();

    this.chain = this.chain.then(async () => {
      try {
        const changed = change(await this.read(file));
        if (changed === null) return;

        const next: Status = {
          ...changed,
          version: 1,
          client_id: this.profile.client_id,
          session_expires_hint: null,
          updated_at: new Date(this.now()).toISOString(),
        };

        await writeAtomic(file, `${JSON.stringify(next, null, 2)}\n`);
      } catch {
        // Status is advisory; hep status reports it as stale.
      }
    });

    return this.chain;
  }

  private async read(file: string): Promise<Status> {
    const empty: Status = {
      version: 1,
      signed_in: false,
      subject: null,
      workspace: null,
      client_id: this.profile.client_id,
      session_expires_hint: null,
      access_expires_at: null,
      updated_at: new Date(this.now()).toISOString(),
      models: null,
    };

    try {
      // A FIFO or device at the status path is never read (it could block).
      if (!(await lstat(file)).isFile()) return empty;

      const parsed: unknown = JSON.parse(await readFile(file, "utf8"));
      if (!isRecord(parsed) || parsed.version !== 1) return empty;

      const text = (key: string) => {
        const value = parsed[key];

        return typeof value === "string" ? value : null;
      };
      const models = isRecord(parsed.models) ? parsed.models : undefined;

      return {
        ...empty,
        signed_in: parsed.signed_in === true,
        subject: text("subject"),
        workspace: text("workspace"),
        access_expires_at: text("access_expires_at"),
        models:
          models === undefined
            ? null
            : {
                ok: models.ok === true,
                workspace_id: models.ok === true ? workspaceID(models.workspace_id) : undefined,
                count: typeof models.count === "number" ? models.count : 0,
                checked_at: typeof models.checked_at === "string" ? models.checked_at : empty.updated_at,
                ...(typeof models.error === "string" ? { error: models.error } : {}),
                ...(typeof models.reader === "string" ? { reader: displayText(models.reader) } : {}),
                ...(Array.isArray(models.free) ? { free: strings(models.free).slice(0, maxListedNames) } : {}),
                ...(Array.isArray(models.anthropic) ? { anthropic: strings(models.anthropic).slice(0, maxListedNames) } : {}),
                ...(Array.isArray(models.harness_context)
                  ? { harness_context: strings(models.harness_context).slice(0, maxListedNames) }
                  : {}),
              },
      };
    } catch {
      return empty;
    }
  }
}

async function writeAtomic(file: string, content: string): Promise<void> {
  const dir = dirname(file);

  await mkdir(dir, { recursive: true, mode: 0o700 });

  const temp = join(dir, `.${randomBytes(6).toString("hex")}.tmp`);

  try {
    const handle = await open(temp, "wx", 0o600);

    try {
      await handle.writeFile(content, "utf8");
      await handle.sync();
    } finally {
      await handle.close();
    }

    await rename(temp, file);
  } catch (error) {
    await rm(temp, { force: true });
    throw error;
  }
}
