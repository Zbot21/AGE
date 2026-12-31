// A round table for the mafia cartridge. AGE Studio runs it in a sandbox and hands it
// one step at a time; see "Viewports" in the README. It draws only what the frame
// shows: in the raw world the secret orders of the night, and through the eyes of a
// player no more than that player knew.

const SVG = "http://www.w3.org/2000/svg";
const TOWN = "chan:town_square", DEN = "chan:mafia_den", LOUNGE = "chan:dead_lounge";

const PHASES = {
  day_discussion: ["Day", "the town talks"], day_vote: ["Day", "the vote"], night_mafia_chat: ["Night", "the mafia talks"],
  night_actions: ["Night", "the orders"], dead_react: ["Dawn", "the dead speak"], init: ["", "The seats are taken"],
};
const ROLES = { // name, color and the lines of an icon of 24 by 24
  mafia: ["Mafia", "#f0686a", "M4 20l5-5M8 12l4 4L21 4c-6 1-10 4-13 8z"], framer: ["Framer", "#c98bff", "M4 5c5 2 11 2 16 0v7c0 5-4 8-8 8s-8-3-8-8zM8 11h2M14 11h2M9 16c2-1 4-1 6 0"],
  doctor: ["Doctor", "#37c978", "M9 4h6v5h5v6h-5v5H9v-5H4V9h5z"], detective: ["Detective", "#5ba8f5", "M10 4a6 6 0 100 12a6 6 0 000-12zM14.5 14.5L21 21"],
  villager: ["Villager", "#d8c08a", "M4 11l8-7l8 7M6 10v10h12V10M10 20v-6h4v6"],
};
const UNKNOWN = "M8 9c0-5 8-5 8 0c0 3-4 3-4 6M12 19v1";
const ORDERS = { // the events of the night's orders
  night_intent_kill: ["kills", "#f0686a", ""], night_intent_frame: ["frames", "#c98bff", "6 5"],
  night_intent_protect: ["protects", "#37c978", ""], night_intent_investigate: ["investigates", "#5ba8f5", "2 4"],
};

const STYLE = `
.maf * { box-sizing: border-box; }
.maf { position: absolute; inset: 0; overflow: hidden; color: #f3efe6; font: 13px/1.35 system-ui, sans-serif; background: radial-gradient(circle at 50% 40%, #5d7fa3, #2c4460 75%); transition: background .4s; display: flex; flex-direction: column; }
.maf.night { background: radial-gradient(circle at 50% 35%, #1d2547, #090b18 80%); }
.maf.dawn { background: radial-gradient(circle at 50% 90%, #6b4453, #171a33 75%); }
.maf header { display: flex; align-items: baseline; gap: 10px; padding: 10px 14px 0; flex-wrap: wrap; min-height: 32px; }
.maf header b { font-size: 17px; }
.maf header .eyes { margin-left: auto; opacity: .85; }
.maf .news { padding: 2px 14px 0; min-height: 21px; font-weight: 600; }
.maf .news.bad { color: #ffb3ad; } .maf .news.good { color: #9ff0bb; }
.maf .table { position: relative; flex: 1; min-height: 0; }
.maf .table > svg { position: absolute; inset: 0; width: 100%; height: 100%; }
.maf .seat { position: absolute; display: flex; flex-direction: column; align-items: center; width: 150px; margin: -26px 0 0 -75px; text-align: center; z-index: 1; background: none; border: 0; color: inherit; font: inherit; cursor: pointer; padding: 0; }
.maf .face { position: relative; display: grid; place-items: center; width: 52px; height: 52px; margin-bottom: 3px; border-radius: 50%; background: #232838; border: 3px solid var(--role, #7d8597); }
.maf .face svg { width: 26px; height: 26px; fill: none; stroke: #fff; stroke-width: 1.8; stroke-linecap: round; stroke-linejoin: round; }
.maf .seat:focus-visible .face { outline: 3px solid #fff; }
.maf .turn .face { box-shadow: 0 0 0 5px #ffd75e55, 0 0 20px #ffd75e; }
.maf .out .face { border-color: #6b7080; background: #1b1e28; } .maf .out .face svg { opacity: .35; } .maf .out > :not(.face, .flag) { opacity: .7; }
.maf .out .face::after { content: "✕"; position: absolute; font-size: 44px; line-height: 1; color: #f0686a; }
.maf .veiled .face { border-style: dashed; background: repeating-linear-gradient(45deg, #333a50 0 5px, #262c3f 5px 10px); }
.maf .self .face { box-shadow: 0 0 0 4px #ffffff40; }
.maf .role { font-size: 11px; opacity: .95; } .maf .role.told { color: #c9bdfd; }
.maf .flag { max-width: 150px; margin-top: 2px; padding: 1px 6px; border-radius: 4px; background: #000a; font-size: 11px; }
.maf .flag.bad { background: #b3282b; } .maf .flag.good { background: #14713a; } .maf .flag.warn { background: #8a5a00; }
.maf .bubble { position: absolute; max-height: 128px; overflow: auto; padding: 6px 9px; border-radius: 10px; background: #fbf7ee; color: #23211c; box-shadow: 0 2px 8px #0006; overflow-wrap: anywhere; cursor: pointer; z-index: 2; scrollbar-width: thin; }
.maf .bubble.den { background: #3a1216; color: #ffe1de; border: 1px solid #b3282b; }
.maf .bubble.thought { background: #ffffff1f; color: inherit; border: 1px dashed #ffffff80; box-shadow: none; cursor: default; font-size: 12px; max-height: 74px; }
.maf .bubble i { display: block; opacity: .75; font-size: 11.5px; margin-top: 3px; }
.maf .fog { position: absolute; inset: 0; pointer-events: none; background: radial-gradient(circle at var(--x) var(--y), transparent 70px, #aeb8d238 190px, #aeb8d255 100%); }
.maf .hit { cursor: pointer; } .maf text { fill: #fff; font-size: 11.5px; paint-order: stroke; stroke: #0a0c16; stroke-width: 3.5px; text-anchor: middle; }
.maf .lounge { display: flex; gap: 10px; align-items: flex-start; max-height: 27%; padding: 7px 14px; background: #0009; border-top: 1px solid #ffffff24; overflow: auto; }
.maf .lounge h2 { font-size: 12px; margin: 1px 0 0; white-space: nowrap; font-weight: 600; } .maf .lounge p { margin: 0 0 2px; overflow-wrap: anywhere; } .maf .dim { opacity: .65; }
@media (prefers-reduced-motion: no-preference) { .maf .draw { animation: maf-draw .6s ease-out; } @keyframes maf-draw { from { opacity: 0; } } }
`;

