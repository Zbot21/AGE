// Draws a world: where its entities say that they are, or, if they do not say, as a
// graph of its relations.

import { get } from "./api.js";
import { h, kinds, tip, text, debounce, sized } from "./dom.js";

const NODES = 150; // of a graph
const DOTS = 5000; // of a map

// place mirrors what the server takes for the place of an entity.
function place(e) {
  const p = e.props ?? {};
  for (const [a, b, cell] of [["x", "y", false], ["col", "row", true]]) if (Number.isFinite(p[a]) && Number.isFinite(p[b])) return { x: p[a], y: p[b], cell };
  return null;
}

export class Map2D {
  constructor(app, pane) {
    Object.assign(this, { app, pane, nodes: new Map(), edges: [], spots: new Map(), view: null, bounds: null, key: "", turn: 0 });
    this.canvas = h("canvas", { tabindex: 0, "aria-label": "Map. Drag to move, wheel to zoom, click to select. The table lists the same entities." });
    this.note = h("div", { class: "note" });
    this.names = h("div", { class: "end" });
    this.el = h("div", { class: "body" }, h("div", { class: "bar row" },
      h("button", { onclick: () => this.scale(1.4) }, "+"), h("button", { onclick: () => this.scale(1 / 1.4) }, "−"), h("button", { onclick: () => { this.view = null; this.paint(); this.region(); } }, "Fit"), this.names),
    h("div", { class: "plot" }, this.canvas, this.note));
    const c = this.canvas;
    let held = null;
    c.addEventListener("wheel", (ev) => { ev.preventDefault(); this.scale(ev.deltaY > 0 ? 0.85 : 1.18, ev.offsetX, ev.offsetY); }, { passive: false });
    c.addEventListener("pointerdown", (ev) => { c.setPointerCapture(ev.pointerId); held = { x: ev.offsetX, y: ev.offsetY, moved: false }; });
    c.addEventListener("pointermove", (ev) => {
      if (!held) return this.hover(ev);
      const dx = ev.offsetX - held.x, dy = ev.offsetY - held.y;
      if (!held.moved && Math.hypot(dx, dy) < 4) return;
      if (!this.view) return; // the map was resized meanwhile
      this.view.x += dx;
      this.view.y += dy;
      held = { x: ev.offsetX, y: ev.offsetY, moved: true };
      this.paint();
      this.region();
    });
    c.addEventListener("pointerup", (ev) => {
      const n = held && !held.moved && this.near(ev.offsetX, ev.offsetY);
      held = null;
      if (n) pane.select("entity", n.id);
    });
    c.addEventListener("pointerleave", () => tip(null, ""));
    this.sizes = new ResizeObserver(() => { this.view = null; this.paint(); });
    this.sizes.observe(c);
    this.region = debounce(150, () => this.loadRegion());
  }
  close() { this.sizes.disconnect(); }

  hasPlaces() {
    const f = this.pane.frame;
    if (f?.measured) this.bounds = f.bounds ?? null; // else those of the last frame that was asked for them
    return Boolean(this.bounds) || [...f?.entities ?? [], ...f?.lens_diff?.hidden ?? []].some(place);
  }

  draw(f, hints) {
    const layout = hints?.layout && hints.layout !== "auto" ? hints.layout : this.hasPlaces() || [...hints?.entities.values() ?? []].some((e) => e.x !== undefined) ? "coords_2d" : "graph";
    Object.assign(this, { f, hints, layout });
    if (this.layout !== this.was) this.view = null;
    this.was = this.layout;
    this.partial = false;
    this.set(f);
    if ((layout === "coords_2d" || layout === "grid") && this.hasPlaces() && this.more()) this.region();
  }
  more() { return this.f.next_cursor !== null || (this.f.lens_diff?.next_cursor ?? null) !== null; }

