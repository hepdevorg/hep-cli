import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";
import type { ExtensionCommandContext } from "@oh-my-pi/pi-coding-agent";
import type { KeyEvent, TextEdit } from "@oh-my-pi/pi-tui";
import { composeDM, confirmChatChoice, pickChatMany, pickChatTarget, showDMPage } from "./omp-chat-dm-ui.ts";

// omp serves its UI library to extensions from inside its binary, and Node
// cannot run that library. These stand-ins keep only the parts Chat uses: the
// node jsx builds, a signal, and wrapping.
const modules: Record<string, string> = {
  "@oh-my-pi/pi-tui": `
    export const jsx = (kind, props) => ({ kind, props });
    export const signal = (value) => Object.assign(() => value, { set: (next) => { value = next; } });`,
  "@oh-my-pi/pi-tui/text/width": `
    export const truncate = (text, width) => text.length > width ? text.slice(0, width - 1) + "…" : text;
    export const wrap = (text, width) => text.match(new RegExp(".{1," + width + "}", "g")) ?? [""];`,
};

registerHooks({
  resolve: (specifier, context, next) =>
    Object.hasOwn(modules, specifier)
      ? { url: `data:text/javascript,${encodeURIComponent(modules[specifier])}`, shortCircuit: true }
      : next(specifier, context),
});

type Node = {
  kind: string;
  props: {
    paint: (width: number) => string[];
    text: () => string;
    onKey: (key: KeyEvent) => boolean;
    onEdit: (edit: TextEdit) => void;
    onUndo: () => void;
  };
};
type Factory = (ui: unknown, theme: unknown, keybindings: unknown, done: (result: unknown) => void) => Promise<Node>;

// Opens one screen in a terminal of the given height, as omp does.
async function open<T>(show: (ctx: ExtensionCommandContext, signal: AbortSignal) => Promise<T>, rows = 40) {
  const mounted = Promise.withResolvers<Node>();
  const widgets = new Map<string, unknown>();
  const ctx = {
    ui: {
      custom: (factory: Factory) => {
        const { promise, resolve, reject } = Promise.withResolvers<unknown>();
        factory(
          { size: () => ({ columns: 80, rows }) },
          { fg: (_color: string, text: string) => text },
          { widgetKeymap: () => ({ "editor.cursorLeft": ["left"], "editor.deleteWordBackward": ["ctrl+w"], "select.up": ["up"] }) },
          resolve,
        ).then(mounted.resolve, reject);
        return promise;
      },
      setWidget: (key: string, content: unknown) => {
        if (content === undefined) widgets.delete(key);
        else widgets.set(key, content);
      },
    },
  } as unknown as ExtensionCommandContext;
  const result = show(ctx, new AbortController().signal);
  // A screen that cannot be built fails the test here instead of hanging it.
  const { kind, props } = await Promise.race([mounted.promise, result.then(() => assert.fail("the screen never opened"))]);
  /** Presses keys; returns whether each was kept from omp and its editor. */
  const press = (...ids: string[]) =>
    ids.map((id) => props.onKey({ id, kind: "press", raw: "", ...(id.length === 1 ? { text: id } : {}) }));
  return { kind, props, result, press, widgets };
}

void test("a list keeps the selection on screen, wraps around and returns the chosen row", async () => {
  const labels = Array.from({ length: 9 }, (_, i) => `row ${String(i)}`);
  const f = await open((ctx, signal) => pickChatTarget(ctx, "Pick", labels, signal), 14); // Room for four rows.

  assert.deepEqual(f.props.paint(60).slice(0, 5), ["Pick", "› row 0", "  row 1", "  row 2", "  row 3"]);
  f.press("up");
  assert.deepEqual(f.props.paint(60).slice(1, 5), ["  row 5", "  row 6", "  row 7", "› row 8"]);
  // A key release (a terminal that reports them) is not a second press.
  assert.equal(f.props.onKey({ id: "up", kind: "release", raw: "" }), true);
  f.press("enter");
  assert.equal(await f.result, 8);
});

void test("marking several rows returns them in order; Esc and Ctrl+C choose nothing", async () => {
  const many = (ctx: ExtensionCommandContext, signal: AbortSignal) => pickChatMany(ctx, "Mark", ["a", "b\u001b[2J", "c"], signal);
  const f = await open(many);

  f.press("up", "space", "down", "space", "down", "space", "space");
  assert.deepEqual(f.props.paint(60).slice(1, 4), ["  [x] a", "› [ ] b?[2J", "  [x] c"]);
  f.press("enter");
  assert.deepEqual(await f.result, [0, 2]);

  for (const key of ["escape", "ctrl+c"]) {
    const cancelled = await open(many);
    cancelled.press("space", key);
    assert.equal(await cancelled.result, undefined);
  }
});

void test("only Ctrl+Q confirms, and omp's own shortcuts never see a key pressed on the screen", async () => {
  const confirm = (ctx: ExtensionCommandContext, signal: AbortSignal) => confirmChatChoice(ctx, "Subscribe to octo/app?", signal);
  const f = await open(confirm);

  assert.deepEqual(f.props.paint(12), ["Subscribe to", " octo/app?", "Ctrl+Q Confi", "rm · Esc Can", "cel"]);
  assert.deepEqual(f.press("y", "enter", "ctrl+g"), [true, true, true]);
  f.press("ctrl+q");
  assert.equal(await f.result, true);

  const refused = await open(confirm);
  refused.press("escape");
  assert.equal(await refused.result, false);
});

void test("a DM page scrolls within its text and follows a resize", async () => {
  const message = { id: "1", sender: "owner", created_at: "now", body: "one\ntwo\nthree\nfour" } as const;
  const f = await open((ctx, signal) => showDMPage(ctx, [message], false, signal), 13); // Room for three rows.

  assert.deepEqual(f.props.paint(60).slice(1, 4), ["Owner  now", "> one", "> two"]);
  f.press(...Array.from({ length: 9 }, () => "down"));
  assert.deepEqual(f.props.paint(60).slice(1, 4), ["> three", "> four", ""]);
  assert.ok(f.props.paint(5).every((row) => row.length <= 5));
  f.press("enter");
  await f.result;
});

void test("the composer sends exactly its draft, and leaves omp only the keys that edit it", async () => {
  const f = await open((ctx, signal) => composeDM(ctx, signal, "To the owner"));
  const type = (text: string, from: number, len: number, to = from) => {
    f.props.onEdit({ from, to, text, cursor: from + text.length, len });
  };

  assert.equal(f.kind, "editor");
  assert.equal(f.widgets.size, 2);
  // False hands the key to the editor. Ctrl+G would open omp's own prompt in an external editor.
  assert.deepEqual(f.press("a", "left", "shift+left", "ctrl+w", "alt+enter"), [false, false, false, false, false]);
  assert.deepEqual(f.press("ctrl+g", "ctrl+p", "alt+m", "tab", "ctrl+t"), [true, true, true, true, true]);

  type("hello", 0, 0);
  f.press("enter");
  type("world", 6, 6);
  type("stale", 0, 3); // Made against an older draft.
  assert.equal(f.props.text(), "hello\nworld");
  type("", 6, 11, 11);
  assert.equal(f.props.text(), "hello\n");
  f.props.onUndo();
  assert.equal(f.props.text(), "hello\nworld");

  f.press("ctrl+q");
  assert.equal(await f.result, "hello\nworld");
  assert.equal(f.widgets.size, 0);

  const cancelled = await open((ctx, signal) => composeDM(ctx, signal));
  cancelled.press("escape");
  assert.equal(await cancelled.result, undefined);
  assert.equal(cancelled.widgets.size, 0);
});
