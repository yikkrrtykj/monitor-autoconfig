// Generates fixtures/v2/b3-players/layout-golden.json by executing the real
// V1 bigscreen/pages.js (teamOrderForPage / groupsForPage) in a window shim.
// usage: node tools/v2/gen_b3_layout_golden.js > fixtures/v2/b3-players/layout-golden.json
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const root = path.join(__dirname, "..", "..");
const src = fs.readFileSync(path.join(root, "librenms+grafana", "bigscreen", "pages.js"), "utf8");
const window = {};
vm.runInNewContext(src, { window });
const pages = window.BIGSCREEN_PAGES.filter((p) => p.kind === "match" || p.kind === "tournament");
const L = window.BIGSCREEN_TEAM_LAYOUTS;
const cases = [
  ["default", null],
  ["reversed", (p) => [...L.teamOrderForPage(p, null)].reverse()],
  ["short", (p) => L.teamOrderForPage(p, null).slice(1)],
  ["duplicate", (p) => { const o = L.teamOrderForPage(p, null).slice(); o[1] = o[0]; return o; }],
  ["non_integer", (p) => { const o = L.teamOrderForPage(p, null).slice(); o[0] = 1.5; return o; }],
  ["foreign_team", (p) => { const o = L.teamOrderForPage(p, null).slice(); o[0] = 99; return o; }],
  ["string_numbers", (p) => [...L.teamOrderForPage(p, null)].reverse().map(String)],
];
const out = { source: "librenms+grafana/bigscreen/pages.js", configurable: L.configurableLayoutIds, layouts: [] };
for (const p of pages) {
  const entry = { id: p.id, kind: p.kind, team_size: p.teamSize, teams: p.teams, template: p.groups || [p.teams], cases: [] };
  for (const [name, fn] of cases) {
    const order = fn ? fn(p) : null;
    const raw = order ? { [p.id]: order } : null;
    entry.cases.push({ name, input: order, order: L.teamOrderForPage(p, raw), groups: L.groupsForPage(p, raw) });
  }
  out.layouts.push(entry);
}
process.stdout.write(JSON.stringify(out, null, 2) + "\n");
