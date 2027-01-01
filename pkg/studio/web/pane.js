// A pane shows the world of one run at one step: with the viewport made for its
// cartridge if there is one, or else as tables and a map of any world.

import { get } from "./api.js";
import { h, tabs, text, kinds, legend, debounce } from "./dom.js";
import { Plugin } from "./plugin.js";
import { Map2D } from "./map.js";

const PAGE = 200;
const START = { seen: "", hidden: "" }; // a page: after which entities it goes on

export class Pane {
  constructor(app, run) {
    Object.assign(this, { app, run, mode: "auto", hints: null, kind: "", q: "", pages: [START], turn: 0, failure: "", broken: false });
    this.title = h("div", { class: "bar", hidden: !app.S.comparing });
    this.tabs = h("div");
    this.banner = h("div", { class: "banner", hidden: true });
    this.body = h("div", { class: "body" });
    this.fault = h("div", { class: "trouble", hidden: true });
    this.el = h("section", { class: "pane" }, this.title, this.tabs, this.banner, this.fault, this.body);
    this.map = new Map2D(app, this);
    const info = app.S.meta.viewport;
    if (info) {
      this.plugin = new Plugin(info, {
        onhints: (hints) => { this.hints = hints; if (this.shown() !== "custom") this.fill(); this.showBanner(); },
        onselect: (what, id) => this.select(what, id),
        onfailure: (message) => {
          this.failure = `The viewport of ${info.id} failed: ${message}`;
          if (!this.plugin.ready) this.broken = true; // so the default one has to do
          if (this.frame) this.fill();
        },
      });
      this.el.append(this.plugin.el);
    }
    this.search = debounce(200, () => { this.pages = [START]; this.load(); });
  }

  close() {
    this.plugin?.close();
    this.map.close();
  }
  get custom() { return Boolean(this.plugin?.info.viewport) && !this.broken; }
  get frame() { return this.app.S.frames[this.run]; }

  select(what, id) {
    if (this.app.S.run !== this.run) this.app.look(this.run).then(() => this.app[what === "entity" ? "selectEntity" : "selectEvent"](id));
    else if (what === "entity") this.app.selectEntity(id);
    else this.app.selectEvent(id);
  }

  shown() {
    if (this.mode !== "auto" && !(this.mode === "custom" && this.broken)) return this.mode;
    if (this.custom) return "custom";
    const l = this.hints?.layout;
    if (l === "cards") return "cards";
    return l && l !== "auto" || this.map.hasPlaces() ? "map" : "table";
  }

  draw() {
    const { S } = this.app, f = this.frame, err = S.errors[this.run];
    if (!this.broken) this.failure = "";
    if (S.comparing) {
      const side = S.pair?.[this.run];
      this.title.replaceChildren(h("strong", {}, this.run === "base" ? "This run" : "The fork"), " ", h("span", { class: "dim" }, side ? `step ${side.step}` : "has no such step"));
    }
    this.pages = [START];
    if (this.plugin && f) this.plugin.show(this.payload());
    if (this.plugin && !f) this.plugin.el.hidden = true;
    if (!f) {
      this.tabs.replaceChildren();
      this.banner.hidden = true;
      this.hints = null;
      const why = err ? (err.code === "no_such_actor" ? `${S.lens.replace("actor:", "")} is not in the world at this step.` : err.message)
        : S.comparing && S.pair ? `One-sided: only the ${this.run === "base" ? "fork" : "base run"} has a ${S.pair.step_kind || "first"} step number ${S.pair.index_within_group + 1} at time ${S.pair.time}.` : S.trouble || "Loading…";
      this.body.replaceChildren(h("p", { class: "empty" }, why));
      return;
    }
    this.fill();
  }

  payload() {
    const { S } = this.app, other = this.run === "base" ? "fork" : "base";
    const of = (f) => f && {
      step: f.step, time: f.time, stepKind: f.step_kind, lastStep: f.last_step, activeLens: f.lens, role: f.role ?? null,
      worldOrSnapshot: { entities: f.entities, relations: f.relations, actors: f.actors, kinds: f.kinds, total: f.entity_total, truncated: f.next_cursor !== null, bounds: f.bounds ?? null, view: f.view ?? null },
      lensDiff: f.lens_diff ?? null, stepEvents: f.events, actions: f.actions, channels: f.channels,
    };
    return { ...of(this.frame), compareFrame: S.comparing ? of(S.frames[other]) : null };
  }