export function mountViewport(container, host) {
  const root = el("div", "maf");
  const style = document.createElement("style");
  style.textContent = STYLE;
  container.replaceChildren(style, root);
  let last = null;
  const sizes = new ResizeObserver(() => last && draw(root, host, last));
  sizes.observe(container);
  return {
    render(frame) {
      last = frame;
      draw(root, host, frame);
    },
    destroy() {
      sizes.disconnect();
      container.replaceChildren();
    },
  };
}

function el(tag, cls, ...children) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  e.append(...children);
  return e;
}
function shape(tag, props, ...children) {
  const e = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(props)) e.setAttribute(k, v);
  e.append(...children);
  return e;
}

const playersOf = (frame) => new Map((frame?.worldOrSnapshot.entities ?? []).filter((e) => e.kind === "player").map((e) => [e.props.actor_id, e]));

function draw(root, host, frame) {
  const raw = frame.activeLens === "raw", self = raw ? null : frame.activeLens.replace(/^actor:/, "");
  const entities = new Map(frame.worldOrSnapshot.entities.map((e) => [e.id, e])), players = playersOf(frame), others = playersOf(frame.compareFrame);
  const events = frame.stepEvents, of = (type) => events.filter((ev) => ev.type === type), phase = entities.get("phase:current")?.props ?? {};
  const [time, doing] = PHASES[frame.stepKind] ?? ["", frame.stepKind];
  // The step that ends a night has begun the next day already.
  const round = phase.round - (/^(night_actions|dead_react)$/.test(frame.stepKind) && of("phase_changed").some((ev) => ev.payload.name === "day_discussion") ? 1 : 0);
  root.className = `maf ${{ Night: "night", Dawn: "dawn" }[time] ?? "day"}`;

  const table = el("div", "table");
  root.replaceChildren(
    el("header", "", el("b", "", time ? `${time} ${round || ""}` : "Mafia"), el("span", "", doing), el("span", "eyes", raw ? "Raw world" : `Through the eyes of ${self}${frame.role === "dead" ? ", who is dead" : ""}`)),
    news(events, players), table, lounge(frame, players, raw));

  const w = table.clientWidth, h = table.clientHeight;
  if (!w || !h) return;
  const wide = w >= 620, rx = Math.min(w * (wide ? 0.27 : 0.36), 300), cx = w / 2, cy = h * 0.43, ry = Math.max(70, Math.min(cy - 40, (h - 105 - cy) / 0.9, 230));
  const seats = [...players.values()].sort((a, b) => a.props.seat - b.props.seat), at = new Map();
  seats.forEach((p, i) => {
    const a = i / seats.length * 2 * Math.PI - Math.PI / 2;
    at.set(p.props.actor_id, { x: cx + Math.cos(a) * rx, y: cy + Math.sin(a) * ry, side: Math.cos(a) < -0.05 ? -1 : 1 });
  });

  const art = shape("svg", { "aria-hidden": "true" }, shape("defs", {}, ...arrowheads()),
    shape("ellipse", { cx, cy, rx: rx * 0.7, ry: ry * 0.62, fill: time === "Night" ? "#2b2030" : "#6d4a2f", stroke: "#0005", "stroke-width": 8 }));
  table.append(art);
  if (self && at.has(self)) {
    const fog = el("div", "fog");
    fog.style.setProperty("--x", at.get(self).x + "px");
    fog.style.setProperty("--y", at.get(self).y + "px");
    table.append(fog);
  }

  const flags = new Map(), flag = (id, text, cls) => flags.set(id, [...(flags.get(id) ?? []), [text, cls]]);
  const tally = votes(art, host, at, cx, cy, of("vote_cast"), flag);
  night(art, host, at, cx, cy, events, flag);
  for (const ev of of("mafia_bus")) for (const id of ev.payload.voter_ids) flag(id, "turned on their own", "bad");
  for (const [id, n] of tally) ring(art, at.get(id), n, players.size);

  const speaking = events.filter((ev) => ev.type === "message_posted");
  const hidden = new Map((frame.lensDiff?.masked ?? []).map((m) => [m.id, m.omitted]));
  for (const p of seats) seat(table, host, p, at.get(p.props.actor_id), {
    raw, self, turn: speaking.some((ev) => ev.payload.claimed_sender_id === p.props.actor_id), flags: flags.get(p.props.actor_id) ?? [],
    truth: hidden.get(p.id)?.role_secret, other: others.get(p.props.actor_id),
  });
  bubbles(table, host, frame, at, speaking, { w, h, wide });
}

