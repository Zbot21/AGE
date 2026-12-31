// The bar over a run and its fork: where they part, and what happened in either at the
// same place of the timeline.

import { h, call, text } from "./dom.js";

export function compareBar(app) {
  const { S } = app, p = S.pair, a = S.about;
  if (!p || !a) return [h("span", { class: "dim" }, S.trouble || "Lining up the two runs…")];
  const go = (position) => h("button", { disabled: position < 0 || position >= S.positions, "aria-label": position < p.position ? "Previous pair of steps" : "Next pair of steps", onclick: () => app.jump({ position }) }, position < p.position ? "◀" : "▶");
  const side = (run) => h("button", { class: S.run === run ? "on" : "", title: "Whose chronicle, commentary and timeline to show", onclick: () => app.look(run) }, run === "base" ? "This run" : "The fork");
  const causes = a.fork_causes.map((c) => c.kind === "model_swap" ? `${c.actor_id} got another model: ${c.base.join(", ") || "none"} → ${c.fork.join(", ") || "none"}` : "the rules were changed");
  const apart = p.common ? "both runs are the same here" : !p.base ? "only the fork has this step" : !p.fork ? "only this run has this step" : "";
  return [
    h("strong", {}, `Forked after step ${a.fork_step}`), a.fork_note ? h("span", { class: "dim" }, `“${text(a.fork_note, 120)}”`) : "",
    ...causes.map((c) => h("span", { class: "chip" }, c)), h("button", { onclick: () => app.jump({ step: S.run === "fork" ? a.fork_step : a.fork_step }) }, "Go to the fork"),
    h("span", { class: "row" }, go(p.position - 1), h("span", {}, `time ${p.time} · ${p.step_kind || "start"} ${p.index_within_group + 1}`), go(p.position + 1)),
    apart ? h("span", { class: "chip" + (p.common ? "" : " warning") }, apart) : "",
    h("span", { class: "end row" }, side("base"), side("fork")),
  ];
}

// sides puts next to each other what either run did in the steps of a pair.
export function sides(app) {
  const p = app.S.pair;
  if (!p) return [];
  const card = (name, s) => h("div", { class: "card" }, h("h3", {}, name), !s ? h("p", { class: "dim" }, "One-sided: this run has no such step.") : s.absent ? h("p", { class: "dim" }, "The actor is not in this world yet.") : [
    s.actions.map((x) => h("div", {}, h("strong", {}, x.actor_id), " ", h("code", {}, call(x.verb, x.args, 160)), x.rationale ? h("div", { class: "rationale" }, x.rationale) : "")),
    s.beats.slice(0, 5).map((ev) => h("div", {}, h("button", { class: "link", onclick: async () => { if (app.S.run !== (s === p.base_frame ? "base" : "fork")) await app.look(s === p.base_frame ? "base" : "fork"); app.selectEvent(ev.event_id); } }, ev.type), " ", h("span", { class: "dim" }, text(ev.payload, 140)))),
    s.actions.length + s.beats.length === 0 ? h("p", { class: "dim" }, "Nothing to see in this step.") : ""]);
  return [card("This run", p.base_frame), card("The fork", p.fork_frame)];
}
