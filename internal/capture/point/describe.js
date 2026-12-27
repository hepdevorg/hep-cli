// What the page shows at a point: the control, picture or text a person
// would name, never a field's value. Shared by a capture's parts and a
// mockup's helper, so both say the same thing about the same page.
const controls =
  "a[href], button, input:not([type=hidden]), select, textarea, summary, label, [role=button], [role=link], " +
  "[role=tab], [role=menuitem], [role=option], [role=checkbox], [role=radio], [role=switch], [role=slider], " +
  "[role=combobox], [role=textbox]";
const roles = {
  a: "link", button: "button", summary: "button", select: "field", textarea: "field", label: "label", img: "image",
  picture: "image", video: "video", canvas: "drawing", iframe: "frame", svg: "icon", h1: "heading", h2: "heading",
  h3: "heading", h4: "heading", h5: "heading", h6: "heading", td: "table cell", th: "table cell", li: "list item",
  nav: "navigation", header: "header", footer: "footer",
  // Roles an element declares.
  link: "link", tab: "tab", menuitem: "menu item", option: "option", checkbox: "checkbox", radio: "radio button",
  switch: "switch", slider: "slider", combobox: "field", textbox: "field", searchbox: "field", heading: "heading",
  navigation: "navigation", dialog: "dialog",
};
const inputs = {
  checkbox: "checkbox", radio: "radio button", range: "slider", button: "button", submit: "button", reset: "button",
  image: "button",
};

function short(text) {
  return Array.from((text ?? "").replace(/[\s\p{C}]+/gu, " ").trim()).slice(0, 80).join("").trim();
}

function roleOf(el) {
  const declared = roles[el.getAttribute("role")];
  if (declared) return declared;
  const tag = el.localName;
  if (tag === "input") return inputs[el.type] ?? "field";
  if (roles[tag]) return roles[tag];
  return Array.from(el.childNodes).some((node) => node.nodeType === 3 && node.data.trim()) ? "text" : "area";
}

function nameOf(el, role) {
  const by = (el.getAttribute("aria-labelledby") ?? "").split(/\s+/).filter(Boolean);
  const given = el.getAttribute("aria-label") || by.map((id) => document.getElementById(id)?.innerText).join(" ");
  if (short(given)) return short(given);
  if (role === "field" || role === "checkbox" || role === "radio button" || role === "slider")
    return short(el.labels?.[0]?.innerText) || short(el.getAttribute("placeholder")) || short(el.title);
  if (role === "icon") return short(el.querySelector("title")?.textContent);
  if (role === "area" || role === "navigation" || role === "header" || role === "footer" || role === "dialog")
    return short(el.querySelector("h1, h2, h3, h4, legend, [role=heading]")?.innerText);
  return short(el.getAttribute("alt")) || (el.type === "submit" && short(el.value)) || short(el.innerText) ||
    short(el.title);
}

// How the code names the element: its id, its test id, or its classes, under
// the nearest parent that has one of those.
function markOf(el) {
  const own = (node) => {
    if (node.id && !/\d{3}|[:\s]/.test(node.id)) return node.localName + "#" + node.id;
    const test = node.getAttribute("data-testid");
    if (test) return node.localName + '[data-testid="' + test + '"]';
    const classes = Array.from(node.classList).slice(0, 2);
    return classes.length ? node.localName + "." + classes.join(".") : "";
  };
  const named = own(el);
  if (named) return short(named);
  for (let up = el.parentElement; up && up !== document.body; up = up.parentElement) {
    const parent = own(up);
    if (parent) return short(parent + " " + el.localName);
  }
  return el.localName;
}

function partAt(x, y) {
  let el = document.elementFromPoint(x, y);
  while (el?.shadowRoot) {
    const inner = el.shadowRoot.elementFromPoint(x, y);
    if (!inner || inner === el) break;
    el = inner;
  }
  if (!el || el === document.documentElement || el === document.body) return null;
  return el.closest(controls) ?? el.closest("svg") ?? el;
}

// The page's own background says nothing about where on it a person points.
function isBackground(el) {
  const box = el.getBoundingClientRect();
  return roleOf(el) === "area" && box.width * box.height > (innerWidth * innerHeight) / 2;
}

function describe(el) {
  const role = roleOf(el);
  return { role, name: nameOf(el, role), mark: markOf(el) };
}