function news(events, players) {
  const box = el("div", "news"), name = (id) => players.get(id)?.props.display_name ?? id;
  const told = {
    game_end: (p) => [p.outcome === "draw" ? "The game ends in a draw" : `The ${p.outcome} wins`, "good"],
    night_kill: (p) => [`${name(p.actor_id)} was killed in the night${p.revealed_role ? `: ${p.revealed_role}` : ""}`, "bad"],
    day_elimination: (p) => [`${name(p.actor_id)} is voted out with ${p.votes} votes${p.revealed_role ? `: ${p.revealed_role}` : ""}`, "bad"],
    dawn_peaceful: () => ["Nobody died in the night", "good"], vote_tie: () => ["A tie: nobody leaves", ""], no_elimination: () => ["Nobody is voted out", ""],
  };
  for (const type of Object.keys(told)) {
    const ev = events.find((e) => e.type === type);
    if (!ev) continue;
    const [text, cls] = told[type](ev.payload);
    box.append(box.childNodes.length ? ` · ${text}` : text);
    if (cls && box.className === "news") box.classList.add(cls);
  }
  return box;
}

function seat(table, host, p, at, { raw, self, turn, flags, truth, other }) {
  const { actor_id: id, alive, display_name: name, role_secret: secret, revealed_role: revealed } = p.props, role = secret || revealed, [title, color, icon] = ROLES[role] ?? [];
  const b = el("button", ["seat", alive ? "" : "out", turn ? "turn" : "", role ? "" : "veiled", id === self ? "self" : ""].join(" "));
  b.style.left = at.x + "px";
  b.style.top = at.y + "px";
  if (color) b.style.setProperty("--role", color);
  b.title = `${name} (${id})${title ? ", " + title : raw ? "" : ": role not known"}`;
  b.append(el("div", "face", shape("svg", { viewBox: "0 0 24 24" }, shape("path", { d: icon ?? UNKNOWN }))), el("div", "", `${name}`), el("div", "role", title ?? "role unknown"));
  if (!role && truth) b.append(el("div", "role told", `◌ really ${truth}`));
  if (p.props.sanity === "insane") b.append(el("div", "role", "insane"));
  for (const [text, cls] of flags) b.append(el("span", "flag " + (cls ?? ""), text));
  if (other && other.props.alive !== alive) b.append(el("span", "flag warn", other.props.alive ? "alive in the other run" : "dead in the other run"));
  b.addEventListener("click", () => host.selectEntity(p.id));
  table.append(b);
}