  // set takes the entities to draw from a frame, and with the fog shown also those that
  // the actor does not see.
  set({ entities: seen, relations, lens_diff: d }) {
    const veiled = new Map((d?.masked ?? []).map((m) => [m.id, Object.keys(m.omitted).length + Object.keys(m.changed).length]));
    const unseen = new Set((d?.hidden ?? []).map((e) => e.id)), entities = d ? [...seen, ...d.hidden] : seen;
    const { hints, layout } = this, hint = (id) => hints?.entities.get(id) ?? {};
    this.nodes = new Map();
    const add = (e, x, y, cell) => this.nodes.set(e.id, { id: e.id, e, x, y, cell, unseen: unseen.has(e.id), veiled: veiled.get(e.id) ?? 0, ...pick(hint(e.id)) });
    const pick = (t) => ({ label: t.label, badge: t.badge, color: t.color, status: t.status });
    if (layout === "circle_table") {
      const seated = entities.filter((e) => hint(e.id).seat !== undefined).sort((a, b) => hint(a.id).seat - hint(b.id).seat);
      seated.forEach((e, i) => { const a = i / seated.length * 2 * Math.PI - Math.PI / 2; add(e, Math.cos(a) * 160, Math.sin(a) * 160); });
    } else if (layout === "coords_2d" || layout === "grid") {
      let i = 0;
      for (const e of entities) {
        const t = hint(e.id), p = t.x !== undefined && t.y !== undefined ? { x: t.x, y: t.y, cell: layout === "grid" } : place(e);
        if (p) add(e, p.x, p.y, p.cell || layout === "grid");
        else if (layout === "grid" && hints.entities.has(e.id)) add(e, i % 20, Math.floor(i++ / 20), true);
      }
    } else {
      const known = pickGraph(entities, relations, this.app.S.entity);
      settle(known, relations, this.spots);
      for (const e of known) add(e, ...this.spots.get(e.id));
    }
    this.edges = relations.filter((r) => this.nodes.has(r.from_id) && this.nodes.has(r.to_id)).map((r) => ({ from: r.from_id, to: r.to_id, label: r.rel_type }));
    if (hints) {
      if (layout === "circle_table") this.edges = [];
      for (const e of hints.edges) if (this.nodes.has(e.from) && this.nodes.has(e.to)) this.edges.push({ ...e, hinted: true });
    }
    const total = this.f.entity_total + (this.f.lens_diff?.hidden_total ?? 0), n = this.nodes.size;
    const shown = [...this.nodes.values()].filter((e) => e.unseen).length;
    this.note.textContent = n === total ? `${n} entities` : `${n} of ${total} entities` + (layout === "graph" && total > n ? ". Pick a kind in the table, or select an entity, to see others" : this.partial ? ". Zoom in to see all of a region" : "") + (d ? `. ${shown} of them, ringed and pale, are not visible to ${this.app.S.lens.replace("actor:", "")}` : "");
    this.names.replaceChildren(this.pane.kindLegend([...new Set([...this.nodes.values()].map((d) => d.e.kind))].sort()));
    this.paint();
  }

  // loadRegion asks for what lies in the part of the map that can be seen.
  async loadRegion() {
    if (!this.f || !this.view || !this.el.isConnected || !["coords_2d", "grid"].includes(this.layout) || !this.hasPlaces() || !this.more()) return;
    const v = this.view, w = this.canvas.clientWidth, tall = this.canvas.clientHeight, turn = ++this.turn, f = this.f;
    const bbox = [-v.x / v.k, -v.y / v.k, (w - v.x) / v.k, (tall - v.y) / v.k].map((n, i) => (i < 2 ? Math.floor(n) - 1 : Math.ceil(n) + 1)).join(",");
    try {
      const got = await get("frame", { run: this.pane.run, step: f.step, ...this.app.lensParams(), bbox, entity_limit: DOTS });
      if (turn !== this.turn || f !== this.f) return;
      this.partial = got.next_cursor !== null || (got.lens_diff?.next_cursor ?? null) !== null;
      this.set(got);
    } catch (err) {
      this.note.textContent = err.message;
    }
  }

