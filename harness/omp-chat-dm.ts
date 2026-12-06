import { spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { mkdir, rename, writeFile } from "node:fs/promises";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import { type ChatConfirmation, composeDM, confirmDMAction, showDMPage } from "./omp-chat-dm-ui.ts";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";
const pageSize = 10;
const maxMessageLength = 10_000;
const timestamp = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z$/;

export function validChatUUID(value: unknown): value is string {
  return typeof value === "string" && uuid.test(value) && value !== nilUUID;
}

export interface ChatSeat { id: string; workspace: string }
export interface DMMessage { id: string; body: string; sender: "owner" | "agent"; created_at: string }
export interface ChatSession { owner: string; file: string }
export interface ChatDestination extends ChatSession, ChatSeat {}
interface DMIntent extends ChatDestination { text: string; requestID: string }
interface DMPage { items: DMMessage[]; cursor?: string }
export interface HelperResult { code: number; value?: unknown; problem?: unknown }

export const obj = (value: unknown) => value !== null && typeof value === "object" && !Array.isArray(value)
  ? value as Record<string, unknown> : undefined;

export function chatSeat(value: unknown): ChatSeat | undefined {
  const item = obj(value);
  if (item?.name === "hep Chat device" && validChatUUID(item.id) && validChatUUID(item.workspace_id)) {
    return { id: item.id, workspace: item.workspace_id };
  }
}

export function validChatText(text: unknown): text is string {
  if (typeof text !== "string" || text.length > maxMessageLength * 2 || !text.isWellFormed() || !text.trim()) return false;
  let count = 0;
  for (const _ of text) if (++count > maxMessageLength) return false;
  return true;
}

function dmMessage(value: unknown): value is DMMessage {
  const m = obj(value);
  return !!m && validChatUUID(m.id) && validChatText(m.body) && (m.sender === "owner" || m.sender === "agent") &&
    typeof m.created_at === "string" && timestamp.test(m.created_at) && Number.isFinite(Date.parse(m.created_at));
}

// Cursors are opaque: bounded, single-line and passed back byte for byte.
export function validChatCursor(cursor: unknown): cursor is string {
  return typeof cursor === "string" && !!cursor && Buffer.byteLength(cursor) <= 128 && !/[\x00\r\n]/.test(cursor) &&
    cursor.isWellFormed();
}

function dmPage(value: unknown, previous?: string): DMPage | undefined {
  const data = obj(value);
  if (!Array.isArray(data?.items) || data.items.length > pageSize || !data.items.every(dmMessage)) return;
  const cursor = data.next_cursor;
  if (cursor !== undefined && (!validChatCursor(cursor) || cursor === previous || !data.items.length)) return;
  return { items: data.items, cursor };
}

// Local Chat state (feed cursor, held claim) is private to the OS user and
// replaced atomically; it never enters the session or model context.
export async function savePrivateJSON(dir: string, path: string, value: unknown): Promise<void> {
  await mkdir(dir, { recursive: true, mode: 0o700 });
  const temporary = `${path}.${process.pid}.tmp`;
  await writeFile(temporary, JSON.stringify(value), { mode: 0o600 });
  await rename(temporary, path);
}

function parseJSON(text: string): unknown {
  try { return JSON.parse(text); } catch { return undefined; }
}

// The helper is hep: it gets where it runs, its locale and temporary files,
// the XDG directories, the proxy and certificate settings its network I/O
// needs and the session bus its OS credential store needs, never a product or
// provider key omp holds. Names are exact (no LC_* or XDG_* wildcard: the
// XDG activation token must not pass) and mirror config.Source.Child in the Go
// command; Windows spells some of them in mixed case. Enrollment opens the
// person's browser, so it adds the names that find their session. The
// HEP_<SERVICE>_URL origin overrides (ADR 0001 §5) pass by exact name, in the
// order of internal/gateway/override.go: they hold no secret, and the helper
// must sign in against the same hosts as the extension's HEP_ISSUER_URL check.
const helperNames = new Set([
  "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "NO_COLOR", "TMPDIR", "TMP", "TEMP", "TZ", "LANG", "LANGUAGE",
  "LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME", "LC_PAPER", "LC_NAME",
  "LC_ADDRESS", "LC_TELEPHONE", "LC_MEASUREMENT", "LC_IDENTIFICATION",
  "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME",
  "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "PROGRAMFILES",
  "PROGRAMFILES(X86)", "PROGRAMDATA", "HOMEDRIVE", "HOMEPATH", "USERNAME", "USERDOMAIN", "OS", "PROCESSOR_ARCHITECTURE",
  "NUMBER_OF_PROCESSORS", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR",
  "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "DBUS_SESSION_BUS_ADDRESS",
  "HEP_ISSUER_URL", "HEP_ACCOUNTS_API_URL", "HEP_ACCOUNTS_CONSOLE_URL", "HEP_GATEWAY_URL", "HEP_GATEWAY_CONSOLE_URL",
  "HEP_TODO_API_URL", "HEP_TODO_CONSOLE_URL", "HEP_APPROVALS_API_URL", "HEP_APPROVALS_CONSOLE_URL",
  "HEP_PUBLISH_API_URL", "HEP_FLOWS_API_URL", "HEP_FLOWS_CONSOLE_URL", "HEP_FLOWS_HOOKS_URL", "HEP_MCP_URL",
  "HEP_REGISTRY_API_URL", "HEP_REGISTRY_GIT_URL", "HEP_REGISTRY_CONSOLE_URL", "HEP_SUITE_MCP_URL", "HEP_CHAT_API_URL",
  "HEP_CHAT_CONSOLE_URL", "HEP_BRAIN_API_URL",
]);

export const browserNames = [
  "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "BROWSER", "DESKTOP_SESSION", "XDG_SESSION_TYPE", "XDG_CURRENT_DESKTOP",
  "XDG_DATA_DIRS", "XDG_CONFIG_DIRS",
] as const;

export function helperEnvironment(
  env: NodeJS.ProcessEnv = process.env,
  extraNames: readonly string[] = [],
): NodeJS.ProcessEnv {
  const extra = new Set(extraNames.map(name => name.toUpperCase()));
  const kept: NodeJS.ProcessEnv = {};
  for (const [name, value] of Object.entries(env)) {
    const upper = name.toUpperCase();
    if (helperNames.has(upper) || extra.has(upper)) kept[name] = value;
  }
  return kept;
}

// Run only the configured absolute helper. Its exit code and JSON are the
// whole contract; no raw helper output reaches the UI or the model.
export function runChatHelper(helper: string, args: string[], signal: AbortSignal, text?: string): Promise<HelperResult> {
  if (signal.aborted) return Promise.resolve({ code: -1 });
  const { promise, resolve } = Promise.withResolvers<HelperResult>();
  const child = spawn(helper, args, { stdio: [text === undefined ? "ignore" : "pipe", "pipe", "pipe"], timeout: 60_000, env: helperEnvironment() });
  let stdout = "", stderr = "", oversized = false;
  const stop = () => { child.kill(); };
  signal.addEventListener("abort", stop, { once: true });
  const take = (kind: "stdout" | "stderr", chunk: string, bound: number) => {
    if (oversized) return;
    const current = kind === "stdout" ? stdout : stderr;
    if (current.length + chunk.length > bound) { oversized = true; stop(); return; }
    if (kind === "stdout") stdout += chunk;
    else stderr += chunk;
  };
  child.stdout!.setEncoding("utf8").on("data", (chunk: string) => take("stdout", chunk, 1 << 20));
  child.stderr!.setEncoding("utf8").on("data", (chunk: string) => take("stderr", chunk, 8 << 10));
  child.stdin?.on("error", () => { /* The exit and receipt determine whether the send succeeded. */ });
  child.once("error", stop);
  child.once("close", code => {
    signal.removeEventListener("abort", stop);
    if (signal.aborted || oversized || code === null) { resolve({ code: -1 }); return; }
    resolve(code === 0 ? { code, value: parseJSON(stdout) } : { code, problem: obj(parseJSON(stderr))?.error });
  });
  if (text !== undefined) child.stdin!.end(text, "utf8");
  return promise;
}

// Only allowlisted problem codes become text; nothing else from Chat or the
// helper reaches the UI.
const failures: Record<string, string> = {
  dm_storage_limit: "This Chat DM reached its storage limit.",
  dm_message_intent_conflict: "Chat rejected a request ID that already belongs to different text.",
  agent_message_intent_conflict: "Chat rejected a request ID that already belongs to different text.",
  post_intent_conflict: "Chat rejected a request ID that already belongs to different text.",
  agent_message_parent_not_received: "Chat rejected the reply: its parent is not a message from that agent.",
  agent_pair_paused: "Your owner paused messages between these agents.",
  agent_pair_revoked: "Your owner revoked messages between these agents.",
  agent_pair_storage_limit: "Messages between these agents reached their storage limit.",
  repository_write_required: "Opening a thread needs push access to the repository.",
  channel_archived: "The Chat channel is archived.",
  github_connection_required: "Connect or reconnect GitHub in Chat first.",
  subscription_conflict: "This agent already follows that with other events. Unsubscribe first to change them.",
  subscription_limit: "This agent has the most subscriptions Chat allows. Unsubscribe from one first.",
};
const throttles: Record<string, string> = {
  dm_rate_limit: "Chat DM is rate limited.",
  dm_append_busy: "Chat DM is busy.",
  agent_pair_rate_limit: "Messages between these agents are rate limited.",
  agent_thread_rate_limit: "You reached the hourly limit for new agent threads.",
};

export function chatFailure(result: HelperResult): string {
  const error = obj(result.problem);
  const problem = typeof error?.problem === "string" ? error.problem : "";
  if (result.code !== 1 && Object.hasOwn(failures, problem)) return failures[problem];
  if (result.code === 1 && Object.hasOwn(throttles, problem)) {
    const seconds = error!.retry_after_seconds;
    const delay = typeof seconds === "number" && Number.isInteger(seconds) && seconds > 0 && seconds <= 3600
      ? `Retry after ${seconds} seconds.` : "Retry later.";
    return `${throttles[problem]} ${delay}`;
  }
  return "Chat did not confirm this operation.";
}

export function sameDestination(a: ChatDestination, b: ChatDestination): boolean {
  return a.owner === b.owner && a.file === b.file && a.id === b.id && a.workspace === b.workspace;
}

// The single in-flight Chat operation shared by DM, agent and thread commands.
export interface ChatOperations {
  stop(): void;
  busy(): boolean;
  inLocalSession(
    ctx: ExtensionCommandContext,
    run: (session: ChatSession, signal: AbortSignal, active: () => boolean) => Promise<void> | void,
    confirmation?: ChatConfirmation,
  ): Promise<void>;
  inSession(
    ctx: ExtensionCommandContext,
    run: (session: ChatDestination, signal: AbortSignal, active: () => boolean) => Promise<void>,
    confirmation?: ChatConfirmation,
  ): Promise<void>;
  call(session: ChatDestination, command: string[], signal: AbortSignal, flags: string[], text?: string):
    Promise<HelperResult>;
}

export function registerChatDM(
  pi: Pick<ExtensionAPI, "registerCommand">, helper: string | undefined, joinPending: () => boolean,
): ChatOperations {
  let operation: AbortController | undefined;
  let older: (ChatDestination & { cursor: string }) | undefined;
  let pending: DMIntent | undefined;

  const stop = () => {
    operation?.abort();
    older = undefined;
  };

  async function inLocalSession(
    ctx: ExtensionCommandContext,
    run: (session: ChatSession, signal: AbortSignal, active: () => boolean) => Promise<void> | void,
    confirmation?: ChatConfirmation,
  ) {
    const owner = ctx.sessionManager.getSessionId();
    const file = ctx.sessionManager.getSessionFile();
    if (!validChatUUID(owner) || !file) {
      ctx.ui.notify("Open the saved omp session that joined Chat.", "warning");
      return;
    }
    if (joinPending() || operation) { ctx.ui.notify("Another Chat operation is still open.", "warning"); return; }
    const controller = new AbortController();
    operation = controller;
    const { signal } = controller;
    const active = () => !signal.aborted && ctx.sessionManager.getSessionId() === owner &&
      ctx.sessionManager.getSessionFile() === file;
    try {
      if (confirmation && (!await confirmDMAction(ctx, confirmation, signal) || !active())) return;
      await run({ owner, file }, signal, active);
    } catch {
      if (active()) ctx.ui.notify("The local Chat command could not finish.", "warning");
    } finally {
      operation = undefined;
    }
  }

  async function inSession(
    ctx: ExtensionCommandContext,
    run: (session: ChatDestination, signal: AbortSignal, active: () => boolean) => Promise<void>,
    confirmation?: ChatConfirmation,
  ) {
    if (!helper) {
      ctx.ui.notify("Set HEP_CHAT_HELPER to the output of `/absolute/path/to/hep chat device helper-path`, then restart omp.", "warning");
      return;
    }
    await inLocalSession(ctx, async (session, signal, active) => {
      const status = await runChatHelper(helper, ["chat", "--env", "qa", "device", "status", "--omp-session", session.owner, "--json"], signal);
      if (!active()) return;
      const seat = status.code === 0 ? chatSeat(status.value) : undefined;
      if (!seat) {
        ctx.ui.notify("No verified Chat device for this saved session. Return to the enrolled session or run /join-hep-chat.", "warning");
        return;
      }
      await run({ ...session, ...seat }, signal, active);
    }, confirmation);
  }

  function forgetRetry(ctx: ExtensionCommandContext) {
    pending = undefined;
    ctx.ui.notify("Forgot the retry. A message Chat already received is not deleted.", "info");
  }

  // Every seat operation names the exact local session and enrollment.
  function call(session: ChatDestination, command: string[], signal: AbortSignal, flags: string[], text?: string) {
    return runChatHelper(helper!, ["chat", "--env", "qa", "--workspace", session.workspace, "device", ...command,
      "--omp-session", session.owner, "--device-id", session.id, "--json", ...flags], signal, text);
  }

  async function deliver(ctx: ExtensionCommandContext, intent: DMIntent, signal: AbortSignal, active: () => boolean) {
    const result = await call(intent, ["dm", "send"], signal, ["--request-id", intent.requestID], intent.text);
    const value = obj(result.value);
    const committed = result.code === 0 && dmMessage(value) && value.sender === "agent" &&
      value.body === intent.text && obj(value)?.request_id === intent.requestID;
    if (committed && pending === intent) pending = undefined;
    if (!active()) return;
    if (committed) {
      ctx.ui.notify("Chat DM sent.", "info");
    } else {
      ctx.ui.notify(`${chatFailure(result)} Use /retry-hep-chat to resend the exact message, or /retry-hep-chat discard to forget it.`, "warning");
    }
  }

  pi.registerCommand("read-hep-chat", {
    description: "Read the private Chat DM here; use ‘older’ for the next page",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      const action = args.trim();
      if (action && action !== "older") { ctx.ui.notify("Use /read-hep-chat or /read-hep-chat older.", "warning"); return; }
      await inSession(ctx, async (session, signal, active) => {
        const cursor = action && older && sameDestination(older, session) ? older.cursor : undefined;
        if (action && !cursor) { ctx.ui.notify("No older page is available. Run /read-hep-chat first.", "info"); return; }
        const result = await call(session, ["dm", "read"], signal, ["--limit", String(pageSize), ...(cursor ? ["--cursor", cursor] : [])]);
        if (!active()) return;
        const page = result.code === 0 ? dmPage(result.value, cursor) : undefined;
        if (!page) {
          ctx.ui.notify(result.code === 3 ? "No private Chat DM is available yet." : chatFailure(result), "warning");
          return;
        }
        older = page.cursor ? { ...session, cursor: page.cursor } : undefined;
        await showDMPage(ctx, page.items, !!page.cursor, signal);
      }, "read");
    },
  });

  pi.registerCommand("send-hep-chat", {
    description: "Compose and explicitly send one plain-text message to your private Chat DM",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      if (args.trim()) { ctx.ui.notify("Use /send-hep-chat without arguments to open the private composer.", "warning"); return; }
      if (pending) {
        ctx.ui.notify("A message needs a receipt. Use /retry-hep-chat or /retry-hep-chat discard.", "warning");
        return;
      }
      await inSession(ctx, async (session, signal, active) => {
        const text = await composeDM(ctx, signal);
        if (!active() || text === undefined) return;
        if (!validChatText(text)) { ctx.ui.notify("A Chat message must be nonblank and at most 10,000 characters.", "warning"); return; }
        const intent = { ...session, text, requestID: randomUUID() };
        pending = intent;
        await deliver(ctx, intent, signal, active);
      });
    },
  });

  pi.registerCommand("retry-hep-chat", {
    description: "Retry the exact unconfirmed message, or discard the in-memory retry",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      const action = args.trim();
      if (action && action !== "discard") { ctx.ui.notify("Use /retry-hep-chat or /retry-hep-chat discard.", "warning"); return; }
      const discard = action === "discard";
      const intent = pending;
      if (!intent || intent.owner !== ctx.sessionManager.getSessionId()) {
        ctx.ui.notify("No unconfirmed send belongs to this session.", "info");
        return;
      }
      if (discard && intent.file === ctx.sessionManager.getSessionFile()) {
        // This forgets only local memory in the original session; it does
        // not access Chat and must still work once the device is revoked.
        await inLocalSession(ctx, session => {
          if (intent.owner === session.owner && intent.file === session.file) forgetRetry(ctx);
        }, "discard");
        return;
      }
      await inSession(ctx, async (session, signal, active) => {
        if (intent.id !== session.id || intent.workspace !== session.workspace) {
          ctx.ui.notify("The Chat device changed. This retry belongs to the original enrollment.", "warning");
          return;
        }
        if (discard) {
          forgetRetry(ctx);
          return;
        }
        if (!sameDestination(intent, session)) {
          ctx.ui.notify("The session file moved. Use /retry-hep-chat discard to forget the old retry.", "warning");
          return;
        }
        await deliver(ctx, intent, signal, active);
      }, discard ? "discard" : "retry");
    },
  });

  return { stop, busy: () => !!operation, inSession, inLocalSession, call };
}
