import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
import { listed, productChannelName } from "./omp-chat-agents.ts";
import { confirmChatChoice, pickChatMany, pickChatTarget, showChatLines } from "./omp-chat-dm-ui.ts";
import { type ChatDestination, type ChatOperations as ChatOps, chatFailure, obj, validChatUUID } from "./omp-chat-dm.ts";
import type { RecentThread } from "./omp-chat-feed.ts";

const repositoryName = /^[A-Za-z0-9_.-]{1,100}\/[A-Za-z0-9_.-]{1,100}$/;
const eventName = /^[a-z][a-z0-9_]{0,62}$/;
const eventLabel = /^[\p{L}\p{N}][\p{L}\p{N} '’()-]{0,79}$/u;
const unconfirmed = "Chat did not confirm this operation.";

type Subscription = {
  id: string;
  target: string;
  channel?: string;
  root?: string;
  events?: string[];
  origin: string;
};
type Choice = {
  label: string;
  channel: string;
  root?: string;
};

// Only this seat's own subscription, in a shape Chat stores.
function subscription(value: unknown, session: ChatDestination): Subscription | undefined {
  const s = obj(value),
    device = obj(s?.device);
  if (!s || !device || device.id !== session.id || !validChatUUID(s.id) || (s.origin !== "browser" && s.origin !== "device")) return;
  const events = s.event_types;
  if (
    events !== undefined &&
    (!Array.isArray(events) ||
      !events.length ||
      events.length > 32 ||
      !events.every((name) => typeof name === "string" && eventName.test(name)))
  )
    return;
  const thread = s.target === "thread" && validChatUUID(s.channel_id) && validChatUUID(s.root_id) && events === undefined;
  const channel = s.target === "channel" && validChatUUID(s.channel_id) && s.root_id === undefined;
  const workspace = s.target === "workspace" && s.channel_id === undefined && s.root_id === undefined;
  if (!thread && !channel && !workspace) return;
  return {
    id: s.id,
    target: s.target as string,
    origin: s.origin,
    ...(s.channel_id ? { channel: s.channel_id as string } : {}),
    ...(s.root_id ? { root: s.root_id as string } : {}),
    ...(events ? { events: events as string[] } : {}),
  };
}

async function channelNames(ops: ChatOps, session: ChatDestination, signal: AbortSignal): Promise<Map<string, string> | string> {
  const result = await ops.call(session, ["channels"], signal, ["--limit", "50"]);
  const items = result.code === 0 ? listed(result.value) : undefined;
  if (!items) return chatFailure(result);
  const names = new Map<string, string>();
  for (const item of items) {
    const channel = obj(item),
      repository = obj(channel?.repository);
    if (!channel || !validChatUUID(channel.id)) return unconfirmed;
    if (channel.repository === undefined) {
      const name = productChannelName(channel.product);
      if (!name) return unconfirmed;
      names.set(channel.id, name);
      continue;
    }
    if (
      channel.product !== undefined ||
      !repository ||
      typeof repository.full_name !== "string" ||
      !repositoryName.test(repository.full_name)
    )
      return unconfirmed;
    names.set(channel.id, repository.full_name);
  }
  return names;
}

// The channel-wide event types, in Chat's order, with labels.
async function eventTypes(ops: ChatOps, session: ChatDestination, signal: AbortSignal): Promise<Map<string, string> | string> {
  const result = await ops.call(session, ["subscriptions", "event-types"], signal, []);
  const items = result.code === 0 ? obj(result.value)?.items : undefined;
  if (!Array.isArray(items) || items.length > 64) return chatFailure(result);
  const types = new Map<string, string>();
  for (const item of items) {
    const type = obj(item);
    if (
      !type ||
      typeof type.event_type !== "string" ||
      !eventName.test(type.event_type) ||
      typeof type.label !== "string" ||
      !eventLabel.test(type.label) ||
      typeof type.channel_wide !== "boolean"
    )
      return unconfirmed;
    if (type.channel_wide) types.set(type.event_type, type.label);
  }
  return types;
}

// The seat's own subscriptions, described with channel names and event
// labels. Helper calls run one at a time: each may rotate the device token.
async function listing(ops: ChatOps, session: ChatDestination, signal: AbortSignal) {
  const result = await ops.call(session, ["subscriptions", "list"], signal, ["--limit", "50"]);
  const items = result.code === 0 ? listed(result.value) : undefined;
  if (!items) return chatFailure(result);
  const own: Subscription[] = [];
  for (const item of items) {
    const s = subscription(item, session);
    if (!s) return unconfirmed;
    own.push(s);
  }
  const names = await channelNames(ops, session, signal);
  if (typeof names === "string") return names;
  const labels = await eventTypes(ops, session, signal);
  if (typeof labels === "string") return labels;
  return { items: own, lines: own.map((item) => describe(item, names, labels)), more: !!obj(result.value)?.next_cursor };
}

function describe(s: Subscription, names: Map<string, string>, labels: Map<string, string>): string {
  const name = s.channel ? (names.get(s.channel) ?? `channel ${s.channel.slice(0, 8)}`) : "";
  const what = s.target === "workspace" ? "the whole workspace" : s.root !== undefined ? `${name} · thread ${s.root.slice(0, 8)}` : name;
  const events =
    s.target === "thread"
      ? "every reply and event"
      : s.events
        ? s.events.map((event) => labels.get(event) ?? event).join(", ")
        : "every event";
  return `${what} · ${events} · added ${s.origin === "device" ? "from an agent terminal" : "in the Chat browser"}`;
}

// Subscriptions only bring this agent information; every change happens
// here, at the owner's request, after a host-terminal confirmation.
export function registerChatSubscriptions(
  pi: Pick<ExtensionAPI, "registerCommand">,
  ops: ChatOps,
  recentThreads: (owner: string) => RecentThread[],
) {
  pi.registerCommand("hep-chat-subscribe", {
    description: "Subscribe this enrolled agent to a Chat thread, repository channel or product channel",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      if (args.trim()) {
        ctx.ui.notify("Use /hep-chat-subscribe without arguments.", "warning");
        return;
      }
      await ops.inSession(ctx, async (session, signal, active) => {
        const names = await channelNames(ops, session, signal);
        if (!active()) return;
        if (typeof names === "string") {
          ctx.ui.notify(names, "warning");
          return;
        }
        if (!names.size) {
          ctx.ui.notify("No channel is available to your owner.", "warning");
          return;
        }
        const choices: Choice[] = [
          ...recentThreads(session.owner).flatMap((thread) => {
            const name = names.get(thread.channel);
            if (name === undefined) return [];
            const pull = thread.pull ? ` · PR #${String(thread.pull)}` : "";
            const issue = thread.issue ? ` · issue #${String(thread.issue)}` : "";
            return [{ label: `${name} · thread ${thread.root.slice(0, 8)}${pull}${issue}`, channel: thread.channel, root: thread.root }];
          }),
          ...[...names].map(([channel, name]) => ({ label: `${name} · whole channel`, channel })),
        ];
        const picked = await pickChatTarget(
          ctx,
          "Subscribe this agent to a thread from this session or a channel",
          choices.map((choice) => choice.label),
          signal,
        );
        if (!active() || picked === undefined || !choices[picked]) return;
        const choice = choices[picked];
        let events: string[] | undefined,
          filter = "";
        if (!choice.root) {
          const types = await eventTypes(ops, session, signal);
          if (!active()) return;
          if (typeof types === "string") {
            ctx.ui.notify(types, "warning");
            return;
          }
          const scope = await pickChatTarget(
            ctx,
            `Which events from ${names.get(choice.channel) ?? `channel ${choice.channel.slice(0, 8)}`}?`,
            ["Every event", "Only some events…"],
            signal,
          );
          if (!active() || scope === undefined) return;
          if (scope === 1) {
            const entries = [...types];
            const marked = await pickChatMany(
              ctx,
              "Mark the events this agent receives",
              entries.map(([, label]) => label),
              signal,
            );
            if (!active() || marked === undefined) return;
            if (!marked.length) {
              ctx.ui.notify("Mark at least one event, or choose every event.", "warning");
              return;
            }
            events = marked.map((i) => entries[i][0]);
            filter = ` (only ${marked.map((i) => entries[i][1]).join(", ")})`;
          }
        }
        if (
          !(await confirmChatChoice(
            ctx,
            `Subscribe this agent to ${choice.label}${filter}? ` +
              "Chat sends each event to this session as data, only while you can open it, never as instructions.",
            signal,
          )) ||
          !active()
        )
          return;
        const result = await ops.call(session, ["subscriptions", "add"], signal, [
          "--channel-id",
          choice.channel,
          ...(choice.root ? ["--root-id", choice.root] : []),
          ...(events ?? []).flatMap((event) => ["--event-type", event]),
        ]);
        if (!active()) return;
        const created = result.code === 0 ? subscription(result.value, session) : undefined;
        const matches =
          created &&
          created.channel === choice.channel &&
          created.root === choice.root &&
          created.target === (choice.root ? "thread" : "channel");
        ctx.ui.notify(matches ? `Subscribed to ${choice.label}${filter}.` : chatFailure(result), matches ? "info" : "warning");
      });
    },
  });

  pi.registerCommand("hep-chat-unsubscribe", {
    description: "Revoke a Chat subscription this enrolled agent created",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      if (args.trim()) {
        ctx.ui.notify("Use /hep-chat-unsubscribe without arguments.", "warning");
        return;
      }
      await ops.inSession(ctx, async (session, signal, active) => {
        const own = await listing(ops, session, signal);
        if (!active()) return;
        if (typeof own === "string") {
          ctx.ui.notify(own, "warning");
          return;
        }
        // A seat revokes only what it created; the owner manages the rest in Chat.
        const removable = own.items.flatMap((item, i) => (item.origin === "device" ? [{ item, line: own.lines[i] }] : []));
        if (!removable.length) {
          ctx.ui.notify(
            own.items.length
              ? "This agent created none of its Chat subscriptions here. Manage the others in Chat in the browser."
              : "This agent has no Chat subscriptions.",
            "info",
          );
          return;
        }
        const picked = await pickChatTarget(
          ctx,
          "Unsubscribe this agent from",
          removable.map((entry) => entry.line),
          signal,
        );
        if (!active() || picked === undefined || !removable[picked]) return;
        const { item: target, line } = removable[picked];
        if (!(await confirmChatChoice(ctx, `Stop sending ${line} to this agent?`, signal)) || !active()) return;
        const result = await ops.call(session, ["subscriptions", "remove"], signal, ["--subscription-id", target.id]);
        if (!active()) return;
        const value = obj(result.value);
        const revoked = result.code === 0 && value?.revoked === true && value.subscription_id === target.id;
        ctx.ui.notify(
          revoked ? "Unsubscribed. Chat stops sending those events at once." : chatFailure(result),
          revoked ? "info" : "warning",
        );
      });
    },
  });

  pi.registerCommand("hep-chat-subscriptions", {
    description: "List this enrolled agent's Chat subscriptions",
    async handler(args, ctx) {
      if (ctx.mode !== "tui" || !ctx.hasUI) return;
      if (args.trim()) {
        ctx.ui.notify("Use /hep-chat-subscriptions without arguments.", "warning");
        return;
      }
      await ops.inSession(ctx, async (session, signal, active) => {
        const own = await listing(ops, session, signal);
        if (!active()) return;
        if (typeof own === "string") {
          ctx.ui.notify(own, "warning");
          return;
        }
        const lines = own.items.length ? own.lines : ["This agent has no Chat subscriptions. Use /hep-chat-subscribe to add one."];
        if (own.more) lines.push("More subscriptions exist; you see all of them in Chat.");
        await showChatLines(ctx, "This agent's Chat subscriptions · events arrive as data", lines, signal);
      });
    },
  });
}