  fit(w, tall) {
    let [a, b, c, d] = [Infinity, Infinity, -Infinity, -Infinity];
    const grow = (x, y) => { a = Math.min(a, x); b = Math.min(b, y); c = Math.max(c, x); d = Math.max(d, y); };
    for (const n of this.nodes.values()) grow(n.x, n.y);
    if (this.bounds && ["coords_2d", "grid"].includes(this.layout)) { grow(this.bounds.min_x, this.bounds.min_y); grow(this.bounds.max_x, this.bounds.max_y); }
    if (a > c) return { x: w / 2, y: tall / 2, k: 1 };
    const edge = this.hints ? 130 : 70; // labels stand below their dots
    const k = Math.min(60, (w - edge) / Math.max(1, c - a), (tall - edge) / Math.max(1, d - b));
    return { k, x: w / 2 - (a + c) / 2 * k, y: tall / 2 - (b + d) / 2 * k };
  }
  scale(by, x = this.canvas.clientWidth / 2, y = this.canvas.clientHeight / 2) {
    const v = this.view;
    if (!v) return;
    this.view = { k: v.k * by, x: x - (x - v.x) * by, y: y - (y - v.y) * by };
    this.paint();
    this.region();
  }

  paint() {
    if (!this.el.isConnected || !this.f || !this.canvas.clientWidth) return;
    const { c, w, h: tall } = sized(this.canvas), ink = getComputedStyle(this.canvas), color = (name) => ink.getPropertyValue(name).trim();
    const text = color("--text"), dim = color("--dim"), veil = color("--veil"), line = color("--edge");
    this.view ??= this.fit(w, tall);
    const v = this.view, X = (n) => n.x * v.k + v.x, Y = (n) => n.y * v.k + v.y, size = this.size();
    c.textAlign = "center";
    for (const e of this.edges.slice(0, 4000)) {
      const a = this.nodes.get(e.from), b = this.nodes.get(e.to), x1 = X(a), y1 = Y(a), x2 = X(b), y2 = Y(b);
      c.strokeStyle = e.color ?? (e.hinted ? dim : line);
      c.fillStyle = c.strokeStyle;
      c.lineWidth = e.hinted ? 2 : 1;
      c.setLineDash(e.style === "dashed" ? [5, 4] : e.style === "dotted" ? [2, 3] : []);
      c.beginPath();
      c.moveTo(x1, y1);
      c.lineTo(x2, y2);
      c.stroke();
      if (e.hinted || this.layout === "graph") {
        const t = Math.atan2(y2 - y1, x2 - x1), x = x2 - Math.cos(t) * (size + 2), y = y2 - Math.sin(t) * (size + 2);
        c.beginPath();
        c.moveTo(x, y);
        for (const s of [0.4, -0.4]) c.lineTo(x - Math.cos(t + s) * 7, y - Math.sin(t + s) * 7);
        c.fill();
      }
      if (e.hinted && e.label) { c.fillStyle = text; c.fillText(e.label, (x1 + x2) / 2, (y1 + y2) / 2 - 4); }
    }
    c.setLineDash([]);
    c.lineWidth = 1;
    const named = this.nodes.size <= 60 || v.k > 34;
    for (const n of this.nodes.values()) {
      const x = X(n), y = Y(n);
      if (x < -30 || y < -30 || x > w + 30 || y > tall + 30) continue;
      c.fillStyle = n.color ?? kinds.color(n.e.kind);
      c.beginPath();
      if (n.cell) c.rect(x - size, y - size, size * 2 - 1, size * 2 - 1);
      else c.arc(x, y, size, 0, 7);
      c.globalAlpha = n.unseen ? 0.3 : 1;
      c.fill();
      c.globalAlpha = 1;
      if (n.unseen || n.veiled) { c.strokeStyle = veil; c.lineWidth = 1.5; c.setLineDash(n.unseen ? [3, 3] : []); c.stroke(); c.setLineDash([]); c.lineWidth = 1; }
      if (n.id === this.app.S.entity) { c.strokeStyle = text; c.lineWidth = 2; c.stroke(); c.lineWidth = 1; }
      if (named) {
        c.fillStyle = n.unseen ? veil : text;
        c.fillText((n.label ?? n.id) + (n.badge ? ` · ${n.badge}` : ""), x, y + size + 12);
        const more = [n.status, n.veiled ? `${n.veiled} veiled` : ""].filter(Boolean).join(" · ");
        if (more) { c.fillStyle = n.veiled ? veil : dim; c.fillText(more, x, y + size + 24); }
      }
    }
  }
  size() {
    if (this.layout === "circle_table") return 14;
    const cells = this.nodes.values().next().value?.cell;
    return cells ? Math.max(1.5, this.view.k / 2) : this.nodes.size > 1000 ? 3 : 6;
  }

