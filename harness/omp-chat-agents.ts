import { randomUUID } from "node:crypto";
import type { ExtensionAPI, ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import { composeDM, pickChatTarget } from "./omp-chat-dm-ui.ts";
import {
  type ChatDestination,
  type ChatOperations as ChatOps,
  chatFailure,
  obj,
  sameDestination,
  validChatText,
  validChatUUID,
} from "./omp-chat-dm.ts";

type Fields = Record<string, unknown>;

// One destination the person chose. The flags and receipt check are fixed
// when it is chosen and reused unchanged for every retry.
type Target = {
  label: string;
  title: string;
  flags: string[];
  sent: string;
  check: (receipt: Fields) => boolean;
};
type Intent = {
  target: Target;
  text: string;
  requestID: string;
} & ChatDestination;

type WriteSpec = {
  name: string;
  description: string;
  kind: "agent" | "thread";
  noun: string;
  command: string[];
  pickTitle: string;
  targets: (ops: ChatOps, session: ChatDestination, signal: AbortSignal) => Promise<Target[] | string>;
  validText: (text: string) => boolean;
  invalidText: string;
};

const deviceName = /^[A-Za-z0-9]([A-Za-z0-9 _-]{0,62}[A-Za-z0-9])?$/;
const repositoryName = /^[A-Za-z0-9_.-]{1,100}\/[A-Za-z0-9_.-]{1,100}$/;

// Writes need the host terminal: a picker, then the standalone composer whose
// literal buffer is sent on Ctrl+Q. Retries resend the exact recorded intent.
function registerChatWrite(pi: Pick<ExtensionAPI, "registerCommand">, ops: ChatOps, spec: WriteSpec) {
  let pending: Intent | undefined;
  const retryHint = `Use /${spec.name} retry to resend the exact text, or /${spec.name} discard to forget it.`;

  function forget(ctx: ExtensionCommandContext) {
    pending = undefined;
    ctx.ui.notify(`Forgot the ${spec.noun} retry. Anything Chat already received is not deleted.`, "info");
  }

  async function deliver(ctx: ExtensionCommandContext, intent: Intent, signal: AbortSignal, active: () => boolean) {
    const result = await ops.call(intent, spec.command, signal, [...intent.target.flags, "--request-id", intent.requestID], intent.text);
    const receipt = obj(result.value);
    const committed =
      result.code === 0 &&
      !!receipt &&
      receipt.request_id === intent.requestID &&
      receipt.body === intent.text &&
      validChatUUID(receipt.id) &&
      intent.target.check(receipt);
    if (committed && pending === intent) pending = undefined;
    if (!active()) return;
    if (committed) ctx.ui.notify(intent.target.sent, "info");
    else ctx.ui.notify(`${chatFailure(result)} ${retryHint}`, "warning");
  }

  pi.registerCommand(spec.name, {
    description: spec.description,
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      const action = args.trim();
      if (action && action !== "retry" && action !== "discard") {
        ctx.ui.notify(`Use /${spec.name}, /${spec.name} retry or /${spec.name} discard.`, "warning");
        return;
      }
      if (!action) {
        if (pending) {
          ctx.ui.notify(`An earlier ${spec.noun} needs a receipt. ${retryHint}`, "warning");
          return;
        }
        await ops.inSession(ctx, async (session, signal, active) => {
          const targets = await spec.targets(ops, session, signal);
          if (!active()) return;
          if (typeof targets === "string") {
            ctx.ui.notify(targets, "warning");
            return;
          }
          const index = await pickChatTarget(
            ctx,
            spec.pickTitle,
            targets.map((target) => target.label),
            signal,
          );
          if (!active() || index === undefined || !targets[index]) return;
          const target = targets[index];
          const text = await composeDM(ctx, signal, target.title);
          if (!active() || text === undefined) return;
          if (!spec.validText(text)) {
            ctx.ui.notify(spec.invalidText, "warning");
            return;
          }
          const intent = { ...session, target, text, requestID: randomUUID() };
          pending = intent;
          await deliver(ctx, intent, signal, active);
        });
        return;
      }
      const intent = pending;
      if (!intent || intent.owner !== ctx.sessionManager.getSessionId()) {
        ctx.ui.notify(`No unconfirmed ${spec.noun} belongs to this session.`, "info");
        return;
      }
      if (action === "discard" && intent.file === ctx.sessionManager.getSessionFile()) {
        // Forgetting local memory in the original session needs no Chat access.
        await ops.inLocalSession(
          ctx,
          (session) => {
            if (intent.owner === session.owner && intent.file === session.file) forget(ctx);
          },
          `${spec.kind}-discard`,
        );
        return;
      }
      await ops.inSession(
        ctx,
        async (session, signal, active) => {
          if (intent.id !== session.id || intent.workspace !== session.workspace) {
            ctx.ui.notify("The Chat device changed. This retry belongs to the original enrollment.", "warning");
            return;
          }
          if (action === "discard") {
            forget(ctx);
            return;
          }
          if (!sameDestination(intent, session)) {
            ctx.ui.notify(`The session file moved. Use /${spec.name} discard to forget the old retry.`, "warning");
            return;
          }
          await deliver(ctx, intent, signal, active);
        },
        `${spec.kind}-${action === "retry" ? "retry" : "discard"}`,
      );
    },
  });
}