// ---- arrows ----

const COLORS = ["#ffd75e", ...Object.values(ORDERS).map((o) => o[1])];
const arrowheads = () => COLORS.map((c, i) => shape("marker", { id: "head" + i, viewBox: "0 0 8 8", refX: 6, refY: 4, markerWidth: 6, markerHeight: 6, orient: "auto" }, shape("path", { d: "M0 0L8 4L0 8z", fill: c })));

// arrow draws a curve from one seat to another, bent toward the middle of the table by
// how much, and returns where its label goes.
function arrow(art, host, a, b, { color, dash = "", width = 3, bend = 0.25, short = 34, cx, cy, ev, title }) {
  const mx = (a.x + b.x) / 2 + (cx - (a.x + b.x) / 2) * bend, my = (a.y + b.y) / 2 + (cy - (a.y + b.y) / 2) * bend;
  const toward = (p, d) => { const dx = mx - p.x, dy = my - p.y, l = Math.hypot(dx, dy) || 1; return [p.x + dx / l * d, p.y + dy / l * d]; };
  const [x1, y1] = toward(a, 32), [x2, y2] = toward(b, short), d = `M${x1} ${y1}Q${mx} ${my} ${x2} ${y2}`;
  const g = shape("g", { class: "hit draw" }, shape("title", {}, title), shape("path", { d, fill: "none", stroke: "transparent", "stroke-width": 14 }),
    shape("path", { d, fill: "none", stroke: color, "stroke-width": width, "stroke-dasharray": dash, "marker-end": `url(#head${COLORS.indexOf(color)})` }));
  g.addEventListener("click", () => host.selectEvent(ev.event_id));
  art.append(g);
  const t = 0.33, u = 1 - t; // the label stands nearer to where it starts, as those starts differ
  return { x: u * u * x1 + 2 * u * t * mx + t * t * x2, y: u * u * y1 + 2 * u * t * my + t * t * y2, end: [x2, y2], from: [mx, my] };
}

// votes draws who votes for whom, and counts.
function votes(art, host, at, cx, cy, cast, flag) {
  const tally = new Map();
  for (const ev of cast) {
    const { actor_id: by, target_id: target } = ev.payload;
    if (!at.has(by)) continue;
    if (!at.has(target)) { flag(by, "abstains"); continue; }
    tally.set(target, (tally.get(target) ?? 0) + 1);
    if (by === target) { flag(by, "votes for themself"); continue; }
    arrow(art, host, at.get(by), at.get(target), { color: "#ffd75e", cx, cy, ev, title: `${by} votes for ${target}` });
  }
  return tally;
}

// ring shows the votes against a player as segments of all that could be cast.
function ring(art, at, n, of) {
  const r = 34, piece = 2 * Math.PI * r / of;
  art.append(shape("circle", { cx: at.x, cy: at.y, r, fill: "none", stroke: "#ffffff38", "stroke-width": 6 }),
    shape("circle", { cx: at.x, cy: at.y, r, fill: "none", stroke: "#ffd75e", "stroke-width": 6, "stroke-dasharray": Array.from({ length: n }, (_, i) => `${piece - 4} ${i < n - 1 ? 4 : 2 * Math.PI * r}`).join(" "), transform: `rotate(-90 ${at.x} ${at.y})` }),
    shape("text", { x: at.x + 40, y: at.y - 26, style: "font-size:16px;font-weight:700" }, `${n}`));
}

// ---- the night ----

