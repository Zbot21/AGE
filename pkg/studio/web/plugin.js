// The files of --viewports-dir run in an iframe with an origin of its own. It gets
// frames by postMessage and may answer with what to select, or with hints. All that
// comes back is checked here, as it may be anything.

import { h } from "./dom.js";
import { sandboxURL } from "./api.js";

export class Plugin {
  constructor(info, { onhints, onselect, onfailure }) {
    Object.assign(this, { info, ready: false, last: null });
    this.el = h("iframe", { class: info.viewport ? "" : "unseen", sandbox: "allow-scripts", referrerpolicy: "no-referrer", title: `Viewport of ${info.id}`, src: sandboxURL(info.id) });
    this.listen = (ev) => {
      if (ev.source !== this.el.contentWindow || ev.source === null) return;
      const m = ev.data;
      if (typeof m !== "object" || m === null) return;
      if (m.type === "ready") {
        this.ready = true;
        if (this.last) this.post(this.last);
      } else if (m.type === "select_entity" && isID(m.id)) onselect("entity", m.id);
      else if (m.type === "select_event" && isID(m.event_id)) onselect("event", m.event_id);
      else if (m.type === "hints" && m.token === this.token) onhints(cleanHints(m.hints));
      else if (m.type === "error") onfailure(String(m.message).slice(0, 500));
    };
    addEventListener("message", this.listen);
  }

  // show sends a frame, or keeps it until the iframe can take it.
  show(frame) {
    this.last = frame;
    if (this.ready) this.post(frame);
  }
  post(frame) {
    this.token = (this.token || 0) + 1;
    // The iframe has no origin that could be named. It cannot go elsewhere, as the
    // policy of this page names the only address that a frame may have.
    this.el.contentWindow?.postMessage({ type: "frame", token: this.token, frame }, "*");
  }
  close() {
    removeEventListener("message", this.listen);
    this.el.remove();
  }
}

const isID = (v) => typeof v === "string" && v.length > 0 && v.length <= 1000;
const LAYOUTS = ["auto", "grid", "coords_2d", "circle_table", "cards"];
const MOST = 5000;

const str = (v, most) => (typeof v === "string" || typeof v === "number" ? String(v).slice(0, most) : undefined);
const num = (v) => (Number.isFinite(v) ? v : undefined);
const color = (v) => (typeof v === "string" && v.length < 40 && CSS.supports("color", v) && !/var|url|env/i.test(v) ? v : undefined);

export function cleanHints(v) {
  if (typeof v !== "object" || v === null) return null;
  const out = { layout: LAYOUTS.includes(v.layout) ? v.layout : "auto", theme: ["day", "night"].includes(v.theme) ? v.theme : str(v.theme, 20), entities: new Map(), edges: [] };
  const banner = typeof v.banner === "object" && v.banner !== null ? v.banner : { text: v.banner };
  if (str(banner.text, 300)) out.banner = { text: str(banner.text, 300), status: str(banner.status ?? banner.level, 20) };
  if (typeof v.entities === "object" && v.entities !== null) {
    for (const [id, e] of Object.entries(v.entities).slice(0, MOST)) {
      if (typeof e !== "object" || e === null) continue;
      out.entities.set(id, { label: str(e.label, 100), badge: str(e.badge, 60), color: color(e.color), status: str(e.status, 40), seat: num(e.seat), x: num(e.x), y: num(e.y) });
    }
  }
  if (Array.isArray(v.edges)) {
    for (const e of v.edges.slice(0, MOST)) {
      if (typeof e === "object" && e !== null && isID(e.from) && isID(e.to)) out.edges.push({ from: e.from, to: e.to, style: str(e.style, 20), color: color(e.color), label: str(e.label, 60) });
    }
  }
  return out;
}
