// The timeline at the bottom: how salient each part of the run was, over a ribbon of
// the kinds of its steps. Wheel zooms, dragging scrubs, and dragging with shift or the
// right button moves along.

import { get } from "./api.js";
import { h, phases, legend, tip, debounce, sized, NOTABLE } from "./dom.js";

const RIBBON = 9, FOOT = 14, HEAD = 4;

export class Timeline {
  constructor(app, el) {
    Object.assign(this, { app, buckets: [], range: null, held: null });
    this.fetch = debounce(60, () => this.load());
    const { S } = app;
    const button = (label, title, f) => h("button", { title, "aria-label": title, onclick: f }, label);
    this.playing = button("▶", "Play or pause (space)", () => app.play(!S.playing));
    this.follow = h("button", { id: "follow", title: "Keep showing the latest step", onclick: () => app.setFollow(!S.follow) }, "Auto-Follow Live Head");
    this.at = h("span", { class: "dim" });
    this.legend = h("span", { class: "end" });
    this.box = h("input", { type: "number", min: 0, "aria-label": "Go to step", title: "Go to step", style: { width: "92px" }, onchange: (ev) => {
      const n = Number(ev.target.value);
      if (ev.target.value !== "" && Number.isSafeInteger(n)) app.jump(Math.max(S.meta.first_step, Math.min(S.latest.step, n)));
    } });
    this.canvas = h("canvas", { tabindex: 0, role: "slider", "aria-label": "Step", "aria-valuemin": 0 });
    el.replaceChildren(
      h("div", { class: "row" },
        button("[", "Previous notable event ([)", () => app.beat(-1)), button("◀", "Previous step (←)", () => app.move(-1)), this.playing,
        button("▶|", "Next step (→)", () => app.move(1)), button("]", "Next notable event (])", () => app.beat(1)),
        h("select", { "aria-label": "Speed", title: "Steps per second", onchange: (ev) => { S.speed = Number(ev.target.value); } },
          [0.5, 1, 2, 5, 10].map((n) => h("option", { value: String(n), selected: n === 1 }, `${n}/s`))),
        this.box, this.at, this.follow,
        button("−", "Zoom out", () => this.zoom(2)), button("+", "Zoom in", () => this.zoom(0.5)), button("Fit", "Show the whole run", () => { this.range = null; this.fetch(); }),
        this.legend),
      h("div", { class: "strip" }, this.canvas));
    const c = this.canvas;
    c.addEventListener("wheel", (ev) => {
      ev.preventDefault();
      if (Math.abs(ev.deltaX) > Math.abs(ev.deltaY)) this.pan(ev.deltaX / c.clientWidth);
      else this.zoom(ev.deltaY > 0 ? 1.25 : 0.8, this.stepAt(ev));
    }, { passive: false });
    c.addEventListener("contextmenu", (ev) => ev.preventDefault());
    c.addEventListener("pointerdown", (ev) => {
      c.setPointerCapture(ev.pointerId);
      this.held = { x: ev.clientX, pan: ev.shiftKey || ev.button === 2 };
      if (!this.held.pan) app.jump(this.stepAt(ev));
    });
    c.addEventListener("pointermove", (ev) => {
      if (this.held?.pan) {
        this.pan((this.held.x - ev.clientX) / c.clientWidth);
        this.held.x = ev.clientX;
      } else if (this.held) {
        const n = this.stepAt(ev);
        if (n !== S.step) app.jump(n);
      }
      this.hover(ev);
    });
    c.addEventListener("pointerup", () => { this.held = null; });
    c.addEventListener("pointerleave", () => tip(null, ""));
    new ResizeObserver(() => { this.fetch(); this.draw(); }).observe(c);
    this.renew = debounce(300, () => this.load());
  }

  span() {
    const { meta, latest } = this.app.S;
    return this.range ?? [meta.first_step, latest.step];
  }
  stepAt(ev) {
    const [from, to] = this.span(), r = this.canvas.getBoundingClientRect();
    return Math.max(from, Math.min(to, from + Math.floor((ev.clientX - r.left) / r.width * (to - from + 1))));
  }
  setRange(from, to) {
    const { meta, latest } = this.app.S, first = meta.first_step, last = latest.step;
    const n = Math.max(20, Math.round(to - from + 1));
    if (n >= last - first + 1) {
      this.range = null;
    } else {
      from = Math.max(first, Math.min(last - n + 1, Math.round(from)));
      this.range = [from, from + n - 1];
    }
    this.fetch();
    this.draw();
  }
  zoom(by, around = this.app.S.step) {
    const [from, to] = this.span();
    around = Math.max(from, Math.min(to, around));
    this.setRange(around - (around - from) * by, around + (to - around) * by);
  }
  pan(part) {
    const [from, to] = this.span(), d = part * (to - from + 1);
    this.setRange(from + d, to + d);
  }
  reset() {
    Object.assign(this, { range: null, buckets: [] });
    this.fetch();
  }