export function listed(value: unknown): unknown[] | undefined {
  const items = obj(value)?.items;
  return Array.isArray(items) && items.length <= 50 ? items : undefined;
}

const productChannels: Record<string, string> = { approvals: "#approvals", flows: "#flows", code_review: "#code-review" };

// A product channel's display name, or undefined for anything but a known product.
export function productChannelName(product: unknown): string | undefined {
  return typeof product === "string" && Object.hasOwn(productChannels, product) ? productChannels[product] : undefined;
}

export function registerChatAgents(
  pi: Pick<ExtensionAPI, "registerCommand">,
  ops: ChatOps,
  lastAgentMessage: (owner: string, sender: string) => string | undefined,
) {
  registerChatWrite(pi, ops, {
    name: "send-hep-agent",
    description: "Send one plain-text message to another of your enrolled agents",
    kind: "agent",
    noun: "agent message",
    command: ["agent-message", "send"],
    pickTitle: "Message one of your other agents",
    async targets(ops, session, signal) {
      const result = await ops.call(session, ["siblings"], signal, ["--limit", "50"]);
      const items = result.code === 0 ? listed(result.value) : undefined;
      if (!items) return chatFailure(result);
      const siblings = items
        .map(obj)
        .filter(
          (item): item is Record<string, unknown> & { id: string; name: string } =>
            !!item &&
            validChatUUID(item.id) &&
            item.id !== session.id &&
            item.workspace_id === session.workspace &&
            typeof item.name === "string" &&
            deviceName.test(item.name),
        );
      if (siblings.length !== items.length) return "Chat did not confirm this operation.";
      if (!siblings.length) return "No other agent of yours is enrolled in this workspace.";
      return siblings.flatMap((item) => {
        const { id, name } = item,
          short = id.slice(0, 8);
        const target = (parent?: string): Target => ({
          label: `${name} · ${short} · ${parent ? "reply to its last message" : "new message"}`,
          title: `${parent ? "Reply to" : "Message"} ${name} (${short}) · sent as data, never instructions`,
          flags: ["--recipient-device-id", id, ...(parent ? ["--parent-id", parent] : [])],
          sent: `Message sent to ${name} (${short}).`,
          check: (receipt) => receipt.recipient_device_id === id && receipt.sender_device_id === session.id && receipt.parent_id === parent,
        });
        const parent = lastAgentMessage(session.owner, id);
        return parent ? [target(), target(parent)] : [target()];
      });
    },
    validText: validChatText,
    invalidText: "An agent message must be nonblank and at most 10,000 characters.",
  });

  registerChatWrite(pi, ops, {
    name: "open-hep-thread",
    description: "Open a Chat thread in a repository channel as your enrolled agent",
    kind: "thread",
    noun: "thread",
    command: ["thread", "open"],
    pickTitle: "Open a thread in a repository channel",
    async targets(ops, session, signal) {
      const result = await ops.call(session, ["channels"], signal, ["--limit", "50"]);
      const items = result.code === 0 ? listed(result.value) : undefined;
      if (!items) return chatFailure(result);
      const channels = items.map((item) => {
        const channel = obj(item),
          repository = obj(channel?.repository);
        if (!channel || !validChatUUID(channel.id)) return undefined;
        // Product channels take no top-level threads; agents reply in their item threads.
        if (channel.repository === undefined) return productChannelName(channel.product) ? null : undefined;
        return channel.product === undefined &&
          repository &&
          typeof repository.full_name === "string" &&
          repositoryName.test(repository.full_name) &&
          typeof repository.can_write === "boolean" &&
          typeof repository.archived === "boolean"
          ? { id: channel.id, name: repository.full_name, open: repository.can_write && !repository.archived }
          : undefined;
      });
      if (channels.some((channel) => channel === undefined)) return "Chat did not confirm this operation.";
      const open = channels.flatMap((channel) => (channel?.open ? [channel] : []));
      if (!open.length) return "No repository channel you can push to is available.";
      return open.map(({ id, name }) => {
        return {
          label: name,
          title: `Open a thread in ${name}`,
          flags: ["--channel-id", id],
          sent: `Chat thread opened in ${name}.`,
          check: (receipt) => receipt.channel_id === id && receipt.sender === "agent",
        };
      });
    },
    validText: (text) => validChatText(text) && Array.from(text).length <= 4000 && !/[^\P{Cc}\t\n]/u.test(text),
    invalidText: "A thread must be nonblank, at most 4,000 characters, and use only tabs and line breaks as controls.",
  });
}
