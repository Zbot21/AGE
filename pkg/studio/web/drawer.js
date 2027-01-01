// The right side: who did what in this step and why, the entity chosen, and the
// controls of a dm.

import { get } from "./api.js";
import { h, tabs, call, text } from "./dom.js";
import { sides } from "./compare.js";
import { Dm } from "./dm.js";

const BADGES = {
  verified_recorded: ["good", "✓ view verified", "The view that was kept has the hash of what the actor saw."],
  verified_reconstructed: ["good", "✓ view rebuilt and verified", "Rebuilding the world and applying the rules again gives the very view whose hash is in the log."],
  not_reproduced: ["warning", "? view not reproduced", "No order of events that the log allows gives a view with the recorded hash. That is no proof of tampering."],
  unverifiable: ["dim", "– view not checked", "The save file did not keep the view. It can be rebuilt from the rules."],
  mismatch: ["critical", "✗ view contradicts its hash", "The save file has a view for this step that does not have the hash stored with it."],
};

export class Drawer {
  constructor(app, el) {
    Object.assign(this, { app, tab: "commentary", id: null, turn: 0, rebuilt: "", totals: false });
    this.tabs = h("div");
    this.body = h("div", { class: "scroll", tabindex: -1 });
    this.dm = app.S.meta.dm_controls ? new Dm(app) : null;
    el.replaceChildren(this.tabs, this.body);
  }

  entity(id) {
    this.id = id;
    this.tab = "entity";
    this.draw();
  }
  live() { if (this.tab === "dm") this.dm.draw(); }

  draw() {
    const choices = [["commentary", "Commentary"], ["entity", "Entity"]];
    if (this.dm) choices.push(["dm", "Live DM"]);
    this.tabs.replaceChildren(tabs(choices, this.tab, (id) => { this.tab = id; this.draw(); }));
    if (this.tab === "dm") {
      if (this.body.firstChild !== this.dm.el) this.body.replaceChildren(this.dm.el);
      this.dm.draw();
    } else if (this.tab === "entity") this.inspect();
    else this.commentary(this.app.frame());
  }

  // ---- commentary ----

  commentary(f) {
    const { S } = this.app, out = [];
    const total = S.lens === "raw" && S.meta.runner_telemetry; // that of all seats together
    if (total) out.push(h("details", { class: "card", open: this.totals, ontoggle: (ev) => { this.totals = ev.target.open; } }, h("summary", {}, "What the models took in this run"), telemetry(total, "Noted by the runners of all actors, up to the last step")));
    if (S.comparing) out.push(...sides(this.app));
    if (!f) return this.body.replaceChildren(...out, h("p", { class: "empty" }, S.errors[S.run]?.code === "no_such_actor" ? "The actor is not in the world at this step." : "No step here."));
    if (S.comparing) out.push(h("h3", { class: "bar" }, `In full: ${S.run === "base" ? "this run" : "the fork"}, step ${f.step}`));
    if (f.actions.some((a) => a.view_verification === "unverifiable")) {
      out.push(h("div", { class: "bar" }, h("button", { title: "Rebuilds what each actor was shown before it acted, and compares the hash", onclick: (ev) => this.rebuild(ev.target) }, "Verify by rebuilding the views")));
    }
    out.push(...f.actions.map((a) => this.action(a)));
    if (!f.actions.length) out.push(h("p", { class: "empty" }, S.lens === "raw" ? "Nobody acted in this step." : `${S.lens.replace("actor:", "")} did not act in this step. What others did and thought is not shown through its eyes.`));
    if (f.actions_truncated) out.push(h("p", { class: "empty" }, "There are more actions than are shown."));
    this.body.replaceChildren(...out);
  }

  async rebuild(button) {
    const f = this.app.frame(), { S } = this.app;
    Object.assign(button, { disabled: true, textContent: "Rebuilding…" });
    try {
      const got = await get("frame", { run: S.run, step: f.step, entity_limit: 1, verify: "reconstruct", ...(S.lens === "raw" ? {} : { lens: S.lens }) });
      if (f !== this.app.frame()) return;
      f.actions = got.actions.map((a) => ({ ...a, tried: true }));
      this.draw();
    } catch (err) {
      Object.assign(button, { disabled: false, textContent: err.message });
    }
  }

