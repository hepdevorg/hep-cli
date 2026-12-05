import { spawn } from "node:child_process";
import { isAbsolute } from "node:path";
import { createInterface } from "node:readline";
import type { ExtensionAPI, ExtensionCommandContext, ExtensionContext } from "@oh-my-pi/pi-coding-agent";
import { loadTaskWidgets, privateTaskConfirm, privateTaskResult, taskPreview, type TaskWidgets } from "./omp-chat-task-ui.ts";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const nilUUID = "00000000-0000-0000-0000-000000000000";

interface Attachment {
  workspace: string;
  channel: string;
  thread: string;
  device: string;
  id: string;
  state: "pending" | "active" | "detaching";
  repository: string;
  acceptTasks: boolean;
  inbox?: TaskInbox;
}

interface Progress {
  id: string;
  body: string;
}

interface ClaimedTask {
  id: string;
  instruction: string;
  accepted: boolean;
  result?: string;
}

interface TaskInbox {
  delay: number;
  disabled?: boolean;
  task?: ClaimedTask;
}

interface TaskPoll {
  owner: string;
  entry: Attachment;
  ctx: ExtensionContext;
  inbox: TaskInbox;
  controller: AbortController;
  cancelTimer?: () => void;
  announcedTaskId?: string;
}

const taskPollMin = 10_000;
const taskPollMax = 60_000;
type Schedule = (callback: () => void, delay: number) => () => void;
const scheduleTaskPoll: Schedule = (callback, delay) => {
  const timer = setTimeout(callback, delay);
  timer.unref();
  return () => clearTimeout(timer);
};

function validTaskText(text: unknown): text is string {
  return typeof text === "string" && !!text.trim() && [...text].length <= 1000
    && !/[\u0000-\u0008\u000b-\u001f\u007f-\u009f\uD800-\uDFFF\uFEFF]/u.test(text);
}

function taskScope(receipt: unknown, entry: Attachment): receipt is Record<string, unknown> {
  if (!receipt || typeof receipt !== "object") return false;
  const candidate = receipt as Record<string, unknown>;
  return candidate.workspace_id === entry.workspace && candidate.channel_id === entry.channel
    && candidate.thread_id === entry.thread && candidate.attachment_id === entry.id && candidate.device_id === entry.device;
}

function taskArgs(entry: Attachment, action: "claim" | "confirm" | "complete" | "abandon", id?: string): string[] {
  return [...qaDevice(entry.workspace), `${action}-task`, entry.channel, entry.thread, ...(id ? [id] : []),
    "--device-id", entry.device, "--attachment", entry.id, "--json"];
}

function sendTaskResult(helper: string, args: string[], body: string, signal: AbortSignal): Promise<{ code: number; stdout: string }> {
  const { promise, resolve } = Promise.withResolvers<{ code: number; stdout: string }>();
  const child = spawn(helper, args, { signal, stdio: ["pipe", "pipe", "ignore"], timeout: 15_000 });
  let output = "", failed = false;
  child.stdout.setEncoding("utf8").on("data", (chunk: string) => {
    if (failed) return;
    if (output.length + chunk.length > 1024) { failed = true; return; }
    output += chunk;
  });
  child.once("error", () => { failed = true; });
  child.stdin.once("error", () => { failed = true; });
  child.once("close", code => resolve({ code: code === 0 && failed ? -1 : code ?? -1, stdout: failed ? "" : output }));
  child.stdin.end(body, "utf8");
  return promise;
}

// Keep transport failures distinct from CLI rejections (internal/exit/exit.go).
const rejected = (code: number) => code >= 2 && code <= 6;
const qaDevice = (workspace: string) => ["chat", "--env", "qa", "--workspace", workspace, "device"];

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

