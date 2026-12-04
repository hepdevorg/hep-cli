import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";

interface Attachment {
  workspace: string;
  channel: string;
  thread: string;
  id: string;
  confirmed: boolean;
}

interface Progress {
  id: string;
  body: string;
}

function sendProgress(args: string[], body: string): Promise<boolean> {
  const { promise, resolve } = Promise.withResolvers<boolean>();
  const child = spawn("hep", args, { stdio: ["pipe", "ignore", "ignore"], timeout: 15_000 });
  child.once("error", () => resolve(false));
  child.once("close", code => resolve(code === 0));
  child.stdin.once("error", () => resolve(false));
  child.stdin.end(body, "utf8");
  return promise;
}

function enrollDevice(args: string[], showApproval: (url: string, code: string) => void): Promise<boolean> {
  const { promise, resolve } = Promise.withResolvers<boolean>();
  const child = spawn("hep", args, { stdio: ["ignore", "ignore", "pipe"], timeout: 10 * 60_000 });
  const lines = createInterface({ input: child.stderr });
  lines.on("line", line => {
    if (!line.startsWith("{") || line.length > 2048) return;
    try {
      const event = JSON.parse(line);
      if (event?.event !== "chat_device_code" || typeof event.verification_uri !== "string"
        || typeof event.user_code !== "string" || !/^[A-Za-z0-9-]{3,32}$/.test(event.user_code)) return;
      const url = new URL(event.verification_uri);
      if (url.origin === "https://id.qa.hep.dev" && !url.username && !url.password && !url.hash) {
        showApproval(url.href, event.user_code);
      }
    } catch { /* Never forward raw CLI output to the UI. */ }
  });
  child.once("error", () => resolve(false));
  child.once("close", code => resolve(code === 0));
  return promise;
}

// This extension never registers a model tool or sends a prompt. It only calls
// the installed hep CLI after the person explicitly confirms the destination.
export default function registerChat(
  pi: Pick<ExtensionAPI, "registerCommand" | "exec">,
  publish = sendProgress,
  enroll = enrollDevice,
): void {
  const local = new Map<string, Attachment>();
  const busy = new Set<string>();
  const pendingProgress = new Map<string, Progress>();
  let joining = false;

  function session(ctx: ExtensionCommandContext): string | undefined {
    if (!ctx.hasUI) return;
    const id = ctx.sessionManager.getSessionId();
    if (!id) ctx.ui.notify("Start a local session before attaching it to Chat.", "warning");
    return id || undefined;
  }

  async function change(action: "attach" | "detach", entry: Attachment): Promise<boolean> {
    const result = await pi.exec("hep", ["chat", "--env", "qa", "--workspace", entry.workspace,
      "device", action, entry.channel, entry.thread, "--attachment", entry.id], { timeout: 15_000 });
    return result.code === 0;
  }

  pi.registerCommand("join-hep-chat", {
    description: "Enroll this device in QA Chat: WORKSPACE DEVICE NAME",
    async handler(args, ctx) {
      if (!ctx.hasUI || joining) return;
      const [, workspace = "", label = ""] = /^(\S+)\s+(.+)$/.exec(args.trim()) ?? [];
      if (!uuid.test(workspace) || workspace === nilUUID || !/^[A-Za-z0-9](?:[A-Za-z0-9 _-]{0,62}[A-Za-z0-9])?$/.test(label)) {
        ctx.ui.notify("Use /join-hep-chat WORKSPACE DEVICE NAME. Choose a short label, not a path.", "warning");
        return;
      }
      joining = true;
      const widget = "hepos-chat-device-approval";
      try {
        if (!await ctx.ui.confirm("Enroll this device in QA Chat?", `${label}\nWorkspace ${workspace}`)) return;
        const joined = await enroll(["chat", "--env", "qa", "--workspace", workspace, "device", "join", "--name", label, "--device-code-json"], (url, code) => {
          ctx.ui.setWidget(widget, ["Approve the Chat device in Accounts", url, `Code: ${code}`]);
        });
        ctx.ui.notify(joined ? "Device enrolled in QA Chat." : "Enrollment wasn’t confirmed. Check QA access and your local hep version, then retry.", joined ? "info" : "warning");
      } finally {
        ctx.ui.setWidget(widget, undefined);
        joining = false;
      }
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
      if (previous?.confirmed) {
        ctx.ui.notify("This session is already attached to that thread.");
        return;
      }
      busy.add(owner);
      try {
        if (!await ctx.ui.confirm("Attach this local session?", `QA workspace ${workspace}\nChannel ${channel}\nThread ${thread}\nThis shares only an attachment ID, not the transcript.`)) return;
        if (ctx.sessionManager.getSessionId() !== owner) return;
        const entry = previous ?? { workspace, channel, thread, id: crypto.randomUUID(), confirmed: false };
        local.set(owner, entry);
        entry.confirmed = await change("attach", entry);
        if (ctx.sessionManager.getSessionId() === owner) {
          ctx.ui.notify(entry.confirmed ? "Session attached to the QA Chat thread." : "Attachment not confirmed. Check your Chat device and retry the same command.", entry.confirmed ? "info" : "warning");
        }
      } catch {
        ctx.ui.notify("Attachment not confirmed. Check your Chat device and retry the same command.", "warning");
      } finally { busy.delete(owner); }
    },
  });

  pi.registerCommand("detach-hep-chat", {
    description: "Detach this local session from its QA Chat thread",
    async handler(_, ctx) {
      const owner = session(ctx);
      if (!owner || busy.has(owner)) return;
      const entry = local.get(owner);
      if (!entry) {
        ctx.ui.notify("This local session has no Chat attachment.");
        return;
      }
      busy.add(owner);
      try {
        if (await change("detach", entry)) {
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
      if (args.trim() || !entry?.confirmed) {
        ctx.ui.notify("Attach this session first, then run /share-hep-chat-progress without arguments.", "warning");
        return;
      }
      busy.add(owner);
      try {
        let note = pendingProgress.get(owner);
        if (note) {
          if (!await ctx.ui.confirm("Retry sharing the previous note?", "The prior attempt was not confirmed. Retrying won’t post a duplicate.")) return;
        } else {
          const body = (await ctx.ui.editor("Write a note for the attached QA Chat thread"))?.trim();
          if (!body) return;
          if ([...body].length > 1000 || /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/u.test(body)) {
            ctx.ui.notify("Use up to 1,000 characters of plain text, with no control codes.", "warning");
            return;
          }
          if (!await ctx.ui.confirm("Share this note?", `Only the note you wrote will be sent to QA thread ${entry.thread}.`)) return;
          note = { id: crypto.randomUUID(), body };
        }
        if (ctx.sessionManager.getSessionId() !== owner) return;
        pendingProgress.set(owner, note);
        const shared = await publish(["chat", "--env", "qa", "--workspace", entry.workspace,
          "device", "progress", entry.channel, entry.thread, "--attachment", entry.id, "--request-id", note.id], note.body);
        if (shared) pendingProgress.delete(owner);
        if (ctx.sessionManager.getSessionId() === owner) {
          ctx.ui.notify(shared ? "Progress shared." : "Progress not confirmed. Run /share-hep-chat-progress to retry.",
            shared ? "info" : "warning");
        }
      } catch {
        ctx.ui.notify("Progress not confirmed. Run /share-hep-chat-progress to retry.", "warning");
      } finally { busy.delete(owner); }
    },
  });
}