  async load() {
    const { S } = this.app, [from, to] = this.span();
    const turn = this.turn = (this.turn ?? 0) + 1, run = S.run, n = Math.max(20, Math.floor((this.canvas.clientWidth || 900) / 4));
    try {
      const { buckets } = await get("timeline/buckets", { run, from, to, buckets: n });
      if (turn !== this.turn || run !== S.run) return;
      this.buckets = buckets;
    } catch (err) {
      if (turn !== this.turn) return;
      S.trouble = err.message;
    }
    this.draw();
  }

  controls() {
    const { S } = this.app;
    this.playing.textContent = S.playing ? "❚❚" : "▶";
    this.playing.classList.toggle("on", S.playing);
    this.follow.hidden = !S.meta.follow || S.run !== "base";
    this.follow.classList.toggle("on", S.follow);
    this.follow.setAttribute("aria-pressed", String(S.follow));
    if (document.activeElement !== this.box) this.box.value = S.step;
    this.at.textContent = `of ${S.latest.step}`;
  }

  draw() {
    const { S } = this.app, { c, w, h: tall } = sized(this.canvas), [from, to] = this.span(), n = to - from + 1;
    const x = (step) => (step - from) / n * w, base = tall - FOOT - RIBBON - 2, high = base - HEAD;
    c.strokeStyle = "#2c2c2c";
    c.beginPath();
    c.moveTo(0, base - high * NOTABLE / 100 + 0.5);
    c.lineTo(w, base - high * NOTABLE / 100 + 0.5);
    c.stroke();
    const seen = [];
    for (const b of this.buckets) {
      const l = Math.max(0, x(b.from_step)), r = Math.min(w, x(b.to_step + 1));
      if (r <= 0 || l >= w) continue;
      if (!seen.includes(b.step_kind)) seen.push(b.step_kind);
      c.fillStyle = phases.color(b.step_kind);
      c.fillRect(l, base + 2, Math.max(1, r - l), RIBBON);
      if (b.max_salience > 0) {
        const up = Math.max(2, Math.min(100, b.max_salience) / 100 * high), gap = r - l > 4 ? 1 : 0;
        c.fillStyle = b.max_salience >= NOTABLE ? "#efefef" : "#6d6d6d";
        c.beginPath();
        const wide = Math.min(24, Math.max(1, r - l - gap));
        c.roundRect((l + r - wide) / 2, base - up, wide, up, [Math.min(2, (r - l) / 2), Math.min(2, (r - l) / 2), 0, 0]);
        c.fill();
      }
    }
    c.fillStyle = "#9c9c9c";
    for (let i = 0; i <= 4; i++) {
      const step = Math.round(from + (n - 1) * i / 4);
      c.textAlign = i === 0 ? "left" : i === 4 ? "right" : "center";
      c.fillText(String(step), i === 4 ? w : i === 0 ? 0 : x(step + 0.5), tall - 2);
    }
    const fork = S.about?.fork_step ?? S.meta.fork_step;
    if (fork !== undefined && fork !== null && fork >= from && fork <= to) {
      c.strokeStyle = "#fbb315";
      c.setLineDash([3, 3]);
      c.beginPath();
      c.moveTo(x(fork + 1), 0);
      c.lineTo(x(fork + 1), base + RIBBON + 2);
      c.stroke();
      c.setLineDash([]);
      c.fillStyle = "#fbb315";
      c.textAlign = "left";
      c.fillText("fork", x(fork + 1) + 4, 10);
    }
    if (S.step >= from && S.step <= to) {
      const m = x(S.step + 0.5);
      c.strokeStyle = "#338ced";
      c.lineWidth = 2;
      c.beginPath();
      c.moveTo(m, 0);
      c.lineTo(m, base + RIBBON + 2);
      c.stroke();
      c.lineWidth = 1;
      c.fillStyle = "#338ced";
      c.beginPath();
      c.arc(m, 4, 4, 0, 7);
      c.fill();
    }
    const el = this.canvas;
    el.setAttribute("aria-valuenow", S.step);
    el.setAttribute("aria-valuemax", S.latest.step);
    const key = seen.join("\n");
    if (key !== this.key) {
      this.key = key;
      this.legend.replaceChildren(legend(phases.items(seen)));
    }
  }

  hover(ev) {
    const step = this.stepAt(ev), b = this.buckets.find((b) => step >= b.from_step && step <= b.to_step);
    if (!b) return tip(ev, "");
    const steps = b.steps > 1 ? `Steps ${b.from_step} to ${b.to_step}` : `Step ${b.from_step}`;
    tip(ev, `${steps} · ${b.steps > 1 ? "mostly " : ""}${b.step_kind || "start"}\n${b.events} events, salience up to ${b.max_salience}`);
  }
}
