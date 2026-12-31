export function computeUiHints(frame) {
  const entities = {};
  for (const e of frame.worldOrSnapshot.entities) if (e.kind === "character") entities[e.id] = { label: e.id.slice(5).toUpperCase(), badge: "guest", color: "#ff00aa", status: "awake", seat: e.props.x };
  const ids = Object.keys(entities);
  return { layout: "circle_table", theme: "night", banner: `Step ${frame.step}`, entities, edges: [{ from: ids[0], to: ids[1], style: "dashed", label: "knows" }] };
}
