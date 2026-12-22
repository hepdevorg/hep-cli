import { spawn } from "node:child_process";
import { stat } from "node:fs/promises";
import { isAbsolute } from "node:path";
import { createInterface } from "node:readline";
import type { ExtensionAPI, ExtensionContext } from "@oh-my-pi/pi-coding-agent";

import { registerChatAgents } from "./omp-chat-agents.ts";
import { chatSeat, registerChatDM, validChatUUID } from "./omp-chat-dm.ts";
import { type FeedOptions, registerChatFeed } from "./omp-chat-feed.ts";
import { registerChatSubscriptions } from "./omp-chat-subscriptions.ts";

const approvalWidget = "hepos-chat-device-approval";

// omp 19.2.0 replaced the terminal UI library Chat's screens are drawn with.
// An older omp loads this extension and fails only once a screen opens.
const oldestOmp = [19, 2] as const;

function checkOmpVersion(version: string): void {
  const [major, minor] = version.split(".").map(Number);
  if (major > oldestOmp[0] || (major === oldestOmp[0] && minor >= oldestOmp[1])) return;
  throw new Error(`hepos Chat needs omp ${oldestOmp.join(".")}.0 or later; this is omp ${version}. Update omp, then start it again.`);
}

type ShowApproval = (url: string, code: string, opened: boolean) => void;
type JoinResult = {
  code: number;
  workspace?: string;
};

// approvalPage is the device page a chat_device_code event names, when it is on the
// issuer's origin: QA's, or that of HEP_ISSUER_URL (issuer), which hep also uses.
export function approvalPage(event: unknown, issuer: string | undefined): { url: string; code: string; opened: boolean } | undefined {
  const e = event as { event?: unknown; verification_uri?: unknown; user_code?: unknown; browser_opened?: unknown } | null;
  if (
    e?.event !== "chat_device_code" ||
    typeof e.verification_uri !== "string" ||
    typeof e.user_code !== "string" ||
    !/^[A-Z0-9-]{1,32}$/.test(e.user_code)
  )
    return undefined;
  try {
    const origin = new URL(issuer === undefined || issuer === "" ? "https://id.qa.hep.dev" : issuer).origin;
    const url = new URL(e.verification_uri);
    if (
      url.origin !== origin ||
      url.pathname !== "/device" ||
      url.username ||
      url.password ||
      url.hash ||
      url.search !== `?user_code=${e.user_code}`
    )
      return undefined;
    return { url: url.href, code: e.user_code, opened: e.browser_opened === true };
  } catch {
    return undefined;
  }
}

function enrollDevice(helper: string, args: string[], signal: AbortSignal, showApproval: ShowApproval): Promise<JoinResult> {
  const { promise, resolve } = Promise.withResolvers<JoinResult>();
  const child = spawn(helper, args, { stdio: ["ignore", "pipe", "pipe"], timeout: 10 * 60_000 + 30_000 });
  const stop = () => child.kill();
  signal.addEventListener("abort", stop, { once: true });
  if (signal.aborted) stop();
  let output = "",
    oversized = false;
  child.stdout.setEncoding("utf8").on("data", (chunk: string) => {
    if (oversized) return;
    if (output.length + chunk.length > 2048) {
      oversized = true;
      return;
    }
    output += chunk;
  });
  const lines = createInterface({ input: child.stderr });
  lines.on("line", (line) => {
    if (signal.aborted || !line.startsWith("{") || line.length > 2048) return;
    try {
      const page = approvalPage(JSON.parse(line), process.env.HEP_ISSUER_URL);
      if (page) showApproval(page.url, page.code, page.opened);
    } catch {
      /* Never forward raw CLI output to the UI. */
    }
  });
  child.once("error", () => {
    resolve({ code: -1 });
  });
  child.once("close", (code) => {
    signal.removeEventListener("abort", stop);
    if (code !== 0 || signal.aborted || oversized) {
      resolve({ code: code === null || code === 0 ? -1 : code });
      return;
    }
    try {
      const seat = chatSeat(JSON.parse(output));
      if (seat) {
        resolve({ code: 0, workspace: seat.workspace });
        return;
      }
    } catch {
      /* Never forward raw CLI output to the UI. */
    }
    resolve({ code: -1 });
  });
  return promise;
}