  action(a) {
    const { S } = this.app, [cls, label, why] = BADGES[a.view_verification] ?? ["dim", a.view_verification, ""];
    const status = { committed: "good", rejected: "critical", pending: "warning", fizzled: "warning", dropped: "warning" }[a.status] ?? "dim";
    const saw = S.lens !== "actor:" + a.actor_id || a.basis_step !== S.step;
    return h("article", { class: "card" },
      h("div", { class: "row" }, h("strong", {}, a.actor_id), h("span", { class: "chip" }, a.role), a.kind === "bot_action" ? h("span", { class: "chip" }, "bot") : "", h("span", { class: "chip end " + status }, a.status)),
      h("code", {}, call(a.verb, a.args, 1500)),
      a.rationale ? h("div", { class: "rationale" }, a.rationale) : h("div", { class: "dim" }, "No reason given."),
      a.status === "rejected" && a.result ? h("div", { class: "critical" }, text(a.result, 300)) : "",
      h("dl", {}, h("dt", {}, "model"), h("dd", {}, a.model_id || "—"), h("dt", {}, "looked at"), h("dd", {}, `step ${a.basis_step}`, a.resolved_step !== null && a.resolved_step !== a.step ? `, settled in step ${a.resolved_step}` : "")),
      h("div", { class: "row" }, h("span", { class: "chip " + cls, title: why }, a.tried && a.view_verification === "unverifiable" ? "– view cannot be rebuilt here" : label),
        saw ? h("button", { class: "link", title: "Show the world as this actor saw it before it acted", onclick: () => this.app.setLens("actor:" + a.actor_id, a.basis_step) }, "see what it saw") : ""),
      a.reads.length ? h("details", {}, h("summary", {}, `Read ${a.reads.length} ${a.reads.length === 1 ? "page" : "pages"} of channels before acting`), h("ul", {}, a.reads.map((r) => h("li", { class: "mono" }, `${r.uri}${r.query ? "?" + r.query : ""}`, h("span", { class: "dim" }, ` at step ${r.step}`))))) : "",
      a.runner_telemetry ? telemetry(a.runner_telemetry) : "");
  }

  // ---- the entity chosen ----

  async inspect() {
    const turn = ++this.turn, f = this.app.frame(), { S } = this.app, id = this.id;
    if (!id) return this.body.replaceChildren(h("p", { class: "empty" }, "Choose an entity in the table or on the map."));
    if (!f) return this.body.replaceChildren(h("p", { class: "empty" }, "No step here."));
    let got;
    try {
      got = await get("frame", { run: S.run, step: f.step, entity_id: id, ...this.app.lensParams() });
    } catch (err) {
      got = { error: err.message };
    }
    if (turn !== this.turn || this.tab !== "entity") return;
    if (got.error) return this.body.replaceChildren(h("p", { class: "trouble" }, got.error));
    const e = got.entities[0], hidden = got.lens_diff?.hidden[0], m = got.lens_diff?.masked[0], it = e ?? hidden;
    if (!it) return this.body.replaceChildren(h("p", { class: "empty" }, S.lens === "raw" ? `${id} does not exist at this step.` : `${S.lens.replace("actor:", "")} cannot see ${id} at this step.`));
    const link = (to) => h("button", { class: "link", onclick: () => this.app.selectEntity(to) }, to);
    const seat = got.actors.find((a) => a.entity_id === id);
    this.body.replaceChildren(h("div", { class: "card" },
      h("div", { class: "row" }, h("strong", {}, it.id), h("span", { class: "chip" }, it.kind), (it.tags ?? []).map((t) => h("span", { class: "chip" }, "#" + t))),
      !e ? h("div", { class: "veil" }, "This actor cannot see it. What follows is the raw world.") : "",
      it.owner_role ? h("div", { class: "dim" }, `owned by ${it.owner_role}`) : "",
      seat ? h("button", { onclick: () => this.app.setLens("actor:" + seat.actor_id) }, `Look through the eyes of ${seat.actor_id}`) : "",
      h("dl", {}, Object.entries(it.props ?? {}).map(([k, v]) => [h("dt", {}, k), h("dd", {}, text(v, 2000), m?.changed[k] !== undefined ? h("span", { class: "veil" }, ` (really ${text(m.changed[k], 300)})`) : "")])),
      m && Object.keys(m.omitted).length ? h("dl", { class: "omitted" }, Object.entries(m.omitted).map(([k, v]) => [h("dt", {}, "◌ " + k), h("dd", {}, text(v, 2000))])) : ""),
    h("div", { class: "card" }, h("h3", {}, "Relations"), got.relations.length ? got.relations.map((r) => h("div", {}, r.from_id === id ? [h("span", { class: "dim" }, r.rel_type + " → "), link(r.to_id)] : [link(r.from_id), h("span", { class: "dim" }, ` → ${r.rel_type}`)], r.meta ? h("div", { class: "dim mono" }, text(r.meta, 200)) : "")) : h("p", { class: "dim" }, "None."),
      got.relations_truncated ? h("p", { class: "dim" }, "There are more.") : ""));
  }
}

const whole = (n) => n.toLocaleString("en-US");

function telemetry(t, title = "Noted by the runner of this actor") {
  const cost = t.estimated_cost_microusd === null ? "—" : "$" + (t.estimated_cost_microusd / 1e6).toFixed(4);
  return h("dl", { title }, [["tokens in", `${whole(t.prompt_tokens)} (${whole(t.cached_tokens)} from cache)`], ["tokens out", whole(t.completion_tokens)], ["took", `${(t.latency_ms / 1000).toFixed(1)} s`],
    ["calls", `${t.calls}${t.retries ? `, ${t.retries} of them retries` : ""}`], ["cost", cost]].map(([k, v]) => [h("dt", {}, k), h("dd", {}, v)]));
}
