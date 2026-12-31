// The left side: the chronicle up to the step shown, and the channels.

import { get } from "./api.js";
import { h, tabs, text } from "./dom.js";

const POSTS = "message_posted,message_delivered";

export class Feed {
  constructor(app, el) {
    Object.assign(this, { app, tab: "chronicle", events: [], next: null, older: new Map(), turn: 0 });
    this.tabs = h("div");
    this.bar = h("div", { class: "bar" });
    this.list = h("div", { class: "scroll", tabindex: -1 });
    const { S } = app;
    this.least = h("output", {}, "0");
    this.bar.append(h("label", { class: "row" }, "Salience ≥", h("input", { id: "salience", class: "grow", type: "range", min: 0, max: 100, step: 5, value: "0", oninput: (ev) => {
      S.salience = Number(ev.target.value);
      this.least.textContent = S.salience;
      this.load();
    } }), this.least));
    el.replaceChildren(this.tabs, this.bar, this.list);
  }

  params(more) {
    const { S } = this.app;
    return { run: S.run, lens: S.lens === "raw" ? "" : S.lens, at_step: S.step, to: S.step, order: "desc", ...more };
  }

  draw() {
    const f = this.app.frame(), channels = f?.channels ?? [];
    if (this.tab !== "chronicle" && f && !channels.some((c) => c.id === this.tab)) this.tab = "chronicle";
    this.tabs.replaceChildren(tabs([["chronicle", "Chronicle"], ...channels.map((c) => [c.id, c.name || c.id, `${c.id}, ${c.visibility_mode || "members"}`])], this.tab, (id) => {
      this.tab = id;
      this.list.scrollTop = 0;
      this.draw();
    }));
    this.bar.hidden = this.tab !== "chronicle";
    this.older.clear();
    this.turn++;
    if (this.tab === "chronicle") this.load();
    else this.channel();
  }

  // ---- the chronicle ----

  async load(offset = 0) {
    const turn = ++this.turn, { S } = this.app;
    try {
      const got = await get("events", this.params({ min_salience: S.salience, limit: 100, offset }));
      if (turn !== this.turn || this.tab !== "chronicle") return;
      this.events = offset ? [...this.events, ...got.events] : got.events;
      this.next = got.next_offset;
      this.chronicle();
    } catch (err) {
      if (turn === this.turn) this.list.replaceChildren(h("p", { class: "trouble" }, err.message));
    }
  }

  chronicle() {
    const { S } = this.app, out = [];
    let step = null;
    for (const ev of this.events) {
      if (ev.step !== step) {
        step = ev.step;
        out.push(h("div", { class: "stephead" + (step === S.step ? " now" : "") }, h("button", { class: "link", title: "Go to this step", onclick: () => this.app.jump(ev.step) }, `Step ${step}`),
          `time ${ev.time}`, h("span", { class: "end" }, ev.step_kind || "start")));
      }
      out.push(eventRow(this.app, ev));
    }
    if (!out.length) out.push(h("p", { class: "empty" }, S.salience ? "Nothing this salient has happened yet." : "Nothing has happened yet."));
    if (this.next !== null) out.push(h("p", { class: "empty" }, h("button", { onclick: () => this.load(this.next) }, "Older events")));
    const at = this.list.scrollTop;
    this.list.replaceChildren(...out);
    this.list.scrollTop = at;
    this.mark();
  }

  mark() {
    for (const el of this.list.querySelectorAll(".event")) el.classList.toggle("chosen", el.dataset.id === this.app.S.event);
  }

  // ---- a channel ----

