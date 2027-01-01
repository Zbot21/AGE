// The controls of a dm of a live run. Studio's server adds the token; this page never
// has it.

import { get, post, nonce } from "./api.js";
import { h } from "./dom.js";

export class Dm {
  constructor(app) {
    Object.assign(this, { app, gate: null, turn: 0 });
    this.state = h("div", { class: "card" });
    this.said = h("div", { class: "card", hidden: true, role: "status" });
    this.force = h("button", { class: "danger", onclick: () => this.confirm() }, "Force the step");
    this.ask = h("div", { hidden: true });
    this.advance = h("button", { onclick: () => this.send("dm/control", { control_id: nonce(), kind: "advance" }) }, "Advance");
    this.box = h("textarea", { "aria-label": "Action as JSON", spellcheck: "false" });
    this.box.value = '{\n  "verb": "",\n  "args": {}\n}';
    this.why = h("input", { type: "search", class: "grow", placeholder: "Reason (kept in the log)", "aria-label": "Reason" });
    this.act = h("button", { onclick: () => this.action() }, "Send the action");
    this.el = h("div", {}, this.state,
      h("div", { class: "card" }, h("h3", {}, "Move the run on"), h("div", { class: "row" }, this.force, this.advance), this.ask),
      h("div", { class: "card" }, h("h3", {}, "Act as the dm"), this.box, h("div", { class: "row" }, this.why, this.act)), this.said);
  }

  // draw is true once it has asked, and false if a later one has taken over.
  async draw() {
    const turn = ++this.turn;
    try {
      const f = await get("frame", { gate: 1, entity_limit: 1 });
      if (turn !== this.turn) return false;
      this.gate = f.gate;
      if (this.asked !== f.step) this.ask.hidden = true; // that was about another step
      else if (!this.ask.hidden) this.warn();
      this.at = f.step;
      const missing = this.missing();
      this.state.replaceChildren(h("h3", {}, `The live run is at step ${f.step}`),
        f.gate.status === "ended" ? h("p", {}, `It has ended${f.gate.end_reason ? ": " + f.gate.end_reason : ""}.`) : f.gate.awaited.length ? h("dl", {}, f.gate.awaited.map((a) => [h("dt", {}, a.actor_id), h("dd", { class: a.submitted ? "good" : "warning" }, a.submitted ? "✓ has acted" : "… still to act")])) : h("p", { class: "dim" }, "It waits for nobody."),
        missing.length ? h("p", { class: "dim" }, `Waiting for ${missing.length} of ${f.gate.awaited_total}.`) : "");
      for (const b of [this.force, this.advance, this.act]) b.disabled = f.gate.status === "ended";
    } catch (err) {
      if (turn !== this.turn) return false;
      this.gate = null;
      this.state.replaceChildren(h("p", { class: "trouble" }, err.message));
      if (!this.ask.hidden) this.warn();
    }
    return true;
  }
  missing() { return (this.gate?.awaited ?? []).filter((a) => !a.submitted).map((a) => a.actor_id); }

  // confirm asks anew who has yet to act, and says whose turn is lost before a step is
  // forced.
  async confirm() {
    this.force.disabled = true;
    await this.draw();
    this.force.disabled = this.gate?.status === "ended";
    if (this.force.disabled) return;
    this.asked = this.at;
    this.ask.hidden = false;
    this.warn();
  }
  // forced sends it if what the warning said still holds, and else warns anew.
  async forced() {
    const now = () => JSON.stringify([this.gate && this.at, this.missing()]), before = now();
    this.ask.hidden = true;
    const asked = await this.draw();
    if (this.gate?.status === "ended") return;
    if (asked && now() === before) return this.send("dm/control", { control_id: nonce(), kind: "force_advance_step" });
    this.asked = this.at;
    this.ask.hidden = false;
    this.warn("This has changed since you were asked. ");
  }
  warn(news = "") {
    const missing = this.missing();
    this.ask.replaceChildren(news && h("p", {}, news), h("p", { class: "serious" }, !this.gate
      ? "⚠ This runs the step without waiting. Studio cannot tell who has yet to act, so somebody may lose the turn."
      : missing.length
      ? `⚠ This runs the step without waiting. ${missing.join(", ")} ${missing.length === 1 ? "has" : "have"} not acted and will lose the turn, or get whatever the rules do for the absent.`
      : "⚠ This runs the step without waiting. Everybody asked has acted."),
    h("div", { class: "row" }, h("button", { class: "danger", onclick: () => this.forced() }, "Force it"), h("button", { onclick: () => { this.ask.hidden = true; } }, "Cancel")));
  }

  action() {
    let v;
    try {
      v = JSON.parse(this.box.value);
    } catch (err) {
      return this.tell("critical", `This is not JSON: ${err.message}`);
    }
    if (typeof v !== "object" || v === null || typeof v.verb !== "string" || !v.verb) return this.tell("critical", 'The action needs a "verb", and "args" if the verb has any.');
    this.send("dm/action", { request_id: nonce(), verb: v.verb, args: v.args ?? {}, rationale: this.why.value });
  }

  async send(path, body) {
    const buttons = [this.force, this.advance, this.act];
    for (const b of buttons) b.disabled = true;
    this.tell("dim", "Sent. Waiting for the run…");
    try {
      const got = await post(path, body);
      const bad = got.status === "rejected" || got.code;
      if (!bad) this.app.advanced();
      this.tell(bad ? "critical" : "good", bad ? `✗ Refused: ${got.message || got.code}` : `✓ ${got.status || "done"}${got.resolved_step ? ` in step ${got.resolved_step}` : ""}`);
    } catch (err) {
      this.tell("critical", `✗ ${err.message}`);
    }
    for (const b of buttons) b.disabled = false;
    this.draw();
  }
  tell(cls, message) {
    this.said.hidden = false;
    this.said.className = "card " + cls;
    this.said.textContent = message;
  }
}