  showBanner() {
    const theme = this.hints?.theme;
    if (["day", "night"].includes(theme)) this.el.dataset.theme = theme;
    else delete this.el.dataset.theme;
    const b = this.hints?.banner;
    this.banner.hidden = !b;
    this.banner.className = "banner " + (["good", "warning", "critical"].includes(b?.status) ? b.status : "");
    this.banner.textContent = b?.text ?? "";
  }

  fill() {
    const f = this.frame, mode = this.shown();
    if (!f) return;
    const choices = [["table", `Entities ${f.entity_total}`], ["relations", "Relations"], ["map", this.map.hasPlaces() ? "Map" : "Graph"]];
    if (this.hints) choices.push(["cards", "Cards"]);
    if (this.custom) choices.unshift(["custom", this.plugin.info.id]);
    this.tabs.replaceChildren(tabs(choices, mode, (id) => { this.mode = id; this.fill(); }));
    this.showBanner();
    this.fault.hidden = !this.failure;
    this.fault.textContent = this.failure;
    if (this.plugin?.info.viewport) this.plugin.el.hidden = mode !== "custom";
    this.body.hidden = mode === "custom";
    if (mode === "custom") return;
    if (mode === "map") {
      if (this.body.firstChild !== this.map.el) this.body.replaceChildren(this.map.el);
      this.map.draw(f, this.hints);
      return;
    }
    if (mode === "cards") return this.cards(f);
    this.toolbar(f, mode);
    this.load();
  }

  mark() {
    for (const row of this.body.querySelectorAll("[data-id]")) row.classList.toggle("chosen", row.dataset.id === this.app.S.entity);
    this.map.paint();
  }

  // ---- tables ----

  toolbar(f, mode) {
    this.count = h("span", { class: "dim" });
    this.rows = h("div", { class: "scroll", tabindex: -1 });
    const names = Object.keys(f.kinds).sort();
    if (this.kind && !names.includes(this.kind)) names.push(this.kind);
    const bar = h("div", { class: "bar row" },
      h("select", { "aria-label": "Kind", onchange: (ev) => { this.kind = ev.target.value; this.pages = [START]; this.load(); } },
        h("option", { value: "" }, "All kinds"), names.map((k) => h("option", { value: k, selected: k === this.kind }, `${k} (${f.kinds[k] ?? 0})`))),
      h("input", { type: "search", placeholder: "Find by id or tag", "aria-label": "Find by id or tag", value: this.q, oninput: (ev) => { this.q = ev.target.value; this.search(); } }),
      this.count, h("span", { class: "end" }));
    this.pager = bar.lastChild;
    const typing = this.body.contains(document.activeElement) && document.activeElement.type === "search";
    this.table = mode;
    this.body.replaceChildren(bar, this.rows);
    if (typing) bar.querySelector("input").focus();
  }

  params(more) {
    const { app, run } = this;
    return { run, step: this.frame.step, ...app.lensParams(), kind: this.kind, q: this.q, ...more };
  }

  async load() {
    const turn = ++this.turn, page = this.pages.at(-1), more = (f) => f.next_cursor !== null || this.table !== "relations" && (f.lens_diff?.next_cursor ?? null) !== null;
    let f = this.frame;
    if (!f || !this.rows) return;
    try {
      if (this.kind || this.q || page !== START || more(f)) f = await get("frame", this.params({ entity_cursor: page.seen, diff_cursor: page.hidden, entity_limit: PAGE }));
    } catch (err) {
      if (turn === this.turn) this.rows.replaceChildren(h("p", { class: "trouble" }, err.message));
      return;
    }
    if (turn !== this.turn) return;
    const paged = this.pages.length > 1 || more(f);
    // Whichever of the two lists ends first stays at its end.
    const next = () => ({ seen: f.next_cursor ?? f.entities.at(-1)?.id ?? page.seen, hidden: f.lens_diff?.next_cursor ?? f.lens_diff?.hidden.at(-1)?.id ?? page.hidden });
    this.pager.replaceChildren(...paged ? [
      h("button", { disabled: this.pages.length < 2, onclick: () => { this.pages.pop(); this.load(); } }, "Previous"), " ",
      h("button", { disabled: !more(f), onclick: () => { this.pages.push(next()); this.load(); } }, "Next")] : []);
    if (this.table === "relations") this.relations(f);
    else this.entities(f, paged);
    this.mark();
  }

