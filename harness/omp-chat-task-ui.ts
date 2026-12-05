import type { ExtensionContext } from "@oh-my-pi/pi-coding-agent";
import type { Editor, KeyId } from "@oh-my-pi/pi-tui";

export interface TaskWidgets {
  editor(): Pick<Editor, "focused" | "onSubmit" | "handleInput" | "invalidate" | "render" | "setMaxHeight">;
  matchesKey(data: string, key: KeyId): boolean;
  wrapTextWithAnsi(text: string, width: number): string[];
}

export async function loadTaskWidgets(): Promise<TaskWidgets> {
  // omp resolves this SDK from the host; Node's fixture runner has no host UI.
  const { Editor, getEditorTheme, matchesKey, wrapTextWithAnsi } = await import("@oh-my-pi/pi-tui");
  return { editor: () => new Editor(getEditorTheme()), matchesKey, wrapTextWithAnsi };
}

type Dialog = { title: string; details: string; action: string; preview?: string };
export function taskPreview(text: string): string {
  return JSON.stringify(text).replace(/[\p{Cf}\p{Zl}\p{Zp}]/gu, c =>
    c.split("").map(unit => `\\u${unit.charCodeAt(0).toString(16).padStart(4, "0")}`).join(""));
}

// omp 19.1.1 InteractiveMode binds custom to showHookCustom, which owns a
// host TUI component. editor/confirm instead use showCollabAware* and forward
// requests to writable guests. No task text may enter those APIs or the prompt.
export async function privateTaskConfirm(ctx: ExtensionContext, widgets: TaskWidgets, dialog: Dialog, signal?: AbortSignal): Promise<boolean> {
  return await ctx.ui.custom<boolean>((tui, theme, _keys, done) => {
    let page = 0, last = 0, painted = false;
    return {
      invalidate() { painted = false; },
      render(width) {
        const { wrapTextWithAnsi: wrap } = widgets;
        const heading = wrap(theme.bold(dialog.title), width);
        const details = wrap(dialog.details, width);
        const lines = dialog.preview === undefined ? details : [...details, "", ...wrap(dialog.preview, width)];
        const pageSize = Math.max(1, tui.terminal.rows - heading.length - 4);
        last = Math.max(0, Math.ceil(lines.length / pageSize) - 1);
        page = Math.min(page, last);
        painted = true;
        const help = page === last ? `${dialog.action} (Ctrl+Y) · Cancel (Esc)` : "Next page (↓) · Cancel (Esc)";
        const footer = last ? `${page + 1}/${last + 1} · ${help}` : help;
        return [...heading, ...lines.slice(page * pageSize, (page + 1) * pageSize), "", ...wrap(footer, width)];
      },
      handleInput(data) {
        const { matchesKey: key } = widgets;
        if (key(data, "escape")) done(false);
        else if (key(data, "ctrl+y") && painted && page === last) done(true);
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
  }, { overlay: true, overlayOptions: { fullscreen: true }, signal }) === true;
}

export async function privateTaskResult(ctx: ExtensionContext, widgets: TaskWidgets, signal: AbortSignal): Promise<string | undefined> {
  return ctx.ui.custom<string | undefined>((tui, theme, _keys, done) => {
    const editor = widgets.editor();
    editor.onSubmit = done;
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
        else editor.handleInput(data);
      },
    };
  }, { overlay: true, overlayOptions: { fullscreen: true }, signal });
}
