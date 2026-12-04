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

// This extension never registers a model tool or sends a prompt. It only calls
// the installed hep CLI after the person explicitly confirms the destination.
export default function registerChat(pi: Pick<ExtensionAPI, "registerCommand" | "exec">): void {
  const local = new Map<string, Attachment>();
  const busy = new Set<string>();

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
          ctx.ui.notify("Session detached from the QA Chat thread.");
        } else {
          ctx.ui.notify("Detach not confirmed. Retry before attaching to a different thread.", "warning");
        }
      } catch {
        ctx.ui.notify("Detach not confirmed. Retry before attaching to a different thread.", "warning");
      } finally { busy.delete(owner); }
    },
  });
}