  entities(f, paged) {
    const { S } = this.app, d = f.lens_diff, masks = new Map((d?.masked ?? []).map((m) => [m.id, m]));
    const row = (e, hidden) => {
      const hint = this.hints?.entities.get(e.id), m = masks.get(e.id), veiled = m ? Object.keys(m.omitted).length + Object.keys(m.changed).length : 0;
      return h("tr", { "data-id": e.id, tabindex: 0, class: hidden ? "hidden-from" : "", onclick: () => this.select("entity", e.id), onkeydown: (ev) => { if (ev.key === "Enter") this.select("entity", e.id); } },
        h("td", {}, h("span", { class: "row" }, h("i", { class: "dot", style: { background: hint?.color ?? kinds.color(e.kind) } }), hidden ? "◌ " : "", hint?.label ? `${hint.label} ` : "", h("span", { class: hint?.label ? "dim" : "" }, e.id),
          hint?.badge ? h("span", { class: "chip" }, hint.badge) : "")),
        h("td", {}, e.kind),
        h("td", { class: "props" }, text(Object.entries(e.props ?? {}).map(([k, v]) => `${k} ${text(v, 80)}`).join(" · "), 260),
          (e.tags ?? []).map((t) => [" ", h("span", { class: "chip" }, "#" + t)]),
          hidden ? [" ", h("span", { class: "chip veil" }, "not visible")] : veiled ? [" ", h("span", { class: "chip veil", title: "Properties that this actor is not shown, or is shown with another value" }, `${veiled} veiled`)] : ""));
    };
    this.count.textContent = d ? `${f.entities.length} seen and ${d.hidden.length} hidden${paged ? " on this page" : ""}, ${d.hidden_total} in all not visible to ${S.lens.replace("actor:", "")}` : `${f.entities.length}${paged ? " on this page" : ""}`;
    const rows = [...f.entities.map((e) => row(e, false)), ...(d?.hidden ?? []).map((e) => row(e, true))];
    this.rows.replaceChildren(rows.length ? h("table", {}, h("thead", {}, h("tr", {}, ["Entity", "Kind", "Properties"].map((t) => h("th", {}, t)))), h("tbody", {}, rows)) : h("p", { class: "empty" }, "No entity fits."));
  }

  relations(f) {
    this.count.textContent = `${f.relations.length}${f.relations_truncated ? " or more" : ""} from the ${f.entities.length} entities on this page`;
    const go = (id) => h("button", { class: "link", onclick: () => this.select("entity", id) }, id);
    this.rows.replaceChildren(f.relations.length ? h("table", {}, h("thead", {}, h("tr", {}, ["From", "Relation", "To", "Details"].map((t) => h("th", {}, t)))),
      h("tbody", {}, f.relations.map((r) => h("tr", {}, h("td", {}, go(r.from_id)), h("td", {}, r.rel_type), h("td", {}, go(r.to_id)), h("td", { class: "props" }, r.meta ? text(r.meta) : ""))))) : h("p", { class: "empty" }, "No relations here."));
  }

  cards(f) {
    const known = f.entities.filter((e) => this.hints?.entities.has(e.id));
    const d = f.lens_diff, hidden = new Set(d?.hidden ?? []), masks = new Map((d?.masked ?? []).map((m) => [m.id, Object.keys(m.omitted).length + Object.keys(m.changed).length]));
    const list = [...(known.length ? known : f.entities).slice(0, PAGE), ...[...hidden].slice(0, PAGE)];
    this.body.replaceChildren(h("div", { class: "scroll cards" }, list.map((e) => {
      const hint = this.hints?.entities.get(e.id) ?? {};
      return h("div", { class: "card" + (hidden.has(e) ? " hidden-from" : ""), "data-id": e.id, tabindex: 0, role: "button", style: { "border-top-color": hint.color ?? kinds.color(e.kind) }, onclick: () => this.select("entity", e.id) },
        h("div", { class: "row" }, h("strong", {}, hint.label ?? e.id), hint.badge ? h("span", { class: "chip" }, hint.badge) : "",
          hidden.has(e) ? h("span", { class: "chip veil" }, "not visible") : masks.get(e.id) ? h("span", { class: "chip veil" }, `${masks.get(e.id)} veiled`) : ""), hint.status ? h("div", {}, hint.status) : "",
        h("div", { class: "dim" }, text(Object.entries(e.props ?? {}).map(([k, v]) => `${k} ${text(v, 40)}`).join(" · "), 160)));
    })), d && d.hidden_total > PAGE ? h("p", { class: "bar dim" }, `${d.hidden_total} are not visible to this actor. The table lists them all.`) : "");
  }

  kindLegend(names) { return legend(kinds.items(names)); }
}