  // channel shows the messages that the view or the world still has, and on request
  // older ones, from the chronicle.
  channel() {
    const ch = this.app.frame()?.channels.find((c) => c.id === this.tab);
    if (!ch) return this.list.replaceChildren();
    const old = this.older.get(ch.id), bySeq = new Map();
    for (const m of [...(old?.messages ?? []), ...ch.messages]) bySeq.set(m.seq, m);
    const messages = [...bySeq.values()].sort((a, b) => b.seq - a.seq);
    const members = [...ch.members, ...(ch.hidden_members ?? []).map((id) => id + " (hidden)")];
    this.list.replaceChildren(
      h("div", { class: "bar dim" }, `${ch.locked ? "Closed now. " : ""}Read by ${members.length ? members.join(", ") : ch.visibility_mode === "role" ? "whoever has the role" : "nobody listed"}`),
      messages.map((m) => messageRow(m)).reduce((a, m) => (a.append(m), a), document.createDocumentFragment()),
      messages.length ? "" : h("p", { class: "empty" }, "No messages here yet."),
      old?.next === null ? "" : h("p", { class: "empty" }, h("button", { onclick: () => this.more(ch.id) }, "Look for older messages in the chronicle")));
  }

  async more(id) {
    const turn = this.turn, { step, lens, run } = this.app.S;
    const late = () => turn !== this.turn || step !== this.app.S.step || lens !== this.app.S.lens || run !== this.app.S.run;
    const old = this.older.get(id) ?? { messages: [], next: 0 };
    try {
      const got = await get("events", this.params({ types: POSTS, limit: 1000, offset: old.next }));
      if (late()) return;
      for (const ev of got.events) {
        const p = ev.payload;
        if (p.channel_id !== id) continue;
        old.messages.push({ seq: p.seq, step: p.posted_step, time: p.posted_time, phase_name: p.phase_name, sender: p.claimed_sender_id, body: p.body, true_sender: ev.true_sender, forged: ev.forged });
      }
      old.next = got.next_offset;
      this.older.set(id, old);
      if (this.tab === id) this.channel();
    } catch (err) {
      if (!late()) this.list.append(h("p", { class: "trouble" }, err.message));
    }
  }
}

export function forgery(m) {
  return h("span", { class: "chip critical", title: "Readers are told another sender than the one who wrote it" }, `✗ forged${m.true_sender ? ": really by " + m.true_sender : ""}`);
}

function messageRow(m) {
  return h("div", { class: "message" + (m.forged ? " forged" : "") },
    h("div", { class: "row" }, h("strong", {}, m.sender || "(nobody)"), m.forged ? forgery(m) : "", m.in_transit ? h("span", { class: "chip warning" }, "in transit") : "",
      h("span", { class: "dim end" }, `step ${m.step}${m.phase_name ? " · " + m.phase_name : ""}`)),
    h("p", {}, m.body));
}

export function eventRow(app, ev, short) {
  const p = ev.payload, isPost = p.channel_id !== undefined && p.body !== undefined;
  const told = ev.visibility && !ev.visibility.includes("public") ? h("span", { class: "chip veil", title: "Only shown to: " + ev.visibility.join(", ") }, ev.visibility.length > 3 ? `to ${ev.visibility.length} readers` : "to " + ev.visibility.map((v) => v.replace(/^(role|actor):/, "")).join(", ")) : "";
  return h("div", { class: "event", "data-id": ev.event_id, tabindex: 0, role: "button", title: "Show causes and effects", onclick: () => app.selectEvent(ev.event_id),
    onkeydown: (k) => { if (k.key === "Enter") app.selectEvent(ev.event_id); } },
  h("span", { class: "salience", title: `salience ${ev.salience}` }, h("i", { style: { width: Math.min(100, ev.salience) + "%" } })),
  h("strong", {}, ev.type), " ", told, " ", ev.forged ? forgery(ev) : "",
  h("div", { class: isPost ? "" : "dim" }, isPost ? `${p.claimed_sender_id ?? "?"} in ${p.channel_id}: ${text(p.body, 300)}` : text(Object.entries(p).map(([k, v]) => `${k} ${text(v, 120)}`).join(" · "), short ? 160 : 400)));
}
