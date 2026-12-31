// The causes and effects of one event, from left to right.

import { get } from "./api.js";
import { h, svg, text } from "./dom.js";

const W = 190, H = 44, GAPX = 56, GAPY = 12, COLUMN = 14; // most nodes shown in one column

export class Causal {
  constructor(app, el) {
    Object.assign(this, { app, el, id: null, key: "", up: 3, down: 3, turn: 0 });
    this.title = h("span", { class: "grow" });
    this.dag = h("div", { class: "dag" });
    const depth = (name, label) => h("label", {}, label, h("select", { onchange: (ev) => { this[name] = Number(ev.target.value); this.load(); } }, [0, 1, 2, 3, 5, 10].map((n) => h("option", { value: String(n), selected: n === 3 }, String(n)))));
    el.replaceChildren(h("div", { class: "bar row" }, this.title, depth("up", "Causes"), depth("down", "Effects"), h("button", { "aria-label": "Close", onclick: () => this.close() }, "✕")), this.dag);
  }

  open(id) {
    this.id = id;
    this.el.hidden = false;
    this.key = "";
    this.draw();
  }
  close() {
    this.id = null;
    this.el.hidden = true;
    this.app.S.event = null;
  }

  // draw asks again only if what may be seen has changed.
  draw() {
    const { S } = this.app;
    if (!this.id) return;
    const key = `${this.id} ${S.run} ${S.lens} ${S.lens === "raw" ? "" : S.step}`;
    if (key !== this.key) this.load(key);
  }

  async load(key = this.key) {
    this.key = key;
    const turn = ++this.turn;
    const { S } = this.app;
    try {
      const g = await get("causal", { run: S.run, event_id: this.id, up: this.up, down: this.down, ...(S.lens === "raw" ? {} : { lens: S.lens, at_step: S.step }) });
      if (turn === this.turn) this.show(g);
    } catch (err) {
      if (turn !== this.turn) return;
      this.title.textContent = this.id;
      this.dag.replaceChildren(h("p", { class: "empty" }, err.code === "no_such_event" ? "This actor cannot see the event at this step." : err.message));
    }
  }

  show(g) {
    const columns = new Map();
    for (const n of g.nodes) {
      if (!columns.has(n.depth)) columns.set(n.depth, []);
      columns.get(n.depth).push(n);
    }
    const depths = [...columns.keys()].sort((a, b) => a - b), most = Math.min(COLUMN, Math.max(...[...columns.values()].map((c) => c.length)));
    const tall = most * (H + GAPY) + GAPY + 16, wide = depths.length * (W + GAPX) + GAPY, at = new Map(), nodes = [];
    let left = 0;
    depths.forEach((d, i) => {
      const list = columns.get(d).slice(0, COLUMN), top = (tall - 16 - list.length * (H + GAPY) + GAPY) / 2;
      left += columns.get(d).length - list.length;
      list.forEach((n, j) => {
        const x = GAPY + i * (W + GAPX), y = top + j * (H + GAPY);
        at.set(n.event_id, { x, y });
        const go = () => { if (!n.missing) { this.app.S.event = n.event_id; this.app.jump(n.step); } };
        nodes.push(svg("g", { class: "node" + (n.event_id === g.root ? " root" : ""), transform: `translate(${x} ${y})`, tabindex: 0, role: "button", onclick: go, onkeydown: (ev) => { if (ev.key === "Enter") go(); } },
          svg("title", {}, n.missing ? `${n.event_id} is not in the chronicle` : `${n.event_id} · step ${n.step} · salience ${n.salience}\n${text(n.payload, 500)}\nClick to go to step ${n.step}`),
          svg("rect", { width: W, height: H, rx: 6 }), svg("rect", { x: 0, y: H - 3, width: W * Math.min(100, n.salience || 0) / 100, height: 3, style: { fill: "#338ced", stroke: "none" } }),
          svg("text", { x: 9, y: 17 }, clip(n.missing ? n.event_id : n.type, 26)), svg("text", { x: 9, y: 33, class: "sub" }, clip(n.missing ? "not in the chronicle" : `step ${n.step} · ${brief(n.payload)}`, 31))));
      });
    });
    const edges = g.edges.filter((e) => at.has(e.cause) && at.has(e.effect)).map((e) => {
      const a = at.get(e.cause), b = at.get(e.effect), x1 = a.x + W, y1 = a.y + H / 2, x2 = b.x - 3, y2 = b.y + H / 2;
      return svg("path", { class: "edge", "marker-end": "url(#arrow)", d: `M${x1} ${y1}C${x1 + GAPX / 2} ${y1} ${x2 - GAPX / 2} ${y2} ${x2} ${y2}` });
    });
    const root = g.nodes.find((n) => n.event_id === g.root);
    this.title.replaceChildren(h("strong", {}, root?.type ?? g.root), " ", h("span", { class: "dim" }, g.nodes.length === 1
      ? `${g.root} has no cause or effect ${this.app.S.lens === "raw" ? "in the chronicle" : "that this actor can see"}`
      : `${g.nodes.length} events around ${g.root}` + (left ? `, ${left} of them not drawn` : "") + (g.truncated ? ", and more beyond" : "")));
    this.dag.replaceChildren(svg("svg", { width: wide, height: tall, viewBox: `0 0 ${wide} ${tall}` },
      svg("defs", {}, svg("marker", { id: "arrow", viewBox: "0 0 8 8", refX: 7, refY: 4, markerWidth: 7, markerHeight: 7, orient: "auto" }, svg("path", { d: "M0 0L8 4L0 8z", fill: "#8a8a8a" }))), edges, nodes));
  }
}

const clip = (s, n) => (s.length > n ? s.slice(0, n - 1) + "…" : s);
const brief = (p) => Object.values(p ?? {}).filter((v) => typeof v !== "object").map(String).join(" ");