function enrollDevice(helper: string, args: string[], showApproval: (url: string, code: string) => void): Promise<boolean> {
  const { promise, resolve } = Promise.withResolvers<boolean>();
  const child = spawn(helper, args, { stdio: ["ignore", "ignore", "pipe"], timeout: 10 * 60_000 });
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

// Device task instructions are review-only. In particular they never enter the
// composer, the model's context, its tool loop, or any shell command.
export default function registerChat(
  pi: Pick<ExtensionAPI, "registerCommand" | "exec"> & Partial<Pick<ExtensionAPI, "on">> & {
    pi?: Pick<ExtensionAPI["pi"], "VERSION">;
  },
  publish = sendProgress,
  enroll = enrollDevice,
  configuredHelper = process.env.HEP_CHAT_HELPER,
  schedule = scheduleTaskPoll,
  complete = sendTaskResult,
  widgetsLoader = loadTaskWidgets,
): void {
  const local = new Map<string, Attachment>();
  const busy = new Set<string>();
  const pendingProgress = new Map<string, Progress>();
  let joining = false;
  const helper = configuredHelper && isAbsolute(configuredHelper) && !configuredHelper.includes("\0") ? configuredHelper : undefined;
  let polling: TaskPoll | undefined;
  let claimInFlight: AbortController | undefined;
  let widgets: Promise<TaskWidgets> | undefined;
  let epoch = 0;
  let focused: ExtensionContext | undefined;

  function localTaskUI(ctx: ExtensionContext) {
    return ctx.hasUI && ctx.mode === "tui" && pi.pi?.VERSION === "19.1.1" && typeof ctx.ui.custom === "function";
  }

  function parkTasks() {
    if (!polling) return;
    const scope = polling;
    polling = undefined;
    scope.cancelTimer?.();
    scope.controller.abort();
  }

  function disableTasks(scope: TaskPoll) {
    scope.inbox.disabled = true;
    scope.inbox.task = undefined;
    if (polling?.inbox === scope.inbox) parkTasks();
  }

  function focusTasks(ctx: ExtensionContext) {
    focused = ctx;
    const owner = ctx.sessionManager.getSessionId();
    if (polling?.owner === owner) return;
    parkTasks();
    const entry = local.get(owner);
    const inbox = entry?.inbox;
    if (entry?.state !== "active" || !inbox || inbox.disabled || !localTaskUI(ctx)) return;
    polling = { owner, entry, inbox, ctx, controller: new AbortController() };
    if (inbox.task) announceTask(polling, inbox.task);
    else scheduleClaim(polling);
  }

  const sessionChanged = (_event: unknown, ctx: ExtensionContext) => {
    epoch++;
    focusTasks(ctx);
  };
  pi.on?.("session_switch", sessionChanged);
  pi.on?.("session_branch", sessionChanged);
  pi.on?.("session_shutdown", () => {
    epoch++;
    parkTasks();
    claimInFlight?.abort();
  });

  function owns(scope: TaskPoll): boolean {
    return !scope.inbox.disabled && scope.entry.state === "active" && local.get(scope.owner) === scope.entry;
  }

  function livePoll(scope: TaskPoll): boolean {
    return polling === scope && owns(scope) && !scope.controller.signal.aborted && localTaskUI(scope.ctx);
  }

  function current(scope: TaskPoll, ctx = scope.ctx): boolean {
    return livePoll(scope) && localTaskUI(ctx) && ctx.sessionManager.getSessionId() === scope.owner;
  }

  function announceTask(scope: TaskPoll, task: ClaimedTask) {
    scope.announcedTaskId = task.id;
    scope.ctx.ui.notify("An approved Chat task is ready for local review. Run /review-hep-chat-task.");
  }

  function scheduleClaim(scope: TaskPoll) {
    if (!livePoll(scope) || scope.cancelTimer || (scope.inbox.task && scope.announcedTaskId === scope.inbox.task.id)) return;
    scope.cancelTimer = schedule(() => {
      scope.cancelTimer = undefined;
      void claim(scope);
    }, scope.inbox.delay);
  }

  async function claim(scope: TaskPoll) {
    if (!helper || !livePoll(scope)) return;
    // A failed resume can temporarily replace the manager's ID without a
    // session_switch event. Keep the original timer but issue no request.
    if (!current(scope)) {
      scheduleClaim(scope);
      return;
    }
    if (scope.inbox.task) {
      announceTask(scope, scope.inbox.task);
      return;
    }
    if (claimInFlight || busy.has(scope.owner) || !scope.ctx.isIdle() || scope.ctx.hasPendingMessages()) {
      scheduleClaim(scope);
      return;
    }
    const request = new AbortController();
    claimInFlight = request;
    const { entry, inbox } = scope;
    try {
      const result = await pi.exec(helper, taskArgs(entry, "claim"), {
        signal: request.signal, timeout: 15_000,
      });
      // Claim is at-most-once. An already issued claim can settle while its
      // exact session is parked, but must never become a new session's work.
      if (!owns(scope)) return;
      const active = polling?.inbox === inbox && current(polling) ? polling : undefined;
      if (rejected(result.code)) {
        disableTasks(scope);
        active?.ctx.ui.notify("Chat task polling stopped: this device or attachment is no longer available.", "warning");
        return;
      }
      if (result.code !== 0) return;
      let receipt: unknown;
      if (result.stdout.length <= 16_384) {
        try { receipt = JSON.parse(result.stdout); } catch { /* Stop on an invalid success receipt. */ }
      }
      const scoped = taskScope(receipt, entry) ? receipt : undefined;
      if (scoped?.state === "empty" && scoped.id === undefined
        && scoped.instruction === undefined && scoped.repository === undefined) return;
      if (scoped?.state !== "claimed" || typeof scoped.id !== "string" || !uuid.test(scoped.id)
        || scoped.id === nilUUID || scoped.repository !== entry.repository || !validTaskText(scoped.instruction)) {
        disableTasks(scope);
        active?.ctx.ui.notify("Chat task polling stopped: the claim did not confirm this exact attachment and repository.", "warning");
        return;
      }
      inbox.delay = taskPollMin;
      inbox.task = { id: scoped.id, instruction: scoped.instruction, accepted: false };
      if (active) announceTask(active, inbox.task);
    } catch { /* Never display helper output. Retry after backoff, not concurrently. */ }
    finally {
      claimInFlight = undefined;
      if (!inbox.task) inbox.delay = Math.min(inbox.delay * 2, taskPollMax);
      if (polling?.inbox === inbox) scheduleClaim(polling);
    }
  }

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

  async function deviceJSON(helper: string, workspace: string, ...args: string[]) {
    const result = await pi.exec(helper, [...qaDevice(workspace), ...args, "--json"], { timeout: 15_000 });
    if (result.code !== 0) throw new Error("Chat device is unavailable");
    return JSON.parse(result.stdout);
  }

  async function audience(helper: string, workspace: string, channel: string) {
    const seat = await deviceJSON(helper, workspace, "status");
    if (seat?.workspace_id !== workspace || typeof seat.id !== "string" || !uuid.test(seat.id) || seat.id === nilUUID ||
      typeof seat.name !== "string" || !/^[A-Za-z0-9 _-]{1,64}$/.test(seat.name)) throw new Error("Invalid Chat enrollment");
    const device: string = seat.id;
    const cursors = new Set<string>();
    let cursor: string | undefined;
    do {
      const page = await deviceJSON(helper, workspace, "channels", "--limit", "50", ...(cursor ? ["--cursor", cursor] : []));
      const repo = page?.items?.find((item: { id: string }) => item.id === channel)?.repository?.full_name;
      if (typeof repo === "string" && /^[\w.-]+\/[\w.-]+$/.test(repo)) {
        return { device, repository: repo, destination: `QA workspace ${workspace}\nRepository ${repo}\nDevice ${seat.name} (${device})\nChannel ${channel}` };
      }
      const next = page?.next_cursor;
      if (typeof next !== "string" || !next || cursors.has(next)) break;
      cursors.add(next);
      cursor = next;
    } while (cursor);
    throw new Error("Repository is not visible to this device");
  }

  async function change(helper: string, action: "attach" | "detach", entry: Attachment): Promise<number> {
    const result = await pi.exec(helper, [...qaDevice(entry.workspace), action, entry.channel, entry.thread,
      ...(action === "attach" ? ["--device-id", entry.device] : []),
      ...(action === "attach" && entry.acceptTasks ? ["--accept-tasks"] : []),
      "--json", "--attachment", entry.id], { timeout: 15_000 });
    if (result.code !== 0) return result.code;
    try {
      const receipt = JSON.parse(result.stdout);
      return receipt?.workspace_id === entry.workspace && receipt.channel_id === entry.channel
        && receipt.thread_id === entry.thread && receipt.attachment_id === entry.id
        && (action !== "attach" || receipt.accept_tasks === (entry.acceptTasks || undefined)) ? 0 : -1;
    } catch { return -1; }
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
      const helper = requireHelper(ctx);
      if (!helper) return;
      joining = true;
      const widget = "hepos-chat-device-approval";
      try {
        if (!await ctx.ui.confirm("Enroll this device in QA Chat?", `${label}\nWorkspace ${workspace}`)) return;
        const joined = await enroll(helper, ["chat", "--env", "qa", "--workspace", workspace, "device", "join", "--name", label, "--device-code-json"], (url, code) => {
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
    description: "Attach to QA Chat: WORKSPACE CHANNEL THREAD [--accept-tasks for manual local review]",
    async handler(args, ctx) {
      const owner = session(ctx);
      if (!owner || busy.has(owner)) return;
      const parts = args.trim().split(/\s+/);
      const acceptTasks = parts.length === 4 && parts[3] === "--accept-tasks";
      if (acceptTasks) parts.pop();
      if (parts.length !== 3 || !parts.every(part => uuid.test(part) && part !== nilUUID)) {
        ctx.ui.notify("Use /attach-hep-chat WORKSPACE CHANNEL THREAD with the three exact IDs.", "warning");
        return;
      }
      const [workspace, channel, thread] = parts as [string, string, string];
      const previous = local.get(owner);
      if (acceptTasks && (!pi.on || !localTaskUI(ctx))) {
        ctx.ui.notify("Task opt-in requires the verified private terminal UI in omp 19.1.1.", "warning");
        return;
      }
      if (previous && previous.acceptTasks !== acceptTasks) {
        ctx.ui.notify("Detach before changing task opt-in for this attachment.", "warning");
        return;
      }
      if (previous && (previous.workspace !== workspace || previous.channel !== channel || previous.thread !== thread)) {
        ctx.ui.notify("Detach this session before choosing a different thread.", "warning");
        return;
      }
      if (previous?.state === "detaching") {
        ctx.ui.notify("Finish detaching before attaching again.", "warning");
        return;
      }
      if (previous?.state === "active") {
        if (previous.inbox && !previous.inbox.disabled && polling?.entry !== previous) {
          focusTasks(ctx);
          ctx.ui.notify("Task review resumed for this exact attachment.");
          return;
        }
        ctx.ui.notify("This session is already attached to that thread.");
        return;
      }
      const helper = requireHelper(ctx);
      if (!helper) return;
      busy.add(owner);
      const startEpoch = epoch;
      try {
        const { device, repository, destination } = await audience(helper, workspace, channel);
        if (epoch !== startEpoch || ctx.sessionManager.getSessionId() !== owner) return;
        if (previous && previous.device !== device) {
          ctx.ui.notify("The Chat device changed. Restore the original enrollment or run /detach-hep-chat forget before attaching again.", "warning");
          return;
        }
        if (acceptTasks) {
          if (!await privateTaskConfirm(ctx, await (widgets ??= widgetsLoader()), {
            title: "Attach and receive approved Chat tasks?",
            details: `${destination}\nThread ${thread}\nOnly an attachment ID is shared. Nothing is dispatched to the agent. Results go only to the verified owner if you write and confirm them.`,
            action: "Attach and opt in",
          })) return;
        } else if (!await ctx.ui.confirm("Attach this local session?", `${destination}\nThread ${thread}\nOnly an attachment ID is shared, not the transcript.`)) return;
        if (epoch !== startEpoch || ctx.sessionManager.getSessionId() !== owner) return;
        const entry: Attachment = previous ?? {
          workspace, channel, thread, device, repository, acceptTasks, id: crypto.randomUUID(), state: "pending",
          inbox: acceptTasks ? { delay: taskPollMin } : undefined,
        };
        local.set(owner, entry);
        const code = await change(helper, "attach", entry);
        if (code === 0) entry.state = "active";
        else if (!previous && rejected(code)) local.delete(owner);
        if (epoch === startEpoch && ctx.sessionManager.getSessionId() === owner) {
          if (code === 0 && entry.inbox) focusTasks(ctx);
          ctx.ui.notify(code === 0 ? "Session attached to the QA Chat thread."
            : !previous && rejected(code) ? "Chat refused this attachment. Verify the destination and try again."
            : "Attachment not confirmed. Retry the same destination.", code === 0 ? "info" : "warning");
        } else if (code === 0 && focused?.sessionManager.getSessionId() === owner && entry.inbox) focusTasks(focused);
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
          if (polling?.entry === entry) parkTasks();
          local.delete(owner);
          pendingProgress.delete(owner);
          ctx.ui.notify("Local attachment forgotten.");
          return;
        }
        const helper = requireHelper(ctx);
        if (!helper) return;
        entry.state = "detaching";
        if (polling?.entry === entry) parkTasks();
        if (await change(helper, "detach", entry) === 0) {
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

  function advanceTask(scope: TaskPoll) {
    scope.inbox.task = undefined;
    if (polling?.inbox === scope.inbox) scheduleClaim(polling);
  }

  function taskRejected(scope: TaskPoll, code: number, ctx: ExtensionContext): boolean {
    if (!rejected(code)) return false;
    if (code === 5 || code === 6) {
      const active = current(scope, ctx);
      disableTasks(scope);
      if (active) ctx.ui.notify("Chat task polling stopped: this device is no longer authorized. No result was sent by this attempt.", "warning");
    } else {
      advanceTask(scope);
      if (current(scope, ctx)) ctx.ui.notify("Chat refused this task action. The queue can continue; no result was sent by this attempt.", "warning");
    }
    return true;
  }

  pi.registerCommand("review-hep-chat-task", {
    description: "Review and accept the exact approved Chat text for manual handling",
    async handler(args, ctx) {
      const scope = polling;
      if (!helper || !scope || !current(scope, ctx) || busy.has(scope.owner)) return;
      const task = scope.inbox.task;
      if (args.trim() || !task) {
        ctx.ui.notify("There is no approved Chat task available for this session.");
        return;
      }
      const { owner, entry, controller: { signal } } = scope;
      busy.add(owner);
      try {
        const accepted = await privateTaskConfirm(ctx, await (widgets ??= widgetsLoader()), {
          title: task.accepted ? "Approved instruction" : "Accept this exact Chat task for manual handling?",
          details: `Repository ${entry.repository}\nTask ${task.id}\nThe JSON text is between | markers. It will not be sent to the agent.`,
          preview: taskPreview(task.instruction),
          action: task.accepted ? "Close review" : "Accept task",
        }, signal);
        if (!accepted || !current(scope, ctx) || task.accepted) return;
        const status = await pi.exec(helper, [...qaDevice(entry.workspace), "status", "--json"], { signal, timeout: 15_000 });
        if (!current(scope, ctx)) return;
        if (rejected(status.code)) {
          disableTasks(scope);
          ctx.ui.notify("The Chat device is no longer available. Nothing was dispatched.", "warning");
          return;
        }
        if (status.code !== 0 || status.stdout.length > 1024) throw new Error();
        const seat = JSON.parse(status.stdout);
        if (seat?.id !== entry.device || seat.workspace_id !== entry.workspace) {
          disableTasks(scope);
          ctx.ui.notify("The Chat device changed. Nothing was dispatched.", "warning");
          return;
        }
        const result = await pi.exec(helper, taskArgs(entry, "confirm", task.id), { signal, timeout: 15_000 });
        if (!current(scope, ctx) || taskRejected(scope, result.code, ctx)) return;
        if (result.code !== 0 || result.stdout.length > 1024) throw new Error();
        const receipt: unknown = JSON.parse(result.stdout);
        if (!taskScope(receipt, entry) || receipt.state !== "confirmed" || receipt.id !== task.id) throw new Error();
        task.accepted = true;
        ctx.ui.notify("Task accepted for manual handling; no agent was started. Use /share-hep-chat-task-result to write a private result.");
      } catch {
        if (current(scope, ctx)) ctx.ui.notify("Chat could not confirm this task and device. Nothing was dispatched.", "warning");
      } finally { busy.delete(owner); }
    },
  });

  pi.registerCommand("share-hep-chat-task-result", {
    description: "Write and explicitly share a private result for your accepted Chat task",
    async handler(args, ctx) {
      const scope = polling;
      if (!helper || args.trim() || !scope || !current(scope, ctx) || busy.has(scope.owner)) return;
      const task = scope.inbox.task;
      if (!task?.accepted) {
        ctx.ui.notify("Review and accept the task locally before sharing a private result.");
        return;
      }
      const { owner, entry, controller: { signal } } = scope;
      busy.add(owner);
      try {
        const ui = await (widgets ??= widgetsLoader());
        const result = task.result ?? await privateTaskResult(ctx, ui, signal);
        if (!current(scope, ctx) || result === undefined) return;
        if (!validTaskText(result)) {
          ctx.ui.notify("Write up to 1,000 characters of nonblank plain text, without a BOM or control codes.", "warning");
          return;
        }
        if (!await privateTaskConfirm(ctx, ui, {
          title: task.result === undefined ? "Share this exact private result?" : "Retry this exact private result?",
          details: `Repository ${entry.repository}\nTask ${task.id}\nOnly the text below (JSON between | markers) goes to the verified owner’s Chat task inbox.`,
          preview: taskPreview(result),
          action: "Share private result",
        }, signal) || !current(scope, ctx)) return;
        task.result = result;
        const reply = await complete(helper, taskArgs(entry, "complete", task.id), result, signal);
        if (!current(scope, ctx) || taskRejected(scope, reply.code, ctx)) return;
        if (reply.code !== 0 || reply.stdout.length > 1024) throw new Error();
        const receipt: unknown = JSON.parse(reply.stdout);
        if (!taskScope(receipt, entry) || receipt.state !== "completed" || receipt.id !== task.id) throw new Error();
        advanceTask(scope);
        ctx.ui.notify("Private task result shared.");
      } catch {
        if (current(scope, ctx)) ctx.ui.notify("Private result not confirmed. Retry only the same result.", "warning");
      } finally { busy.delete(owner); }
    },
  });

  pi.registerCommand("abandon-hep-chat-task", {
    description: "Cancel the claimed task without sharing a result",
    async handler(args, ctx) {
      const scope = polling;
      if (!helper || args.trim() || !scope || !current(scope, ctx) || busy.has(scope.owner)) return;
      const task = scope.inbox.task;
      if (!task) {
        ctx.ui.notify("There is no claimed Chat task to abandon for this session.");
        return;
      }
      const { owner, entry, controller: { signal } } = scope;
      busy.add(owner);
      try {
        if (!await privateTaskConfirm(ctx, await (widgets ??= widgetsLoader()), {
          title: "Abandon this claimed Chat task?",
          details: `Repository ${entry.repository}\nTask ${task.id}\nThis cancels the task. No draft result will be sent.`,
          action: "Abandon task",
        }, signal) || !current(scope, ctx)) return;
        const result = await pi.exec(helper, taskArgs(entry, "abandon", task.id), { signal, timeout: 15_000 });
        if (!current(scope, ctx) || taskRejected(scope, result.code, ctx)) return;
        if (result.code !== 0 || result.stdout.length > 1024) throw new Error();
        const receipt: unknown = JSON.parse(result.stdout);
        if (!taskScope(receipt, entry) || receipt.state !== "abandoned" || receipt.id !== task.id) throw new Error();
        advanceTask(scope);
        ctx.ui.notify("Chat task abandoned. No result was shared.");
      } catch {
        if (current(scope, ctx)) ctx.ui.notify("Abandonment not confirmed. Retry /abandon-hep-chat-task.", "warning");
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
        const code = await publish(helper, [...qaDevice(entry.workspace), "progress", entry.channel, entry.thread,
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
