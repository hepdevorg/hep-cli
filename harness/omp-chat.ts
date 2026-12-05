import { spawn } from "node:child_process";
import { stat } from "node:fs/promises";
import { isAbsolute } from "node:path";
import { createInterface } from "node:readline";
import type { ExtensionAPI, ExtensionCommandContext, ExtensionContext } from "@oh-my-pi/pi-coding-agent";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";

interface Attachment {
  workspace: string;
  channel: string;
  thread: string;
  device: string;
  id: string;
  state: "pending" | "active" | "detaching";
}

interface Progress {
  id: string;
  body: string;
}

// Keep transport failures distinct from CLI rejections (internal/exit/exit.go).
const rejected = (code: number) => code >= 2 && code <= 6;
const qaDevice = (workspace: string, owner: string) => ["chat", "--env", "qa", "--workspace", workspace, "device", "--omp-session", owner];

function sendProgress(helper: string, args: string[], body: string): Promise<number> {
  const { promise, resolve } = Promise.withResolvers<number>();
  const child = spawn(helper, args, { stdio: ["pipe", "pipe", "ignore"], timeout: 15_000 });
  let output = "", oversized = false;
  child.stdout.setEncoding("utf8").on("data", (chunk: string) => {
    if (oversized) return;
    if (output.length + chunk.length > 16_384) { oversized = true; return; }
    output += chunk;
  });
  child.once("error", () => resolve(-1));
  child.once("close", code => {
    if (code !== 0) { resolve(code ?? -1); return; }
    if (oversized) { resolve(-1); return; }
    try {
      const receipt = JSON.parse(output);
      resolve(receipt?.request_id === args.at(-1) && receipt.body === body && typeof receipt.id === "string" && uuid.test(receipt.id) ? 0 : -1);
    } catch { resolve(-1); }
  });
  child.stdin.once("error", () => resolve(-1));
  child.stdin.end(body, "utf8");
  return promise;
}

type ShowApproval = (url: string, code: string, opened: boolean) => void;
interface JoinResult { code: number; workspace?: string }

function enrollDevice(helper: string, args: string[], signal: AbortSignal, showApproval: ShowApproval): Promise<JoinResult> {
  const { promise, resolve } = Promise.withResolvers<JoinResult>();
  const child = spawn(helper, args, { stdio: ["ignore", "pipe", "pipe"], timeout: 10 * 60_000 + 30_000 });
  const stop = () => child.kill();
  signal.addEventListener("abort", stop, { once: true });
  if (signal.aborted) stop();
  let output = "", oversized = false;
  child.stdout.setEncoding("utf8").on("data", (chunk: string) => {
    if (oversized) return;
    if (output.length + chunk.length > 2048) { oversized = true; return; }
    output += chunk;
  });
  const lines = createInterface({ input: child.stderr });
  lines.on("line", line => {
    if (signal.aborted || !line.startsWith("{") || line.length > 2048) return;
    try {
      const event = JSON.parse(line);
      if (event?.event !== "chat_device_code" || typeof event.verification_uri !== "string"
        || typeof event.user_code !== "string" || !/^[A-Z0-9-]{1,32}$/.test(event.user_code)) return;
      const url = new URL(event.verification_uri);
      if (url.origin === "https://id.qa.hep.dev" && url.pathname === "/device" &&
        !url.username && !url.password && !url.hash && url.search === `?user_code=${event.user_code}`) {
        showApproval(url.href, event.user_code, event.browser_opened === true);
      }
    } catch { /* Never forward raw CLI output to the UI. */ }
  });
  child.once("error", () => resolve({ code: -1 }));
  child.once("close", code => {
    signal.removeEventListener("abort", stop);
    if (code !== 0 || signal.aborted || oversized) { resolve({ code: code || -1 }); return; }
    try {
      const seat = JSON.parse(output);
      if (seat?.name === "hep Chat device" && typeof seat.id === "string" &&
        uuid.test(seat.id) && seat.id !== nilUUID && typeof seat.workspace_id === "string" &&
        uuid.test(seat.workspace_id) && seat.workspace_id !== nilUUID) {
        resolve({ code: 0, workspace: seat.workspace_id });
        return;
      }
    } catch { /* Never forward raw CLI output to the UI. */ }
    resolve({ code: -1 });
  });
  return promise;
}

