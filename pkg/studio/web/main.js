// AGE Studio. This file holds what the page shows (S) and moves it from step to step;
// each part of the page draws itself from that.

import { get, stream } from "./api.js";
import { byId, h, phases, debounce, NOTABLE } from "./dom.js";
import { Timeline } from "./timeline.js";
import { Feed } from "./feed.js";
import { Drawer } from "./drawer.js";
import { Pane } from "./pane.js";
import { Causal } from "./causal.js";
import { compareBar } from "./compare.js";



const S = {
  meta: null, // of the run looked at
  latest: { step: 0, time: 0 }, // of that run
  step: 0,
  run: "base", // or "fork": whose feed, commentary and timeline are shown
  lens: "raw", // or "actor:<id>"
  fog: false,
  follow: false, // the end of a run that goes on
  comparing: false,
  pair: null, // of steps, while comparing
  about: null, // the comparison
  frames: { base: null, fork: null },
  errors: { base: null, fork: null },
  entity: null,
  event: null,
  playing: false,
  speed: 1,
  salience: 0,
  trouble: "",
};

const app = { S };
const parts = {};

app.frame = () => S.frames[S.run];
app.lensParams = () => (S.lens === "raw" ? {} : { lens: S.lens, diff_against: S.fog ? "raw" : "" });

// ---- going to a step ----

let wanted = null; // the last place asked for, if it is not on the page yet
let loading = null;

// go shows a step, or while comparing the pair at a position. While one is on its way
// only the last one asked for since is fetched after it.
app.go = (to) => {
  wanted = typeof to === "number" ? { step: to } : to;
  loading ??= (async () => {
    byId("busy").classList.add("on");
    while (wanted) {
      const now = wanted;
      wanted = null;
      await load(now);
    }
    byId("busy").classList.remove("on");
    loading = null;
  })();
  return loading;
};
app.reload = () => app.go(S.comparing && S.pair ? { position: S.pair.position } : { step: S.step });

async function load(to) {
  try {
    let steps = { [S.run]: to.step };
    if (S.comparing) {
      const at = to.position !== undefined ? { position: to.position } : S.run === "fork" ? { step_b: to.step } : { step_a: to.step };
      const c = await get("compare", { ...at, window: 6, ...(S.lens === "raw" ? {} : { lens: S.lens }) });
      Object.assign(S, { pair: c.current, pairs: c.pairs, positions: c.total, about: c.about });
      steps = { base: c.current.base?.step, fork: c.current.fork?.step };
    }
    const got = await Promise.all(["base", "fork"].map(async (run) => {
      if (steps[run] === undefined) return [null, null];
      try {
        const measured = wantsBounds(run);
        return [Object.assign(await get("frame", { run, step: steps[run], bounds: measured ? 1 : "", ...app.lensParams() }), { measured }), null];
      } catch (err) {
        delete bounded[run];
        return [null, err];
      }
    }));
    S.frames = { base: got[0][0], fork: got[1][0] };
    S.errors = { base: got[0][1], fork: got[1][1] };
    if (steps[S.run] !== undefined) S.step = steps[S.run];
    const last = app.frame()?.last_step;
    if (last > S.latest.step) S.latest.step = last;
    S.trouble = "";
  } catch (err) {
    S.trouble = err.message;
  }
  draw();
}

// Bounds take a look at every entity, so a large world is asked for them once for each
// lens that is put on.
const bounded = {}; // the lens that they were last asked for, by run
function wantsBounds(run) {
  const total = S.frames[run]?.entity_total;
  if (total > 20000 && bounded[run] === S.lens) return false;
  bounded[run] = S.lens;
  return true;
}

app.jump = (to) => {
  S.follow = false;
  return app.go(to);
};
app.move = (by) => {
  if (S.comparing && S.pair) return app.jump({ position: clamp(S.pair.position + by, 0, S.positions - 1) });
  return app.jump(clamp(S.step + by, S.meta.first_step, S.latest.step));
};
const clamp = (n, least, most) => Math.max(least, Math.min(most, n));

// beat goes to the step of the next or previous event that is notable. The timeline is
// that of the raw world, whatever the lens, and so are these.
app.beat = async (dir) => {
  const q = dir > 0 ? { from: S.step + 1, order: "asc" } : { to: S.step - 1, order: "desc" };
  if (dir < 0 && S.step === 0) return;
  try {
    const { events } = await get("events", { run: S.run, ...q, min_salience: Math.max(NOTABLE, S.salience), limit: 1 });
    if (events.length) app.jump(events[0].step);
  } catch (err) {
    fail(err);
  }
};

function fail(err) {
  S.trouble = err.message;
  drawTop();
}

// ---- playing ----

let timer;
app.play = (on) => {
  S.playing = on;
  clearTimeout(timer);
  drawTop();
  if (!on) return;
  timer = setTimeout(async () => {
    const before = S.step, at = S.pair?.position;
    await app.move(1);
    if (!S.playing) return;
    const still = S.comparing ? at === S.pair?.position : before === S.step;
    app.play(!still || S.meta.follow);
  }, 1000 / S.speed);
};

