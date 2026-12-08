import { appendFileSync } from "node:fs";
import { createServer, type Server } from "node:http";

// V2.0-D E2E: a deterministic stand-in for the Prometheus HTTP query API
// (POST /api/v1/query and /api/v1/query_range, the subset the binary uses).
// It answers the Blackbox ICMP raw-sample selectors of the player-ping and
// infra Ping jobs from fixed per-address profiles on real wall-clock
// timestamps; every other query is an honest empty result, so the views
// show their unknown / no-data states, never invented values.
//
// Profiles (synthetic addresses, 10.99.0.0/16):
//   good    RTT 3–8 ms, no loss
//   lossy   RTT 6 ms, every 3rd probe lost
//   slow    RTT 95 ms (bad level), no loss
//   down    every probe lost
// Players 10.99.0.0/16; infra devices from the demo inventory (192.0.2.0/24,
// 203.0.113.0/24 documentation ranges).
export const FAKE_PROM_PORT = 18192;
export const PROFILES: Record<string, "good" | "lossy" | "slow" | "down"> = {
  "10.99.1.1": "good",
  "10.99.1.2": "good",
  "10.99.1.3": "lossy",
  "10.99.2.1": "down",
  "10.99.2.2": "slow",
  "10.99.2.3": "good",
  "192.0.2.1": "good",
  "192.0.2.2": "good",
  "192.0.2.45": "good",
  "192.0.2.46": "slow",
  "203.0.113.1": "good",
  "192.0.2.60": "down",
};
// Seconds between probes per job: the V1 Blackbox intervals the binary
// assumes (infra.jobInterval), so loss coverage is real.
function interval(job: string): number {
  if (job === "infra-isp-ping") return 1;
  if (job === "player-ping" || job === "infra-ap-ping") return 5;
  return 2;
}

function unquote(s: string): string {
  // Go strconv.Quote of a regexp.QuoteMeta alternation: JSON-compatible.
  return (JSON.parse(`"${s}"`) as string).replace(/\\(.)/g, "$1");
}

function matcher(q: string, label: string): string[] | null {
  const m = new RegExp(`(?:^|[{,])${label}(=~|=)"((?:[^"\\\\]|\\\\.)*)"`).exec(q);
  if (!m) return null;
  const v = unquote(m[2] ?? "");
  return m[1] === "=~" ? v.split("|") : [v];
}

function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 16777619);
  return h >>> 0;
}

function sample(addr: string, t: number, step: number): { up: number; ok: number; rtt: number | null } {
  const p = PROFILES[addr];
  if (!p) return { up: 1, ok: 0, rtt: null };
  const n = Math.floor(t / step);
  switch (p) {
    case "down":
      return { up: 1, ok: 0, rtt: null };
    case "lossy":
      return n % 3 === 0 ? { up: 1, ok: 0, rtt: null } : { up: 1, ok: 1, rtt: 0.006 };
    case "slow":
      return { up: 1, ok: 1, rtt: 0.095 };
    default:
      return { up: 1, ok: 1, rtt: 0.003 + (hash(`${addr}:${n}`) % 50) / 10000 };
  }
}

type Series = { metric: Record<string, string>; values: [number, string][] };

function rawSeries(q: string, at: number): Series[] {
  const names = matcher(q, "__name__") ?? [];
  const job = matcher(q, "job")?.[0] ?? "";
  const label = matcher(q, "instance") ? "instance" : matcher(q, "target_ip") ? "target_ip" : "";
  const addrs = label ? (matcher(q, label) ?? []) : [];
  const win = Number(/\[(\d+)s\]\s*$/.exec(q)?.[1] ?? 0);
  if (!win || !job.endsWith("-ping") || !addrs.length) return [];
  const out: Series[] = [];
  const step = interval(job);
  for (const addr of addrs) {
    if (!(addr in PROFILES)) continue;
    const ts: number[] = [];
    for (let t = Math.floor(at / step) * step; t > at - win; t -= step) ts.unshift(t);
    const base = { job, [label]: addr };
    if (names.includes("up")) out.push({ metric: { __name__: "up", ...base }, values: ts.map((t) => [t, String(sample(addr, t, step).up)]) });
    if (names.includes("probe_success")) out.push({ metric: { __name__: "probe_success", ...base }, values: ts.map((t) => [t, String(sample(addr, t, step).ok)]) });
    if (names.includes("probe_icmp_duration_seconds")) {
      // Blackbox exports the rtt phase on every probe, 0 when it failed.
      out.push({ metric: { __name__: "probe_icmp_duration_seconds", phase: "rtt", ...base }, values: ts.map((t) => [t, String(sample(addr, t, step).rtt ?? 0)]) });
    }
  }
  return out;
}

export function startFakeProm(): Promise<Server> {
  const srv = createServer((req, res) => {
    let body = "";
    req.on("data", (c: Buffer) => (body += c.toString()));
    req.on("end", () => {
      const url = new URL(req.url ?? "/", "http://x");
      const form = new URLSearchParams(req.method === "POST" ? body : url.search);
      const q = form.get("query") ?? "";
      // Debugging aid: FAKE_PROM_LOG=<file> records every query.
      if (process.env.FAKE_PROM_LOG) appendFileSync(process.env.FAKE_PROM_LOG, `${url.pathname} ${q}\n`);
      const at = Number(form.get("time") ?? Date.now() / 1000);
      res.setHeader("Content-Type", "application/json");
      if (url.pathname === "/api/v1/query") {
        const ranged = /\[\d+s\]\s*$/.test(q);
        const result = ranged ? rawSeries(q, at) : [];
        res.end(JSON.stringify({ status: "success", data: { resultType: ranged ? "matrix" : "vector", result } }));
        return;
      }
      if (url.pathname === "/api/v1/query_range") {
        res.end(JSON.stringify({ status: "success", data: { resultType: "matrix", result: [] } }));
        return;
      }
      res.statusCode = 404;
      res.end(JSON.stringify({ status: "error", errorType: "not_found", error: "not found" }));
    });
  });
  return new Promise((ok) => srv.listen(FAKE_PROM_PORT, "127.0.0.1", () => ok(srv)));
}