// This extension never registers a model tool or sends a prompt. The
// installed hep CLI owns enrollment and checks the local session binding.
export default function registerChat(
  pi: Pick<ExtensionAPI, "registerCommand" | "exec" | "on" | "appendEntry" | "setSessionName">,
  publish = sendProgress,
  enroll = enrollDevice,
  configuredHelper = process.env.HEP_CHAT_HELPER,
): void {
  const local = new Map<string, Attachment>();
  const busy = new Set<string>();
  const pendingProgress = new Map<string, Progress>();
  const approvalWidget = "hepos-chat-device-approval";
  let pendingJoin: { owner: string; cancel: () => boolean } | undefined;
  const helper = configuredHelper && isAbsolute(configuredHelper) && !configuredHelper.includes("\0") ? configuredHelper : undefined;

  function requireHelper(ctx: ExtensionCommandContext) {
    if (!helper) ctx.ui.notify("Set HEP_CHAT_HELPER to the output of `/absolute/path/to/hep chat device helper-path`, then restart omp.", "warning");
    return helper;
  }

  function session(ctx: ExtensionCommandContext): string | undefined {
    if (!ctx.hasUI) return;
    const id = ctx.sessionManager.getSessionId();
    if (!id) ctx.ui.notify("Start a local session before attaching it to Chat.", "warning");
    return id || undefined;
  }

  async function deviceJSON(helper: string, workspace: string, owner: string, ...args: string[]) {
    const result = await pi.exec(helper, [...qaDevice(workspace, owner), ...args, "--json"], { timeout: 15_000 });
    if (result.code !== 0) throw new Error("Chat device is unavailable");
    return JSON.parse(result.stdout);
  }

  async function audience(helper: string, workspace: string, channel: string, owner: string) {
    const seat = await deviceJSON(helper, workspace, owner, "status");
    if (seat?.workspace_id !== workspace || typeof seat.id !== "string" || !uuid.test(seat.id) || seat.id === nilUUID ||
      typeof seat.name !== "string" || !/^[A-Za-z0-9 _-]{1,64}$/.test(seat.name)) throw new Error("Invalid Chat enrollment");
    const device: string = seat.id;
    const cursors = new Set<string>();
    let cursor: string | undefined;
    do {
      const page = await deviceJSON(helper, workspace, owner, "channels", "--limit", "50", ...(cursor ? ["--cursor", cursor] : []));
      const repo = page?.items?.find((item: { id: string }) => item.id === channel)?.repository?.full_name;
      if (typeof repo === "string" && /^[\w.-]+\/[\w.-]+$/.test(repo)) {
        return { device, destination: `QA workspace ${workspace}\nRepository ${repo}\nDevice ${seat.name} (${device})\nChannel ${channel}` };
      }
      const next = page?.next_cursor;
      if (typeof next !== "string" || !next || cursors.has(next)) break;
      cursors.add(next);
      cursor = next;
    } while (cursor);
    throw new Error("Repository is not visible to this device");
  }

  async function change(helper: string, action: "attach" | "detach", entry: Attachment, owner: string): Promise<number> {
    const result = await pi.exec(helper, [...qaDevice(entry.workspace, owner), action, entry.channel, entry.thread,
      ...(action === "attach" ? ["--device-id", entry.device] : []),
      "--json", "--attachment", entry.id], { timeout: 15_000 });
    if (result.code !== 0) return result.code;
    try {
      const receipt = JSON.parse(result.stdout);
      return receipt?.workspace_id === entry.workspace && receipt.channel_id === entry.channel
        && receipt.thread_id === entry.thread && receipt.attachment_id === entry.id ? 0 : -1;
    } catch { return -1; }
  }

  const cancelSessionJoin = (_event: unknown, ctx: ExtensionContext) => {
    if (pendingJoin?.owner === ctx.sessionManager.getSessionId()) pendingJoin.cancel();
  };
  pi.on("session_before_switch", cancelSessionJoin);
  pi.on("session_before_branch", cancelSessionJoin);
  pi.on("session_shutdown", cancelSessionJoin);

  pi.registerCommand("join-hep-chat", {
    description: "Open Accounts to connect this session to a QA Chat workspace",
    async handler(args, ctx) {
      if (!ctx.hasUI) return;
      if (args.trim()) {
        ctx.ui.notify("Use /join-hep-chat without arguments. Choose the workspace in Accounts.", "warning");
        return;
      }
      const owner = ctx.sessionManager.getSessionId();
      if (!uuid.test(owner) || owner === nilUUID) {
        ctx.ui.notify("Start a local omp session before joining Chat.", "warning");
        return;
      }
      if (pendingJoin) {
        if (pendingJoin.owner === owner) {
          const cancelled = pendingJoin.cancel();
          ctx.ui.notify(cancelled ? "Stopped waiting for Chat enrollment. Run /join-hep-chat to retry."
            : "The previous Chat join is still stopping. Try again in a moment.");
        } else {
          ctx.ui.notify("Finish the Chat join in its initiating session.", "warning");
        }
        return;
      }
      const helper = requireHelper(ctx);
      if (!helper) return;
      const file = ctx.sessionManager.getSessionFile();
      if (!file) {
        ctx.ui.notify("Chat needs a saved omp session. Start omp with session saving enabled, then retry.", "warning");
        return;
      }
      const controller = new AbortController();
      const active = () => ctx.sessionManager.getSessionId() === owner && !controller.signal.aborted;
      pendingJoin = { owner, cancel: () => {
        if (controller.signal.aborted) return false;
        controller.abort();
        if (ctx.sessionManager.getSessionId() === owner) ctx.ui.setWidget(approvalWidget, undefined);
        return true;
      } };

      let saved = false;
      try {
        // Omp hides unnamed zero-turn sessions and drops consumed-draft
        // sessions without durable entries. Keep both paths resumable using
        // local metadata only, without renaming a session that has a title.
        if (ctx.sessionManager.getSessionName()) {
          pi.appendEntry("hepos-chat-enrollment");
        } else {
          await pi.setSessionName("Chat session");
        }
        if (active() && ctx.sessionManager.getSessionName()) {
          await ctx.sessionManager.ensureOnDisk();
          saved = active() && ctx.sessionManager.getSessionFile() === file && (await stat(file)).isFile();
        }
      } catch { /* The session must be locally durable before enrollment. */ }
      if (!saved || !active()) {
        pendingJoin = undefined;
        if (active()) ctx.ui.notify("omp couldn’t save this session. Check the session directory and retry /join-hep-chat.", "warning");
        return;
      }

      void (async () => {
        try {
          const result = await enroll(helper, ["chat", "--env", "qa", "device", "join", "--omp-session", owner,
            "--device-code-json", "--json"], controller.signal, (url, code, opened) => {
            if (!active()) return;
            ctx.ui.setWidget(approvalWidget, ["Approve the Chat device in Accounts",
              ...(opened ? [] : [url]), `Confirm code: ${code}`, "Run /join-hep-chat again to cancel."]);
          });
          if (!active()) return;
          if (result.code === 0 && result.workspace) {
            ctx.ui.notify(`This session is connected to QA Chat workspace ${result.workspace}.`, "info");
          } else {
            const recovery = result.code === 6 ? "Unlock the OS credential store before retrying."
              : result.code === 4 ? "Disconnect the existing enrollment or return to its originating session."
              : "Check Accounts and QA Chat access, then retry /join-hep-chat.";
            ctx.ui.notify(`Chat enrollment wasn’t confirmed. ${recovery}`, "warning");
          }
        } catch {
          if (active()) ctx.ui.notify("Could not join QA Chat. Check the local hep helper and retry.", "warning");
        } finally {
          if (active()) ctx.ui.setWidget(approvalWidget, undefined);
          pendingJoin = undefined;
        }
      })();
    },
  });

  pi.registerCommand("attach-hep-chat", {
    description: "Attach this local session to a QA Chat thread: WORKSPACE CHANNEL THREAD",
    async handler(args, ctx) {
      const owner = session(ctx);
      if (!owner || busy.has(owner)) return;
      const parts = args.trim().split(/\s+/);
      if (parts.length !== 3 || !parts.every(part => uuid.test(part) && part !== nilUUID)) {
        ctx.ui.notify("Use /attach-hep-chat WORKSPACE CHANNEL THREAD with the three exact IDs.", "warning");
        return;
      }
      const [workspace, channel, thread] = parts as [string, string, string];
      const previous = local.get(owner);
      if (previous && (previous.workspace !== workspace || previous.channel !== channel || previous.thread !== thread)) {
        ctx.ui.notify("Detach this session before choosing a different thread.", "warning");
        return;
      }
      if (previous?.state === "detaching") {
        ctx.ui.notify("Finish detaching before attaching again.", "warning");
        return;
      }
      if (previous?.state === "active") {
        ctx.ui.notify("This session is already attached to that thread.");
        return;
      }
      const helper = requireHelper(ctx);
      if (!helper) return;
      busy.add(owner);
      try {
        const { device, destination } = await audience(helper, workspace, channel, owner);
        if (ctx.sessionManager.getSessionId() !== owner) return;
        if (previous && previous.device !== device) {
          ctx.ui.notify("The Chat device changed. Restore the original enrollment or run /detach-hep-chat forget before attaching again.", "warning");
          return;
        }
        if (!await ctx.ui.confirm("Attach this local session?", `${destination}\nThread ${thread}\nOnly an attachment ID is shared, not the transcript.`)) return;
        if (ctx.sessionManager.getSessionId() !== owner) return;
        const entry = previous ?? { workspace, channel, thread, device, id: crypto.randomUUID(), state: "pending" };
        local.set(owner, entry);
        const code = await change(helper, "attach", entry, owner);
        if (code === 0) entry.state = "active";
        else if (!previous && rejected(code)) local.delete(owner);
        if (ctx.sessionManager.getSessionId() === owner) {
          ctx.ui.notify(code === 0 ? "Session attached to the QA Chat thread."
            : !previous && rejected(code) ? "Chat refused this attachment. Verify the destination and try again."
            : "Attachment not confirmed. Retry the same destination.", code === 0 ? "info" : "warning");
        }
      } catch {
        ctx.ui.notify("Attachment not confirmed. Check your Chat device and retry the same command.", "warning");
      } finally { busy.delete(owner); }
    },
  });

  pi.registerCommand("detach-hep-chat", {
    description: "Detach this local session from its QA Chat thread",
    async handler(args, ctx) {
      const owner = session(ctx);
      if (!owner || busy.has(owner)) return;
      const entry = local.get(owner);
      if (!entry) {
        ctx.ui.notify("This local session has no Chat attachment.");
        return;
      }
      const forget = args.trim() === "forget";
      if (args.trim() && !forget) {
        ctx.ui.notify("Use /detach-hep-chat, or /detach-hep-chat forget to clear local state only.", "warning");
        return;
      }
      busy.add(owner);
      try {
        if (forget) {
          if (!await ctx.ui.confirm("Forget this local attachment?", "This stops sharing from this session. It does not confirm remote detachment.")) return;
          if (ctx.sessionManager.getSessionId() !== owner) return;
          local.delete(owner);
          pendingProgress.delete(owner);
          ctx.ui.notify("Local attachment forgotten.");
          return;
        }
        const helper = requireHelper(ctx);
        if (!helper) return;
        entry.state = "detaching";
        if (await change(helper, "detach", entry, owner) === 0) {
          local.delete(owner);
          pendingProgress.delete(owner);
          ctx.ui.notify("Session detached from the QA Chat thread.");
        } else {
          ctx.ui.notify("Detach not confirmed. Retry before attaching to a different thread.", "warning");
        }
      } catch {
        ctx.ui.notify("Detach not confirmed. Retry before attaching to a different thread.", "warning");
      } finally { busy.delete(owner); }
    },
  });

  pi.registerCommand("share-hep-chat-progress", {
    description: "Write and share a progress note with this session’s attached QA thread",
    async handler(args, ctx) {
      const owner = session(ctx);
      if (!owner || busy.has(owner)) return;
      const entry = local.get(owner);
      const discard = args.trim() === "discard";
      if ((args.trim() && !discard) || entry?.state !== "active") {
        ctx.ui.notify("Attach this session first, then run /share-hep-chat-progress without arguments.", "warning");
        return;
      }
      const helper = requireHelper(ctx);
      if (!helper) return;
      busy.add(owner);
      try {
        let note = pendingProgress.get(owner);
        const retrying = note !== undefined;
        if (note) {
          if (discard) {
            if (await ctx.ui.confirm("Discard the unconfirmed note?", "If it already reached Chat, its thread copy will remain.")
              && ctx.sessionManager.getSessionId() === owner) pendingProgress.delete(owner);
            return;
          }
          if (!await ctx.ui.confirm("Retry sharing the previous note?", "The prior attempt was not confirmed. Retrying won’t post a duplicate.")) return;
        } else {
          if (discard) return;
          const body = await ctx.ui.editor("Write a note for the attached QA Chat thread");
          if (!body?.trim()) return;
          if ([...body].length > 1000 || /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/u.test(body)) {
            ctx.ui.notify("Use up to 1,000 characters of plain text, with no control codes.", "warning");
            return;
          }
          if (!await ctx.ui.confirm("Share this note?", `Only the note you wrote will be sent to QA thread ${entry.thread}.`)) return;
          note = { id: crypto.randomUUID(), body };
        }
        if (ctx.sessionManager.getSessionId() !== owner) return;
        pendingProgress.set(owner, note);
        const code = await publish(helper, [...qaDevice(entry.workspace, owner), "progress", entry.channel, entry.thread,
          "--json", "--attachment", entry.id, "--request-id", note.id], note.body);
        const refused = !retrying && rejected(code);
        if (code === 0 || refused) pendingProgress.delete(owner);
        if (ctx.sessionManager.getSessionId() === owner) {
          ctx.ui.notify(code === 0 ? "Progress shared." : refused
            ? "Chat refused the note. Check thread access before composing another."
            : "Progress not confirmed. Retry, or run /share-hep-chat-progress discard.", code === 0 ? "info" : "warning");
        }
      } catch {
        ctx.ui.notify("Progress not confirmed. Run /share-hep-chat-progress to retry.", "warning");
      } finally { busy.delete(owner); }
    },
  });
}