// The installed CLI owns the enrollment and checks the exact local session
// binding. This extension never registers a model tool or sends a prompt;
// it hands Chat feed items to the enrolled session only as typed data.
export default function registerChat(
  pi: Pick<
    ExtensionAPI,
    | "registerCommand"
    | "on"
    | "appendEntry"
    | "setSessionName"
    | "sendMessage"
    | "registerTool"
    | "setActiveTools"
    | "getActiveTools"
    | "typebox"
  > & { pi: Pick<ExtensionAPI["pi"], "VERSION"> },
  enroll = enrollDevice,
  configuredHelper = process.env.HEP_CHAT_HELPER,
  feedOptions?: FeedOptions,
): void {
  checkOmpVersion(pi.pi.VERSION);
  const helper = configuredHelper && isAbsolute(configuredHelper) && !configuredHelper.includes("\0") ? configuredHelper : undefined;
  let pendingJoin: { owner: string; cancel: () => boolean } | undefined;

  const dm = registerChatDM(pi, helper, () => !!pendingJoin);
  const feed = registerChatFeed(pi, helper, feedOptions);
  registerChatAgents(pi, dm, feed.lastAgentMessage);
  registerChatSubscriptions(pi, dm, feed.recentThreads);

  const cancelSessionJoin = (_event: unknown, ctx: ExtensionContext) => {
    if (pendingJoin?.owner === ctx.sessionManager.getSessionId()) pendingJoin.cancel();
    dm.stop();
    return feed.stop();
  };
  pi.on("session_before_switch", (event, ctx) => {
    void cancelSessionJoin(event, ctx);
  });
  pi.on("session_before_branch", (event, ctx) => {
    void cancelSessionJoin(event, ctx);
  });
  // omp waits for this before it exits, so a cursor or claim fence Chat has
  // just confirmed is not lost half-written.
  pi.on("session_shutdown", cancelSessionJoin);
  // Only the exact enrolled session receives its feed, on startup, resume
  // and after joining; the CLI rejects every other session locally.
  pi.on("session_start", (_event, ctx) => {
    feed.start(ctx);
  });
  pi.on("session_switch", (_event, ctx) => {
    feed.start(ctx);
  });
  pi.on("before_agent_start", (event, ctx) => feed.systemPrompt(event, ctx));

  pi.registerCommand("join-hep-chat", {
    description: "Open Accounts to connect this session to a QA Chat workspace",
    async handler(args, ctx) {
      if (!ctx.hasUI) return;
      if (args.trim()) {
        ctx.ui.notify("Use /join-hep-chat without arguments. Choose the workspace in Accounts.", "warning");
        return;
      }
      const owner = ctx.sessionManager.getSessionId();
      if (!validChatUUID(owner)) {
        ctx.ui.notify("Start a local omp session before joining Chat.", "warning");
        return;
      }
      if (pendingJoin) {
        if (pendingJoin.owner === owner) {
          const cancelled = pendingJoin.cancel();
          ctx.ui.notify(
            cancelled
              ? "Stopped waiting for Chat enrollment. Run /join-hep-chat to retry."
              : "The previous Chat join is still stopping. Try again in a moment.",
          );
        } else {
          ctx.ui.notify("Finish the Chat join in its initiating session.", "warning");
        }
        return;
      }
      if (dm.busy()) {
        ctx.ui.notify("Finish the open Chat DM operation before joining.", "warning");
        return;
      }
      if (!helper) {
        ctx.ui.notify("Set HEP_CHAT_HELPER to the output of `/absolute/path/to/hep chat device helper-path`, then restart omp.", "warning");
        return;
      }
      const file = ctx.sessionManager.getSessionFile();
      if (!file) {
        ctx.ui.notify("Chat needs a saved omp session. Start omp with session saving enabled, then retry.", "warning");
        return;
      }
      const controller = new AbortController();
      const active = () => ctx.sessionManager.getSessionId() === owner && !controller.signal.aborted;
      pendingJoin = {
        owner,
        cancel: () => {
          if (controller.signal.aborted) return false;
          controller.abort();
          if (ctx.sessionManager.getSessionId() === owner) ctx.ui.setWidget(approvalWidget, undefined);
          return true;
        },
      };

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
      } catch {
        /* The session must be locally durable before enrollment. */
      }
      if (!saved || !active()) {
        pendingJoin = undefined;
        if (active()) ctx.ui.notify("omp couldn’t save this session. Check the session directory and retry /join-hep-chat.", "warning");
        return;
      }

      void (async () => {
        try {
          const result = await enroll(
            helper,
            ["chat", "--env", "qa", "device", "join", "--omp-session", owner, "--device-code-json", "--json"],
            controller.signal,
            (url, code, opened) => {
              if (!active()) return;
              ctx.ui.setWidget(approvalWidget, [
                "Approve the Chat device in Accounts",
                ...(opened ? [] : [url]),
                `Confirm code: ${code}`,
                "Run /join-hep-chat again to cancel.",
              ]);
            },
          );
          if (!active()) return;
          if (result.code === 0 && result.workspace) {
            ctx.ui.notify("This session is connected to QA Chat in the workspace you chose in Accounts.", "info");
            feed.start(ctx);
          } else {
            const recovery =
              result.code === 6
                ? "Unlock the OS credential store before retrying."
                : result.code === 4
                  ? "Disconnect the existing enrollment or return to its originating session."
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
}
