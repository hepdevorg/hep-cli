// Lets a person point at this mockup in hepos Approvals. hep adds it when it
// captures the mockup. It does nothing until the page that frames the mockup
// asks, says only where the person clicked and what is there, shows a note
// the agent replied to on the part it is about, and keeps nothing.
if (window.parent === window) return;

const color = "oklch(0.55 0.15 148)";
// Elements pointed at since this load, by the key their note goes by.
const found = new Map();
const load = Math.random().toString(36).slice(2);
let on = false;
// Whether a click with Shift held points while the mockup is tried.
let shift = false;
let open = "";
let pins = [];
let hovered = null;
let frame = 0;

const layer = document.createElement("div");
layer.setAttribute("aria-hidden", "true");
layer.popover = "manual";
layer.style.cssText =
  "all: initial; position: fixed; inset: 0; width: 100%; height: 100%; margin: 0; padding: 0; border: 0; " +
  "background: none; overflow: hidden; pointer-events: none; z-index: 2147483647;";
const root = layer.attachShadow({ mode: "closed" });
root.innerHTML =
  "<style>i, button { position: absolute; box-sizing: border-box; } " +
  "i { border: 2px solid " + color + "; border-radius: 4px; box-shadow: 0 0 0 1px white; } " +
  "button { width: 28px; height: 28px; margin: -14px 0 0 -14px; padding: 0; border: 2px solid " + color + "; " +
  "border-radius: 14px 14px 14px 3px; background: white; color: oklch(0.4 0.13 148); " +
  "font: 600 14px/1 system-ui, sans-serif; box-shadow: 0 1px 4px oklch(0 0 0 / 0.35); cursor: pointer; " +
  "pointer-events: auto; } button[data-sent] { background: " + color + "; border-color: white; color: white; } " +
  "button[data-reply=question] { background: oklch(0.52 0.12 65); }" +
  "</style><i hidden></i><div></div>";
const outline = root.querySelector("i");
const marks = root.querySelector("div");
const cursor = document.createElement("style");
cursor.textContent = "* { cursor: crosshair !important; }";

const target = (x, y) => {
  const el = partAt(x, y);
  return el && !isBackground(el) ? el : null;
};
const points = (event) => on || (shift && event.shiftKey === true);
const send = (message) => window.parent.postMessage({ hep: "point", v: 1, ...message }, "*");

// The top layer: above a dialog the mockup opened since.
function raise() {
  if (!layer.isConnected) document.documentElement.append(layer);
  if (layer.matches(":popover-open")) layer.hidePopover();
  layer.showPopover();
}

function place() {
  const el = found.get(open)?.el ?? hovered;
  const box = el?.isConnected ? el.getBoundingClientRect() : null;
  outline.hidden = !box;
  if (box) {
    outline.style.left = box.left - 4 + "px";
    outline.style.top = box.top - 4 + "px";
    outline.style.width = box.width + 8 + "px";
    outline.style.height = box.height + 8 + "px";
  }
  pins.forEach((pin, i) => {
    const node = marks.children[i];
    const at = found.get(pin.key);
    const near = at?.el.getBoundingClientRect();
    node.hidden = Boolean(at) && !at.el.checkVisibility();
    const x = near ? near.left + at.dx : pin.x - scrollX;
    const y = near ? near.top + at.dy : pin.y - scrollY;
    node.style.left = Math.max(14, Math.min(x, innerWidth - 14)) + "px";
    node.style.top = Math.max(14, y) + "px";
  });
}

// The part of this version a replied note is about: the only one of its kind
// with its text, or the only one of its kind.
function locate({ role, name, mark }) {
  const kind = Array.from(document.body.querySelectorAll("*")).filter((el) => markOf(el) === mark && roleOf(el) === role);
  const same = kind.filter((el) => nameOf(el, role) === name);
  return same.length === 1 ? same[0] : kind.length === 1 ? kind[0] : null;
}

