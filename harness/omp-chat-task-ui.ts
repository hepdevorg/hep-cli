import type { ExtensionContext } from "@oh-my-pi/pi-coding-agent";
import type { Editor, KeyId } from "@oh-my-pi/pi-tui";

export interface TaskWidgets {
  editor(): Pick<Editor, "focused" | "disableSubmit" | "getExpandedText" | "handleInput" | "invalidate" | "render" | "setMaxHeight">;
  matchesKey(data: string, key: KeyId): boolean;
  visibleWidth(text: string): number;
  wrapTextWithAnsi(text: string, width: number): string[];
}

export async function loadTaskWidgets(): Promise<TaskWidgets> {
  // omp resolves this SDK from the host; Node's fixture runner has no host UI.
  const { Editor, getEditorTheme, matchesKey, visibleWidth, wrapTextWithAnsi } = await import("@oh-my-pi/pi-tui");
  return { editor: () => new Editor(getEditorTheme()), matchesKey, visibleWidth, wrapTextWithAnsi };
}

const privateOverlay = { fullscreen: true, width: "100%", maxHeight: "100%", anchor: "top-left", margin: 0, mouseTracking: false } as const;
const graphemes = new Intl.Segmenter(undefined, { granularity: "grapheme" });

type Dialog = { title: string; details: string; action: string; preview?: string };
export function taskPreview(text: string): string {
  return JSON.stringify(text).replace(/[\p{Cf}\p{Zl}\p{Zp}]/gu, c =>
    c.split("").map(unit => `\\u${unit.charCodeAt(0).toString(16).padStart(4, "0")}`).join(""));
}

function wrapPreview(text: string, width: number, measure: TaskWidgets["visibleWidth"]): string[] | undefined {
  // The stock wrapper drops spaces at line breaks. Preserve every grapheme and
  // mark the ends of each visual row so even boundary whitespace is visible.
  const lines: string[] = [];
  let start = 0, used = 0;
  for (const { segment, index } of graphemes.segment(text)) {
    const columns = measure(segment);
    if (columns > width - 2) return;
    if (used && used + columns > width - 2) {
      lines.push(`|${text.slice(start, index)}|`);
      start = index;
      used = 0;
    }
    used += columns;
  }
  lines.push(`|${text.slice(start)}|`);
  return lines;
}

// omp 19.1.1 InteractiveMode binds custom to showHookCustom, which owns a
// host TUI component. editor/confirm instead use showCollabAware* and forward
// requests to writable guests. No task text may enter those APIs or the prompt.
export async function privateTaskConfirm(ctx: ExtensionContext, widgets: TaskWidgets, dialog: Dialog, signal?: AbortSignal): Promise<boolean> {
  return await ctx.ui.custom<boolean>((tui, theme, _keys, done) => {
    let page = 0, last = 0, painted = false, columns = 0, rows = 0;
    return {
      invalidate() { painted = false; },
      render(width) {
        const { wrapTextWithAnsi: wrap } = widgets;
        const terminal = tui.terminal;
        if (columns !== terminal.columns || rows !== terminal.rows) page = 0;
        columns = terminal.columns;
        rows = terminal.rows;
        width = Math.min(width, columns);
        const heading = wrap(theme.bold(dialog.title), Math.max(1, width));
        const next = wrap("↑/↓ Pages · Esc Cancel", Math.max(1, width));
        const confirm = wrap(`${dialog.action} (Ctrl+Y) · Esc Cancel`, Math.max(1, width));
        const pageSize = rows - heading.length - Math.max(next.length, confirm.length) - 2;
        painted = false;
        const tooSmall = () => wrap("Resize terminal to review. Esc cancels.", Math.max(1, width)).slice(0, rows);
        if (width < 24 || pageSize < 1) return tooSmall();
        const details = wrap(dialog.details, width);
        const preview = dialog.preview === undefined ? [] : wrapPreview(dialog.preview, width, widgets.visibleWidth);
        if (!preview) return tooSmall();
        const lines = preview.length ? [...details, "", ...preview] : details;
        last = Math.max(0, Math.ceil(lines.length / pageSize) - 1);
        page = Math.min(page, last);
        const frame = [...heading, ...lines.slice(page * pageSize, (page + 1) * pageSize), "",
          ...(last ? [`Page ${page + 1}/${last + 1}`] : []), ...(page === last ? confirm : next)];
        if (frame.length > rows || frame.some(line => widgets.visibleWidth(line) > width)) return tooSmall();
        painted = true;
        return frame;
      },
      handleInput(data) {
        const { matchesKey: key } = widgets;
        if (key(data, "escape")) done(false);
        else if (key(data, "ctrl+y") && painted && page === last &&
          columns === tui.terminal.columns && rows === tui.terminal.rows) done(true);
        else {
          const next = key(data, "down") || key(data, "pageDown") ? Math.min(page + 1, last)
            : key(data, "up") || key(data, "pageUp") ? Math.max(0, page - 1) : page;
          if (next === page) return;
          page = next;
          painted = false;
          tui.requestRender();
        }
      },
    };
  }, { overlay: true, overlayOptions: privateOverlay, signal }) === true;
}

export async function privateTaskResult(ctx: ExtensionContext, widgets: TaskWidgets, signal: AbortSignal): Promise<string | undefined> {
  return ctx.ui.custom<string | undefined>((tui, theme, _keys, done) => {
    const editor = widgets.editor();
    // Editor.submit trims the expanded input. Preview the actual buffer
    // instead, preserving entered leading and trailing whitespace.
    editor.disableSubmit = true;
    return {
      get focused() { return editor.focused; },
      set focused(value: boolean) { editor.focused = value; },
      invalidate() { editor.invalidate(); },
      render(width) {
        const { wrapTextWithAnsi: wrap } = widgets;
        const heading = wrap(theme.bold("Write a private task result"), width);
        const help = wrap("No secrets, transcripts, or tool output. Enter to preview · Esc to cancel", width);
        editor.setMaxHeight(Math.max(1, tui.terminal.rows - heading.length - help.length - 4));
        return [...heading, ...editor.render(width), ...help];
      },
      handleInput(data) {
        if (widgets.matchesKey(data, "escape")) done(undefined);
        else if (widgets.matchesKey(data, "enter")) done(editor.getExpandedText());
        else editor.handleInput(data);
      },
    };
  }, { overlay: true, overlayOptions: privateOverlay, signal });
}
