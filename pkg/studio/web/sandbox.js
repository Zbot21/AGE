// Runs inside the sandboxed iframe: loads the viewport and the hints of a cartridge and
// hands them the frames that the page around sends.
(() => {
  const { hints, viewport } = document.currentScript.dataset;
  const base = new URL(document.currentScript.dataset.base, document.baseURI).href;
  const say = (message) => parent.postMessage(message, "*");
  const fail = (err) => say({ type: "error", message: String((err && err.message) || err) });
  addEventListener("error", (ev) => fail(ev.message));
  addEventListener("unhandledrejection", (ev) => fail(ev.reason));

  // The policy of this document shuts every way to send something out that browsers let
  // a policy shut. This one they do not.
  for (const name of ["RTCPeerConnection", "webkitRTCPeerConnection"]) {
    if (name in window) Object.defineProperty(window, name, { value: undefined, writable: false, configurable: false });
  }

  const bridge = Object.freeze({
    selectEntity: (id) => say({ type: "select_entity", id: String(id) }),
    selectEvent: (id) => say({ type: "select_event", event_id: String(id) }),
    postMessage: say,
  });

  async function start() {
    const mounted = viewport === "true" ? (await import(base + "viewport.js")).mountViewport(document.getElementById("viewport"), bridge) : null;
    const compute = hints === "true" ? (await import(base + "hints.js")).computeUiHints : null;
    addEventListener("message", (ev) => {
      if (ev.source !== parent || !ev.data || ev.data.type !== "frame") return;
      const { frame, token } = ev.data;
      try {
        if (compute) say({ type: "hints", token, hints: compute(frame) });
      } catch (err) {
        fail(err);
      }
      try {
        if (mounted) mounted.render(frame);
      } catch (err) {
        fail(err);
      }
    });
    addEventListener("pagehide", () => mounted && mounted.destroy && mounted.destroy());
    say({ type: "ready" });
  }
  start().catch(fail);
})();
