// The server's API, as of pkg/studio.

const BASE = "/api/studio/";

// A number of the run may be larger than a JavaScript number can hold exactly. Such a
// one is kept as text.
function parse(body) {
  if (!/\d{16}/.test(body)) return JSON.parse(body);
  return JSON.parse(body, (_, v, ctx) => typeof v === "number" && !Number.isSafeInteger(v) && ctx?.source ? ctx.source : v);
}

async function answer(res) {
  const body = await res.text();
  let v;
  try {
    v = parse(body);
  } catch {
    throw new Error(`the server answered ${res.status}`);
  }
  if (!res.ok) throw Object.assign(new Error(v.message || v.error || `the server answered ${res.status}`), { code: v.error, status: res.status });
  return v;
}

export async function get(path, params = {}, signal) {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== undefined && v !== null && v !== "") q.set(k, v);
  return answer(await fetch(`${BASE}${path}?${q}`, { signal }));
}

export async function post(path, body) {
  return answer(await fetch(BASE + path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }));
}

export function nonce() {
  const b = crypto.getRandomValues(new Uint8Array(16));
  return "studio-" + Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

export const stream = () => new EventSource(BASE + "live/stream");
export const sandboxURL = (id) => `${BASE}sandbox/${encodeURIComponent(id)}`;