  near(x, y) {
    const v = this.view, reach = Math.max(9, this.size());
    let best = null, d = reach;
    for (const n of this.nodes.values()) {
      const r = Math.hypot(n.x * v.k + v.x - x, n.y * v.k + v.y - y);
      if (r <= d) [best, d] = [n, r];
    }
    return best;
  }
  hover(ev) {
    if (!this.view) return;
    const n = this.near(ev.offsetX, ev.offsetY);
    tip(ev, n ? `${n.label ? n.label + " · " : ""}${n.id} (${n.e.kind})${n.unseen ? ", not visible to this actor" : n.veiled ? `, ${n.veiled} properties veiled` : ""}\n${text(Object.entries(n.e.props ?? {}).map(([k, val]) => `${k} ${text(val, 60)}`).join("\n"), 300)}` : "");
  }
}

// pickGraph chooses what to draw of a world too large for a graph: what lies around the
// entity chosen, or around the first one that has relations.
function pickGraph(entities, relations, chosen) {
  if (entities.length <= NODES) return entities;
  const byID = new Map(entities.map((e) => [e.id, e])), near = new Map();
  for (const r of relations) {
    if (!byID.has(r.from_id) || !byID.has(r.to_id)) continue;
    for (const [a, b] of [[r.from_id, r.to_id], [r.to_id, r.from_id]]) near.has(a) ? near.get(a).push(b) : near.set(a, [b]);
  }
  const out = new Set();
  for (const start of [...(byID.has(chosen) ? [chosen] : []), ...near.keys(), ...byID.keys()]) {
    for (const queue = [start]; queue.length && out.size < NODES;) {
      const id = queue.shift();
      if (out.has(id)) continue;
      out.add(id);
      queue.push(...near.get(id) ?? []);
    }
    if (out.size >= NODES) break;
  }
  return entities.filter((e) => out.has(e.id));
}

// settle finds places for the nodes of a graph. Those that have one already keep about
// it, so that the picture stays the same from step to step.
function settle(entities, relations, spots) {
  const fresh = entities.filter((e) => !spots.has(e.id));
  if (!fresh.length) return;
  const n = entities.length;
  entities.forEach((e, i) => { if (!spots.has(e.id)) spots.set(e.id, [Math.cos(i * 2.4) * 30 * Math.sqrt(i + 1), Math.sin(i * 2.4) * 30 * Math.sqrt(i + 1)]); });
  const at = entities.map((e) => spots.get(e.id)), index = new Map(entities.map((e, i) => [e.id, i]));
  const links = relations.map((r) => [index.get(r.from_id), index.get(r.to_id)]).filter(([a, b]) => a !== undefined && b !== undefined && a !== b);
  for (let round = 0; round < 160; round++) {
    const move = at.map(([x, y]) => [-x * 0.02, -y * 0.02]), heat = 12 * (1 - round / 160) + 0.5;
    for (let i = 0; i < n; i++) {
      for (let j = i + 1; j < n; j++) {
        const dx = at[i][0] - at[j][0] || 0.1, dy = at[i][1] - at[j][1] || 0.1, d2 = dx * dx + dy * dy, f = Math.min(4, 2600 / d2 / Math.sqrt(d2) * 4);
        move[i][0] += dx * f; move[i][1] += dy * f; move[j][0] -= dx * f; move[j][1] -= dy * f;
      }
    }
    for (const [a, b] of links) {
      const dx = at[b][0] - at[a][0], dy = at[b][1] - at[a][1], d = Math.hypot(dx, dy) || 1, f = (d - 70) / d * 0.12;
      move[a][0] += dx * f; move[a][1] += dy * f; move[b][0] -= dx * f; move[b][1] -= dy * f;
    }
    for (let i = 0; i < n; i++) {
      const d = Math.hypot(...move[i]) || 1, k = Math.min(1, heat / d);
      at[i][0] += move[i][0] * k;
      at[i][1] += move[i][1] * k;
    }
  }
}
