import type { ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import type { JSX, KeyEvent, TextEdit } from "@oh-my-pi/pi-tui";
import type { DMMessage } from "./omp-chat-dm.ts";

type Screen = {
  /** Rows at the terminal's width, given how many of them the list or text may take. */
  render(width: number, rows: number): string[];
  key(id: string): void;
};
type Paint = {
  heading(text: string, width: number): string[];
  hint(text: string, width: number): string[];
  truncate(text: string, width: number): string;
  wrap(text: string, width: number): string[];
};

// Shows one screen with keyboard focus until it calls done. Load Bun-only omp
// UI modules inside the TUI factory; Node can load the extension and test its
// transport without booting omp's terminal runtime.
function showScreen<T>(
  ctx: ExtensionCommandContext,
  signal: AbortSignal,
  build: (paint: Paint, done: (result: T) => void) => Screen,
): Promise<T> {
  return ctx.ui.custom<T>(
    async (ui, theme, _keys, done) => {
      const [{ jsx, signal: state }, { truncate, wrap }] = await Promise.all([
        import("@oh-my-pi/pi-tui"),
        import("@oh-my-pi/pi-tui/text/width"),
      ]);
      const colored = (color: "accent" | "muted") => (text: string, width: number) =>
        wrap(text, Math.max(1, width)).map((row) => theme.fg(color, row));
      const screen = build({ heading: colored("accent"), hint: colored("muted"), truncate, wrap }, done);
      const pressed = state(0);
      return jsx("canvas", {
        paint: (width) => {
          pressed(); // Read here, a key press paints the screen again.
          return screen.render(width, Math.max(1, Math.min(14, ui.size().rows - 10)));
        },
        onKey: (key) => {
          if (key.kind !== "release") {
            screen.key(key.id);
            pressed.set(pressed() + 1);
          }
          return true; // omp's own shortcuts stay out of a private screen.
        },
      } satisfies JSX.IntrinsicElements["canvas"]);
    },
    { signal },
  );
}

const cancels = (id: string) => id === "escape" || id === "ctrl+c";

// No Markdown, links, or terminal control sequences from remote text. Keep
// the sender and timestamps separate from prefixed message lines.
export function dmDisplayLines(messages: readonly DMMessage[]): string[] {
  if (!messages.length) return ["No messages yet."];
  return messages.flatMap((message) => [
    `${message.sender === "owner" ? "Owner" : "Agent"}  ${message.created_at}`,
    ...message.body
      .split("\n")
      .map(
        (line) => "> " + line.replace(/[\p{Cc}\p{Cf}\p{Cs}\p{Zl}\p{Zp}]/gu, (char) => `\\u{${char.codePointAt(0)?.toString(16) ?? ""}}`),
      ),
    "",
  ]);
}

export type ChatConfirmation = "read" | "retry" | "discard" | "agent-retry" | "agent-discard" | "thread-retry" | "thread-discard";

export async function confirmDMAction(ctx: ExtensionCommandContext, action: ChatConfirmation, signal: AbortSignal): Promise<boolean> {
  const title = {
    read: "Read the private Chat DM on this terminal?",
    retry: "Retry the same unconfirmed Chat DM?",
    discard: "Forget the unconfirmed Chat DM retry?",
    "agent-retry": "Retry the same unconfirmed agent message?",
    "agent-discard": "Forget the unconfirmed agent message retry?",
    "thread-retry": "Retry opening the same unconfirmed Chat thread?",
    "thread-discard": "Forget the unconfirmed Chat thread retry?",
  }[action];
  // Unlike shared selectors, this custom surface only accepts the host
  // terminal's key event. Never put message text in a confirmation prompt.
  return await confirmChatChoice(ctx, title, signal);
}

// A scrolling read-only text; up and down move it one row.
function showText(ctx: ExtensionCommandContext, title: string, lines: readonly string[], hint: string, signal: AbortSignal): Promise<void> {
  return showScreen<undefined>(ctx, signal, (paint, done) => {
    let offset = 0,
      widthUsed = 0,
      wrapped: string[] = [],
      max = 0;
    return {
      render(width, rows) {
        if (widthUsed !== width) {
          widthUsed = width;
          wrapped = lines.flatMap((line) => paint.wrap(line, Math.max(1, width)));
        }
        max = Math.max(0, wrapped.length - rows);
        offset = Math.min(offset, max);
        return [...paint.heading(title, width), ...wrapped.slice(offset, offset + rows), ...paint.hint(hint, width)];
      },
      key(id) {
        if (cancels(id) || id === "enter") done(undefined);
        else if (id === "up") offset = Math.max(0, offset - 1);
        else if (id === "down") offset = Math.min(max, offset + 1);
      },
    };
  });
}

export function showDMPage(
  ctx: ExtensionCommandContext,
  messages: readonly DMMessage[],
  hasOlder: boolean,
  signal: AbortSignal,
): Promise<void> {
  const keys = hasOlder ? "↑/↓ Scroll · Esc Close · /read-hep-chat older for the next page" : "↑/↓ Scroll · Esc Close";
  return showText(ctx, "Private Chat DM · Newest first", dmDisplayLines(messages), keys, signal);
}

const literal = (text: string) => text.replace(/[\p{Cc}\p{Cf}\p{Cs}\p{Zl}\p{Zp}]/gu, "?");

// A list with the host terminal's keys. Labels are rendered literally; remote
// names never carry terminal controls. A list longer than the screen scrolls
// with the selection.
function pickRow<T>(
  ctx: ExtensionCommandContext,
  title: string,
  labels: readonly string[],
  hint: string,
  signal: AbortSignal,
  actions: { mark?: (row: number) => string; toggle?: (row: number) => void; accept: (row: number) => T },
): Promise<T | undefined> {
  const lines = labels.map(literal);
  return showScreen<T | undefined>(ctx, signal, (paint, done) => {
    let selected = 0;
    return {
      render(width, rows) {
        const first = Math.max(0, Math.min(selected - Math.floor(rows / 2), lines.length - rows));
        return [
          ...paint.heading(title, width),
          ...lines
            .slice(first, first + rows)
            .map((line, i) => paint.truncate(`${first + i === selected ? "›" : " "} ${actions.mark?.(first + i) ?? ""}${line}`, width)),
          ...paint.hint(hint, width),
        ];
      },
      key(id) {
        if (cancels(id)) done(undefined);
        else if (id === "enter") done(actions.accept(selected));
        else if (id === "space") actions.toggle?.(selected);
        else if (id === "up") selected = (selected + lines.length - 1) % lines.length;
        else if (id === "down") selected = (selected + 1) % lines.length;
      },
    };
  });
}

// Pick one entry.
export function pickChatTarget(
  ctx: ExtensionCommandContext,
  title: string,
  labels: readonly string[],
  signal: AbortSignal,
): Promise<number | undefined> {
  return pickRow(ctx, title, labels, "↑/↓ Move · Enter Choose · Esc Cancel", signal, { accept: (row) => row });
}

// Pick any number of entries: Space toggles, Enter accepts the marked ones.
export function pickChatMany(
  ctx: ExtensionCommandContext,
  title: string,
  labels: readonly string[],
  signal: AbortSignal,
): Promise<number[] | undefined> {
  const marked = new Set<number>();
  return pickRow(ctx, title, labels, "↑/↓ Move · Space Mark · Enter Accept · Esc Cancel", signal, {
    mark: (row) => `[${marked.has(row) ? "x" : " "}] `,
    toggle: (row) => {
      if (!marked.delete(row)) marked.add(row);
    },
    accept: () => [...marked].sort((a, b) => a - b),
  });
}

// Confirm one choice with the host terminal's keys. The title names only
// validated repository names and event labels, never remote free text.
export function confirmChatChoice(ctx: ExtensionCommandContext, title: string, signal: AbortSignal): Promise<boolean> {
  const line = literal(title);
  return showScreen<boolean>(ctx, signal, (paint, done) => ({
    render: (width) => [...paint.heading(line, width), ...paint.hint("Ctrl+Q Confirm · Esc Cancel", width)],
    key(id) {
      if (id === "ctrl+q") done(true);
      else if (cancels(id)) done(false);
    },
  }));
}

// A read-only listing; its lines name validated identifiers and labels only.
export function showChatLines(ctx: ExtensionCommandContext, title: string, rows: readonly string[], signal: AbortSignal): Promise<void> {
  return showText(ctx, title, rows.map(literal), "↑/↓ Scroll · Esc Close", signal);
}

type Draft = { readonly text: string; readonly cursor: number };

/** Applies one edit; one made against an older draft is dropped. */
export function editDraft(draft: Draft, edit: TextEdit): Draft {
  if (edit.len !== draft.text.length) return draft;
  return { text: draft.text.slice(0, edit.from) + edit.text + draft.text.slice(edit.to), cursor: edit.cursor };
}

/**
 * Whether a key edits the draft: typed text, a new line, or a key the person's
 * keymap gives an editor (with Shift it extends the selection).
 */
export function editsDraft(key: KeyEvent, editing: ReadonlySet<string>): boolean {
  if (key.text && !/(?:^|\+)(?:ctrl|alt|super)\+/.test(key.id)) return true;
  return key.id === "alt+enter" || key.id === "ctrl+enter" || editing.has(key.id) || editing.has(key.id.replace("shift+", ""));
}

const composerTitle = "hepos-chat-composer-title";
const composerKeys = "hepos-chat-composer-keys";

export async function composeDM(
  ctx: ExtensionCommandContext,
  signal: AbortSignal,
  title = "Send a private Chat DM",
): Promise<string | undefined> {
  // Use a bare editor node: omp's shared editor dialog can delegate to an
  // external editor with a temp file. This one has no such route, no agent
  // context, no autocomplete and no transcript/history integration. A custom
  // view gives the keyboard to its root node only, so the editor is the whole
  // view and its title and keys are widgets around it.
  try {
    return await ctx.ui.custom<string | undefined>(
      async (ui, theme, keybindings, done) => {
        const [{ jsx, signal: state }, { wrap }] = await Promise.all([import("@oh-my-pi/pi-tui"), import("@oh-my-pi/pi-tui/text/width")]);
        const rows = (text: string, color: "accent" | "muted") => () => ({
          render: (width: number) => wrap(text, Math.max(1, width)).map((row) => theme.fg(color, row)),
        });
        ctx.ui.setWidget(composerTitle, rows(title, "accent"));
        ctx.ui.setWidget(composerKeys, rows("Ctrl+Q Send · Enter New line · Esc Cancel", "muted"), { placement: "belowEditor" });
        const draft = state<Draft>({ text: "", cursor: 0 });
        const earlier: Draft[] = [];
        const edit = (change: TextEdit) => {
          const before = draft();
          const after = editDraft(before, change);
          if (after.text !== before.text) earlier.push(before);
          draft.set(after);
        };
        const editing = new Set(
          Object.entries(keybindings.widgetKeymap()).flatMap(([action, keys]) => (action.startsWith("editor.") ? keys : [])),
        );
        // omp asks this first, then lets the editor take the key, then runs its
        // own shortcuts. Those must not run here: Ctrl+G would open the agent's
        // prompt, not this draft, in an external editor.
        const onKey = (key: KeyEvent) => {
          if (key.kind === "release") return true;
          if (cancels(key.id)) done(undefined);
          else if (key.id === "ctrl+q") done(draft().text);
          else if (key.id === "enter") {
            const { text, cursor } = draft();
            edit({ from: cursor, to: cursor, text: "\n", cursor: cursor + 1, len: text.length });
          } else return !editsDraft(key, editing);
          return true;
        };
        return jsx("editor", {
          text: () => draft().text,
          cursor: () => draft().cursor,
          prompt: "› ",
          maxLines: () => Math.max(2, Math.min(10, ui.size().rows - 10)),
          onEdit: edit,
          onUndo: () => {
            const before = earlier.pop();
            if (before) draft.set(before);
          },
          onKey,
        } satisfies JSX.IntrinsicElements["editor"]);
      },
      { signal },
    );
  } finally {
    ctx.ui.setWidget(composerTitle, undefined);
    ctx.ui.setWidget(composerKeys, undefined);
  }
}