// Scrolls a pin into view and says it was pressed.
function show(pin) {
  const el = found.get(pin.key)?.el;
  if (el) el.scrollIntoView({ block: "center", behavior: "instant" });
  else scrollTo({ top: pin.y - innerHeight / 2, behavior: "instant" });
  place();
  marks.children[pins.indexOf(pin)].click();
}

function follow() {
  place();
  frame = on || pins.length || hovered || open ? requestAnimationFrame(follow) : 0;
}

function hover(el) {
  if (el === hovered) return;
  hovered = el;
  if (el) raise();
  if (!frame) follow();
}

function point(el, x, y) {
  const box = el?.getBoundingClientRect();
  const key = load + "-" + (found.size + 1);
  if (el) found.set(key, { el, dx: x - box.left, dy: y - box.top });
  send({
    pointed: {
      key, x: Math.round(x + scrollX), y: Math.round(y + scrollY), width: innerWidth, left: x, top: y,
      part: el && {
        x: Math.round(box.left + scrollX), y: Math.round(box.top + scrollY), width: Math.round(box.width),
        height: Math.round(box.height), ...describe(el),
      },
    },
  });
}

window.addEventListener("message", ({ source, data }) => {
  if (source !== window.parent || data?.hep !== "point") return;
  on = data.on === true;
  shift = data.shift === true;
  open = String(data.open ?? "");
  pins = Array.isArray(data.pins) ? data.pins : [];
  for (const pin of pins) {
    const known = found.get(pin.key);
    if (!pin.part || known?.el.isConnected) continue;
    const el = locate(pin.part);
    if (el) found.set(pin.key, { el, dx: el.getBoundingClientRect().width - 12, dy: 4 });
  }
  marks.replaceChildren(...pins.map((pin) => {
    const node = document.createElement("button");
    node.type = "button";
    node.tabIndex = -1;
    node.textContent = pin.reply === "question" ? "?" : pin.reply ? "✓" : String(pin.number);
    if (pin.reply) node.dataset.reply = pin.reply;
    node.toggleAttribute("data-sent", pin.sent === true);
    node.addEventListener("click", () => {
      const box = node.getBoundingClientRect();
      send({ pin: pin.key, left: box.left + 14, top: box.top + 14 });
    });
    return node;
  }));
  if (on) document.documentElement.append(cursor);
  else {
    cursor.remove();
    hovered = null;
  }
  if (on || pins.length || open) raise();
  if (!frame) follow();
  const shown = pins.find((pin) => pin.key === data.show);
  if (shown) show(shown);
  send({ ready: true });
});

// What points, the mockup does not get; scrolling still works.
for (const type of ["pointerdown", "pointerup", "mousedown", "mouseup", "touchstart", "touchend", "click", "dblclick",
  "auxclick", "submit"]) {
  window.addEventListener(type, (event) => {
    if (!points(event) || event.composedPath().includes(layer)) return;
    event.stopImmediatePropagation();
    if (event.cancelable && !type.startsWith("touch")) event.preventDefault();
    if (type === "click" && event.detail) point(target(event.clientX, event.clientY), event.clientX, event.clientY);
  }, { capture: true, passive: type.startsWith("touch") });
}
window.addEventListener("pointermove", (event) => {
  if (event.pointerType !== "touch") hover(points(event) ? target(event.clientX, event.clientY) : null);
}, true);
document.addEventListener("pointerleave", () => hover(null));
// By keyboard: Tab goes through the mockup's controls, Enter points at one.
window.addEventListener("focusin", (event) => {
  if (on && event.target instanceof Element && event.target !== layer) hover(event.target);
}, true);
for (const type of ["keydown", "keyup"]) {
  window.addEventListener(type, (event) => {
    const el = document.activeElement;
    if (!on || !el || el === document.body || (event.key !== "Enter" && event.key !== " ")) return;
    event.stopImmediatePropagation();
    event.preventDefault();
    if (type === "keyup" || event.repeat) return;
    const box = el.getBoundingClientRect();
    point(el, box.left + box.width / 2, box.top + box.height / 2);
  }, true);
}
send({ ready: true });