// ---- choices ----

app.setLens = (lens, step) => {
  S.lens = lens;
  if (lens === "raw") S.fog = false;
  parts.causal.close();
  return step === undefined ? app.reload() : app.jump(step);
};
app.selectEntity = (id) => {
  S.entity = id;
  parts.drawer.entity(id);
  for (const p of panes) p.mark();
};
app.selectEvent = (id) => {
  S.event = id;
  parts.causal.open(id);
  parts.feed.mark();
};
app.compare = async (on) => {
  S.comparing = on;
  S.pair = null;
  if (!on && S.run === "fork") await look("base");
  setPanes();
  await app.go(S.step);
};
app.look = async (run) => {
  const at = S.pair;
  await look(run);
  setPanes();
  await app.go(at ? { position: at.position } : S.step);
};
async function look(run) {
  S.run = run;
  S.meta = await get("meta", { run });
  S.latest = { step: S.meta.last_step, time: S.meta.last_time };
  S.step = Math.min(S.step, S.latest.step);
  parts.timeline.reset();
}

// ---- drawing ----

let panes = [];
function setPanes() {
  for (const p of panes) p.close();
  panes = (S.comparing ? ["base", "fork"] : [S.run]).map((run) => new Pane(app, run));
  byId("views").replaceChildren(...panes.map((p) => p.el));
}

function draw() {
  drawTop();
  byId("compare-bar").hidden = !S.comparing;
  if (S.comparing) byId("compare-bar").replaceChildren(...compareBar(app));
  for (const p of panes) p.draw();
  parts.feed.draw();
  parts.drawer.draw();
  parts.timeline.draw();
  parts.causal.draw();
  const hash = new URLSearchParams({ step: S.step, ...(S.lens === "raw" ? {} : { lens: S.lens }) });
  history.replaceState(null, "", "#" + hash);
}

// roleNow is the role at the step shown, not the one that an actor came to have.
function roleNow(a) {
  if (!a.role_transitions || S.step < a.from_step) return "";
  return a.role_transitions.findLast((c) => c.step <= S.step)?.role ?? a.initial_role;
}

function lensPicker() {
  const actors = new Map(S.meta.actors.map((a) => [a.actor_id, a]));
  const id = S.lens.replace(/^actor:/, "");
  if (S.lens !== "raw" && !actors.has(id)) actors.set(id, { actor_id: id, role: "" });
  return h("select", { id: "lens", "aria-label": "Lens", onchange: (ev) => app.setLens(ev.target.value) },
    h("option", { value: "raw" }, "Raw world (sees everything)"),
    h("optgroup", { label: "Through the eyes of" }, [...actors.values()].map((a) =>
      h("option", { value: "actor:" + a.actor_id }, a.actor_id + (roleNow(a) ? ` · ${roleNow(a)}` : "")))));
}

let head;
function drawTop() {
  if (!S.meta) return;
  const m = S.meta, f = app.frame();
  if (!head) {
    head = {
      title: h("h1", {}, "AGE Studio"), run: h("span", { class: "dim" }), where: h("span", { class: "where" }), busy: h("i", { id: "busy", class: "busy", title: "loading" }),
      lens: h("span"), fog: h("button", { id: "fog", title: "Show what this actor could not see at this step", onclick: () => { S.fog = !S.fog; app.reload(); } }, "Highlight Fog-of-War"),
      view: h("span"), trouble: h("span", { class: "critical", role: "alert" }), outcome: h("span", { class: "end" }),
      compare: h("button", { onclick: () => app.compare(!S.comparing).catch(fail) }, "Compare with the fork"),
    };
    byId("top").replaceChildren(head.title, head.run, head.where, head.busy, head.lens, head.fog, head.view, head.compare, head.trouble, head.outcome);
  }
  head.run.textContent = `${m.cartridge.name} ${m.cartridge.version}`;
  head.run.title = `run ${m.run_id}\nseed ${m.world_seed}\ncartridge ${m.cartridge.cartridge_hash}` + (m.parent_run_id ? `\nfork of ${m.parent_run_id} at step ${m.fork_step}` : "");
  head.where.replaceChildren(f ? `Step ${f.step} · time ${f.time} · ` : `Step ${S.step}`, f ? h("span", { class: "chip" }, h("i", { class: "dot", style: { background: phases.color(f.step_kind) } }), f.step_kind || "start") : "");
  if (!head.lens.contains(document.activeElement) || !head.lens.firstChild) head.lens.replaceChildren(lensPicker());
  head.lens.firstChild.value = S.lens;
  head.fog.disabled = S.lens === "raw";
  head.fog.classList.toggle("on", S.fog);
  head.fog.setAttribute("aria-pressed", String(S.fog));
  head.view.replaceChildren(...viewBadge(f));
  head.compare.hidden = !m.compare;
  head.compare.classList.toggle("on", S.comparing);
  head.trouble.textContent = S.trouble;
  head.outcome.replaceChildren(...outcome(m.outcome));
  parts.timeline?.controls();
}