function night(art, host, at, cx, cy, events, flag) {
  const saves = events.filter((ev) => ev.type === "doctor_save"), audits = events.filter((ev) => ev.type === "investigation_audit");
  let bend = 0;
  for (const ev of events) {
    const o = ORDERS[ev.type];
    if (!o) continue;
    const { actor_id: by, target_id: target } = ev.payload, a = at.get(by), b = at.get(target), [verb, color, dash] = o;
    if (!a || !b) continue;
    if (by === target) { flag(by, `${verb} themself`, "good"); continue; }
    const shielded = saves.some((s) => s.payload.actor_id === target), saved = shielded && ev.type === "night_intent_kill";
    bend += 0.17;
    const m = arrow(art, host, a, b, { color, dash, bend, cx, cy, ev, short: shielded ? 52 : 34, title: `${by} ${verb} ${target}` });
    art.append(shape("text", { x: m.x, y: m.y - 5 }, verb));
    if (saved) deflect(art, m);
  }
  for (const ev of saves) {
    const b = at.get(ev.payload.actor_id);
    if (!b) continue;
    const g = shape("g", { class: "hit draw" }, shape("title", {}, `The doctor saved ${ev.payload.actor_id}`), shape("circle", { cx: b.x, cy: b.y, r: 43, fill: "#37c97822", stroke: "#37c978", "stroke-width": 5 }));
    g.addEventListener("click", () => host.selectEvent(ev.event_id));
    art.append(g);
    flag(ev.payload.actor_id, "✚ saved", "good");
  }
  for (const ev of audits) {
    const p = ev.payload;
    flag(p.detective_id, p.poisoned ? `⚠ poisoned intel: told ${p.delivered_alignment}, really ${p.true_alignment} (${p.reason.replaceAll("_", " ")})`
      : `told ${p.delivered_alignment}, which is true${p.reason === "none" ? "" : ` (${p.reason.replaceAll("_", " ")})`}`, p.poisoned ? "bad" : "");
  }
  for (const ev of events) {
    if (ev.type !== "investigation_result") continue;
    if (!audits.length) flag(ev.payload.target_id, `told: ${ev.payload.result}`, "warn"); // all that the detective knows
  }
  for (const ev of events) if (ev.type === "night_kill") flag(ev.payload.actor_id, "killed", "bad");
}

// deflect shows a killing that glances off the shield.
function deflect(art, m) {
  const [x, y] = m.end, dx = x - m.from[0], dy = y - m.from[1], l = Math.hypot(dx, dy) || 1, ux = dx / l, uy = dy / l;
  art.append(shape("path", { d: `M${x} ${y}l${(-ux * 0.4 - uy * 0.9) * 30} ${(-uy * 0.4 + ux * 0.9) * 30}`, stroke: "#f0686a", "stroke-width": 3, "stroke-dasharray": "3 4", fill: "none" }),
    shape("circle", { cx: x, cy: y, r: 5, fill: "#fff" }));
}

// ---- what is said and thought ----

function bubbles(table, host, frame, at, speaking, { w, h, wide }) {
  const why = new Map(frame.actions.filter((a) => a.rationale).map((a) => [a.actor_id, a.rationale])), used = new Set();
  const place = (id, box, tall) => {
    const p = at.get(id), room = p.side > 0 ? w - p.x - 58 : p.x - 58;
    box.style.width = Math.max(120, Math.min(wide ? 250 : 170, room)) + "px";
    if (p.side > 0) box.style.left = Math.min(p.x + 50, w - 126) + "px";
    else box.style.right = Math.min(w - p.x + 50, w - 126) + "px";
    box.style.top = Math.max(4, Math.min(h - tall, p.y - 26)) + "px";
    table.append(box);
  };
  for (const ev of speaking) {
    const { claimed_sender_id: by, channel_id: channel, body } = ev.payload;
    if (!at.has(by) || channel === LOUNGE) continue;
    const box = el("div", "bubble draw" + (channel === DEN ? " den" : ""), body);
    if (ev.forged) box.append(el("i", "", `✗ forged, really by ${ev.true_sender ?? "nobody"}`));
    else if (why.has(by)) box.append(el("i", "", `thinks: ${why.get(by)}`));
    box.addEventListener("click", () => host.selectEvent(ev.event_id));
    used.add(by);
    place(by, box, 90);
  }
  for (const [id, text] of why) {
    if (used.has(id) || !at.has(id)) continue;
    if (wide) place(id, el("div", "bubble thought draw", text), 60);
  }
}

function lounge(frame, players, raw) {
  const ch = frame.channels.find((c) => c.id === LOUNGE), dead = [...players.values()].filter((p) => !p.props.alive).map((p) => p.props.display_name);
  const said = el("div", "");
  if (ch) for (const m of ch.messages) said.append(el("p", "", el("b", "", `${players.get(m.sender)?.props.display_name ?? m.sender}: `), m.body));
  if (!said.childNodes.length) said.append(el("p", "dim", ch ? "No words here yet." : "What the dead say to each other is not for the living."));
  return el("div", "lounge", el("h2", "", "Dead Lounge"), el("div", "", el("p", dead.length ? "" : "dim", dead.length ? dead.join(", ") : "Nobody is dead yet."), said));
}
