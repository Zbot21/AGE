// Helpers to build elements. Text from a run only ever becomes text nodes and
// attributes set from here, never markup.

export const NOTABLE = 50; // salience of what [ and ] stop at

const SVG = "http://www.w3.org/2000/svg";

function fill(el, props, children) {
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "style") for (const [p, s] of Object.entries(v)) el.style.setProperty(p, s);
    else if (k === "value" || k === "checked" || k === "disabled" || k === "hidden") el[k] = v;
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat(3)) if (c !== null && c !== undefined && c !== false) el.append(c);
  return el;
}

export const h = (tag, props, ...children) => fill(document.createElement(tag), props, children);
export const svg = (tag, props, ...children) => fill(document.createElementNS(SVG, tag), props, children);
export const byId = (id) => document.getElementById(id);

export function tabs(choices, chosen, choose) {
  return h("div", { class: "tabs", role: "tablist" }, choices.map(([id, label, title]) =>
    h("button", { role: "tab", "aria-selected": String(id === chosen), title, onclick: () => choose(id) }, label)));
}

// dots marks a color with what it stands for.
export const legend = (items) => h("div", { class: "legend" }, items.map(([label, color]) =>
  h("span", {}, h("i", { class: "dot", style: { background: color } }), label)));

const tipBox = byId("tip");
export function tip(ev, text) {
  tipBox.hidden = !text;
  if (!text) return;
  tipBox.textContent = text;
  const r = tipBox.getBoundingClientRect();
  tipBox.style.left = Math.max(4, Math.min(ev.clientX + 12, innerWidth - r.width - 4)) + "px";
  tipBox.style.top = Math.max(4, ev.clientY + 14 + r.height > innerHeight ? ev.clientY - r.height - 10 : ev.clientY + 14) + "px";
}

// text writes a value of the run on one line.
export function text(v, most = 400) {
  const s = typeof v === "string" ? v : JSON.stringify(v) ?? "";
  return s.length > most ? s.slice(0, most) + "…" : s;
}

export function call(verb, args, most = 400) {
  return `${verb}(${text(Object.entries(args || {}).map(([k, v]) => `${k}: ${text(v, most)}`).join(", "), most)})`;
}

// Colors tell kinds apart, in this fixed order. What comes after the eighth shares one.
const HUES = ["#338ced", "#e76624", "#00a888", "#d28e05", "#e24d8b", "#0aac23", "#9887ef", "#eb6263"];
export const OTHER = "#7a7a7a";

// palette gives each name a color, and keeps it.
export function palette() {
  const names = new Map();
  const color = (name) => {
    if (!names.has(name)) names.set(name, HUES[names.size] || OTHER);
    return names.get(name);
  };
  const items = (among) => {
    const own = among.filter((n) => color(n) !== OTHER).map((n) => [n || "(none)", color(n)]);
    return own.length < among.length ? [...own, ["Other", OTHER]] : own;
  };
  return { color, items };
}

export const kinds = palette(); // of entities
export const phases = palette(); // kinds of step

export function debounce(ms, f) {
  let timer;
  return (...a) => {
    clearTimeout(timer);
    timer = setTimeout(() => f(...a), ms);
  };
}

// sized fits a canvas to its place on the screen, and returns what to draw with.
export function sized(canvas) {
  const w = canvas.clientWidth, h = canvas.clientHeight, dpr = devicePixelRatio || 1;
  const pw = Math.round(w * dpr), ph = Math.round(h * dpr);
  if (canvas.width !== pw || canvas.height !== ph) Object.assign(canvas, { width: pw, height: ph });
  const c = canvas.getContext("2d");
  c.setTransform(dpr, 0, 0, dpr, 0, 0);
  c.clearRect(0, 0, w, h);
  c.font = "11px system-ui, sans-serif";
  return { c, w, h };
}