function viewBadge(f) {
  if (!f?.view) return [];
  const kept = f.view.source === "verified_recorded";
  const text = kept ? "✓ view as recorded" : f.view.proven ? "✓ view rebuilt, hash matches" : "view rebuilt from the rules";
  const why = kept ? "The save file kept what this actor was shown at this step." : f.view.proven
    ? "Rebuilt from the rules. It has the hash of what the actor looked at before it acted."
    : "Rebuilt from the rules. The actor did not act on this view, so there is no hash to compare it with.";
  return [h("span", { class: "chip" }, `role: ${f.role}`), " ", h("span", { class: "chip" + (kept || f.view.proven ? " good" : ""), title: why }, text),
    f.view.damaged ? h("span", { class: "chip critical", title: "The save file has a view for this step that does not have the hash stored with it, so it was not used." }, "✗ kept view is damaged") : ""];
}

function outcome(o) {
  if (o.deferred) {
    return [h("button", { title: "The world is large, so this may take a while", onclick: async () => { try { S.meta.outcome = (await get("meta", { run: S.run, outcome: 1 })).outcome; } catch (err) { S.trouble = err.message; } drawTop(); } }, "Ask how the run stands")];
  }
  if (o.outcome) return [h("span", { class: "chip", title: o.reason }, `outcome: ${o.outcome}`)];
  return [h("span", { class: "chip" }, o.status === "ended" ? "ended" : "still going on")];
}

// ---- keys ----

addEventListener("keydown", (ev) => {
  if (ev.ctrlKey || ev.metaKey || ev.altKey || ev.target.closest("input, textarea, select")) return;
  const act = {
    ArrowLeft: () => app.move(-1), ArrowRight: () => app.move(1), "[": () => app.beat(-1), "]": () => app.beat(1),
    Home: () => app.jump(S.meta.first_step), End: () => app.jump(S.latest.step),
    " ": ev.target.closest("button, [role=button]") ? null : () => app.play(!S.playing),
    Escape: () => parts.causal.close(),
  }[ev.key];
  if (!act) return;
  ev.preventDefault();
  act();
});

// ---- live ----

const renew = debounce(1500, async () => { // new actors, roles and the outcome
  try {
    S.meta = await get("meta", { run: S.run });
    drawTop();
  } catch { /* the next step brings another chance */ }
});

// advanced is called when the dm of this page has moved the run on. With --follow the
// stream brings the news.
app.advanced = async () => {
  if (S.meta.follow || S.run !== "base") return;
  const wasLast = S.step === S.latest.step;
  try {
    const meta = await get("meta");
    if (S.run !== "base") return;
    S.meta = meta;
  } catch (err) {
    return fail(err);
  }
  S.latest = { step: S.meta.last_step, time: S.meta.last_time };
  parts.timeline.renew();
  if (wasLast) await app.go(S.latest.step);
  else drawTop();
};

app.setFollow = (on) => {
  S.follow = on;
  if (on) app.go(S.latest.step);
  drawTop();
};

function watch() {
  const source = stream();
  let trouble = null; // with the stream, and over with the next tick
  const lost = (message) => fail(new Error(trouble = message));
  source.addEventListener("tick", (ev) => {
    if (S.run !== "base") return;
    const t = JSON.parse(ev.data);
    S.latest = { step: t.latest_step, time: t.latest_time };
    if (S.trouble === trouble) S.trouble = "";
    trouble = null;
    parts.timeline.renew();
    parts.drawer.live();
    if (S.follow) app.go(t.latest_step);
    renew();
  });
  source.addEventListener("trouble", (ev) => lost(JSON.parse(ev.data).message));
  source.onerror = () => lost("the live stream is gone");
}

// ---- start ----

async function start() {
  S.meta = await get("meta");
  S.latest = { step: S.meta.last_step, time: S.meta.last_time };
  document.title = `${S.meta.cartridge.name} · AGE Studio`;
  parts.timeline = new Timeline(app, byId("timeline"));
  parts.feed = new Feed(app, byId("feed"));
  parts.drawer = new Drawer(app, byId("drawer"));
  parts.causal = new Causal(app, byId("causal"));
  drawTop();
  const at = new URLSearchParams(location.hash.slice(1));
  if (/^actor:./.test(at.get("lens") || "")) S.lens = at.get("lens");
  S.comparing = S.meta.compare;
  S.follow = S.meta.follow && !at.has("step");
  const n = at.has("step") ? Number(at.get("step")) : S.meta.compare ? S.meta.last_step : S.meta.follow ? S.meta.last_step : S.meta.first_step;
  setPanes();
  let first = clamp(Number.isSafeInteger(n) ? n : 0, S.meta.first_step, S.latest.step);
  if (S.meta.compare && !at.has("step")) first = await forkStep() ?? first;
  await app.go(first);
  if (S.meta.follow) watch();
}

// forkStep is where a comparison starts: the last step in common.
async function forkStep() {
  try {
    return (await get("compare", { step_a: 0, window: 0 })).about.fork_step;
  } catch {
    return undefined;
  }
}

byId("top").append(h("i", { id: "busy", class: "busy" }));
start().catch((err) => byId("top").append(h("span", { class: "critical", role: "alert" }, err.message)));
