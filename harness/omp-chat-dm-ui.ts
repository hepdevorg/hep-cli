import type { ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import type { DMMessage } from "./omp-chat-dm.ts";

// Load Bun-only omp UI modules inside the TUI factory; Node can load the
// extension and test its transport without booting omp's terminal runtime.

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
  return await ctx.ui.custom<boolean>(
    async (_tui, theme, _keys, done) => {
      const { matchesKey, truncateToWidth } = await import("@oh-my-pi/pi-tui");
      return {
        render(width) {
          return [
            theme.fg("accent", truncateToWidth(title, width)),
            theme.fg("muted", truncateToWidth("Ctrl+Q Confirm · Esc Cancel", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "ctrl+q")) done(true);
          else if (matchesKey(data, "escape") || matchesKey(data, "ctrl+c")) done(false);
        },
        invalidate() {
          /* render caches nothing. */
        },
      };
    },
    { signal },
  );
}

export async function showDMPage(
  ctx: ExtensionCommandContext,
  messages: readonly DMMessage[],
  hasOlder: boolean,
  signal: AbortSignal,
): Promise<void> {
  const lines = dmDisplayLines(messages);
  await ctx.ui.custom<undefined>(
    async (tui, theme, _keys, done) => {
      const { matchesKey, truncateToWidth, wrapTextWithAnsi } = await import("@oh-my-pi/pi-tui");
      let offset = 0,
        widthUsed = 0,
        wrapped: string[] = [],
        max = 0;
      return {
        render(width) {
          if (widthUsed !== width) {
            widthUsed = width;
            wrapped = lines.flatMap((line) => wrapTextWithAnsi(line, Math.max(1, width)));
          }
          const rows = Math.max(1, Math.min(14, tui.terminal.rows - 10));
          max = Math.max(0, wrapped.length - rows);
          offset = Math.max(0, Math.min(offset, max));
          const keys = hasOlder ? "↑/↓ Scroll · Esc Close · /read-hep-chat older for the next page" : "↑/↓ Scroll · Esc Close";
          return [
            theme.fg("accent", truncateToWidth("Private Chat DM · Newest first", width)),
            ...wrapped.slice(offset, offset + rows),
            theme.fg("muted", truncateToWidth(keys, width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "escape") || matchesKey(data, "enter") || matchesKey(data, "ctrl+c")) done(undefined);
          else if (matchesKey(data, "up") || matchesKey(data, "down")) {
            offset = Math.max(0, Math.min(max, offset + (matchesKey(data, "up") ? -1 : 1)));
            tui.requestRender();
          }
        },
        invalidate() {
          widthUsed = 0;
        },
      };
    },
    { signal },
  );
}

// Pick one entry with the host terminal's keys. Labels are rendered
// literally; remote names never carry terminal controls.
export function pickChatTarget(
  ctx: ExtensionCommandContext,
  title: string,
  labels: readonly string[],
  signal: AbortSignal,
): Promise<number | undefined> {
  const lines = labels.map((label) => label.replace(/[\p{Cc}\p{Cf}\p{Cs}\p{Zl}\p{Zp}]/gu, "?"));
  return ctx.ui.custom<number | undefined>(
    async (tui, theme, _keys, done) => {
      const { matchesKey, truncateToWidth } = await import("@oh-my-pi/pi-tui");
      let selected = 0;
      return {
        render(width) {
          return [
            theme.fg("accent", truncateToWidth(title, width)),
            ...lines.map((line, i) => truncateToWidth(`${i === selected ? "›" : " "} ${line}`, width)),
            theme.fg("muted", truncateToWidth("↑/↓ Move · Enter Choose · Esc Cancel", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "escape") || matchesKey(data, "ctrl+c")) done(undefined);
          else if (matchesKey(data, "enter")) done(selected);
          else if (matchesKey(data, "up") || matchesKey(data, "down")) {
            selected = (selected + (matchesKey(data, "up") ? lines.length - 1 : 1)) % lines.length;
            tui.requestRender();
          }
        },
        invalidate() {
          /* render caches nothing. */
        },
      };
    },
    { signal },
  );
}

const literal = (text: string) => text.replace(/[\p{Cc}\p{Cf}\p{Cs}\p{Zl}\p{Zp}]/gu, "?");

// Confirm one choice with the host terminal's keys. The title names only
// validated repository names and event labels, never remote free text.
export function confirmChatChoice(ctx: ExtensionCommandContext, title: string, signal: AbortSignal): Promise<boolean> {
  const line = literal(title);
  return ctx.ui.custom<boolean>(
    async (_tui, theme, _keys, done) => {
      const { matchesKey, wrapTextWithAnsi, truncateToWidth } = await import("@oh-my-pi/pi-tui");
      return {
        render(width) {
          return [
            ...wrapTextWithAnsi(line, Math.max(1, width)).map((row) => theme.fg("accent", row)),
            theme.fg("muted", truncateToWidth("Ctrl+Q Confirm · Esc Cancel", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "ctrl+q")) done(true);
          else if (matchesKey(data, "escape") || matchesKey(data, "ctrl+c")) done(false);
        },
        invalidate() {
          /* render caches nothing. */
        },
      };
    },
    { signal },
  );
}

// Pick any number of entries: Space toggles, Enter accepts the marked ones.
export function pickChatMany(
  ctx: ExtensionCommandContext,
  title: string,
  labels: readonly string[],
  signal: AbortSignal,
): Promise<number[] | undefined> {
  const lines = labels.map(literal);
  return ctx.ui.custom<number[] | undefined>(
    async (tui, theme, _keys, done) => {
      const { matchesKey, truncateToWidth } = await import("@oh-my-pi/pi-tui");
      const marked = new Set<number>();
      let selected = 0;
      return {
        render(width) {
          return [
            theme.fg("accent", truncateToWidth(title, width)),
            ...lines.map((line, i) => truncateToWidth(`${i === selected ? "›" : " "} [${marked.has(i) ? "x" : " "}] ${line}`, width)),
            theme.fg("muted", truncateToWidth("↑/↓ Move · Space Mark · Enter Accept · Esc Cancel", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "escape") || matchesKey(data, "ctrl+c")) done(undefined);
          else if (matchesKey(data, "enter")) done([...marked].sort((a, b) => a - b));
          else if (matchesKey(data, "space")) {
            if (!marked.delete(selected)) marked.add(selected);
            tui.requestRender();
          } else if (matchesKey(data, "up") || matchesKey(data, "down")) {
            selected = (selected + (matchesKey(data, "up") ? lines.length - 1 : 1)) % lines.length;
            tui.requestRender();
          }
        },
        invalidate() {
          /* render caches nothing. */
        },
      };
    },
    { signal },
  );
}

// A read-only listing; its lines name validated identifiers and labels only.
export async function showChatLines(
  ctx: ExtensionCommandContext,
  title: string,
  rows: readonly string[],
  signal: AbortSignal,
): Promise<void> {
  const lines = rows.map(literal);
  await ctx.ui.custom<undefined>(
    async (tui, theme, _keys, done) => {
      const { matchesKey, truncateToWidth, wrapTextWithAnsi } = await import("@oh-my-pi/pi-tui");
      let offset = 0,
        widthUsed = 0,
        wrapped: string[] = [],
        max = 0;
      return {
        render(width) {
          if (widthUsed !== width) {
            widthUsed = width;
            wrapped = lines.flatMap((line) => wrapTextWithAnsi(line, Math.max(1, width)));
          }
          const rows = Math.max(1, Math.min(14, tui.terminal.rows - 10));
          max = Math.max(0, wrapped.length - rows);
          offset = Math.max(0, Math.min(offset, max));
          return [
            theme.fg("accent", truncateToWidth(title, width)),
            ...wrapped.slice(offset, offset + rows),
            theme.fg("muted", truncateToWidth("↑/↓ Scroll · Esc Close", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "escape") || matchesKey(data, "enter") || matchesKey(data, "ctrl+c")) done(undefined);
          else if (matchesKey(data, "up") || matchesKey(data, "down")) {
            offset = Math.max(0, Math.min(max, offset + (matchesKey(data, "up") ? -1 : 1)));
            tui.requestRender();
          }
        },
        invalidate() {
          widthUsed = 0;
        },
      };
    },
    { signal },
  );
}

export function composeDM(
  ctx: ExtensionCommandContext,
  signal: AbortSignal,
  title = "Send a private Chat DM",
): Promise<string | undefined> {
  // Use the standalone editor: omp's shared editor dialog can delegate to
  // an external editor with a temp file. This editor has no such route, no
  // agent context, no autocomplete and no transcript/history integration.
  return ctx.ui.custom<string | undefined>(
    async (tui, theme, _keys, done) => {
      const { Editor, matchesKey, truncateToWidth } = await import("@oh-my-pi/pi-tui");
      const { getEditorTheme } = await import("@oh-my-pi/pi-tui/theme");
      const editor = new Editor(getEditorTheme());
      editor.disableSubmit = true;
      // Keep even marker-sized pastes visible in the buffer; typed strings
      // resembling paste markers are ordinary text, not references.
      editor.onLargePaste = (text) => {
        editor.insertText(text);
        return true;
      };
      editor.setMaxHeight(Math.max(2, Math.min(10, tui.terminal.rows - 10)));
      return {
        get focused() {
          return editor.focused;
        },
        set focused(value: boolean) {
          editor.focused = value;
        },
        render(width) {
          return [
            theme.fg("accent", truncateToWidth(title, width)),
            ...editor.render(width),
            theme.fg("muted", truncateToWidth("Ctrl+Q Send · Enter New line · Esc Cancel", width)),
          ];
        },
        handleInput(data) {
          if (matchesKey(data, "escape") || matchesKey(data, "ctrl+c")) done(undefined);
          else if (matchesKey(data, "ctrl+q")) done(editor.getText());
          else editor.handleInput(matchesKey(data, "enter") ? "\n" : data);
          tui.requestRender();
        },
        invalidate() {
          editor.invalidate();
        },
        pasteText(text: string) {
          editor.pasteText(text);
        },
        dispose() {
          editor.setText("");
        },
      };
    },
    { signal },
  );
}
