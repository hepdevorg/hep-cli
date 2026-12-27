// Asks the browser what is on top at every 8 pixels, so a part another one
// covers is left out: [x, y, width, height, role, name, mark] of each.
const { innerWidth: width, innerHeight: height } = window;
const seen = new Set();
const parts = [];
for (let y = 4; y < height && parts.length < 1000; y += 8) {
  for (let x = 4; x < width; x += 8) {
    const el = partAt(x, y);
    if (!el || seen.has(el)) continue;
    seen.add(el);
    if (isBackground(el)) continue;
    const box = el.getBoundingClientRect();
    const left = Math.max(0, Math.round(box.left));
    const top = Math.max(0, Math.round(box.top));
    const right = Math.min(width, Math.round(box.right));
    const bottom = Math.min(height, Math.round(box.bottom));
    if (right <= left || bottom <= top) continue;
    const { role, name, mark } = describe(el);
    parts.push([left, top, right - left, bottom - top, role, name, mark]);
  }
}
return JSON.stringify({ v: 1, parts });
